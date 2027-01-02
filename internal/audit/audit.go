// Package audit 固化 2026-12-06「对话跑一半就停」排查（根因=末轮模型请求
// error 后不自动续跑）的两个 python 探针判据——tmp 探针会被每日任务清掉，
// 故固化为 zb audit stuck 只读子命令的数据层。
//
// 判据（照抄探针，勿自行发挥）：
//   - C1 卡死：会话最新 part 的 data JSON type=="step-start" 且距今 > stale 阈值；
//   - C2 后台停：会话末 4 条 part 里存在后台标记（Bash 类 part 的
//     state.input.run_in_background==true 或 TaskOutput 类 part）且最新
//     part 距今 > stale 阈值；
//   - 错误签名：近 N 天 model_usage status='error' 行，签名=error_type +
//     message 前 80 字符（数字归一为 N），按签名计数取 top15；
//   - 死亡/恢复：某 error 轮之后 30 分钟内同会话有 completed 轮=恢复，
//     否则=死亡。
//
// 只读：调用方以 analyze.RoDSN（mode=ro + busy_timeout）打开连接，本包
// 不产生任何写副作用。fail-open：part.data JSON 破损行跳过并计入
// SkippedRows；缺表按检测项降级——model_usage 缺表→签名检测项在
// CheckErrors 报错说明后照常输出，part/session 缺表→卡死检测整体无法
// 进行，返回 error 由 cmd 层定 exit 1。
//
// message.data 不参与判定：判据只用 part.data 的顶层 type/tool 与
// state.input，探针的 message 扫描对固化判据无可提取信号，全表读
// message.data 纯为计数破损行得不偿失，故不读。
package audit

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"time"
)

// Options 探针参数（cmd 层解析后传入）。Now 注入基准时钟供测试；Days/
// StaleHours 非正时回落默认（防御缺省，cmd 层已先校验）。
type Options struct {
	Now        time.Time // 「距今」判定基准
	Days       int       // 错误签名回看窗口（天），--days
	StaleHours float64   // 卡死阈值（小时），--stale-h
}

const (
	defaultDays     = 7
	defaultStaleH   = 1.0
	recoverWindowMs = 30 * 60 * 1000 // 错误→恢复判定窗：30 分钟（照抄探针）
	topSignatures   = 15             // 错误签名输出上限
	lastPartsPerSes = 4              // C2 后台标记扫描窗：末 4 条 part
	sigMsgMaxRunes  = 80             // 签名 message 截断（截断后再数字归一）
)

// StaleSession 一个卡死会话（C1/C2）。
type StaleSession struct {
	SessionID    string `json:"session_id"`
	ShortID      string `json:"short_id"` // 会话 id 末 8 字符（人读列）
	Title        string `json:"title"`
	Kind         string `json:"kind"`             // "C1" step-start 滞留 / "C2" 后台停滞
	LastActivity int64  `json:"last_activity_ms"` // 末 4 条 part 的最大时间（epoch 毫秒）
	// LastErrorSig/LastErrorOut 是该会话窗口内最近一次 error 轮的签名与
	// 结局（death/recovered）；无 error 轮则留空。
	LastErrorSig string `json:"last_error_signature,omitempty"`
	LastErrorOut string `json:"last_error_outcome,omitempty"`
}

// ErrorSignature 错误签名聚合（近 Days 窗口按次数取 top15）。
type ErrorSignature struct {
	Signature string `json:"signature"` // error_type + "|" + 归一化 message 前 80 字符
	Count     int    `json:"count"`
	Dead      int    `json:"dead_rounds"`      // 错误后 30 分钟内无 completed 轮
	Recovered int    `json:"recovered_rounds"` // 错误后 30 分钟内有 completed 轮
	LastSeen  int64  `json:"last_seen_ms"`     // 该签名最近一次 error 轮 started_at
}

