// tools.go：impl agent 最小工具集五件套（设计终态 C.2）：
//
//   - read_file：读文本（UTF-8 容错、超 256KB 截断保头部、敏感文件黑名单禁读）；
//   - write_file：AllowWrite 白名单沙箱内原子写（临时文件+rename）；
//   - edit_file：锚点替换（唯一性校验）+同 write_file 沙箱；
//   - bash：guard 同进程判定（deny/ask 拒绝并留痕——ask 视同 deny，无人
//     值守无用户可问；连续 deny 达 3 次熔断，Aborted() 供 T6 标 failed）；
//     guard 通过后另有敏感路径扫描，读类命令引用敏感文件视同 deny；
//   - glob：filepath.Glob 封装（≤200 条，相对 pattern 以 WorkDir 为基）。
//
// 红线（领域致命项 2/6）：key 永不进模型上下文（read_file 敏感黑名单，
// fail-closed 宁可误拒）；impl 越权面=写沙箱+guard deny+连续 deny 中断。
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"zb/internal/guard"
)

// 工具层定量上限（防 token 轰炸与失控面）。
const (
	maxReadBytes            = 256 << 10         // read_file 截断上限 256KB
	maxBashOutBytes         = 16 << 10          // bash 输出尾部保留 16KB
	maxGlobResults          = 200               // glob 结果上限
	defaultBashTimeout      = 300 * time.Second // go build 需要的余量
	guardDenyAbortThreshold = 3                 // 连续 deny 熔断阈值
)

// utf8Replacement 非法 UTF-8 字节的容错替换（读侧容错，模型可见 U+FFFD）。
const utf8Replacement = "\uFFFD"

// ToolConfig 是 NewTools 的构造契约（T6 按此组装）。
//
// DataDir 语义钉死：zkb 数据根=guard-rules.json 与 guard-hits.jsonl 所在
// 目录（如 <data-dir>）。注意 CLI hook 的 --data 是其下 db/ 子目录，
// 两者差一级——传错级 LoadRules 读不到规则文件即 fail-closed 拒绝一切
// bash（无人值守宁可拒跑，与交互会话的 fail-open 取向相反）。
type ToolConfig struct {
	WorkDir     string        // bash cwd 与相对路径解析基；写沙箱成员之一
	AllowWrite  []string      // 写沙箱白名单根（绝对路径：repo/agents/skills/workdir）
	ProjectRoot string        // guard Analyze 的项目根（白名单基准）；空=guard 放行一切（guard 自身 fail-open 语义）
	DataDir     string        // zkb 数据根（LoadRules/ProtectDirs/留痕路径用）
	TempDirs    []string      // guard 判定 temp 面；nil 时构造期取 guard.EnvTempDirs()
	Shell       string        // bash 命令 shell（空格分隔，如 "cmd /c"/"sh -c"）；空=按 GOOS 缺省；路径含空格不支持
	BashTimeout time.Duration // bash 单命令超时；<=0 用 300s
}

// NewTools 返回五件套与 BashTool 指针（后者供 T6 循环结束后查 Aborted()
// 标 failed——熔断表现为 tool error 不是系统 error，靠此状态位外显）。
func NewTools(cfg ToolConfig) ([]Tool, *BashTool) {
	bash := newBashTool(cfg)
	return []Tool{
		&ReadFileTool{workDir: cfg.WorkDir},
		&WriteFileTool{workDir: cfg.WorkDir, allowWrite: cfg.AllowWrite},
		&EditFileTool{workDir: cfg.WorkDir, allowWrite: cfg.AllowWrite},
		bash,
		&GlobTool{workDir: cfg.WorkDir},
	}, bash
}

// ---- 公共辅助 ----

