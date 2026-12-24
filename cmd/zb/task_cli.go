// task_cli.go：zb task 子命令族（2026-12-16 验收放行试行）。
//
// check 只读：读计划文件并做程序对账（需求点覆盖、条目格式、模糊/悬空词、
// 副作用词、占位符、manual 说明、存疑/待确认与回归节）；不写任何文件，
// 不执行任务书里的任何命令。
//
// 退出码：0 无 FAIL / 2 有 FAIL（--strict 时 WARN 也按 FAIL 计）
// / 1 参数错误或任务文件读取/解析失败。
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"zb/internal/taskfile"
)

// taskSubcommands 注册表：check 在本文件注册；verify 由另一个文件用 init() 注册。
var taskSubcommands = map[string]func(args []string, stdout, stderr io.Writer) int{
	"check": cmdTaskCheck,
}

const taskUsageText = `zb task — 计划文件任务工具

用法:
  zb task check <任务文件> [--strict]
      只读对账计划文件：检查「需求点」与「功能验收」条目格式、需求点覆盖与
      夹带、模糊/悬空词、命令副作用词、占位符、manual 说明、存疑/待确认与
      「回归保障」节；不写任何文件，不执行任务书里的任何命令。
      --strict：WARN 也按 FAIL 计。
      退出码：0 无 FAIL / 2 有 FAIL / 1 参数或任务文件读取错误

  zb task verify <任务文件> [--only A1,A3] [--dir D] [--timeout 120s] [--tail 15]
                 [--no-trace] [--data D]
      逐条重跑功能验收的 auto 条目并比对期望；manual 条目列出待人工确认。
      末尾自动附 trace 回归门（项目台账库有 auto 用例时执行，失败 exit 2）；
      --no-trace 跳过回归门（应急逃生）；--data 台账库数据目录。
      --only：只跑列出的编号（逗号分隔）；缺省跑全部。
      --dir：命令工作目录（缺省=任务文件所在 git 根）。
      --timeout：每条命令超时（缺省 120s）。
      --tail：FAIL/ERROR 时打印输出末尾行数（缺省 15；0=不打印）。
      退出码：0 无 FAIL/ERROR / 2 有 FAIL/ERROR / 1 用法错、文件读不了、旧格式缺
      「功能验收」节、没有可重跑的 auto 条目或 --only 编号不存在
`

func taskUsage(w io.Writer) {
	fmt.Fprint(w, taskUsageText)
}

// cmdTask 是 zb task 入口：无子命令或 --help/-h 打印用法返回 0；未知子命令报错返回 1。
func cmdTask(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		taskUsage(stdout)
		return 0
	}
	fn, ok := taskSubcommands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "未知子命令: %s\n", args[0])
		taskUsage(stderr)
		return 1
	}
	return fn(args[1:], stdout, stderr)
}

type taskCheckEmitter struct {
	stdout io.Writer
	strict bool
	fails  int
	warns  int
}

func (e *taskCheckEmitter) emit(sev, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if sev == "WARN" && e.strict {
		sev = "FAIL"
	}
	switch sev {
	case "FAIL":
		e.fails++
	case "WARN":
		e.warns++
	}
	fmt.Fprintf(e.stdout, "%s %s\n", sev, msg)
}

func (e *taskCheckEmitter) pass(format string, args ...any) {
	e.emit("PASS", format, args...)
}

func (e *taskCheckEmitter) fail(format string, args ...any) {
	e.emit("FAIL", format, args...)
}

func (e *taskCheckEmitter) warn(format string, args ...any) {
	e.emit("WARN", format, args...)
}

