// guard_worktree.go：子代理 worktree 拦截器（2026-12-12 试行，第二轮加固）。
//
// 三道 PreToolUse 阻塞检查（不靠模型自觉，ZCode 无子代理级 worktree）：
//   - 第一道 Agent/Task 派发：subagent_type ∈ {coder,coder53}。任务书工作根
//     统一解析（引号/反引号去壳、行尾注释/中文括号说明、值在下一行、多标记
//     取最具体有效值）；无标记才建独立 worktree 后 deny；有标记则校验后
//     放行（「工作根=主仓库（原因）」为显式豁免出口，模型决策可审计）。
//   - 第二道 Edit/Write/ApplyPatch/MultiEdit：按 ZCode db 的 Agent part
//     精确反查（metadata.childSessionId）任务书工作根，目标越界即 deny；
//     路径比较先做 realpath（最近存在祖先 EvalSymlinks），防 junction 写穿。
//   - 第二道 Bash：有工作根的子代理，命令触碰主仓库根路径（worktrees 豁免）
//     或未先进入工作根就执行危险 git 子命令 → deny；只读命令保持放行。
//
// fail-open 边界（领域致命项）：git 缺失/超时/建 worktree 失败/查库失败
// 一律放行并写 R-wt 留痕，绝不卡死派发；deny 只用于计划列明的情形
// （工作根无法识别/无效/多值歧义、项目未 ignore .zcode/、worktree 已就绪
// 待确认、子代理写越界、Bash 越界/危险 git）。hook 3s 预算：git 只读探测
// 1s、worktree add 2.5s 超时；状态只落 worktree 内被 ignore 的 .zcode/
// （deny-count 带 O_EXCL 锁），不引入跨进程共享内存。

package main

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"zb/internal/guard"

	_ "modernc.org/sqlite"
)

const (
	// worktreeDenyLimit 同一 worktree 连续 deny 次数上限：主代理不按拒绝
	// 原因改任务书就反复重发时熔断放行，防死循环（领域致命项 2）。
	worktreeDenyLimit = 3
	// worktreeInvalidLimit 无效/歧义工作根的熔断阈值：连续 5 次后放行一次
	// 并写 allow-wt 留痕（低于此值仍 fail-closed deny，防无脑重发死循环）。
	worktreeInvalidLimit = 5
	// worktreeGitTimeout git 只读探测（rev-parse/check-ignore）单次超时：
	// 远高于实测毫秒级；异常挂起时尽快回落 fail-open，不占满 hook 预算。
	worktreeGitTimeout = 1 * time.Second
	// worktreeAddTimeout git worktree add 超时：历史实测 1.3s，
	// hook 总预算 3s；失败/超时一律放行派发（领域致命项 1）。
	worktreeAddTimeout = 2500 * time.Millisecond
	// worktreeRaceRetries/worktreeRaceSleep 并发建树失败后的目录出现重试
	// 窗口（3×50ms）：对端进程建树完成后本进程改走「已有树」分支 deny。
	worktreeRaceRetries = 3
	worktreeRaceSleep   = 50 * time.Millisecond
	// worktreeLockTimeout/Stale/Retry 状态文件 O_EXCL 锁：300ms 抢锁上限，
	// mtime 超 2s 视为崩溃残留可回收，10ms 轮询。
	worktreeLockTimeout = 300 * time.Millisecond
	worktreeLockStale   = 2 * time.Second
	worktreeLockRetry   = 10 * time.Millisecond
)

// worktreeGuardInput 拦截器输入（main.go 壳侧从 payload/flag 组装）。
type worktreeGuardInput struct {
	ToolName     string
	Prompt       string // Agent/Task 任务书
	SubagentType string
	FilePath     string // Edit/Write/ApplyPatch/MultiEdit 目标（候选键序第一非空）
	Command      string // Bash 命令
	Cwd          string // payload.cwd
	SessionID    string // payload session_id/sessionId
	ProjDir      string // --dir（空时拦截器内部回退 Cwd）
}

// worktreeGuardResult 拦截结果。Deny=false 时调用方继续原 guard 流程；
// AllowHit=true 表示 fail-open/熔断情形，只写一条 R-wt 留痕后放行。
type worktreeGuardResult struct {
	Deny     bool
	Reason   string
	HitPaths []string
	AllowHit bool
}

// worktreeTaskPromptFunc 子代理任务书反查注入点（测试替换；生产=只读
// ZCode db）。查不到/任何错误返回 ok=false（fail-open）。
var worktreeTaskPromptFunc = findAgentTaskPrompt

// worktreeGuardShell 挂接点：只处理 Agent/Task、Edit/Write/ApplyPatch/
// MultiEdit 与 Bash，其余工具一次工具名比较即返回（零 IO，热路径红线）。
func worktreeGuardShell(in worktreeGuardInput) worktreeGuardResult {
	switch in.ToolName {
	case "Agent", "Task":
		return worktreeDispatchGate(in)
	case "Edit", "Write", "ApplyPatch", "MultiEdit":
		return worktreeWriteGate(in)
	case "Bash":
		return worktreeBashGate(in)
	}
	return worktreeGuardResult{}
}

// ---- 第一道：Agent/Task 派发 ----

