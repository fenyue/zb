// 敏感面自动提醒源（posttool 第五源，2026-12-10）——主会话每次
// `git commit` 后比对提交文件清单与仓库根 `.zb/sensitive-paths.txt`，
// 命中即经 posttool 聚合器注入「先派 tester（找茬）做破坏性测试」提醒。
//
// 背景：纯文字条款（AGENTS/记忆）遵循率 5~40%，实测不足以让主代理记得
// 对安全敏感/核心改动派找茬；子代理无 hook（2026-11-03 定案），触发点只能
// 放在主会话的提交动作上。本源不阻断、不参与权限判定，只产提醒。
//
// 契约（与 posttool 其余源一致）：
//   - 仅 tool_name=Bash 且命令含 git 执行词（sensitiveGitWordRE）时进入；
//     其余工具/命令零 IO 早退（每次 Bash 都起 git 会拖慢每个命令）。
//     放宽后 `git status` 等非提交命令也会进源并多跑一次 GitRecentCommits，
//     但是否提醒仍由「时效窗内提交 + sha 去重」判定，不会误报。
//   - stdout 单行 JSON {"additionalContext":"..."}，无命中零输出；退出码恒 0。
//   - 清单文件不存在=功能关闭（其他项目零影响）；读取/解析/git/留痕任何
//     异常均静默 fail-open，绝不拖垮 posttool 聚合输出（非法排除条目同样
//     静默忽略，只由 zb sensitive check 报告）。
//
// 已知边界（记录不修）：仓库根按 payload.cwd 上探，`git -C <别的仓库>
// commit` / `cd <别的仓库> && git commit` 会核对错仓库；时效窗内超过
// sensitiveMaxCommits 笔提交时只核对最新几笔（更早的漏报）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"zb/internal/ledger"
)

const (
	// sensitiveListDir/Name 清单位置：<仓库根>/.zb/sensitive-paths.txt。
	sensitiveListDir  = ".zb"
	sensitiveListName = "sensitive-paths.txt"
	// sensitiveListMaxBytes 清单读取上限：超限整体忽略（不可信输入解析须有
	// 大小上限，防超大文件拖慢每次提交后的 hook）。
	sensitiveListMaxBytes = 64 << 10
	// sensitiveGitBudget 本源所有 git 调用共享的单一总预算（2026-12-10 R2，
	// D5）：不再每次调用各自 0.8s（最坏 6 次≈4.8s），改为一个截止时间下
	// 顺序取数；剩余预算耗尽即停止后续 git 调用并返回已有结果。与 ledger
	// 源的 2.5s 预算共享同一个 5000ms hook 注册上限（2.5+1.2+其余≈4.0s）。
	sensitiveGitBudget = 1200 * time.Millisecond
	// sensitiveMaxCommits 时效窗内最多核对最近 5 笔提交：连打多笔远超此数
	// 的形态罕见；更多时只核对最新几笔（更早的漏报，防 git 调用次数无上界）。
	sensitiveMaxCommits = 5
	// sensitiveHitsTailBytes 按 sha 去重时只读留痕文件尾部 64KiB，不把整份
	// 历史读进内存；起点可能落在一行中间，读后丢首个残行。
	sensitiveHitsTailBytes = 64 << 10
	// sensitiveHitsMaxLineBytes 留痕单行读取上限：历史版本可能写出 >64KiB 的
	// 单条记录（D4 前未截断 files），尾读丢首残行会整条丢失；去重/末行修复
	// 时按此上限完整读最后一行（新写入已截断到 20 个文件，远小于该值）。
	sensitiveHitsMaxLineBytes = 1 << 20
	// sensitiveMaxListed 提醒文案最多列出的命中文件数，超出以「…等 N 个」截断。
	// 留痕 files 也截断到同一上限，保证单条记录远小于尾读窗口（D4）。
	sensitiveMaxListed = 20
	// sensitiveHitsFile 命中留痕文件名（放数据根，与 guard-hits.jsonl 同级）。
	sensitiveHitsFile = "sensitive-hits.jsonl"
)

// sensitiveSurfaceInput 本源关心的 payload 字段（cwd 取法与
// recordLedgerCommit 同款）。
type sensitiveSurfaceInput struct {
	Cwd string
}

