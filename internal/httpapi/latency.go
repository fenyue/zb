// latency.go 实现耗时明细库 M2 查询端点（计划 task/2026-11-02-zb-耗时明细库.md）：
//
//   - GET /api/sessions/{id}/turns          会话轮次明细（双源拼合）
//   - GET /api/sessions/{id}/turns/{turnId} 单轮下钻（该轮 model/tool 明细）
//   - GET /api/perf/sessions?days=&limit=   会话耗时排行（全走 latency 库）
//   - GET /api/perf/tools?days=             工具维度分位统计
//
// 双源拼合口径：latency 库（zkb-latency.db 长存镜像）为主源；ZCode db
// （RoDSN 只读）只补 latency 水位之后的尾部行——turn 按 turn_id（同会话
// 视图内等价 UNIQUE(session_id,turn_id)）、model/tool 按源 id 去重，Go 侧
// 按 started_at 归位。ZCode db 未配置/不可读/缺表缺列一律 fail-open 跳过
// 补尾与会话补充信息（退化为纯 latency 视图，观测数据不致命）；latency
// 库打不开 503（主源缺失）；latency 查询失败 500。会话无数据 200+空数组
// （空态是正常态）。每轮聚合在 Go 侧对「双源去重后的统一行集」计数——
// 尾部行无法跨库 JOIN，Go 侧聚合保证主源/尾部行同一口径。
package httpapi

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"zb/internal/analyze"
	"zb/internal/store"
)

// latMu/latStore 是懒打开的耗时明细库句柄：serve 进程生命周期与 API 同长，
// 首个 M2 端点请求时 OpenLatency（避免无谓打开——旧部署不升级 UI 时不建库）。
// 打开失败不缓存（下次请求重试）；成功句柄进程内复用。
func (a *API) latencyStore() (*store.LatencyStore, error) {
	a.latMu.Lock()
	defer a.latMu.Unlock()
	if a.latStore != nil {
		return a.latStore, nil
	}
	if a.dataDir == "" {
		return nil, fmt.Errorf("数据根未配置，耗时明细库不可用")
	}
	st, err := store.OpenLatency(a.dataDir)
	if err != nil {
		return nil, fmt.Errorf("打开耗时明细库: %w", err)
	}
	a.latStore = st
	return st, nil
}

// ---------- 单会话双源视图 ----------

// latView 是单会话的延迟明细视图：双源去重后的轮次/请求/工具行（均已按
// started_at 升序）+ latency 库该会话水位（synced_until）。
type latView struct {
	turns       []store.LatencyTurn
	models      []store.LatencyModel
	tools       []store.LatencyTool
	syncedUntil *int64 // latency 库该会话 MAX(started_at)；无轮次=nil
}

// tailTurnNeed/tailModelNeed/tailToolNeed 是补尾查询所需的 ZCode db 列
// （与 lat 三表镜像列对齐；缺任一列则跳过该表补尾，fail-open 兼容旧版）。
var (
	tailTurnNeed = []string{"session_id", "turn_id", "started_at", "duration_ms",
		"time_to_first_token_ms", "model_request_count", "model_retry_count",
		"tool_call_count", "tool_error_count", "input_tokens", "output_tokens",
		"cache_read_input_tokens", "status"}
	tailModelNeed = []string{"id", "session_id", "turn_id", "agent", "model_id",
		"provider_id", "query_source", "status", "started_at", "duration_ms",
		"time_to_first_token_ms", "retry_count", "input_tokens", "output_tokens"}
	tailToolNeed = []string{"id", "session_id", "turn_id", "tool_name", "status",
		"started_at", "duration_ms", "time_to_first_output_ms", "exit_code",
		"truncated", "error_type"}
)

// colsHaveAll 判定列集是否齐备（probeTableCols 结果的消费端）。
func colsHaveAll(cols map[string]bool, need []string) bool {
	for _, c := range need {
		if !cols[c] {
			return false
		}
	}
	return true
}

