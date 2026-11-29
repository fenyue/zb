// obs-report 子命令——观测自动化 CLI 壳（纯逻辑在 internal/obsreport，
// 口径冻结自早期观测方案交接节）。
//
// 用法：zb obs-report --since <上线锚 RFC3339> [--zcode-db P] [--data D] [--hits P] [--inject-bytes N] [--json]
//
// 路径缺省（领域致命项 5）：zcode-db=~/.zcode/cli/db/db.sqlite；hits=--data
// 父目录 guard-hits.jsonl（数据根先例：--data 是 db 目录，留痕放其父）。
// 注入字节复测不自算：`zb inject ... | wc -c` 的数直传 --inject-bytes，本命令
// 只汇总展示（缺省输出「未提供」）。
//
// 退出码契约（报告型命令，lint-assert/mutate 同批先例）：报告产出恒 exit 0
// （hits 缺失/空 fail-open 只 stderr 警告——领域致命项 4）；仅使用错误 exit 2
// （flag 解析失败/位置参数/--since 缺失或格式错）；db 打开/查询失败 fail-fast
// exit 1（指标①②无降级源——领域致命项 1），单独 os.Exit 禁走 main 的 err 路径。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"zb/internal/guard"
	"zb/internal/obsreport"
)

func cmdObsReport(args []string) int {
	return obsReportRun(args, os.Stdout, os.Stderr)
}

func obsReportRun(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("obs-report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	zcodeDB := fs.String("zcode-db", "", "ZCode db.sqlite 路径（缺省 ~/.zcode/cli/db/db.sqlite，mode=ro 只读）")
	data := fs.String("data", defaultDataDir(), "zkb 数据 db 目录（推导 hits 缺省=父目录 guard-hits.jsonl）")
	hits := fs.String("hits", "", "guard-hits.jsonl 路径（缺省=--data 父目录下 guard-hits.jsonl；缺失时指标③④=null）")
	sinceS := fs.String("since", "", "上线锚 RFC3339（必填无默认：part/tool_usage 时间窗下界，禁全库扫）")
	injectBytes := fs.Int64("inject-bytes", -1, "四块常驻注入字节数（zb inject stdout wc 直传；<0=未提供）")
	asJSON := fs.Bool("json", false, "机读 JSON 输出（字段名冻结供两期 diff）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "obs-report: 不接受位置参数")
		return 2
	}
	if *sinceS == "" {
		fmt.Fprintln(stderr, "obs-report: --since 必填（上线锚 RFC3339，如 2026-11-03T19:47:00+08:00）")
		return 2
	}
	anchor, err := time.ParseInLocation(time.RFC3339, *sinceS, time.Local)
	if err != nil {
		fmt.Fprintf(stderr, "obs-report: --since 解析失败: %v\n", err)
		return 2
	}
	dbPath := *zcodeDB
	if dbPath == "" {
		if dbPath, err = defaultZCodeDB(); err != nil {
			fmt.Fprintf(stderr, "obs-report: 解析 zcode-db 缺省路径: %v\n", err)
			return 1
		}
	}
	hitsPath := *hits
	if hitsPath == "" && *data != "" {
		hitsPath = filepath.Join(filepath.Dir(*data), guard.HitsFile)
	}
	var inject *int64
	if *injectBytes >= 0 {
		v := *injectBytes
		inject = &v
	}

	rep, warns, err := obsreport.Run(obsreport.Options{
		ZcodeDB:     dbPath,
		HitsPath:    hitsPath,
		Anchor:      anchor,
		InjectBytes: inject,
	})
	for _, w := range warns {
		fmt.Fprintf(stderr, "obs-report: %s\n", w) // fail-open 警告（③④=null 时与输出对得上）
	}
	if err != nil {
		fmt.Fprintf(stderr, "obs-report: %v\n", err)
		return 1
	}

	if *asJSON {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "obs-report: JSON 编码: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	printObsTable(stdout, anchor, rep)
	return 0
}

// printObsTable 人读表格（指标/值/窗口三列，tab 分列——CJK 宽度下 tab 比空格
// 填充稳）。率一位小数带 %；null=无数据/未提供（与 JSON null 同义）。
func printObsTable(w io.Writer, anchor time.Time, rep *obsreport.Report) {
	fmt.Fprintf(w, "zb obs-report\t上线锚 %s\n", anchor.Format(time.RFC3339))
	fmt.Fprintln(w, "指标\t值\t窗口")
	rate := func(r *float64) string {
		if r == nil {
			return "null"
		}
		return fmt.Sprintf("%.1f%%", *r*100)
	}
	ruleRate := func(rule string) string {
		if rep.DenyRates == nil {
			return "null"
		}
		return rate(rep.DenyRates[rule])
	}
	fmt.Fprintf(w, "①Read条款达成率(触发集合·主判定)\t%s\t锚后 触发%d次\n",
		rate(rep.ReadClauseComplianceAfter), rep.ReadClauseTriggeredAfter)
	fmt.Fprintf(w, "①先Read执行率(写操作类)\t%s\t锚后累计 coder/coder53/tester\n",
		rate(rep.ReadRateWriteAgentsAfter))
	fmt.Fprintf(w, "①先Read执行率(全类型)\t%s\t锚前7天\n", rate(rep.ReadRateBefore))
	fmt.Fprintf(w, "①先Read执行率(全类型)\t%s\t锚后累计\n", rate(rep.ReadRateAfter))
	// 分组明细：只读代理（scout/vision）本不受 Read 条款约束，单列以免误读为缺陷。
	for _, typ := range sortedAgentTypes(rep.ReadRateByAgent) {
		fmt.Fprintf(w, "  ①分类型 %s\t%s\t锚后累计\n", typ, rate(rep.ReadRateByAgent[typ]))
	}
	fmt.Fprintf(w, "②not-been-read错误数\t%d\t锚前7天\n", rep.NotBeenReadBefore)
	fmt.Fprintf(w, "②not-been-read错误数\t%d\t锚后7天\n", rep.NotBeenReadAfter)
	fmt.Fprintf(w, "②not-been-read差值(后-前)\t%+d\t—\n", rep.NotBeenReadDelta)
	for _, rule := range obsreport.WorkflowRules {
		fmt.Fprintf(w, "③deny率 %s\t%s\tdeny=hits/checked=part锚后\n", rule, ruleRate(rule))
	}
	fmt.Fprintf(w, "④计划-实现偏差率(R-diff)\t%s\tdeny=hits/checked=part锚后\n", ruleRate("R-diff"))
	if rep.InjectBytes == nil {
		fmt.Fprintln(w, "⑤注入字节\t未提供\t—")
	} else {
		fmt.Fprintf(w, "⑤注入字节\t%d\t—\n", *rep.InjectBytes)
	}
	// ⑥探针命中（2026-11-13）：probe=true 行已排除出③④分子，单列展示透明。
	fmt.Fprintf(w, "⑥探针命中\t%d 次（已排除）\t不计入③④分子\n", rep.ProbeHits)
}

// sortedAgentTypes 分组键按字母序稳定输出（map 迭代序随机，表格每次跑顺序
// 不同会让两期 diff 对不上）。
func sortedAgentTypes(m map[string]*float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
