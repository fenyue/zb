// Package agentdef 管理 <home>/.zcode/agents 下的子代理定义文件
// （2026-11-29 zb agent clone/sync）。
//
// 三类操作：
//   - List：只读列出现有定义（name/base/model/thoughtLevel）；
//   - Clone：从源 agent 生成固定 model/thoughtLevel 的对比副本，frontmatter
//     写 base=<源名>，正文与源逐字节相同；
//   - Sync：把每个副本的正文与「其余 frontmatter」从源重组，只保留副本的
//     name/base/model/thoughtLevel——源改一次，所有模型视角副本自动跟上。
//
// frontmatter 是行式引擎（语义与 httpapi/settings.go 的私有实现同源、本包
// 独立实现）：只识别首个 --- 区间的零缩进键，识别键以外的行（含缩进续行/
// 注释）逐字节保留；不做 YAML 解析，禁引入 YAML 依赖。行尾风格（CRLF/LF）
// 以围栏行与既有键行原样为准，插入行跟随该风格。
package agentdef

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// NameMaxLen 是 agent 文件名上限（与 httpapi settingsAgentNameMaxLen
	// 同源：ZCode 侧 agent 名远短于此，上限只为划出安全边界）。
	NameMaxLen = 64
	// backupKeep 是 sync 备份目录的滚动保留份数。
	backupKeep = 3
	// backupPrefix 是 sync 备份目录名前缀；与 httpapi settings POST 的
	// backup-<ts> 目录区分，便于识别与清理（本包只滚自己的前缀）。
	backupPrefix = "backup-sync-"
)

