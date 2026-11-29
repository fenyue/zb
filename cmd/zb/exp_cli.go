package main

// zb exp — 实验循环 CLI（2026-11-28，autoresearch 插件替代）。
//
// 六子命令 init/run/log/status/export/reset，工作目录=git 仓库根（或其子
// 目录），每项目一库 <data>/ledger/<project-id>.db（复用 internal/ledger）。
// 关键语义：假 keep 拒绝（必须严格优于 best，首个指标定 baseline）、keep 自动
// git commit（experiment: 前缀）、discard/crash/checks_failed 自动
// git checkout -- .（绝不 git clean）、measure/checks 冻结指纹 drift 拒绝 keep。
//
// 退出码：0 成功 / 2 用法、状态机与假 keep 拒绝 / 1 内部错误。

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"zb/internal/ledger"
	"zb/internal/paths"
)

// expUsageText 子命令帮助（zb exp 无参时打印）。
const expUsageText = `zb exp — 实验循环 CLI（autoresearch 替代；须在 git 仓库内运行）

用法:
  zb exp init <名称> --metric <指标名> [--unit ms] [--direction lower|higher]
              [--dir D] [--data D]
                                                  开实验会话，记录 .auto/measure.sh 与
                                                  .auto/checks.sh 的 sha256 冻结指纹
  zb exp run --cmd "<命令>" [--repeat N] [--timeout 秒] [--allow-dirty] [--json]
             [--dir D] [--data D]
                                                  执行 benchmark（N 次取中位数），按行解析
                                                  METRIC name=value；有 checks.sh 则在
                                                  benchmark 后跑 checks；冻结指纹变了输出
                                                  benchmark_drift: true（keep 将被拒绝）；
                                                  run 前要求工作树干净（脏则 exit 2，
                                                  --allow-dirty 显式放行并落库标记）
  zb exp log --status keep|discard|crash|checks_failed --desc "..." [--metric X]
             [--asi JSON] [--dir D] [--data D]
                                                  keep=假 keep 校验+git commit
                                                  （experiment: <desc>）；
                                                  discard/crash/checks_failed=
                                                  git checkout -- .（不 clean 未跟踪文件）；
                                                  --metric 仅用于 run 未解析到主指标的
                                                  补录（已有实测值时 exit 2，不覆写）
  zb exp status [--json] [--dir D] [--data D]    会话/baseline/best/最近 10 次/已试方向/
                                                  plateau/doom_loop 提示
  zb exp export --out <path.html> [--dir D] [--data D]
                                                  自包含 HTML dashboard（内联 CSS+SVG，
                                                  零外部依赖）
  zb exp reset --yes [--dir D] [--data D]        删除当前会话与其全部 runs

退出码：0 成功 / 2 用法、状态机与假 keep 拒绝 / 1 内部错误。
`

// cmdExp zb exp 子命令入口；返回进程退出码（main 侧 os.Exit）。
func cmdExp(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, expUsageText)
		return 2
	}
	code, err := runExpSub(args[0], args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb exp %s: %v\n", args[0], err)
	}
	return code
}

