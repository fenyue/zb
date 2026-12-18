// opensync.go：zb opensync 子命令族（2026-12-18）：开源脱敏仓检查、对账、等价同步与推送。
// check 只读扫描；recon 只读对账（内部仓基线到 HEAD 的未同步提交与差异文件数）；
// sync 把内部仓提交范围按导出边界搬到开源仓；push 检查通过后换路推送并核验
// 远端提交号。参数解析、输出与退出码壳在本文件，配置/扫描/git/recon/push/sync
// 在 internal/opensync。
// 退出码：check 0 干净 / 2 有命中或用法错 / 1 运行错误；
// recon 0 已同步（无未同步提交且差异文件 0）/ 1 运行错误 /
// 2 有未同步（未知参数等用法错也用 2）/ 3 缺基线；
// sync 0 成功或无需同步 / 1 运行错误 / 2 落地后检查有命中（已回滚）/ 3 前置不通过 /
// 5 有文件需人工处理（未做任何改动）；
// push 0 成功 / 2 用法错或检查有命中 / 3 前置不通过 / 4 测试失败或超时 /
// 5 全部路线失败 / 6 远端与本地不一致 / 1 其他运行错误。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"zb/internal/opensync"
)

const opensyncUsageText = `zb opensync — 开源脱敏仓检查、等价同步与推送

用法:
  zb opensync check [--config <路径>] [--json]
      扫描开源仓将被推送的内容：工作区已跟踪文件与暂存区差异版本（命中标注「暂存区」）；
      子模块与符号链接记未扫不算失败，二进制记未扫。
      --config：配置文件路径；缺省按 环境变量 ZB_OPENSYNC_CONFIG →
     当前目录逐级向上找 ops/opensync.json。
      --json：stdout 只输出一个 JSON 对象（结果字段 ok/files_scanned/hits/
      accepted/binary_skipped/binary_skipped_files/submodule_skipped/symlink_skipped/unchecked）。
      退出码：0 干净 / 2 有命中 / 1 运行错误（配置、词表、仓库、未能检查）
  zb opensync sync [--config <路径>] [--from <提交>] [--to <提交>] [--apply] [--json]
      把内部仓（配置文件所在目录的 git 顶层）from..to 范围内的变更按导出边界搬到开源仓。
      --from 缺省取 state 的 last_sync_from（缺失则 exit 3 并提示先给 --from）；
      --to 缺省取内部仓 HEAD；不带 --apply 只报告不改文件。
      逐文件三方判定（统一行尾后直接替换/三方合并/删除，二进制只在起点相同时替换）；
      任一文件需人工处理则一个都不改（exit 5）。
      --apply 全部可自动处理才落地（新建文件 git add -N 登记为已跟踪），随后跑脱敏检查：
      有命中或未能检查整体回滚（exit 2）；通过则记录 last_sync_from 并打印下一条 push 命令。
      --json：stdout 只输出一个 JSON 对象，人类可读进度打到 stderr。
      退出码：0 成功或无需同步 / 1 运行错误 / 2 落地后检查有命中（已回滚）/
      3 前置不通过 / 5 有文件需人工处理（未做任何改动）。
  zb opensync recon [--config <路径>] [--from <提交>] [--json]
      对账内部仓哪些提交还没同步到开源仓：基线（--from 优先，缺省取 state 的
      last_sync_from）到 HEAD 的未同步提交清单（最多 200 条，达上限标
      truncated）与差异文件数。
      只读：不写 state、不动开源仓工作区、不推送不拉取。
      --json：stdout 只输出一个 JSON 对象（恒含 stale_commits 数组（可为空）
      与 diff_files 数字段，另有 from/head/truncated）。
      退出码：0 已同步（无未同步提交且差异文件 0）/ 2 有未同步（未知参数等
      用法错也用 2）/ 1 运行错误 / 3 缺基线（未给 --from 且 state 无
      last_sync_from，先跑 sync --apply 建基线或给 --from）。
  zb opensync push [--config <路径>] [--commit --message <文本>] [--skip-tests] [--dry-run] [--json]
      检查通过后把开源仓的 open_branch 分支推送到远端并核验远端提交号。
      --commit：只提交已跟踪改动（需配非空的 --message；测试后复检，提交失败还原暂存区）；
      --message 不能单独使用；--skip-tests：跳过 test_cmd；
      配置 push_no_verify=true 时 git push 带 --no-verify（跳过仓库的 pre-push
      与 commit 钩子）；pre-push 钩子只在首条实跑路线执行（被跳过的前导路线
      不占名额），后续实跑路线一律 --no-verify（gofmt/test_cmd 门在循环外已
      单跑）；与 --skip-tests 同时生效会被拒绝（exit 2，本地将没有任何测试
      关卡）；
      配置 gofmt=true 时在 test_cmd 之前（--skip-tests 时同样）运行 gofmt -l .，
      有任何输出即停在测试步骤（exit 4，说明列出的文件）；
      --dry-run：只打印计划、未跟踪文件与本地检查报告，不跑测试、不提交、不联网；
      --json：stdout 只输出一个 JSON 对象，人类可读进度打到 stderr。
      永不 force；核验读推送地址；mirror 远端拒绝推送。
      退出码：0 成功 / 2 用法错或检查有命中 / 3 前置不通过 /
      4 测试失败或超时 / 5 全部推送路线失败 / 6 远端与本地不一致 / 1 其他错误。
`

