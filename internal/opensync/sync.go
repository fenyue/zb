package opensync

// sync.go：zb opensync sync 的实现——把内部仓（配置文件所在目录的 git 顶层）
// 从 from 到 to 的提交范围按导出边界搬到开源仓（cfg.OpenRepo）。
//
// 三个版本：base=内部仓 from 版本、ours=开源仓当前版本、theirs=内部仓 to 版本。
// 文本比较与合并前一律把 CRLF 统一成 LF，写回用 LF；二进制（内容含零字节）
// 只在开源仓版本与起点完全相同时替换。默认只报告不动任何文件；--apply 且
// 全部可自动处理才落地，落地后跑一次 check，有命中或未能检查整体回滚；通过
// 后把 to 写进 state 的 last_sync_from 并给出建议的下一条 push 命令。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// SyncActionApply / SyncActionManual 是 SyncEntry.Action 的取值。
	SyncActionApply  = "apply"
	SyncActionManual = "manual"
)

// SyncOptions 等价同步行为开关（与 CLI 参数一一对应）。
type SyncOptions struct {
	From  string
	To    string
	Apply bool
}

// SyncHooks CLI 输出钩子：Progress 收人类可读进度（--json 时由调用方打到
// stderr）。
type SyncHooks struct {
	Progress func(format string, args ...any)
}

func (h SyncHooks) progressf(format string, args ...any) {
	if h.Progress == nil {
		return
	}
	h.Progress(format, args...)
}

// SyncEntry 单个变更文件的判定结果（Reason 已脱敏）。
type SyncEntry struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// SyncCheck 落地后脱敏检查的计数（未落地/未跑检查时为全零）。
type SyncCheck struct {
	Hits      int `json:"hits"`
	Accepted  int `json:"accepted"`
	Unchecked int `json:"unchecked"`
}

// SyncReport 是 sync --json 的输出结构（字段名供脚本消费）。
type SyncReport struct {
	From       string      `json:"from"`
	To         string      `json:"to"`
	Entries    []SyncEntry `json:"entries"`
	Applied    bool        `json:"applied"`
	RolledBack bool        `json:"rolled_back"`
	Check      SyncCheck   `json:"check"`
	Next       string      `json:"next"`
	Error      string      `json:"error,omitempty"`
}

func newSyncReport() *SyncReport {
	return &SyncReport{Entries: []SyncEntry{}}
}