// runExpSub 单子命令执行：flag 解析 + 仓库/库定位 + 分派。
func runExpSub(sub string, args []string) (int, error) {
	fs := flag.NewFlagSet("exp "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	data := fs.String("data", paths.DBDir(), "数据目录（台账库所在数据根；缺省运行时解析）")
	dir := fs.String("dir", "", "仓库工作目录（缺省当前目录）")
	var (
		fMetric, fUnit, fDirection                   string
		fCmd, fStatus, fDesc, fASI, fMetricVal, fOut string
		fRepeat, fTimeout                            int
		fJSON, fYes, fAllowDirty                     bool
	)
	switch sub {
	case "init":
		fs.StringVar(&fMetric, "metric", "", "主指标名（METRIC 行的 name）")
		fs.StringVar(&fUnit, "unit", "", "指标单位（展示用）")
		fs.StringVar(&fDirection, "direction", "lower", "优化方向 lower|higher")
	case "run":
		fs.StringVar(&fCmd, "cmd", "", "benchmark 命令（shell 字符串）")
		fs.IntVar(&fRepeat, "repeat", 1, "重复次数（取中位数）")
		fs.IntVar(&fTimeout, "timeout", 600, "单次超时秒数（超时杀进程树）")
		fs.BoolVar(&fAllowDirty, "allow-dirty", false, "允许工作树脏运行（缺省拒绝，落库标记）")
		fs.BoolVar(&fJSON, "json", false, "JSON 输出")
	case "log":
		fs.StringVar(&fStatus, "status", "", "keep|discard|crash|checks_failed")
		fs.StringVar(&fDesc, "desc", "", "本次改动描述（keep 必填，入提交信息）")
		fs.StringVar(&fMetricVal, "metric", "", "覆盖本次主指标（run 未解析到时必填）")
		fs.StringVar(&fASI, "asi", "", "附加结构化信息 JSON（hypothesis 供 status 摘要）")
	case "status":
		fs.BoolVar(&fJSON, "json", false, "JSON 输出")
	case "export":
		fs.StringVar(&fOut, "out", "", "输出 HTML 路径")
	case "reset":
		fs.BoolVar(&fYes, "yes", false, "确认删除当前会话与其 runs")
	default:
		fmt.Fprint(os.Stderr, expUsageText)
		return 2, fmt.Errorf("未知子命令 %q", sub)
	}
	if err := fs.Parse(expReorderArgs(fs, args)); err != nil {
		fmt.Fprint(os.Stderr, expUsageText)
		return 2, fmt.Errorf("参数解析: %w", err)
	}
	root, err := expResolveRepo(*dir)
	if err != nil {
		return expErrCode(err), err
	}
	st, err := ledger.Open(*data, root)
	if err != nil {
		if errors.Is(err, ledger.ErrProjectMismatch) {
			return 2, err
		}
		return 1, err
	}
	defer st.Close()

	switch sub {
	case "init":
		pos := fs.Args()
		if len(pos) != 1 {
			fmt.Fprint(os.Stderr, expUsageText)
			return 2, errors.New("用法: zb exp init <名称> --metric <指标名>")
		}
		return expInit(st, root, pos[0], fMetric, fUnit, fDirection)
	case "run":
		return expRun(st, root, fCmd, fRepeat, fTimeout, fAllowDirty, fJSON)
	case "log":
		return expLog(st, root, fStatus, fDesc, fMetricVal, fASI)
	case "status":
		return expStatus(st, fJSON)
	case "export":
		return expExport(st, fOut)
	case "reset":
		return expReset(st, fYes)
	}
	return 2, fmt.Errorf("子命令 %q 未实现", sub)
}

// expReorderArgs Go flag 遇首个非 flag 即停止解析——exp 的位置参数形态
// （init <名称> --metric M / log --status S --desc D）要求 flag 可跟在位置
// 参数之后。规则同 internal/ledger reorderPositionals：flag（含其值）前置、
// 位置参数后置；bool flag 不吃下一个 token；--flag=value 自带值。
func expReorderArgs(fs *flag.FlagSet, args []string) []string {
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

// expErrCode 校验类错误（os.ErrInvalid 包裹）映射 exit 2，其余 1。
func expErrCode(err error) int {
	if errors.Is(err, os.ErrInvalid) {
		return 2
	}
	return 1
}

// expResolveRepo 由 --dir（缺省 cwd）解析 git 仓库根。
func expResolveRepo(dir string) (string, error) {
	start := strings.TrimSpace(dir)
	if start == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("取当前目录: %w", err)
		}
		start = wd
	}
	code, out, err := expGitRun(start, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("%w: %q 不在 git 仓库内（zb exp 须在仓库根或其子目录运行；%s）",
			os.ErrInvalid, start, expTail(out, 300))
	}
	root := strings.TrimSpace(out)
	if root == "" {
		return "", fmt.Errorf("%w: git rev-parse 返回空仓库根", os.ErrInvalid)
	}
	return filepath.Clean(root), nil
}

// ---- 子命令实现 ----

// expInit 开实验会话（记录冻结指纹）。
func expInit(st *ledger.Store, root, name, metric, unit, direction string) (int, error) {
	msha, csha, err := ledger.ExpFreezeHashes(root)
	if err != nil {
		return 1, err
	}
	sess, err := st.CreateExpSession(ledger.ExpCreated{
		Name: name, Metric: metric, Unit: unit, Direction: direction,
		RepoDir: root, MeasureSHA: msha, ChecksSHA: csha,
	})
	if err != nil {
		return expErrCode(err), err
	}
	fmt.Printf("已开实验会话 #%d %s（指标 %s%s，方向 %s）\n",
		sess.ID, sess.Name, sess.Metric, expUnitText(sess.Unit), sess.Direction)
	fmt.Printf("仓库: %s\n", sess.RepoDir)
	if msha == "" && csha == "" {
		fmt.Println("冻结指纹: 无 .auto/measure.sh 与 .auto/checks.sh（drift 校验不适用）")
	} else {
		fmt.Printf("冻结指纹: measure=%s checks=%s\n", expShortSHA(msha), expShortSHA(csha))
	}
	fmt.Println(`下一步: zb exp run --cmd "<benchmark 命令>" [--repeat N]`)
	return 0, nil
}