// buildLatencyView 拼合单会话双源视图：latency 主源全行 + ZCode db 回退窗
// 内行（三表统一 started_at > 会话该表 MAX(started_at)−回退窗；model/tool
// 源 id 为字符串主键、无时间序语义，窗内重叠行按源 id 集合去重）。
// st 查询失败按错误返回（500 语义）；ZCode db 侧失败只 log（fail-open）。
func buildLatencyView(st *store.LatencyStore, zcodeDB, sessionID string) (*latView, error) {
	turns, err := st.SessionTurns(sessionID)
	if err != nil {
		return nil, err
	}
	models, err := st.SessionModels(sessionID)
	if err != nil {
		return nil, err
	}
	tools, err := st.SessionTools(sessionID)
	if err != nil {
		return nil, err
	}
	v := &latView{turns: turns, models: models, tools: tools}
	for i := range turns {
		if turns[i].StartedAt != nil && (v.syncedUntil == nil || *turns[i].StartedAt > *v.syncedUntil) {
			x := *turns[i].StartedAt
			v.syncedUntil = &x
		}
	}
	// 水位查询失败按 0 处理（fail-open）：补尾退化为全量拉取，去重兜底，
	// 不中断主路径。
	maxTurnStarted, _, err := st.SessionMaxStartedAt(sessionID)
	if err != nil {
		log.Printf("latency: 查会话 turn 水位失败按 0 处理: %v", err)
	}
	maxModelStarted, _, err := st.SessionTableMaxStartedAt(store.LatTableModels, sessionID)
	if err != nil {
		log.Printf("latency: 查会话 model 水位失败按 0 处理: %v", err)
	}
	maxToolStarted, _, err := st.SessionTableMaxStartedAt(store.LatTableTools, sessionID)
	if err != nil {
		log.Printf("latency: 查会话 tool 水位失败按 0 处理: %v", err)
	}
	fetchLatencyTail(zcodeDB, sessionID, maxTurnStarted, maxModelStarted, maxToolStarted, v)
	return v, nil
}

// latTailWindowMs 是补尾回退窗口（10 分钟，与 internal/latency 的
// backfillWindowMs 同口径）：三表统一按 started_at > 会话该表
// MAX(started_at)−窗 拉回，窗内已同步行靠源 id/turn_id 集合去重，
// 覆盖源表后补行。const 独立定义：补尾与 sync 是两条独立链路。
const latTailWindowMs = 600000