// Sync 执行等价同步并返回报告与退出码：
//
//	0 成功或无需同步 / 1 运行错误 / 2 落地后检查有命中或未能检查（已回滚）/
//	3 前置不通过 / 5 有文件需人工处理（未做任何改动）。
func Sync(ctx context.Context, cfg *Config, opts SyncOptions, hooks SyncHooks) (*SyncReport, int) {
	rep := newSyncReport()
	if cfg == nil {
		rep.Error = "配置为空"
		return rep, 1
	}
	// 内部仓 = 配置文件所在目录的 git 顶层。
	gCfg := NewGit(cfg.ConfigDir)
	internalTop, err := gCfg.TopLevel(ctx)
	if err != nil {
		rep.Error = RedactSecrets("配置文件所在目录不在 git 仓库中: " + err.Error())
		return rep, 1
	}
	gIn := NewGit(internalTop)
	gOpen := NewGit(cfg.OpenRepo)

	// 起点：--from 缺省取 state.last_sync_from；缺失时明确提示先给 --from。
	fromRaw := strings.TrimSpace(opts.From)
	if fromRaw == "" {
		st, _ := readStateFile(cfg)
		fromRaw = strings.TrimSpace(st.LastSyncFrom)
		if fromRaw == "" {
			rep.Error = "缺少同步起点：state 中没有 last_sync_from，请用 --from <提交> 指定起点"
			return rep, 3
		}
	}
	toRaw := strings.TrimSpace(opts.To)
	if toRaw == "" {
		toRaw = "HEAD"
	}
	from, err := resolveCommit(ctx, gIn, fromRaw)
	if err != nil {
		rep.Error = RedactSecrets(fmt.Sprintf("起点提交 %q 在内部仓不存在或无效: %v", fromRaw, err))
		return rep, 3
	}
	to, err := resolveCommit(ctx, gIn, toRaw)
	if err != nil {
		rep.Error = RedactSecrets(fmt.Sprintf("终点提交 %q 在内部仓不存在或无效: %v", toRaw, err))
		return rep, 3
	}
	rep.From, rep.To = from, to
	ancestor, err := isAncestor(ctx, gIn, from, to)
	if err != nil {
		rep.Error = RedactSecrets("检查起点是否为终点祖先失败: " + err.Error())
		return rep, 1
	}
	if !ancestor {
		rep.Error = RedactSecrets(fmt.Sprintf("起点 %s 不是终点 %s 的祖先，拒绝同步", from, to))
		return rep, 3
	}

	// 开源仓已跟踪文件必须干净（无未暂存与已暂存改动）。
	statusOut, err := gOpen.RunOpts(ctx, readOnlyGitOpts(), "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		rep.Error = RedactSecrets("检查开源仓改动失败: " + err.Error())
		return rep, 1
	}
	if strings.TrimSpace(statusOut) != "" {
		rep.Error = "开源仓存在未提交改动（未暂存或已暂存），拒绝同步；请先提交或清理"
		return rep, 3
	}

	changes, err := listSyncChanges(ctx, gIn, from, to)
	if err != nil {
		rep.Error = RedactSecrets("列出变更清单失败: " + err.Error())
		return rep, 1
	}
	ops := make([]syncOp, 0, len(changes))
	entries := make([]SyncEntry, 0, len(changes))
	for _, ch := range changes {
		for _, item := range expandSyncChange(ch) {
			if syncExcluded(item.path, cfg.Sync.Exclude) {
				continue
			}
			op, entry, err := planSyncItem(ctx, gIn, cfg.OpenRepo, from, to, item)
			if err != nil {
				rep.Entries = entries
				rep.Error = RedactSecrets("判定文件变更失败: " + err.Error())
				return rep, 1
			}
			ops = append(ops, op)
			entries = append(entries, entry)
		}
	}
	rep.Entries = entries
	if len(entries) == 0 {
		hooks.progressf("无需同步")
		if opts.Apply {
			if err := writeLastSyncFrom(cfg, to); err != nil {
				rep.Error = RedactSecrets("记录 last_sync_from 失败: " + err.Error())
				return rep, 1
			}
		}
		return rep, 0
	}

	reportSyncEntries(entries, hooks)
	manual := 0
	for _, e := range entries {
		if e.Action == SyncActionManual {
			manual++
		}
	}
	if manual > 0 {
		rep.Error = RedactSecrets(fmt.Sprintf("%d 个文件需人工处理，未做任何改动", manual))
		for _, e := range entries {
			if e.Action == SyncActionManual {
				hooks.progressf("需人工处理: %s (%s) %s", e.Path, e.Status, e.Reason)
			}
		}
		return rep, 5
	}
	if !opts.Apply {
		hooks.progressf("仅报告（未加 --apply）：以上 %d 个文件可自动同步，未改动任何文件", len(entries))
		return rep, 0
	}

	// 落地：写入、删除；新建文件 git add -N（登记为已跟踪但不暂存内容）。
	if err := applySyncOps(ctx, gOpen, cfg.OpenRepo, ops); err != nil {
		rbErr := rollbackSyncOps(ctx, gOpen, cfg.OpenRepo, ops)
		if rbErr != nil {
			rep.Error = RedactSecrets(fmt.Sprintf("落地失败: %v；回滚也失败: %v", err, rbErr))
			return rep, 1
		}
		rep.RolledBack = true
		rep.Error = RedactSecrets("落地失败，已整体回滚: " + err.Error())
		return rep, 1
	}
	rep.Applied = true
	hooks.progressf("已落地 %d 个文件，运行脱敏检查...", len(ops))

	checkRes, err := Check(ctx, cfg)
	if err != nil {
		rbErr := rollbackSyncOps(ctx, gOpen, cfg.OpenRepo, ops)
		if rbErr != nil {
			rep.Error = RedactSecrets(fmt.Sprintf("落地后检查失败: %v；回滚也失败: %v", err, rbErr))
			return rep, 1
		}
		rep.Applied = false
		rep.RolledBack = true
		rep.Error = RedactSecrets("落地后检查失败，已整体回滚: " + err.Error())
		return rep, 1
	}
	checkRep := checkRes.Report()
	rep.Check = SyncCheck{
		Hits:      len(checkRep.Hits),
		Accepted:  checkRep.Accepted,
		Unchecked: checkRep.Unchecked,
	}
	for _, h := range checkRep.Hits {
		src := ""
		if h.Source != "" {
			src = " [" + h.Source + "]"
		}
		hooks.progressf("%s:%d [%s] %s%s %s", h.Path, h.Line, h.Kind, h.Rule, src, h.Snippet)
	}
	if len(checkRep.Hits) > 0 || checkRep.Unchecked > 0 {
		rbErr := rollbackSyncOps(ctx, gOpen, cfg.OpenRepo, ops)
		if rbErr != nil {
			rep.Error = RedactSecrets(fmt.Sprintf("落地后检查有命中（命中 %d，未能检查 %d），回滚也失败: %v",
				len(checkRep.Hits), checkRep.Unchecked, rbErr))
			return rep, 1
		}
		rep.Applied = false
		rep.RolledBack = true
		if len(checkRep.Hits) > 0 {
			rep.Error = RedactSecrets(fmt.Sprintf("落地后检查发现 %d 处命中，已整体回滚", len(checkRep.Hits)))
		} else {
			rep.Error = RedactSecrets(fmt.Sprintf("落地后检查有 %d 个文件未能检查，已整体回滚", checkRep.Unchecked))
		}
		return rep, 2
	}

	// 通过：记录 last_sync_from 并生成建议的下一条推送命令。
	if err := writeLastSyncFrom(cfg, to); err != nil {
		rep.Error = RedactSecrets("记录 last_sync_from 失败: " + err.Error())
		return rep, 1
	}
	next, err := buildNextPushCommand(ctx, gIn, internalTop, to)
	if err != nil {
		rep.Error = RedactSecrets("生成建议的下一条命令失败: " + err.Error())
		return rep, 1
	}
	rep.Next = next
	hooks.progressf("同步完成，已记录 last_sync_from=%s", to)
	hooks.progressf("建议下一条命令：%s", next)
	return rep, 0
}