// expRunReport run --json 输出契约。
type expRunReport struct {
	RunNo           int                `json:"run_no"`
	MetricName      string             `json:"metric_name"`
	Unit            string             `json:"unit"`
	Metric          *float64           `json:"metric"`
	Metrics         map[string]float64 `json:"metrics"`
	DurationMS      int64              `json:"duration_ms"`
	Repeats         int                `json:"repeats"`
	Successes       int                `json:"successes"`
	Failures        int                `json:"failures"`
	ChecksExit      *int               `json:"checks_exit,omitempty"`
	BenchmarkDrift  bool               `json:"benchmark_drift"`
	DriftFiles      []string           `json:"drift_files,omitempty"`
	OutputTruncated bool               `json:"output_truncated,omitempty"`
}

// expRun 执行 benchmark（repeat 次取中位数）→ 可选 checks → 落 pending run。
// run 前要求工作树干净（git status --porcelain 有输出即 exit 2）；--allow-dirty
// 显式放行并把 dirty_worktree=1 记入 metrics_json（落库标记，导出可追溯）。
func expRun(st *ledger.Store, root, cmdStr string, repeat, timeoutSec int, allowDirty, asJSON bool) (int, error) {
	if strings.TrimSpace(cmdStr) == "" {
		fmt.Fprint(os.Stderr, expUsageText)
		return 2, errors.New(`用法: zb exp run --cmd "<benchmark 命令>" [--repeat N]`)
	}
	if repeat < 1 || repeat > 50 {
		return 2, fmt.Errorf("%w: --repeat=%d（合法 1..50）", os.ErrInvalid, repeat)
	}
	if timeoutSec < 1 {
		return 2, fmt.Errorf("%w: --timeout=%d（秒，须 ≥1）", os.ErrInvalid, timeoutSec)
	}
	sess, err := st.CurrentExpSession()
	if err != nil {
		return 1, err
	}
	if sess == nil {
		return 2, fmt.Errorf("%w: 尚无实验会话——先 zb exp init <名称> --metric <指标名>", os.ErrInvalid)
	}
	// 脏树保护：keep 的 add -A / discard 的 checkout -- . 都是全仓副作用，
	// 带脏运行会卷入/回滚无关改动；显式 --allow-dirty 才放行并落库标记。
	dirty, derr := expDirtyFiles(root)
	if derr != nil {
		return 1, derr
	}
	if dirty != "" && !allowDirty {
		return 2, fmt.Errorf("%w: 工作树有未提交改动，实验前请提交或清理工作树（确需带脏运行加 --allow-dirty）:\n%s",
			os.ErrInvalid, expTail(dirty, 1200))
	}
	drift, driftFiles, err := ledger.ExpDrift(sess, root)
	if err != nil {
		return 1, err
	}
	timeout := time.Duration(timeoutSec) * time.Second

	agg := map[string][]float64{}
	var mainVals, durMS []float64
	failures := 0
	truncated := false
	var lastFail expExecResult
	for i := 0; i < repeat; i++ {
		r := expRunShell(root, cmdStr, timeout)
		truncated = truncated || r.OutputTruncated
		if r.StartErr != nil || r.TimedOut || r.ExitCode != 0 {
			failures++
			lastFail = r
			continue
		}
		m, perr := expParseMetrics(r.Stdout, r.Stderr)
		if perr != nil {
			return 1, perr
		}
		for k, v := range m {
			agg[k] = append(agg[k], v)
		}
		if v, ok := m[sess.Metric]; ok {
			mainVals = append(mainVals, v)
		}
		durMS = append(durMS, float64(r.Duration.Milliseconds()))
	}

	// checks：benchmark 之后跑一次（结果以 checks_exit 指标落库供 log/export）。
	checksRan := false
	checksExit := 0
	checksNote := ""
	checksPath := filepath.Join(root, ".auto", "checks.sh")
	if _, serr := os.Stat(checksPath); serr == nil {
		checksRan = true
		cr, cerr := expRunScript(root, checksPath, timeout)
		if cerr != nil {
			checksExit = 1
			checksNote = cerr.Error()
		} else if cr.StartErr != nil {
			checksExit = 1
			checksNote = cr.StartErr.Error()
		} else {
			checksExit = cr.ExitCode
			if cr.TimedOut {
				checksNote = fmt.Sprintf("checks 超时 %s 被杀进程树", timeout)
			}
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return 1, fmt.Errorf("探测 %s: %w", checksPath, serr)
	}

	var mainPtr *float64
	if len(mainVals) > 0 {
		v := expMedian(mainVals)
		if !expFinite(v) {
			return 1, fmt.Errorf("主指标 %s 中位数 %v 非有限值（拒绝 NaN/Inf；检查 benchmark 输出范围）", sess.Metric, v)
		}
		mainPtr = &v
	}
	extra := map[string]float64{}
	for k, vals := range agg {
		if k == sess.Metric {
			continue
		}
		v := expMedian(vals)
		if !expFinite(v) {
			return 1, fmt.Errorf("指标 %s 中位数 %v 非有限值（拒绝 NaN/Inf）", k, v)
		}
		extra[k] = v
	}
	// --allow-dirty 且确实带脏运行：落库标记（metrics_json 非指标元数据键，
	// 展示层不消费；用于事后分辨哪些 run 不是干净工作树测得）。
	if dirty != "" {
		extra["dirty_worktree"] = 1
	}
	var checksExitPtr *int
	if checksRan {
		extra["checks_exit"] = float64(checksExit)
		v := checksExit
		checksExitPtr = &v
	}
	var durMedian int64
	if len(durMS) > 0 {
		durMedian = int64(expMedian(durMS))
	}
	run, err := st.AddExpRun(ledger.ExpRunInput{
		SessionID: sess.ID, Metric: mainPtr, Metrics: extra, DurationMS: durMedian,
	})
	if err != nil {
		return 1, err
	}

	if asJSON {
		rep := expRunReport{
			RunNo: run.RunNo, MetricName: sess.Metric, Unit: sess.Unit, Metric: mainPtr,
			Metrics: extra, DurationMS: durMedian, Repeats: repeat,
			Successes: len(mainVals), Failures: failures, ChecksExit: checksExitPtr,
			BenchmarkDrift: drift, DriftFiles: driftFiles, OutputTruncated: truncated,
		}
		b, merr := json.MarshalIndent(rep, "", "  ")
		if merr != nil {
			return 1, merr
		}
		fmt.Println(string(b))
	} else {
		if mainPtr != nil {
			fmt.Printf("run #%d %s=%s%s（中位数 n=%d，耗时 %d ms）\n",
				run.RunNo, sess.Metric, ledger.ExpFormatFloat(*mainPtr),
				expUnitText(sess.Unit), len(mainVals), durMedian)
		} else {
			fmt.Printf("run #%d 未解析到主指标 %s（log 时须 --metric 指定）\n", run.RunNo, sess.Metric)
		}
		if len(extra) > 0 {
			fmt.Printf("其他指标: %s\n", expMetricsText(extra))
		}
		if checksRan {
			if checksExit == 0 {
				fmt.Println("checks: 通过（exit 0）")
			} else {
				msg := fmt.Sprintf("checks: 失败（exit %d）——建议 zb exp log --status checks_failed", checksExit)
				if checksNote != "" {
					msg += "；" + checksNote
				}
				fmt.Println(msg)
			}
		}
		if drift {
			fmt.Printf("benchmark_drift: true（%s 已变更，keep 将被拒绝）\n", strings.Join(driftFiles, "、"))
		}
		if dirty != "" {
			fmt.Printf("警告: 工作树带脏运行（--allow-dirty；已落库标记 dirty_worktree=1）\n")
		}
		fmt.Println(`下一步: zb exp log --status keep|discard|crash|checks_failed --desc "..."`)
	}

	if truncated {
		fmt.Fprintf(os.Stderr, "警告: 输出超过 %d MB，已丢弃头部（仅保留尾部 %d MB 用于指标解析）\n",
			expTailLimit>>20, expTailLimit>>20)
	}

	if failures == repeat {
		return 1, fmt.Errorf("benchmark 全部失败或超时（run #%d 已记 pending，可 log --status crash）；stderr 尾部: %s",
			run.RunNo, expTail(lastFail.Stderr, 800))
	}
	if failures > 0 {
		fmt.Fprintf(os.Stderr, "警告: %d/%d 次执行失败或超时，中位数仅用成功样本\n", failures, repeat)
	}
	return 0, nil
}

// expLog 一次决策：预检（状态机+假 keep+drift）→ git 副作用 → 落库。
func expLog(st *ledger.Store, root, status, desc, metricVal, asiJSON string) (int, error) {
	stt, ok := ledger.NormalizeExpStatus(status)
	if !ok {
		return 2, fmt.Errorf("%w: --status=%q（keep|discard|crash|checks_failed）", os.ErrInvalid, status)
	}
	sess, err := st.CurrentExpSession()
	if err != nil {
		return 1, err
	}
	if sess == nil {
		return 2, fmt.Errorf("%w: 尚无实验会话——先 zb exp init <名称> --metric <指标名>", os.ErrInvalid)
	}
	var override *float64
	if strings.TrimSpace(metricVal) != "" {
		v, perr := strconv.ParseFloat(strings.TrimSpace(metricVal), 64)
		if perr != nil {
			return 2, fmt.Errorf("%w: --metric=%q 非数值: %v", os.ErrInvalid, metricVal, perr)
		}
		if !expFinite(v) {
			return 2, fmt.Errorf("%w: --metric=%q 非有限值（拒绝 NaN/Inf）", os.ErrInvalid, metricVal)
		}
		override = &v
	}
	if asiJSON != "" {
		var probe map[string]any
		if jerr := json.Unmarshal([]byte(asiJSON), &probe); jerr != nil {
			return 2, fmt.Errorf("%w: --asi 须为 JSON 对象: %v", os.ErrInvalid, jerr)
		}
	}
	if stt == ledger.ExpStatusKeep && strings.TrimSpace(desc) == "" {
		return 2, fmt.Errorf("%w: keep 须 --desc（写入提交信息 experiment: <desc>）", os.ErrInvalid)
	}
	// drift 前置：benchmark 语义已变时指标不可信，先于状态机/假 keep 报出。
	if stt == ledger.ExpStatusKeep {
		drift, files, derr := ledger.ExpDrift(sess, root)
		if derr != nil {
			return 1, derr
		}
		if drift {
			return 2, fmt.Errorf("%w: benchmark 冻结指纹已变（%s）——拒绝 keep；恢复脚本或 zb exp init 重开会话",
				os.ErrInvalid, strings.Join(files, "、"))
		}
	}
	dec, err := st.PrepareExpLog(sess.ID, stt, override)
	if err != nil {
		return expErrCode(err), err
	}
	commitSHA := ""
	if stt == ledger.ExpStatusKeep {
		sha, gerr := expGitKeep(root, "experiment: "+strings.TrimSpace(desc))
		if gerr != nil {
			return 2, gerr
		}
		commitSHA = sha
	} else if gerr := expGitDiscard(root); gerr != nil {
		return 2, gerr
	}
	if err := st.ApplyExpLog(dec, stt, desc, asiJSON, commitSHA); err != nil {
		return expErrCode(err), err
	}

	fmt.Printf("run #%d %s=%s → %s（%s）\n", dec.Run.RunNo, dec.Session.Metric,
		ledger.ExpFormatValue(dec.Metric), ledger.ExpStatusLabel(stt), stt)
	if stt == ledger.ExpStatusKeep {
		if commitSHA != "" {
			fmt.Printf("已提交 experiment: %s（%s）\n", strings.TrimSpace(desc), expShortSHA(commitSHA))
		} else {
			fmt.Println("工作树无变更，未生成提交（keep 已记账）")
		}
		s2, gerr := st.GetExpSession(sess.ID)
		if gerr != nil {
			return 1, gerr
		}
		fmt.Printf("baseline=%s best=%s\n", ledger.ExpFormatValue(s2.Baseline), ledger.ExpFormatValue(s2.Best))
	} else {
		fmt.Println("已恢复工作树（git checkout -- .；未跟踪文件保留，绝不 git clean）")
	}
	return 0, nil
}

// expStatus 会话摘要（人类可读或 --json）。
func expStatus(st *ledger.Store, asJSON bool) (int, error) {
	sess, err := st.CurrentExpSession()
	if err != nil {
		return 1, err
	}
	var runs []ledger.ExpRun
	if sess != nil {
		runs, err = st.ExpRuns(sess.ID, 0)
		if err != nil {
			return 1, err
		}
	}
	rep := ledger.BuildExpStatus(sess, runs)
	if asJSON {
		b, merr := json.MarshalIndent(rep, "", "  ")
		if merr != nil {
			return 1, merr
		}
		fmt.Println(string(b))
		return 0, nil
	}
	if sess == nil {
		fmt.Println("（尚无实验会话：先 zb exp init <名称> --metric <指标名>）")
		return 0, nil
	}
	fmt.Printf("实验会话 #%d %s（指标 %s%s，方向 %s）\n",
		sess.ID, sess.Name, sess.Metric, expUnitText(sess.Unit), sess.Direction)
	fmt.Printf("baseline=%s  best=%s  运行 %d 次（keep %d）\n",
		ledger.ExpFormatValue(rep.Baseline), ledger.ExpFormatValue(rep.Best), rep.TotalRuns, rep.Keeps)
	fmt.Println("最近 run:")
	if len(rep.Runs) == 0 {
		fmt.Println("  （无）")
	}
	for _, r := range rep.Runs {
		desc := r.Desc
		if desc == "" {
			desc = "-"
		}
		fmt.Printf("  #%-3d [%s] %s=%s  %d ms  %s\n",
			r.RunNo, ledger.ExpStatusLabel(r.Status), sess.Metric,
			ledger.ExpFormatValue(r.Metric), r.DurationMS, desc)
	}
	if len(rep.Hypotheses) > 0 {
		fmt.Println("已试方向（asi.hypothesis）:")
		for _, h := range rep.Hypotheses {
			fmt.Printf("  #%-3d [%s] %s\n", h.RunNo, ledger.ExpStatusLabel(h.Status), h.Hypothesis)
		}
	}
	if rep.Plateau {
		fmt.Println("提示: plateau=true（最近 5 次已决策 run 无 keep——换方向或收尾）")
	}
	if rep.DoomLoop {
		fmt.Println("提示: doom_loop=true（最近 6 次描述高度相似——正在原地打转）")
	}
	return 0, nil
}

// expExport 导出自包含 HTML（--out 必填）。
func expExport(st *ledger.Store, out string) (int, error) {
	out = strings.TrimSpace(out)
	if out == "" {
		return 2, fmt.Errorf("%w: --out 必填（HTML 输出路径）", os.ErrInvalid)
	}
	sess, err := st.CurrentExpSession()
	if err != nil {
		return 1, err
	}
	if sess == nil {
		return 2, fmt.Errorf("%w: 尚无实验会话——先 zb exp init", os.ErrInvalid)
	}
	runs, err := st.ExpRuns(sess.ID, 0)
	if err != nil {
		return 1, err
	}
	page := ledger.RenderExpHTML(sess, runs)
	if dir := filepath.Dir(out); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 1, fmt.Errorf("建输出目录: %w", err)
		}
	}
	if err := os.WriteFile(out, []byte(page), 0o644); err != nil {
		return 1, fmt.Errorf("写 %s: %w", out, err)
	}
	fmt.Printf("已导出 %s（会话 %s，%d run）\n", out, sess.Name, len(runs))
	return 0, nil
}