// sensitiveGitWordRE 判定命令文本里出现 git 执行词：词边界（前后非
// [a-z0-9_]）排除 digital/legit/gitignore 等包含词；同时覆盖 git、git.exe、
// 绝对路径（/usr/bin/git）与 bash -c "git commit" 引号形态。只看是否有 git
// 执行词而非是否真是提交——进源后仍由时效窗提交 + sha 去重决定提醒。
var sensitiveGitWordRE = regexp.MustCompile(`(?i)(^|[^a-z0-9_])git(\.exe)?([^a-z0-9_]|$)`)

// parseSensitiveSurfaceInput 纯内存解析并做触发判定：tool_name=Bash、
// cwd 非空、命令含 git 执行词三条件缺一即 ok=false（零 IO）。
func parseSensitiveSurfaceInput(raw []byte) (sensitiveSurfaceInput, bool) {
	var p struct {
		ToolName  string `json:"tool_name"`
		Cwd       string `json:"cwd"`
		ToolInput struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return sensitiveSurfaceInput{}, false
	}
	if p.ToolName != "Bash" || strings.TrimSpace(p.Cwd) == "" {
		return sensitiveSurfaceInput{}, false
	}
	if !sensitiveGitWordRE.MatchString(p.ToolInput.Command) {
		return sensitiveSurfaceInput{}, false
	}
	return sensitiveSurfaceInput{Cwd: p.Cwd}, true
}

// isSensitiveSurfaceCandidate posttool 调用面预判：只有真可能命中的提交
// 才进入本源（dualdispatch 同款零 IO 早退范式）。
func isSensitiveSurfaceCandidate(raw []byte) bool {
	_, ok := parseSensitiveSurfaceInput(raw)
	return ok
}

// sensitiveGitOutput 本源 git 单一出口：按调用方传入的剩余总预算设截止时间，
// 失败/超时返回空（调用方视同无数据，fail-open）。
func sensitiveGitOutput(dir string, budget time.Duration, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	full := append([]string{"-C", dir}, args...)
	out, err := exec.CommandContext(ctx, "git", full...).CombinedOutput()
	if err != nil {
		return ""
	}
	return string(out)
}

// gitCommitFiles 单笔提交的文件清单：--root 覆盖首笔提交（无父），-m 覆盖
// merge 提交（逐父 diff；不带 -m 时 merge 输出为空）。-z 关闭路径引用/转义
// （core.quotepath 默认 true 会把非 ASCII/引号/控制字符输出成带引号八进制），
// 输出按 NUL 切分即可还原原始路径；不去 trim（文件名可含尾随空格/换行）。
func gitCommitFiles(dir, sha string, budget time.Duration) []string {
	out := sensitiveGitOutput(dir, budget,
		"diff-tree", "--root", "-m", "--no-commit-id", "--name-only", "-r", "-z", sha, "--")
	if out == "" {
		return nil
	}
	seen := make(map[string]bool)
	var files []string
	for _, name := range strings.Split(out, "\x00") {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		files = append(files, name)
	}
	return files
}

// normalizeSurfacePath 匹配口径归一：trim、反斜杠转正斜杠、小写、去首尾
// "/" 与开头的 "./"。提交路径与清单条目共用同一口径。
func normalizeSurfacePath(p string) string {
	p = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
	p = strings.TrimPrefix(p, "./")
	return strings.Trim(p, "/")
}

