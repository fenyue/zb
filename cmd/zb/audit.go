// audit.go：zb audit 子命令族（2026-12-18）：audit stuck 会话卡死只读探针。
// 判据固化自 2026-12-06「对话跑一半就停」排查的两个 python 探针（tmp 会被
// 每日任务清掉，故入库）：C1=末轮 step-start 滞留超阈；C2=末 4 条 part 存在
// 后台标记（Bash run_in_background / TaskOutput）且超阈；附错误签名
// 死亡/恢复。判据与查询在 internal/audit，本文件只做参数解析、只读打开
// （analyze.RoDSN，WAL 活库禁写）、输出与退出码。
// 退出码：0 无卡死 / 2 有卡死 / 1 运行错误。
package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"zb/internal/analyze"
	"zb/internal/audit"
)

const auditUsageText = `zb audit stuck [--days N] [--stale-h H] [--db <路径>] [--json]
      只读扫 ZCode db（WAL 活库禁写；缺省 ~/.zcode/cli/db/db.sqlite，--db 仅供测试注入）：
      C1 卡死=会话最新 part data type=="step-start" 且距今超 --stale-h（默认 1h）；
      C2 后台停=末 4 条 part 存在后台标记（Bash 类 part 的
      state.input.run_in_background==true 或 TaskOutput 类 part）且最新
      part 距今超阈；错误签名=近 --days（默认 7）天 model_usage
      status='error' 行（error_type + message 前 80 字符数字归一 N）计数
      top15；错误后 30 分钟内同会话有 completed 轮=恢复，否则=死亡。
      --json：stdout 只输出一个 JSON 对象（恒含 stale_sessions/
      error_signatures/skipped_rows 三键）；缺表等降级说明在 check_errors。
      退出码：0 无卡死 / 2 有卡死 / 1 运行错误。
`

// auditUsage 打印用法。
func auditUsage(w io.Writer) {
	fmt.Fprint(w, auditUsageText)
}

// cmdAudit 是 zb audit 入口（main.go 单行注册，自带退出码语义）。
func cmdAudit(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		auditUsage(stdout)
		return 2
	}
	switch args[0] {
	case "stuck":
		return cmdAuditStuck(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		auditUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "未知 audit 子命令: %s\n", args[0])
		auditUsage(stderr)
		return 2
	}
}

// cmdAuditStuck 解析 stuck 参数并跑探针：只接受 --days/--stale-h/--db/--json，
// 未知参数打印用法返回 2；db 打不开或缺 part/session 表返回 1；
// 有卡死会话返回 2，否则 0。
func cmdAuditStuck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("audit stuck", flag.ContinueOnError)
	// flag 包自带的报错输出已关闭：错误文本统一打到 stderr。
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	days := fs.Int("days", 7, "错误签名回看窗口（天）")
	staleH := fs.Float64("stale-h", 1, "卡死判定阈值（小时）")
	dbFlag := fs.String("db", "", "ZCode db.sqlite 路径（缺省 ~/.zcode/cli/db/db.sqlite；仅供测试注入）")
	asJSON := fs.Bool("json", false, "stdout 只输出一个 JSON 对象")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			auditUsage(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		auditUsage(stderr)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: 多余参数 %q\n", fs.Arg(0))
		auditUsage(stderr)
		return 2
	}
	if *days <= 0 || *staleH <= 0 {
		fmt.Fprintf(stderr, "ERROR: --days 与 --stale-h 须为正数\n")
		auditUsage(stderr)
		return 2
	}
	path := *dbFlag
	if path == "" {
		p, err := defaultZCodeDB()
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: 解析缺省 ZCode db 路径: %v\n", err)
			return 1
		}
		path = p
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(path))
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: 打开 ZCode db %s: %v\n", path, err)
		return 1
	}
	defer db.Close()
	report, err := audit.Run(db, audit.Options{
		Now:        time.Now(),
		Days:       *days,
		StaleHours: *staleH,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
	if *asJSON {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(b))
	} else {
		audit.RenderHuman(stdout, report, path)
	}
	if len(report.StaleSessions) > 0 {
		return 2
	}
	return 0
}
