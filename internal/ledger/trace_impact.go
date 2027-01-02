package ledger

// 改动影响面引擎（2027-01-02 REQ-036：改动影响测哪些——影响点↔改动点关联
// 与回归门增量化）：
//   - 影响点语法：逗号/换行分隔条目；每条=相对项目根的路径/glob 或 Go 包
//     （`./internal/ledger` 或 `zb/internal/ledger`）；
//   - impact 为空时从 cmd 推导：`go test` 后的包参数（`./pkg/...` 形态）→
//     包条目；命令里仓库内已跟踪文件路径/glob → 文件条目；推不出=未映射；
//   - 输入指纹 = 定义(cmd/expect/impact) + 影响文件内容哈希（未映射保守按
//     工作树指纹：`git diff HEAD` 内容 + untracked 内容，不含 HEAD sha）；
//   - 回归门按用例新鲜度判定：status=pass 且 input_fp 与当前一致即新鲜。
//
// go list 影响面展开：每个 Go 包条目直接用条目包路径作 pattern（`./internal/ledger`、
// `./internal/ledger/...`），配合 `go list -json -deps` 取依赖闭包，不枚举
// 顶层目录（嵌套独立模块目录 tools/...、probe/ 不会打挂命令）。
// 进程内缓存 go list（含 PreloadGoList 并集预加载）、git ls-files 与文件内容
// 哈希；测试可调 ResetImpactCache 清缓存。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	impactGitTimeout    = 10 * time.Second
	impactGoListTimeout = 60 * time.Second
	impactCacheTTL      = 10 * time.Minute
	impactUntrackedMax  = 200
	impactChangedMax    = 100
)

// impactSourceExts 命令 token 视为「仓库内文件」的扩展名白名单。
var impactSourceExts = map[string]bool{
	".go": true, ".md": true, ".py": true, ".sh": true, ".js": true,
	".html": true, ".css": true, ".cmd": true, ".json": true, ".txt": true,
	".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true,
	".yml": true, ".yaml": true, ".toml": true, ".sql": true, ".xml": true,
	".bat": true, ".ps1": true, ".c": true, ".h": true, ".cc": true,
	".cpp": true, ".hpp": true, ".rs": true, ".vue": true, ".svg": true,
}

// ---- 进程内缓存（go list / git ls-files）----

type impactListCache struct {
	ts    time.Time
	files []string
}

type impactGoListCache struct {
	ts   time.Time
	pkgs []goListPkg
}

// impactGoListUnion 并集预加载缓存：一次 `go list -json -deps <pattern 并集>`
// 覆盖的 pattern 集合与完整包清单（key=仓库根）；请求 patterns ⊆ 已覆盖集合
// 时直接复用，ImpactFiles 再按目标条目 + Deps 闭包收敛到子集。
type impactGoListUnion struct {
	ts       time.Time
	patterns map[string]bool
	pkgs     []goListPkg
}

var (
	impactCacheMu      sync.Mutex
	impactTracked      = map[string]impactListCache{}
	impactAllFiles     = map[string]impactListCache{}
	impactGoListCacheM = map[string]impactGoListCache{}
	impactGoListUnionM = map[string]impactGoListUnion{}
	impactFileHashM    = map[string]string{}
)

// ResetImpactCache 清空影响面引擎进程内缓存（测试隔离用；文件内容哈希缓存
// 一并清空）。
func ResetImpactCache() {
	impactCacheMu.Lock()
	defer impactCacheMu.Unlock()
	impactTracked = map[string]impactListCache{}
	impactAllFiles = map[string]impactListCache{}
	impactGoListCacheM = map[string]impactGoListCache{}
	impactGoListUnionM = map[string]impactGoListUnion{}
	impactFileHashM = map[string]string{}
}

// ---- 影响点规范化与推导 ----

// EffectiveImpact 有效影响点：显式 impact 非空→规范化；空→从 cmd 推导；
// 推不出返回空（未映射）。root 为空时以当前目录为仓库根。
func EffectiveImpact(cmd, impact string) []string { return EffectiveImpactAt("", cmd, impact) }

