package ledger

// hook 面（裁决 6/7/8）：PostToolUse 第四源（commit/deploy 自动入库）与
// Stop 缺口提醒的领域判定，进程壳在 cmd/zb（posttool.go/hookstop.go）。
//
//   - commit 判定=切段 token 判定：shell 复合命令按 &&/||/;/| 切段，段内
//     跳过 git 全局选项后首动词==commit；禁裸子串（`echo git commit` 不得
//     误判）。权威值一律重执行 `git -C <cwd> log -1` 取 hash/时间/标题，
//     禁解析 hook 载荷里的命令文本。
//   - 300s 时效窗：|now-commit_ct|>300s 判非本次工具调用的产物，丢弃——
//     防 `git commit` 失败（nothing to commit）时 HEAD 指向旧提交被误记。
//   - deploy：效果判定优先——当前运行 exe 嵌入的 vcs.revision 属于 cwd
//     仓库且 6h 内刚部署、尚未记录 → deploy:<rev>（via=exe，与工具名无关，
//     run_exec 等也能触发）；兜底是词级命令判定（切段跳过环境变量赋值/
//     sudo/env/包装器及选项后取被执行的命令，禁裸子串）+ response 无
//     FAIL/ERROR → deploy:<HEAD>（via=cmd）。dedup=deploy:<sha> 收敛。
//   - GapNote：git log --since=<会话首事件 ts> 全量 hash 减 events commit
//     ref 集合=缺失集；库不存在/无会话事件/无缺口/任何异常 → ""（Stop
//     链静默，绝不卡会话）。排序恒按 seq 的库侧不变量在此无时钟依赖。
//   - RemindAllow：ledger-remind.json 同会话 30min 间隔 ≤2 次（超窗/超次
//     一律 false）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FreshWindow commit 时效窗（裁决 6：300s）。
const FreshWindow = 300 * time.Second

// remindWindow / remindMaxPerSession 节流参数（裁决 8）。
const (
	remindWindow        = 30 * time.Minute
	remindMaxPerSession = 2
)

// sha40Re 完整提交号（40 位十六进制）：GitCommitInfo 入参校验防选项注入。
var sha40Re = regexp.MustCompile(`^[0-9a-f]{40}$`)

// envAssignRe 段首环境变量赋值（A=B 形态，词级命令判定跳过用）。
var envAssignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// deployWrappers 命令包装器：被执行的真正命令在其（及选项）之后。
var deployWrappers = map[string]bool{
	"cmd": true, "cmd.exe": true, "call": true, "start": true,
	"bash": true, "sh": true, "powershell": true, "pwsh": true,
	"python": true, "python3": true, "py": true,
}

// deployWrapperValueOpts 包装器里带独立值的选项（python -X utf8 <script>）：
// 连值一起跳过，否则 utf8 会被误当被执行的命令。
var deployWrapperValueOpts = map[string]bool{"-X": true, "-W": true}

// deployScriptSuffixes 部署脚本文件名后缀（小写比较：Windows 路径不区分大小写）。
var deployScriptSuffixes = []string{"deploy-e.cmd", "deploy.cmd", "deploy.sh", "deploy.ps1", "zb-release.py"}

// deploySubcommands 这些命令把 deploy 作为子命令/目标时才算部署动作。
var deploySubcommands = map[string]bool{"npm": true, "yarn": true, "pnpm": true, "make": true, "zb": true, "go": true}

// segmentSplitRe shell 复合命令切段（|| 优先于 |）。
var segmentSplitRe = regexp.MustCompile(`\|\||&&|;|\|`)

// gitValueGlobals 需要吃掉下一个 token 的 git 全局选项（裁决 6：跳过
// -c/-C/--git-dir 等后取首动词）。
var gitValueGlobals = map[string]bool{
	"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
	"--namespace": true, "--exec-path": true, "--super-prefix": true,
}

// IsGitCommitCommand 报告命令是否含 git commit 动词（切段 token 判定）。
func IsGitCommitCommand(cmd string) bool {
	for _, seg := range segmentSplitRe.Split(cmd, -1) {
		if isGitCommitVerb(seg) {
			return true
		}
	}
	return false
}

