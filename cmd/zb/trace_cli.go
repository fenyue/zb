// trace_cli.go：zb trace 子命令族（需求-用例追踪，2026-12-24）。
//
// 数据落在项目台账库 <data>/ledger/<pid>.db（schema v4：testcases/snapshots；
// 需求复用既有 reqs）。子命令：
//
//	add-req / add-test / update-test：登记需求与用例（用例自动取号 TC-xxx）
//	run：执行 auto 用例（bash -c），按 expect 判定并回写结果，失败 exit 2
//	list / show / timeline / at / status / snapshot / export：查看与快照
//
// 退出码：0 成功 / 2 用法、校验或有用例失败 / 1 内部错误。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"zb/internal/ledger"
	"zb/internal/paths"
)

const traceUsage = `zb trace — 需求-用例追踪 CLI（落项目台账库 <data>/ledger/<pid>.db）

用法:
  zb trace add-req [标题] [--from-intake N] [--source S] [--detail D] [--status 待办]
                    [--dir D] [--data D]
      开需求项（REQ-xxx；--from-intake 从自动登记的用户点建需求并标记已处理，
      此时标题可省，缺省取用户点文本）
  zb trace add-test --req REQ-001 --title T [--kind auto|manual] [--cmd C]
                    [--expect 'rc=0'] [--impact '路径/glob, ./Go包'] [--dir D] [--data D]
      为需求开用例（TC-xxx；auto 必须给 --cmd；expect 支持 rc=N / contains "x" /
      lacks "x" / empty，多个用 && 或 且 连接；--impact 标注影响点，空=从 cmd 推导）
  zb trace update-test TC-001 [--title T] [--kind K] [--cmd C] [--expect E] [--impact I]
                    [--dir D] [--data D]
      更新用例定义
  zb trace confirm-test <TC-001> [--status pass|fail|blocked] [--note TEXT]
                    [--dir D] [--data D]
      人工确认 manual 用例结果（写一轮 scope=only、trigger=cli 轮次并更新
      用例最新态；auto 用例只能由 zb trace run 实跑，拒绝确认）
  zb trace run [--req REQ-001] [--only TC-001,TC-002] [--full] [--if-exists]
               [--trigger cli|verify|test|deploy|regress|commit]
               [--dir D] [--timeout 120s] [--data D]
      执行 auto 用例并回写状态/事件；默认只跑受影响用例（未通过/未记录/输入
      指纹变化；无受影响时跳过 exit 0），--full 跑全部 auto；全量/受影响轮次
      结束写回归门展示态（commit 前卡点按用例新鲜度判定）；
      有失败 exit 2；--if-exists 无台账库/无 auto 用例时静默 exit 0（门调用用）；
      --trigger 标注本轮触发来源（缺省 cli，未知值用法错误 exit 2）
  zb trace intake list [--status open|processed|dismissed] [--json] [--dir D] [--data D]
      用户点自动登记清单（UserPromptSubmit 自动写入）
  zb trace intake dismiss <id> [--dir D] [--data D]
      显式忽略一条用户点（纯咨询/重复）
  zb trace list [--req REQ-001] [--json] [--dir D] [--data D]
      需求表 + 用例表
  zb trace show <REQ-001|TC-001> [--json] [--dir D] [--data D]
      单条详情 + 关联用例 + 事件流
  zb trace timeline [--item REQ-001] [--limit 30] [--json] [--dir D] [--data D]
      变化过程（事件流）
  zb trace at <commit> [--json] [--dir D] [--data D]
      某提交时的需求/用例状态（快照）
  zb trace status [--json] [--dir D] [--data D]
      进度汇总（状态分布/覆盖率/最近快照）
  zb trace snapshot [--commit SHA] [--dir D] [--data D]
      记录当前状态为该提交的快照（缺省 HEAD）
  zb trace export [--out FILE] [--dir D] [--data D]
      导出 Markdown（需求表/用例表/最近变化/提交快照）
  zb trace help

退出码：0 成功 / 2 用法、校验或有用例失败 / 1 内部错误
`

// cmdTrace 是 zb trace 入口。
func cmdTrace(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(os.Stderr, traceUsage)
		return 0
	}
	switch args[0] {
	case "add-req":
		return cmdTraceAddReq(args[1:])
	case "add-test":
		return cmdTraceAddTest(args[1:])
	case "update-test":
		return cmdTraceUpdateTest(args[1:])
	case "confirm-test":
		return cmdTraceConfirmTest(args[1:])
	case "intake":
		return cmdTraceIntake(args[1:])
	case "run":
		return cmdTraceRun(args[1:])
	case "list":
		return cmdTraceList(args[1:])
	case "show":
		return cmdTraceShow(args[1:])
	case "timeline":
		return cmdTraceTimeline(args[1:])
	case "at":
		return cmdTraceAt(args[1:])
	case "status":
		return cmdTraceStatus(args[1:])
	case "snapshot":
		return cmdTraceSnapshot(args[1:])
	case "export":
		return cmdTraceExport(args[1:])
	}
	fmt.Fprintf(os.Stderr, "未知 trace 子命令: %s\n", args[0])
	fmt.Fprint(os.Stderr, traceUsage)
	return 2
}

// traceOpen 打开项目台账库（--dir 缺省 cwd；--data 缺省 paths.DBDir()）。
func traceOpen(dir, data string) (*ledger.Store, string, error) {
	root, err := traceRoot(dir)
	if err != nil {
		return nil, "", err
	}
	st, err := ledger.Open(data, root)
	if err != nil {
		return nil, "", err
	}
	// 打开台账即按 git 历史补记缺失提交事件（fail-open：失败只 stderr 一行）。
	if _, berr := st.BackfillCommitEvents(root); berr != nil {
		fmt.Fprintf(os.Stderr, "WARN: 补记提交事件失败（忽略）: %v\n", berr)
	}
	return st, root, nil
}