// worktreeDispatchGate coder 系派发的工作根检查。解析结果四分：
//   - 唯一有效绝对路径 → 放行；
//   - 多个不同有效绝对路径 → ambiguous deny（熔断计数）；
//   - 主仓库（精确/带原因）→ 放行；
//   - 有标记但无法识别/无效 → invalid deny（熔断计数），绝不静默放行；
//   - 无标记 → 建 worktree 流程（无 session 时 fail-open）。
func worktreeDispatchGate(in worktreeGuardInput) worktreeGuardResult {
	if !isCoderSubagent(in.SubagentType) {
		return worktreeGuardResult{}
	}
	projRoot := firstNonEmpty(strings.TrimSpace(in.ProjDir), strings.TrimSpace(in.Cwd))
	res := resolveWorkRoots(in.Prompt, true)
	if res.HasMarker {
		switch {
		case len(res.AbsRoots) > 1:
			return invalidWorkRootResult(projRoot, in, res, true)
		case len(res.AbsRoots) == 1:
			return worktreeGuardResult{}
		case res.Main:
			return worktreeGuardResult{}
		default:
			return invalidWorkRootResult(projRoot, in, res, false)
		}
	}
	// 无 session id 的调用不建 worktree：幂等键含 session 短码（同一 prompt
	// 重发复用同一目录依赖派发会话关联）。真实 ZCode hook 的 payload 恒带
	// session_id/sessionId（gate 1 契约），测试/harness 直调 guardRun 不带
	// session——按无判定面 fail-open，不误挡既有派发用例。
	if strings.TrimSpace(in.SessionID) == "" {
		return worktreeGuardResult{}
	}
	return ensureWorktree(in)
}

// isCoderSubagent coder 系判定：转小写去空白后 ∈ {coder,coder53}。
func isCoderSubagent(subagentType string) bool {
	s := strings.ToLower(strings.TrimSpace(subagentType))
	s = strings.Join(strings.Fields(s), "")
	return s == "coder" || s == "coder53"
}

