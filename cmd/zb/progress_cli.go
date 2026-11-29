// progress_cli.go：zb progress 子命令族（2026-11-28 进度台账 db 化）。
//
// 状态以 <data>/ledger/<pid>.db 的 events(kind=progress) 为唯一事实源：
//   - add：证据门（done 必须真实 commit、--task 必须存在；claimed 必须带
//     summary），校验失败 exit 2 且不写库；
//   - list/show：同 slug 取最新事件（当前状态唯一），按日期/seq 倒序；
//   - sync：渲染进 AGENTS.md 的 <!-- zb-progress:begin/end --> 标记块
//     （只替换标记之间内容，幂等；--dry-run 不写盘）。
//
// 退出码：0 成功 / 2 证据校验或参数失败 / 1 内部错误。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"zb/internal/ledger"
	"zb/internal/paths"
)

// progressUsage 是 zb progress 的帮助文本。
const progressUsage = `zb progress — 进度台账 CLI（db 唯一事实源；台账无记录=未完成）

用法:
  zb progress add --status doing|done|blocked|claimed [--slug S] [--commit SHA]
                  [--task PATH] [--summary TEXT] [--date YYYY-MM-DD]
                  [--dir D] [--data D]
                                                   写一条进度（done 必须给真实 commit：
                                                   git cat-file -e 校验通过才落库；--task
                                                   提供时必须存在，含 task/archive/**
                                                   归档；claimed 必须带 --summary，
                                                   表示无法机验的声明）
  zb progress list [--status S] [--limit 20] [--json] [--dir D] [--data D]
                                                   当前状态列表（同 slug 取最新，日期倒序；
                                                   --status done 不返回 claimed）
  zb progress show <slug> [--json] [--dir D] [--data D]
                                                   单条进度详情
  zb progress sync [--file P] [--dry-run] [--dir D] [--data D]
                                                   渲染最新 8 条进 AGENTS.md 的
                                                   <!-- zb-progress:begin/end --> 标记块
                                                   （只改标记之间；连续两次逐字节相等）
  zb progress help                                 本帮助

退出码：0 成功 / 2 证据校验或参数失败 / 1 内部错误
`

// cmdProgress 是 zb progress 入口（main.go 单行注册，自带退出码语义）。
func cmdProgress(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, progressUsage)
		return 2
	}
	switch args[0] {
	case "add":
		return cmdProgressAdd(args[1:])
	case "list":
		return cmdProgressList(args[1:])
	case "show":
		return cmdProgressShow(args[1:])
	case "sync":
		return cmdProgressSync(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, progressUsage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "未知 progress 子命令: %s（可用: add/list/show/sync）\n", args[0])
	return 2
}

// cmdProgressAdd 写一条进度（完整证据门在 ledger.AddProgressChecked）。
func cmdProgressAdd(args []string) int {
	fs := flag.NewFlagSet("progress add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, progressUsage) }
	data := fs.String("data", paths.DBDir(), "数据目录（台账库所在数据根）")
	dir := fs.String("dir", "", "项目根目录（缺省当前工作目录）")
	slug := fs.String("slug", "", "进度 slug（缺省由 --task/--summary 生成）")
	status := fs.String("status", "", "doing|done|blocked|claimed（必填）")
	commit := fs.String("commit", "", "真实 git commit（done 必填）")
	task := fs.String("task", "", "计划文件路径（提供时必须存在）")
	summary := fs.String("summary", "", "一句话状态（claimed 必填）")
	date := fs.String("date", "", "日期 YYYY-MM-DD（缺省今天）")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "多余的参数: %v\n", fs.Args())
		return 2
	}
	if *status == "" {
		fmt.Fprintln(os.Stderr, "用法: zb progress add --status doing|done|blocked|claimed …")
		return 2
	}
	root, err := progressRoot(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 2
	}
	st, err := ledger.Open(*data, root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 打开台账库: %v\n", err)
		return progressExitCode(err)
	}
	defer st.Close()
	res, err := st.AddProgressChecked(root, ledger.ProgressEntry{
		Slug: *slug, Status: *status, Date: *date,
		Summary: *summary, Commit: *commit, Task: *task,
	}, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return progressExitCode(err)
	}
	fmt.Printf("已记录进度 %s [%s] seq=%d\n", res.Entry.Slug, res.Entry.Status, res.Seq)
	if res.Truncated {
		fmt.Fprintf(os.Stderr, "提示: --summary 超长已截断至 %d 字节\n", ledger.ProgressSummaryMax)
	}
	return 0
}