// cmdTaskCheck 只读核对计划文件；规则按 S1→S12 顺序，每条至少输出一行。
func cmdTaskCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("task check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {} // 用法输出在解析后按错误类型分流：help→stdout，其它→stderr
	strict := fs.Bool("strict", false, "WARN 也按 FAIL 计")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			taskUsage(stdout)
			return 0
		}
		taskUsage(stderr)
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "ERROR: zb task check 需要且只需要 1 个任务文件参数（实际 %d 个）\n", fs.NArg())
		return 1
	}
	path := fs.Arg(0)
	doc, err := taskfile.Parse(path)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}

	e := &taskCheckEmitter{stdout: stdout, strict: *strict}

	// S1 需求点节存在且至少 1 条。
	if !doc.HasReqSection || len(doc.Reqs) == 0 {
		e.fail("S1 缺「需求点」节或没有条目")
	} else {
		e.pass("S1 需求点 %d 条", len(doc.Reqs))
	}

	// S2 功能验收节存在且至少 1 条格式合法条目。
	validItems := 0
	for _, it := range doc.Items {
		if len(it.Problems) == 0 {
			validItems++
		}
	}
	if !doc.HasFuncSection || validItems == 0 {
		e.fail("S2 缺「功能验收」节或没有格式合法的条目")
	} else {
		e.pass("S2 功能验收条目 %d 条格式合法", validItems)
	}

	// S3 文件级与条目级格式问题逐条列出。
	var s3 []string
	s3 = append(s3, doc.Problems...)
	for _, it := range doc.Items {
		s3 = append(s3, it.Problems...)
	}
	if len(s3) == 0 {
		e.pass("S3 条目格式全部合法")
	} else {
		for _, p := range s3 {
			e.fail("S3 %s", p)
		}
	}

	// S4 对账-遗漏：每个需求点至少被任意桶的一条验收条目引用。
	covered := make(map[string]bool)
	for _, it := range doc.Items {
		for _, ref := range it.Refs {
			covered[ref] = true
		}
	}
	s4 := 0
	for _, r := range doc.Reqs {
		if !covered[r.ID] {
			s4++
			e.fail("S4 %s 没有任何验收条目覆盖（第 %d 行）", r.ID, r.Line)
		}
	}
	if s4 == 0 {
		e.pass("S4 需求点全部被覆盖")
	}

	// S5 对账-夹带：引用必须存在；补充桶不得引用；直译/存疑桶必须引用。
	reqSet := doc.ReqSet()
	s5 := 0
	for _, it := range doc.Items {
		for _, ref := range it.Refs {
			if !reqSet[ref] {
				s5++
				e.fail("S5 %s 引用了不存在的 %s（第 %d 行）", it.ID, ref, it.Line)
			}
		}
		if it.Bucket == taskfile.BucketExtra && len(it.Refs) > 0 {
			s5++
			e.fail("S5 补充桶不得引用需求点：%s（第 %d 行）", it.ID, it.Line)
		}
		if (it.Bucket == taskfile.BucketDirect || it.Bucket == taskfile.BucketDoubt) && len(it.Refs) == 0 {
			s5++
			e.fail("S5 直译或存疑桶必须引用需求点：%s（第 %d 行）", it.ID, it.Line)
		}
	}
	if s5 == 0 {
		e.pass("S5 对账一致")
	}

	// S6 描述模糊词（WARN）。
	s6 := 0
	for _, it := range doc.Items {
		if w := taskfile.HitWord(it.Desc, taskfile.VagueWords); w != "" {
			s6++
			e.warn("S6 %s 描述含模糊词「%s」（第 %d 行）", it.ID, w, it.Line)
		}
	}
	if s6 == 0 {
		e.pass("S6 描述无模糊词")
	}

	// S7 auto 描述悬空词且只查退出码。
	s7 := 0
	for _, it := range doc.Items {
		if it.Mode != "auto" {
			continue
		}
		w := taskfile.HitWord(it.Desc, taskfile.DanglingWords)
		if w == "" {
			continue
		}
		hasSub := false
		for _, ex := range it.Expects {
			switch ex.Kind {
			case "contains", "lacks", "empty":
				hasSub = true
			}
		}
		if !hasSub {
			s7++
			e.fail("S7 %s 描述含悬空词「%s」但只查退出码，无法判定；改成输出子串或标 manual（第 %d 行）", it.ID, w, it.Line)
		}
	}
	if s7 == 0 {
		e.pass("S7 auto 条目无悬空词仅查退出码")
	}

	// S8 auto 命令含副作用词。
	s8 := 0
	for _, it := range doc.Items {
		if it.Mode != "auto" {
			continue
		}
		if w := taskfile.HitWord(it.Cmd, taskfile.SideEffectWords); w != "" {
			s8++
			e.fail("S8 %s 命令含副作用词「%s」，有副作用的验收必须标 manual（第 %d 行）", it.ID, w, it.Line)
		}
	}
	if s8 == 0 {
		e.pass("S8 命令无副作用词")
	}

	// S9 描述/命令/人工说明/需求点正文与来源/期望子串残留占位符。
	s9 := 0
	scanS9 := func(id, field string, line int) {
		if field == "" {
			return
		}
		for _, ph := range taskfile.Placeholders {
			if ph != "" && strings.Contains(field, ph) {
				s9++
				e.fail("S9 %s 占位符未替换：%s（第 %d 行）", id, ph, line)
			}
		}
	}
	for _, it := range doc.Items {
		scanS9(it.ID, it.Desc, it.Line)
		scanS9(it.ID, it.Cmd, it.Line)
		scanS9(it.ID, it.Manual, it.Line)
		for _, ex := range it.Expects {
			scanS9(it.ID, ex.Sub, it.Line)
		}
	}
	for _, r := range doc.Reqs {
		scanS9(r.ID, r.Text, r.Line)
		scanS9(r.ID, r.Source, r.Line)
	}
	if s9 == 0 {
		e.pass("S9 无占位符残留")
	}

	// S10 manual 说明须点明由谁来看（WARN）。
	s10 := 0
	manualMarkers := []string{"用户", "人工", "目视", "真机"}
	for _, it := range doc.Items {
		if it.Mode != "manual" {
			continue
		}
		if taskfile.HitWord(it.Manual, manualMarkers) == "" {
			s10++
			e.warn("S10 %s 的 manual 说明没点明由谁来看（第 %d 行）", it.ID, it.Line)
		}
	}
	if s10 == 0 {
		e.pass("S10 manual 说明均点明由谁来看")
	}

	// S11 存疑条目或来源含「待确认」的需求点（WARN）。
	doubtN := 0
	for _, it := range doc.Items {
		if it.Bucket == taskfile.BucketDoubt {
			doubtN++
		}
	}
	pendingN := 0
	for _, r := range doc.Reqs {
		if strings.Contains(r.Source, "待确认") {
			pendingN++
		}
	}
	if doubtN > 0 || pendingN > 0 {
		e.warn("S11 存疑 %d 条、待确认需求点 %d 条：等用户拍板，超时默认不放行", doubtN, pendingN)
	} else {
		e.pass("S11 无存疑条目或待确认需求点")
	}

	// S12 回归保障节（WARN）。
	if !doc.HasRegression {
		e.warn("S12 缺「回归保障」节")
	} else {
		e.pass("S12 有「回归保障」节")
	}

	fmt.Fprintf(stdout, "结论：FAIL=%d WARN=%d（任务文件：%s）\n", e.fails, e.warns, path)
	if e.fails > 0 {
		return 2
	}
	return 0
}