// syncChange 是 git diff --name-status -M -z 的一条原始记录。
type syncChange struct {
	status  string // 首字母：A/M/D/R/C/T 等
	oldPath string
	newPath string
}

// syncItem 展开后的单路径变更（重命名拆成一次删除加一次新增）。
type syncItem struct {
	path   string
	status string // A/M/D 或未知类型首字母
}

// syncOp 单个可落地操作（只有 Action=apply 的条目会生成）。
type syncOp struct {
	path    string
	status  string
	delete  bool
	newFile bool
	content []byte
}

// syncDecision 单文件判定结果。
type syncDecision struct {
	action  string
	reason  string
	content []byte
	delete  bool
}

// resolveCommit 把用户给出的提交号解析为内部仓的完整提交 SHA；为空、以 -
// 开头、含空白或不是提交都报错（由调用方映射前置失败退出码 3）。
func resolveCommit(ctx context.Context, g *Git, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, " \t\r\n") {
		return "", errors.New("提交号为空或含非法字符")
	}
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(out)
	if sha == "" {
		return "", errors.New("不是提交")
	}
	return sha, nil
}

// isAncestor 报告 from 是否为 to 的祖先（git merge-base --is-ancestor）。
func isAncestor(ctx context.Context, g *Git, from, to string) (bool, error) {
	args := []string{"merge-base", "--is-ancestor", from, to}
	res := g.raw(ctx, readOnlyGitOpts(), g.effectiveTimeout(), args...)
	switch {
	case res.Started && !res.TimedOut && !res.Canceled && res.StartErr == nil && res.ExitCode == 0:
		return true, nil
	case res.Started && !res.TimedOut && !res.Canceled && res.StartErr == nil && res.ExitCode == 1:
		return false, nil
	default:
		cause := gitCmdError(args, res)
		if cause == nil {
			cause = errors.New("无法判断祖先关系")
		}
		return false, cause
	}
}