// cmdProgressList 当前状态列表（--json 输出合法 JSON 数组）。
func cmdProgressList(args []string) int {
	fs := flag.NewFlagSet("progress list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, progressUsage) }
	data := fs.String("data", paths.DBDir(), "数据目录（台账库所在数据根）")
	dir := fs.String("dir", "", "项目根目录（缺省当前工作目录）")
	status := fs.String("status", "", "状态过滤（doing|done|blocked|claimed）")
	limit := fs.Int("limit", 20, "最多返回条数（<=0 不限）")
	asJSON := fs.Bool("json", false, "JSON 数组输出")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "多余的参数: %v\n", fs.Args())
		return 2
	}
	if *status != "" && !ledger.IsProgressStatus(*status) {
		fmt.Fprintf(os.Stderr, "ERROR: --status %q 非法（doing|done|blocked|claimed）\n", *status)
		return 2
	}
	root, err := progressRoot(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 2
	}
	st, err := ledger.Open(*data, root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 打开台账库: %v\n", err)
		return progressExitCode(err)
	}
	defer st.Close()
	entries, err := st.ListProgress(ledger.ProgressFilter{Status: *status, Limit: *limit})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	if *asJSON {
		b, err := json.MarshalIndent(entries, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 编码 JSON: %v\n", err)
			return 1
		}
		fmt.Println(string(b))
		return 0
	}
	if len(entries) == 0 {
		fmt.Println("（无进度记录）")
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "日期\t状态\tslug\t摘要\t证据\t任务")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			e.Date, e.Status, e.Slug, progressOneLine(e.Summary), progressEvidence(e), progressOneLine(e.Task))
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 输出列表: %v\n", err)
		return 1
	}
	return 0
}

// cmdProgressShow 单条进度详情。
func cmdProgressShow(args []string) int {
	fs := flag.NewFlagSet("progress show", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, progressUsage) }
	data := fs.String("data", paths.DBDir(), "数据目录（台账库所在数据根）")
	dir := fs.String("dir", "", "项目根目录（缺省当前工作目录）")
	asJSON := fs.Bool("json", false, "JSON 对象输出")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "用法: zb progress show <slug>")
		return 2
	}
	slug := fs.Arg(0)
	root, err := progressRoot(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 2
	}
	st, err := ledger.Open(*data, root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 打开台账库: %v\n", err)
		return progressExitCode(err)
	}
	defer st.Close()
	e, err := st.GetProgress(slug)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	if e == nil {
		fmt.Fprintf(os.Stderr, "未找到进度: %s\n", slug)
		return 2
	}
	if *asJSON {
		b, err := json.MarshalIndent(e, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 编码 JSON: %v\n", err)
			return 1
		}
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("slug: %s\n", e.Slug)
	fmt.Printf("状态: %s（%s）\n", e.Status, progressStatusLabel(e.Status))
	fmt.Printf("日期: %s\n", e.Date)
	if e.Summary != "" {
		fmt.Printf("摘要: %s\n", e.Summary)
	}
	fmt.Printf("证据: %s（proof_kind=%s）\n", progressEvidence(*e), e.ProofKind)
	if e.Task != "" {
		fmt.Printf("任务: %s\n", e.Task)
	}
	fmt.Printf("seq: %d  记录: %s\n", e.Seq, e.Ts)
	return 0
}