// expReset 删除当前会话与其 runs（须 --yes）。
func expReset(st *ledger.Store, yes bool) (int, error) {
	if !yes {
		return 2, fmt.Errorf("%w: reset 须 --yes 确认（删除当前会话与其全部 runs）", os.ErrInvalid)
	}
	sess, err := st.CurrentExpSession()
	if err != nil {
		return 1, err
	}
	if sess == nil {
		fmt.Println("（无实验会话可重置）")
		return 0, nil
	}
	n, err := st.ResetExpSession(sess.ID)
	if err != nil {
		return 1, err
	}
	fmt.Printf("已删除会话 #%d %s（%d 个 run）\n", sess.ID, sess.Name, n)
	return 0, nil
}

// ---- git 面 ----

// expGitRun 执行 git（-C root 前缀），返回退出码与 stdout+stderr 合并输出；
// 仅进程启动失败才返回 err（非零退出码由调用方按语义处置）。
func expGitRun(root string, args ...string) (int, string, error) {
	all := append([]string{"-C", root}, args...)
	c := exec.Command("git", all...)
	var buf strings.Builder
	c.Stdout = &buf
	c.Stderr = &buf
	err := c.Run()
	if err == nil {
		return 0, buf.String(), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), buf.String(), nil
	}
	return -1, buf.String(), fmt.Errorf("启动 git: %w", err)
}