// opensyncUsage 打印用法。
func opensyncUsage(w io.Writer) {
	fmt.Fprint(w, opensyncUsageText)
}

// cmdOpensync 是 zb opensync 入口（main.go 单行注册，自带退出码语义）。
func cmdOpensync(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		opensyncUsage(stdout)
		return 2
	}
	switch args[0] {
	case "check":
		return cmdOpensyncCheck(args[1:], stdout, stderr)
	case "sync":
		return cmdOpensyncSync(args[1:], stdout, stderr)
	case "recon":
		return cmdOpensyncRecon(args[1:], stdout, stderr)
	case "push":
		return cmdOpensyncPush(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		opensyncUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "未知 opensync 子命令: %s\n", opensync.RedactSecrets(args[0]))
		opensyncUsage(stderr)
		return 2
	}
}

// cmdOpensyncCheck 解析 check 参数：只接受 --config 与 --json，未知参数
// 打印用法返回 2；配置/扫描错误脱敏后打到 stderr 返回 1。
func cmdOpensyncCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("opensync check", flag.ContinueOnError)
	// flag 包自带的报错输出已关闭：错误文本统一走 RedactSecrets 后再打 stderr。
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	configPath := fs.String("config", "", "配置文件路径")
	asJSON := fs.Bool("json", false, "以 JSON 输出检查结果")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			opensyncUsage(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(err.Error()))
		opensyncUsage(stderr)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: %s\n",
			opensync.RedactSecrets(fmt.Sprintf("opensync check 未知参数: %v", fs.Args())))
		opensyncUsage(stderr)
		return 2
	}
	ctx := context.Background()
	emitJSON := *asJSON

	cfg, err := opensync.LoadConfig(ctx, *configPath)
	if err != nil {
		return opensyncFail(stdout, stderr, emitJSON, "加载配置: "+err.Error())
	}
	res, err := opensync.Check(ctx, cfg)
	if err != nil {
		return opensyncFail(stdout, stderr, emitJSON, "扫描开源仓: "+err.Error())
	}
	report := res.Report()
	for _, u := range report.UncheckedFiles {
		fmt.Fprintf(stderr, "ERROR: %s\n",
			opensync.RedactSecrets(fmt.Sprintf("未能检查 %s: %s", u.Path, u.Error)))
	}
	if emitJSON {
		data, err := json.Marshal(report)
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: %s\n",
				opensync.RedactSecrets("序列化检查结果: "+err.Error()))
			return 1
		}
		fmt.Fprintln(stdout, string(data))
	} else {
		for _, h := range report.Hits {
			src := ""
			if h.Source != "" {
				src = " [" + h.Source + "]"
			}
			fmt.Fprintf(stdout, "%s:%d [%s] %s%s %s\n", h.Path, h.Line, h.Kind, h.Rule, src, h.Snippet)
		}
		fmt.Fprintf(stdout, "扫描文件 %d，命中 %d，二进制未扫 %d，未能检查 %d\n",
			report.FilesScanned, len(report.Hits), report.BinarySkipped, report.Unchecked)
		fmt.Fprintf(stdout, "%s\n", report.SkippedSummary())
		fmt.Fprintf(stdout, "已接受的既有命中 %d 处\n", report.Accepted)
	}
	if report.Unchecked > 0 {
		return 1
	}
	if len(report.Hits) > 0 {
		return 2
	}
	return 0
}

// opensyncFail 统一错误出口：错误文本过 RedactSecrets 后打到 stderr；
// --json 模式下同时向 stdout 输出一个空结果 JSON 对象（保证 stdout 恒为
// 合法 JSON、不混人类可读文字）。
func opensyncFail(stdout, stderr io.Writer, emitJSON bool, msg string) int {
	fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
	if emitJSON {
		rep := &opensync.CheckReport{OK: false, Hits: []opensync.Hit{}, BinarySkippedFiles: []string{}}
		if data, err := json.Marshal(rep); err == nil {
			fmt.Fprintln(stdout, string(data))
		}
	}
	return 1
}

