// Package obsreport 实现 zb obs-report 观测自动化。
//
// 口径冻结自早期观测方案交接节第 2 条：指标定义/分子
// 分母/JSON 字段名/JSON 路径（$.state.input.prompt）一律禁改——两期 diff 依赖
// 字段与口径稳定，任何调整须先改计划文件再动代码。
//
// 只读契约（领域致命项 1/2）：ZCode db 一律 mode=ro（复用 analyze.RoDSN 转义
// 语义），绝不写用户库；part/tool_usage 查询全部带时间窗下界（part 百万级
// 禁全库扫，走 time_created/started_at 既有索引）。
//
// fail 语义：db 打开/查询失败 fail-fast 返回 error（指标①②无降级源）；
// hits 缺失/空/不可读 fail-open（指标③④=null+警告，领域致命项 4），调用方
// 保证警告输出且 exit 0。
package obsreport

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"zb/internal/analyze"
	"zb/internal/guard"
)

// AnchorBeforeWindow 锚点前窗口宽度（指标①②共用）：锚点前 7 天，与指标②
// 「锚点前后两周窗口」对齐；同时给指标①锚前窗一个时间下界（part 百万级
// 禁全库扫）。锚后窗：①无上界（累计口径，对齐交接节 t0 快照「上线后 N 派」）、
// ②上界=锚+7天（两期 diff 不随重跑时刻漂移）。
const AnchorBeforeWindow = 7 * 24 * time.Hour

// WorkflowRules 指标③只报的四条流程拦截器规则（2026-11-03 P2 批修上线，
// 上线锚即首条 R-dispatch deny 时刻）。顺序即表格展示序。
var WorkflowRules = []string{"R-dispatch", "R-plan", "R-diff", "R-reviewer-mag"}

// writeAgents 写操作类子代理（R-dispatch 的「Edit 前先 Read」条款只对这几种
// 要求）——指标①主判定分母取它们的聚合。scout/Explore/vision 等只读代理即使
// prompt 不含 Read 也合规，混入分母会使率永不达 100%（2026-11-04 二次验收）。
var writeAgents = map[string]struct{}{
	"coder":   {},
	"coder53": {},
	"tester":  {},
}

// ErrLikePrefix 指标②错误关键字（实弹锁定自 tool_usage 采样，口径冻结禁改）。
const ErrLikePrefix = "File has not been read yet%"

// agentLikePrefix 指标① SQL 粗筛（data 含 "Agent" 字样收窄扫描量）；tool
// 精确判定在 Go 侧，粗筛过匹配不影响正确性。
const agentLikePrefix = `%"Agent"%`