// backfillLedgerCommitEvents 打开已存在台账并补记缺失提交事件（serve 异步
// 调用用；fail-open：失败只 stderr 一行，库不存在/非 git 根静默）。
func backfillLedgerCommitEvents(dataDir, root string) {
	st, err := ledger.OpenExisting(dataDir, root)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb: 补记提交事件跳过（打开台账失败）: %v\n", err)
		return
	}
	defer st.Close()
	if merr := st.MigrateErr(); merr != nil {
		fmt.Fprintf(os.Stderr, "zb: 补记提交事件跳过（台账库结构升级失败）: %v\n", merr)
		return
	}
	if _, berr := st.BackfillCommitEvents(root); berr != nil {
		fmt.Fprintf(os.Stderr, "zb: 补记提交事件失败（忽略）: %v\n", berr)
	}
}

func traceRoot(dir string) (string, error) {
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

// traceExit 参数/校验错→2，其余内部错→1。
func traceExit(err error) int {
	if errors.Is(err, os.ErrInvalid) {
		return 2
	}
	return 1
}

func cmdTraceAddReq(args []string) int {
	fs := flag.NewFlagSet("trace add-req", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	source := fs.String("source", "", "需求来源（如 用户原话+日期）")
	detail := fs.String("detail", "", "背景/细节")
	status := fs.String("status", "todo", "初始状态")
	fromIntake := fs.Int64("from-intake", 0, "从自动登记的用户点 #N 建需求并标记已处理")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if fs.NArg() > 1 || (fs.NArg() == 0 && *fromIntake <= 0) {
		fmt.Fprintln(os.Stderr, "用法: zb trace add-req [标题] [--from-intake N] [--source S] [--detail D]")
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	title := ""
	if fs.NArg() == 1 {
		title = fs.Arg(0)
	}
	if *fromIntake > 0 {
		it, gerr := st.GetIntake(*fromIntake)
		if gerr != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", gerr)
			return traceExit(gerr)
		}
		if it == nil {
			fmt.Fprintf(os.Stderr, "ERROR: 用户点 #%d 不存在\n", *fromIntake)
			return 2
		}
		if title == "" {
			title = traceFirstLine(it.Prompt, 120)
		}
		if *source == "" {
			*source = "用户原话 " + it.Ts
		}
	}
	id, err := st.AddReq(title, *source, *status, "", *detail)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if *fromIntake > 0 {
		if perr := st.ProcessIntake(*fromIntake, id); perr != nil {
			fmt.Fprintf(os.Stderr, "WARN: 需求已建 %s，但标记用户点 #%d 已处理失败: %v\n", id, *fromIntake, perr)
		}
	}
	fmt.Println(id)
	return 0
}

func cmdTraceAddTest(args []string) int {
	fs := flag.NewFlagSet("trace add-test", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	req := fs.String("req", "", "关联需求 REQ-xxx")
	title := fs.String("title", "", "用例标题")
	kind := fs.String("kind", "auto", "auto|manual")
	cmd := fs.String("cmd", "", "auto 命令（bash -c）")
	expect := fs.String("expect", "rc=0", "期望")
	impact := fs.String("impact", "", "影响点（逗号/换行分隔：路径/glob 或 Go 包；空=从 cmd 推导）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if *req == "" || *title == "" {
		fmt.Fprintln(os.Stderr, "用法: zb trace add-test --req REQ-001 --title T [--kind auto] --cmd C [--expect E] [--impact I]")
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	id, err := st.AddTest(*req, *title, *kind, *cmd, *expect)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if strings.TrimSpace(*impact) != "" {
		if _, uerr := st.UpdateTest(id, ledger.TestUpdate{Impact: *impact, HasImpact: true}); uerr != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 用例 %s 已创建但写影响点失败: %v\n", id, uerr)
			return traceExit(uerr)
		}
	}
	fmt.Println(id)
	return 0
}

func cmdTraceUpdateTest(args []string) int {
	fs := flag.NewFlagSet("trace update-test", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	title := fs.String("title", "", "用例标题")
	kind := fs.String("kind", "", "auto|manual")
	cmd := fs.String("cmd", "", "auto 命令")
	expect := fs.String("expect", "", "期望")
	impact := fs.String("impact", "", "影响点（逗号/换行分隔：路径/glob 或 Go 包）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "用法: zb trace update-test TC-001 [--title T] [--kind K] [--cmd C] [--expect E] [--impact I]")
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	u := ledger.TestUpdate{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "title":
			u.Title, u.HasTitle = *title, true
		case "kind":
			u.Kind, u.HasKind = *kind, true
		case "cmd":
			u.Cmd, u.HasCmd = *cmd, true
		case "expect":
			u.Expect, u.HasExpect = *expect, true
		case "impact":
			u.Impact, u.HasImpact = *impact, true
		}
	})
	if _, err := st.UpdateTest(fs.Arg(0), u); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	fmt.Printf("已更新 %s\n", strings.ToUpper(fs.Arg(0)))
	return 0
}

// cmdTraceConfirmTest 人工确认 manual 用例结果（2027-01-01）：只改台账库，
// 不建库（库不存在=用例不可能存在，exit 2）；auto 用例/非法 status 由
// ledger.ConfirmManualTest 拒绝（os.ErrInvalid → exit 2）。
func cmdTraceConfirmTest(args []string) int {
	fs := flag.NewFlagSet("trace confirm-test", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	status := fs.String("status", "pass", "人工确认结果 pass|fail|blocked")
	note := fs.String("note", "", "确认说明（写入结果 output 与事件）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "用法: zb trace confirm-test TC-001 [--status pass|fail|blocked] [--note TEXT] [--dir D] [--data D]")
		return 2
	}
	id := strings.ToUpper(strings.TrimSpace(fs.Arg(0)))
	root, err := traceRoot(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	st, err := ledger.OpenExisting(*data, root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(os.Stderr, "ERROR: 台账库不存在（先 zb trace add-test 建库）")
			return 2
		}
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	if err := st.ConfirmManualTest(id, *status, *note, traceHead(root)); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	fmt.Printf("已确认 %s → %s\n", id, strings.ToLower(strings.TrimSpace(*status)))
	return 0
}

// expectClause 单条期望子句。
type expectClause struct {
	kind string // rc | contains | lacks | empty
	rc   int
	sub  string
}

// parseExpect 解析 expect 串：多个子句用 && 或「且」连接。
func parseExpect(s string) ([]expectClause, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = "rc=0"
	}
	parts := splitExpect(s)
	out := make([]expectClause, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		switch {
		case strings.HasPrefix(p, "rc="):
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(p, "rc=")))
			if err != nil {
				return nil, fmt.Errorf("%w: 期望 rc 非法: %q", os.ErrInvalid, p)
			}
			out = append(out, expectClause{kind: "rc", rc: n})
		case strings.HasPrefix(p, "contains"):
			out = append(out, expectClause{kind: "contains", sub: unquote(strings.TrimSpace(strings.TrimPrefix(p, "contains")))})
		case strings.HasPrefix(p, "lacks"):
			out = append(out, expectClause{kind: "lacks", sub: unquote(strings.TrimSpace(strings.TrimPrefix(p, "lacks")))})
		case p == "empty":
			out = append(out, expectClause{kind: "empty"})
		default:
			return nil, fmt.Errorf("%w: 无法解析期望子句: %q", os.ErrInvalid, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: 期望为空", os.ErrInvalid)
	}
	return out, nil
}

func splitExpect(s string) []string {
	s = strings.ReplaceAll(s, "且", "&&")
	return strings.Split(s, "&&")
}

func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

// judgeExpect 按子句判定输出；返回是否通过及原因。
// 超时一律判失败：超时不是「通过」的合理含义，即使 expect 显式写了 rc=124 也不放行。
func judgeExpect(clauses []expectClause, rc int, out string, timedOut bool) (bool, string) {
	if timedOut {
		return false, fmt.Sprintf("执行超时（rc=%d）", rc)
	}
	for _, c := range clauses {
		switch c.kind {
		case "rc":
			if rc != c.rc {
				return false, fmt.Sprintf("rc=%d 期望 %d", rc, c.rc)
			}
		case "contains":
			if !strings.Contains(out, c.sub) {
				return false, fmt.Sprintf("输出缺少 %q", c.sub)
			}
		case "lacks":
			if strings.Contains(out, c.sub) {
				return false, fmt.Sprintf("输出不应包含 %q", c.sub)
			}
		case "empty":
			if strings.TrimSpace(out) != "" {
				return false, "输出应为空"
			}
		}
	}
	return true, ""
}

type traceRunOpts struct {
	Req          string
	Only         map[string]bool
	Candidates   []ledger.TestCase // 非空=直接以此用例清单为候选（受影响模式：仅受影响 auto）
	Timeout      time.Duration
	Trigger      string // 触发来源（空=cli）；本轮落库记入 test_runs.trigger
	Fingerprint  string // 轮次回归门指纹（展示态用；取不到为空串）
	Scope        string // 非空=强制轮次范围（affected/full）
	ChangedFiles string // 改动点清单（换行拼接，落 test_runs.changed_files）
}

// runTraceSuite 执行匹配的用例并回写结果（cmdTraceRun 与 task verify 门共用）。
// 逐用例结果先在内存收集，结束后一次 RecordTestRun 单事务落库。
// 计数口径（页面统计卡统一）：total = pass + fail + skipped；skipped 只含
// 没有执行的用例（人工用例 + 被 --only 筛掉的）；判定标准解析失败计入 fail，
// 不再计入 skipped。
// 落库错误分两类：ErrBackupRotateAfterCommit=数据已提交仅备份轮转失败，stderr
// 单独提示、不算 recErr（退出码不变）；其余环境故障（缺表/锁超时/IO 等）
// stderr 报「本轮结果未入库」并作为 recErr 返回（cmdTraceRun 据此 exit 1）。
func runTraceSuite(st *ledger.Store, root string, opt traceRunOpts, out, errOut io.Writer) (pass, fail, manual int, recErr, err error) {
	var tests []ledger.TestCase
	if opt.Candidates != nil {
		tests = opt.Candidates
	} else {
		var lerr error
		tests, lerr = st.ListTests(opt.Req)
		if lerr != nil {
			return 0, 0, 0, nil, lerr
		}
	}
	// 一次并集预加载 go list（避免 fpOf 逐用例各跑一次 go list）
	ledger.PreloadGoList(root, tests)
	commit := traceHead(root)
	trigger := opt.Trigger
	if trigger == "" {
		trigger = ledger.TriggerCLI
	}
	fpOf := func(t ledger.TestCase) string {
		f, ferr := ledger.TestInputFingerprint(root, t)
		if ferr != nil {
			fmt.Fprintf(errOut, "WARN: 用例 %s 输入指纹计算失败（按受影响处理）: %v\n", t.ID, ferr)
			return ""
		}
		return f
	}
	start := time.Now()
	skipped := 0
	matched := make([]string, 0, len(tests))
	results := make([]ledger.TestResult, 0, len(tests))
	for _, t := range tests {
		if len(opt.Only) > 0 && !opt.Only[t.ID] {
			skipped++ // 被筛掉=没有执行
			continue
		}
		matched = append(matched, t.ID)
		if t.Kind == ledger.TestKindManual {
			manual++
			skipped++
			fmt.Fprintf(out, "MANUAL %s %s %s\n", t.ID, t.ReqID, t.Title)
			continue
		}
		clauses, perr := parseExpect(t.Expect)
		if perr != nil {
			// 解析失败=该用例本轮判定 fail（不是未执行，故不计 skipped）
			fail++
			fmt.Fprintf(out, "FAIL %s %s %v\n", t.ID, t.ReqID, perr)
			results = append(results, ledger.TestResult{
				TestID: t.ID, ReqID: t.ReqID, Status: ledger.TestStatusFail, RC: -1,
				Output: "expect 解析失败: " + perr.Error(), InputFP: fpOf(t),
			})
			continue
		}
		t0 := time.Now()
		rc, o, timedOut := traceExecFn(root, t.Cmd, opt.Timeout)
		elapsed := time.Since(t0).Milliseconds()
		ok, why := judgeExpect(clauses, rc, o, timedOut)
		status := ledger.TestStatusPass
		if !ok {
			status = ledger.TestStatusFail
			fail++
			fmt.Fprintf(out, "FAIL %s %s %s (%s)\n", t.ID, t.ReqID, t.Title, why)
		} else {
			pass++
			fmt.Fprintf(out, "PASS %s %s %s\n", t.ID, t.ReqID, t.Title)
		}
		// 指纹在执行后计算：用例自身改写输入文件时记录运行后的稳定态
		results = append(results, ledger.TestResult{
			TestID: t.ID, ReqID: t.ReqID, Status: status, RC: rc, DurationMs: elapsed, Output: o, InputFP: fpOf(t),
		})
	}
	total := pass + fail + skipped
	if total > 0 {
		scope, scopeID := ledger.RunScopeFull, ""
		switch {
		case strings.TrimSpace(opt.Scope) != "":
			scope = opt.Scope
		case strings.TrimSpace(opt.Req) != "":
			scope, scopeID = ledger.RunScopeReq, strings.ToUpper(strings.TrimSpace(opt.Req))
		case len(opt.Only) > 0:
			scope, scopeID = ledger.RunScopeOnly, strings.Join(matched, ",")
		}
		fp := ""
		if scope == ledger.RunScopeFull || scope == ledger.RunScopeAffected {
			fp = opt.Fingerprint
		}
		run := &ledger.TestRun{
			Ts: ledger.FormatRFC3339(start), Commit: commit, Scope: scope, ScopeID: scopeID,
			Trigger: trigger, Total: total, Pass: pass, Fail: fail, Skipped: skipped,
			DurationMs: time.Since(start).Milliseconds(), Fingerprint: fp,
			ChangedFiles: opt.ChangedFiles, Results: results,
		}
		if rerr := st.RecordTestRun(run); rerr != nil {
			if errors.Is(rerr, ledger.ErrBackupRotateAfterCommit) {
				// 数据已落库，退出码不变，单独一行提示（去掉哨兵前缀避免重复措辞）
				reason := strings.TrimPrefix(rerr.Error(), ledger.ErrBackupRotateAfterCommit.Error()+": ")
				fmt.Fprintf(errOut, "已入库，备份轮转失败：%s\n", reason)
			} else {
				fmt.Fprintf(errOut, "ERROR: 测试轮次入库失败（本轮结果未入库）: %v\n", rerr)
				recErr = rerr
			}
		}
	}
	return pass, fail, manual, recErr, nil
}

// traceImpactText 用例有效影响点展示串（未映射给明确保守提示）。
func traceImpactText(root string, t ledger.TestCase) string {
	entries := ledger.EffectiveImpactAt(root, t.Cmd, t.Impact)
	if len(entries) == 0 {
		return "未映射（任何改动都重跑）"
	}
	return strings.Join(entries, ", ")
}

func cmdTraceRun(args []string) int {
	fs := flag.NewFlagSet("trace run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录（缺省 cwd）")
	req := fs.String("req", "", "只跑该需求的用例")
	only := fs.String("only", "", "只跑这些用例（逗号分隔）")
	fullFlag := fs.Bool("full", false, "忽略影响面判定，跑全部 auto 用例")
	timeout := fs.Duration("timeout", 120*time.Second, "单条用例超时")
	trigger := fs.String("trigger", "cli", "触发来源（cli|verify|test|deploy|regress|commit）")
	ifExists := fs.Bool("if-exists", false, "无台账库/无 auto 用例时静默 exit 0（门调用用）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(os.Stderr, "ERROR: --timeout 必须大于 0")
		return 2
	}
	trig, trigOK := ledger.NormalizeTrigger(*trigger)
	if !trigOK {
		fmt.Fprintf(os.Stderr, "ERROR: --trigger 非法: %q（合法 cli|verify|test|deploy|regress|commit）\n", *trigger)
		return 2
	}
	root, err := traceRoot(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	var st *ledger.Store
	if *ifExists {
		st, err = ledger.OpenExisting(*data, root)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Println("（无台账库，跳过）")
			return 0
		}
	} else {
		st, err = ledger.Open(*data, root)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	if merr := st.MigrateErr(); merr != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 台账库结构升级失败，本轮结果未入库: %v\n", merr)
		return 1
	}
	// 打开台账补记一次（提交门/验收门路径各自独立打开，不重复调用）。
	if _, berr := st.BackfillCommitEvents(root); berr != nil {
		fmt.Fprintf(os.Stderr, "WARN: 补记提交事件失败（忽略）: %v\n", berr)
	}
	onlySet := map[string]bool{}
	for _, s := range strings.Split(*only, ",") {
		if s = strings.ToUpper(strings.TrimSpace(s)); s != "" {
			onlySet[s] = true
		}
	}
	mode := "affected"
	if strings.TrimSpace(*req) != "" {
		mode = "req"
	} else if len(onlySet) > 0 {
		mode = "only"
	} else if *fullFlag {
		mode = "full"
	}
	var candidates []ledger.TestCase
	var scopeOverride, fp, changedStr string
	collectChanged := func() {
		if cf, cerr := ledger.ChangedFiles(root); cerr == nil {
			changedStr = strings.Join(cf, "\n")
		}
	}
	switch mode {
	case "affected":
		tests, lerr := st.ListTests("")
		if lerr != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", lerr)
			return traceExit(lerr)
		}
		autoCount := 0
		for _, t := range tests {
			if t.Kind == ledger.TestKindAuto {
				autoCount++
			}
		}
		if autoCount == 0 {
			fmt.Println("无 auto 用例，跳过")
			return 0
		}
		affected, _, aerr := ledger.AffectedTests(root, tests)
		if aerr != nil {
			// 指纹环境异常：保守退回全量跑（不误漏测）
			fmt.Fprintf(os.Stderr, "WARN: 计算影响面失败（保守跑全部 auto 用例）: %v\n", aerr)
			mode = "full"
			scopeOverride = ledger.RunScopeFull
			collectChanged()
			if f, ferr := st.TraceGateFingerprint(root); ferr == nil {
				fp = f
			}
			break
		}
		if len(affected) == 0 {
			fmt.Println("无受影响用例（全部新鲜），跳过")
			return 0
		}
		collectChanged()
		if strings.TrimSpace(changedStr) == "" {
			fmt.Println("改动点: （无）")
		} else {
			fmt.Printf("改动点: %s\n", strings.Join(strings.Split(changedStr, "\n"), ", "))
		}
		for _, t := range affected {
			fmt.Printf("受影响用例: %s（影响点: %s）\n", t.ID, traceImpactText(root, t))
		}
		candidates = affected
		scopeOverride = ledger.RunScopeAffected
		if f, ferr := st.TraceGateFingerprint(root); ferr == nil {
			fp = f
		}
	case "full":
		scopeOverride = ledger.RunScopeFull
		collectChanged()
		if f, ferr := st.TraceGateFingerprint(root); ferr == nil {
			fp = f
		}
	}
	passN, failN, manualN, recErr, serr := runTraceSuite(st, root, traceRunOpts{
		Req: *req, Only: onlySet, Candidates: candidates, Timeout: *timeout, Trigger: trig,
		Fingerprint: fp, Scope: scopeOverride, ChangedFiles: changedStr,
	}, os.Stdout, os.Stderr)
	if serr != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", serr)
		return traceExit(serr)
	}
	fmt.Printf("结果: 通过 %d / 失败 %d / 跳过 manual %d\n", passN, failN, manualN)
	if (scopeOverride == ledger.RunScopeAffected || scopeOverride == ledger.RunScopeFull) && passN+failN > 0 {
		status := "pass"
		if failN > 0 {
			status = "fail"
		}
		if gerr := st.SetTraceGate(fp, status, traceHead(root), passN, failN); gerr != nil {
			fmt.Fprintf(os.Stderr, "WARN: 写回归门状态失败: %v\n", gerr)
		}
	}
	if failN > 0 {
		// 有失败用例恒 exit 2；入库错误已由 runTraceSuite 打印在 stderr
		return 2
	}
	if recErr != nil {
		// 用例全过但本轮结果未入库（环境故障）：exit 1 明确报错，不静默丢轮次
		return 1
	}
	if passN+failN == 0 {
		if mode == "req" || mode == "only" {
			fmt.Fprintln(os.Stderr, "没有匹配的可执行 auto 用例")
			return 2
		}
		fmt.Println("无 auto 用例，跳过")
		return 0
	}
	return 0
}

// cmdTraceIntake 用户点自动登记子命令（list/dismiss）。
func cmdTraceIntake(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "用法: zb trace intake list|dismiss <id>")
		return 2
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("trace intake list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		fs.Usage = func() {}
		data := fs.String("data", paths.DBDir(), "数据目录")
		dir := fs.String("dir", "", "项目根目录")
		status := fs.String("status", "open", "open|processed|dismissed（空=全部）")
		limit := fs.Int("limit", 50, "最多条数")
		asJSON := fs.Bool("json", false, "JSON 输出")
		if err := fs.Parse(progressReorderArgs(fs, args[1:])); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(os.Stderr, traceUsage)
				return 0
			}
			return 2
		}
		st, _, err := traceOpen(*dir, *data)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return traceExit(err)
		}
		defer st.Close()
		list, err := st.ListIntakes(*status, *limit)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return traceExit(err)
		}
		if *asJSON {
			b, _ := json.MarshalIndent(list, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\t状态\t时间\t需求\t内容")
		for _, it := range list {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", it.ID, it.Status, traceShort(it.Ts, 19),
				traceShort(it.ReqID, 8), traceOneLine(it.Prompt))
		}
		tw.Flush()
		return 0
	case "dismiss":
		fs := flag.NewFlagSet("trace intake dismiss", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		fs.Usage = func() {}
		data := fs.String("data", paths.DBDir(), "数据目录")
		dir := fs.String("dir", "", "项目根目录")
		if err := fs.Parse(progressReorderArgs(fs, args[1:])); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(os.Stderr, traceUsage)
				return 0
			}
			return 2
		}
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "用法: zb trace intake dismiss <id>")
			return 2
		}
		id, perr := strconv.ParseInt(strings.TrimSpace(fs.Arg(0)), 10, 64)
		if perr != nil {
			fmt.Fprintf(os.Stderr, "ERROR: id 非法: %q\n", fs.Arg(0))
			return 2
		}
		st, _, err := traceOpen(*dir, *data)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return traceExit(err)
		}
		defer st.Close()
		if err := st.DismissIntake(id); err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return traceExit(err)
		}
		fmt.Printf("已忽略用户点 #%d\n", id)
		return 0
	}
	fmt.Fprintf(os.Stderr, "未知 intake 子命令: %s（可用: list/dismiss）\n", args[0])
	return 2
}