// isUnsafeSensitiveEntry 清单条目逃逸检测：绝对路径（`/`、UNC `\` 开头、
// 盘符）或含 `..` 路径段一律忽略——清单属不可信输入，条目不得指向仓库根外。
func isUnsafeSensitiveEntry(entry string) bool {
	if entry == "" {
		return true
	}
	if strings.HasPrefix(entry, "/") || strings.HasPrefix(entry, `\`) {
		return true
	}
	if len(entry) >= 2 && entry[1] == ':' {
		c := entry[0]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true // 盘符（含 C:foo 盘相对形态）
		}
	}
	for _, seg := range strings.FieldsFunc(entry, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// sensitiveExclusion 单条排除规则：`!<目录>/` 目录前缀（Dir）或 `!*<后缀>`
// 路径后缀（Suffix，IsSuffix=true）。Raw 保留原文供告警/自检展示。
type sensitiveExclusion struct {
	Raw      string
	Dir      string
	Suffix   string
	IsSuffix bool
}

// matches 归一后的提交路径是否被本条排除：目录条目自身与其下所有文件命中；
// 后缀条目按不区分大小写（归一已小写）的 HasSuffix 判定。
func (ex sensitiveExclusion) matches(norm string) bool {
	if ex.IsSuffix {
		return ex.Suffix != "" && strings.HasSuffix(norm, ex.Suffix)
	}
	return ex.Dir != "" && (norm == ex.Dir || strings.HasPrefix(norm, ex.Dir+"/"))
}

// sensitiveList 清单解析结果：正向条目 + 排除条目 + 非法排除条目告警文案。
// IncludeRaw 与 Includes 一一对应（未归一的原始条目，仅供 zb sensitive
// check 在大小写敏感文件系统上按原样核对存在性）；WarningRaw 与 Warnings
// 一一对应（被拒绝的非法排除条目原文，供 check 逐条展示）。
type sensitiveList struct {
	Includes   []string
	IncludeRaw []string
	Excludes   []sensitiveExclusion
	Warnings   []string
	WarningRaw []string
}

// parseSensitiveExclusion 解析单条排除（line 以 `!` 开头）：只支持
// `!<目录>/` 与 `!*<后缀>` 两类；`!` 后为空、其它形态、带 `*` 又带尾
// 斜杠（如 `!*.go/`，归一后会退化成危险宽后缀）、绝对路径/含 `..` 均
// 返回告警文案（调用方忽略该条；非法条目只由 zb sensitive check 报告）。
func parseSensitiveExclusion(line string) (sensitiveExclusion, string) {
	raw := line
	body := strings.TrimSpace(strings.TrimPrefix(line, "!"))
	if body == "" {
		return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（! 后为空）", raw)
	}
	if strings.HasPrefix(body, "*") {
		// 形态判定必须先于归一：normalizeSurfacePath 的 Trim(p, "/") 会把
		// `!*.go/` 静默变成后缀 .go，排除全部生产 Go（2026-12-10 D1）。
		// 带 * 的后缀条目以路径分隔符结尾只可能是笔误，告警并忽略。
		if strings.HasSuffix(strings.ReplaceAll(body, `\`, "/"), "/") {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（带 * 的后缀形态不得以 / 结尾，疑似笔误）", raw)
		}
		suffix := strings.TrimSpace(strings.TrimPrefix(body, "*"))
		if suffix == "" {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（* 后为空）", raw)
		}
		if isUnsafeSensitiveEntry(suffix) {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（后缀不得为绝对路径或含 ..）", raw)
		}
		norm := normalizeSurfacePath(suffix)
		if norm == "" {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（后缀为空）", raw)
		}
		return sensitiveExclusion{Raw: raw, Suffix: norm, IsSuffix: true}, ""
	}
	if strings.HasSuffix(body, "/") {
		dir := strings.TrimSpace(strings.TrimSuffix(body, "/"))
		if dir == "" {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（目录为空）", raw)
		}
		if isUnsafeSensitiveEntry(dir) {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（目录不得为绝对路径或含 ..）", raw)
		}
		norm := normalizeSurfacePath(dir)
		if norm == "" {
			return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（目录为空）", raw)
		}
		return sensitiveExclusion{Raw: raw, Dir: norm}, ""
	}
	return sensitiveExclusion{}, fmt.Sprintf("敏感面清单：忽略非法排除条目 %q（只支持 !<目录>/ 与 !*<后缀> 两形态）", raw)
}

// parseSensitiveList 解析清单正文：剥 BOM、一行一条、`#` 整行注释、空行忽略；
// `!` 开头为排除（非法条目忽略并记入 Warnings）；其余为正向条目，不安全
// （绝对路径/`..`）忽略。顺序保留供匹配。
func parseSensitiveList(content []byte) sensitiveList {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	var out sensitiveList
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "!") {
			ex, warn := parseSensitiveExclusion(line)
			if warn != "" {
				out.Warnings = append(out.Warnings, warn)
				out.WarningRaw = append(out.WarningRaw, line)
				continue
			}
			out.Excludes = append(out.Excludes, ex)
			continue
		}
		if isUnsafeSensitiveEntry(line) {
			continue
		}
		if norm := normalizeSurfacePath(line); norm != "" {
			out.Includes = append(out.Includes, norm)
			out.IncludeRaw = append(out.IncludeRaw, line)
		}
	}
	return out
}