// Report 观测指标集（JSON 字段名冻结，两期 diff 依赖，见
// TestObsReportJSONFieldNames 守卫）。指针字段=nil 语义：①分母 0（率未定义）、
// ③④ hits 缺失或 checked=0、⑤未提供——JSON 落 null 供判别。
type Report struct {
	// ①「先 Read」执行率：Agent 派发 prompt 含「read」字样占比（ToLower 后
	// 包含判定，对齐 SQL LIKE 的 ASCII 大小写不敏感——2026-11-04 验收修正）。
	ReadRateBefore *float64 `json:"read_rate_before"`
	ReadRateAfter  *float64 `json:"read_rate_after"`
	// ①分组口径（2026-11-04 二次验收修正）：全类型混算把 scout/vision 这类
	// 只读代理算进分母（R-dispatch 本不对它们要求 Read 条款），率被系统性拉低
	// 且永不达 100%。ReadRateByAgent=锚后按 subagent_type 分组率；
	// ReadRateWriteAgentsAfter=写操作类（coder/coder53/tester）聚合率。
	// ReadClauseComplianceAfter=**主判定**：分母取 R-dispatch 真正触发 Read
	// 条款的派发（guard.ReadClauseApplies 同源判定，含代码文件引用的 coder
	// 系），这才是「被要求合规的集合」内达成率——实测该集合锚后 17/17=100%，
	// 而全类型混算报 76.9%。ReadClauseTriggeredAfter=该集合样本量（<10 时率
	// 噪声大，需结合样本量判读）。新增字段不改既有语义（两期 diff 兼容）。
	ReadRateByAgent           map[string]*float64 `json:"read_rate_by_agent"`
	ReadRateWriteAgentsAfter  *float64            `json:"read_rate_write_agents_after"`
	ReadClauseComplianceAfter *float64            `json:"read_clause_compliance_after"`
	ReadClauseTriggeredAfter  int                 `json:"read_clause_triggered_after"`
	// ② not-been-read 错误数：锚前/锚后各一周窗口计数与差值（锚后-锚前）。
	NotBeenReadBefore int64 `json:"notbeenread_before"`
	NotBeenReadAfter  int64 `json:"notbeenread_after"`
	NotBeenReadDelta  int64 `json:"notbeenread_delta"`
	// ③ R-* 流程拦截器 deny 率 = hits deny 计数 / part 锚后被检查事件数
	//（checked：R-dispatch=Agent 非空 prompt、R-plan=Write file_path 含 task
	// 路径段、R-diff=Bash command 含 git commit、R-reviewer-mag=reviewer 派发；
	// checked=0 → null）。分母不取 hits allow——四拦截器壳侧判定 allow 不落盘
	//（deny/(deny+allow) 恒 100% 失真，2026-11-04 验收修正弃用）。
	DenyRates map[string]*float64 `json:"deny_rates"`
	// ④ 计划-实现偏差率：R-diff 的 deny/checked（首份数据积累口径）。
	DiffDeviationRate *float64 `json:"diff_deviation_rate"`
	// ⑤ 四块常驻注入字节（zb inject stdout wc 直传；nil=未提供）。
	InjectBytes *int64 `json:"inject_bytes"`
	// ⑥ 探针命中数（2026-11-13，task/2026-11-13-zb功能盘点与清理.md）：
	// hits 中 probe=true 的行（自测探针置 ZB_GUARD_PROBE=1 产生），统计
	// ③④分子时排除；单列保留计数=分列不吞数据，口径透明可审计。
	ProbeHits int `json:"probe_hits"`
}

// Options Run 的输入。HitsPath 为空=视为缺失（③④ null+警告 fail-open）。
type Options struct {
	ZcodeDB     string    // ZCode db.sqlite 路径（mode=ro 打开）
	HitsPath    string    // guard-hits.jsonl（空/不存在 → ③④ fail-open）
	Anchor      time.Time // 上线锚（--since；全部窗口的拆分基准）
	InjectBytes *int64    // 四块注入字节（nil=未提供）
}