// resolvePath 相对路径以 base 为基解析并 Clean（模型给的路径形态不可信，
// 统一归一后再做黑名单/沙箱判定，防 ../ 与混杂分隔符绕过）。
func resolvePath(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

// pathEqualFold 沙箱路径比较的大小写策略：Windows FS 大小写不敏感须
// EqualFold；POSIX 大小写敏感，宽松折叠=真实逃逸面（/tmp/A ≠ /tmp/a），
// 故按 GOOS 收紧。
func pathEqualFold(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// withinRoots 判定已 Clean 的 path 是否落在任一白名单根内（根自身，或
// 分隔符边界命中的根下路径——`rootx` 不得伪装成 `root/x` 的前缀）。
func withinRoots(p string, roots []string) bool {
	for _, r := range roots {
		r = filepath.Clean(strings.TrimSpace(r))
		if r == "" {
			continue
		}
		if pathEqualFold(p, r) {
			return true
		}
		if len(p) > len(r) && pathEqualFold(p[:len(r)], r) && os.IsPathSeparator(p[len(r)]) {
			return true
		}
	}
	return false
}

// atomicWrite 临时文件+rename 原子落盘（同 internal/ops 的 atomicWrite 手法
// 复制实现，不跨包 import——agent 不得反向耦合 ops）。崩溃不留半份文件；
// rename 成功后 defer Remove 对已改名路径 ENOENT 无害，失败路径兜底清残。
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// errTool 统一错误结果构造（Content 回模型引导自纠，IsError 标注——单工具
// 失败不杀循环，循环契约见 loop.go）。
func errTool(format string, args ...any) ToolResult {
	return ToolResult{Content: fmt.Sprintf(format, args...), IsError: true}
}

// truncateAtRune 在 n 字节处截断并向前回退对齐 rune 边界（防撕裂多字节
// 中文字符）。
func truncateAtRune(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}
	return b[:n]
}

// tailBytes 取尾部至多 n 字节（对齐 rune 边界+UTF-8 容错），超限prepend
// 截断注明——bash 输出防 token 轰炸。
func tailBytes(b []byte, n int) string {
	if len(b) <= n {
		return strings.ToValidUTF8(string(b), utf8Replacement)
	}
	tail := b[len(b)-n:]
	i := 0
	for i < len(tail) && !utf8.RuneStart(tail[i]) {
		i++
	}
	return "[输出超长，仅保留尾部 " + strconv.Itoa(n>>10) + "KB]\n" +
		strings.ToValidUTF8(string(tail[i:]), utf8Replacement)
}

// ---- read_file ----

// sensitiveNameRe 敏感文件名黑名单（致命项 2：key 禁入模型上下文）。
// 大小写不敏感子串匹配——词边界宽松定案：tokenizer.go 一类误拒可接受
// （fail-closed 方向），漏放 key 不可接受。
var sensitiveNameRe = regexp.MustCompile(`secret|credential|\.env|api[_-]?key|token`)

// isSensitivePath 基名命中黑名单正则，或任一目录段含 secret（项目密钥
// 目录约定 secret/，AGENTS.md 环境硬性约定）。
func isSensitivePath(p string) bool {
	segs := strings.Split(filepath.ToSlash(filepath.Clean(p)), "/")
	for i, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		low := strings.ToLower(seg)
		if i == len(segs)-1 {
			return sensitiveNameRe.MatchString(low)
		}
		if strings.Contains(low, "secret") {
			return true
		}
	}
	return false
}

// ReadFileTool 读文本文件。读不受沙箱限制（impl 需读 repo+agents+skills，
// 可越 WorkDir），越权面由写侧沙箱与 guard 收口；敏感面由黑名单收口。
type ReadFileTool struct{ workDir string }

func (t *ReadFileTool) Name() string { return "read_file" }

func (t *ReadFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "要读取的文件路径（相对路径以工作目录为基）"},
		},
		"required": []string{"path"},
	}
}

func (t *ReadFileTool) Run(_ context.Context, input json.RawMessage) ToolResult {
	var in struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errTool("read_file 入参解析失败: %v", err)
	}
	if strings.TrimSpace(in.Path) == "" {
		return errTool("read_file path 不能为空")
	}
	p := resolvePath(t.workDir, in.Path)
	if isSensitivePath(p) {
		return errTool("敏感文件禁读（密钥/凭据类不进模型上下文）: %s", p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return errTool("读取失败: %v", err)
	}
	if len(b) > maxReadBytes {
		head := truncateAtRune(b, maxReadBytes)
		return ToolResult{Content: strings.ToValidUTF8(string(head), utf8Replacement) +
			fmt.Sprintf("\n\n[文件 %d 字节，超出 %dKB 上限，已截断仅保留头部]", len(b), maxReadBytes>>10)}
	}
	return ToolResult{Content: strings.ToValidUTF8(string(b), utf8Replacement)}
}