// fetchLatencyTail 从 ZCode db 拉该会话回退窗内行并入 v（三表统一
// started_at 水位−窗；原位去重：turn 按 turn_id、model/tool 按源 id，
// latency 行优先）。打开失败/缺表缺列/查询失败一律 log 跳过（fail-open）。
func fetchLatencyTail(zcodeDB, sessionID string, maxTurnStarted, maxModelStarted, maxToolStarted int64, v *latView) {
	if zcodeDB == "" {
		return
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(zcodeDB))
	if err != nil {
		log.Printf("latency: 打开 ZCode db 补尾跳过: %v", err)
		return
	}
	defer db.Close()

	// 轮次尾部：UNIQUE(session_id,turn_id)——同会话视图内 turn_id 即全键。
	if cols, err := probeTableCols(db, "turn_usage"); err != nil {
		log.Printf("latency: 探测 turn_usage 跳过补尾: %v", err)
	} else if colsHaveAll(cols, tailTurnNeed) {
		rows, err := db.Query(`SELECT turn_id, started_at, duration_ms,
			time_to_first_token_ms, model_request_count, model_retry_count,
			tool_call_count, tool_error_count, input_tokens, output_tokens,
			cache_read_input_tokens, status
			FROM turn_usage WHERE session_id = ? AND started_at > ?`, sessionID, maxTurnStarted-latTailWindowMs)
		if err != nil {
			log.Printf("latency: 查 turn_usage 尾部跳过: %v", err)
		} else {
			seen := map[string]bool{}
			for i := range v.turns {
				seen[v.turns[i].TurnID] = true
			}
			for rows.Next() {
				var t store.LatencyTurn
				var ( // started..cache 十列可空；status 可空
					started, dur, ttft, mreq, mretry, tcall, terr sql.NullInt64
					in, outTok, cache                             sql.NullInt64
					status                                        sql.NullString
				)
				t.SessionID = sessionID
				if err := rows.Scan(&t.TurnID, &started, &dur, &ttft, &mreq, &mretry,
					&tcall, &terr, &in, &outTok, &cache, &status); err != nil {
					log.Printf("latency: 扫 turn_usage 尾部行中断: %v", err)
					break
				}
				t.StartedAt, t.DurationMs, t.TimeToFirstTokenMs = nI64Tail(started), nI64Tail(dur), nI64Tail(ttft)
				t.ModelRequestCount, t.ModelRetryCount = nI64Tail(mreq), nI64Tail(mretry)
				t.ToolCallCount, t.ToolErrorCount = nI64Tail(tcall), nI64Tail(terr)
				t.InputTokens, t.OutputTokens, t.CacheReadInputTokens = nI64Tail(in), nI64Tail(outTok), nI64Tail(cache)
				t.Status = nStrTail(status)
				if !seen[t.TurnID] {
					seen[t.TurnID] = true
					v.turns = append(v.turns, t)
				}
			}
			rows.Close()
		}
	} else {
		log.Printf("latency: turn_usage 缺列跳过补尾: %v", missingCols(cols, tailTurnNeed))
	}

	// 请求尾部：started_at 回退窗拉回，窗内重叠行按源 id（字符串主键）去重。
	if cols, err := probeTableCols(db, "model_usage"); err != nil {
		log.Printf("latency: 探测 model_usage 跳过补尾: %v", err)
	} else if colsHaveAll(cols, tailModelNeed) {
		rows, err := db.Query(`SELECT id, turn_id, agent, model_id, provider_id,
			query_source, status, started_at, duration_ms, time_to_first_token_ms,
			retry_count, input_tokens, output_tokens
			FROM model_usage WHERE session_id = ? AND started_at > ?`,
			sessionID, maxModelStarted-latTailWindowMs)
		if err != nil {
			log.Printf("latency: 查 model_usage 尾部跳过: %v", err)
		} else {
			seen := map[string]bool{}
			for i := range v.models {
				seen[v.models[i].ID] = true
			}
			for rows.Next() {
				var r store.LatencyModel
				var ( // id 可空（TEXT 主键可存 NULL）；其余字符串列均可空
					idNS                               sql.NullString
					turnID, agent, modelID, providerID sql.NullString
					querySource, status                sql.NullString
					started, dur, ttft, retry          sql.NullInt64
					in, outTok                         sql.NullInt64
				)
				r.SessionID = sessionID
				if err := rows.Scan(&idNS, &turnID, &agent, &modelID, &providerID,
					&querySource, &status, &started, &dur, &ttft, &retry,
					&in, &outTok); err != nil {
					// 坏行单行跳过继续，禁因单行 break 丢窗内剩余新行
					log.Printf("latency: 扫 model_usage 尾部行跳过: %v", err)
					continue
				}
				if !idNS.Valid {
					log.Printf("latency: model_usage 尾部行 id 为 NULL，跳过该行")
					continue
				}
				r.ID = idNS.String
				r.TurnID, r.Agent, r.ModelID, r.ProviderID = nStrTail(turnID), nStrTail(agent), nStrTail(modelID), nStrTail(providerID)
				r.QuerySource, r.Status = nStrTail(querySource), nStrTail(status)
				r.StartedAt, r.DurationMs, r.TimeToFirstTokenMs, r.RetryCount = nI64Tail(started), nI64Tail(dur), nI64Tail(ttft), nI64Tail(retry)
				r.InputTokens, r.OutputTokens = nI64Tail(in), nI64Tail(outTok)
				if !seen[r.ID] {
					seen[r.ID] = true
					v.models = append(v.models, r)
				}
			}
			rows.Close()
		}
	} else {
		log.Printf("latency: model_usage 缺列跳过补尾: %v", missingCols(cols, tailModelNeed))
	}

	// 工具尾部：同请求尾部口径（started_at 回退窗 + 源 id 去重）。
	if cols, err := probeTableCols(db, "tool_usage"); err != nil {
		log.Printf("latency: 探测 tool_usage 跳过补尾: %v", err)
	} else if colsHaveAll(cols, tailToolNeed) {
		rows, err := db.Query(`SELECT id, turn_id, tool_name, status, started_at,
			duration_ms, time_to_first_output_ms, exit_code, truncated, error_type
			FROM tool_usage WHERE session_id = ? AND started_at > ?`,
			sessionID, maxToolStarted-latTailWindowMs)
		if err != nil {
			log.Printf("latency: 查 tool_usage 尾部跳过: %v", err)
		} else {
			seen := map[string]bool{}
			for i := range v.tools {
				seen[v.tools[i].ID] = true
			}
			for rows.Next() {
				var tl store.LatencyTool
				var (
					idNS                            sql.NullString
					turnID, toolName, status, etype sql.NullString
					started, dur, ttfo, exit, trunc sql.NullInt64
				)
				tl.SessionID = sessionID
				if err := rows.Scan(&idNS, &turnID, &toolName, &status, &started,
					&dur, &ttfo, &exit, &trunc, &etype); err != nil {
					// 坏行单行跳过继续，禁因单行 break 丢窗内剩余新行
					log.Printf("latency: 扫 tool_usage 尾部行跳过: %v", err)
					continue
				}
				if !idNS.Valid {
					log.Printf("latency: tool_usage 尾部行 id 为 NULL，跳过该行")
					continue
				}
				tl.ID = idNS.String
				tl.TurnID, tl.ToolName, tl.Status, tl.ErrorType = nStrTail(turnID), nStrTail(toolName), nStrTail(status), nStrTail(etype)
				tl.StartedAt, tl.DurationMs, tl.TimeToFirstOutputMs = nI64Tail(started), nI64Tail(dur), nI64Tail(ttfo)
				tl.ExitCode, tl.Truncated = nI64Tail(exit), nI64Tail(trunc)
				if !seen[tl.ID] {
					seen[tl.ID] = true
					v.tools = append(v.tools, tl)
				}
			}
			rows.Close()
		}
	} else {
		log.Printf("latency: tool_usage 缺列跳过补尾: %v", missingCols(cols, tailToolNeed))
	}

	sortLatView(v)
}