// traceFirstLine 取文本首行并截断到 n rune（标题缺省值）。
func traceFirstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// traceCommitGateShell guard 的 git commit 回归门：有 auto 用例且存在不
// 新鲜用例（status!=pass / 未记录指纹 / 输入指纹变化）→ 返回拒绝原因并列出
// 需重跑用例。DB 缺失/git/go list 异常 fail-open（放行）。
// 提交门只比对用例新鲜度（最近一次实跑结果 + 输入指纹），不亲自执行用例，
// 因此不会写入 trigger=commit 的轮次；ledger.TriggerCommit 为预留枚举值。
func traceCommitGateShell(dataDir, root, command string) (string, bool) {
	if os.Getenv("ZB_TRACE_GATE") == "off" || strings.Contains(command, "--no-verify") {
		return "", false
	}
	if strings.TrimSpace(root) == "" || strings.TrimSpace(dataDir) == "" {
		return "", false
	}
	st, err := ledger.OpenExisting(dataDir, root)
	if err != nil {
		return "", false
	}
	defer st.Close()
	if merr := st.MigrateErr(); merr != nil {
		// 提交门 fail-open：旧库升级失败只提示一行，照旧按既有门状态裁决
		fmt.Fprintf(os.Stderr, "WARN: 台账库结构升级失败（提交门按 fail-open 继续）: %v\n", merr)
	}
	enforced, ok, reason := st.TraceGateVerdict(root)
	if !enforced || ok {
		return "", false
	}
	return fmt.Sprintf("【需求-用例回归门】拒绝提交：%s。请先运行 `zb trace run`（默认只跑受影响用例）后再提交；应急可设 ZB_TRACE_GATE=off 或加 --no-verify。", reason), true
}