// isGitCommitVerb 单段判定：fields[0] 必须是 git；随后跳过全局选项
// （带值项连值一起跳）后的首个非选项 token 即动词。
func isGitCommitVerb(segment string) bool {
	fields := strings.Fields(segment)
	if len(fields) < 2 || fields[0] != "git" {
		return false
	}
	i := 1
	for i < len(fields) {
		tok := fields[i]
		if tok == "--" { // 显式选项终止符：其后首个非选项为动词
			i++
			break
		}
		if strings.HasPrefix(tok, "-") {
			if strings.Contains(tok, "=") { // --opt=val 自带值
				i++
				continue
			}
			if gitValueGlobals[tok] { // 带值全局选项：连值跳过
				i += 2
				continue
			}
			i++
			continue
		}
		return tok == "commit"
	}
	for ; i < len(fields); i++ {
		if strings.HasPrefix(fields[i], "-") {
			continue
		}
		return fields[i] == "commit"
	}
	return false
}

// IsDeployCommand deploy 捕获判定（词级；response 门由调用方叠加）。
// 与 IsGitCommitCommand 同口径禁裸子串：切段后逐段跳过段首环境变量赋值、
// sudo/env 与包装器及其选项，取首个非包装器 token 为「被执行的命令」；
// 只读查看（grep/cat/sed/echo/git…）后续参数里出现 deploy 一律不命中。
func IsDeployCommand(cmd string) bool {
	for _, seg := range segmentSplitRe.Split(cmd, -1) {
		if isDeploySegment(seg) {
			return true
		}
	}
	return false
}

// isDeploySegment 单段判定：被执行的命令是部署脚本名/deploy 本身，或
// npm/yarn/pnpm/make/zb/go 的前 3 个参数里有独立 deploy。
func isDeploySegment(segment string) bool {
	fields := strings.Fields(segment)
	i := 0
	for i < len(fields) {
		tok := fields[i]
		if envAssignRe.MatchString(tok) || tok == "sudo" || tok == "env" {
			i++
			continue
		}
		break
	}
	for i < len(fields) && deployWrappers[strings.ToLower(fields[i])] {
		i++
		for i < len(fields) && (strings.HasPrefix(fields[i], "-") || strings.HasPrefix(fields[i], "/")) {
			opt := fields[i]
			i++
			if deployWrapperValueOpts[opt] && i < len(fields) {
				i++
			}
		}
	}
	if i >= len(fields) {
		return false
	}
	exe := strings.ToLower(strings.Trim(fields[i], `"'`))
	if exe == "deploy" {
		return true
	}
	for _, suf := range deployScriptSuffixes {
		if strings.HasSuffix(exe, suf) {
			return true
		}
	}
	if deploySubcommands[exe] {
		rest := fields[i+1:]
		// zb ledger … 是只读查看/补台账文字，参数里出现 deploy 不算部署
		if exe == "zb" && len(rest) > 0 && rest[0] == "ledger" {
			return false
		}
		if len(rest) > 3 {
			rest = rest[:3]
		}
		for _, a := range rest {
			if strings.Trim(a, `"'`) == "deploy" {
				return true
			}
		}
	}
	return false
}