// sortLatView 对拼合后的行集统一排序：started_at 升序（NULL 视为最早，
// 与 store 查询的 SQLite ASC NULLS FIRST 口径一致），turn_id 升序、id
// 字典序（源 id 为字符串主键）tie-break，保证响应序确定性。
func sortLatView(v *latView) {
	sort.SliceStable(v.turns, func(i, j int) bool {
		ti, tj := latMs(v.turns[i].StartedAt), latMs(v.turns[j].StartedAt)
		if ti != tj {
			return ti < tj
		}
		return v.turns[i].TurnID < v.turns[j].TurnID
	})
	sort.SliceStable(v.models, func(i, j int) bool {
		mi, mj := latMs(v.models[i].StartedAt), latMs(v.models[j].StartedAt)
		if mi != mj {
			return mi < mj
		}
		return v.models[i].ID < v.models[j].ID
	})
	sort.SliceStable(v.tools, func(i, j int) bool {
		ti, tj := latMs(v.tools[i].StartedAt), latMs(v.tools[j].StartedAt)
		if ti != tj {
			return ti < tj
		}
		return v.tools[i].ID < v.tools[j].ID
	})
}

func latMs(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func nI64Tail(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	x := v.Int64
	return &x
}

func nStrTail(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	x := v.String
	return &x
}

// missingCols 列出缺列清单（log 可读性；全在代码内常量，无注入面）。
func missingCols(cols map[string]bool, need []string) string {
	var miss []string
	for _, c := range need {
		if !cols[c] {
			miss = append(miss, c)
		}
	}
	return strings.Join(miss, ",")
}

// ---------- JSON 形态 ----------

// turnJSON 是轮次行（seq 由响应装配按 started_at 序赋 1..N）。
type turnJSON struct {
	Seq           int64   `json:"seq"`
	TurnID        string  `json:"turn_id"`
	Status        *string `json:"status"`
	StartedAt     *int64  `json:"started_at"`
	DurationMs    *int64  `json:"duration_ms"`
	TTFTMs        *int64  `json:"ttft_ms"`
	ModelRequests int64   `json:"model_requests"`
	ModelDurMs    int64   `json:"model_duration_ms"`
	ToolCalls     int64   `json:"tool_calls"`
	ToolDurMs     int64   `json:"tool_duration_ms"`
	ToolErrors    int64   `json:"tool_errors"`
	InputTokens   *int64  `json:"input_tokens"`
	OutputTokens  *int64  `json:"output_tokens"`
	CacheReadTok  *int64  `json:"cache_read"`
}

// modelJSON 是单轮请求明细行（id=源表字符串主键）。
type modelJSON struct {
	ID           string  `json:"id"`
	Agent        *string `json:"agent"`
	ModelID      *string `json:"model_id"`
	ProviderID   *string `json:"provider_id"`
	QuerySource  *string `json:"query_source"`
	Status       *string `json:"status"`
	DurationMs   *int64  `json:"duration_ms"`
	TTFTMs       *int64  `json:"ttft_ms"`
	RetryCount   *int64  `json:"retry_count"`
	InputTokens  *int64  `json:"input_tokens"`
	OutputTokens *int64  `json:"output_tokens"`
}

// toolJSON 是单轮工具明细行（id=源表字符串主键）。
type toolJSON struct {
	ID         string  `json:"id"`
	ToolName   *string `json:"tool_name"`
	Status     *string `json:"status"`
	DurationMs *int64  `json:"duration_ms"`
	TTFOms     *int64  `json:"ttfo_ms"`
	ExitCode   *int64  `json:"exit_code"`
	Truncated  *int64  `json:"truncated"`
	ErrorType  *string `json:"error_type"`
}

// latTurnAgg 是单轮的双源聚合计数（model/tool 行按 turn_id 归组）。
type latTurnAgg struct {
	requests int64
	modelDur int64
	calls    int64
	toolDur  int64
	errors   int64
}

// isToolError 工具错误口径：error_type 非空串 或 status 非 completed。
// error_type 为 NULL 或空串、status 为 NULL 均按非错误计（对齐 SQL NULL
// 比较语义，避免 NULL/空串行被误算错误）。
func isToolError(status, errType *string) bool {
	if errType != nil && *errType != "" {
		return true
	}
	return status != nil && *status != "completed"
}

// perTurnAgg 对双源去重后的统一行集按 turn_id 归组计数（turn_id 为空的
// 明细行不属于任何轮，跳过）。
func perTurnAgg(v *latView) map[string]*latTurnAgg {
	groups := map[string]*latTurnAgg{}
	group := func(tid *string) *latTurnAgg {
		if tid == nil {
			return nil
		}
		g := groups[*tid]
		if g == nil {
			g = &latTurnAgg{}
			groups[*tid] = g
		}
		return g
	}
	for i := range v.models {
		if g := group(v.models[i].TurnID); g != nil {
			g.requests++
			if v.models[i].DurationMs != nil {
				g.modelDur += *v.models[i].DurationMs
			}
		}
	}
	for i := range v.tools {
		if g := group(v.tools[i].TurnID); g != nil {
			g.calls++
			if v.tools[i].DurationMs != nil {
				g.toolDur += *v.tools[i].DurationMs
			}
			if isToolError(v.tools[i].Status, v.tools[i].ErrorType) {
				g.errors++
			}
		}
	}
	return groups
}

// newTurnJSON 装配轮次行（agg 可为 nil=该轮无任何 model/tool 行）。
func newTurnJSON(seq int64, t store.LatencyTurn, agg *latTurnAgg) turnJSON {
	out := turnJSON{
		Seq:          seq,
		TurnID:       t.TurnID,
		Status:       t.Status,
		StartedAt:    t.StartedAt,
		DurationMs:   t.DurationMs,
		TTFTMs:       t.TimeToFirstTokenMs,
		InputTokens:  t.InputTokens,
		OutputTokens: t.OutputTokens,
		CacheReadTok: t.CacheReadInputTokens,
	}
	if agg != nil {
		out.ModelRequests, out.ModelDurMs = agg.requests, agg.modelDur
		out.ToolCalls, out.ToolDurMs, out.ToolErrors = agg.calls, agg.toolDur, agg.errors
	}
	return out
}

// ---------- 端点：会话轮次明细 / 单轮下钻 ----------

// handleSessionTurns 是 GET /api/sessions/{id}/turns。
func (a *API) handleSessionTurns(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "会话 id 必填"})
		return
	}
	st, err := a.latencyStore()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	v, err := buildLatencyView(st, a.zcodeDB, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	agg := perTurnAgg(v)
	turns := make([]turnJSON, 0, len(v.turns))
	for i := range v.turns {
		turns = append(turns, newTurnJSON(int64(i+1), v.turns[i], agg[v.turns[i].TurnID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id, "synced_until": v.syncedUntil, "turns": turns,
	})
}

// handleSessionTurnDetail 是 GET /api/sessions/{id}/turns/{turnId}。
// turnId 走 ServeMux 路径参数（PathValue 返回 unescape 后的段值，含
// +/%xx 等编码字符自然还原）；轮不存在 404（同 anomalies 家族口径）。
func (a *API) handleSessionTurnDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	turnID := r.PathValue("turnId")
	if id == "" || turnID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "会话 id 与轮 id 必填"})
		return
	}
	st, err := a.latencyStore()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	v, err := buildLatencyView(st, a.zcodeDB, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	idx := -1
	for i := range v.turns {
		if v.turns[i].TurnID == turnID {
			idx = i
			break
		}
	}
	if idx < 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "轮 " + turnID + " 不存在"})
		return
	}
	agg := perTurnAgg(v)
	models := []modelJSON{}
	for i := range v.models {
		m := v.models[i]
		if m.TurnID == nil || *m.TurnID != turnID {
			continue
		}
		models = append(models, modelJSON{
			ID: m.ID, Agent: m.Agent, ModelID: m.ModelID, ProviderID: m.ProviderID,
			QuerySource: m.QuerySource, Status: m.Status, DurationMs: m.DurationMs,
			TTFTMs: m.TimeToFirstTokenMs, RetryCount: m.RetryCount,
			InputTokens: m.InputTokens, OutputTokens: m.OutputTokens,
		})
	}
	tools := []toolJSON{}
	for i := range v.tools {
		tl := v.tools[i]
		if tl.TurnID == nil || *tl.TurnID != turnID {
			continue
		}
		tools = append(tools, toolJSON{
			ID: tl.ID, ToolName: tl.ToolName, Status: tl.Status,
			DurationMs: tl.DurationMs, TTFOms: tl.TimeToFirstOutputMs,
			ExitCode: tl.ExitCode, Truncated: tl.Truncated, ErrorType: tl.ErrorType,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"turn":   newTurnJSON(int64(idx+1), v.turns[idx], agg[turnID]),
		"models": models, "tools": tools,
	})
}