// runTraceGateForVerify task verify 自动附带的 trace 回归门（受影响模式）：
// 无台账库/无 auto 用例零副作用；只跑受影响用例，全部新鲜则直接放行；结果
// 写门展示态（后续 commit 门按用例新鲜度判定）。
func runTraceGateForVerify(dataDir, root string, timeout time.Duration, out, errOut io.Writer) int {
	st, err := ledger.OpenExisting(dataDir, root)
	if err != nil {
		return 0 // 无库/不匹配/异常 fail-open
	}
	defer st.Close()
	if merr := st.MigrateErr(); merr != nil {
		// 验收门 fail-open：旧库升级失败只提示一行并放行，不阻断验收
		fmt.Fprintf(errOut, "WARN: 台账库结构升级失败（trace 回归门按 fail-open 跳过）: %v\n", merr)
		return 0
	}
	tests, terr := st.ListTests("")
	if terr != nil {
		return 0
	}
	autoCount := 0
	for _, t := range tests {
		if t.Kind == ledger.TestKindAuto {
			autoCount++
		}
	}
	if autoCount == 0 {
		return 0
	}
	affected, _, aerr := ledger.AffectedTests(root, tests)
	if aerr != nil {
		fmt.Fprintf(errOut, "WARN: 计算影响面失败（trace 回归门 fail-open 跳过）: %v\n", aerr)
		return 0
	}
	fmt.Fprintf(out, "→ trace 回归门（受影响 %d / 共 %d 条 auto 用例）\n", len(affected), autoCount)
	fp, _ := st.TraceGateFingerprint(root)
	if len(affected) == 0 {
		_ = st.SetTraceGate(fp, "pass", traceHead(root), 0, 0)
		return 0
	}
	changedStr := ""
	if cf, cerr := ledger.ChangedFiles(root); cerr == nil {
		changedStr = strings.Join(cf, "\n")
	}
	passN, failN, manualN, recErr, serr := runTraceSuite(st, root, traceRunOpts{
		Candidates: affected, Timeout: timeout, Trigger: ledger.TriggerVerify,
		Fingerprint: fp, Scope: ledger.RunScopeAffected, ChangedFiles: changedStr,
	}, out, errOut)
	if serr != nil {
		fmt.Fprintf(errOut, "ERROR: trace: %v\n", serr)
		return 2
	}
	fmt.Fprintf(out, "trace: PASS=%d FAIL=%d MANUAL=%d\n", passN, failN, manualN)
	if recErr != nil {
		// 验收门保持 fail-open：用例判定为准，入库失败只留 stderr 提示
		fmt.Fprintf(errOut, "WARN: trace 回归门入库失败（fail-open，本轮结果未入库）: %v\n", recErr)
	}
	if passN+failN > 0 {
		status := "pass"
		if failN > 0 {
			status = "fail"
		}
		_ = st.SetTraceGate(fp, status, traceHead(root), passN, failN)
	}
	if failN > 0 {
		return 2
	}
	return 0
}