// parseSensitivePaths 仅测试兼容用：只返回正向条目（生产走
// parseSensitiveList，含排除项）。
func parseSensitivePaths(content []byte) []string {
	return parseSensitiveList(content).Includes
}

// loadSensitiveList 读 <repoRoot>/.zb/sensitive-paths.txt 并解析（含排除项）。
// 文件不存在/读错/超 64KiB 返回 ok=false=功能关闭（fail-open；超限整体忽略
// 而非截断，避免半份清单造成选择性命中）。
func loadSensitiveList(repoRoot string) (sensitiveList, bool) {
	path := filepath.Join(repoRoot, sensitiveListDir, sensitiveListName)
	f, err := os.Open(path)
	if err != nil {
		return sensitiveList{}, false
	}
	defer func() {
		// 只读失败不回滚已解析结果；关闭错误同样无补救动作（fail-open）。
		_ = f.Close()
	}()
	content, err := io.ReadAll(io.LimitReader(f, sensitiveListMaxBytes+1))
	if err != nil || len(content) > sensitiveListMaxBytes {
		return sensitiveList{}, false
	}
	return parseSensitiveList(content), true
}

// loadSensitivePaths 仅测试兼容用：只返回正向条目（生产走
// loadSensitiveList，含排除项）；清单不可读时 nil。
func loadSensitivePaths(repoRoot string) []string {
	list, ok := loadSensitiveList(repoRoot)
	if !ok {
		return nil
	}
	return list.Includes
}

// matchSensitiveFiles 仅测试兼容用：无排除规则的求交（生产走
// matchSensitiveFilesWithExcludes，排除优先）。
func matchSensitiveFiles(files, entries []string) []string {
	return matchSensitiveFilesWithExcludes(files, entries, nil)
}