// ---------- 端点：perf 排行（全走 latency 库） ----------

// perfSessionJSON 是会话耗时排行行。title/directory/parent_id 来自 ZCode
// db session 表（实时只读补充；会话不在表内/表缺列 → JSON null）。
type perfSessionJSON struct {
	SessionID     string  `json:"session_id"`
	Title         *string `json:"title"`
	Directory     *string `json:"directory"`
	ParentID      *string `json:"parent_id"`
	IsSubagent    bool    `json:"is_subagent"`
	Offpeak       bool    `json:"offpeak"`
	Turns         int64   `json:"turns"`
	ModelRequests int64   `json:"model_requests"`
	ModelDurMs    int64   `json:"model_duration_ms"`
	ToolCalls     int64   `json:"tool_calls"`
	ToolDurMs     int64   `json:"tool_duration_ms"`
	TotalDurMs    int64   `json:"total_duration_ms"`
	TTFTSumMs     int64   `json:"ttft_sum"`
	InputTokens   int64   `json:"input_tokens"`
	OutputTokens  int64   `json:"output_tokens"`
	LastStartedAt *int64  `json:"last_started_at"`
}

// perfToolJSON 是工具维度统计行（p50/p90 为线性插值分位，可能带小数）。
type perfToolJSON struct {
	ToolName string  `json:"tool_name"`
	Count    int64   `json:"count"`
	TotalMs  int64   `json:"total_ms"`
	P50Ms    float64 `json:"p50_ms"`
	P90Ms    float64 `json:"p90_ms"`
	MaxMs    int64   `json:"max_ms"`
	Errors   int64   `json:"errors"`
}