// traceExecFn 可替换执行部件：单测在低完整性沙箱里起不了 Git Bash
// （0xC0000142），用假件验证判定/回写/退出码逻辑；生产恒为 traceExec。
// 第三个返回值显式标记超时（不靠输出里的 [timeout] 字符串匹配）。
var traceExecFn = traceExec

// traceBashPath 解析 bash 可执行文件：PATH 找不到时兜底常见 Git Bash 安装
// 路径（deploy-e.cmd 等 cmd 上下文 PATH 可能不含 Git usr/bin）。
func traceBashPath() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	for _, p := range []string{
		`C:\Program Files\Git\usr\bin\bash.exe`,
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files (x86)\Git\usr\bin\bash.exe`,
		`C:\Program Files (x86)\Git\bin\bash.exe`,
		"/usr/bin/bash",
		"/bin/bash",
	} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return "bash"
}

// traceExecEnv 给 bash 子进程补 PATH：从 cmd 上下文直接调 Git Bash 时
// Windows PATH 可能不含 Git 的 usr/bin/cmd/bin，导致 grep/bash/git 找不到。
func traceExecEnv(bashPath string) []string {
	env := os.Environ()
	dir := filepath.Dir(bashPath)
	var extra []string
	add := func(d string) {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			extra = append(extra, d)
		}
	}
	add(dir)
	if strings.Contains(strings.ToLower(filepath.ToSlash(dir)), "/usr/bin") {
		gitRoot := filepath.Dir(filepath.Dir(dir))
		add(filepath.Join(gitRoot, "cmd"))
		add(filepath.Join(gitRoot, "bin"))
	}
	if len(extra) == 0 {
		return env
	}
	prefix := strings.Join(extra, string(os.PathListSeparator))
	for i, kv := range env {
		if len(kv) >= 5 && strings.EqualFold(kv[:5], "PATH=") {
			env[i] = kv[:5] + prefix + string(os.PathListSeparator) + kv[5:]
			return env
		}
	}
	return append(env, "PATH="+prefix)
}

// traceExec 在 root 下执行 bash -c cmd，返回退出码、合并输出与是否超时。
// 超时必须杀整棵进程树：Windows 下 CommandContext 只杀 bash 本身，孙进程
// （如 go test）会继续持有输出管道导致 CombinedOutput 永不返回；Cancel 用
// taskkill /T 杀树，WaitDelay 兜底强制关闭管道。
func traceExec(root, cmd string, timeout time.Duration) (int, string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	bashPath := traceBashPath()
	c := exec.CommandContext(ctx, bashPath, "-c", cmd)
	c.Dir = root
	c.Env = traceExecEnv(bashPath)
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		if runtime.GOOS == "windows" {
			return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid)).Run()
		}
		return c.Process.Kill()
	}
	c.WaitDelay = 3 * time.Second
	out, err := c.CombinedOutput()
	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else {
			rc = 127
		}
	}
	if ctx.Err() == context.DeadlineExceeded {
		return 124, string(out) + "\n[timeout]", true
	}
	return rc, string(out), false
}

// traceHead 取当前 HEAD（失败返回空串，不阻断）。
func traceHead(root string) string {
	sha, _, _, err := ledger.GitHead(root, 5*time.Second)
	if err != nil {
		return ""
	}
	return sha
}

func cmdTraceList(args []string) int {
	fs := flag.NewFlagSet("trace list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	req := fs.String("req", "", "只列该需求的用例")
	asJSON := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	reqs, err := st.ListReqs(nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	tests, err := st.ListTests(*req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	intakes, _ := st.ListIntakes(ledger.IntakeOpen, 20)
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"reqs": reqs, "tests": tests, "open_intakes": intakes}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	if len(intakes) > 0 {
		fmt.Println("== 待处理用户点（zb trace add-req --from-intake N / intake dismiss N）==")
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\t时间\t内容")
		for _, it := range intakes {
			fmt.Fprintf(tw, "%d\t%s\t%s\n", it.ID, traceShort(it.Ts, 19), traceOneLine(it.Prompt))
		}
		tw.Flush()
		fmt.Println()
	}
	printTraceTables(reqs, tests)
	return 0
}

func printTraceTables(reqs []ledger.Req, tests []ledger.TestCase) {
	// 需求用例统计
	byReq := map[string][3]int{} // total, pass, fail
	for _, t := range tests {
		c := byReq[t.ReqID]
		c[0]++
		if t.Status == ledger.TestStatusPass {
			c[1]++
		} else if t.Status == ledger.TestStatusFail {
			c[2]++
		}
		byReq[t.ReqID] = c
	}
	fmt.Println("== 需求表 ==")
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "需求\t状态\t用例(通过/失败/总)\t标题")
	for _, r := range reqs {
		c := byReq[r.ID]
		fmt.Fprintf(tw, "%s\t%s\t%d/%d/%d\t%s\n", r.ID, r.Status, c[1], c[2], c[0], traceOneLine(r.Title))
	}
	tw.Flush()
	fmt.Println("\n== 用例表 ==")
	tw = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "用例\t需求\t类型\t状态\t最近运行\t提交\t标题")
	for _, t := range tests {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.ReqID, t.Kind, t.Status,
			traceShort(t.LastRun, 19), traceShort(t.LastCommit, 7), traceOneLine(t.Title))
	}
	tw.Flush()
}

func cmdTraceShow(args []string) int {
	fs := flag.NewFlagSet("trace show", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	asJSON := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "用法: zb trace show <REQ-001|TC-001>")
		return 2
	}
	code := strings.ToUpper(strings.TrimSpace(fs.Arg(0)))
	st, root, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	if strings.HasPrefix(code, "TC-") {
		t, err := st.GetTest(code)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			return traceExit(err)
		}
		if t == nil {
			fmt.Fprintf(os.Stderr, "ERROR: 用例 %s 不存在\n", code)
			return 2
		}
		events, _ := st.Events(20, code)
		if *asJSON {
			b, _ := json.MarshalIndent(map[string]any{"test": t, "events": events}, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		fmt.Printf("用例 %s（%s）\n需求: %s\n标题: %s\n类型: %s\n状态: %s\n最近运行: %s @ %s\n命令: %s\n期望: %s\n影响点: %s\n",
			t.ID, t.Kind, t.ReqID, t.Title, t.Kind, t.Status, traceShort(t.LastRun, 19), traceShort(t.LastCommit, 7),
			t.Cmd, t.Expect, traceImpactText(root, *t))
		printTraceEvents(events)
		return 0
	}
	req, err := st.GetReq(code)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if req == nil {
		fmt.Fprintf(os.Stderr, "ERROR: 需求 %s 不存在\n", code)
		return 2
	}
	tests, _ := st.ListTests(code)
	events, _ := st.Events(20, code)
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"req": req, "tests": tests, "events": events}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("需求 %s\n标题: %s\n状态: %s\n来源: %s\n详情: %s\n", req.ID, req.Title, req.Status, req.Source, req.Detail)
	if len(tests) > 0 {
		fmt.Println("关联用例:")
		for _, t := range tests {
			fmt.Printf("  %s [%s/%s] %s\n", t.ID, t.Kind, t.Status, t.Title)
		}
	} else {
		fmt.Println("关联用例: （无）")
	}
	printTraceEvents(events)
	return 0
}

func printTraceEvents(events []ledger.Event) {
	if len(events) == 0 {
		return
	}
	fmt.Println("事件流（新→旧）:")
	for _, e := range events {
		fmt.Printf("  %s  %-10s %-8s %s\n", traceShort(e.Ts, 19), e.Kind, traceShort(e.ItemID, 8), traceOneLine(e.Payload))
	}
}

func cmdTraceTimeline(args []string) int {
	fs := flag.NewFlagSet("trace timeline", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	item := fs.String("item", "", "只看该条目（REQ/TC）")
	limit := fs.Int("limit", 30, "最多条数")
	asJSON := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	events, err := st.Events(*limit, *item)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if *asJSON {
		b, _ := json.MarshalIndent(events, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "时间\t事件\t条目\t摘要")
	for _, e := range events {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", traceShort(e.Ts, 19), e.Kind, traceShort(e.ItemID, 8), traceOneLine(e.Payload))
	}
	tw.Flush()
	return 0
}

func cmdTraceAt(args []string) int {
	fs := flag.NewFlagSet("trace at", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	asJSON := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "用法: zb trace at <commit>")
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	sn, err := st.GetSnapshot(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if sn == nil {
		fmt.Fprintf(os.Stderr, "ERROR: 提交 %s 没有快照\n", fs.Arg(0))
		return 2
	}
	var state ledger.TraceState
	if err := json.Unmarshal([]byte(sn.StateJSON), &state); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 快照内容解析失败: %v\n", err)
		return 1
	}
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"snapshot": sn, "state": state}, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("提交 %s 时的状态（快照时间 %s）\n", sn.CommitSHA, sn.Ts)
	fmt.Printf("需求 %d（覆盖 %d）；用例 %d（通过 %d / 失败 %d / 待跑 %d）\n",
		state.Counts.Reqs, state.Counts.Covered, state.Counts.Tests, state.Counts.Pass, state.Counts.Fail, state.Counts.Pending)
	fmt.Println("\n需求表:")
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "需求\t状态\t用例(通过/失败/总)\t标题")
	for _, r := range state.Reqs {
		fmt.Fprintf(tw, "%s\t%s\t%d/%d/%d\t%s\n", r.ID, r.Status, r.TestPass, r.TestFail, r.TestTotal, traceOneLine(r.Title))
	}
	tw.Flush()
	fmt.Println("\n用例表:")
	tw = tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "用例\t需求\t类型\t状态\t标题")
	for _, t := range state.Tests {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.ReqID, t.Kind, t.Status, traceOneLine(t.Title))
	}
	tw.Flush()
	return 0
}

func cmdTraceStatus(args []string) int {
	fs := flag.NewFlagSet("trace status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	asJSON := fs.Bool("json", false, "JSON 输出")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	sum, err := st.TraceSummary()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if *asJSON {
		b, _ := json.MarshalIndent(sum, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("需求 %d（覆盖 %d / 未覆盖 %d）\n", sum.Reqs, sum.Covered, sum.Uncovered)
	fmt.Printf("需求状态: %s\n", traceMapLine(sum.ReqsByStatus))
	fmt.Printf("用例 %d；状态: %s\n", sum.Tests, traceMapLine(sum.TestsByStatus))
	if sum.LastSnapshot != nil {
		fmt.Printf("最近快照: %s @ %s\n", traceShort(sum.LastSnapshot.CommitSHA, 7), traceShort(sum.LastSnapshot.Ts, 19))
	} else {
		fmt.Println("最近快照: （无）")
	}
	return 0
}

func cmdTraceSnapshot(args []string) int {
	fs := flag.NewFlagSet("trace snapshot", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	commit := fs.String("commit", "", "提交 SHA（缺省 HEAD）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	st, root, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	c := strings.TrimSpace(*commit)
	if c == "" {
		c = traceHead(root)
	}
	if c == "" {
		fmt.Fprintln(os.Stderr, "ERROR: 取不到 HEAD（非 git 仓库？用 --commit 指定）")
		return 2
	}
	state, err := st.SnapshotState(c)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	fmt.Printf("已记录快照 %s：需求 %d（覆盖 %d）；用例 %d（通过 %d / 失败 %d / 待跑 %d）\n",
		c, state.Counts.Reqs, state.Counts.Covered, state.Counts.Tests, state.Counts.Pass, state.Counts.Fail, state.Counts.Pending)
	return 0
}

func cmdTraceExport(args []string) int {
	fs := flag.NewFlagSet("trace export", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {}
	data := fs.String("data", paths.DBDir(), "数据目录")
	dir := fs.String("dir", "", "项目根目录")
	out := fs.String("out", "", "输出文件（缺省 stdout）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, traceUsage)
			return 0
		}
		return 2
	}
	st, _, err := traceOpen(*dir, *data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	defer st.Close()
	md, err := st.ExportTraceMarkdown()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return traceExit(err)
	}
	if *out == "" {
		fmt.Print(md)
		return 0
	}
	if err := os.WriteFile(*out, []byte(md), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 写 %s: %v\n", *out, err)
		return 1
	}
	fmt.Printf("已导出 %s\n", *out)
	return 0
}

// traceOneLine 单行化（防换行破坏表格）。
func traceOneLine(s string) string {
	if s == "" {
		return "-"
	}
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	r := []rune(s)
	if len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// traceShort 截断展示串（空值显示 -）。
func traceShort(s string, n int) string {
	if s == "" {
		return "-"
	}
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// traceMapLine 状态计数 map 的稳定展示串。
func traceMapLine(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// 固定顺序：常用状态在前，其余按字典序
	order := []string{"todo", "doing", "fixing", "delivered", "accepted", "shelved", "void", "pending", "pass", "fail", "blocked"}
	seen := map[string]bool{}
	var parts []string
	for _, k := range order {
		if v, ok := m[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%d", k, v))
			seen[k] = true
		}
	}
	for _, k := range keys {
		if !seen[k] {
			parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
		}
	}
	return strings.Join(parts, " ")
}
