// latency_query.go 是 LatencyStore 的 M2 查询面（计划 2026-11-02
// 耗时明细库 M2）：单会话明细全行（供 httpapi 双源拼合与单轮下钻）+
// 跨会话/跨工具聚合（perf 端点）。全部参数化查询，表名仅用本包常量
// （latWatermarkTables 同源白名单），无外部输入拼接面。可空列扫描沿用
// M1 指针语义（NULL→nil），聚合 SUM 全 NULL→0（无观测即零，聚合对比
// 场景按数值比较，不做 JSON null 三态）。
package store

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"time"
)

// 全列 SELECT 片段：列序与对应结构体字段序一致，扫描器一一对应。
const (
	latTurnSel = `SELECT id, session_id, turn_id, started_at, duration_ms,
		time_to_first_token_ms, model_request_count, model_retry_count,
		tool_call_count, tool_error_count, input_tokens, output_tokens,
		cache_read_input_tokens, status, cancelled_by_user, error_type
		FROM ` + LatTableTurns

	latModelSel = `SELECT id, session_id, turn_id, agent, model_id, provider_id,
		query_source, status, started_at, duration_ms, time_to_first_token_ms,
		retry_count, input_tokens, output_tokens, cache_read_input_tokens,
		cancelled_by_user, error_type
		FROM ` + LatTableModels

	latToolSel = `SELECT id, session_id, turn_id, tool_call_id, tool_name,
		status, started_at, duration_ms, time_to_first_output_ms, exit_code,
		truncated, cancelled_by_user, error_type
		FROM ` + LatTableTools
)

// nI64/nStr 把 NULL 安全扫描的中转值转成指针字段（NULL=nil）。
func nI64(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	x := v.Int64
	return &x
}

func nStr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	x := v.String
	return &x
}

// collectLatTurns 消费 lat_turn_usage 全列结果集。
func collectLatTurns(rows *sql.Rows) ([]LatencyTurn, error) {
	defer rows.Close()
	out := []LatencyTurn{}
	for rows.Next() {
		var r LatencyTurn
		var (
			started, dur, ttft, mreq, mretry, tcall, terr sql.NullInt64
			in, outTok, cache, cancel                     sql.NullInt64
			status, etype                                 sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.SessionID, &r.TurnID, &started, &dur, &ttft,
			&mreq, &mretry, &tcall, &terr, &in, &outTok, &cache, &status,
			&cancel, &etype); err != nil {
			return nil, err
		}
		r.StartedAt, r.DurationMs, r.TimeToFirstTokenMs = nI64(started), nI64(dur), nI64(ttft)
		r.ModelRequestCount, r.ModelRetryCount = nI64(mreq), nI64(mretry)
		r.ToolCallCount, r.ToolErrorCount = nI64(tcall), nI64(terr)
		r.InputTokens, r.OutputTokens, r.CacheReadInputTokens = nI64(in), nI64(outTok), nI64(cache)
		r.Status, r.CancelledByUser, r.ErrorType = nStr(status), nI64(cancel), nStr(etype)
		out = append(out, r)
	}
	return out, rows.Err()
}

// collectLatModels 消费 lat_model_usage 全列结果集。
func collectLatModels(rows *sql.Rows) ([]LatencyModel, error) {
	defer rows.Close()
	out := []LatencyModel{}
	for rows.Next() {
		var r LatencyModel
		var (
			turnID, agent, modelID, providerID sql.NullString
			querySource, status, etype         sql.NullString
			started, dur, ttft, retry          sql.NullInt64
			in, outTok, cache, cancel          sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.SessionID, &turnID, &agent, &modelID,
			&providerID, &querySource, &status, &started, &dur, &ttft, &retry,
			&in, &outTok, &cache, &cancel, &etype); err != nil {
			return nil, err
		}
		r.TurnID, r.Agent, r.ModelID, r.ProviderID = nStr(turnID), nStr(agent), nStr(modelID), nStr(providerID)
		r.QuerySource, r.Status = nStr(querySource), nStr(status)
		r.StartedAt, r.DurationMs, r.TimeToFirstTokenMs, r.RetryCount = nI64(started), nI64(dur), nI64(ttft), nI64(retry)
		r.InputTokens, r.OutputTokens, r.CacheReadInputTokens = nI64(in), nI64(outTok), nI64(cache)
		r.CancelledByUser, r.ErrorType = nI64(cancel), nStr(etype)
		out = append(out, r)
	}
	return out, rows.Err()
}

