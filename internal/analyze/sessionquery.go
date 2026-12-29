// sessionquery.go 提供 HTTP API 的 ZCode 库只读直查（T1b 契约 v2）：
// 单日会话列表（/api/sessions）、会话异常详情（/api/sessions/{id}/anomalies）
// 与全库 token 总额（/api/ops/summary）。全部复用 analyze 包既有口径
// （mode=ro + busy_timeout、schema fail-closed、幻影判别、水位重算），
// 绝不写库；不落 zkb 数据层——直读覆盖 analyze 尚未跑过的最新会话。
package analyze

import (
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// DaySession 是单日会话列表元素（/api/sessions 数据源）。token 分项均为
// 真实口径（幻影行剔除，与 usage_snapshot/SessionBrief 同源）；Requests
// 为事件口径（含幻影行）；Anomalies 中 tool_errors 取 tool_usage 主源
// （日列表不扫 part LIKE 全表——性能优先，详情端点才是双源全量）。
type DaySession struct {
	SessionID  string
	Title      string
	AgentKind  string
	Model      string
	Directory  string // 会话工作目录（session.directory；旧库缺列时空串 fail-open）
	In         int64
	Out        int64
	CacheRead  int64
	CacheWrite int64
	Reasoning  int64
	Peak       int64 // MAX(input_tokens)（真实口径）
	NonCache   int64 // SUM(input−cache_read)（真实口径）
	StartedAt  int64 // 窗口内首条请求 started_at（epoch ms；v15 first_ts 数据源，无行 0）
	Requests   int
	Anomalies  []Anomaly
}

// OverflowRow 是会话内单条超水位请求（input>300K；含幻影行——计费与
// 展示上真实发生，Phantom 标注供前端区分）。
type OverflowRow struct {
	Time      int64 // epoch 毫秒
	Model     string
	Input     int64
	CacheRead int64
	NonCache  int64
	Phantom   bool
}

// ErrorCount 是错误分类计数（详情页 error_summary）。
type ErrorCount struct {
	Category string
	Count    int
}

// SessionDetailData 是会话异常详情（token 水位卡 + 超水位逐请求 + 双源
// 错误明细）。水位字段为全会话真实口径（幻影行剔除）；Requests/Turns
// 为事件口径；Errors 双源（tool_usage 主源 + part 补充，同事件去重）。
type SessionDetailData struct {
	SessionID     string
	Title         string
	AgentKind     string
	Model         string
	PeakInput     int64
	PeakTime      int64 // epoch 毫秒；无真实请求 0
	Over300K      int
	Over900K      int
	NonCacheTotal int64
	SumIn         int64
	SumOut        int64
	SumCacheRead  int64
	SumCacheWrite int64
	SumReasoning  int64
	Requests      int
	Turns         int
	Overflow      []OverflowRow
	Errors        []ToolError
	ErrorSummary  []ErrorCount
}

// LibraryTotalsData 是全库全时段 token 总额（/api/ops/summary total）。
// 原始 SUM 口径（含幻影行）：这是计费口径的真实消耗；幻影剔除仅用于
// 水位/超限展示，不计入此处（避免总消耗被人为调低）。
type LibraryTotalsData struct {
	In         int64
	Out        int64
	CacheRead  int64
	CacheWrite int64
	Reasoning  int64
}

// maxOverflowRows 是 overflow_requests 输出上限（防超大列表拖垮弹层）。
const maxOverflowRows = 200

// schemaWindowErr 识别 WAL 并发读偶发的 schema 窗口错（"no such column/
// table"，export_report.py 实证）——此类错误关连接重开即恢复。
func schemaWindowErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "no such table")
}

// retryZCode 打开 ZCode 库执行 fn，完毕即关（不缓存连接——API 进程与
// ZCode 桌面并发读写同一 WAL 库，长连接跨 checkpoint 窗口风险更大）。
// schema 窗口错关闭重连重试 ≤6 次；其余错误立即返回。
func retryZCode(path string, fn func(*sql.DB) error) error {
	if path == "" {
		return fmt.Errorf("ZCode db 路径未配置")
	}
	const attempts = 6
	var lastErr error
	for i := 0; i < attempts; i++ {
		db, err := sql.Open("sqlite", RoDSN(path))
		if err != nil {
			return fmt.Errorf("打开 ZCode db %s: %w", path, err)
		}
		err = fn(db)
		db.Close()
		if err == nil {
			return nil
		}
		lastErr = err
		if !schemaWindowErr(err) {
			return err
		}
	}
	return fmt.Errorf("ZCode db %s schema 窗口重试 %d 次仍失败: %w", path, attempts, lastErr)
}