// maxPerfDays 是 perf 端点 days 上限（聚合为单表索引扫，无逐日循环，
// 上限只需防手滑溢出级数值，可比 maxTrendDays 宽）。
const maxPerfDays = 3650

// perfDefaultDays/perfDefaultLimit/perfMaxLimit 是 perf 端点参数缺省与上限
// （契约 days=7、limit=50/500）。
const (
	perfDefaultDays  = 7
	perfDefaultLimit = 50
	perfMaxLimit     = 500
)

// parsePerfDays 解析 days：缺省 7；非法/负数/超上限回退 7；0=全部窗口。
func parsePerfDays(r *http.Request) int64 {
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 && n <= maxPerfDays {
			return n
		}
	}
	return perfDefaultDays
}

// percentile 线性插值分位（sorted 升序；q∈(0,1]；空→0，单值→该值）。
func percentile(sorted []int64, q float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return float64(sorted[0])
	}
	idx := q * float64(n-1)
	lo := int(math.Floor(idx))
	if lo >= n-1 {
		return float64(sorted[n-1])
	}
	frac := idx - float64(lo)
	return float64(sorted[lo]) + (float64(sorted[lo+1])-float64(sorted[lo]))*frac
}

// handlePerfSessions 是 GET /api/perf/sessions?days=7&limit=50：窗口内
// 会话耗时排行（Σturn duration 降序、并列 session_id 升序）。聚合全走
// latency 库；ZCode db 只做会话元信息批量补充（fail-open，缺列/查不到
// → 裸 id + null 字段）。limit 非法 400（同 lessons 家族口径）。
func (a *API) handlePerfSessions(w http.ResponseWriter, r *http.Request) {
	st, err := a.latencyStore()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	days := parsePerfDays(r)
	limit := perfDefaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit 须为正整数"})
			return
		}
		if n > perfMaxLimit {
			n = perfMaxLimit
		}
		limit = n
	}
	since := int64(0)
	if days > 0 {
		since = time.Now().AddDate(0, 0, -int(days)).UnixMilli()
	}
	aggs, err := st.SessionAggregates(since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// 请求/工具聚合与 offpeak 集失败：主聚合已成功，降级为空（fail-open，
	// 观测辅助字段缺失不致命）。
	modelAgg := map[string]int64{}
	modelDur := map[string]int64{}
	if rows, err := st.ModelAggregates(since); err != nil {
		log.Printf("latency: 请求聚合降级: %v", err)
	} else {
		for _, a := range rows {
			modelAgg[a.SessionID], modelDur[a.SessionID] = a.Requests, a.TotalDurMs
		}
	}
	toolAgg := map[string]int64{}
	toolDur := map[string]int64{}
	if rows, err := st.ToolAggregates(since); err != nil {
		log.Printf("latency: 工具聚合降级: %v", err)
	} else {
		for _, a := range rows {
			toolAgg[a.SessionID], toolDur[a.SessionID] = a.Calls, a.TotalDurMs
		}
	}
	offpeak := map[string]bool{}
	if rows, err := st.OffpeakSessions(since, "%offpeak%"); err != nil {
		log.Printf("latency: offpeak 集降级: %v", err)
	} else {
		offpeak = rows
	}

	items := make([]perfSessionJSON, 0, len(aggs))
	for _, a := range aggs {
		items = append(items, perfSessionJSON{
			SessionID:     a.SessionID,
			Offpeak:       offpeak[a.SessionID],
			Turns:         a.Turns,
			ModelRequests: modelAgg[a.SessionID],
			ModelDurMs:    modelDur[a.SessionID],
			ToolCalls:     toolAgg[a.SessionID],
			ToolDurMs:     toolDur[a.SessionID],
			TotalDurMs:    a.TotalDurMs,
			TTFTSumMs:     a.TTFTSumMs,
			InputTokens:   a.InputTokens,
			OutputTokens:  a.OutputTokens,
			LastStartedAt: a.LastStartedAt,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].TotalDurMs != items[j].TotalDurMs {
			return items[i].TotalDurMs > items[j].TotalDurMs // Σturn duration 降序
		}
		return items[i].SessionID < items[j].SessionID // 稳定 tie-break
	})
	if len(items) > limit {
		items = items[:limit]
	}
	a.enrichPerfSessions(items)
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "sessions": items})
}