// ---- write_file ----

// WriteFileTool 白名单沙箱内原子写：目录自动创建；白名单外 fail-closed
// error 注明允许范围（模型自纠换路径）。相对路径以 WorkDir 为基（WorkDir
// 本身是沙箱成员，相对写落在沙箱内）。
type WriteFileTool struct {
	workDir    string
	allowWrite []string
}

func (t *WriteFileTool) Name() string { return "write_file" }

func (t *WriteFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":    map[string]any{"type": "string", "description": "目标文件路径（必须落在允许写入的目录内，相对路径以工作目录为基）"},
			"content": map[string]any{"type": "string", "description": "文件完整内容（整体覆盖写）"},
		},
		"required": []string{"path", "content"},
	}
}

func (t *WriteFileTool) Run(_ context.Context, input json.RawMessage) ToolResult {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errTool("write_file 入参解析失败: %v", err)
	}
	if strings.TrimSpace(in.Path) == "" {
		return errTool("write_file path 不能为空")
	}
	p := resolvePath(t.workDir, in.Path)
	if !withinRoots(p, t.allowWrite) {
		return errTool("写入被拒（沙箱白名单外）: %s；允许写入的根: %s", p, strings.Join(t.allowWrite, "; "))
	}
	// 沙箱内敏感文件禁写（repo secret/ 等在白名单根内，沙箱拦不住——
	// 黑名单独立收口，防 key 文件被改写/覆盖）。
	if isSensitivePath(p) {
		return errTool("敏感文件禁写（沙箱内的密钥/凭据文件不可改写）: %s", p)
	}
	if err := atomicWrite(p, []byte(in.Content), 0o644); err != nil {
		return errTool("写入失败: %v", err)
	}
	return ToolResult{Content: fmt.Sprintf("已写入 %s（%d 字节）", p, len(in.Content))}
}

// ---- edit_file ----

// EditFileTool 锚点替换：old_string 唯一性校验（0 命中/多命中均 error 列出
// 计数，replace_all=true 除外——防误改多处）；写回同 write_file 沙箱+
// 原子写。错误信息只含计数不含文件内容（黑名单文件的正文不得经错误通道
// 回流模型）。
type EditFileTool struct {
	workDir    string
	allowWrite []string
}

func (t *EditFileTool) Name() string { return "edit_file" }

func (t *EditFileTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path":        map[string]any{"type": "string", "description": "目标文件路径（必须落在允许写入的目录内）"},
			"old_string":  map[string]any{"type": "string", "description": "被替换的锚点文本（在文件中须唯一，除非 replace_all）"},
			"new_string":  map[string]any{"type": "string", "description": "替换后的文本"},
			"replace_all": map[string]any{"type": "boolean", "description": "锚点多处命中时全量替换（默认 false）"},
		},
		"required": []string{"path", "old_string", "new_string"},
	}
}