// DaySessions 返回某日（本地时区 [date, date+1d)）会话列表，按真实口径
// tokens 降序、并列 session_id 升序（确定性）。date 须为 YYYY-MM-DD。
func DaySessions(dbPath, date string) ([]DaySession, error) {
	day, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return nil, fmt.Errorf("date 须为 YYYY-MM-DD: %w", err)
	}
	until := day.AddDate(0, 0, 1)
	var out []DaySession
	err = retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		rows, err := loadUsageIn(db, &day, &until, "")
		if err != nil {
			return err
		}
		// 日列表错误计数只走 tool_usage 主源（行数少有索引可用；
		// part LIKE 是全表扫 0.7s 级，不进列表交互路径）。
		errParts, _, err := toolUsageErrorsIn(db, &day, &until, "")
		if err != nil {
			return err
		}
		sentinels, err := loadSentinels(db, &day)
		if err != nil {
			return err
		}
		phantoms := detectPhantoms(rows, sentinels)
		retries := retryCounts(rows)
		meta := loadSessionMeta(db, sessionIDs(rows))
		dirs := loadSessionDirectories(db, sessionIDs(rows))
		stats := computeSessionStats(rows, phantoms, retries, errParts)
		out = assembleDaySessions(stats, meta, dirs)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// daySpec 是 DaySessionsBulk 的单日窗口解析结果（start/end 为本地时区
// 日界 [start, end)，与 DaySessions 的 [date, date+1d) 同源；行/错误按
// 毫秒区间归属，与 SQL started_at >= since AND started_at < until 逐字对齐）。
type daySpec struct {
	date       string
	start, end time.Time
}

// daySpecIndexOf 返回 ts（epoch ms）所属请求日在 specs（按日期升序）中的
// 下标；不在任何请求日 [start,end) 区间内返回 -1。
func daySpecIndexOf(specs []daySpec, ts int64) int {
	i := sort.Search(len(specs), func(j int) bool { return specs[j].start.UnixMilli() > ts })
	i--
	if i >= 0 && ts < specs[i].end.UnixMilli() {
		return i
	}
	return -1
}