var (
	// nameRe 是 agent 名白名单：只允许直下 <name>.md，禁 / \ 与 ..
	// （正则本身即拒绝路径穿越，与 httpapi settingsAgentNameRe 同形态）。
	nameRe = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9_-]{1,%d}$`, NameMaxLen))

	// ErrExists 表示目标副本已存在（调用方决定是否 --force 覆盖）。
	ErrExists = errors.New("目标 agent 已存在")
	// ErrInvalid 表示参数/源文件校验失败（CLI 映射 exit 2）。
	ErrInvalid = errors.New("参数校验失败")
)

// Dir 返回 <home>/.zcode/agents（用户级 agent 定义目录）。
func Dir(home string) string { return filepath.Join(home, ".zcode", "agents") }

// ValidName 报告 name 是否符合 agent 名白名单。
func ValidName(name string) bool { return nameRe.MatchString(name) }

// Path 返回 <agentsDir>/<name>.md；调用方必须先经 ValidName 校验。
func Path(agentsDir, name string) string { return filepath.Join(agentsDir, name+".md") }

// Entry 是单个 agent 定义的行式摘要（List 输出；Base 非空即对比副本）。
type Entry struct {
	Name         string
	Base         string
	Model        string
	ThoughtLevel string
	Path         string
}

// List 扫描 agentsDir 直下合法 *.md（名字白名单过滤，目录项跳过），按
// name 排序。目录缺失返回空列表（首次使用即空，不代为判断错误）。
func List(agentsDir string) ([]Entry, error) {
	ents, err := os.ReadDir(agentsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Entry{}, nil
		}
		return nil, fmt.Errorf("读 agent 目录 %s: %w", agentsDir, err)
	}
	out := []Entry{}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		stem, cut := strings.CutSuffix(e.Name(), ".md")
		if !cut || !ValidName(stem) {
			continue
		}
		p := filepath.Join(agentsDir, e.Name())
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil, fmt.Errorf("读 agent 文件 %s: %w", p, rerr)
		}
		fm := parseFrontmatter(string(raw))
		name := fm.values["name"]
		if name == "" {
			name = stem
		}
		out = append(out, Entry{
			Name:         name,
			Base:         fm.values["base"],
			Model:        fm.values["model"],
			ThoughtLevel: fm.values["thoughtLevel"],
			Path:         p,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

// Clone 生成对比副本 <agentsDir>/<dst>.md：
//   - frontmatter = name: <dst>、base: <src>、源其余键（description/color/
//     tools/... 按源顺序原样）、model:、thoughtLevel:；
//   - 正文与源逐字节相同；
//   - dst 已存在返回 ErrExists（不覆盖）；model 必须精确命中
//     AvailableModels，否则返回带可用清单的 ErrInvalid（fail-closed）。
//
// src/dst 可带或不带 .md 后缀；均须经名字白名单校验。
func Clone(home, agentsDir, src, dst, model, thought string) error {
	srcName, err := normName("源", src)
	if err != nil {
		return err
	}
	dstName, err := normName("目标", dst)
	if err != nil {
		return err
	}
	if model == "" || thought == "" {
		return fmt.Errorf("%w: --model 与 --thought 必须成对提供（model=%q thought=%q）", ErrInvalid, model, thought)
	}
	if err := validateToken("model", model); err != nil {
		return err
	}
	if err := validateToken("thought", thought); err != nil {
		return err
	}
	srcPath := Path(agentsDir, srcName)
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: 源 agent %s 不存在（%s）", ErrInvalid, srcName, srcPath)
		}
		return fmt.Errorf("读源 agent %s: %w", srcPath, err)
	}
	srcFM := parseFrontmatter(string(raw))
	if !srcFM.ok {
		return fmt.Errorf("%w: 源 agent %s 的 frontmatter 缺失或未闭合", ErrInvalid, srcPath)
	}
	dstPath := Path(agentsDir, dstName)
	if _, serr := os.Stat(dstPath); serr == nil {
		return fmt.Errorf("%w: %s（加 --force 覆盖）", ErrExists, dstPath)
	} else if !os.IsNotExist(serr) {
		return fmt.Errorf("检查目标 agent %s: %w", dstPath, serr)
	}
	models, err := AvailableModels(home)
	if err != nil {
		return err
	}
	if !containsString(models, model) {
		return fmt.Errorf("%w: model %q 不在 provider_config.json 的可用组合内；可用: %s",
			ErrInvalid, model, strings.Join(models, ", "))
	}
	content := composeFrontmatter(srcFM, dstName, srcName, model, thought, srcFM.otherLines()) + srcFM.body()
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		return fmt.Errorf("创建 agents 目录 %s: %w", agentsDir, err)
	}
	if err := writeFileAtomic(dstPath, []byte(content), 0o644); err != nil {
		return err
	}
	return nil
}

// SyncResult 是一次 Sync 的结果清单（均按文件名排序，不含 .md 后缀）：
// Changed = 内容被覆盖的副本；Skipped = 源缺失/缺 base 对/名字非法的副本。
type SyncResult struct {
	Changed []string
	Skipped []string
}

// SyncOpts 控制 Sync 行为；零值=正常写盘。
type SyncOpts struct {
	// DryRun 只计算变更清单，不写文件、不建备份、不滚动清理。
	DryRun bool
}

// Sync 把 agentsDir 内每个含 base: 的副本从源重组（正文与其余 frontmatter
// 以源为准，保留副本 name/base/model/thoughtLevel）。内容与现有一致则跳过
// （幂等）；变化时先备份到 agents/backup-sync-<ts>/（同一次 sync 共用一
// 个目录，滚动保留最近 backupKeep 个）再 tmp+rename 原子替换。
func Sync(agentsDir string) (SyncResult, error) {
	return SyncWith(agentsDir, SyncOpts{})
}

// SyncWith 是 Sync 的可选项版本（CLI --dry-run 用）。
func SyncWith(agentsDir string, opts SyncOpts) (SyncResult, error) {
	res := SyncResult{Changed: []string{}, Skipped: []string{}}
	ents, err := os.ReadDir(agentsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, fmt.Errorf("读 agent 目录 %s: %w", agentsDir, err)
	}
	backupDir := ""
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		stem, cut := strings.CutSuffix(e.Name(), ".md")
		if !cut || !ValidName(stem) {
			continue
		}
		copyPath := filepath.Join(agentsDir, e.Name())
		raw, rerr := os.ReadFile(copyPath)
		if rerr != nil {
			return res, fmt.Errorf("读副本 %s: %w", copyPath, rerr)
		}
		cp := parseFrontmatter(string(raw))
		if !cp.ok {
			continue // 无 frontmatter 的 md 视为普通文件，不归本工具管
		}
		base := cp.values["base"]
		if base == "" {
			continue // 普通 agent（非副本），sync 不碰
		}
		if !ValidName(base) {
			res.Skipped = append(res.Skipped, stem) // base 非法（含路径穿越）不追
			continue
		}
		model, thought := cp.values["model"], cp.values["thoughtLevel"]
		if model == "" || thought == "" {
			res.Skipped = append(res.Skipped, stem) // 两键须成对，缺一不猜
			continue
		}
		srcPath := Path(agentsDir, base)
		srcRaw, serr := os.ReadFile(srcPath)
		if serr != nil {
			if os.IsNotExist(serr) {
				res.Skipped = append(res.Skipped, stem)
				continue
			}
			return res, fmt.Errorf("读源 %s: %w", srcPath, serr)
		}
		srcFM := parseFrontmatter(string(srcRaw))
		if !srcFM.ok {
			res.Skipped = append(res.Skipped, stem)
			continue
		}
		name := cp.values["name"]
		if name == "" {
			name = stem
		}
		content := composeFrontmatter(cp, name, base, model, thought, srcFM.otherLines()) + srcFM.body()
		if content == string(raw) {
			continue // 逐字节相同=幂等，不写不备份
		}
		res.Changed = append(res.Changed, stem)
		if opts.DryRun {
			continue
		}
		if backupDir == "" {
			backupDir = filepath.Join(agentsDir, backupPrefix+time.Now().Format("20060102-150405"))
		}
		if err := backupFile(backupDir, copyPath, e.Name(), raw); err != nil {
			return res, err
		}
		if err := writeFileAtomic(copyPath, []byte(content), 0o644); err != nil {
			return res, err
		}
	}
	if opts.DryRun || backupDir == "" {
		return res, nil
	}
	if err := pruneBackups(agentsDir, backupKeep); err != nil {
		return res, err
	}
	return res, nil
}

// AvailableModels 返回 provider_config.json 里
// config.modelConfigRules.providerModelRules[] 的 providerId/modelId 精确
// 组合（去重、排序）。文件缺失或结构异常返回错误（clone 的 model 校验
// fail-closed，绝不代建配置文件）。
func AvailableModels(home string) ([]string, error) {
	p := filepath.Join(home, ".zcode", "v2", "provider_config.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("provider_config.json 不存在（%s），无法校验 model: %w", p, err)
		}
		return nil, fmt.Errorf("读 %s: %w", p, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if derr := dec.Decode(&doc); derr != nil {
		return nil, fmt.Errorf("%s 非法 JSON: %w", p, derr)
	}
	cfg, ok := doc["config"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s 结构异常: config 不是对象", p)
	}
	mcr, ok := cfg["modelConfigRules"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s 结构异常: config.modelConfigRules 不是对象", p)
	}
	arr, ok := mcr["providerModelRules"].([]any)
	if !ok {
		return nil, fmt.Errorf("%s 结构异常: config.modelConfigRules.providerModelRules 不是数组", p)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, el := range arr {
		m, ok := el.(map[string]any)
		if !ok {
			continue
		}
		pid, _ := m["providerId"].(string)
		mid, _ := m["modelId"].(string)
		pid, mid = strings.TrimSpace(pid), strings.TrimSpace(mid)
		if pid == "" || mid == "" {
			continue
		}
		id := pid + "/" + mid
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// normName 去掉可选 .md 后缀并按名字白名单校验（kind 只用于报错措辞）。
func normName(kind, arg string) (string, error) {
	name := strings.TrimSuffix(arg, ".md")
	if !ValidName(name) {
		return "", fmt.Errorf("%w: %s名 %q 非法（只允许 ^[A-Za-z0-9_-]{1,64}$ 的直下 <name>.md）",
			ErrInvalid, kind, arg)
	}
	return name, nil
}

// validateToken 拒绝会让 frontmatter 行语义崩坏的取值（空白/换行/行首
// 引号或 # 会被解析成注释或引号串）。
func validateToken(kind, v string) error {
	if strings.ContainsAny(v, " \t\r\n") {
		return fmt.Errorf("%w: %s 值 %q 含空白（frontmatter 单行键值禁空白）", ErrInvalid, kind, v)
	}
	switch v[0] {
	case '#', '"', '\'':
		return fmt.Errorf("%w: %s 值 %q 以 %q 开头（会被 frontmatter 解析成注释/引号）", ErrInvalid, kind, v, v[0])
	}
	return nil
}

// containsString 是 slices.Contains 的本地等价（避免仅为单点引入依赖语义
// 差异；模型组合数上限极小，线性扫描足够）。
func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// frontmatter 是首个 --- 区间的行式视图：
//   - lines：全文按行切分且保留每行行尾（末行可无行尾）；
//   - [start,end)：键值行区间，lines[0] 是开启围栏，lines[end] 是闭合围栏；
//   - values：零缩进键 → 值（首个出现为准）；
//   - eol：闭合围栏行尾（缺省 LF），供插入行兜底。
type frontmatter struct {
	lines  []string
	start  int
	end    int
	ok     bool
	values map[string]string
	eol    string
}

// parseFrontmatter 行式解析首个 --- 区间（无区间→ok=false，values 为空）。
func parseFrontmatter(s string) frontmatter {
	lines := splitKeepEnds(s)
	start, end, ok := frontmatterRange(lines)
	fm := frontmatter{lines: lines, start: start, end: end, ok: ok, values: map[string]string{}, eol: "\n"}
	if !ok {
		return fm
	}
	for i := start; i < end; i++ {
		k := fmKey(lines[i])
		if k == "" {
			continue
		}
		if _, seen := fm.values[k]; !seen {
			fm.values[k] = fmValue(lines[i])
		}
	}
	if e := lineEOL(lines[end]); e != "" {
		fm.eol = e
	}
	return fm
}

// body 返回闭合围栏之后的原文（逐字节）。
func (fm frontmatter) body() string { return strings.Join(fm.lines[fm.end+1:], "") }

// otherLines 返回除 name/base/model/thoughtLevel 外的 frontmatter 行原文
// （去掉行尾，含缩进续行/注释，按源顺序；调用方按目标行尾风格重拼）。
func (fm frontmatter) otherLines() []string {
	out := []string{}
	if !fm.ok {
		return out
	}
	for i := fm.start; i < fm.end; i++ {
		switch fmKey(fm.lines[i]) {
		case "name", "base", "model", "thoughtLevel":
			continue
		}
		out = append(out, trimEOL(fm.lines[i]))
	}
	return out
}

// composeFrontmatter 按固定键序重组 frontmatter：
// 开启围栏原文 + name + base + extra（源其余键，按源顺序）+ model +
// thoughtLevel + 闭合围栏原文。围栏行原样保留（含 BOM/空白），插入行行尾
// 跟随 fm 的首个既有键行，回落到闭合围栏行尾。
func composeFrontmatter(fm frontmatter, name, base, model, thought string, extra []string) string {
	eol := fm.eol
	for i := fm.start; i < fm.end; i++ {
		if fmKey(fm.lines[i]) == "" {
			continue
		}
		if e := lineEOL(fm.lines[i]); e != "" {
			eol = e
			break
		}
	}
	var b strings.Builder
	b.WriteString(fm.lines[0])
	b.WriteString("name: " + name + eol)
	b.WriteString("base: " + base + eol)
	for _, l := range extra {
		b.WriteString(l)
		b.WriteString(eol)
	}
	b.WriteString("model: " + model + eol)
	b.WriteString("thoughtLevel: " + thought + eol)
	b.WriteString(fm.lines[fm.end])
	return b.String()
}

// splitKeepEnds 按行切分且保留每行行尾（\r\n / \n / 末行无尾），保证未
// 触碰行逐字节不变（CRLF 文件恒 CRLF）。
func splitKeepEnds(s string) []string {
	var out []string
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

// trimEOL 去掉行尾（保留行内内容原样）。
func trimEOL(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}

// lineEOL 返回行尾（空=末行无行尾）。
func lineEOL(line string) string {
	if strings.HasSuffix(line, "\r\n") {
		return "\r\n"
	}
	if strings.HasSuffix(line, "\n") {
		return "\n"
	}
	return ""
}

// isFenceLine 判 --- 围栏行（容忍 BOM/首尾空白，与 ZCode 的
// splitMarkdownFrontmatter trim 判据一致）。
func isFenceLine(line string) bool {
	body := strings.TrimSpace(strings.TrimPrefix(trimEOL(line), "\uFEFF"))
	return body == "---"
}

// frontmatterRange 返回首个 --- 区间的内容行区间 [start,end)：
// lines[0] 是开启围栏，lines[end] 是闭合围栏。
func frontmatterRange(lines []string) (start, end int, ok bool) {
	if len(lines) == 0 || !isFenceLine(lines[0]) {
		return 0, 0, false
	}
	for j := 1; j < len(lines); j++ {
		if isFenceLine(lines[j]) {
			return 1, j, true
		}
	}
	return 0, 0, false
}

// fmKey 返回零缩进 frontmatter 键名；缩进行/无冒号行/空键返回空串——
// 只识别直接键，缩进续行按原文保留不解释。
func fmKey(line string) string {
	body := trimEOL(line)
	if body == "" || strings.HasPrefix(body, " ") || strings.HasPrefix(body, "\t") {
		return ""
	}
	idx := strings.IndexByte(body, ':')
	if idx <= 0 {
		return ""
	}
	return strings.TrimSpace(body[:idx])
}

// fmValue 取行内值（去首尾空白、去行内注释、去成对引号）。
func fmValue(line string) string {
	body := trimEOL(line)
	idx := strings.IndexByte(body, ':')
	if idx < 0 {
		return ""
	}
	v := strings.TrimSpace(body[idx+1:])
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	} else if i := strings.Index(v, "\t#"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		v = v[1 : len(v)-1]
	}
	return v
}

// writeFileAtomic 同目录临时文件写全量 → fsync → rename 替换（多 serve
// 并发启动时靠 rename 的原子性保证读者不看到半成品）。已存在文件的权限位
// 沿用原文件（CreateTemp 恒 0600）。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 成功后为无操作；失败路径兜底清理
	if info, serr := os.Stat(path); serr == nil {
		perm = info.Mode().Perm()
	}
	if cerr := f.Chmod(perm); cerr != nil {
		f.Close()
		return fmt.Errorf("设置临时文件权限: %w", cerr)
	}
	if _, werr := f.Write(data); werr != nil {
		f.Close()
		return fmt.Errorf("写临时文件: %w", werr)
	}
	if serr := f.Sync(); serr != nil {
		f.Close()
		return fmt.Errorf("fsync 临时文件: %w", serr)
	}
	if cerr := f.Close(); cerr != nil {
		return fmt.Errorf("关闭临时文件: %w", cerr)
	}
	if rerr := os.Rename(tmp, path); rerr != nil {
		return fmt.Errorf("原子替换 %s: %w", path, rerr)
	}
	return nil
}

// backupFile 把被覆盖前的原文落进本次 sync 的备份目录（同目录同权位）。
func backupFile(backupDir, srcPath, name string, raw []byte) error {
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return fmt.Errorf("创建备份目录 %s: %w", backupDir, err)
	}
	perm := os.FileMode(0o644)
	if info, err := os.Stat(srcPath); err == nil {
		perm = info.Mode().Perm()
	}
	dst := filepath.Join(backupDir, name)
	if err := os.WriteFile(dst, raw, perm); err != nil {
		return fmt.Errorf("备份 %s → %s: %w", srcPath, dst, err)
	}
	return nil
}

// pruneBackups 滚动保留最近 keep 个 backup-sync-* 目录（目录名时间戳
// 字典序=时序）；非本前缀目录一律不动。
func pruneBackups(agentsDir string, keep int) error {
	ents, err := os.ReadDir(agentsDir)
	if err != nil {
		return fmt.Errorf("读 agent 目录 %s: %w", agentsDir, err)
	}
	dirs := []string{}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), backupPrefix) {
			continue
		}
		dirs = append(dirs, e.Name())
	}
	sort.Strings(dirs)
	for len(dirs) > keep {
		name := dirs[0]
		dirs = dirs[1:]
		if rerr := os.RemoveAll(filepath.Join(agentsDir, name)); rerr != nil {
			return fmt.Errorf("清理旧备份 %s: %w", name, rerr)
		}
	}
	return nil
}