func (t *EditFileTool) Run(_ context.Context, input json.RawMessage) ToolResult {
	var in struct {
		Path       string `json:"path"`
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errTool("edit_file 入参解析失败: %v", err)
	}
	if strings.TrimSpace(in.Path) == "" {
		return errTool("edit_file path 不能为空")
	}
	if in.OldString == "" {
		return errTool("edit_file old_string 不能为空（空锚点匹配一切，拒绝执行）")
	}
	p := resolvePath(t.workDir, in.Path)
	if !withinRoots(p, t.allowWrite) {
		return errTool("写入被拒（沙箱白名单外）: %s；允许写入的根: %s", p, strings.Join(t.allowWrite, "; "))
	}
	// 沙箱内敏感文件禁写：检查须在 ReadFile 之前（黑名单文件正文不得经
	// 编辑通道读入内存再回流模型）。
	if isSensitivePath(p) {
		return errTool("敏感文件禁写（沙箱内的密钥/凭据文件不可改写）: %s", p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return errTool("读取待编辑文件失败: %v", err)
	}
	content := string(b)
	n := strings.Count(content, in.OldString)
	switch {
	case n == 0:
		return errTool("锚点未命中（0 处）: %s 中找不到 old_string——重读文件核对锚点", p)
	case n > 1 && !in.ReplaceAll:
		return errTool("锚点不唯一（%d 处命中）: 需提供更长锚点或 replace_all=true", n)
	}
	updated := strings.Replace(content, in.OldString, in.NewString, 1)
	if in.ReplaceAll {
		updated = strings.ReplaceAll(content, in.OldString, in.NewString)
	}
	if err := atomicWrite(p, []byte(updated), 0o644); err != nil {
		return errTool("写回失败: %v", err)
	}
	return ToolResult{Content: fmt.Sprintf("已编辑 %s（替换 %d 处）", p, n)}
}

// ---- bash（guard 集成核心） ----

// BashTool 经 guard 判定后执行 shell 命令。规则文件构造期 LoadRules 一次
// 缓存（判定路径零 IO）；加载失败 fail-closed 拒绝一切 bash 并说明——无人
// 值守场景裸奔比拒跑危害大（与交互会话的 fail-open 取向相反，设计终态 C.2）。
// ask 视同 deny；deny/ask 均 RecordHit 留痕（action 如实记，供 /review 围栏
// 区审计）。guard 通过后另有敏感路径扫描（sensitiveCommand）——读类命令
// （type/cat 等）引用敏感文件不被 guard 拦，命中视同 deny（致命项 2 的
// bash 通道收口）。连续 deny 达 3 次熔断：后续 bash 直接 error，Aborted() 外显。
type BashTool struct {
	cfg         ToolConfig
	shellCmd    string   // 可执行文件
	shellArgs   []string // shell 前缀参数（command 作为最后一个参数追加）
	rules       guard.RulesFile
	rulesErr    error
	tempDirs    []string
	protectDirs []string
	hitsPath    string

	mu         sync.Mutex
	denyStreak int
	aborted    bool
}

// defaultShell 按 GOOS 缺省 shell 前缀（命令作为单参数传 shell）。
func defaultShell() string {
	if runtime.GOOS == "windows" {
		return "cmd /c"
	}
	return "sh -c"
}

func newBashTool(cfg ToolConfig) *BashTool {
	shell := strings.TrimSpace(cfg.Shell)
	if shell == "" {
		shell = defaultShell()
	}
	fields := strings.Fields(shell)
	tempDirs := cfg.TempDirs
	if tempDirs == nil {
		tempDirs = guard.EnvTempDirs()
	}
	rules, err := guard.LoadRules(cfg.DataDir) // DataDir 空/文件缺失/坏 JSON 一律 err → fail-closed
	hitsPath := ""
	if cfg.DataDir != "" { // 空 DataDir 不留痕（RecordHit 对空路径 no-op）
		hitsPath = filepath.Join(cfg.DataDir, guard.HitsFile)
	}
	return &BashTool{
		cfg:         cfg,
		shellCmd:    fields[0],
		shellArgs:   fields[1:],
		rules:       rules,
		rulesErr:    err,
		tempDirs:    tempDirs,
		protectDirs: guard.ProtectDirs(cfg.DataDir),
		hitsPath:    hitsPath,
	}
}

func (t *BashTool) Name() string { return "bash" }

func (t *BashTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string", "description": "要执行的 shell 命令（经安全围栏判定，危险命令会被拒绝）"},
		},
		"required": []string{"command"},
	}
}

// Aborted 报告 guard 连续拒绝熔断态。
func (t *BashTool) Aborted() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.aborted
}

// resetStreak 清零连续 deny 计数（allow 与普通错误均清零——「连续」语义；
// 熔断态一旦置位不可逆，本函数不碰 aborted）。
func (t *BashTool) resetStreak() {
	t.mu.Lock()
	t.denyStreak = 0
	t.mu.Unlock()
}

