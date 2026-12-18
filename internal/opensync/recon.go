package opensync

// recon.go：zb opensync recon 的实现——只读对账：报告内部仓从基线（--from
// 优先，缺省取 state.last_sync_from）到 HEAD 之间尚未同步到开源仓的提交清单
// 与差异文件数。不写 state、不动开源仓工作区、不做任何推送/拉取；退出码
// 0/1/2/3 由本文件常量给出（recon 自管退出码，与 sync/push 互不影响）。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// reconMaxCommits 单次对账最多列出的未同步提交数（防极端大区间刷屏；达到
// 上限视为可能未列全，报告中以 truncated 标记）。
const reconMaxCommits = 200

// recon 退出码（独立子命令自管，与 push/sync 的退出码语义互不影响）。
const (
	ReconCodeSynced     = 0 // 已同步：区间无提交且差异文件 0
	ReconCodeRuntime    = 1 // 运行错误（仓库、git、基线解析失败等）
	ReconCodeStale      = 2 // 有未同步：区间有提交或差异文件非 0（或用法错）
	ReconCodeNoBaseline = 3 // 缺基线：未给 --from 且 state 无 last_sync_from
)

// ReconOptions recon 行为开关（与 CLI 参数一一对应）。
type ReconOptions struct {
	From string
}

// ReconHooks CLI 输出钩子：Progress 收人类可读进度（--json 时由调用方打到
// stderr）。
type ReconHooks struct {
	Progress func(format string, args ...any)
}

func (h ReconHooks) progressf(format string, args ...any) {
	if h.Progress == nil {
		return
	}
	h.Progress(format, args...)
}

// ReconCommit 对账清单中的一条未同步提交（内部仓基线..HEAD 的 git log 行）。
type ReconCommit struct {
	Hash    string `json:"hash"`
	Date    string `json:"date"` // --date=short（YYYY-MM-DD，作者日期）
	Subject string `json:"subject"`
}

// ReconReport 是 recon --json 的输出结构（字段名供脚本消费）。stale_commits
// 恒为数组（可为空）；Truncated 表示提交数达到上限、更早提交可能未列出。
type ReconReport struct {
	From         string        `json:"from"`
	Head         string        `json:"head"`
	StaleCommits []ReconCommit `json:"stale_commits"`
	DiffFiles    int           `json:"diff_files"`
	Truncated    bool          `json:"truncated,omitempty"`
	Error        string        `json:"error,omitempty"`
}

func newReconReport() *ReconReport {
	return &ReconReport{StaleCommits: []ReconCommit{}}
}

// Recon 执行只读对账并返回报告与退出码：
//
//	0 已同步（区间无提交且差异文件 0）/ 1 运行错误 /
//	2 有未同步（区间有提交或差异文件非 0）/ 3 缺基线。
//
// 基线：--from 优先；否则取 state 的 last_sync_from；两者都没有退出码 3。
// 给了 --from 但在内部仓解析不到提交按运行错误（退出码 1）处理，不占用 3。
func Recon(ctx context.Context, cfg *Config, opts ReconOptions, hooks ReconHooks) (*ReconReport, int) {
	rep := newReconReport()
	if cfg == nil {
		rep.Error = "配置为空"
		return rep, ReconCodeRuntime
	}
	// 内部仓 = 配置文件所在目录的 git 顶层（与 sync 的定位一致）。
	gCfg := NewGit(cfg.ConfigDir)
	internalTop, err := gCfg.TopLevel(ctx)
	if err != nil {
		rep.Error = RedactSecrets("配置文件所在目录不在 git 仓库中: " + err.Error())
		return rep, ReconCodeRuntime
	}
	gIn := NewGit(internalTop)

	// 起点：--from 缺省取 state.last_sync_from；缺失时明确提示先建立基线。
	fromRaw := strings.TrimSpace(opts.From)
	if fromRaw == "" {
		st, _ := readStateFile(cfg)
		fromRaw = strings.TrimSpace(st.LastSyncFrom)
		if fromRaw == "" {
			rep.Error = "缺少对账基线：state 中没有 last_sync_from，请先跑一次 zb opensync sync --apply 建立基线，或用 --from <提交> 指定"
			return rep, ReconCodeNoBaseline
		}
	}
	from, err := resolveCommit(ctx, gIn, fromRaw)
	if err != nil {
		rep.Error = RedactSecrets(fmt.Sprintf("对账基线 %q 在内部仓不存在或无效: %v", fromRaw, err))
		return rep, ReconCodeRuntime
	}
	head, err := resolveCommit(ctx, gIn, "HEAD")
	if err != nil {
		rep.Error = RedactSecrets("读取内部仓 HEAD 失败: " + err.Error())
		return rep, ReconCodeRuntime
	}
	rep.From, rep.Head = from, head

	// 未同步提交：基线..HEAD 的 git log（%h|%ad|%s，日期 short；-n 上限防极端）。
	// 用解析后的完整 SHA 作区间端点，避免对账中途 HEAD 移动导致区间漂移。
	logOut, err := gIn.RunOpts(ctx, readOnlyGitOpts(),
		"log", "--date=short", "--format=%h|%ad|%s",
		"-n", strconv.Itoa(reconMaxCommits), from+".."+head)
	if err != nil {
		rep.Error = RedactSecrets("读取未同步提交清单失败: " + err.Error())
		return rep, ReconCodeRuntime
	}
	stale := make([]ReconCommit, 0)
	if strings.TrimSpace(logOut) != "" {
		lines := strings.Split(strings.TrimRight(logOut, "\n"), "\n")
		if len(lines) >= reconMaxCommits {
			rep.Truncated = true // 恰好达到上限：更早的提交可能未列出
		}
		for _, line := range lines {
			// %s 主题里可能含 |，只按前两个分隔符切三段。
			parts := strings.SplitN(line, "|", 3)
			if len(parts) != 3 {
				rep.Error = RedactSecrets(fmt.Sprintf("解析 git log 输出失败（缺分隔符）: %q", line))
				return rep, ReconCodeRuntime
			}
			stale = append(stale, ReconCommit{Hash: parts[0], Date: parts[1], Subject: parts[2]})
		}
	}
	rep.StaleCommits = stale

	// 差异文件数：基线到 HEAD 的变更清单（复用 sync 的 listSyncChanges，只读）。
	changes, err := listSyncChanges(ctx, gIn, from, head)
	if err != nil {
		rep.Error = RedactSecrets("统计差异文件数失败: " + err.Error())
		return rep, ReconCodeRuntime
	}
	rep.DiffFiles = len(changes)

	if len(rep.StaleCommits) == 0 && rep.DiffFiles == 0 {
		hooks.progressf("已同步：基线 %s 到 HEAD %s 无未同步提交、无差异文件", from, head)
		return rep, ReconCodeSynced
	}
	hooks.progressf("有未同步：基线 %s 到 HEAD %s 共 %d 条未同步提交、%d 个差异文件",
		from, head, len(rep.StaleCommits), rep.DiffFiles)
	for _, c := range rep.StaleCommits {
		hooks.progressf("%s %s %s", c.Hash, c.Date, c.Subject)
	}
	if rep.Truncated {
		hooks.progressf("提交清单达到上限 %d 条，可能未列全", reconMaxCommits)
	}
	return rep, ReconCodeStale
}