// DeployedBuildRevision 当前运行 exe 构建时所在的提交、是否含未提交改动
// （go build 默认嵌入的 vcs.revision / vcs.modified）；未嵌入时 ok=false。
func DeployedBuildRevision() (rev string, modified bool, ok bool) {
	bi, okb := debug.ReadBuildInfo()
	if !okb {
		return "", false, false
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = strings.TrimSpace(s.Value)
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	rev = strings.ToLower(rev)
	if !sha40Re.MatchString(rev) {
		return "", false, false
	}
	return rev, modified, true
}

// HasHookEvent 只读查询项目台账库是否已有 dedupKey 事件：库不存在返回
// false, nil 且不建库（绝不写入——hook 热路径早退判据）。
func HasHookEvent(dataDir, root, dedupKey string) (bool, error) {
	dbPath := DBPath(dataDir, root)
	if !fileExists(dbPath) {
		return false, nil
	}
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return false, err
	}
	defer db.Close()
	var one int
	err = db.QueryRow(`SELECT 1 FROM events WHERE dedup_key=? LIMIT 1`, dedupKey).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ResponseSignalsFailure response 是否含失败信号（deploy 门：无 FAIL/ERROR
// 才记事件；裁决 7）。
func ResponseSignalsFailure(resp []byte) bool {
	return strings.Contains(string(resp), "FAIL") || strings.Contains(string(resp), "ERROR")
}

// itemIDRe commit message 需求/缺陷记号（工程规范 4）：大写前缀 REQ/BUG+
// 编号，大小写敏感（bug-002 小写不误填）；\b 词边界防 XREQ-001 粘连误命中。
var itemIDRe = regexp.MustCompile(`\b(REQ|BUG)-\d+\b`)

// FirstItemID 提取 commit 标题中首个 REQ-xxx/BUG-xxx 记号；无匹配返回 ""
// （events.item_id 保持空串不误填）——zb ledger show 与 Web 时间线据此得
// 每需求全提交史。
func FirstItemID(subject string) string {
	return itemIDRe.FindString(subject)
}

// AllItemIDs 提取 commit 标题中全部 REQ-xxx/BUG-xxx 记号，按首次出现去重；
// 无匹配返回空切片（commit 事件 payload.items 与读层按 subject 重解析共用）。
func AllItemIDs(subject string) []string {
	ms := itemIDRe.FindAllString(subject, -1)
	out := make([]string, 0, len(ms))
	seen := make(map[string]bool, len(ms))
	for _, m := range ms {
		if seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	return out
}

// OpenExisting 打开已存在的库（hook 热路径），meta 根校验同 Open。已是当前
// schema 版本只读 meta 零写事务；低于当前版本自动升级（与 Open 同链，写锁
// 并发安全）。升级失败不阻断打开：仍返回可用的库，错误记在 Store 上由
// MigrateErr 查询（cmd trace run 严格非零退出，门/hook 类调用方 fail-open）。
// 库不存在返回 os.ErrNotExist（调用方静默）。
func OpenExisting(dataDir, root string) (*Store, error) {
	dbPath := DBPath(dataDir, root)
	if !fileExists(dbPath) {
		return nil, os.ErrNotExist
	}
	db, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	s := &Store{dbPath: dbPath, root: CanonicalRoot(root), db: db}
	var got string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='project_root'`).Scan(&got); err != nil {
		db.Close()
		return nil, fmt.Errorf("读 meta.project_root: %w", err)
	}
	if got != s.root {
		db.Close()
		return nil, fmt.Errorf("%w: 库内 %s != 请求 %s", ErrProjectMismatch, got, s.root)
	}
	if merr := s.migrateSchema(); merr != nil {
		s.migrateErr = merr
	}
	return s, nil
}

// openExistingHookBounded hook 限时路径打开已存在库：不触发 schema 自动迁移
// （迁移写锁窗 cliLockTimeout 4s 会击穿 hook 预算；旧 schema 无新表由调用方
// 按缺表降级），SQLite busy_timeout 由调用方给定（与 .lock 等待窗同源）。
func openExistingHookBounded(dataDir, root string, busyMs int) (*Store, error) {
	dbPath := DBPath(dataDir, root)
	if !fileExists(dbPath) {
		return nil, os.ErrNotExist
	}
	db, err := sql.Open("sqlite", dsnRWBusy(dbPath, busyMs))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	s := &Store{dbPath: dbPath, root: CanonicalRoot(root), db: db}
	var got string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='project_root'`).Scan(&got); err != nil {
		db.Close()
		return nil, fmt.Errorf("读 meta.project_root: %w", err)
	}
	if got != s.root {
		db.Close()
		return nil, fmt.Errorf("%w: 库内 %s != 请求 %s", ErrProjectMismatch, got, s.root)
	}
	return s, nil
}

// RecordHookEvent hook 自动入库（commit 或 deploy 二选一）：项目无台账库
// 返回 nil（静默——台账未建不产生副作用）；锁排队超时上抛 ErrLockTimeout
// 由进程壳 stderr 一行放弃（fail-open）。
func RecordHookEvent(dataDir, root, sha string, commitUnix int64, subject, sessionID string, files []string, deploy bool) error {
	return RecordHookEventWithTimeout(dataDir, root, sha, commitUnix, subject, sessionID, files, deploy, hookLockTimeout)
}

// RecordHookEventWithTimeout RecordHookEvent 的锁等待可配形态：hook 进程壳
// 把写锁排队计入自身总预算，剩余不足时传更短的 lockTimeout 提前放弃，不再
// 固定空等 hookLockTimeout（2s/笔）击穿注册上限。lockTimeout<=0 交由
// acquireLock 按「锁空闲立即写、锁被占立即超时」处理。
func RecordHookEventWithTimeout(dataDir, root, sha string, commitUnix int64, subject, sessionID string, files []string, deploy bool, lockTimeout time.Duration) error {
	st, err := OpenExisting(dataDir, root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer st.Close()
	if deploy {
		return st.recordDeploy(lockTimeout, sha, sessionID)
	}
	return st.recordCommit(lockTimeout, sha, commitUnix, subject, sessionID, files)
}

// GitHead 权威 HEAD 三元组（PostToolUse/Stop 共用）：`git -C dir log -1
// --format=%H%x1f%ct%x1f%s`。timeout 硬限（hook 恒快进快出）。
func GitHead(dir string, timeout time.Duration) (sha string, commitUnix int64, subject string, err error) {
	out, err := gitOutput(dir, timeout, "log", "-1", "--format=%H%x1f%ct%x1f%s")
	if err != nil {
		return "", 0, "", err
	}
	parts := strings.SplitN(strings.TrimRight(out, "\n"), "\x1f", 3)
	if len(parts) != 3 || len(parts[0]) < 7 {
		return "", 0, "", fmt.Errorf("git log 输出形态异常: %q", out)
	}
	ct, cerr := strconv.ParseInt(parts[1], 10, 64)
	if cerr != nil {
		return "", 0, "", fmt.Errorf("commit 时间解析: %w", cerr)
	}
	return parts[0], ct, parts[2], nil
}

// GitCommitInfo 指定提交的三元组（`git -C root log -1 --format=%H%x01%ct%x01%s
// <rev> --`）：rev 必须 40 位十六进制（防选项注入），不属于当前仓库返回错误。
func GitCommitInfo(root, rev string, timeout time.Duration) (sha string, commitUnix int64, subject string, err error) {
	rev = strings.ToLower(strings.TrimSpace(rev))
	if !sha40Re.MatchString(rev) {
		return "", 0, "", fmt.Errorf("提交号非法（需 40 位十六进制）: %q", rev)
	}
	out, err := gitOutput(root, timeout, "log", "-1", "--format=%H%x01%ct%x01%s", rev, "--")
	if err != nil {
		return "", 0, "", err
	}
	parts := strings.SplitN(strings.TrimRight(out, "\n"), "\x01", 3)
	if len(parts) != 3 || len(parts[0]) < 7 {
		return "", 0, "", fmt.Errorf("git log 输出形态异常: %q", out)
	}
	// 返回的完整 sha 必须就是请求的提交（fake git 替身/异常输出据此拒收）。
	if !strings.EqualFold(parts[0], rev) {
		return "", 0, "", fmt.Errorf("git log 返回提交 %s 与请求 %s 不一致", parts[0], rev)
	}
	ct, cerr := strconv.ParseInt(parts[1], 10, 64)
	if cerr != nil {
		return "", 0, "", fmt.Errorf("commit 时间解析: %w", cerr)
	}
	return parts[0], ct, parts[2], nil
}

// GitChangedFiles HEAD 变更文件清单（commit payload；失败返回 nil 不致命）。
func GitChangedFiles(dir string, timeout time.Duration) []string {
	return GitCommitFiles(dir, "HEAD", timeout)
}

// GitCommitFiles 指定提交变更文件清单（链式回填逐笔 payload；失败返回 nil
// 不致命）。merge 提交不带 -m 时 diff-tree 输出为空，与 GitChangedFiles 同口径。
// -c core.quotePath=false：git 默认 quotePath=true 会把中文等非 ASCII 路径输出
// 成带引号的 C 转义串，快照 Files 须原样保留路径；--root：无父提交的首个提交
// 不带 --root 时 diff-tree 输出为空。
func GitCommitFiles(dir, ref string, timeout time.Duration) []string {
	out, err := gitOutput(dir, timeout, "-c", "core.quotePath=false",
		"diff-tree", "--root", "--no-commit-id", "--name-only", "-r", ref)
	if err != nil {
		return nil
	}
	out = strings.TrimRight(out, "\n")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// CommitInfo 单笔提交三元组（GitRecentCommits 行元素）。
type CommitInfo struct {
	SHA     string
	Unix    int64
	Subject string
}

// GitRecentCommits 提交时间晚于 since 的提交清单（新→旧；PostToolUse 链式
// 多 commit 回填数据面：一次 Bash 连打多个 git commit 时只记 HEAD -1 会漏
// 中间笔——历史实证：夜批多提交缺口根因）。异常行跳过（GitHead 同口径
// fail-open）。--since 按提交时间过滤，与 FreshWindow 判据（%ct）同源。
func GitRecentCommits(dir string, since time.Time, timeout time.Duration) ([]CommitInfo, error) {
	out, err := gitOutput(dir, timeout, "log", "--since="+since.UTC().Format(time.RFC3339), "--format=%H%x1f%ct%x1f%s")
	if err != nil {
		return nil, err
	}
	var cs []CommitInfo
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		parts := strings.SplitN(ln, "\x1f", 3)
		if len(parts) != 3 || len(parts[0]) < 7 {
			continue
		}
		ct, cerr := strconv.ParseInt(parts[1], 10, 64)
		if cerr != nil {
			continue
		}
		cs = append(cs, CommitInfo{SHA: parts[0], Unix: ct, Subject: parts[2]})
	}
	return cs, nil
}

// GitDirtyCount 工作区脏文件数（`git status --porcelain` 行数；Stop 机械态
// checkpoint 字段）。失败/超时返回 0（fail-open：脏数是参考值非门禁值）。
func GitDirtyCount(dir string, timeout time.Duration) int {
	out, err := gitOutput(dir, timeout, "status", "--porcelain")
	if err != nil {
		return 0
	}
	n := 0
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

// gitOutput 定时 git 输出捕获（hook 面 git 单一出口）。
func gitOutput(dir string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	full := append([]string{"-C", dir}, args...)
	b, err := exec.CommandContext(ctx, "git", full...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(b)))
	}
	return string(b), nil
}

// sessionCommits 会话首事件 ts 与全量 commit ref 集合（缺口计算数据面；
// db 只读）。无会话事件返回 has=false。
func sessionCommits(db *sql.DB, sessionID string) (first string, refs map[string]bool, has bool, err error) {
	err = db.QueryRow(`SELECT MIN(ts) FROM events WHERE session_id=?`, sessionID).Scan(&first)
	if err != nil {
		return "", nil, false, err
	}
	if first == "" {
		return "", nil, false, nil
	}
	rows, err := db.Query(`SELECT ref FROM events WHERE kind='commit'`)
	if err != nil {
		return "", nil, false, err
	}
	defer rows.Close()
	refs = map[string]bool{}
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return "", nil, false, err
		}
		if ref != "" {
			refs[ref] = true
		}
	}
	return first, refs, true, rows.Err()
}