// sensitiveHitRule 是敏感路径拦截的留痕规则标识（描述性标识而非
// guard-rules.json 内置规则 ID——/review 围栏区按此过滤审计）。
const sensitiveHitRule = "R-sensitive-path"

// denyResult 是 deny 统一记账（guard deny/ask 与敏感路径拦截共用）：
// RecordHit 留痕（action 如实记）、连续 deny 计数与熔断置位、提示文案
// 组装。不 resetStreak——deny 本身即「连续」语义的一环。
func (t *BashTool) denyResult(rule, action, reason string, paths []string, command string) ToolResult {
	// 留痕 cwd=WorkDir（该次判定的 cwd 基准，与 L523 Analyze 调用同源）。
	// session/dir_raw 尾参传空：agent 进程无 hook 模板变量（无锚定概念，
	// omitempty 省略，serve 端零影响）。
	guard.RecordHit(t.hitsPath, rule, action, paths, t.cfg.ProjectRoot, command, t.cfg.WorkDir, "", "")
	t.mu.Lock()
	t.denyStreak++
	justAborted := t.denyStreak >= guardDenyAbortThreshold
	if justAborted {
		t.aborted = true
	}
	t.mu.Unlock()
	msg := fmt.Sprintf("guard 拒绝执行（规则 %s）: %s", rule, reason)
	if justAborted {
		msg += fmt.Sprintf("；连续拒绝达 %d 次已熔断，后续 bash 将被直接拒绝", guardDenyAbortThreshold)
	}
	return errTool("%s", msg)
}

// sensitiveCommand 扫描命令串中的敏感文件引用（读侧黑名单 isSensitivePath
// 的 bash 收口）。两层匹配（精确层在前，保证其真实可达可测）：
//  1. 精确路径层：命令串（斜杠归一+小写）contains <DataDir>/ops/
//     secret.json（key 实际落盘处）——正反斜杠/大小写变体均归一命中。
//     独立于文件名正则的兜底：正则日后放宽时最要害的密钥文件不失守。
//     DataDir 空则跳过本层。
//  2. 文件名正则层：命令串小写后命中 sensitiveNameRe（secret/
//     credential/.env/api[_-]?key/token）。整串匹配无词边界，命令文本
//     讨论 token 等词会误拒——fail-closed 方向定案（与读侧「tokenizer.go
//     误拒可接受」同取向），漏放 key 不可接受。
//
// 返回命中描述（归一精确路径或命中的黑名单词，未命中空串）。
func (t *BashTool) sensitiveCommand(command string) string {
	low := strings.ToLower(strings.ReplaceAll(command, "\\", "/"))
	if t.cfg.DataDir != "" {
		norm := strings.ToLower(strings.ReplaceAll(filepath.Join(t.cfg.DataDir, "ops", "secret.json"), "\\", "/"))
		if strings.Contains(low, norm) {
			return norm
		}
	}
	if m := sensitiveNameRe.FindString(low); m != "" {
		return m
	}
	return ""
}