// ensureWorktree 无工作根派发：幂等建 worktree 后 deny 一次（把路径回传
// 模型），失败路径一律 fail-open。复用键=session 哈希+prompt 哈希，同一
// prompt 重发命中同一目录；.zcode/deny-count 熔断防无脑重发死循环。
func ensureWorktree(in worktreeGuardInput) worktreeGuardResult {
	projRoot := strings.TrimSpace(in.ProjDir)
	if projRoot == "" {
		projRoot = strings.TrimSpace(in.Cwd)
	}
	if projRoot == "" {
		return worktreeGuardResult{} // 无定位基准：无从建，静默放行
	}
	repoRoot, err := gitTopLevel(projRoot)
	if err != nil {
		// 非 git 项目=正常形态（围栏本身支持非 git 目录），无 worktree
		// 语义，按「无判定面」静默放行：不写 allow 留痕，避免非 git 项目
		// 每次 coder 派发都刷 hits；真正的 IO 失败（add 超时/失败、计数
		// 写失败）在下方仍写 R-wt 留痕。
		return worktreeGuardResult{}
	}
	// 嵌套防护：会话本身已在该仓库的 worktree 内（主仓库派发经 worktree
	// 路径回环）时不再建第二层；两种分隔符都判。
	normalized := strings.ReplaceAll(repoRoot, `\`, "/")
	if strings.Contains(normalized, "/.zcode/worktrees/") {
		return worktreeGuardResult{}
	}
	if !zcodeIgnored(repoRoot) {
		return zcodeIgnoreDeny(repoRoot)
	}
	slug := worktreeSlug(in.SessionID, in.Prompt)
	dir := filepath.Join(repoRoot, ".zcode", "worktrees", slug)
	branch := "wt/" + slug
	if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
		return ensureExistingWorktree(dir, branch)
	}
	if mkErr := os.MkdirAll(filepath.Dir(dir), 0o755); mkErr != nil {
		return worktreeStateDeny(dir, mkErr)
	}
	if addErr := gitWorktreeAdd(repoRoot, dir, branch); addErr != nil {
		// 并发同 payload：对端进程可能正在建树（git 索引锁/目录竞争）。
		// 重试窗口内目录出现即改走「已有树」竞态分支 deny（计数 +1，但不
		// 触发单会话重发的熔断——并发重复派发必须整批被拒，P1/H2）。
		for i := 0; i < worktreeRaceRetries; i++ {
			time.Sleep(worktreeRaceSleep)
			if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
				return ensureExistingWorktreeMode(dir, branch, true)
			}
		}
		// 手工清理 worktree 后分支残留：-b 冲突 → 复用既有分支再挂载。
		if isBranchExistsError(addErr) {
			if retryErr := gitWorktreeAddExisting(repoRoot, dir, branch); retryErr == nil {
				return ensureExistingWorktree(dir, branch)
			}
		}
		return worktreeGuardResult{AllowHit: true, HitPaths: []string{dir}}
	}
	return ensureExistingWorktree(dir, branch)
}

// ensureExistingWorktree 已有 worktree（非竞态路径）：加锁读计数，达阈值
// 熔断放行；否则计数 +1 后 deny。计数目录/写失败一律 fail-closed deny
// （状态被破坏时不得静默放行，否则熔断形同虚设）。
func ensureExistingWorktree(dir, branch string) worktreeGuardResult {
	return ensureExistingWorktreeMode(dir, branch, false)
}

// ensureExistingWorktreeMode fromRace=true 表示并发对端刚建好目录：计数
// +1 后恒 deny（不触发熔断），避免同批并发重复派发被部分放行。
func ensureExistingWorktreeMode(dir, branch string, fromRace bool) worktreeGuardResult {
	if err := os.MkdirAll(filepath.Join(dir, ".zcode"), 0o755); err != nil {
		return worktreeStateDeny(dir, err)
	}
	lock, err := acquireFileLock(filepath.Join(dir, ".zcode", "deny-count.lock"), worktreeLockTimeout)
	if err != nil {
		return worktreeStateDeny(dir, err)
	}
	defer lock.release()
	count := readDenyCount(dir)
	if fromRace {
		if err := writeDenyCount(dir, count+1); err != nil {
			return worktreeStateDeny(dir, err)
		}
		return worktreeDenyResult(dir, branch)
	}
	if count >= worktreeDenyLimit {
		return worktreeGuardResult{AllowHit: true, HitPaths: []string{dir}}
	}
	if err := writeDenyCount(dir, count+1); err != nil {
		return worktreeStateDeny(dir, err)
	}
	return worktreeDenyResult(dir, branch)
}

// worktreeDenyResult deny 文案：目录绝对路径 + 重发要求 + 子代理行为边界 +
// 不隔离时的显式豁免写法（stderr 会原样回传模型）。路径统一正斜杠：模型
// 常见输出/本仓文档均用「/」形态，且 Windows 下正斜杠绝对路径同样可被
// os.Stat/git 接受（验收口径也按 .zcode/worktrees/wt- 前缀检索）。
func worktreeDenyResult(dir, branch string) worktreeGuardResult {
	shown := filepath.ToSlash(dir)
	reason := fmt.Sprintf("【zb worktree 拦截】coder 派发任务书缺少工作根，已准备独立 worktree：%s\n"+
		"分支：%s\n\n"+
		"请把『工作根=%s』写进任务书后重新派发。子代理只在该路径读写/构建，完成后在 worktree 内 commit 到分支 %s 并回报 sha。\n"+
		"若本任务不需隔离（只读/小修），改写『工作根=主仓库（原因）』后重发。",
		shown, branch, shown, branch)
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: []string{dir}}
}

// invalidWorkRootResult 无效/歧义工作根 deny：先走熔断计数（≥5 次放行并
// 留 allow-wt，防死循环），未到阈值 fail-closed deny 并给出改法。
func invalidWorkRootResult(projRoot string, in worktreeGuardInput, res workRootResolution, ambiguous bool) worktreeGuardResult {
	var reason string
	if ambiguous {
		reason = fmt.Sprintf("【zb worktree 拦截】任务书出现多个不同的绝对工作根，无法判定子代理边界：%s。"+
			"请只保留一个「工作根=<绝对路径>」后重新派发；若本任务不需隔离（只读/小修），改写『工作根=主仓库（原因）』后重发。",
			strings.Join(res.AbsRoots, "；"))
	} else if len(res.AbsInvalid) > 0 {
		reason = fmt.Sprintf("【zb worktree 拦截】任务书的工作根路径无效：%s（目录不存在或无法识别为 git 仓库）。"+
			"请核对后把真实存在的绝对路径写进「工作根=...」再重发；若本任务不需隔离（只读/小修），"+
			"改写『工作根=主仓库（原因）』后重发。", res.AbsInvalid[0])
	} else {
		value := "（空值）"
		if len(res.Invalid) > 0 {
			value = res.Invalid[0]
		}
		reason = fmt.Sprintf("【zb worktree 拦截】任务书的工作根无法识别：%s。"+
			"工作根必须是绝对路径（如 F:/code/proj）或『主仓库（原因）』；相对路径/占位符/单反斜杠路径"+
			"（如 .、src/wt、==、\\repo）不被接受。请修正后重新派发。", value)
	}
	allow, stateErr := bumpInvalidBreaker(projRoot, in.Prompt, in.SessionID)
	if stateErr != nil {
		reason += "（熔断状态文件不可写：" + stateErr.Error() + "；请检查项目 .zcode/ 是否为目录且可写）"
	}
	if allow {
		return worktreeGuardResult{AllowHit: true, HitPaths: []string{projRoot}}
	}
	paths := res.Invalid
	if len(paths) == 0 {
		paths = res.AbsInvalid
	}
	if len(paths) == 0 {
		paths = []string{projRoot}
	}
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: paths}
}

// zcodeIgnoreDeny 项目未 ignore .zcode/ 的 deny：不得自动改项目文件，
// 由用户/主代理先提交 .gitignore（领域致命项 3）。
func zcodeIgnoreDeny(repoRoot string) worktreeGuardResult {
	reason := fmt.Sprintf("【zb worktree 拦截】项目根 %s 未把 .zcode/ 加入 .gitignore："+
		"worktree 会污染主仓库 git status，拦截器不得自动改项目文件。"+
		"请先把 `.zcode/` 写入项目 .gitignore（由用户/主代理提交）后重新派发。", repoRoot)
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: []string{repoRoot}}
}

// worktreeStateDeny 熔断/状态文件不可用的 fail-closed deny：状态被破坏时
// 必须显式拒绝并指路，不得静默放行（P1「熔断状态可破坏」修复）。
func worktreeStateDeny(dir string, err error) worktreeGuardResult {
	reason := fmt.Sprintf("【zb worktree 拦截】worktree 熔断状态不可写（%s）：%v。"+
		"请检查该 worktree 内 .zcode/ 是否为可写目录、deny-count 是否为普通文件且权限正常；"+
		"修复后重新派发。", filepath.ToSlash(filepath.Join(dir, ".zcode")), err)
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: []string{dir}}
}

// ---- 第二道：子代理写路径 / Bash 越界 ----

// worktreeWriteGate 子代理写路径校验：非子会话/查不到任务书/无工作根一律
// 放行（fail-open）；工作根无法识别/歧义 → deny（熔断）；界内放行；越界
// deny 并给出工作根与绝对路径要求。
func worktreeWriteGate(in worktreeGuardInput) worktreeGuardResult {
	if strings.TrimSpace(in.FilePath) == "" {
		return worktreeGuardResult{}
	}
	if !guard.IsSubagent(in.SessionID) {
		return worktreeGuardResult{}
	}
	prompt, ok := worktreeTaskPromptFunc(in.SessionID)
	if !ok {
		return worktreeGuardResult{}
	}
	projRoot := firstNonEmpty(strings.TrimSpace(in.ProjDir), strings.TrimSpace(in.Cwd))
	res := resolveWorkRoots(prompt, false)
	if !res.HasMarker {
		return worktreeGuardResult{}
	}
	if len(res.AbsRoots) > 1 {
		return invalidWorkRootResult(projRoot, in, res, true)
	}
	var root string
	if len(res.AbsRoots) == 1 {
		root = res.AbsRoots[0]
	} else if res.Main {
		root = strings.TrimSpace(projRoot)
	} else {
		return invalidWorkRootResult(projRoot, in, res, false)
	}
	if root == "" {
		return worktreeGuardResult{}
	}
	outside, absTarget := checkWriteWithinRoot(root, in.FilePath, in.Cwd)
	if !outside {
		return worktreeGuardResult{}
	}
	return writeOutOfRootDeny(root, absTarget)
}

// checkWriteWithinRoot 纯逻辑（供单测）：目标（相对先按 cwd 拼绝对）是否
// 越出工作根；pathWithin 内含 realpath 解析（防 junction 写穿）。
func checkWriteWithinRoot(root, target, cwd string) (outside bool, absTarget string) {
	root = strings.TrimSpace(root)
	target = strings.TrimSpace(target)
	if root == "" || target == "" {
		return false, ""
	}
	if !filepath.IsAbs(target) {
		cwd = strings.TrimSpace(cwd)
		if cwd == "" {
			return false, ""
		}
		target = filepath.Join(cwd, target)
	}
	if pathWithin(target, root) {
		return false, target
	}
	return true, target
}

// writeOutOfRootDeny 越界文案：工作根、当前目标、可执行的改法（Bash cd 前缀）。
func writeOutOfRootDeny(root, target string) worktreeGuardResult {
	reason := fmt.Sprintf("【zb worktree 拦截】子代理写路径越界：当前目标 %s 不在任务书工作根 %s 内。"+
		"请改用工作根下的绝对路径（Bash 用 cd \"%s\" && ... 前缀），只在该工作根内读写/构建。", target, root, root)
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: []string{target}}
}

// worktreeBashGate 有工作根的子代理 Bash 检查：
//   - 工作根无法识别/歧义 → deny（同第二道写校验口径，走 invalid 熔断）；
//   - 工作根=主仓库/等价主仓库 → 允许触碰主仓库，但危险 git 仍须先 cd；
//   - 其他工作根：① 命令出现主仓库根路径（worktrees 前缀豁免）→ deny；
//     ② 危险 git 子命令且命令未含 cd "<工作根>"/git -C <工作根> → deny。
//
// 只读命令（ls/git status/go test/无主仓库路径的 grep 等）保持放行。
func worktreeBashGate(in worktreeGuardInput) worktreeGuardResult {
	cmd := strings.TrimSpace(in.Command)
	if cmd == "" {
		return worktreeGuardResult{}
	}
	if !guard.IsSubagent(in.SessionID) {
		return worktreeGuardResult{}
	}
	prompt, ok := worktreeTaskPromptFunc(in.SessionID)
	if !ok {
		return worktreeGuardResult{}
	}
	projRoot := firstNonEmpty(strings.TrimSpace(in.ProjDir), strings.TrimSpace(in.Cwd))
	if projRoot == "" {
		return worktreeGuardResult{}
	}
	res := resolveWorkRoots(prompt, false)
	if !res.HasMarker {
		return worktreeGuardResult{}
	}
	if len(res.AbsRoots) > 1 {
		return invalidWorkRootResult(projRoot, in, res, true)
	}
	var root string
	if len(res.AbsRoots) == 1 {
		root = res.AbsRoots[0]
	} else if res.Main {
		root = strings.TrimSpace(projRoot)
	} else {
		return invalidWorkRootResult(projRoot, in, res, false)
	}
	rootIsMain := samePath(root, projRoot)
	if !rootIsMain && commandTouchesMainRoot(cmd, projRoot) {
		return bashMainRootDeny(projRoot, root)
	}
	if dangerousGitSubcommand(cmd) && !hasWorkRootPreamble(cmd, root) {
		return bashDangerGitDeny(cmd, root)
	}
	return worktreeGuardResult{}
}

// bashMainRootDeny Bash 触碰主仓库根路径（不在 worktrees 内）的 deny 文案。
func bashMainRootDeny(mainRoot, workRoot string) worktreeGuardResult {
	reason := fmt.Sprintf("【zb worktree 拦截】子代理 Bash 命令触碰主仓库路径 %s（不在 .zcode/worktrees/ 内）："+
		"只允许改写任务书工作根 %s 下的文件。请改用 cd \"%s\" && ... 前缀，只在工作根内读写/构建。",
		filepath.ToSlash(mainRoot), workRoot, workRoot)
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: []string{mainRoot}}
}

// bashDangerGitDeny 危险 git 未先进入工作根的 deny 文案。
func bashDangerGitDeny(cmd, workRoot string) worktreeGuardResult {
	shown := cmd
	if r := []rune(shown); len(r) > 120 {
		shown = string(r[:120]) + "…"
	}
	reason := fmt.Sprintf("【zb worktree 拦截】子代理 Bash 运行危险 git 子命令（reset --hard/checkout --/checkout ./clean/restore/rm）"+
		"且命令未先进入工作根：%s。请改用 cd \"%s\" && git ... 或 git -C \"%s\" ... 前缀。", shown, workRoot, workRoot)
	return worktreeGuardResult{Deny: true, Reason: reason, HitPaths: []string{workRoot}}
}

// ---- 路径比较与 realpath（P0-3 junction 写穿） ----

// pathWithin target 是否在 root 内（含等于）。先对二者做 realpath（最近
// 存在祖先 EvalSymlinks，junction/symlink 写穿防护），失败退回词法比较；
// Windows 大小写不敏感；分隔符统一后按「root+/」前缀比较，防 C:\x 误配
// C:\xy（纯字符串前缀的经典坑）。
func pathWithin(target, root string) bool {
	rt := resolveRealPath(target)
	rr := resolveRealPath(root)
	if rt == "" || rr == "" {
		rt, rr = target, root
	}
	return pathWithinLexical(rt, rr)
}

// pathWithinLexical 纯词法比较（realpath 失败回退与单测入口）。
func pathWithinLexical(target, root string) bool {
	t := normalizePathForCompare(target)
	r := normalizePathForCompare(root)
	if t == "" || r == "" {
		return false
	}
	if t == r {
		return true
	}
	if !strings.HasSuffix(r, "/") {
		r += "/"
	}
	return strings.HasPrefix(t, r)
}

// resolveRealPath 最近存在祖先的真实路径解析（junction/symlink 写穿防护）。
// 不用 filepath.EvalSymlinks：Windows 对 junction 返回字面自身（本仓
// 2026-11-26 探针已实证，见 internal/guard/writethrough_windows.go），改用
// os.Readlink 逐段解析（junction/symlink 均返回目标）；目标不存在时解析
// 已存在祖先并把剩余段字面拼回。任何失败（悬空/权限/超深）返回 ""。
func resolveRealPath(p string) string {
	p = stripWindowsVerbatim(strings.TrimSpace(p))
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	sep := string(os.PathSeparator)
	rest = strings.TrimPrefix(rest, sep)
	var comps []string
	if rest != "" {
		comps = strings.Split(rest, sep)
	}
	base := vol
	if base == "" {
		base = sep
	} else if !strings.HasSuffix(base, sep) {
		base += sep
	}
	return resolvePathComponents(base, comps, 0)
}

// resolvePathComponents 从 base 起逐段解析：命中 junction/symlink（Readlink
// 成功）则换成目标后递归，剩余段继续；首个不存在段起字面拼回。
func resolvePathComponents(base string, comps []string, depth int) string {
	if depth > 32 {
		return ""
	}
	cur := base
	for i, comp := range comps {
		if comp == "" || comp == "." {
			continue
		}
		cand := filepath.Join(cur, comp)
		if target, err := os.Readlink(cand); err == nil && target != "" {
			target = stripWindowsVerbatim(target)
			if !filepath.IsAbs(target) {
				target = filepath.Join(cur, target)
			}
			return resolvePathComponents(target, comps[i+1:], depth+1)
		}
		if _, err := os.Lstat(cand); err != nil {
			return filepath.Join(append([]string{cand}, comps[i+1:]...)...)
		}
		cur = cand
	}
	return cur
}

// normalizePathForCompare 路径比较归一：去 verbatim 前缀→Clean→（Windows）
// 小写→正斜杠。
func normalizePathForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = filepath.Clean(stripWindowsVerbatim(p))
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return filepath.ToSlash(p)
}

// stripWindowsVerbatim 去 Windows verbatim/device 命名空间前缀，使
// \\?\F:\x 与 F:\x 可按同一路径比较（UNC 形态转普通 UNC；junction 的
// Readlink 目标可能带 \\?\Global\ 或 NT 命名空间 \??\ 前缀）。
func stripWindowsVerbatim(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	lower := strings.ToLower(p)
	switch {
	case strings.HasPrefix(lower, `\\?\global\`):
		return p[len(`\\?\global\`):]
	case strings.HasPrefix(lower, `\\?\unc\`):
		return `\\` + p[len(`\\?\unc\`):]
	case strings.HasPrefix(p, `\\?\`):
		return p[len(`\\?\`):]
	case strings.HasPrefix(lower, `\\.\unc\`):
		return `\\` + p[len(`\\.\unc\`):]
	case strings.HasPrefix(p, `\\.\`):
		return p[len(`\\.\`):]
	case strings.HasPrefix(p, `\??\`):
		return p[len(`\??\`):]
	}
	return p
}

// samePath 两路径是否指向同一位置（realpath + 归一比较）。
func samePath(a, b string) bool {
	return pathWithin(a, b) && pathWithin(b, a)
}

// ---- 工作根解析（两道共用，P0-1 统一） ----

// workRootRe 「工作根=」/「工作根：」/「工作根＝」标记（容忍标记与符号间
// 空白，含全角空格——模型中文输出常混排）。
var workRootRe = regexp.MustCompile(`工作根[\s\x{3000}]*[=＝:：]`)

// workRootKind 工作根形态。
type workRootKind int

const (
	workRootNone       workRootKind = iota // 无候选
	workRootMain                           // 主仓库（显式豁免，允许带原因）
	workRootAbs                            // 绝对路径（当前模式判定有效）
	workRootAbsInvalid                     // 绝对路径但校验失败
	workRootOther                          // 相对路径/占位符/单反斜杠等无法识别
)

// workRootMarker 一个「工作根=」标记解析出的候选（长→短：整行值、去行尾
// 注释/中文括号说明、首 token）。
type workRootMarker struct {
	Candidates []string
}

// workRootResolution 任务书全部标记的解析结果。
type workRootResolution struct {
	HasMarker  bool
	Main       bool
	AbsRoots   []string // 有效/（gate2）可识别的绝对路径（去重）
	AbsInvalid []string // 形似绝对路径但校验失败的值
	Invalid    []string // 无法识别的值（相对路径/占位符等）
}

// resolveWorkRoots 解析任务书工作根。validate=true（派发门）用 stat+git
// 校验绝对路径；false（子代理门）用目录存在性挑选候选，不存在时取首个
// 绝对形态（生产里派发门已保证存在；单测可造真实目录）。
func resolveWorkRoots(prompt string, validate bool) workRootResolution {
	markers := parseWorkRootMarkers(prompt)
	out := workRootResolution{HasMarker: len(markers) > 0}
	seen := map[string]bool{}
	for _, m := range markers {
		kind, value := chooseWorkRoot(m.Candidates, validate)
		switch kind {
		case workRootMain:
			out.Main = true
		case workRootAbs:
			key := workRootCompareKey(value)
			if key == "" {
				key = value
			}
			if !seen[key] {
				seen[key] = true
				out.AbsRoots = append(out.AbsRoots, value)
			}
		case workRootAbsInvalid:
			out.AbsInvalid = append(out.AbsInvalid, value)
		case workRootOther:
			out.Invalid = append(out.Invalid, value)
		}
	}
	return out
}

// chooseWorkRoot 单标记候选挑选：主仓库立即命中；绝对路径按长度从长到短
// 试（长候选含说明文字时短候选可命中）；都不行按优先级返回无效形态。
func chooseWorkRoot(cands []string, validate bool) (workRootKind, string) {
	var absFallback, absInvalid, other string
	for _, c := range cands {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if isMainWorkRoot(c) {
			return workRootMain, c
		}
		if n, ok := normalizeAbsWorkRoot(c); ok {
			if validate {
				if validWorkRootDir(n) {
					return workRootAbs, n
				}
				if absInvalid == "" {
					absInvalid = c
				}
				continue
			}
			if info, err := os.Stat(n); err == nil && info.IsDir() {
				return workRootAbs, n
			}
			if absFallback == "" {
				absFallback = n
			}
			continue
		}
		if other == "" {
			other = c
		}
	}
	if validate && absInvalid != "" {
		return workRootAbsInvalid, absInvalid
	}
	if !validate && absFallback != "" {
		return workRootAbs, absFallback
	}
	if other != "" {
		return workRootOther, other
	}
	return workRootNone, ""
}

// parseWorkRootMarkers 提取全部「工作根=」标记的候选值。值取标记同一行；
// 同行值为空时支持「值在下一行」。
func parseWorkRootMarkers(prompt string) []workRootMarker {
	locs := workRootRe.FindAllStringIndex(prompt, -1)
	if len(locs) == 0 {
		return nil
	}
	out := make([]workRootMarker, 0, len(locs))
	for _, loc := range locs {
		rest := prompt[loc[1]:]
		line := rest
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			line = rest[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" && strings.Contains(rest, "\n") {
			next := rest[strings.IndexByte(rest, '\n')+1:]
			if j := strings.IndexByte(next, '\n'); j >= 0 {
				next = next[:j]
			}
			line = strings.TrimSpace(next)
		}
		out = append(out, workRootMarker{Candidates: workRootCandidates(line)})
	}
	return out
}

// workRootCandidates 去壳（引号/反引号）与去说明（行尾 # 注释、中文括号
// 说明、空白后首个 token），按「长→短」返回候选；路径内部空格由长候选
// 保留（是否有效交由存在性/git 校验）。
func workRootCandidates(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if content, ok := stripPairedQuotes(raw); ok {
		content = strings.TrimSpace(content)
		if content == "" {
			return nil
		}
		return []string{content}
	}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, x := range out {
			if x == s {
				return
			}
		}
		out = append(out, s)
	}
	add(raw)
	add(stripTrailingParens(raw))
	add(cutHashComment(raw))
	if fields := strings.Fields(raw); len(fields) > 0 {
		add(fields[0])
	}
	return out
}

// stripPairedQuotes 去成对引号/反引号外壳（引号内路径可含空格）；未闭合
// 时剥掉开头引号保留其余内容（容错模型输出）。
func stripPairedQuotes(s string) (string, bool) {
	pairs := []struct{ open, close rune }{
		{'"', '"'}, {'\'', '\''}, {'`', '`'}, {'“', '”'}, {'‘', '’'}, {'「', '」'}, {'『', '』'},
	}
	r := []rune(s)
	if len(r) == 0 {
		return s, false
	}
	for _, p := range pairs {
		if r[0] != p.open {
			continue
		}
		for i := 1; i < len(r); i++ {
			if r[i] == p.close {
				return string(r[1:i]), true
			}
		}
		return strings.TrimSpace(string(r[1:])), true
	}
	return s, false
}

// stripTrailingParens 去行尾中文/半角括号说明（可多层）：`F:\x（说明）`
// → `F:\x`。路径自身以括号结尾且真实存在时由长候选先命中，不受影响。
func stripTrailingParens(s string) string {
	for {
		s = strings.TrimSpace(s)
		var open string
		switch {
		case strings.HasSuffix(s, "）"):
			open = "（"
		case strings.HasSuffix(s, ")"):
			open = "("
		default:
			return s
		}
		i := strings.LastIndex(s, open)
		if i <= 0 {
			return s
		}
		s = strings.TrimSpace(s[:i])
	}
}

// hashCommentRe 行尾空白 + # 注释起点。
var hashCommentRe = regexp.MustCompile(`\s#`)

// cutHashComment 去行尾 `# 注释`（保留前导路径）。
func cutHashComment(s string) string {
	if loc := hashCommentRe.FindStringIndex(s); loc != nil {
		return strings.TrimSpace(s[:loc[0]])
	}
	return s
}

// isMainWorkRoot 「主仓库」精确匹配或带原因（`主仓库（`/`主仓库(`/`主仓库 `
// 开头）；`主仓库镜像` 等其它前缀不算（P0-1 弱豁免修复）。
func isMainWorkRoot(v string) bool {
	v = strings.TrimSpace(v)
	if v == "主仓库" {
		return true
	}
	return strings.HasPrefix(v, "主仓库（") || strings.HasPrefix(v, "主仓库(") || strings.HasPrefix(v, "主仓库 ")
}

// normalizeAbsWorkRoot 绝对路径归一（去 verbatim/device 前缀 + Clean）；
// 非绝对形态（. / src/wt / == / \repo）返回 ok=false。
func normalizeAbsWorkRoot(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" || isMainWorkRoot(v) {
		return "", false
	}
	n := stripWindowsVerbatim(v)
	if !filepath.IsAbs(n) {
		return "", false
	}
	return filepath.Clean(n), true
}

// workRootCompareKey 工作根去重键：realpath 后归一比较（同路径不同拼写/
// junction 视同）。
func workRootCompareKey(p string) string {
	if real := resolveRealPath(p); real != "" {
		return normalizePathForCompare(real)
	}
	return normalizePathForCompare(p)
}

// validWorkRootDir 绝对工作根校验：目录存在且 git 能定位仓库。
func validWorkRootDir(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	_, err = gitTopLevel(path)
	return err == nil
}

// ---- Bash 命令判定 ----

// commandTouchesMainRoot 命令是否触碰主仓库根路径。正/反斜杠与大小写不
// 敏感；紧随 `/.zcode/worktrees/` 的出现视为 worktree 自身路径豁免；
// 后接路径分隔符或空白/引号等边界才构成「触碰」，`root2` 之类前缀误配
// 不算。
func commandTouchesMainRoot(cmd, mainRoot string) bool {
	cmdN := strings.ToLower(strings.ReplaceAll(cmd, `\`, "/"))
	rootN := strings.ToLower(strings.TrimRight(filepath.ToSlash(stripWindowsVerbatim(filepath.Clean(mainRoot))), "/"))
	if rootN == "" {
		return false
	}
	off := 0
	for off < len(cmdN) {
		i := strings.Index(cmdN[off:], rootN)
		if i < 0 {
			return false
		}
		start := off + i
		end := start + len(rootN)
		if start > 0 && isPathWordByte(cmdN[start-1]) {
			off = end
			continue
		}
		next := cmdN[end:]
		if strings.HasPrefix(next, "/.zcode/worktrees/") {
			off = end + len("/.zcode/worktrees/")
			continue
		}
		// 主仓库路径后接子路径（/x、\x）也算触碰；只有 worktrees 前缀豁免。
		if strings.HasPrefix(next, "/") {
			return true
		}
		if next == "" || isCommandBoundaryByte(next[0]) {
			return true
		}
		off = end
	}
	return false
}

// isPathWordByte 路径 token 字符（出现前缀边界判定用）。
func isPathWordByte(b byte) bool {
	return b == '_' || b == '-' || b == '.' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z')
}

// isCommandBoundaryByte 路径出现后构成「独立路径引用」的边界字符。
func isCommandBoundaryByte(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '<', '>', '(', ')', ',', ';', '&', '|', '=':
		return true
	}
	return false
}

// dangerousGitRe 危险 git 子命令形态（跨 `git -C path` 也能命中）。
var dangerousGitRe = regexp.MustCompile(`(?i)\bgit(?:\.exe)?\b[^;&|\n]*\b(reset\s+--hard|checkout\s+(?:--|\.(?:\s|$))|clean\b|restore\b|rm\b)`)

// dangerousGitSubcommand 命令是否含危险 git 子命令（reset --hard/checkout
// --/checkout ./clean/restore/rm）。
func dangerousGitSubcommand(cmd string) bool {
	return dangerousGitRe.MatchString(cmd)
}

// hasWorkRootPreamble 命令是否以工作根为起点（cd "<根>"、cd <根>、
// git -C "<根>"、git -C <根>；容忍正反斜杠/大小写与尾斜杠）。
func hasWorkRootPreamble(cmd, root string) bool {
	cmdN := strings.ToLower(strings.ReplaceAll(cmd, `\`, "/"))
	rootN := strings.ToLower(strings.TrimRight(filepath.ToSlash(stripWindowsVerbatim(filepath.Clean(root))), "/"))
	if rootN == "" {
		return false
	}
	rootVars := []string{rootN, rootN + "/"}
	for _, r := range rootVars {
		for _, p := range []string{
			`cd "` + r + `"`, "cd " + r, `cd /d "` + r + `"`, "cd /d " + r,
			`cd '` + r + `'`, `git -c "` + r + `"`, "git -c " + r, `git -c '` + r + `'`,
		} {
			if strings.Contains(cmdN, p) {
				return true
			}
		}
	}
	return false
}

// ---- 工具（git/IO/锁） ----

// gitTopLevel git -C dir rev-parse --show-toplevel；非 git/超时返回错误
// （调用方 fail-open）。
func gitTopLevel(dir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeGitTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return "", fmt.Errorf("git rev-parse --show-toplevel 空输出")
	}
	return top, nil
}

// zcodeIgnored repoRoot 是否已 ignore .zcode（check-ignore -q 退出码 0）。
// 查询串用 `.zcode/`（带尾斜杠）：.gitignore 里常见写法是 `.zcode/`（仅匹配
// 目录），而建 worktree 前该目录尚不存在，`check-ignore .zcode` 无法判定
// 它是目录会漏配（实测 rc=1）；带斜杠查询按目录口径匹配（rc=0）。
func zcodeIgnored(repoRoot string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeGitTimeout)
	defer cancel()
	err := exec.CommandContext(ctx, "git", "-C", repoRoot, "check-ignore", "-q", ".zcode/").Run()
	return err == nil
}

// gitWorktreeAdd 建 worktree 分支；超时/任何失败返回错误（调用方重试/
// 分支复用/fail-open）。
func gitWorktreeAdd(repoRoot, dir, branch string) error {
	return runGitWorktreeAdd(repoRoot, []string{"worktree", "add", dir, "-b", branch})
}

// gitWorktreeAddExisting 分支已存在时复用分支挂载（去掉 -b）。
func gitWorktreeAddExisting(repoRoot, dir, branch string) error {
	return runGitWorktreeAdd(repoRoot, []string{"worktree", "add", dir, branch})
}

func runGitWorktreeAdd(repoRoot string, args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeAddTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoRoot}, args...)...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("git worktree add 超时（%s）", worktreeAddTimeout)
	}
	if err != nil {
		return fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// isBranchExistsError git worktree add -b 的分支已存在错误。
func isBranchExistsError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "already exists") && strings.Contains(s, "branch")
}

// fileLock O_EXCL 状态文件锁。
type fileLock struct {
	path string
	f    *os.File
}

var errWorktreeLockTimeout = fmt.Errorf("等待状态锁超时（%s）", worktreeLockTimeout)

// acquireFileLock 抢 O_EXCL 锁；300ms 内 10ms 轮询，mtime 超 2s 的残留锁
// 回收一次；超时返回错误（调用方 fail-closed deny）。
func acquireFileLock(lockPath string, timeout time.Duration) (*fileLock, error) {
	deadline := time.Now().Add(timeout)
	staleTried := false
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			return &fileLock{path: lockPath, f: f}, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if !staleTried {
			if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > worktreeLockStale {
				staleTried = true
				_ = os.Remove(lockPath)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, errWorktreeLockTimeout
		}
		time.Sleep(worktreeLockRetry)
	}
}

func (l *fileLock) release() {
	if l == nil {
		return
	}
	_ = l.f.Close()
	_ = os.Remove(l.path)
}

// readDenyCount 读 worktree 内熔断计数（缺失/坏值按 0）。
func readDenyCount(dir string) int {
	return readCountFile(filepath.Join(dir, ".zcode", "deny-count"))
}

// writeDenyCount 写熔断计数（状态只落 worktree 内被 ignore 的 .zcode/）。
func writeDenyCount(dir string, n int) error {
	if err := os.MkdirAll(filepath.Join(dir, ".zcode"), 0o755); err != nil {
		return err
	}
	return writeCountFile(filepath.Join(dir, ".zcode", "deny-count"), n)
}

func readCountFile(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func writeCountFile(path string, n int) error {
	return os.WriteFile(path, []byte(strconv.Itoa(n)+"\n"), 0o644)
}

// bumpInvalidBreaker 无效/歧义工作根的熔断计数。返回 allow=true 表示达到
// 阈值放行（调用方留 allow-wt）；err=状态文件不可写（调用方仍 deny 并把
// 原因回传）。状态落 `.zcode/worktrees/.invalid-<sha1(prompt+session)>`。
func bumpInvalidBreaker(projRoot, prompt, session string) (allow bool, err error) {
	return bumpInvalidBreakerAt(projRoot, prompt, session, worktreeInvalidLimit)
}

func bumpInvalidBreakerAt(projRoot, prompt, session string, limit int) (bool, error) {
	projRoot = strings.TrimSpace(projRoot)
	if projRoot == "" {
		return false, fmt.Errorf("无项目根，无法落熔断状态")
	}
	if !zcodeIgnored(projRoot) {
		// .zcode/ 未 ignore：不落状态（避免污染项目），只 fail-closed deny。
		return false, fmt.Errorf("项目 .zcode/ 未加入 .gitignore，熔断状态不落盘")
	}
	stateDir := filepath.Join(projRoot, ".zcode", "worktrees")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return false, err
	}
	sum := sha1.Sum([]byte(prompt + "\x00" + session))
	statePath := filepath.Join(stateDir, ".invalid-"+hex.EncodeToString(sum[:])[:16])
	lock, err := acquireFileLock(statePath+".lock", worktreeLockTimeout)
	if err != nil {
		return false, err
	}
	defer lock.release()
	count := readCountFile(statePath) + 1
	if err := writeCountFile(statePath, count); err != nil {
		return false, err
	}
	return count >= limit, nil
}

// worktreeSlug 幂等键：wt-<session sha1 前 8>-<prompt sha1 前 8>；同 prompt
// 同会话重发恒定命中同一目录，跨会话不再因 sess_ 前缀碰撞（P1 修复）。
func worktreeSlug(sessionID, prompt string) string {
	return fmt.Sprintf("wt-%s-%s", sessionShortCode(sessionID), promptShortHash(prompt))
}

// sessionShortCode session 短码：sha1(sessionID)[:8]（不再取 sess_ 前缀 6
// 字符，跨会话可区分）。
func sessionShortCode(sessionID string) string {
	sum := sha1.Sum([]byte(strings.TrimSpace(sessionID)))
	return hex.EncodeToString(sum[:])[:8]
}

// promptShortHash prompt 短哈希（sha1 前 8）。
func promptShortHash(prompt string) string {
	sum := sha1.Sum([]byte(prompt))
	return hex.EncodeToString(sum[:])[:8]
}

// ---- 任务书反查（只读 ZCode db） ----

// findAgentTaskPrompt 子代理 → 父会话 → 父会话 part 中 metadata.
// childSessionId 精确匹配本子会话的 Agent part → state.input.prompt。
// 任何失败/查不到返回 ok=false（fail-open，绝不猜「最近一次」）。
func findAgentTaskPrompt(childSessionID string) (string, bool) {
	if strings.TrimSpace(childSessionID) == "" {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", false
	}
	dbPath := filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		return "", false
	}
	defer db.Close()
	var parent sql.NullString
	if err := db.QueryRow("SELECT parent_id FROM session WHERE id=?", childSessionID).Scan(&parent); err != nil {
		return "", false
	}
	if !parent.Valid || strings.TrimSpace(parent.String) == "" {
		return "", false
	}
	var prompt sql.NullString
	err = db.QueryRow(`SELECT json_extract(data,'$.state.input.prompt') FROM part
		WHERE session_id=? AND json_extract(data,'$.tool')='Agent'
		  AND json_extract(data,'$.metadata.childSessionId')=?
		ORDER BY rowid DESC LIMIT 1`, parent.String, childSessionID).Scan(&prompt)
	if err != nil || !prompt.Valid || strings.TrimSpace(prompt.String) == "" {
		return "", false
	}
	return prompt.String, true
}