// DaySessionsBulk 批量按日返回会话列表，结果与逐日 DaySessions 等价：
// 单连接、单次全量加载后在内存按本地日期分桶计算（避免逐日开关库 + 每日
// 重跑全表哨兵扫描/窗口扫描）。dates 为空直接返回空 map（不打开库）；
// 非法日期报错；重复日期只算一次；返回 map 覆盖每个请求日期（含无数据日，
// 值为非 nil 空切片，与 DaySessions 一致）。
func DaySessionsBulk(dbPath string, dates []string) (map[string][]DaySession, error) {
	out := map[string][]DaySession{}
	if len(dates) == 0 {
		return out, nil
	}
	seen := make(map[string]bool, len(dates))
	specs := make([]daySpec, 0, len(dates))
	for _, date := range dates {
		if seen[date] {
			continue
		}
		day, err := time.ParseInLocation("2006-01-02", date, time.Local)
		if err != nil {
			return nil, fmt.Errorf("date 须为 YYYY-MM-DD: %w", err)
		}
		seen[date] = true
		specs = append(specs, daySpec{date: date, start: day, end: day.AddDate(0, 0, 1)})
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].date < specs[j].date })

	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		// 全量一次拉取：tool_usage 错误行的 healed 判定本身跨全表、与窗口
		// 无关（逐行结果与原逐日窗口查询一致），下方按请求日 [start,end)
		// 毫秒区间归日。
		rows, err := loadUsageIn(db, nil, nil, "")
		if err != nil {
			return err
		}
		errs, _, err := toolUsageErrorsIn(db, nil, nil, "")
		if err != nil {
			return err
		}
		ids := sessionIDs(rows)
		meta := loadSessionMeta(db, ids)
		dirs := loadSessionDirectories(db, ids)

		// bySess 保留每会话全量行（含非请求日期行——跨午夜哨兵来源），按
		// (StartedAt, AttemptIndex, ID) 升序：等价 loadSentinels 的
		// MAX(started_at) + 并列取 (attempt_index,id) 尾语义。
		bySess := map[string][]usageRow{}
		rowsByDate := map[string][]usageRow{}
		for _, r := range rows {
			bySess[r.SessionID] = append(bySess[r.SessionID], r)
			if i := daySpecIndexOf(specs, r.StartedAt); i >= 0 {
				d := specs[i].date
				rowsByDate[d] = append(rowsByDate[d], r)
			}
		}
		for sid, seq := range bySess {
			sort.Slice(seq, func(i, j int) bool {
				if seq[i].StartedAt != seq[j].StartedAt {
					return seq[i].StartedAt < seq[j].StartedAt
				}
				if seq[i].AttemptIndex != seq[j].AttemptIndex {
					return seq[i].AttemptIndex < seq[j].AttemptIndex
				}
				return seq[i].ID < seq[j].ID
			})
			bySess[sid] = seq
		}
		errsByDate := map[string][]ToolError{}
		for _, e := range errs {
			if i := daySpecIndexOf(specs, e.Time); i >= 0 {
				d := specs[i].date
				errsByDate[d] = append(errsByDate[d], e)
			}
		}

		res := make(map[string][]DaySession, len(specs))
		for _, spec := range specs {
			dayRows := rowsByDate[spec.date]
			// meta/dirs 与逐日 DaySessions 等价：原实现只查当日 usage 行的
			// sessionIDs，仅错误无 usage 行的会话当日 title/directory 为空；
			// 全量一次加载后按当日 sid 收窄（同 id 的会话表行内容与超集
			// IN 查询结果一致）。
			dayIDs := sessionIDs(dayRows)
			dayMeta := make(map[string]sessionMeta, len(dayIDs))
			dayDirs := make(map[string]string, len(dayIDs))
			for _, sid := range dayIDs {
				if m, ok := meta[sid]; ok {
					dayMeta[sid] = m
				}
				if d, ok := dirs[sid]; ok {
					dayDirs[sid] = d
				}
			}
			dayStart := spec.start.UnixMilli()
			sentinels := map[string]usageRow{}
			checked := map[string]bool{}
			for _, r := range dayRows {
				if checked[r.SessionID] {
					continue
				}
				checked[r.SessionID] = true
				seq := bySess[r.SessionID]
				// 首个 StartedAt >= dayStart 的前一行 = 窗口起点前
				// (StartedAt, AttemptIndex, ID) 最大行（StartedAt 严格 < dayStart）。
				idx := sort.Search(len(seq), func(i int) bool { return seq[i].StartedAt >= dayStart })
				if idx > 0 {
					sentinels[r.SessionID] = seq[idx-1]
				}
			}
			phantoms := detectPhantoms(dayRows, sentinels)
			retries := retryCounts(dayRows)
			stats := computeSessionStats(dayRows, phantoms, retries, errsByDate[spec.date])
			res[spec.date] = assembleDaySessions(stats, dayMeta, dayDirs)
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// assembleDaySessions 把窗口级会话体检转为列表元素（复用 anomaliesFor
// 保证与 session_cache 异常口径一致）。
func assembleDaySessions(stats map[string]*sessionStat, meta map[string]sessionMeta, dirs map[string]string) []DaySession {
	out := make([]DaySession, 0, len(stats))
	for sid, st := range stats {
		out = append(out, DaySession{
			SessionID: sid, Title: meta[sid].Title,
			AgentKind: sessionKind(sid), Model: st.dominantModel(),
			Directory: dirs[sid],
			In:        st.inTotal, Out: st.outTotal, CacheRead: st.cacheReadTotal,
			CacheWrite: st.cacheWriteTotal, Reasoning: st.reasoningTotal,
			Peak:      st.peakInput,
			NonCache:  st.nonCacheTotal,
			StartedAt: st.firstTime, // v15 first_ts：窗口内首条请求时刻
			Requests:  st.requests, Anomalies: anomaliesFor(st),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].In+out[i].Out != out[j].In+out[j].Out {
			return out[i].In+out[i].Out > out[j].In+out[j].Out // tokens 降序
		}
		return out[i].SessionID < out[j].SessionID // 稳定 tie-break
	})
	return out
}

// sessionKind 由会话 id 前缀判主/子（usage_snapshot 写入口径同款）。
func sessionKind(sessionID string) string {
	if isSubagent(sessionID) {
		return KindSubagent
	}
	return KindMain
}

// SessionDetail 返回会话异常详情。会话在 model_usage/part/tool_usage/
// session 四处均无痕迹时返回 (nil, nil)——调用方据此回 404。
func SessionDetail(dbPath, sessionID string) (*SessionDetailData, error) {
	var det *SessionDetailData
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		rows, err := loadUsageIn(db, nil, nil, sessionID) // 全时段该会话行
		if err != nil {
			return err
		}
		errs, err := loadToolErrorsIn(db, nil, nil, sessionID) // 双源（用户主动点开，容忍 part 扫描）
		if err != nil {
			return err
		}
		meta := loadSessionMeta(db, []string{sessionID})
		title, known := meta[sessionID]
		if len(rows) == 0 && len(errs) == 0 && !known {
			det = nil
			return nil
		}
		// 幻影判别按该会话全量序列（知识库口径：禁窗口预筛）。
		// 全时段查询无窗口起点即无哨兵（detectPhantoms 契约：nil 合法）。
		phantoms := detectPhantoms(rows, nil)
		stats := computeSessionStats(rows, phantoms, nil, errs)
		st := stats[sessionID]
		if st == nil { // 仅 session 表有记录的死会话：零值卡
			st = &sessionStat{id: sessionID, sub: isSubagent(sessionID)}
		}
		det = &SessionDetailData{
			SessionID: sessionID, Title: title.Title,
			AgentKind: sessionKind(sessionID), Model: st.dominantModel(),
			PeakInput: st.peakInput, PeakTime: st.peakTime,
			Over300K: st.over300k, Over900K: st.over900k,
			NonCacheTotal: st.nonCacheTotal,
			SumIn:         st.inTotal, SumOut: st.outTotal,
			SumCacheRead: st.cacheReadTotal, SumCacheWrite: st.cacheWriteTotal,
			SumReasoning: st.reasoningTotal,
			Requests:     st.requests, Turns: len(st.turnsSeen),
			Overflow:     overflowRows(rows, phantoms),
			Errors:       errs,
			ErrorSummary: errorSummary(errs),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return det, nil
}

// ErrorCategoryCount 是全库错误分类聚合行（/api/errors/summary 数据源）。
type ErrorCategoryCount struct {
	Category string
	Count    int
	LastSeen int64 // 该类最近一次错误 epoch 毫秒
}

// ErrorsSummary 全库 tool_usage 主源错误按十类聚合，count 降序、并列类名
// 升序（确定性）。只读 tool_usage 结构化列——part LIKE 全表扫不进此路径
// （与日列表口径一致，会话详情端点才是双源全量）。
func ErrorsSummary(dbPath string) ([]ErrorCategoryCount, error) {
	var out []ErrorCategoryCount
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		rows, err := db.Query(`SELECT error_message, started_at FROM tool_usage WHERE status='error'` + cancelExcludePredicate)
		if err != nil {
			return fmt.Errorf("读 tool_usage: %w", err)
		}
		defer rows.Close()
		type catAgg struct {
			count    int
			lastSeen int64
		}
		byCat := map[string]*catAgg{}
		for rows.Next() {
			var errMsg sql.NullString
			var ts int64
			if err := rows.Scan(&errMsg, &ts); err != nil {
				return fmt.Errorf("读 tool_usage 行: %w", err)
			}
			cat := categorizeError(normalizeErrorText(errMsg.String))
			a := byCat[cat]
			if a == nil {
				a = &catAgg{}
				byCat[cat] = a
			}
			a.count++
			if ts > a.lastSeen {
				a.lastSeen = ts
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("读 tool_usage 读取: %w", err)
		}
		out = make([]ErrorCategoryCount, 0, len(byCat))
		for cat, a := range byCat {
			out = append(out, ErrorCategoryCount{Category: cat, Count: a.count, LastSeen: a.lastSeen})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Count != out[j].Count {
				return out[i].Count > out[j].Count
			}
			return out[i].Category < out[j].Category
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ErrorTrendDay 是 /api/errors/trend 的按日趋势行。窗口全日历填充，
// 无活动日各计数为 0、两率为 0。
type ErrorTrendDay struct {
	Date      string  `json:"date"`       // 本地时区 YYYY-MM-DD（dateOf 同源）
	Errors    int     `json:"errors"`     // tool_usage 主源 status='error' 行数
	Healed    int     `json:"healed"`     // 其中同 (session,tool) 在 (t,t+300000] 有 completed 的行数
	Requests  int     `json:"requests"`   // model_usage 行数（/api/sessions requests 同口径）
	ErrorRate float64 `json:"error_rate"` // errors/requests（requests=0 时 0）
	HealRate  float64 `json:"heal_rate"`  // healed/errors（errors=0 时 0）
}

// trendErrRow 是趋势窗口内错误行的最小投影（healed 内存匹配用）。
type trendErrRow struct {
	session, tool string
	ts            int64
}

// ErrorsTrend 返回最近 days 个自然日（本地时区、含今天）的按日错误趋势；
// days=0 表示全部——从 tool_usage/model_usage 最早数据日起全日历填充到今天。
// 不变量：requests 与 DaySessions 同源同口径（model_usage 窗口全行计数，
// 含 attempt_index>0 重试行与非 completed 状态）；日界=Go 侧 dateOf 本地
// 时区分桶，禁 SQL date()（UTC 偏差）；healed 复用逐行 EXISTS 的
// (t,t+healedWindowMs] 左开右闭语义，但窗口内错误行可达数千，逐行 EXISTS
// 在此路径不可接受——两条 SQL（错误全集+completed 限错误会话子集）拉内存
// 按 (session,tool) 排序二分匹配，语义等价。
func ErrorsTrend(dbPath string, days int) ([]ErrorTrendDay, error) {
	if days < 0 {
		return nil, fmt.Errorf("days 须非负: %d", days)
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	var out []ErrorTrendDay
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		startDay := today.AddDate(0, 0, -(days - 1))
		if days == 0 { // 全部模式：两表最早数据日（缺一取另一，双空=空日历）
			var minTool, minModel sql.NullInt64
			if err := db.QueryRow(`SELECT MIN(started_at) FROM tool_usage`).Scan(&minTool); err != nil {
				return fmt.Errorf("查 tool_usage 最早数据日: %w", err)
			}
			if err := db.QueryRow(`SELECT MIN(started_at) FROM model_usage`).Scan(&minModel); err != nil {
				return fmt.Errorf("查 model_usage 最早数据日: %w", err)
			}
			first := int64(-1)
			for _, v := range [...]sql.NullInt64{minTool, minModel} {
				if v.Valid && (first < 0 || v.Int64 < first) {
					first = v.Int64
				}
			}
			if first < 0 {
				out = []ErrorTrendDay{}
				return nil // 空库：无数据日，空日历（空态是正常态）
			}
			f := time.UnixMilli(first)
			startDay = time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, time.Local)
		}
		winStart, winEnd := startDay.UnixMilli(), today.AddDate(0, 0, 1).UnixMilli()
		// 全日历骨架先行（无活动日保持 0 值），再按本地日累加。
		var list []*ErrorTrendDay
		byDate := map[string]*ErrorTrendDay{}
		for d := startDay; !d.After(today); d = d.AddDate(0, 0, 1) {
			day := &ErrorTrendDay{Date: dateOfStr(d)}
			byDate[day.Date] = day
			list = append(list, day)
		}
		errs, err := trendErrorRows(db, winStart, winEnd)
		if err != nil {
			return err
		}
		doneBy, err := trendCompletedBy(db, winStart, winEnd)
		if err != nil {
			return err
		}
		for _, e := range errs {
			day := byDate[dateOf(e.ts)]
			if day == nil {
				continue // 理论不可达：错误行已限窗口内，dateOf 必落日历
			}
			day.Errors++
			arr := doneBy[e.session+"\x00"+e.tool]
			i := sort.Search(len(arr), func(j int) bool { return arr[j] > e.ts })
			if i < len(arr) && arr[i] <= e.ts+healedWindowMs {
				day.Healed++ // (t,t+300000] 左开右闭：同刻不算、恰 +300000 算
			}
		}
		mrows, err := db.Query(`SELECT started_at FROM model_usage
			WHERE started_at >= ? AND started_at < ?`, winStart, winEnd)
		if err != nil {
			return fmt.Errorf("读 model_usage: %w", err)
		}
		defer mrows.Close()
		for mrows.Next() {
			var ts int64
			if err := mrows.Scan(&ts); err != nil {
				return fmt.Errorf("读 model_usage 行: %w", err)
			}
			if day := byDate[dateOf(ts)]; day != nil {
				day.Requests++
			}
		}
		if err := mrows.Err(); err != nil {
			return fmt.Errorf("读 model_usage 读取: %w", err)
		}
		out = make([]ErrorTrendDay, len(list))
		for i, d := range list {
			if d.Requests > 0 {
				d.ErrorRate = float64(d.Errors) / float64(d.Requests)
			}
			if d.Errors > 0 {
				d.HealRate = float64(d.Healed) / float64(d.Errors)
			}
			out[i] = *d
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// trendErrorRows 拉趋势窗口内 tool_usage 主源错误行（全窗口，分桶在调用方）。
// 取消类剔除与 ErrorsSummary 同一谓词（错误统计链口径一致，T2）。
func trendErrorRows(db *sql.DB, winStart, winEnd int64) ([]trendErrRow, error) {
	rows, err := db.Query(`SELECT session_id, tool_name, started_at FROM tool_usage
		WHERE status='error' AND started_at >= ? AND started_at < ?`+cancelExcludePredicate, winStart, winEnd)
	if err != nil {
		return nil, fmt.Errorf("读 tool_usage: %w", err)
	}
	defer rows.Close()
	var out []trendErrRow
	for rows.Next() {
		var e trendErrRow
		if err := rows.Scan(&e.session, &e.tool, &e.ts); err != nil {
			return nil, fmt.Errorf("读 tool_usage 行: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读 tool_usage 读取: %w", err)
	}
	return out, nil
}

// trendCompletedBy 拉错误会话子集的 completed 行，按 (session,tool) 分组
// 时间升序。子查询在 SQL 内完成（无参数上限问题）；上界较趋势窗口放宽
// healedWindowMs——日末错误的完成行可落在窗口外（healed 随错误行归属其
// 本地日），下界无需放宽（completed > 错误 ts >= 窗口下界）。
func trendCompletedBy(db *sql.DB, winStart, winEnd int64) (map[string][]int64, error) {
	rows, err := db.Query(`SELECT session_id, tool_name, started_at FROM tool_usage
		WHERE status='completed' AND started_at >= ? AND started_at < ?
		AND session_id IN (SELECT DISTINCT session_id FROM tool_usage
			WHERE status='error' AND started_at >= ? AND started_at < ?`+cancelExcludePredicate+`)`,
		winStart, winEnd+healedWindowMs, winStart, winEnd)
	if err != nil {
		return nil, fmt.Errorf("读 tool_usage 对照集: %w", err)
	}
	defer rows.Close()
	byPair := map[string][]int64{}
	for rows.Next() {
		var sid, tool string
		var ts int64
		if err := rows.Scan(&sid, &tool, &ts); err != nil {
			return nil, fmt.Errorf("读 tool_usage 对照行: %w", err)
		}
		byPair[sid+"\x00"+tool] = append(byPair[sid+"\x00"+tool], ts)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读 tool_usage 对照读取: %w", err)
	}
	for k := range byPair {
		slices.Sort(byPair[k]) // 二分前置条件：组内升序
	}
	return byPair, nil
}

// overflowRows 挑出 input>300K 的请求行（含幻影行，Phantom 标注），
// 时间倒序、上限 200（防超大列表）。non_cache 负值钳零（防御性口径）。
func overflowRows(rows []usageRow, phantoms map[string]phantomInfo) []OverflowRow {
	sorted := make([]usageRow, len(rows))
	copy(sorted, rows)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartedAt != sorted[j].StartedAt {
			return sorted[i].StartedAt > sorted[j].StartedAt // 时间倒序
		}
		return sorted[i].ID > sorted[j].ID
	})
	out := []OverflowRow{}
	for _, r := range sorted {
		if r.InputTokens <= ctxOverDisciplineInput {
			continue
		}
		if len(out) >= maxOverflowRows {
			break
		}
		nonCache := r.InputTokens - r.CacheReadTokens
		if nonCache < 0 {
			nonCache = 0
		}
		_, ph := phantoms[r.ID]
		out = append(out, OverflowRow{
			Time: r.StartedAt, Model: r.ModelID,
			Input: r.InputTokens, CacheRead: r.CacheReadTokens,
			NonCache: nonCache, Phantom: ph,
		})
	}
	return out
}

// errorSummary 按 category 计数，count 降序、并列 category 升序（确定性）。
func errorSummary(errs []ToolError) []ErrorCount {
	cnt := map[string]int{}
	for _, e := range errs {
		cnt[e.Category]++
	}
	out := make([]ErrorCount, 0, len(cnt))
	for c, n := range cnt {
		out = append(out, ErrorCount{Category: c, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Category < out[j].Category
	})
	return out
}

// LibraryTotals 全库全时段 token 总额（原始 SUM，含幻影行=计费口径；
// 空表 SUM 返回 NULL 由 NullInt64 承接为 0）。
func LibraryTotals(dbPath string) (LibraryTotalsData, error) {
	var t LibraryTotalsData
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		var in, out, cr, cw, rn sql.NullInt64
		if err := db.QueryRow(`SELECT SUM(input_tokens), SUM(output_tokens),
			SUM(cache_read_input_tokens), SUM(cache_creation_input_tokens),
			SUM(reasoning_tokens) FROM model_usage`).
			Scan(&in, &out, &cr, &cw, &rn); err != nil {
			return fmt.Errorf("聚合 model_usage 全库: %w", err)
		}
		t = LibraryTotalsData{
			In: in.Int64, Out: out.Int64, CacheRead: cr.Int64,
			CacheWrite: cw.Int64, Reasoning: rn.Int64}
		return nil
	})
	if err != nil {
		return LibraryTotalsData{}, err
	}
	return t, nil
}

// ---- ops（T4 定时整理任务）只读查询 ----

// OpsTokens 是 ops-export 会话行的 token 分项（真实口径：幻影行剔除，
// input 含 cache_read 不双计；peak=MAX(input) 水位）。
type OpsTokens struct {
	In        int64 `json:"in"`
	Out       int64 `json:"out"`
	CacheRead int64 `json:"cache_read"`
	NonCache  int64 `json:"non_cache"` // SUM(input−cache_read)，真实增量
	Peak      int64 `json:"peak"`
}

// OpsError 是 ops-export 会话行的错误明细（十类分类，时间 epoch 毫秒）。
type OpsError struct {
	Time     int64  `json:"time"`
	Tool     string `json:"tool"`
	Category string `json:"category"`
	Message  string `json:"message"`
}

// OpsSessionRow 是增量导出的会话行（headless agent 的 input.json 契约）。
type OpsSessionRow struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	AgentKind string     `json:"agent_kind"`
	Model     string     `json:"model"`
	Directory string     `json:"directory"`
	Requests  int        `json:"requests"`
	Turns     int        `json:"turns"`
	Tokens    OpsTokens  `json:"tokens"`
	Errors    []OpsError `json:"errors"`
}

// OpsDayRow 是增量导出的每日汇总（真实口径）。
type OpsDayRow struct {
	Date     string `json:"date"`
	Sessions int    `json:"sessions"`
	In       int64  `json:"in"`
	Out      int64  `json:"out"`
}

// SessionsSince 导出 [since, until) 窗口内的会话增量（时刻粒度，非日界；实现 >= since AND < until）：
// 复用 DaySessions 同款口径（loadUsageIn 双源错误、幻影判别、水位重算），
// 勿在 ops 侧复制 SQL。days[] 由同一批 rows 在 Go 侧聚合（保证与会话
// 行自洽：同口径剔除幻影）。Sessions 按真实口径 tokens 降序。
func SessionsSince(dbPath string, since, until time.Time) (sessions []OpsSessionRow, days []OpsDayRow, err error) {
	if !since.Before(until) {
		return nil, nil, fmt.Errorf("SessionsSince 窗口非法 since=%s until=%s", since, until)
	}
	err = retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		rows, err := loadUsageIn(db, &since, &until, "")
		if err != nil {
			return err
		}
		// 导出是低频离线路径（每日一次），容忍 part LIKE 双源全扫。
		errs, err := loadToolErrorsIn(db, &since, &until, "")
		if err != nil {
			return err
		}
		sentinels, err := loadSentinels(db, &since)
		if err != nil {
			return err
		}
		phantoms := detectPhantoms(rows, sentinels)
		retries := retryCounts(rows)
		meta := loadSessionMeta(db, sessionIDs(rows))
		dirs := loadSessionDirectories(db, sessionIDs(rows))
		stats := computeSessionStats(rows, phantoms, retries, errs)

		errBySess := map[string][]OpsError{}
		for _, e := range errs {
			errBySess[e.SessionID] = append(errBySess[e.SessionID], OpsError{
				Time: e.Time, Tool: e.Tool, Category: e.Category, Message: e.Message})
		}
		out := make([]OpsSessionRow, 0, len(stats))
		for sid, st := range stats {
			srow := OpsSessionRow{
				ID: sid, Title: meta[sid].Title, Directory: dirs[sid],
				AgentKind: sessionKind(sid), Model: st.dominantModel(),
				Requests: st.requests, Turns: len(st.turnsSeen),
				Tokens: OpsTokens{In: st.inTotal, Out: st.outTotal,
					CacheRead: st.cacheReadTotal, NonCache: st.nonCacheTotal,
					Peak: st.peakInput},
			}
			for _, e := range errBySess[sid] {
				srow.Errors = append(srow.Errors, e)
			}
			out = append(out, srow)
		}
		sort.Slice(out, func(i, j int) bool {
			ti, tj := out[i].Tokens.In+out[i].Tokens.Out, out[j].Tokens.In+out[j].Tokens.Out
			if ti != tj {
				return ti > tj // 真实口径 tokens 降序
			}
			return out[i].ID < out[j].ID
		})
		sessions = out

		// days[]：同批 rows 按本地日聚合（幻影行剔除，与会话行同口径）。
		type dayAgg struct {
			in, out  int64
			sessions map[string]bool
		}
		agg := map[string]*dayAgg{}
		for _, r := range rows {
			if _, ph := phantoms[r.ID]; ph {
				continue
			}
			d := dateOf(r.StartedAt)
			a := agg[d]
			if a == nil {
				a = &dayAgg{sessions: map[string]bool{}}
				agg[d] = a
			}
			a.in += r.InputTokens
			a.out += r.OutputTokens
			a.sessions[r.SessionID] = true
		}
		days = make([]OpsDayRow, 0, len(agg))
		for d, a := range agg {
			days = append(days, OpsDayRow{Date: d, Sessions: len(a.sessions), In: a.in, Out: a.out})
		}
		sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return sessions, days, nil
}

// loadSessionDirectories 批量读会话 directory（ops 消耗回填按 directory
// 识别 workdir 会话）。directory 列不在 schemaRequired 白名单（旧库可缺），
// 缺列时返回全空 map（fail-open：导出 directory 为空串，聚合端单独报错）。
func loadSessionDirectories(db *sql.DB, ids []string) map[string]string {
	out := map[string]string{}
	if len(ids) == 0 {
		return out
	}
	// PRAGMA 探测列存在（表名来自内部白名单）。
	rows, err := db.Query("PRAGMA table_info(session)")
	if err != nil {
		return out
	}
	hasDir := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk) == nil && name == "directory" {
			hasDir = true
		}
	}
	_ = rows.Close()
	if !hasDir {
		return out
	}
	const batch = 500
	for start := 0; start < len(ids); start += batch {
		end := start + batch
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := "SELECT id, directory FROM session WHERE id IN (?" +
			strings.Repeat(",?", len(chunk)-1) + ")"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		qrows, err := db.Query(q, args...)
		if err != nil {
			continue // directory 缺失不致命（fail-open 降级为空）
		}
		for qrows.Next() {
			var id string
			var dir sql.NullString
			if qrows.Scan(&id, &dir) == nil {
				out[id] = dir.String
			}
		}
		_ = qrows.Close()
	}
	return out
}

// LibraryStatsData 是全库规模概览（/api/ops/stats scope=all 单行数据源）。
type LibraryStatsData struct {
	Sessions int64 // distinct session_id
	Requests int64 // model_usage 行数（事件口径）
	Errors   int64 // tool_usage status='error' 计数
	Over300K int64 // input_tokens>300K 行数（计费口径含幻影）
}

// LibraryStats 全库规模聚合（三条 COUNT 单查，无正文拉取）。
func LibraryStats(dbPath string) (LibraryStatsData, error) {
	var s LibraryStatsData
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		if err := db.QueryRow(`SELECT COUNT(DISTINCT session_id), COUNT(*),
			SUM(CASE WHEN input_tokens > ? THEN 1 ELSE 0 END) FROM model_usage`,
			ctxOverDisciplineInput).Scan(&s.Sessions, &s.Requests, &s.Over300K); err != nil {
			return fmt.Errorf("聚合 model_usage 规模: %w", err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM tool_usage WHERE status = 'error'` + cancelExcludePredicate).
			Scan(&s.Errors); err != nil {
			return fmt.Errorf("聚合 tool_usage 错误: %w", err)
		}
		return nil
	})
	if err != nil {
		return LibraryStatsData{}, err
	}
	return s, nil
}