func (t *BashTool) Run(ctx context.Context, input json.RawMessage) ToolResult {
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		t.resetStreak()
		return errTool("bash 入参解析失败: %v", err)
	}
	if strings.TrimSpace(in.Command) == "" {
		t.resetStreak()
		return errTool("bash command 不能为空")
	}
	t.mu.Lock()
	aborted := t.aborted
	t.mu.Unlock()
	if aborted {
		return errTool("guard 连续拒绝已熔断：连续 deny 达 %d 次，本任务 bash 已禁用", guardDenyAbortThreshold)
	}
	if t.rulesErr != nil {
		return errTool("guard 规则加载失败，fail-closed 拒绝一切 bash: %v（DataDir 须为含 guard-rules.json 的数据根）", t.rulesErr)
	}

	v := guard.Analyze("Bash", in.Command, "", t.cfg.WorkDir, t.cfg.ProjectRoot, t.tempDirs, t.protectDirs, t.rules)
	if v.Decision == guard.DecisionDeny || v.Decision == guard.DecisionAsk {
		action, reason := "deny", v.Reason
		if v.Decision == guard.DecisionAsk {
			action = "ask"
			reason = "ask 视同拒绝（无人值守无用户可问）: " + reason
		}
		return t.denyResult(v.Rule, action, reason, v.Paths, in.Command)
	}
	// 敏感路径扫描（guard 通过后、执行前）：guard 只拦写/删路径，读类命令
	// 引用敏感文件静默通过——key 全文会随命令输出进模型上下文（致命项 2
	// 的 bash 通道，读侧黑名单收不到的绕过面）。命中视同 deny。
	if hit := t.sensitiveCommand(in.Command); hit != "" {
		return t.denyResult(sensitiveHitRule, "deny",
			"命令引用敏感文件路径，禁止执行（命中: "+hit+"）", []string{hit}, in.Command)
	}
	// allow_paths 白名单放行留痕（CLI guardRun 同口径，/review 审计面；
	// 常规放行 Rule 恒空零留痕开销）。session/dir_raw 同 denyResult 传空。
	if v.Rule != "" {
		guard.RecordHit(t.hitsPath, v.Rule, "allow", v.Paths, t.cfg.ProjectRoot, in.Command, t.cfg.WorkDir, "", "")
	}
	t.resetStreak()
	return t.execute(ctx, in.Command)
}

// execute 拉起 shell：command 作为单参数追加在 shell 前缀后（cmd /c
// <command> / sh -c <command>）；cwd=WorkDir；超时杀进程返回 error+已捕获
// 输出（尾部 16KB）。Windows 已知限制：杀 shell 不杀孙进程（无 Job Object），
// Wait 可能等孙进程退出管道才返回——超时语义仍成立，只是返回延后。
func (t *BashTool) execute(ctx context.Context, command string) ToolResult {
	timeout := t.cfg.BashTimeout
	if timeout <= 0 {
		timeout = defaultBashTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := append(append([]string{}, t.shellArgs...), command)
	cmd := exec.CommandContext(ctx, t.shellCmd, args...)
	cmd.Dir = t.cfg.WorkDir
	var out bytes.Buffer // stdout+stderr 合流（模型排障需要两路）
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	outText := tailBytes(out.Bytes(), maxBashOutBytes)
	switch {
	case runErr == nil:
		if outText == "" {
			return ToolResult{Content: "（命令执行成功，无输出）"}
		}
		return ToolResult{Content: outText}
	case ctx.Err() == context.DeadlineExceeded:
		return errTool("命令超时（上限 %s）已被终止；已捕获输出尾部:\n%s", timeout, outText)
	default:
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return errTool("命令退出码 %d:\n%s", ee.ExitCode(), outText)
		}
		return errTool("命令启动失败: %v", runErr)
	}
}

// ---- glob ----

// GlobTool filepath.Glob 封装：相对 pattern 以 WorkDir 为基；结果 ≤200 条
// 超出截断+注明（Glob 自带字典序，截前 200 保稳定前缀）。
type GlobTool struct{ workDir string }

func (t *GlobTool) Name() string { return "glob" }

func (t *GlobTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{"type": "string", "description": "glob 模式（如 *.go、sub/*.md；相对以工作目录为基）"},
		},
		"required": []string{"pattern"},
	}
}

func (t *GlobTool) Run(_ context.Context, input json.RawMessage) ToolResult {
	var in struct {
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errTool("glob 入参解析失败: %v", err)
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return errTool("glob pattern 不能为空")
	}
	pattern := in.Pattern
	if !filepath.IsAbs(pattern) {
		pattern = filepath.Join(t.workDir, pattern)
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return errTool("glob 模式非法: %v", err)
	}
	if len(matches) == 0 {
		return ToolResult{Content: "（无匹配文件）"}
	}
	note := ""
	if len(matches) > maxGlobResults {
		note = fmt.Sprintf("\n（共 %d 条，超出 %d 条上限已截断，仅列前 %d 条）", len(matches), maxGlobResults, maxGlobResults)
		matches = matches[:maxGlobResults]
	}
	return ToolResult{Content: strings.Join(matches, "\n") + note}
}