// listSyncChanges 列出内部仓 from..to 的变更（git diff --name-status -M -z，
// 限定仓库根 `.`；-z 避免路径含空格/特殊字符时误切）。
func listSyncChanges(ctx context.Context, g *Git, from, to string) ([]syncChange, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(),
		"-c", "core.quotepath=false", "diff", "--name-status", "-M", "-z", from, to, "--", ".")
	if err != nil {
		return nil, err
	}
	changes := make([]syncChange, 0)
	if out == "" {
		return changes, nil
	}
	tokens := strings.Split(out, "\x00")
	for i := 0; i < len(tokens); {
		st := tokens[i]
		i++
		if st == "" {
			continue
		}
		kind := st[:1]
		if kind == "R" || kind == "C" {
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("解析 git diff --name-status 输出失败（%s 缺少路径）", st)
			}
			oldPath, newPath := tokens[i], tokens[i+1]
			i += 2
			changes = append(changes, syncChange{status: kind, oldPath: oldPath, newPath: newPath})
			continue
		}
		if i >= len(tokens) {
			return nil, fmt.Errorf("解析 git diff --name-status 输出失败（%s 缺少路径）", st)
		}
		p := tokens[i]
		i++
		changes = append(changes, syncChange{status: kind, oldPath: p, newPath: p})
	}
	return changes, nil
}

// expandSyncChange 把原始变更记录展开为单路径条目：R 拆成一次删除（旧路径）
// 加一次新增（新路径），C 按新增处理，其余保持原状态（未知类型由判定阶段交
// 人工）。
func expandSyncChange(ch syncChange) []syncItem {
	switch ch.status {
	case "A":
		return []syncItem{{path: ch.newPath, status: "A"}}
	case "M":
		return []syncItem{{path: ch.newPath, status: "M"}}
	case "D":
		return []syncItem{{path: ch.oldPath, status: "D"}}
	case "R":
		return []syncItem{
			{path: ch.oldPath, status: "D"},
			{path: ch.newPath, status: "A"},
		}
	case "C":
		return []syncItem{{path: ch.newPath, status: "A"}}
	default:
		return []syncItem{{path: ch.newPath, status: ch.status}}
	}
}

// planSyncItem 对单个文件做三方判定并生成落地操作与报告条目；不修改任何文件。
func planSyncItem(ctx context.Context, gIn *Git, openRepo, from, to string, item syncItem) (syncOp, SyncEntry, error) {
	entry := SyncEntry{Path: item.path, Status: item.status}
	target, err := syncTargetPath(openRepo, item.path)
	if err != nil {
		return syncOp{}, entry, err
	}
	switch item.status {
	case "A":
		theirs, err := readCommitFile(ctx, gIn, to, item.path)
		if err != nil {
			return syncOp{}, entry, err
		}
		exists, err := pathExists(target)
		if err != nil {
			return syncOp{}, entry, err
		}
		dec := decideAdd(theirs, exists)
		entry.Action = dec.action
		entry.Reason = dec.reason
		return syncOp{path: item.path, status: "A", newFile: true, content: dec.content}, entry, nil
	case "M":
		base, err := readCommitFile(ctx, gIn, from, item.path)
		if err != nil {
			return syncOp{}, entry, err
		}
		theirs, err := readCommitFile(ctx, gIn, to, item.path)
		if err != nil {
			return syncOp{}, entry, err
		}
		ours, exists, err := readWorktreeFile(target)
		if err != nil {
			return syncOp{}, entry, err
		}
		if !exists {
			entry.Action = SyncActionManual
			entry.Reason = "开源仓缺少该文件，无法三方合并，需人工处理"
			return syncOp{path: item.path, status: "M"}, entry, nil
		}
		dec, err := decideModify(ctx, base, ours, theirs)
		if err != nil {
			return syncOp{}, entry, err
		}
		entry.Action = dec.action
		entry.Reason = dec.reason
		return syncOp{path: item.path, status: "M", content: dec.content}, entry, nil
	case "D":
		base, err := readCommitFile(ctx, gIn, from, item.path)
		if err != nil {
			return syncOp{}, entry, err
		}
		ours, exists, err := readWorktreeFile(target)
		if err != nil {
			return syncOp{}, entry, err
		}
		dec := decideDelete(base, ours, exists)
		entry.Action = dec.action
		entry.Reason = dec.reason
		return syncOp{path: item.path, status: "D", delete: dec.delete}, entry, nil
	default:
		entry.Action = SyncActionManual
		entry.Reason = fmt.Sprintf("不支持的文件变更类型 %q，需人工处理", item.status)
		return syncOp{path: item.path, status: item.status}, entry, nil
	}
}