// cmdOpensyncSync 解析 sync 参数并按契约执行：未知参数/多余位置参数退出码 2；
// 其余退出码由 opensync.Sync 给出（0 成功或无需同步 / 1 运行错误 / 2 检查有
// 命中已回滚 / 3 前置不通过 / 5 有文件需人工处理）。--json 时 stdout 只输出
// 一个合法 JSON 对象，进度与错误都走 stderr。
func cmdOpensyncSync(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("opensync sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	configPath := fs.String("config", "", "配置文件路径")
	from := fs.String("from", "", "同步起点提交（缺省取 state 的 last_sync_from）")
	to := fs.String("to", "", "同步终点提交（缺省取内部仓 HEAD）")
	apply := fs.Bool("apply", false, "落地全部可自动处理的改动（缺省只报告）")
	asJSON := fs.Bool("json", false, "以 JSON 输出同步报告")
	emitJSON := *asJSON || opensyncArgsWantJSON(args)
	failureRep := func(msg string) *opensync.SyncReport {
		return &opensync.SyncReport{
			Entries: []opensync.SyncEntry{},
			Error:   opensync.RedactSecrets(msg),
		}
	}
	emit := func(rep *opensync.SyncReport) error {
		data, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(data))
		return err
	}
	usageFail := func(msg string) int {
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
		opensyncUsage(stderr)
		if emitJSON {
			if err := emit(failureRep(msg)); err != nil {
				fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化同步报告: "+err.Error()))
			}
		}
		return 2
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			opensyncUsage(stdout)
			return 0
		}
		return usageFail(err.Error())
	}
	emitJSON = *asJSON
	if fs.NArg() > 0 {
		return usageFail(fmt.Sprintf("opensync sync 未知参数: %v", fs.Args()))
	}
	progressWriter := stdout
	if emitJSON {
		progressWriter = stderr
	}
	hooks := opensync.SyncHooks{
		Progress: func(format string, args ...any) {
			fmt.Fprintln(progressWriter, opensync.RedactSecrets(fmt.Sprintf(format, args...)))
		},
	}
	ctx := context.Background()
	cfg, err := opensync.LoadConfig(ctx, *configPath)
	if err != nil {
		msg := "加载配置: " + err.Error()
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
		if emitJSON {
			if err := emit(failureRep(msg)); err != nil {
				fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化同步报告: "+err.Error()))
			}
		}
		return 1
	}
	rep, code := opensync.Sync(ctx, cfg, opensync.SyncOptions{
		From:  *from,
		To:    *to,
		Apply: *apply,
	}, hooks)
	if emitJSON {
		if err := emit(rep); err != nil {
			fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化同步报告: "+err.Error()))
			return 1
		}
	}
	if code != 0 && rep.Error != "" {
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(rep.Error))
	}
	return code
}

// cmdOpensyncPush 解析 push 参数并按契约执行：用法错退出码 2（--commit 需要
// 非空 --message、未知参数/多余位置参数）；其余退出码由 opensync.Push 给出。
// --json 时 stdout 只输出一个合法 JSON 对象，进度与测试输出都走 stderr。
func cmdOpensyncPush(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("opensync push", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	configPath := fs.String("config", "", "配置文件路径")
	commit := fs.Bool("commit", false, "提交已跟踪改动后再推送")
	message := fs.String("message", "", "提交信息（与 --commit 搭配）")
	skipTests := fs.Bool("skip-tests", false, "跳过 test_cmd")
	dryRun := fs.Bool("dry-run", false, "只打印计划与本地检查报告")
	asJSON := fs.Bool("json", false, "以 JSON 输出推送报告")
	emitJSON := *asJSON || opensyncArgsWantJSON(args)
	emit := func(rep *opensync.PushReport) error {
		data, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(data))
		return err
	}
	usageFail := func(msg string) int {
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
		opensyncUsage(stderr)
		if emitJSON {
			if err := emit(opensyncFailurePushReport(opensync.StepUsage, msg)); err != nil {
				fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化推送报告: "+err.Error()))
			}
		}
		return 2
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			opensyncUsage(stdout)
			return 0
		}
		return usageFail(err.Error())
	}
	emitJSON = *asJSON
	messageSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "message" {
			messageSet = true
		}
	})
	if fs.NArg() > 0 {
		return usageFail(fmt.Sprintf("opensync push 未知参数: %v", fs.Args()))
	}
	if *commit && strings.TrimSpace(*message) == "" {
		return usageFail("opensync push --commit 需要非空的 --message")
	}
	if !*commit && (messageSet || strings.TrimSpace(*message) != "") {
		return usageFail("opensync push 只给了 --message 而未给 --commit")
	}
	progressWriter := stdout
	if emitJSON {
		progressWriter = stderr
	}
	hooks := opensync.PushHooks{
		Progress: func(format string, args ...any) {
			fmt.Fprintln(progressWriter, opensync.RedactSecrets(fmt.Sprintf(format, args...)))
		},
		TestOutput: stderr,
	}
	ctx := context.Background()
	cfg, err := opensync.LoadConfig(ctx, *configPath)
	if err != nil {
		msg := "加载配置: " + err.Error()
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
		if emitJSON {
			if err := emit(opensyncFailurePushReport(opensync.StepConfig, msg)); err != nil {
				fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化推送报告: "+err.Error()))
			}
		}
		return 1
	}
	rep, code := opensync.Push(ctx, cfg, opensync.PushOptions{
		Commit:    *commit,
		Message:   *message,
		SkipTests: *skipTests,
		DryRun:    *dryRun,
	}, hooks)
	if emitJSON {
		if err := emit(rep); err != nil {
			fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化推送报告: "+err.Error()))
			return 1
		}
	}
	if !rep.OK && rep.Error != "" {
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(rep.Error))
	}
	return code
}