// GapNote Stop 链缺口提醒文案（裁决 8）：有缺失提交才返回非空。一切异常
// 静默 ""（recover 兜底——sqlite 转译层 panic 不许逃进 Stop 链）。
func GapNote(dataDir, root, sessionID string) (note string) {
	defer func() {
		if recover() != nil {
			note = ""
		}
	}()
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(root) == "" || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	db, err := OpenReadOnly(DBPath(dataDir, root))
	if err != nil {
		return "" // 库不存在/打不开=静默
	}
	defer db.Close()
	first, refs, has, err := sessionCommits(db, sessionID)
	if err != nil || !has {
		return ""
	}
	since := sinceArg(first)
	if since == "" {
		return ""
	}
	out, err := gitOutput(root, 2*time.Second, "log", "--since="+since, "--format=%H")
	if err != nil {
		return "" // 非 git 仓/git 异常=静默（缺口计算是提醒面非门禁面）
	}
	var missing []string
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		ln = strings.TrimSpace(ln)
		if ln != "" && !refs[ln] {
			missing = append(missing, ln)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	short := make([]string, 0, 3)
	for i, m := range missing {
		if i == 3 {
			short = append(short, fmt.Sprintf("…等 %d 个", len(missing)))
			break
		}
		short = append(short, m[:7])
	}
	return fmt.Sprintf("台账缺口提醒：本会话有 %d 个 git 提交未入台账事件（%s）。"+
		"收尾前请补记（zb ledger update/note），或确认无需入账。",
		len(missing), strings.Join(short, " "))
}

// sinceArg 事件 ts（UTC 定长 RFC3339）→ git --since 可解析的本地时间串。
func sinceArg(ts string) string {
	t, err := time.Parse("2006-01-02T15:04:05.000000000Z07:00", ts)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			return ""
		}
	}
	return t.Local().Format("2006-01-02 15:04:05 -0700")
}