// matchSensitiveFilesWithExcludes 提交文件清单与条目求交：归一后 path==entry
// （文件）或以 entry+"/" 为前缀（目录）为正向命中；命中任一排除即排除
// （排除优先于正向）。提交路径以 `../` 开头（仓库根之外）不参与匹配。返回
// 命中的原始提交路径（保持 git 输出形态，便于文案展示）。
func matchSensitiveFilesWithExcludes(files, entries []string, excludes []sensitiveExclusion) []string {
	if len(files) == 0 || len(entries) == 0 {
		return nil
	}
	var matched []string
	for _, f := range files {
		norm := normalizeSurfacePath(f)
		if norm == "" || norm == ".." || strings.HasPrefix(norm, "../") {
			continue
		}
		hit := false
		for _, e := range entries {
			if norm == e || strings.HasPrefix(norm, e+"/") {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		excluded := false
		for _, ex := range excludes {
			if ex.matches(norm) {
				excluded = true
				break
			}
		}
		if !excluded {
			matched = append(matched, f)
		}
	}
	return matched
}

// sensitiveHit 一次提醒涉及的提交与命中文件（sha 用于去重与文案短 sha）。
type sensitiveHit struct {
	SHA   string
	Files []string
}

// sensitiveSurfaceMessage 提醒文案：逐笔列出命中提交的短 sha 与文件（文件
// 总数最多 20 条），点明派 tester 做破坏性测试、问题退回作者、结果记入
// task 计划；不写恐吓措辞。
func sensitiveSurfaceMessage(hits []sensitiveHit) string {
	total := 0
	for _, h := range hits {
		total += len(h.Files)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "敏感面提醒：本次提交命中敏感面（%d 笔提交，%d 个文件）：\n", len(hits), total)
	listed := 0
	for _, h := range hits {
		short := h.SHA
		if len(short) > 7 {
			short = short[:7]
		}
		fmt.Fprintf(&b, "提交 %s：\n", short)
		for _, f := range h.Files {
			if listed >= sensitiveMaxListed {
				break
			}
			fmt.Fprintf(&b, "- %s\n", f)
			listed++
		}
		if listed >= sensitiveMaxListed {
			break
		}
	}
	if total > sensitiveMaxListed {
		fmt.Fprintf(&b, "…等 %d 个\n", total)
	}
	b.WriteString("提交后先派 tester（找茬）代理对本批敏感面改动做破坏性测试（目标是把它打破，不是确认它能跑）；找到的问题退回作者修；结果记入 task 计划文件。")
	return b.String()
}

// lastHitsLine 返回留痕文件最后一条记录（去结尾换行）及其起始偏移；单行
// 超过 sensitiveHitsMaxLineBytes 或读取失败返回 ok=false。供末行修复（D2）
// 与历史超长记录去重（D4）共用。
func lastHitsLine(f *os.File, size int64) (line []byte, start int64, ok bool) {
	if size <= 0 {
		return nil, 0, false
	}
	n := size
	if n > sensitiveHitsMaxLineBytes {
		n = sensitiveHitsMaxLineBytes
	}
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, size-n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, false
	}
	buf = buf[:got]
	base := size - int64(got)
	end := len(buf)
	if end > 0 && buf[end-1] == '\n' {
		end-- // 文件以换行收尾：最后一条记录在倒数第二行
	}
	if end == 0 {
		return nil, 0, false
	}
	if i := bytes.LastIndexByte(buf[:end], '\n'); i >= 0 {
		return buf[i+1 : end], base + int64(i) + 1, true
	}
	if base > 0 {
		return nil, 0, false // 行首超出读取上限：不猜截断点
	}
	return buf[:end], 0, true
}

// repairHitsTail 追加前修复文件尾（D2）：末字节非换行时，完整 JSON 末行补
// 换行；非法残行回退到最后一个换行丢弃——否则新记录会与残行熔断成非法行，
// 既污染留痕又让去重失效。末行超读取上限时按「补换行」兜底（至少不熔断）。
func repairHitsTail(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	size := fi.Size()
	if size == 0 {
		return f.Close()
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		_ = f.Close()
		return err
	}
	if last[0] == '\n' {
		return f.Close()
	}
	tail, start, ok := lastHitsLine(f, size)
	if ok && !json.Valid(tail) {
		// 非法残行：回退到最后一个换行，丢弃残缺段（D2 原断言要求留痕里
		// 不残留非法行）。
		if err := f.Truncate(start); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	// 完整但无换行的末行 / 超上限末行：补换行防熔断。
	if _, err := f.WriteAt([]byte("\n"), size); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// appendSensitiveHit 命中留痕追加一行 JSON（json.Marshal 生成，禁手拼）。
// 先修复文件尾，再用 O_APPEND 写整行（保留并发追加不互相覆盖的旧语义）。
func appendSensitiveHit(dataRoot, root, sha string, files []string) error {
	if strings.TrimSpace(dataRoot) == "" {
		return fmt.Errorf("数据根为空")
	}
	line, err := json.Marshal(struct {
		Time   string   `json:"time"`
		Root   string   `json:"root"`
		Commit string   `json:"commit"`
		Files  []string `json:"files"`
	}{
		Time:   time.Now().Format(time.RFC3339),
		Root:   root,
		Commit: sha,
		Files:  files,
	})
	if err != nil {
		return err
	}
	path := filepath.Join(dataRoot, sensitiveHitsFile)
	if err := repairHitsTail(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		// 写失败优先上抛；关闭错误无补救价值（文件句柄随进程回收）。
		_ = f.Close()
		return err
	}
	return f.Close()
}

// loadSensitiveHitSHAs 读留痕尾部（<=64KiB）已记录的提交 sha 集合，并额外
// 完整解析最后一行（可能单行超尾读窗口，D4 前的历史记录）。文件不存在/
// 读错 fail-open 返回已解析部分（宁多提醒一次）；截断窗口首个残行丢弃。
func loadSensitiveHitSHAs(dataRoot string) map[string]bool {
	if strings.TrimSpace(dataRoot) == "" {
		return nil
	}
	f, err := os.Open(filepath.Join(dataRoot, sensitiveHitsFile))
	if err != nil {
		return nil
	}
	defer func() {
		// 只读失败不回滚已解析结果；关闭错误同样无补救动作（fail-open）。
		_ = f.Close()
	}()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	size := fi.Size()
	truncated := false
	if size > sensitiveHitsTailBytes {
		if _, err := f.Seek(size-sensitiveHitsTailBytes, io.SeekStart); err != nil {
			return nil
		}
		truncated = true
	}
	data, err := io.ReadAll(io.LimitReader(f, sensitiveHitsTailBytes))
	if err != nil {
		return nil
	}
	if truncated {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil // 整窗落在一条超长记录内：交给 lastHitsLine 完整读取
		}
	}
	shas := make(map[string]bool)
	add := func(line []byte) {
		if len(bytes.TrimSpace(line)) == 0 {
			return
		}
		var rec struct {
			Commit string `json:"commit"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			return // 容忍历史残留/末行截断
		}
		if rec.Commit != "" {
			shas[rec.Commit] = true
		}
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		add(line)
	}
	// D4：最后一条记录可能单行超过尾读窗口（旧版本未截断 files），按行上限
	// 完整读取补解析，否则整条记录丢失、同 sha 重复提醒。
	if line, _, ok := lastHitsLine(f, size); ok {
		add(line)
	}
	return shas
}

// recordSensitiveHits 命中留痕（fail-open）：逐笔追加，写失败静默，提示是
// 本源唯一职责，留痕仅供后续量度与同 sha 去重。files 截断到与文案同一上限
// （D4）：保证单条记录远小于 64KiB 尾读窗口，整条记录不会因丢首残行丢失。
func recordSensitiveHits(dataRoot, root string, hits []sensitiveHit) {
	for _, h := range hits {
		files := h.Files
		if len(files) > sensitiveMaxListed {
			files = files[:sensitiveMaxListed]
		}
		if err := appendSensitiveHit(dataRoot, root, h.SHA, files); err != nil {
			continue // 单笔写失败不影响其余笔与提醒本身
		}
	}
}

// sensitiveSurfaceRun PostToolUse 第五源：取时效窗（FreshWindow）内提交，
// 逐笔匹配敏感面 → 单行 additionalContext + 数据根留痕；同 sha 已留痕则
// 不再提醒。匹配=正向命中且未命中排除（排除优先）。全程 fail-open 恒
// exit 0；非法排除条目静默忽略（只由 zb sensitive check 报告，避免每次含
// git 的 Bash 重复刷屏）。清单先于 git 读取：文件不存在/无正向条目时不
// 启动任何 git 进程（仍有 .git 上探与清单 open）。所有 git 调用共享单一
// 总预算（sensitiveGitBudget）：剩余预算耗尽即停止后续调用并返回已有结果。
func sensitiveSurfaceRun(raw []byte, stdout io.Writer, dataRoot string) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open：本源故障不影响 posttool 聚合输出
		}
	}()
	in, ok := parseSensitiveSurfaceInput(raw)
	if !ok {
		return 0
	}
	root := gitRootUpward(in.Cwd)
	list, ok := loadSensitiveList(root)
	if !ok {
		return 0 // 清单缺失/不可读=功能关闭，不启动任何 git 进程
	}
	if len(list.Includes) == 0 {
		return 0 // 无正向条目=功能关闭；同样不启动任何 git 进程
	}
	deadline := time.Now().Add(sensitiveGitBudget)
	remaining := func() time.Duration { return time.Until(deadline) }
	rem := remaining()
	if rem <= 0 {
		return 0
	}
	commits, err := ledger.GitRecentCommits(root, time.Now().Add(-ledger.FreshWindow), rem)
	if err != nil || len(commits) == 0 {
		return 0
	}
	if len(commits) > sensitiveMaxCommits {
		commits = commits[:sensitiveMaxCommits]
	}
	seen := loadSensitiveHitSHAs(dataRoot)
	var hits []sensitiveHit
	for _, c := range commits {
		if seen[c.SHA] {
			continue // 同一 sha 已提醒并留痕：不重复提醒
		}
		rem := remaining()
		if rem <= 0 {
			break // 总预算耗尽：停止后续 git，返回已收集的命中
		}
		if matched := matchSensitiveFilesWithExcludes(gitCommitFiles(root, c.SHA, rem), list.Includes, list.Excludes); len(matched) > 0 {
			hits = append(hits, sensitiveHit{SHA: c.SHA, Files: matched})
		}
	}
	if len(hits) == 0 {
		return 0
	}
	recordSensitiveHits(dataRoot, root, hits)
	js, err := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{sensitiveSurfaceMessage(hits)})
	if err != nil {
		return 0
	}
	fmt.Fprintln(stdout, string(js))
	return 0
}