// syncTargetPath 把仓库相对路径 rel 解析到开源仓 root 下的平台绝对路径，并
// 校验路径不能为空、不是绝对路径/盘符、不含 .. 且不越出开源仓根目录。
func syncTargetPath(root, rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) || isAbsOrDrivePath(rel) {
		return "", fmt.Errorf("非法的仓库相对路径: %q", rel)
	}
	slashed := strings.ReplaceAll(rel, `\`, "/")
	if slashed == "." || slashed == ".." || strings.HasPrefix(slashed, "../") || strings.Contains(slashed, "/../") {
		return "", fmt.Errorf("非法的仓库相对路径: %q", rel)
	}
	cleanRoot := filepath.Clean(root)
	clean := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(slashed)))
	relToRoot, err := filepath.Rel(cleanRoot, clean)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return "", fmt.Errorf("路径越出开源仓: %q", rel)
	}
	return clean, nil
}

// readCommitFile 读取内部仓某次提交里 path 的完整内容（git cat-file blob）。
func readCommitFile(ctx context.Context, g *Git, rev, path string) ([]byte, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "cat-file", "blob", rev+":"+path)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// pathExists 报告路径在文件系统上是否存在（Lstat，不跟随符号链接判断存在性）。
func pathExists(target string) (bool, error) {
	_, err := os.Lstat(target)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// readWorktreeFile 读取开源仓工作区文件内容；不存在返回 exists=false。
func readWorktreeFile(target string) (data []byte, exists bool, err error) {
	info, lerr := os.Lstat(target)
	if lerr != nil {
		if errors.Is(lerr, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, lerr
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("路径是目录，无法作为文件处理: %s", target)
	}
	data, rerr := os.ReadFile(target)
	if rerr != nil {
		return nil, false, rerr
	}
	return data, true, nil
}

// isBinaryContent 报告内容是否含零字节（二进制判定）。
func isBinaryContent(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0
}

// normalizeLF 把 CRLF 统一为 LF；没有 CRLF 时原样返回。
func normalizeLF(data []byte) []byte {
	if !bytes.Contains(data, []byte("\r\n")) {
		return data
	}
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
}

// decideAdd 新增（A）判定：目标路径不得已在开源仓存在，否则交人工；可处理
// 则直接写入 theirs（文本统一 LF，二进制原样）。
func decideAdd(theirs []byte, targetExists bool) syncDecision {
	if targetExists {
		return syncDecision{action: SyncActionManual, reason: "目标路径在开源仓已存在，需人工处理"}
	}
	if isBinaryContent(theirs) {
		return syncDecision{action: SyncActionApply, reason: "新增二进制文件，直接写入", content: theirs}
	}
	return syncDecision{action: SyncActionApply, reason: "新增文本文件，直接写入", content: normalizeLF(theirs)}
}

// decideModify 修改（M）判定：文本先统一行尾；ours 与 base 相同则直接写
// theirs，否则用 git merge-file 做三方合并，无冲突写入合并结果、有冲突交人工。
// 二进制只在 ours 与 base 完全相同时替换，否则交人工（只信内容）。
func decideModify(ctx context.Context, base, ours, theirs []byte) (syncDecision, error) {
	if isBinaryContent(base) || isBinaryContent(ours) || isBinaryContent(theirs) {
		if bytes.Equal(ours, base) {
			return syncDecision{action: SyncActionApply, reason: "二进制文件：开源仓版本与起点相同，直接替换", content: theirs}, nil
		}
		return syncDecision{action: SyncActionManual, reason: "二进制文件：开源仓版本与起点不同，需人工处理"}, nil
	}
	b, o, t := normalizeLF(base), normalizeLF(ours), normalizeLF(theirs)
	if bytes.Equal(o, b) {
		return syncDecision{action: SyncActionApply, reason: "开源仓版本与起点相同，直接替换", content: t}, nil
	}
	merged, conflict, err := mergeText(ctx, o, b, t)
	if err != nil {
		return syncDecision{}, err
	}
	if conflict {
		return syncDecision{action: SyncActionManual, reason: "三方合并有冲突，需人工处理"}, nil
	}
	return syncDecision{action: SyncActionApply, reason: "三方合并无冲突", content: merged}, nil
}

// decideDelete 删除（D）判定：ours 与 base 相同（文本行尾统一后比较）才删除；
// 开源仓改过或文件不存在交人工。
func decideDelete(base, ours []byte, oursExists bool) syncDecision {
	if !oursExists {
		return syncDecision{action: SyncActionManual, reason: "删除的文件在开源仓不存在，无法确认与起点一致，需人工处理"}
	}
	if isBinaryContent(base) || isBinaryContent(ours) {
		if bytes.Equal(ours, base) {
			return syncDecision{action: SyncActionApply, reason: "二进制文件：开源仓版本与起点相同，删除文件", delete: true}
		}
		return syncDecision{action: SyncActionManual, reason: "删除的二进制文件在开源仓已改动，需人工处理"}
	}
	if bytes.Equal(normalizeLF(ours), normalizeLF(base)) {
		return syncDecision{action: SyncActionApply, reason: "开源仓版本与起点相同，删除文件", delete: true}
	}
	return syncDecision{action: SyncActionManual, reason: "删除的文件在开源仓已改动，需人工处理"}
}

// mergeText 用临时文件与 `git merge-file -p` 做三方合并（输入输出均为 LF）。
// 返回 conflict=true 表示合并有冲突（git merge-file 退出码 1..127）。
func mergeText(ctx context.Context, ours, base, theirs []byte) ([]byte, bool, error) {
	dir, err := os.MkdirTemp("", "zb-opensync-merge-*")
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	writeTmp := func(name string, data []byte) (string, error) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return "", err
		}
		return p, nil
	}
	oursPath, err := writeTmp("ours", ours)
	if err != nil {
		return nil, false, err
	}
	basePath, err := writeTmp("base", base)
	if err != nil {
		return nil, false, err
	}
	theirsPath, err := writeTmp("theirs", theirs)
	if err != nil {
		return nil, false, err
	}
	cmd := exec.Command("git", "merge-file", "-p", oursPath, basePath, theirsPath)
	cmd.Dir = dir
	res := RunCmd(ctx, cmd, DefaultGitTimeout)
	if res.TimedOut || res.Canceled {
		return nil, false, errors.New("git merge-file 超时或取消")
	}
	if !res.Started {
		if res.StartErr != nil {
			return nil, false, fmt.Errorf("git merge-file 启动失败: %w", res.StartErr)
		}
		return nil, false, errors.New("git merge-file 未启动")
	}
	if res.StartErr != nil {
		return nil, false, fmt.Errorf("git merge-file 执行异常: %w", res.StartErr)
	}
	if res.ExitCode == 0 {
		return normalizeLF([]byte(res.Stdout)), false, nil
	}
	if res.ExitCode > 0 && res.ExitCode < 128 {
		return nil, true, nil
	}
	detail := strings.TrimSpace(res.Stderr)
	if detail != "" {
		return nil, false, fmt.Errorf("git merge-file 失败（退出码 %d）: %s", res.ExitCode, detail)
	}
	return nil, false, fmt.Errorf("git merge-file 失败（退出码 %d）", res.ExitCode)
}

// applySyncOps 落地全部操作：写入/删除文件，随后对新建文件执行 git add -N
// （登记为已跟踪但不暂存内容，使随后的 push --commit 能提交它们）。
func applySyncOps(ctx context.Context, gOpen *Git, openRepo string, ops []syncOp) error {
	for _, op := range ops {
		target, err := syncTargetPath(openRepo, op.path)
		if err != nil {
			return err
		}
		if op.delete {
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("删除 %s 失败: %w", op.path, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("创建目录失败（%s）: %w", op.path, err)
		}
		mode := os.FileMode(0o644)
		if info, statErr := os.Stat(target); statErr == nil && info.Mode().IsRegular() {
			mode = info.Mode().Perm()
		}
		if err := os.WriteFile(target, op.content, mode); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", op.path, err)
		}
	}
	newPaths := make([]string, 0)
	for _, op := range ops {
		if op.newFile && !op.delete {
			newPaths = append(newPaths, op.path)
		}
	}
	if len(newPaths) > 0 {
		args := append([]string{"add", "-N", "--"}, newPaths...)
		if _, err := gOpen.Run(ctx, args...); err != nil {
			return fmt.Errorf("登记新文件失败: %w", err)
		}
	}
	return nil
}

// rollbackSyncOps 把落地后的文件恢复到运行前：改过/删过的已跟踪文件用
// git checkout -- 还原，新建文件删除并 git rm --cached 清掉索引登记。
func rollbackSyncOps(ctx context.Context, gOpen *Git, openRepo string, ops []syncOp) error {
	var errs []error
	tracked := make([]string, 0, len(ops))
	added := make([]string, 0, len(ops))
	for _, op := range ops {
		if op.delete || op.status == "M" {
			tracked = append(tracked, op.path)
		}
		if op.newFile && !op.delete {
			added = append(added, op.path)
		}
	}
	if len(tracked) > 0 {
		args := append([]string{"checkout", "--"}, tracked...)
		if _, err := gOpen.Run(ctx, args...); err != nil {
			errs = append(errs, fmt.Errorf("git checkout 还原失败: %w", err))
		}
	}
	for _, rel := range added {
		target, err := syncTargetPath(openRepo, rel)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("删除新建文件 %s 失败: %w", rel, err))
		}
		args := []string{"rm", "--cached", "-q", "-f", "--ignore-unmatch", "--", rel}
		if _, err := gOpen.Run(ctx, args...); err != nil {
			errs = append(errs, fmt.Errorf("git rm --cached %s 失败: %w", rel, err))
		}
	}
	return errors.Join(errs...)
}

// reportSyncEntries 把每个条目的判定打到进度钩子并汇总可自动/需人工数量。
func reportSyncEntries(entries []SyncEntry, hooks SyncHooks) {
	applyN, manualN := 0, 0
	for _, e := range entries {
		if e.Action == SyncActionApply {
			applyN++
		} else if e.Action == SyncActionManual {
			manualN++
		}
		if e.Reason != "" {
			hooks.progressf("%s %s [%s] %s", e.Status, e.Path, e.Action, e.Reason)
		} else {
			hooks.progressf("%s %s [%s]", e.Status, e.Path, e.Action)
		}
	}
	hooks.progressf("共 %d 个变更：可自动处理 %d，需人工处理 %d", len(entries), applyN, manualN)
}

// buildNextPushCommand 生成落地通过后建议的下一条推送命令：
// zb opensync push --commit --message "feat: 同步 <内部仓目录名> <to 短提交号>——<提交标题>"
func buildNextPushCommand(ctx context.Context, g *Git, internalTop, to string) (string, error) {
	shortOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "rev-parse", "--short", to)
	if err != nil {
		return "", err
	}
	short := strings.TrimSpace(shortOut)
	subjectOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "log", "-1", "--format=%s", to)
	if err != nil {
		return "", err
	}
	subject := strings.TrimSpace(subjectOut)
	if idx := strings.IndexAny(subject, "\r\n"); idx >= 0 {
		subject = subject[:idx]
	}
	repoName := filepath.Base(internalTop)
	return fmt.Sprintf(`zb opensync push --commit --message "feat: 同步 %s %s——%s"`, repoName, short, subject), nil
}