// opensyncArgsWantJSON 在 flag 解析失败时粗判是否请求了 --json（保证已知
// 用法错时 stdout 也只有一个合法 JSON 对象）。
func opensyncArgsWantJSON(args []string) bool {
	for _, a := range args {
		switch a {
		case "--json", "-json", "--json=true", "-json=true":
			return true
		}
	}
	return false
}

// opensyncFailurePushReport 构造提前失败（用法/配置加载）的 JSON 报告，
// 保证字段齐全且数组非 null。
func opensyncFailurePushReport(step, msg string) *opensync.PushReport {
	return &opensync.PushReport{
		OK:             false,
		StepStopped:    step,
		Strategies:     []opensync.StrategyReport{},
		UntrackedFiles: []string{},
		Tests:          opensync.TestsReport{},
		Error:          opensync.RedactSecrets(msg),
	}
}

// cmdOpensyncRecon 解析 recon 参数并按契约执行：未知参数/多余位置参数退出码
// 2（与「有未同步」共用 2，用法文案已写明）；其余退出码由 opensync.Recon 给出
// （0 已同步 / 1 运行错误 / 2 有未同步 / 3 缺基线）。--json 时 stdout 只输出
// 一个合法 JSON 对象，进度与错误都走 stderr。
func cmdOpensyncRecon(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("opensync recon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	configPath := fs.String("config", "", "配置文件路径")
	from := fs.String("from", "", "对账基线提交（缺省取 state 的 last_sync_from）")
	asJSON := fs.Bool("json", false, "以 JSON 输出对账报告")
	emitJSON := *asJSON || opensyncArgsWantJSON(args)
	failureRep := func(msg string) *opensync.ReconReport {
		return &opensync.ReconReport{
			StaleCommits: []opensync.ReconCommit{},
			Error:        opensync.RedactSecrets(msg),
		}
	}
	emit := func(rep *opensync.ReconReport) error {
		data, err := json.Marshal(rep)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(data))
		return err
	}
	usageFail := func(msg string) int {
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
		opensyncUsage(stderr)
		if emitJSON {
			if err := emit(failureRep(msg)); err != nil {
				fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化对账报告: "+err.Error()))
			}
		}
		return 2
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			opensyncUsage(stdout)
			return 0
		}
		return usageFail(err.Error())
	}
	emitJSON = *asJSON
	if fs.NArg() > 0 {
		return usageFail(fmt.Sprintf("opensync recon 未知参数: %v", fs.Args()))
	}
	progressWriter := stdout
	if emitJSON {
		progressWriter = stderr
	}
	hooks := opensync.ReconHooks{
		Progress: func(format string, args ...any) {
			fmt.Fprintln(progressWriter, opensync.RedactSecrets(fmt.Sprintf(format, args...)))
		},
	}
	ctx := context.Background()
	cfg, err := opensync.LoadConfig(ctx, *configPath)
	if err != nil {
		msg := "加载配置: " + err.Error()
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(msg))
		if emitJSON {
			if err := emit(failureRep(msg)); err != nil {
				fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化对账报告: "+err.Error()))
			}
		}
		return 1
	}
	rep, code := opensync.Recon(ctx, cfg, opensync.ReconOptions{From: *from}, hooks)
	if emitJSON {
		if err := emit(rep); err != nil {
			fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets("序列化对账报告: "+err.Error()))
			return 1
		}
	}
	if code != 0 && rep.Error != "" {
		fmt.Fprintf(stderr, "ERROR: %s\n", opensync.RedactSecrets(rep.Error))
	}
	return code
}