// collectLatTools 消费 lat_tool_usage 全列结果集。
func collectLatTools(rows *sql.Rows) ([]LatencyTool, error) {
	defer rows.Close()
	out := []LatencyTool{}
	for rows.Next() {
		var r LatencyTool
		var (
			turnID, callID, toolName, status, etype sql.NullString
			started, dur, ttfo, exit, trunc, cancel sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.SessionID, &turnID, &callID, &toolName,
			&status, &started, &dur, &ttfo, &exit, &trunc, &cancel,
			&etype); err != nil {
			return nil, err
		}
		r.TurnID, r.ToolCallID, r.ToolName, r.Status = nStr(turnID), nStr(callID), nStr(toolName), nStr(status)
		r.StartedAt, r.DurationMs, r.TimeToFirstOutputMs = nI64(started), nI64(dur), nI64(ttfo)
		r.ExitCode, r.Truncated, r.CancelledByUser = nI64(exit), nI64(trunc), nI64(cancel)
		r.ErrorType = nStr(etype)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SessionTurns 返回该会话全部轮次（started_at 升序、NULL 视为最早；
// turn_id 升序 tie-break，保证双源拼合前的基序确定）。
func (s *LatencyStore) SessionTurns(sessionID string) ([]LatencyTurn, error) {
	rows, err := s.db.Query(latTurnSel+" WHERE session_id = ? ORDER BY started_at ASC, turn_id ASC", sessionID)
	if err != nil {
		return nil, fmt.Errorf("latency: 查会话轮次 %s: %w", sessionID, err)
	}
	return collectLatTurns(rows)
}

// SessionModels 返回该会话全部请求行（started_at,id 升序）。
func (s *LatencyStore) SessionModels(sessionID string) ([]LatencyModel, error) {
	rows, err := s.db.Query(latModelSel+" WHERE session_id = ? ORDER BY started_at ASC, id ASC", sessionID)
	if err != nil {
		return nil, fmt.Errorf("latency: 查会话请求 %s: %w", sessionID, err)
	}
	return collectLatModels(rows)
}

// SessionTools 返回该会话全部工具行（started_at,id 升序）。
func (s *LatencyStore) SessionTools(sessionID string) ([]LatencyTool, error) {
	rows, err := s.db.Query(latToolSel+" WHERE session_id = ? ORDER BY started_at ASC, id ASC", sessionID)
	if err != nil {
		return nil, fmt.Errorf("latency: 查会话工具 %s: %w", sessionID, err)
	}
	return collectLatTools(rows)
}

// SessionMaxStartedAt 返回该会话 lat_turn_usage 的 MAX(started_at)。
// bool=true 表示该会话无轮次（或全 NULL），调用方按无水位处理。
func (s *LatencyStore) SessionMaxStartedAt(sessionID string) (int64, bool, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(started_at) FROM `+LatTableTurns+` WHERE session_id = ?`, sessionID).Scan(&v)
	if err != nil {
		return 0, true, fmt.Errorf("latency: 查会话轮次水位 %s: %w", sessionID, err)
	}
	if !v.Valid {
		return 0, true, nil
	}
	return v.Int64, false, nil
}

// SessionTableMaxStartedAt 返回该会话在指定 latency 表（白名单三表）的
// MAX(started_at)。bool=true 表示该会话无行（或全 NULL），调用方按无水位
// 处理。model/tool 的源 id 为字符串主键、MAX(id) 无时间序语义，补尾水位
// 一律走 started_at（与 turns 同口径）；table 非法返回错误（防拼错表名）。
func (s *LatencyStore) SessionTableMaxStartedAt(table, sessionID string) (int64, bool, error) {
	if !latWatermarkTables[table] {
		return 0, true, fmt.Errorf("latency: 非法会话水位表名 %q", table)
	}
	var v sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(started_at) FROM `+table+` WHERE session_id = ?`, sessionID).Scan(&v)
	if err != nil {
		return 0, true, fmt.Errorf("latency: 查 %s 会话水位 %s: %w", table, sessionID, err)
	}
	if !v.Valid {
		return 0, true, nil
	}
	return v.Int64, false, nil
}

// ---------- 跨会话/跨工具聚合（perf 端点） ----------

// LatencySessionAgg 是窗口内单会话的轮级聚合（perf/sessions 数据源）。
// SUM 全 NULL 按 0（见文件头口径说明）；LastStartedAt=nil 表示会话轮次
// 全部无 started_at。
type LatencySessionAgg struct {
	SessionID     string
	Turns         int64
	TotalDurMs    int64
	TTFTSumMs     int64
	InputTokens   int64
	OutputTokens  int64
	LastStartedAt *int64
}

// LatencyModelAgg 是窗口内单会话的请求级聚合。
type LatencyModelAgg struct {
	SessionID  string
	Requests   int64
	TotalDurMs int64
}

// LatencyToolAgg 是窗口内单会话的工具级聚合。
type LatencyToolAgg struct {
	SessionID  string
	Calls      int64
	TotalDurMs int64
}

// sinceArgs 组装窗口谓词：sinceMs>0 → "started_at >= ?"；≤0 → 无窗口
// （days=0 全部）。谓词/占位符为代码内常量，参数化传值。
func sinceArgs(sinceMs int64) (string, []any) {
	if sinceMs > 0 {
		return " WHERE started_at >= ?", []any{sinceMs}
	}
	return "", nil
}

// sumI64 把可空聚合值归一为 int64（NULL→0）。
func sumI64(v sql.NullInt64) int64 {
	if !v.Valid {
		return 0
	}
	return v.Int64
}

// SessionAggregates 按会话聚合窗口内轮次（sinceMs≤0 不限窗口）。
func (s *LatencyStore) SessionAggregates(sinceMs int64) ([]LatencySessionAgg, error) {
	where, args := sinceArgs(sinceMs)
	rows, err := s.db.Query(`SELECT session_id, COUNT(*), SUM(duration_ms),
		SUM(time_to_first_token_ms), SUM(input_tokens), SUM(output_tokens),
		MAX(started_at) FROM `+LatTableTurns+where+` GROUP BY session_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("latency: 会话聚合: %w", err)
	}
	defer rows.Close()
	out := []LatencySessionAgg{}
	for rows.Next() {
		var a LatencySessionAgg
		// SUM 列可空（组内该列全 NULL → SQL NULL），经 NullInt64 归一为 0。
		var dur, ttft, in, outTok, last sql.NullInt64
		if err := rows.Scan(&a.SessionID, &a.Turns, &dur, &ttft, &in, &outTok, &last); err != nil {
			return nil, err
		}
		a.TotalDurMs, a.TTFTSumMs = sumI64(dur), sumI64(ttft)
		a.InputTokens, a.OutputTokens = sumI64(in), sumI64(outTok)
		a.LastStartedAt = nI64(last)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ModelAggregates 按会话聚合窗口内请求行。
func (s *LatencyStore) ModelAggregates(sinceMs int64) ([]LatencyModelAgg, error) {
	where, args := sinceArgs(sinceMs)
	rows, err := s.db.Query(`SELECT session_id, COUNT(*), SUM(duration_ms)
		FROM `+LatTableModels+where+` GROUP BY session_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("latency: 请求聚合: %w", err)
	}
	defer rows.Close()
	out := []LatencyModelAgg{}
	for rows.Next() {
		var a LatencyModelAgg
		var sum sql.NullInt64
		if err := rows.Scan(&a.SessionID, &a.Requests, &sum); err != nil {
			return nil, err
		}
		a.TotalDurMs = sumI64(sum)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ToolAggregates 按会话聚合窗口内工具行。
func (s *LatencyStore) ToolAggregates(sinceMs int64) ([]LatencyToolAgg, error) {
	where, args := sinceArgs(sinceMs)
	rows, err := s.db.Query(`SELECT session_id, COUNT(*), SUM(duration_ms)
		FROM `+LatTableTools+where+` GROUP BY session_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("latency: 工具聚合: %w", err)
	}
	defer rows.Close()
	out := []LatencyToolAgg{}
	for rows.Next() {
		var a LatencyToolAgg
		var sum sql.NullInt64
		if err := rows.Scan(&a.SessionID, &a.Calls, &sum); err != nil {
			return nil, err
		}
		a.TotalDurMs = sumI64(sum)
		out = append(out, a)
	}
	return out, rows.Err()
}

// OffpeakSessions 返回窗口内存在 provider_id 命中 pattern（LIKE 参数化，
// pattern 由调用方传 "%offpeak%" 字面量）请求行的会话集合。空集非错误。
// 窗口谓词在此自拼（sinceArgs 的 WHERE 前缀无法直接叠加 AND 条件）。
func (s *LatencyStore) OffpeakSessions(sinceMs int64, pattern string) (map[string]bool, error) {
	cond := " WHERE provider_id LIKE ?"
	args := []any{pattern}
	if sinceMs > 0 {
		cond = " WHERE started_at >= ? AND provider_id LIKE ?"
		args = []any{sinceMs, pattern}
	}
	rows, err := s.db.Query(`SELECT DISTINCT session_id FROM `+LatTableModels+cond, args...)
	if err != nil {
		return nil, fmt.Errorf("latency: offpeak 会话集: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out[sid] = true
	}
	return out, rows.Err()
}

// LatencyToolDur 是工具分位统计的原始行（perf/tools 在 Go 侧排序分位）。
type LatencyToolDur struct {
	ToolName   *string
	DurationMs *int64
	Status     *string
	ErrorType  *string
}

// ToolDurations 拉取窗口内工具行明细（行数几万级可接受——p50/p90 需要全
// 样本，SQL 无分位函数，Go 侧排序插值）。
func (s *LatencyStore) ToolDurations(sinceMs int64) ([]LatencyToolDur, error) {
	where, args := sinceArgs(sinceMs)
	rows, err := s.db.Query(`SELECT tool_name, duration_ms, status, error_type
		FROM `+LatTableTools+where, args...)
	if err != nil {
		return nil, fmt.Errorf("latency: 工具分位明细: %w", err)
	}
	defer rows.Close()
	out := []LatencyToolDur{}
	for rows.Next() {
		var r LatencyToolDur
		var name, status, etype sql.NullString
		var dur sql.NullInt64
		if err := rows.Scan(&name, &dur, &status, &etype); err != nil {
			return nil, err
		}
		r.ToolName, r.DurationMs, r.Status, r.ErrorType = nStr(name), nI64(dur), nStr(status), nStr(etype)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- 请求速度（usage 页速度折线卡；2026-11-25 按模型重做） ----------

// LatencySpeedBucket 是单模型速度曲线的一个时间桶（桶内均值；空桶不存在
// ——沿袭「不臆造零点」不变量，前端 time 轴+connectNulls 跨小空档连線）。
type LatencySpeedBucket struct {
	Ts int64   // 桶中点毫秒
	V  float64 // 桶内均速 tok/s（出口 round1）
	N  int     // 桶内有效请求数
}

// LatencySpeedHourStat 是单模型单小时聚合（tooltip 小时详情数据源）。
// Hour=time.Local 截断的小时起点毫秒（前端只回显，禁二次推导时区）。
type LatencySpeedHourStat struct {
	Hour          int64
	N             int64
	Avg, Max, Min float64 // tok/s（出口 round1）
}

// LatencySpeedSeries 是单模型速度曲线+小时聚合；Points/Hours 均 ts 升序。
type LatencySpeedSeries struct {
	Model  string
	Points []LatencySpeedBucket
	Hours  []LatencySpeedHourStat
}

// round1 四舍五入到 1 位小数（速度口径唯一舍入出口）。
func round1(v float64) float64 { return math.Round(v*10) / 10 }

// SpeedSeries 返回 [from,to]（毫秒闭区间）内按模型分线的速度曲线（2026-11-25
// v2 契约，替代单序列混排 SpeedPoints）。速度=解码口径（输出÷(时长−首token)，
// tok/s；分母防御沿袭：duration/output 缺失或 ≤0 整点丢弃，ttft 缺失/≤0/
// ≥duration 回退端到端口径）。bucketMs>0 时按均匀时间桶聚合桶内均值（ts=桶
// 中点，空桶不存在），bucketMs≤0 逐请求直出（调用方契约恒传正桶宽，测试锁行为）。
// 模型按有效请求数降序、名字升序取前 maxModels（≤0 防御为 8），截断数经返回值
// modelsOmitted 透出（禁静默丢数据）。小时聚合按 time.Local 截断（回环同机
// 同 tz；前端只回显 Hour 毫秒值）。
func (s *LatencyStore) SpeedSeries(from, to, bucketMs int64, maxModels int) ([]LatencySpeedSeries, int, error) {
	if maxModels <= 0 {
		maxModels = 8
	}
	rows, err := s.db.Query(`SELECT started_at, duration_ms, time_to_first_token_ms,
		output_tokens, model_id FROM `+LatTableModels+`
		WHERE started_at BETWEEN ? AND ? ORDER BY started_at ASC`, from, to)
	if err != nil {
		return nil, 0, fmt.Errorf("latency: 速度序列查询: %w", err)
	}
	defer rows.Close()

	// 聚合器：每模型 桶 map+小时 map+全局计数；出口统一 round1。
	type bucketAgg struct {
		sum float64
		n   int
		idx int
	}
	type hourAgg struct {
		h        int64
		n        int64
		sum      float64
		max, min float64
	}
	type modelAgg struct {
		name    string
		count   int
		buckets map[int]*bucketAgg   // key=桶序号（bucketMs>0 路径）
		direct  []LatencySpeedBucket // bucketMs≤0 直出路径（rows 升序⇒追加即升序）
		hours   map[int64]*hourAgg   // key=小时起点毫秒
	}
	models := map[string]*modelAgg{}
	var order []string // 首现序（出口重排为 计数降序+名字升序）
	scan := func(started, dur, ttft, outTok sql.NullInt64, model sql.NullString) {
		if !dur.Valid || dur.Int64 <= 0 || !outTok.Valid || outTok.Int64 <= 0 {
			return // 两口径分母全失效：整点丢弃
		}
		v := float64(outTok.Int64) * 1000 / float64(dur.Int64) // 端到端兜底
		if ttft.Valid && ttft.Int64 > 0 && ttft.Int64 < dur.Int64 {
			v = float64(outTok.Int64) * 1000 / float64(dur.Int64-ttft.Int64) // 解码口径
		}
		ts := started.Int64
		name := ""
		if model.Valid {
			name = model.String
		}
		m := models[name]
		if m == nil {
			m = &modelAgg{name: name, buckets: map[int]*bucketAgg{}, hours: map[int64]*hourAgg{}}
			models[name] = m
			order = append(order, name)
		}
		m.count++
		if bucketMs > 0 {
			idx := int((ts - from) / bucketMs)
			if idx < 0 {
				idx = 0
			}
			b := m.buckets[idx]
			if b == nil {
				b = &bucketAgg{idx: idx}
				m.buckets[idx] = b
			}
			b.sum += v
			b.n++
		} else {
			m.direct = append(m.direct, LatencySpeedBucket{Ts: ts, V: round1(v), N: 1})
		}
		hourT := time.UnixMilli(ts).In(time.Local)
		hk := time.Date(hourT.Year(), hourT.Month(), hourT.Day(), hourT.Hour(), 0, 0, 0, time.Local).UnixMilli()
		h := m.hours[hk]
		if h == nil {
			h = &hourAgg{h: hk, max: v, min: v}
			m.hours[hk] = h
		}
		h.n++
		h.sum += v
		if v > h.max {
			h.max = v
		}
		if v < h.min {
			h.min = v
		}
	}
	for rows.Next() {
		var started, dur, ttft, outTok sql.NullInt64
		var model sql.NullString
		if err := rows.Scan(&started, &dur, &ttft, &outTok, &model); err != nil {
			return nil, 0, err
		}
		scan(started, dur, ttft, outTok, model)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	// 模型排序：计数降序、名字升序（确定性）；超出 maxModels 截断计数透出。
	sort.Slice(order, func(i, j int) bool {
		a, b := models[order[i]], models[order[j]]
		if a.count != b.count {
			return a.count > b.count
		}
		return a.name < b.name
	})
	shown := order
	omitted := 0
	if len(order) > maxModels {
		shown, omitted = order[:maxModels], len(order)-maxModels
	}
	out := make([]LatencySpeedSeries, 0, len(shown))
	for _, name := range shown {
		m := models[name]
		ss := LatencySpeedSeries{Model: name}
		if bucketMs > 0 {
			idxs := make([]int, 0, len(m.buckets))
			for idx := range m.buckets {
				idxs = append(idxs, idx)
			}
			sort.Ints(idxs)
			ss.Points = make([]LatencySpeedBucket, 0, len(idxs))
			for _, idx := range idxs {
				b := m.buckets[idx]
				ss.Points = append(ss.Points, LatencySpeedBucket{
					Ts: from + int64(idx)*bucketMs + bucketMs/2,
					V:  round1(b.sum / float64(b.n)),
					N:  b.n,
				})
			}
		} else {
			ss.Points = m.direct
		}
		hks := make([]int64, 0, len(m.hours))
		for hk := range m.hours {
			hks = append(hks, hk)
		}
		sort.Slice(hks, func(i, j int) bool { return hks[i] < hks[j] })
		ss.Hours = make([]LatencySpeedHourStat, 0, len(hks))
		for _, hk := range hks {
			h := m.hours[hk]
			ss.Hours = append(ss.Hours, LatencySpeedHourStat{
				Hour: h.h, N: h.n,
				Avg: round1(h.sum / float64(h.n)),
				Max: round1(h.max), Min: round1(h.min),
			})
		}
		out = append(out, ss)
	}
	return out, omitted, nil
}