// Report zb audit stuck 结果。--json 契约：stale_sessions/error_signatures/
// skipped_rows 三键恒在（空时为 []/0，不得省略）。
type Report struct {
	StaleSessions   []StaleSession   `json:"stale_sessions"`
	ErrorSignatures []ErrorSignature `json:"error_signatures"`
	SkippedRows     int              `json:"skipped_rows"`
	// CheckErrors 是缺表等检测项降级说明（人读与 JSON 同步给出；非空不改变
	// 退出码语义，退出码只由卡死命中与否决定）。
	CheckErrors []string `json:"check_errors,omitempty"`
	GeneratedAt int64    `json:"generated_at_ms"`
	Days        int      `json:"days"`
	StaleHours  float64  `json:"stale_hours"`
}

// Run 只读扫描 db 产出卡死报告。错误语义：
//   - 返回 error：核心卡死检测无法进行（part/session 表缺失、查询失败、
//     非 ZCode db）→ cmd 层打 ERROR 定 exit 1；
//   - nil error 且 CheckErrors 非空：个别检测项缺数据降级（model_usage
//     缺表），其余照常输出。
func Run(db *sql.DB, opts Options) (*Report, error) {
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Days <= 0 {
		opts.Days = defaultDays
	}
	if opts.StaleHours <= 0 {
		opts.StaleHours = defaultStaleH
	}
	nowMs := opts.Now.UnixMilli()
	staleMs := time.Duration(opts.StaleHours * float64(time.Hour)).Milliseconds() // 小时→毫秒
	rep := &Report{
		StaleSessions:   []StaleSession{},
		ErrorSignatures: []ErrorSignature{},
		GeneratedAt:     nowMs,
		Days:            opts.Days,
		StaleHours:      opts.StaleHours,
	}

	// 表存在性（PRAGMA table_info 对缺失表返回 0 列、不报错）。
	nPart, err := columnCount(db, "part")
	if err != nil {
		return nil, fmt.Errorf("读 part 表结构: %w", err)
	}
	nSession, err := columnCount(db, "session")
	if err != nil {
		return nil, fmt.Errorf("读 session 表结构: %w", err)
	}
	nModel, err := columnCount(db, "model_usage")
	if err != nil {
		return nil, fmt.Errorf("读 model_usage 表结构: %w", err)
	}
	if nPart == 0 || nSession == 0 {
		return nil, fmt.Errorf("ZCode db 缺 part/session 表（part=%d 列 session=%d 列），卡死检测无法进行：schema 变更或非 ZCode db", nPart, nSession)
	}

	titles, err := sessionTitles(db)
	if err != nil {
		return nil, err
	}

	// 末 4 条 part 扫描（每会话）：rn=1 是最新 part（C1 判定 + 距今锚点），
	// rn≤4 全部参与后台标记判定。lastActivity 取末 4 条内 max(created,updated)
	// ——流式 part 的 updated 更新但不改 created，活动新鲜度以两者较大者为准。
	// 外层不保证按 rn 升序返回，故显式带出 rn：rn==1 才是最新 part（C1），
	// rn≤4 全部参与后台标记判定（C2）。
	rows, err := db.Query(`SELECT session_id, rn, time_created, time_updated, data FROM (
		SELECT session_id, time_created, time_updated, data,
			ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY time_created DESC, id DESC) AS rn
		FROM part
	) WHERE rn <= ?`, lastPartsPerSes)
	if err != nil {
		return nil, fmt.Errorf("扫 part（会话末 %d 条）: %w", lastPartsPerSes, err)
	}
	defer rows.Close()
	type sessScan struct {
		newestType string // 最新 part（rn=1）的 data.type（JSON 破损时为空）
		hasMarker  bool   // 末 4 条内存在后台标记
		lastAct    int64
	}
	scans := map[string]*sessScan{}
	for rows.Next() {
		var sid string
		var rn int
		var tc, tu sql.NullInt64
		var data sql.NullString
		if err := rows.Scan(&sid, &rn, &tc, &tu, &data); err != nil {
			return nil, fmt.Errorf("读 part 行: %w", err)
		}
		s := scans[sid]
		if s == nil {
			s = &sessScan{}
			scans[sid] = s
		}
		if act := maxI64(tc.Int64, tu.Int64); act > s.lastAct {
			s.lastAct = act
		}
		if !data.Valid || data.String == "" {
			rep.SkippedRows++ // NULL/空 data 同破损行处置
			continue
		}
		var h partHead
		if json.Unmarshal([]byte(data.String), &h) != nil {
			rep.SkippedRows++ // fail-open：破损 JSON 跳过并计数
			continue
		}
		if h.Type == "" && h.Tool == "" {
			rep.SkippedRows++ // 缺 type/tool 的未知形态行：计数可见，fail-open 跳过
			continue
		}
		if rn == 1 {
			s.newestType = h.Type
		}
		if h.bgMarker() {
			s.hasMarker = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("part 读取: %w", err)
	}

	// 窗口内 model_usage error/completed 行（签名 + 死亡/恢复 + 会话联动）。
	type errRow struct {
		sig       string
		startedAt int64
		recovered bool
	}
	errBySess := map[string]errRow{} // 每会话保留最近一次 error 轮
	if nModel == 0 {
		rep.CheckErrors = append(rep.CheckErrors, "model_usage 表缺失，错误签名/死亡恢复检测跳过")
	} else {
		winStartMs := opts.Now.AddDate(0, 0, -opts.Days).UnixMilli()
		compBySess, err := completedEnds(db, winStartMs)
		if err != nil {
			return nil, err
		}
		erows, err := db.Query(`SELECT session_id, started_at, completed_at, error_type, error_message
			FROM model_usage WHERE status='error' AND started_at >= ?`, winStartMs)
		if err != nil {
			return nil, fmt.Errorf("读 model_usage error 行: %w", err)
		}
		defer erows.Close()
		agg := map[string]*ErrorSignature{}
		for erows.Next() {
			var sid string
			var started, completed sql.NullInt64
			var errType, errMsg sql.NullString
			if err := erows.Scan(&sid, &started, &completed, &errType, &errMsg); err != nil {
				return nil, fmt.Errorf("读 model_usage error 行值: %w", err)
			}
			if !started.Valid || started.Int64 == 0 {
				continue // 无起点时间的 error 行无法定位窗口/结局，跳过
			}
			row := errRow{
				sig:       errorSignature(nullStr(errType), nullStr(errMsg)),
				startedAt: started.Int64,
			}
			// 结局判定锚点：error 轮的 completed_at（缺则回退 started_at）；
			// 之后 30 分钟内同会话出现 completed 轮=恢复，否则=死亡。
			anchor := started.Int64
			if completed.Valid && completed.Int64 > 0 {
				anchor = completed.Int64
			}
			for _, c := range compBySess[sid] {
				if c >= anchor && c <= anchor+recoverWindowMs {
					row.recovered = true
					break
				}
			}
			if prev, ok := errBySess[sid]; !ok || row.startedAt >= prev.startedAt {
				errBySess[sid] = row
			}
			g := agg[row.sig]
			if g == nil {
				g = &ErrorSignature{Signature: row.sig}
				agg[row.sig] = g
			}
			g.Count++
			if row.recovered {
				g.Recovered++
			} else {
				g.Dead++
			}
			if row.startedAt > g.LastSeen {
				g.LastSeen = row.startedAt
			}
		}
		if err := erows.Err(); err != nil {
			return nil, fmt.Errorf("model_usage error 读取: %w", err)
		}
		for _, g := range agg {
			rep.ErrorSignatures = append(rep.ErrorSignatures, *g)
		}
		sort.Slice(rep.ErrorSignatures, func(i, j int) bool {
			a, b := rep.ErrorSignatures[i], rep.ErrorSignatures[j]
			if a.Count != b.Count {
				return a.Count > b.Count
			}
			if a.LastSeen != b.LastSeen {
				return a.LastSeen > b.LastSeen
			}
			return a.Signature < b.Signature
		})
		if len(rep.ErrorSignatures) > topSignatures {
			rep.ErrorSignatures = rep.ErrorSignatures[:topSignatures]
		}
	}

	for sid, s := range scans {
		stale := s.lastAct > 0 && nowMs-s.lastAct > staleMs
		if !stale {
			continue
		}
		kind := ""
		switch {
		case s.newestType == "step-start":
			kind = "C1" // C1 优先：末轮 step-start 滞留是更直接的卡死形态
		case s.hasMarker:
			kind = "C2"
		default:
			continue // 超阈但既非 step-start 滞留也无后台标记：不判卡死
		}
		ss := StaleSession{
			SessionID:    sid,
			ShortID:      shortID(sid),
			Title:        titles[sid],
			Kind:         kind,
			LastActivity: s.lastAct,
		}
		if e, ok := errBySess[sid]; ok {
			ss.LastErrorSig = e.sig
			if e.recovered {
				ss.LastErrorOut = "recovered"
			} else {
				ss.LastErrorOut = "death"
			}
		}
		rep.StaleSessions = append(rep.StaleSessions, ss)
	}
	sort.Slice(rep.StaleSessions, func(i, j int) bool {
		a, b := rep.StaleSessions[i], rep.StaleSessions[j]
		if a.LastActivity != b.LastActivity {
			return a.LastActivity < b.LastActivity // 末次活动最旧（最久未动）在前
		}
		return a.SessionID < b.SessionID
	})
	return rep, nil
}

// partHead part.data 自由 JSON 的窄提取（实测库为紧凑序列化，只取判定
// 所需的顶层 type/tool 与 state.input.run_in_background）。
type partHead struct {
	Type  string `json:"type"`
	Tool  string `json:"tool"`
	State *struct {
		Input struct {
			RunInBackground bool `json:"run_in_background"`
		} `json:"input"`
	} `json:"state"`
}

// bgMarker 后台标记：Bash 类 part 的 run_in_background==true，或
// TaskOutput 类 part（后台任务等待轮）。只看结构字段不看顶层 type：真实
// 库中 tool part 的 data.type 可能缺失/变体，只认 type=="tool" 会让后台
// 标记静默失明（tester 2026-12-18 H1）。
func (p *partHead) bgMarker() bool {
	if p.Tool == "TaskOutput" {
		return true
	}
	return p.Tool == "Bash" && p.State != nil && p.State.Input.RunInBackground
}

// completedEnds 窗口起点以来各会话的 completed 轮完成时刻（恢复判定源）。
// completed_at 为 NULL 的 completed 行无法排序参与判定，跳过。
func completedEnds(db *sql.DB, sinceMs int64) (map[string][]int64, error) {
	rows, err := db.Query(`SELECT session_id, completed_at FROM model_usage
		WHERE status='completed' AND completed_at >= ?`, sinceMs)
	if err != nil {
		return nil, fmt.Errorf("读 model_usage completed 行: %w", err)
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var sid string
		var c sql.NullInt64
		if err := rows.Scan(&sid, &c); err != nil {
			return nil, fmt.Errorf("读 model_usage completed 行值: %w", err)
		}
		if !c.Valid || c.Int64 == 0 {
			continue
		}
		out[sid] = append(out[sid], c.Int64)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("model_usage completed 读取: %w", err)
	}
	return out, nil
}

// sessionTitles 会话 id → 标题（title NULL → ""）。
func sessionTitles(db *sql.DB) (map[string]string, error) {
	rows, err := db.Query(`SELECT id, title FROM session`)
	if err != nil {
		return nil, fmt.Errorf("读 session: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id string
		var title sql.NullString
		if err := rows.Scan(&id, &title); err != nil {
			return nil, fmt.Errorf("读 session 行: %w", err)
		}
		out[id] = nullStr(title)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session 读取: %w", err)
	}
	return out, nil
}

// columnCount 表列数（0=表缺失）。表名来自内部常量白名单，无注入面。
func columnCount(db *sql.DB, table string) (int, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

// errorSignature 签名=error_type + "|" + message 前 80 字符数字归一为 N
// （先截断后归一：边界处的数字段按截后文本处理，照抄探针口径）。
func errorSignature(errType, errMsg string) string {
	r := []rune(errMsg)
	if len(r) > sigMsgMaxRunes {
		r = r[:sigMsgMaxRunes]
	}
	return errType + "|" + digitRunRe.ReplaceAllString(string(r), "N")
}

var digitRunRe = regexp.MustCompile(`[0-9]+`)

func nullStr(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

func maxI64(a, b int64) int64 {
	if a >= b {
		return a
	}
	return b
}

// shortID 会话短 id：末 8 字符（人读展示用，判定始终用全 id）。
func shortID(id string) string {
	r := []rune(id)
	if len(r) <= 8 {
		return id
	}
	return string(r[len(r)-8:])
}

// RenderHuman 人读输出（表格式：会话短 id/类型/距最近活动/标题/最近错误
// + 错误签名 top 列表）。JSON 模式下 cmd 层不调用本函数。
func RenderHuman(w io.Writer, r *Report, dbPath string) {
	fmt.Fprintf(w, "zb audit stuck — 会话卡死只读探针\n")
	fmt.Fprintf(w, "db: %s｜卡死阈值: %s｜错误窗口: 近 %d 天\n", dbPath, hoursLabel(r.StaleHours), r.Days)
	for _, e := range r.CheckErrors {
		fmt.Fprintf(w, "检测降级: %s\n", e)
	}
	if len(r.StaleSessions) == 0 {
		fmt.Fprintf(w, "\n无卡死会话。\n")
	} else {
		fmt.Fprintf(w, "\n卡死会话 %d 个（末次活动最旧在前）:\n", len(r.StaleSessions))
		now := time.UnixMilli(r.GeneratedAt)
		for _, s := range r.StaleSessions {
			fmt.Fprintf(w, "  %s  %s  距最近活动 %s（%s）  %s\n",
				s.ShortID, s.Kind, humanAge(s.LastActivity, now),
				time.UnixMilli(s.LastActivity).Format("01-02 15:04"), s.Title)
			if s.LastErrorSig != "" {
				fmt.Fprintf(w, "    └ 最近错误: %s（%s）\n", s.LastErrorSig, outcomeLabel(s.LastErrorOut))
			}
		}
	}
	if len(r.ErrorSignatures) > 0 {
		fmt.Fprintf(w, "\n错误签名 top%d（近 %d 天；错误后 30 分钟内同会话有 completed 轮=恢复，否则=死亡）:\n",
			len(r.ErrorSignatures), r.Days)
		for _, s := range r.ErrorSignatures {
			fmt.Fprintf(w, "  次数=%d  死亡=%d  恢复=%d  末次 %s  %s\n",
				s.Count, s.Dead, s.Recovered,
				time.UnixMilli(s.LastSeen).Format("01-02 15:04"), s.Signature)
		}
	}
	if r.SkippedRows > 0 {
		// 构成：缺 type/tool 的未知行、run_in_background 非 bool 导致整行解析失败、
		// 以及破损 JSON 行（tester 2027-01-02 P3-4：旧文案只写破损 JSON）。
		fmt.Fprintf(w, "\n跳过无法识别/破损行: %d\n", r.SkippedRows)
	}
}

func hoursLabel(h float64) string {
	return strconv.FormatFloat(h, 'f', -1, 64) + "h"
}

func outcomeLabel(out string) string {
	switch out {
	case "death":
		return "死亡"
	case "recovered":
		return "恢复"
	default:
		return out
	}
}

// humanAge 距今时长的紧凑人读形态（2h15m / 3d4h / 40s）。
func humanAge(ms int64, now time.Time) string {
	d := now.Sub(time.UnixMilli(ms))
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours()/24), int(d.Hours())%24)
	}
}