// sessMetaInfo 是 session 表补充信息（各字段独立可空：列缺失/行缺失/
// NULL 统一 nil）。
type sessMetaInfo struct {
	title    *string
	dir      *string
	parentID *string
}

// enrichPerfSessions 从 ZCode db 批量补充 title/directory/parent_id 并
// 原位回填（parent_id 非空即判子代理）。任何失败静默降级（裸 id）。
func (a *API) enrichPerfSessions(items []perfSessionJSON) {
	if a.zcodeDB == "" || len(items) == 0 {
		return
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB))
	if err != nil {
		log.Printf("latency: 会话补充信息跳过: %v", err)
		return
	}
	defer db.Close()
	cols, err := probeTableCols(db, "session")
	if err != nil || !cols["id"] {
		log.Printf("latency: 探测 session 表跳过补充信息: %v", err)
		return
	}
	// 列表达式按探测结果装配（表达式来自内部布尔，无注入面；缺列→NULL）。
	titleE, dirE, parentE := "NULL", "NULL", "NULL"
	if cols["title"] {
		titleE = "title"
	}
	if cols["directory"] {
		dirE = "directory"
	}
	if cols["parent_id"] {
		parentE = "parent_id"
	}
	meta := map[string]sessMetaInfo{}
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].SessionID
	}
	const batch = 500
	for start := 0; start < len(ids); start += batch {
		end := start + batch
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := "SELECT id, " + titleE + ", " + dirE + ", " + parentE +
			" FROM session WHERE id IN (?" + strings.Repeat(",?", len(chunk)-1) + ")"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := db.Query(q, args...)
		if err != nil {
			log.Printf("latency: 查 session 补充信息跳过: %v", err)
			return
		}
		for rows.Next() {
			var id string
			var title, dir, parent sql.NullString
			if err := rows.Scan(&id, &title, &dir, &parent); err != nil {
				continue
			}
			meta[id] = sessMetaInfo{title: nStrTail(title), dir: nStrTail(dir), parentID: nStrTail(parent)}
		}
		if err := rows.Err(); err != nil {
			// 部分降级语义（对齐 collectLatTurns 的 rows.Err 检查）：迭代
			// 中断只 log，保留已收集 meta 继续补齐其余字段。
			log.Printf("latency: 遍历 session 补充信息中断: %v", err)
		}
		rows.Close()
	}
	for i := range items {
		if m, ok := meta[items[i].SessionID]; ok {
			items[i].Title, items[i].Directory, items[i].ParentID = m.title, m.dir, m.parentID
			items[i].IsSubagent = m.parentID != nil && *m.parentID != ""
		}
	}
}

// handlePerfTools 是 GET /api/perf/tools?days=7：窗口内工具维度统计。
// 全行拉回 Go 侧排序插值分位（SQL 无分位函数）；tool_name 为 NULL 的行
// 无聚合意义，跳过（实测罕见）。total_ms 降序、并列 tool_name 升序。
func (a *API) handlePerfTools(w http.ResponseWriter, r *http.Request) {
	st, err := a.latencyStore()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	days := parsePerfDays(r)
	since := int64(0)
	if days > 0 {
		since = time.Now().AddDate(0, 0, -int(days)).UnixMilli()
	}
	rows, err := st.ToolDurations(since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type toolGroup struct {
		name   string
		durs   []int64
		count  int64
		total  int64
		max    int64
		errors int64
	}
	groups := map[string]*toolGroup{}
	for _, row := range rows {
		if row.ToolName == nil {
			continue
		}
		g := groups[*row.ToolName]
		if g == nil {
			g = &toolGroup{name: *row.ToolName}
			groups[*row.ToolName] = g
		}
		g.count++
		if row.DurationMs != nil {
			g.durs = append(g.durs, *row.DurationMs)
			g.total += *row.DurationMs
			if *row.DurationMs > g.max {
				g.max = *row.DurationMs
			}
		}
		if isToolError(row.Status, row.ErrorType) {
			g.errors++
		}
	}
	items := make([]perfToolJSON, 0, len(groups))
	for _, g := range groups {
		sort.Slice(g.durs, func(i, j int) bool { return g.durs[i] < g.durs[j] })
		items = append(items, perfToolJSON{
			ToolName: g.name, Count: g.count, TotalMs: g.total,
			P50Ms: percentile(g.durs, 0.5), P90Ms: percentile(g.durs, 0.9),
			MaxMs: g.max, Errors: g.errors,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].TotalMs != items[j].TotalMs {
			return items[i].TotalMs > items[j].TotalMs
		}
		return items[i].ToolName < items[j].ToolName
	})
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "tools": items})
}