// expGit 断言 git 子命令成功，返回 stdout。
func expGit(root string, args ...string) (string, error) {
	code, out, err := expGitRun(root, args...)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("git %s 失败（rc=%d）: %s", strings.Join(args, " "), code, expTail(out, 800))
	}
	return out, nil
}

// expDirtyFiles 返回 `git status --porcelain` 输出（工作树干净=空串）；脏树
// 本身不是错误（由调用方按 --allow-dirty 处置），git 执行失败才返回 err。
func expDirtyFiles(root string) (string, error) {
	code, out, err := expGitRun(root, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("git status --porcelain 失败（rc=%d）: %s", code, expTail(out, 400))
	}
	return strings.TrimSpace(out), nil
}

// expGitKeep keep 的 git 副作用：add -A → 有暂存变更才 commit → 返回 sha；
// 无变更返回空 sha（keep 照记，由 CLI 提示）。add/commit 任一步失败都 git
// reset 撤销本次暂存（工作树改动保留），避免脏暂存泄漏到后续 discard。
func expGitKeep(root, msg string) (string, error) {
	if _, err := expGit(root, "add", "-A"); err != nil {
		return "", expGitKeepFail(root, err)
	}
	code, out, err := expGitRun(root, "diff", "--cached", "--quiet")
	if err != nil {
		return "", expGitKeepFail(root, err)
	}
	switch code {
	case 0:
		return "", nil // 工作树无变更：不造空提交
	case 1:
		// 有暂存变更，继续 commit
	default:
		return "", expGitKeepFail(root, fmt.Errorf("git diff --cached --quiet 异常（rc=%d）: %s", code, expTail(out, 400)))
	}
	if _, err := expGit(root, "commit", "-m", msg); err != nil {
		return "", expGitKeepFail(root, err)
	}
	sha, err := expGit(root, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sha), nil
}