// Run 汇总四指标+注入字节。db 打开/查询失败 fail-fast（指标①②无降级源）；
// hits 侧永不返回 error。
func Run(opts Options) (*Report, []string, error) {
	db, err := sql.Open("sqlite", analyze.RoDSN(opts.ZcodeDB))
	if err != nil {
		return nil, nil, fmt.Errorf("打开 ZCode db %s: %w", opts.ZcodeDB, err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		return nil, nil, fmt.Errorf("连接 ZCode db %s（mode=ro）: %w", opts.ZcodeDB, err)
	}

	anchor := opts.Anchor
	beforeFrom := anchor.Add(-AnchorBeforeWindow)
	afterTo := anchor.Add(AnchorBeforeWindow)

	// 指标①锚前/锚后两窗各一次 Agent 扫描；锚后扫描同源产出③的
	// R-dispatch/R-reviewer-mag 分母（checked）与按类型分组率。
	var beforeTotal, beforeRead int
	if beforeTotal, beforeRead, _, _, _, _, err = agentStats(db, beforeFrom, anchor); err != nil {
		return nil, nil, err
	}
	rep := &Report{}
	rep.ReadRateBefore = ratio(beforeRead, beforeTotal)
	var afterTotal, afterRead, reviewerChecked int
	var afterByType map[string][2]int
	var triggered, triggeredRead int
	if afterTotal, afterRead, reviewerChecked, afterByType, triggered, triggeredRead, err =
		agentStats(db, anchor, time.Time{}); err != nil {
		return nil, nil, err
	}
	rep.ReadRateAfter = ratio(afterRead, afterTotal)
	rep.ReadRateByAgent = make(map[string]*float64, len(afterByType))
	writeTotal, writeRead := 0, 0
	for typ, c := range afterByType {
		rep.ReadRateByAgent[typ] = ratio(c[1], c[0])
		if _, ok := writeAgents[typ]; ok {
			writeTotal += c[0]
			writeRead += c[1]
		}
	}
	rep.ReadRateWriteAgentsAfter = ratio(writeRead, writeTotal)
	rep.ReadClauseTriggeredAfter = triggered
	rep.ReadClauseComplianceAfter = ratio(triggeredRead, triggered)

	if rep.NotBeenReadBefore, err = notBeenReadCount(db, beforeFrom, anchor); err != nil {
		return nil, nil, err
	}
	if rep.NotBeenReadAfter, err = notBeenReadCount(db, anchor, afterTo); err != nil {
		return nil, nil, err
	}
	rep.NotBeenReadDelta = rep.NotBeenReadAfter - rep.NotBeenReadBefore

	var warns []string
	if opts.HitsPath == "" {
		warns = append(warns, "hits 路径未提供：指标③④置 null（fail-open）")
	} else {
		denies, probeN, hw := denyCounts(opts.HitsPath)
		warns = append(warns, hw...)
		rep.ProbeHits = probeN
		if denies != nil { // hits 缺失/空：③④=null fail-open，分母查询也免跑
			planChecked, err := writeTaskCount(db, anchor, time.Time{})
			if err != nil {
				return nil, nil, err
			}
			diffChecked, err := bashCommitCount(db, anchor, time.Time{})
			if err != nil {
				return nil, nil, err
			}
			checked := map[string]int{
				"R-dispatch":     afterTotal, // Agent 非空 prompt（与指标①分母同源）
				"R-plan":         planChecked,
				"R-diff":         diffChecked,
				"R-reviewer-mag": reviewerChecked,
			}
			rates := make(map[string]*float64, len(WorkflowRules))
			for _, rule := range WorkflowRules {
				rates[rule] = ratio(denies[rule], checked[rule])
			}
			rep.DenyRates = rates
			rep.DiffDeviationRate = rates["R-diff"]
		}
	}
	rep.InjectBytes = opts.InjectBytes
	return rep, warns, nil
}

// ratio num/denom；denom=0 → nil（率未定义，JSON null）。
func ratio(num, denom int) *float64 {
	if denom == 0 {
		return nil
	}
	r := float64(num) / float64(denom)
	return &r
}

// partData 只取消费字段：$.tool 与 $.state.input 的 prompt/subagent_type/
// file_path/command（prompt 路径口径 2026-11-03 预跑修正实证，禁改回
// $.input.prompt）。
type partData struct {
	Tool  string `json:"tool"`
	State struct {
		Input struct {
			Prompt       string `json:"prompt"`
			SubagentType string `json:"subagent_type"`
			FilePath     string `json:"file_path"`
			Command      string `json:"command"`
		} `json:"input"`
	} `json:"state"`
}

// agentStats 窗口 [from,to) 内 part 行的 Agent 派发统计（一次扫描同源产出
// 指标①与 R-dispatch/R-reviewer-mag 分母；to 零值=无上界）。SQL 只做时间窗+
// LIKE 粗筛，tool 精确判定与字段提取在 Go 侧 json.Unmarshal，SQL 全参数化。
// 返回：total=Agent 非空 prompt 行数（R-dispatch checked）、withRead=prompt
// 含「read」行数、reviewer=subagent_type==reviewer 行数（R-reviewer-mag
// checked，不要求非空 prompt）、byType=按 subagent_type 分组的 [总数,含read]、
// triggered/triggeredRead=**R-dispatch 真正触发 Read 条款的集合**及其合规数
// （判定复用 guard.ReadClauseApplies，与拦截器同源——观测侧自实现正则必然
// 漂移，2026-11-04 实测差异 76.9% vs 100%）。单行 JSON 破损跳过不拖垮整窗。
func agentStats(db *sql.DB, from, to time.Time) (total, withRead, reviewer int, byType map[string][2]int, triggered, triggeredRead int, err error) {
	q := `SELECT data FROM part WHERE time_created >= ? AND data LIKE ?`
	args := []any{from.UnixMilli(), agentLikePrefix}
	if !to.IsZero() {
		q += ` AND time_created < ?`
		args = append(args, to.UnixMilli())
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return 0, 0, 0, nil, 0, 0, fmt.Errorf("读 part: %w", err)
	}
	defer rows.Close()
	byType = map[string][2]int{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, 0, 0, nil, 0, 0, fmt.Errorf("读 part 行: %w", err)
		}
		var pd partData
		if err := json.Unmarshal(raw, &pd); err != nil {
			continue // 破损行跳过（单行 fail-open，不拖垮整窗统计）
		}
		if pd.Tool != "Agent" {
			continue // LIKE 过匹配的非 Agent 行不进任何口径（Go 侧精判）
		}
		if pd.State.Input.Prompt != "" {
			total++
			hasRead := strings.Contains(strings.ToLower(pd.State.Input.Prompt), "read")
			if hasRead {
				withRead++
			}
			key := pd.State.Input.SubagentType
			if key == "" {
				key = "(unspecified)"
			}
			cur := byType[key]
			cur[0]++
			if hasRead {
				cur[1]++
			}
			byType[key] = cur

			// 触发集合：与拦截器同一判定函数，禁另写近似条件。
			if guard.ReadClauseApplies(pd.State.Input.SubagentType, pd.State.Input.Prompt) {
				triggered++
				if hasRead {
					triggeredRead++
				}
			}
		}
		if pd.State.Input.SubagentType == "reviewer" {
			reviewer++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, 0, nil, 0, 0, fmt.Errorf("读 part 读取: %w", err)
	}
	return total, withRead, reviewer, byType, triggered, triggeredRead, nil
}

// writeTaskCount R-plan checked：窗口 [from,to) 内 tool=Write 且 file_path 含
// task 路径段的行数（task/ 与 task\ 双分隔符都匹配——Windows 反斜杠路径下单
// LIKE '%task/%' 全漏，2026-11-04 验收修正；含既有文件改写=偏高估分母即低报
// 率，保守方向）。LIKE 粗筛+Go 侧精判同 agentStats；to 零值=无上界。
func writeTaskCount(db *sql.DB, from, to time.Time) (int, error) {
	q := `SELECT data FROM part WHERE time_created >= ? AND (data LIKE ? OR data LIKE ?)`
	args := []any{from.UnixMilli(), `%task/%`, `%task\%`}
	if !to.IsZero() {
		q += ` AND time_created < ?`
		args = append(args, to.UnixMilli())
	}
	return scanChecked(db, q, args, func(pd partData) bool {
		return pd.Tool == "Write" &&
			(strings.Contains(pd.State.Input.FilePath, `task/`) ||
				strings.Contains(pd.State.Input.FilePath, `task\`))
	})
}

// bashCommitCount R-diff checked：窗口 [from,to) 内 tool=Bash 且 command 含
// `git commit` 字样的行数（to 零值=无上界）。
func bashCommitCount(db *sql.DB, from, to time.Time) (int, error) {
	q := `SELECT data FROM part WHERE time_created >= ? AND data LIKE ?`
	args := []any{from.UnixMilli(), `%git commit%`}
	if !to.IsZero() {
		q += ` AND time_created < ?`
		args = append(args, to.UnixMilli())
	}
	return scanChecked(db, q, args, func(pd partData) bool {
		return pd.Tool == "Bash" && strings.Contains(pd.State.Input.Command, "git commit")
	})
}

// scanChecked 分母查询公共骨架：执行查询+Go 侧解析+谓词精判计数（破损行
// 跳过）。q/args 须已含时间窗下界（part 禁全库扫）。
func scanChecked(db *sql.DB, q string, args []any, match func(partData) bool) (int, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return 0, fmt.Errorf("读 part: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, fmt.Errorf("读 part 行: %w", err)
		}
		var pd partData
		if err := json.Unmarshal(raw, &pd); err != nil {
			continue
		}
		if match(pd) {
			n++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("读 part 读取: %w", err)
	}
	return n, nil
}

// notBeenReadCount 指标②：窗口 [from,to) 内 error_message 前缀匹配
// not-been-read 的 tool_usage 计数（该表行数少，时间窗仍保纪律；to 零值=
// 无上界）。口径冻结=只按 error_message LIKE，不加 status/error_type 过滤。
func notBeenReadCount(db *sql.DB, from, to time.Time) (int64, error) {
	q := `SELECT COUNT(*) FROM tool_usage WHERE error_message LIKE ? AND started_at >= ?`
	args := []any{ErrLikePrefix, from.UnixMilli()}
	if !to.IsZero() {
		q += ` AND started_at < ?`
		args = append(args, to.UnixMilli())
	}
	var n int64
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("读 tool_usage: %w", err)
	}
	return n, nil
}

// hitLine guard-hits.jsonl 单行消费字段（字段名对齐 guard.hitRecord 契约——
// 该结构新增字段一律尾加，不影响本结构解析）。
type hitLine struct {
	Rule   string `json:"rule"`
	Action string `json:"action"` // "deny" | "ask" | "allow"
	// Probe 尾加（2026-11-13）：探针自测命中标记（guard.hitRecord 契约，
	// 写侧 omitempty 只在 true 时落盘）；旧行缺该字段解析为 false 天然兼容。
	Probe bool `json:"probe"`
}

// denyCounts 指标③④分子：hits.jsonl 按 rule 计 deny 行数（WorkflowRules 之外
// 的行照读但不影响结果——rates 只查四条键；四拦截器壳侧判定仅 deny 落盘、
// allow 不落，allow/ask 计数会把分母拉向 0 造成恒 100% 失真，2026-11-04 验收
// 修正后分母改由 part 锚后窗 checked 供给，见 Run）。probe=true 行（探针自测，
// guard 侧 ZB_GUARD_PROBE 置位产生）不计入分子，单列计数返回保持透明。
// 返回值：(rule→deny 计数, 探针命中数, 警告)。文件不存在/空/整文件
// 不可读 → nil map+警告（fail-open，领域致命项 4，不返回 error）；单行 JSON
// 破损跳过计警告。
func denyCounts(hitsPath string) (map[string]int, int, []string) {
	raw, err := os.ReadFile(hitsPath)
	if err != nil {
		return nil, 0, []string{fmt.Sprintf("hits 不可读（%s: %v）：指标③④置 null（fail-open）", hitsPath, err)}
	}
	if strings.TrimSpace(string(raw)) == "" {
		// 空文件与缺失同策（领域致命项 4：不存在/空 → null+警告，exit 0）。
		return nil, 0, []string{fmt.Sprintf("hits 为空（%s）：指标③④置 null（fail-open）", hitsPath)}
	}
	counts := map[string]int{}
	probeN := 0
	var warns []string
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var h hitLine
		if err := json.Unmarshal([]byte(line), &h); err != nil {
			warns = append(warns, fmt.Sprintf("hits 第 %d 行 JSON 破损已跳过: %v", i+1, err))
			continue
		}
		if h.Probe {
			probeN++ // 探针自测命中：排除出分子，计数单列（分列不吞数据）
			continue
		}
		if h.Action == "deny" {
			counts[h.Rule]++
		}
	}
	return counts, probeN, warns
}