// remindState ledger-remind.json 形态（<data>/ledger-remind.json）。
type remindState struct {
	Sessions map[string]remindEntry `json:"sessions"`
}

type remindEntry struct {
	Count  int   `json:"count"`
	LastAt int64 `json:"last_at"` // Unix 毫秒
}

// remindMu RemindAllow 进程内串行化（审计 P3-2 2026-11-24：并发 Stop hook
// 读-改-写 ledger-remind.json 可互撕计数；跨进程由原子写兜底不撕裂，至多
// 丢一次节流计数=提醒面 fail-open 可接受）。
var remindMu sync.Mutex

// remindMaxSessions sessions 超过该条数剪枝（防长跑数据根无界膨胀）。
const remindMaxSessions = 512

// RemindAllow 缺口提醒节流（裁决 8）：同会话 30min 间隔且终身 ≤2 次。
// 允许即落账（计数/时间先写后 true；临时文件+rename 原子覆盖防撕文件）；
// 读失败按零值（可提醒），写失败不影响本次判定（下次重算，最坏多提醒
// 一次——提醒面 fail-open）。
func RemindAllow(dataDir, sessionID string, now time.Time) (allow bool) {
	defer func() {
		if recover() != nil {
			allow = false
		}
	}()
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(sessionID) == "" {
		return false
	}
	path := filepath.Join(dataDir, "ledger-remind.json")
	remindMu.Lock()
	defer remindMu.Unlock()
	st := remindState{Sessions: map[string]remindEntry{}}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	if st.Sessions == nil {
		st.Sessions = map[string]remindEntry{}
	}
	e := st.Sessions[sessionID]
	if now.UnixMilli()-e.LastAt < remindWindow.Milliseconds() {
		return false
	}
	if e.Count >= remindMaxPerSession {
		return false
	}
	e.Count++
	e.LastAt = now.UnixMilli()
	st.Sessions[sessionID] = e
	pruneRemindSessions(st.Sessions)
	if raw, err := json.Marshal(st); err == nil {
		_ = atomicWriteFile(path, raw, 0o644)
	}
	return true
}

// pruneRemindSessions 超 remindMaxSessions 时按 last_at 删最旧（map 无序，
// 节流时间键 last_at 即合理时间序）。
func pruneRemindSessions(m map[string]remindEntry) {
	if len(m) <= remindMaxSessions {
		return
	}
	type se struct {
		k string
		t int64
	}
	all := make([]se, 0, len(m))
	for k, v := range m {
		all = append(all, se{k, v.LastAt})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t < all[j].t })
	for _, x := range all[:len(m)-remindMaxSessions] {
		delete(m, x.k)
	}
}