// EffectiveImpactAt 同 EffectiveImpact，root 指定仓库根（推导文件条目时
// 用 `git ls-files` 判断是否已跟踪/匹配 glob）。
func EffectiveImpactAt(root, cmd, impact string) []string {
	if entries := normalizeImpactEntries(impact); len(entries) > 0 {
		return entries
	}
	return deriveImpactFromCmd(root, cmd)
}

// normalizeImpactEntries 按逗号/换行拆条、trim、去空、去重（保序）。
func normalizeImpactEntries(impact string) []string {
	repl := strings.NewReplacer("\r\n", "\n", "\r", "\n")
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(repl.Replace(impact), func(r rune) bool {
		return r == ',' || r == '\n'
	}) {
		s := strings.TrimSpace(strings.ReplaceAll(part, `\`, `/`))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// shellTokens 粗粒度命令分词：按空白切分、去引号、去尾部 shell 连接符。
func shellTokens(cmd string) []string {
	fields := strings.Fields(cmd)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.Trim(f, `"'`)
		f = strings.TrimRight(f, `;|&`)
		if f == "" {
			continue
		}
		out = append(out, f)
	}
	return out
}

// deriveImpactFromCmd 从 cmd 推导影响点条目：
//   - `go test` 后的包参数（`./pkg` / `./pkg/...` 形态，直到首个 `-` flag）→ 包条目；
//   - 命令 token 中仓库内已跟踪文件路径/glob（扩展名白名单，排除绝对路径/
//     `..`/`tmp/`）→ 文件条目；
//   - 推不出返回空。
func deriveImpactFromCmd(root, cmd string) []string {
	tokens := shellTokens(cmd)
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	// 1) go test 包参数
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i] != "go" || tokens[i+1] != "test" {
			continue
		}
		for j := i + 2; j < len(tokens); j++ {
			tok := tokens[j]
			if strings.HasPrefix(tok, "-") || tok == "&&" || tok == "||" || tok == ";" || tok == "|" {
				break
			}
			if strings.HasPrefix(tok, "./") && !strings.Contains(tok, "..") {
				add(strings.ReplaceAll(tok, `\`, `/`))
			}
		}
		break
	}
	// 2) 仓库内已跟踪文件路径/glob
	var tracked []string
	trackedLoaded := false
	loadTracked := func() []string {
		if trackedLoaded {
			return tracked
		}
		trackedLoaded = true
		if files, err := gitLsFilesCached(root, false); err == nil {
			tracked = files
		}
		return tracked
	}
	for _, tok := range tokens {
		if strings.HasPrefix(tok, "-") {
			continue
		}
		if strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, `\`) || isDriveAbs(tok) {
			continue
		}
		t := strings.ReplaceAll(tok, `\`, `/`)
		if strings.Contains(t, "..") {
			continue
		}
		if t == "tmp" || strings.HasPrefix(t, "tmp/") {
			continue
		}
		t = strings.TrimPrefix(t, "./")
		if t == "" {
			continue
		}
		if strings.ContainsAny(t, "*?[") {
			for _, f := range loadTracked() {
				if matchImpactPattern(t, f) {
					add(t)
					break
				}
			}
			continue
		}
		if !hasSourceExt(t) {
			continue
		}
		for _, f := range loadTracked() {
			if f == t {
				add(t)
				break
			}
		}
	}
	return out
}

func isDriveAbs(s string) bool {
	return len(s) >= 2 && s[1] == ':' &&
		((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))
}

func hasSourceExt(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	return ext != "" && impactSourceExts[ext]
}

// ---- 影响点分类与展开 ----

type impactEntry struct {
	raw     string
	isPkg   bool
	pkg     string // Go 包相对路径（已去 ./ 与模块前缀，可带 /...）
	pattern string // 文件路径/glob
}

// normalizePkgPath 归一 Go 包条目路径：去前导 ./、去尾斜杠；空→"."。
func normalizePkgPath(p string) string {
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "."
	}
	return p
}

// classifyImpactEntry 判定条目是 Go 包还是文件/glob。
func classifyImpactEntry(root, module, entry string) impactEntry {
	e := strings.TrimSpace(strings.ReplaceAll(entry, `\`, `/`))
	if strings.HasPrefix(e, "./") {
		return impactEntry{raw: entry, isPkg: true, pkg: normalizePkgPath(e)}
	}
	if module != "" && (e == module || strings.HasPrefix(e, module+"/")) {
		p := strings.TrimPrefix(strings.TrimPrefix(e, module), "/")
		return impactEntry{raw: entry, isPkg: true, pkg: normalizePkgPath(p)}
	}
	if strings.ContainsAny(e, "*?[") || hasSourceExt(e) {
		return impactEntry{raw: entry, pattern: e}
	}
	if fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(e))); err == nil && fi.IsDir() {
		return impactEntry{raw: entry, isPkg: true, pkg: e}
	}
	return impactEntry{raw: entry, pattern: e}
}

// ImpactFiles 把影响点条目展开为绝对文件路径清单（排序去重）：
//   - 文件/glob 条目：匹配已跟踪 + 未跟踪文件（非 glob 且磁盘存在的路径也收）；
//   - Go 包条目：go list 该包及其 .Deps 传递依赖闭包的源码/嵌入文件，并附
//     go.mod/go.sum。
func ImpactFiles(root string, entries []string) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	module := readModulePath(absRoot)
	var pkgs []impactEntry
	var patterns []string
	for _, raw := range entries {
		e := classifyImpactEntry(absRoot, module, raw)
		if e.isPkg {
			pkgs = append(pkgs, e)
		} else {
			patterns = append(patterns, e.pattern)
		}
	}
	outSet := map[string]bool{}
	var out []string
	addFile := func(p string) {
		p = filepath.Clean(p)
		if !filepath.IsAbs(p) {
			p = filepath.Join(absRoot, p)
		}
		if outSet[p] {
			return
		}
		outSet[p] = true
		out = append(out, p)
	}
	if len(patterns) > 0 {
		files, ferr := gitLsFilesCached(absRoot, true)
		if ferr != nil {
			return nil, ferr
		}
		for _, pat := range patterns {
			if !strings.ContainsAny(pat, "*?[") {
				full := filepath.Join(absRoot, filepath.FromSlash(pat))
				if fi, serr := os.Stat(full); serr == nil && !fi.IsDir() {
					addFile(full)
					continue
				}
			}
			for _, f := range files {
				if matchImpactPattern(pat, f) {
					addFile(filepath.Join(absRoot, filepath.FromSlash(f)))
				}
			}
		}
	}
	if len(pkgs) > 0 {
		// 单包展开 + -deps：每个 Go 包条目直接作为 go list pattern，闭包=目标
		// 包及其 Deps 传递依赖中 Dir 位于仓库根内的包（跳过 GOROOT/外部模块
		// 包）。不再枚举顶层目录——嵌套独立模块目录（自带 go.mod 的 tools/...、
		// probe/）不会打挂整条命令。goListCached 可能命中 union 预加载缓存返回
		// 全集，这里按目标条目 + Deps 闭包收敛到子集（返回全集无副作用）。
		listed, lerr := goListCached(absRoot, goListPatterns(pkgs))
		if lerr != nil {
			return nil, lerr
		}
		inRoot := make([]*goListPkg, 0, len(listed))
		byImp := make(map[string]*goListPkg, len(listed))
		for i := range listed {
			p := &listed[i]
			if p.Dir == "" || !pathWithinRoot(absRoot, p.Dir) {
				continue
			}
			inRoot = append(inRoot, p)
			if _, ok := byImp[p.ImportPath]; !ok {
				byImp[p.ImportPath] = p
			}
		}
		closure := map[string]bool{}
		var queue []string
		for _, e := range pkgs {
			matched := matchingPkgs(module, e.pkg, inRoot)
			if len(matched) == 0 {
				return nil, fmt.Errorf("影响点 Go 包未匹配到仓库内包: %s", e.raw)
			}
			for _, lp := range matched {
				if !closure[lp.ImportPath] {
					closure[lp.ImportPath] = true
					queue = append(queue, lp.ImportPath)
				}
			}
		}
		for len(queue) > 0 {
			imp := queue[0]
			queue = queue[1:]
			p := byImp[imp]
			if p == nil {
				continue
			}
			for _, d := range p.Deps {
				if closure[d] {
					continue
				}
				if _, ok := byImp[d]; !ok {
					continue // 外部模块/标准库不在仓库内
				}
				closure[d] = true
				queue = append(queue, d)
			}
		}
		for imp := range closure {
			p := byImp[imp]
			if p == nil || p.Dir == "" {
				continue
			}
			for _, list := range [][]string{p.GoFiles, p.CgoFiles, p.EmbedFiles, p.OtherFiles} {
				for _, f := range list {
					addFile(filepath.Join(p.Dir, filepath.FromSlash(f)))
				}
			}
		}
		for _, meta := range []string{"go.mod", "go.sum"} {
			p := filepath.Join(absRoot, meta)
			if fi, serr := os.Stat(p); serr == nil && !fi.IsDir() {
				addFile(p)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// pathWithinRoot 判定目录是否位于仓库根内（含根本身；排除 GOROOT/外部模块）。
func pathWithinRoot(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// matchingPkgs 返回匹配单个 Go 包条目的仓库内包（条目 `.` 精确根包；`...`
// 全部；`/...` 前缀；其余精确）。
func matchingPkgs(module, entryPkg string, pkgs []*goListPkg) []*goListPkg {
	p := normalizePkgPath(entryPkg)
	all := p == "..."
	prefixMatch := strings.HasSuffix(p, "/...")
	prefix := strings.TrimSuffix(p, "/...")
	var out []*goListPkg
	for _, lp := range pkgs {
		rel, ok := importRel(module, lp.ImportPath)
		if !ok {
			continue
		}
		switch {
		case all:
			out = append(out, lp)
		case prefixMatch:
			if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
				out = append(out, lp)
			}
		default:
			if rel == p {
				out = append(out, lp)
			}
		}
	}
	return out
}

func importRel(module, importPath string) (string, bool) {
	if module == "" {
		return importPath, true
	}
	if importPath == module {
		return "", true
	}
	if strings.HasPrefix(importPath, module+"/") {
		return strings.TrimPrefix(importPath, module+"/"), true
	}
	return "", false
}

// goListPatterns 直接以影响点里的 Go 包条目作为 go list pattern（保留 /...
// 前缀形态；模块前缀已由 classifyImpactEntry 归一为相对包路径）；去重排序
// 保证同集合缓存命中。
func goListPatterns(pkgs []impactEntry) []string {
	var patterns []string
	seen := map[string]bool{}
	for _, e := range pkgs {
		p := normalizePkgPath(e.pkg)
		if p == "..." {
			p = "."
		}
		pat := "./" + p
		if p == "." {
			pat = "."
		}
		if seen[pat] {
			continue
		}
		seen[pat] = true
		patterns = append(patterns, pat)
	}
	sort.Strings(patterns)
	return patterns
}

// readModulePath 读 go.mod 的 module 路径（缺失/读失败返回 ""）。
func readModulePath(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module "))
		}
	}
	return ""
}

type goListPkg struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	EmbedFiles []string
	OtherFiles []string
	Deps       []string
	Error      *struct {
		Err string
	}
}

// goListRun 执行一次 `go list -json -deps <patterns>` 并解析 JSON 流。
func goListRun(absRoot string, patterns []string) ([]goListPkg, error) {
	ctx, cancel := context.WithTimeout(context.Background(), impactGoListTimeout)
	defer cancel()
	args := append([]string{"list", "-json", "-deps"}, patterns...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = absRoot
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list %s: %w: %s", strings.Join(patterns, " "), err, strings.TrimSpace(stderr.String()))
	}
	var pkgs []goListPkg
	dec := json.NewDecoder(&stdout)
	for {
		var p goListPkg
		err := dec.Decode(&p)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("解析 go list 输出: %w", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// mergeGoListPkgs 合并两份包清单（按 ImportPath 去重，后者覆盖前者）。
func mergeGoListPkgs(a, b []goListPkg) []goListPkg {
	idx := make(map[string]int, len(a))
	out := make([]goListPkg, 0, len(a)+len(b))
	for _, p := range a {
		idx[p.ImportPath] = len(out)
		out = append(out, p)
	}
	for _, p := range b {
		if i, ok := idx[p.ImportPath]; ok {
			out[i] = p
			continue
		}
		idx[p.ImportPath] = len(out)
		out = append(out, p)
	}
	return out
}

// PreloadGoList 预加载：收集所有测试用例有效影响点里的 Go 包条目，转 pattern
// 并集，一次 `go list -json -deps <union>` 写入进程内 union 缓存（key=仓库
// 根）。后续 goListCached 请求 patterns ⊆ 已覆盖集合时直接复用全集（由
// ImpactFiles 收敛到目标子集），避免逐用例各跑一次 go list。失败静默（不缓存
// 错误；后续单用例路径仍会按需计算并如实报错）。
func PreloadGoList(root string, tests []TestCase) {
	if len(tests) == 0 {
		return
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	module := readModulePath(absRoot)
	var pkgs []impactEntry
	seenEntry := map[string]bool{}
	for _, t := range tests {
		for _, raw := range EffectiveImpactAt(absRoot, t.Cmd, t.Impact) {
			e := classifyImpactEntry(absRoot, module, raw)
			if !e.isPkg {
				continue
			}
			key := normalizePkgPath(e.pkg)
			if seenEntry[key] {
				continue
			}
			seenEntry[key] = true
			pkgs = append(pkgs, e)
		}
	}
	if len(pkgs) == 0 {
		return
	}
	patterns := goListPatterns(pkgs)
	impactCacheMu.Lock()
	covered := false
	if u, ok := impactGoListUnionM[absRoot]; ok && time.Since(u.ts) < impactCacheTTL {
		covered = true
		for _, p := range patterns {
			if !u.patterns[p] {
				covered = false
				break
			}
		}
	}
	impactCacheMu.Unlock()
	if covered {
		return
	}
	listed, lerr := goListRun(absRoot, patterns)
	if lerr != nil {
		return
	}
	now := time.Now()
	impactCacheMu.Lock()
	pm := map[string]bool{}
	for _, p := range patterns {
		pm[p] = true
	}
	if u, ok := impactGoListUnionM[absRoot]; ok && time.Since(u.ts) < impactCacheTTL {
		for p := range u.patterns {
			pm[p] = true
		}
		listed = mergeGoListPkgs(listed, u.pkgs)
	}
	impactGoListUnionM[absRoot] = impactGoListUnion{ts: now, patterns: pm, pkgs: listed}
	impactCacheMu.Unlock()
}

// goListCached 带缓存执行 `go list -json -deps`（闭包含目标包全部传递依赖；
// 调用方按 Dir 过滤仓库内包）：
//  1. union 预加载缓存命中且请求 patterns ⊆ 已覆盖集合 → 直接返回 union 完整
//     包清单（ImpactFiles 按目标条目 + Deps 闭包收敛到子集）；
//  2. 否则按 patterns 调用并写 exact 缓存（同时合并进 union 缓存）。
//
// 成功结果缓存 impactCacheTTL；错误不缓存。
func goListCached(root string, patterns []string) ([]goListPkg, error) {
	if len(patterns) == 0 {
		return nil, fmt.Errorf("go list 无匹配参数")
	}
	absRoot, aerr := filepath.Abs(root)
	if aerr != nil {
		absRoot = root
	}
	req := make([]string, len(patterns))
	copy(req, patterns)
	sort.Strings(req)
	impactCacheMu.Lock()
	if u, ok := impactGoListUnionM[absRoot]; ok && time.Since(u.ts) < impactCacheTTL {
		covered := true
		for _, p := range req {
			if !u.patterns[p] {
				covered = false
				break
			}
		}
		if covered {
			pkgs := u.pkgs
			impactCacheMu.Unlock()
			return pkgs, nil
		}
	}
	key := absRoot + "\x1f" + strings.Join(req, "\x1f")
	if c, ok := impactGoListCacheM[key]; ok && time.Since(c.ts) < impactCacheTTL {
		pkgs := c.pkgs
		impactCacheMu.Unlock()
		return pkgs, nil
	}
	impactCacheMu.Unlock()
	pkgs, lerr := goListRun(absRoot, req)
	if lerr != nil {
		return nil, lerr
	}
	now := time.Now()
	impactCacheMu.Lock()
	impactGoListCacheM[key] = impactGoListCache{ts: now, pkgs: pkgs}
	pm := map[string]bool{}
	for _, p := range req {
		pm[p] = true
	}
	merged := pkgs
	if u, ok := impactGoListUnionM[absRoot]; ok && time.Since(u.ts) < impactCacheTTL {
		for p := range u.patterns {
			pm[p] = true
		}
		merged = mergeGoListPkgs(pkgs, u.pkgs)
	}
	impactGoListUnionM[absRoot] = impactGoListUnion{ts: now, patterns: pm, pkgs: merged}
	impactCacheMu.Unlock()
	return pkgs, nil
}

// gitLsFilesCached 带缓存的仓库文件清单：withUntracked=false 只列已跟踪
// （git ls-files），true 含未跟踪（--others --exclude-standard）。错误不缓存。
func gitLsFilesCached(root string, withUntracked bool) ([]string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	impactCacheMu.Lock()
	cache := impactTracked
	if withUntracked {
		cache = impactAllFiles
	}
	if c, ok := cache[absRoot]; ok && time.Since(c.ts) < impactCacheTTL {
		files := c.files
		impactCacheMu.Unlock()
		return files, nil
	}
	impactCacheMu.Unlock()
	args := []string{"-c", "core.quotePath=false", "ls-files"}
	if withUntracked {
		args = append(args, "--cached", "--others", "--exclude-standard")
	}
	out, gerr := gitOutput(absRoot, impactGitTimeout, args...)
	if gerr != nil {
		return nil, gerr
	}
	var files []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		files = append(files, line)
	}
	sort.Strings(files)
	impactCacheMu.Lock()
	cache[absRoot] = impactListCache{ts: time.Now(), files: files}
	impactCacheMu.Unlock()
	return files, nil
}

// ---- glob 匹配（支持 ** / * / ? / [..]）----

func matchImpactPattern(pattern, path string) bool {
	pattern = strings.ReplaceAll(pattern, `\`, `/`)
	path = strings.ReplaceAll(path, `\`, `/`)
	if !strings.ContainsAny(pattern, "*?[") {
		return pattern == path
	}
	re, err := compileImpactGlob(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(path)
}

func compileImpactGlob(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				if i+2 < len(pattern) && pattern[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 2
				} else {
					b.WriteString(".*")
					i++
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := strings.IndexByte(pattern[i+1:], ']')
			if j < 0 {
				b.WriteString(`\[`)
				continue
			}
			inner := pattern[i+1 : i+1+j]
			b.WriteString("[")
			if strings.HasPrefix(inner, "!") {
				b.WriteString("^")
				inner = inner[1:]
			}
			b.WriteString(strings.ReplaceAll(inner, `\`, `\\`))
			b.WriteString("]")
			i += j + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// ---- 输入指纹与受影响判定 ----

// fileContentHash 文件内容 sha256；读失败（如工作树已删除）记 "absent"，
// 删除本身同样改变指纹。进程内按路径缓存（同一进程同一文件只读一次；
// ResetImpactCache 清空）。
func fileContentHash(path string) string {
	key := filepath.Clean(path)
	impactCacheMu.Lock()
	if h, ok := impactFileHashM[key]; ok {
		impactCacheMu.Unlock()
		return h
	}
	impactCacheMu.Unlock()
	h := "absent"
	if b, err := os.ReadFile(key); err == nil {
		s := sha256.Sum256(b)
		h = hex.EncodeToString(s[:])
	}
	impactCacheMu.Lock()
	impactFileHashM[key] = h
	impactCacheMu.Unlock()
	return h
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// WorktreeFingerprint 工作树指纹：`git diff HEAD` 内容哈希 + untracked 文件
// （≤200 个）路径+内容哈希；不含 HEAD sha（HEAD 变化本身不使指纹失效）。
func WorktreeFingerprint(root string) (string, error) {
	diff, err := gitOutput(root, impactGitTimeout, "diff", "HEAD")
	if err != nil {
		return "", err
	}
	untracked, err := gitOutput(root, impactGitTimeout, "-c", "core.quotePath=false", "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	ds := sha256.Sum256([]byte(diff))
	fmt.Fprintf(h, "diff:%x\n", ds)
	idx := 0
	for _, name := range strings.Split(strings.TrimRight(untracked, "\n"), "\n") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if idx >= impactUntrackedMax {
			fmt.Fprintln(h, "more")
			break
		}
		idx++
		b, rerr := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if rerr != nil {
			fmt.Fprintf(h, "u:%s:err\n", name)
			continue
		}
		us := sha256.Sum256(b)
		fmt.Fprintf(h, "u:%s:%x\n", name, us)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// TestInputFingerprint 用例输入指纹：
//
//	def = sha256(cmd + \x1f + expect + \x1f + impact)
//	有效影响条目为空（未映射）→ sha256(def + "|" + WorktreeFingerprint)（保守）
//	否则 → sha256(def + "|" + 排序后的 (路径, 内容哈希) 列表)
//
// git/go list 失败返回 error（调用方决定 fail-open 或保守全量）。
func TestInputFingerprint(root string, t TestCase) (string, error) {
	def := sha256Hex(t.Cmd + "\x1f" + t.Expect + "\x1f" + t.Impact)
	entries := EffectiveImpactAt(root, t.Cmd, t.Impact)
	if len(entries) == 0 {
		wt, err := WorktreeFingerprint(root)
		if err != nil {
			return "", err
		}
		return sha256Hex(def + "|" + wt), nil
	}
	files, err := ImpactFiles(root, entries)
	if err != nil {
		return "", err
	}
	absRoot, aerr := filepath.Abs(root)
	if aerr != nil {
		absRoot = root
	}
	type fpItem struct{ rel, hash string }
	items := make([]fpItem, 0, len(files))
	for _, f := range files {
		rel := f
		if r, rerr := filepath.Rel(absRoot, f); rerr == nil && r != "" && !strings.HasPrefix(r, "..") {
			rel = r
		}
		items = append(items, fpItem{filepath.ToSlash(rel), fileContentHash(f)})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	var b strings.Builder
	b.WriteString(def)
	b.WriteString("|")
	for _, it := range items {
		b.WriteString(it.rel)
		b.WriteString(":")
		b.WriteString(it.hash)
		b.WriteString("\n")
	}
	return sha256Hex(b.String()), nil
}

// AffectedTests 受影响 auto 用例：status!=pass（未通过）或 InputFP 为空
// （未记录）或 InputFP != 当前指纹（输入变化）。reason 按用例编号记原因。
// 开头先 PreloadGoList 合并一次 go list 并集（避免逐用例各跑一次）；指纹计算
// 环境异常（git/go list 失败）返回 error。
func AffectedTests(root string, tests []TestCase) (affected []TestCase, reason map[string]string, err error) {
	PreloadGoList(root, tests)
	affected = []TestCase{}
	reason = map[string]string{}
	for _, t := range tests {
		if t.Kind != TestKindAuto {
			continue
		}
		if t.Status != TestStatusPass {
			affected = append(affected, t)
			reason[t.ID] = "未通过"
			continue
		}
		if strings.TrimSpace(t.InputFP) == "" {
			affected = append(affected, t)
			reason[t.ID] = "未记录"
			continue
		}
		fp, ferr := TestInputFingerprint(root, t)
		if ferr != nil {
			return nil, nil, ferr
		}
		if fp != t.InputFP {
			affected = append(affected, t)
			reason[t.ID] = "输入变化"
		}
	}
	return affected, reason, nil
}

// ChangedFiles 工作区改动点清单：`git diff --name-only HEAD` + 未跟踪文件
// （排序去重，最多 100 条；供轮次落库与展示）。git 失败返回 error。
func ChangedFiles(root string) ([]string, error) {
	diff, err := gitOutput(root, impactGitTimeout, "-c", "core.quotePath=false", "diff", "--name-only", "HEAD")
	if err != nil {
		return nil, err
	}
	untracked, err := gitOutput(root, impactGitTimeout, "-c", "core.quotePath=false", "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, blob := range []string{diff, untracked} {
		for _, line := range strings.Split(strings.TrimRight(blob, "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || seen[line] {
				continue
			}
			seen[line] = true
			out = append(out, line)
		}
	}
	sort.Strings(out)
	if len(out) > impactChangedMax {
		out = out[:impactChangedMax]
	}
	return out, nil
}