// expGitKeepFail keep 失败收尾：git reset（mixed，无参）只撤暂存区，工作树
// 改动原样保留；reset 也失败时把两段错误一起交回（exit 2 + 人工检查提示）。
func expGitKeepFail(root string, cause error) error {
	if _, rerr := expGit(root, "reset"); rerr != nil {
		return fmt.Errorf("%w: %v；且 git reset 撤销暂存失败（请人工检查暂存区）: %v",
			os.ErrInvalid, cause, rerr)
	}
	return fmt.Errorf("%w: %v（已 git reset 撤销本次暂存，工作树改动保留）", os.ErrInvalid, cause)
}

// expGitDiscard discard/crash/checks_failed 的 git 副作用：只恢复 tracked
// 文件（git checkout -- .），绝不 git clean 未跟踪文件；执行前列出将被恢复
// 的 tracked 路径（git diff --name-only），失败给人工建议 exit 2。
func expGitDiscard(root string) error {
	names, err := expGit(root, "diff", "--name-only")
	if err != nil {
		return fmt.Errorf("%w: %v——请人工检查工作树；zb 绝不执行 git clean", os.ErrInvalid, err)
	}
	if s := strings.TrimSpace(names); s != "" {
		fmt.Printf("将恢复以下 tracked 路径（git checkout -- .；未跟踪文件保留）:\n%s\n", expTail(s, 2000))
	}
	if _, err := expGit(root, "checkout", "--", "."); err != nil {
		return fmt.Errorf("%w: git checkout -- . 失败（%v）——请人工检查工作树；zb 绝不执行 git clean", os.ErrInvalid, err)
	}
	return nil
}

// ---- 小工具 ----

func expUnitText(unit string) string {
	if unit == "" {
		return ""
	}
	return "（" + unit + "）"
}

func expShortSHA(sha string) string {
	if sha == "" {
		return "-"
	}
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// expMetricsText 附加指标稳定文本（按名排序，禁 map 遍历随机序）。
func expMetricsText(m map[string]float64) string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		parts = append(parts, k+"="+ledger.ExpFormatFloat(m[k]))
	}
	return strings.Join(parts, ", ")
}