// ---------- 端点：请求速度折线（usage 页速度卡；2026-11-25 v2 按模型） ----------

// speedBucketJSON 是速度曲线单桶：ts=桶中点 ms、v=桶内均速 tok/s（round1）、
// n=桶内有效请求数。空桶不存在（前端 time 轴 connectNulls 跨小空档连線）。
type speedBucketJSON struct {
	Ts int64   `json:"ts"`
	V  float64 `json:"v"`
	N  int     `json:"n"`
}

// speedHourJSON 是单模型单小时聚合（前端悬停小时详情数据源；h=本地小时
// 起点 ms，前端只回显禁二次推导时区）。
type speedHourJSON struct {
	H   int64   `json:"h"`
	N   int64   `json:"n"`
	Avg float64 `json:"avg"`
	Max float64 `json:"max"`
	Min float64 `json:"min"`
}

// speedSeriesJSON 是单模型速度曲线（points 桶曲线+hours 小时聚合）。
type speedSeriesJSON struct {
	Model  string            `json:"model"`
	Points []speedBucketJSON `json:"points"`
	Hours  []speedHourJSON   `json:"hours"`
}

// speedMaxBuckets 是速度曲线服务端桶数上限：窗口超 800s 时桶宽=span/800
// 向上取整到整秒（「大概曲线」契约）；≤800s 桶宽=1s=逐秒采样（sampled=
// false）。speedMaxModels 是按请求数降序保留的模型数上限。缺省/倒置回退窗
// 2026-11-25 起 24h（用户拍板「不要跨度太大」，卡片自带窗口档）。
const (
	speedMaxBuckets      = 800
	speedMaxModels       = 8
	speedDefaultWindowMs = int64(24 * 3600 * 1000)
)

// handleUsageSpeed 是 GET /api/usage/speed?from=<ms>&to=<ms>（usage 页
// 速度折线卡数据源，2026-11-25 v2 按模型分线）。响应形状：
// {from,to,bucket_ms,sampled,models[],series:[{model,points[{ts,v,n}],
// hours[{h,n,avg,max,min}]}],models_omitted}。参数钳制（沿袭选钳制不选
// 400）：from/to 非法（非数字/负值；from=0 合法=全部）回落缺省（to=now、
// from=to−24h）；from≥to 回落同。响应回显 from/to/bucket_ms（前端据此
// 展示粒度）。库打不开 503、查询失败 500（同 perf 族口径）。
func (a *API) handleUsageSpeed(w http.ResponseWriter, r *http.Request) {
	st, err := a.latencyStore()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	q := r.URL.Query()
	to := time.Now().UnixMilli()
	if v := q.Get("to"); v != "" {
		if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n > 0 {
			to = n
		}
	}
	from := to - speedDefaultWindowMs
	if v := q.Get("from"); v != "" {
		if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n >= 0 {
			from = n
		}
	}
	if from >= to {
		from = to - speedDefaultWindowMs
	}
	// 桶宽：span/800 向上取整到整秒，下限 1s。
	bucketMs := (to - from + speedMaxBuckets*1000 - 1) / (speedMaxBuckets * 1000) * 1000
	if bucketMs < 1000 {
		bucketMs = 1000
	}
	ss, omitted, err := st.SpeedSeries(from, to, bucketMs, speedMaxModels)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	models := make([]string, len(ss))
	series := make([]speedSeriesJSON, len(ss))
	for i, s := range ss {
		models[i] = s.Model
		pts := make([]speedBucketJSON, len(s.Points))
		for j, p := range s.Points {
			pts[j] = speedBucketJSON{Ts: p.Ts, V: p.V, N: p.N}
		}
		hs := make([]speedHourJSON, len(s.Hours))
		for j, h := range s.Hours {
			hs[j] = speedHourJSON{H: h.Hour, N: h.N, Avg: h.Avg, Max: h.Max, Min: h.Min}
		}
		series[i] = speedSeriesJSON{Model: s.Model, Points: pts, Hours: hs}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from": from, "to": to,
		"bucket_ms": bucketMs, "sampled": bucketMs > 1000,
		"models": models, "series": series, "models_omitted": omitted})
}