// cmdProgressSync 渲染进 AGENTS.md 标记块（只改标记之间；幂等）。
func cmdProgressSync(args []string) int {
	fs := flag.NewFlagSet("progress sync", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, progressUsage) }
	data := fs.String("data", paths.DBDir(), "数据目录（台账库所在数据根）")
	dir := fs.String("dir", "", "项目根目录（缺省当前工作目录）")
	file := fs.String("file", "", "目标文件（缺省 <dir>/AGENTS.md）")
	dryRun := fs.Bool("dry-run", false, "只打印将写入的块，不写盘")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "多余的参数: %v\n", fs.Args())
		return 2
	}
	root, err := progressRoot(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 2
	}
	target := *file
	if target == "" {
		target = filepath.Join(root, "AGENTS.md")
	}
	st, err := ledger.Open(*data, root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 打开台账库: %v\n", err)
		return progressExitCode(err)
	}
	defer st.Close()
	entries, err := st.ListProgress(ledger.ProgressFilter{Limit: ledger.ProgressRenderMax})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	changed, block, err := ledger.SyncProgressFile(entries, target, *dryRun)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return progressExitCode(err)
	}
	if *dryRun {
		fmt.Println(block)
		fmt.Fprintf(os.Stderr, "（dry-run：未写入 %s）\n", target)
		return 0
	}
	if !changed {
		fmt.Printf("无变更：%s 标记块已是最新\n", target)
		return 0
	}
	fmt.Printf("已更新 %s（标记块 %d 条）\n", target, len(entries))
	return 0
}

// progressReorderArgs flag 包遇首个非 flag 参数即停止解析，而 show <slug>
// [--json] 要求 flag 可跟在位置参数之后（语义同 internal/ledger
// reorderPositionals）：flag（含其值）前置、位置参数后置再交 fs.Parse。
func progressReorderArgs(fs *flag.FlagSet, args []string) []string {
	boolFlag := func(tok string) bool {
		f := fs.Lookup(strings.TrimLeft(tok, "-"))
		if f == nil {
			return false
		}
		bv, ok := f.Value.(interface{ IsBoolFlag() bool })
		return ok && bv.IsBoolFlag()
	}
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			flags = append(flags, tok)
			if !strings.Contains(tok, "=") && !boolFlag(tok) &&
				i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, tok)
	}
	return append(flags, pos...)
}

// progressRoot 解析项目根（--dir 缺省 cwd，绝对化）。
func progressRoot(dir string) (string, error) {
	if dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("解析 --dir %s: %w", dir, err)
		}
		return abs, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("取当前目录: %w", err)
	}
	return cwd, nil
}

// progressExitCode 证据/参数错（os.ErrInvalid）→ 2，其余内部错误 → 1。
func progressExitCode(err error) int {
	if errors.Is(err, os.ErrInvalid) {
		return 2
	}
	return 1
}

// progressEvidence 文本证据（done=commit short；claimed=未验证）。
func progressEvidence(e ledger.ProgressEntry) string {
	switch e.Status {
	case ledger.ProgressDone:
		short := e.Commit
		if len(short) > 7 {
			short = short[:7]
		}
		return "commit " + short
	case ledger.ProgressClaimed:
		return "未验证"
	}
	return "-"
}

// progressStatusLabel 状态中文标签（show 输出用）。
func progressStatusLabel(status string) string {
	switch status {
	case ledger.ProgressDoing:
		return "进行中"
	case ledger.ProgressDone:
		return "已完成（证据已机验）"
	case ledger.ProgressBlocked:
		return "阻塞"
	case ledger.ProgressClaimed:
		return "未验证声明"
	}
	return status
}

// progressOneLine 单行化（表格/行输出防换行破坏布局）。
func progressOneLine(s string) string {
	if s == "" {
		return "-"
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '\n' || r == '\r' {
			r = ' '
		}
		out = append(out, r)
	}
	if len(out) > 60 {
		return string(out[:60]) + "…"
	}
	return string(out)
}
