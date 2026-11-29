// usage_live.go 实现 GET /api/usage/live（悬浮速率数据源，2026-10-11；
// 2026-10-12 C1 焦点升级）：「焦点会话」+ 最近 8 条完成主回合速率快照。
// 焦点三档推导（每请求，fail-open）：pinned（input_history 新鲜，限主会话）
// → live（part 活写扫描，子代理归并到根）→ fallback（最新完成行所属会话）。
// 口径铁律（计划领域致命项 1）：model_usage 行完成时才落库——「实时」=
// part/input_history 焦点信号 + 最近回合滚动，非逐字流式；
// tok_s = output_tokens / ((completed_at-first_token_at)/1000)。
// fail-open：旧版 ZCode db 缺列/缺信号表（session_entry/part/message/
// input_history）一律逐级回退；db 打开失败→200+available=false
// （前端显示 offline），禁 500。
package httpapi

import (
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zb/internal/analyze"
)

// usageActiveWindowMs 是 active 的回退窗口：无实时信号（part/message 查询
// 失败或表缺失）时，最新回合 completed_at 距今小于该值视为活跃（旧语义；
// 有数据但超窗=idle，fetch 失败=offline 前端判定）。
const usageActiveWindowMs = 30000

// usageLiveRealtimeActiveMs 是 active 的实时信号窗口（C1）：焦点会话
// part 扫描 ts / message 最新 time_updated / latest.completed_at 三者最大
// 值距今 ≤15s → active（part 逐秒更新=最强实时活跃信号）。
const usageLiveRealtimeActiveMs = 15000

// usagePinnedWindowMs 是 pinned 焦点窗口（C1）：最近一条 input_history 距
// now ≤15min 视为「用户刚发送/留言」，优先于 part 扫描（覆盖流式期）。
const usagePinnedWindowMs = 15 * 60 * 1000

// usageLiveRequiredCols 是查询依赖的最小列集（PRAGMA 探测，缺一即
// available=false——老版 ZCode schema 无这些列）。清单=usageLiveBaseSQL 文本
// 无条件引用的全部列：WHERE 过滤（agent/query_source/status/first_token_at/
// completed_at）、SELECT 的 model_id/input_tokens/output_tokens、ORDER BY 的
// started_at。2026-11-26 补齐后五项（model_id/input_tokens/output_tokens/
// started_at/status）——此前缺这些列时端点把裸 SQL 错误（no such column）当
// reason 丢给前端，现在走本清单的可读降级（「model_usage 缺列: <列名>」）。
// 前四项顺序即旧 reason 文案，勿调。
// 可选列不在此列（缺则按表达式 NULL fail-open）：session_id/provider_id/
// variant，以及 perf 列 time_to_first_token_ms（缺则 ttft 恒 0）、
// cache_read_input_tokens（缺则 cache 两字段 null）。
var usageLiveRequiredCols = []string{"first_token_at", "completed_at", "query_source", "agent",
	"model_id", "input_tokens", "output_tokens", "started_at", "status"}

// usageLiveCacheTTLMs 是 /api/usage/live DB 派生部分的进程内缓存窗。
// Why 1500ms：消费端以 500ms 级轮询本端点，速率快照本身是回合粒度（非逐字
// 流式），秒级陈旧对展示无损；而热路径每请求 sql.Open+Close、4+ 次
// PRAGMA 探测、pinnedFocus 对 input_history 全表 GROUP BY、
// subagentParentMap 对 session 全表扫描——ZCode 源库实测 2.72GB，这些
// 聚合随历史增长恶化，TTL 缓存把 DB 开销摊到 ~1/3 轮询请求。
const usageLiveCacheTTLMs = 1500

// usageLiveCacheEntry 是一个缓存键下的 DB 派生快照。data 不含 quota 键——
// quota 门控与取值在缓存壳锁外每请求执行（quotaClient 自有 TTL/单飞/
// stale-while-revalidate，语义不受本缓存影响）；latest 可为 null 的契约
// 由 map 原样保留（null latest 快照 1.5s 可接受）。
type usageLiveCacheEntry struct {
	data     map[string]any
	provider string // 焦点 provider（quota 门控输入，随快照缓存）
	atMs     int64  // 写入时刻（usageLiveNowMs 时钟域）
}

var (
	// usageLiveMu 保护 usageLiveEntries；过期刷新（含 DB 查询）全程持锁=
	// 最简单的单飞：并发请求阻塞等新结果而非回旧值（免 per-key 在飞状态；
	// 单客户端 500ms 级轮询下刷新期至多积压数个请求，均得新快照）。
	usageLiveMu      sync.Mutex
	usageLiveEntries = map[string]*usageLiveCacheEntry{}
	// usageLiveNowMs 是 TTL 时钟 seam：生产恒 time.Now().UnixMilli，测试
	// 注入假钟推进 TTL（禁真等 1.5s）。包级单例——改写它的测试禁 Parallel。
	usageLiveNowMs = time.Now().UnixMilli
	// usageLiveDBFetches 计数穿透到 DB 层的刷新次数（测试断言「TTL 内第
	// 二次请求不重开 DB」；生产仅原子加，零行为影响）。
	usageLiveDBFetches atomic.Int64
)

// usageLiveSample 是 latest/recent 共用行形状（契约见 task/2026-10-11 计划）。
// ctx_tokens=input_tokens（已含 cache_read，会话口径不变量）；
// duration_ms=completed_at-first_token_at（流式总时长，与 tok_s 同分母）。
// C1 cache 两字段：cache 列缺失→两者 null（老 ZCode 兼容，不降级
// available）；input=0 仅 cache_hit_pct null（除零守卫）。
type usageLiveSample struct {
	Model           string   `json:"model"`
	Agent           string   `json:"agent"`
	TokS            float64  `json:"tok_s"`
	TTFTMs          int64    `json:"ttft_ms"`
	OutTokens       int64    `json:"out_tokens"`
	CtxTokens       int64    `json:"ctx_tokens"`
	DurationMs      int64    `json:"duration_ms"`
	CompletedAt     int64    `json:"completed_at"`
	CacheReadTokens *int64   `json:"cache_read_tokens"`
	CacheHitPct     *float64 `json:"cache_hit_pct"`
}

// usageLiveSession 是焦点会话回显（C1）：id/title 沿用，模型/思考/provider
// 来自 session_entry 的 runtime/model_selection 解析（focusModelSelection），
// 缺失逐级回退 latest（model→model_id / provider→provider_id /
// thinking→variant），再缺空串（老 schema 禁 500）。title 查 session 表，
// 行缺失/表缺 title 列→null（仿 analyze.loadSessionMeta 容错）。
// C3（2026-10-12）：CacheHitAvgPct=会话累计平均缓存命中率（ZCode 编辑框
// 「上下文容量」面板 chat.contextUsage.cacheHitRate 同口径，见下方 helper）。
type usageLiveSession struct {
	ID       string  `json:"id"`
	Title    *string `json:"title"`
	Model    string  `json:"model"`
	Provider string  `json:"provider"`
	Thinking string  `json:"thinking"`
	// CacheHitAvgPct=round(100*Σcache_read/Σinput, 1)（仅 status='completed'
	// 且 input>0 行累计）；无有效行/cache 列缺失（老 schema）/查询失败→null
	// （fail-open，前端显示 "--"，不降级 available）。
	CacheHitAvgPct *float64 `json:"cache_hit_avg_pct"`
}

// usageLiveRow 是扫描中间形状：SessionID 供焦点会话判定；ProviderID/
// Variant 供 session 字段回退链——三者不进 JSON（latest/recent 只序列化
// 内嵌的 usageLiveSample）。
type usageLiveRow struct {
	usageLiveSample
	SessionID  sql.NullString
	ProviderID string
	Variant    string
}

// handleUsageLive 是 GET /api/usage/live（GET 随全局中间件免鉴权）。
// CORS 开放（Access-Control-Allow-Origin: *）：statusbar 注入 JS 在 ZCode
// Electron 页面内，其 origin 不定（file://→null / 自定义协议），不开 CORS 则
// 前端 fetch 恒被拦退化 offline。安全性论证：本机回环 only（serve 绑
// 127.0.0.1）+GET 只读零副作用+数据为用量统计非凭据（zb.token 等敏感
// 面不在此列），CSRF/泄露面可接受；禁把此头扩散到其他 /api/ 路由。
func (a *API) handleUsageLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": a.usageLive()})
}

// usageLive 查询焦点会话快照：DB 派生部分走进程内短 TTL 缓存（Why 见
// usageLiveCacheTTLMs）；任何失败降级 available=false（fail-open，前端侧
// offline 态），绝不 500。
// 缓存 key=a.zcodeDB：当前端点零请求参数、焦点会话由该库派生，db 路径
// 即完整区分请求形态（多 API 实例/测试多 fixture 天然不串）；未来引入
// 请求参数时 key 必须并入。失败结果（available=false）不缓存——db 恢复
// 后下一请求立即自愈，无陈旧失败窗口（fail-open 语义保持）。
func (a *API) usageLive() map[string]any {
	usageLiveMu.Lock()
	if e, ok := usageLiveEntries[a.zcodeDB]; ok && usageLiveNowMs()-e.atMs < usageLiveCacheTTLMs {
		data, provider := e.data, e.provider
		usageLiveMu.Unlock()
		return a.usageLiveWithQuota(data, provider)
	}
	usageLiveDBFetches.Add(1)
	data, provider, ok := a.usageLiveDB()
	if ok {
		usageLiveEntries[a.zcodeDB] = &usageLiveCacheEntry{
			data: data, provider: provider, atMs: usageLiveNowMs()}
	}
	usageLiveMu.Unlock()
	if !ok {
		return data // fail-open 响应（仅 available+reason 两键），不缓存不附 quota
	}
	return a.usageLiveWithQuota(data, provider)
}

// usageLiveWithQuota 给 DB 派生快照附加 quota 键：浅拷贝禁原位写（快照
// map 跨请求共享）；门控与 Fetch 每请求执行且在 usageLiveMu 锁外——
// quotaClient 自身缓存/单飞语义零改动。
func (a *API) usageLiveWithQuota(data map[string]any, focusProvider string) map[string]any {
	out := make(map[string]any, len(data)+1)
	for k, v := range data {
		out[k] = v
	}
	quota := quotaResult{Available: false}
	if a.quota != nil && isBigmodelProvider(focusProvider) {
		quota = a.quota.Fetch()
	}
	out["quota"] = quota
	return out
}

// usageLiveDB 直查 ZCode db 装配焦点快照（缓存 miss/过期时由 usageLive
// 持锁调用=单飞；C1 焦点三档推导 pinned→live→fallback）。返回 data、
// 焦点 provider（quota 门控输入）与 cacheable（available=false 的
// fail-open 响应不可缓存）。
func (a *API) usageLiveDB() (map[string]any, string, bool) {
	unavail := func(reason string) (map[string]any, string, bool) {
		return map[string]any{"available": false, "reason": reason}, "", false
	}
	if a.zcodeDB == "" {
		return unavail("ZCode db 路径未配置")
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB))
	if err != nil {
		return unavail("打开 ZCode db: " + err.Error())
	}
	defer db.Close()

	cols, err := probeTableCols(db, "model_usage")
	if err != nil {
		return unavail("探测 model_usage 列: " + err.Error())
	}
	var missing []string
	for _, c := range usageLiveRequiredCols {
		if !cols[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return unavail("model_usage 缺列: " + strings.Join(missing, ","))
	}
	// 可选列 fail-open（表达式来自内部布尔，无注入面）：ttft 缺→0；
	// cache/session/provider/variant 列缺→行内空值（老 ZCode 兼容，不降级
	// available；provider/variant 仅供 session 字段回退链，不进 JSON）。
	ttftExpr := "NULL"
	if cols["time_to_first_token_ms"] {
		ttftExpr = "time_to_first_token_ms"
	}
	cacheExpr := "NULL"
	if cols["cache_read_input_tokens"] {
		cacheExpr = "cache_read_input_tokens"
	}
	sessExpr := "NULL"
	if cols["session_id"] {
		sessExpr = "session_id"
	}
	providerExpr := "NULL"
	if cols["provider_id"] {
		providerExpr = "provider_id"
	}
	variantExpr := "NULL"
	if cols["variant"] {
		variantExpr = "variant"
	}
	baseQ := usageLiveBaseSQL(sessExpr, providerExpr, variantExpr, ttftExpr, cacheExpr)

	// 焦点三档（契约·A）：pinned/live 由信号表推导；均未命中→fallback
	// （现行为：最新 main_turn 完成行所属会话）。P2-2：model_usage 无
	// session_id 列（老 schema）时会话限定查询不可用——跳过全部焦点装配，
	// 输出无焦点 200（session/latest=null、recent=[]），禁整端点降级
	// available=false（信号表存在时 pinned/live 会推出焦点、查询即报错）。
	var focusID string
	var partTS int64
	var orphanRow *usageLiveRow // fallback 行无 session_id（旧库异常行）的退化形态
	if cols["session_id"] {
		parentMap := subagentParentMap(db)
		focusID, partTS = deriveFocusSession(db, parentMap)
		if focusID == "" {
			rows, err := db.Query(baseQ + " ORDER BY started_at DESC LIMIT 1")
			if err != nil {
				return unavail("查询 model_usage: " + err.Error())
			}
			focus, err := scanLiveRows(rows)
			if err != nil {
				return unavail("读 model_usage 行: " + err.Error())
			}
			if len(focus) > 0 {
				if sid := focus[0].SessionID; sid.Valid && sid.String != "" {
					focusID = sid.String
				} else {
					// 最新行无 session_id：焦点会话缺失，latest 退化为该行、
					// recent 仅含它（旧行为，不回退全表——recent 语义限定会话）。
					orphanRow = &focus[0]
				}
			}
		}
	}

	var latest any // nil → JSON null（焦点会话无完成回合）
	var recent []usageLiveSample
	var session any // nil → JSON null（无焦点会话）
	var focusProvider string
	var focusLatest *usageLiveRow
	if focusID != "" {
		// latest/recent 同条件限定焦点会话：一次 LIMIT 8（首条即 latest，
		// 语义等价分别 LIMIT 1/LIMIT 8）；焦点无完成行→双空（latest=null/
		// recent=[]，前端占位契约）。
		rows, err := db.Query(baseQ+usageLiveSidPred+" ORDER BY started_at DESC LIMIT 8", focusID)
		if err != nil {
			return unavail("查询焦点会话行: " + err.Error())
		}
		inSession, err := scanLiveRows(rows)
		if err != nil {
			return unavail("读焦点会话行: " + err.Error())
		}
		if len(inSession) > 0 {
			focusLatest = &inSession[0]
			latest = focusLatest.usageLiveSample
			recent = make([]usageLiveSample, 0, len(inSession))
			for _, r := range inSession {
				recent = append(recent, r.usageLiveSample)
			}
		}
		// 模型/思考/provider：session_entry 单一实时来源，解析失败/
		// 表缺失逐级回退 latest（model_id/provider_id/variant），再缺空串。
		model, provider, thinking := focusModelSelection(db, focusID)
		if focusLatest != nil {
			if model == "" {
				model = focusLatest.Model
			}
			if provider == "" {
				provider = focusLatest.ProviderID
			}
			if thinking == "" {
				thinking = focusLatest.Variant
			}
		}
		focusProvider = provider
		session = usageLiveSession{ID: focusID, Title: sessionTitle(db, focusID),
			Model: model, Provider: provider, Thinking: thinking,
			// C3：仅 cache 列存在时才查（缺列→null，见 helper 注释）；查询
			// 失败 fail-open→null，不影响主数据路径。
			CacheHitAvgPct: sessionCacheHitAvg(db, focusID, cols["cache_read_input_tokens"])}
	} else if orphanRow != nil {
		latest = orphanRow.usageLiveSample
		recent = []usageLiveSample{orphanRow.usageLiveSample}
	}
	if recent == nil {
		recent = []usageLiveSample{} // JSON 输出 [] 而非 null
	}

	// active：实时信号（part 扫描 ts / 焦点 message 最新 time_updated）与
	// latest.completed_at 取最大，≤15s 为活跃；无实时信号（表缺失/查询
	// 失败/老库）回退旧语义 completed_at ≤30s。
	completedAt := int64(0)
	if focusLatest != nil {
		completedAt = focusLatest.CompletedAt
	} else if orphanRow != nil {
		completedAt = orphanRow.CompletedAt
	}
	realtimeTS := partTS
	if focusID != "" {
		if ts, ok := latestMessageTS(db, focusID); ok && ts > realtimeTS {
			realtimeTS = ts
		}
	}
	nowMs := time.Now().UnixMilli()
	active := false
	if realtimeTS > 0 {
		base := realtimeTS
		if completedAt > base {
			base = completedAt
		}
		if diff := nowMs - base; diff >= 0 && diff < usageLiveRealtimeActiveMs {
			active = true
		}
	} else if completedAt > 0 {
		if diff := nowMs - completedAt; diff >= 0 && diff < usageActiveWindowMs {
			active = true
		}
	}

	data := map[string]any{
		"available": true, "active": active, "session": session,
		"latest": latest, "recent": recent,
	}
	// quota 门控（领域致命项 2：额度宁可隐藏禁错显）移至 usageLiveWithQuota
	// （缓存壳锁外每请求执行）：仅焦点 provider 含 "bigmodel"（大小写不
	// 敏感）才发起上游；空串/其他 provider 恒 available=false 且零网络。
	// a.quota 由 New 兜底构造恒非 nil，判空仅防御。
	return data, focusProvider, true
}

// usageLiveBaseSQL 拼 baseQ——「最新/最近完成主回合行」查询的单一文本来源
// （列序=scanLiveRows 依赖，禁调；WHERE 过滤=口径铁律）。抽出为函数只为
// statusbarSummaryBySID 与查询对拍测试复用同一文本，调用方仍只传 PRAGMA
// 探测出的列表达式（可选列缺列传 "NULL"）。
func usageLiveBaseSQL(sessExpr, providerExpr, variantExpr, ttftExpr, cacheExpr string) string {
	return "SELECT " + sessExpr + ", model_id, " + providerExpr + ", " + variantExpr +
		`, agent, output_tokens, input_tokens, ` + ttftExpr + ", " + cacheExpr + `,
		completed_at - first_token_at AS stream_ms, completed_at
		FROM model_usage
		WHERE agent='zcode-agent' AND query_source='main_turn' AND status='completed'
		  AND completed_at IS NOT NULL AND first_token_at IS NOT NULL`
}

// usageLiveSidPred 是 baseQ 之后的会话限定谓词（焦点会话行查询与状态条 sid
// 查询共用，2026-11-26 C3）。rowid-IN 形态=先用 (session_id,turn_id) 索引取
// 本会话行 rowid、再按 rowid 回表套 baseQ 过滤；结果集与旧谓词
// " AND session_id = ?" 逐行相同（rowid 唯一、子查询即同一等值条件），只有
// 计划不同：旧形态下规划器在无统计信息的库上误选 query_source 索引，每次
// 扫全部 main_turn 行再排序（真实库实测单次 69~149ms，状态条 1s 轮询）；
// 新形态成本只随本会话行数增长（同库实测 ≤1.6ms）。
// 前提与边界：model_usage 是 rowid 表（ZCode 库 id TEXT 主键，实测有
// rowid）；started_at 并列行的先后新旧两者都由计划决定（同会话同毫秒两个
// 请求实际不出现，对拍夹具不造并列）。
const usageLiveSidPred = " AND rowid IN (SELECT rowid FROM model_usage WHERE session_id = ?)"

// sessionCacheHitAvg 计算焦点会话累计平均缓存命中率（C3，2026-10-12）：与
// ZCode 编辑框「上下文容量」面板同口径（面板 chat.contextUsage.cacheHitRate
// =「平均缓存命中率」，数据形状 hitRateRequestCount/totalInputTokens/
// totalCacheReadTokens/hitRate）——pct=100*Σcache_read/Σinput，跨会话全部
// 已完成请求累计，非最新单回合（latest.cache_hit_pct 是单回合口径，勿混）。
// input=0 行并进 WHERE（不进分母也不计 cache_read，与面板请求计数口径一致）。
// hasCache=false（老 schema 无 cache 列）→ 零查询直接 null；查询失败/
// Σinput=0→null（fail-open，前端显示 "--"，不降级 available）。
func sessionCacheHitAvg(db *sql.DB, sid string, hasCache bool) *float64 {
	if sid == "" || !hasCache {
		return nil
	}
	var sumIn, sumCr int64
	if err := db.QueryRow(`SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(cache_read_input_tokens),0)
		FROM model_usage WHERE session_id = ? AND status = 'completed' AND input_tokens > 0`,
		sid).Scan(&sumIn, &sumCr); err != nil || sumIn <= 0 {
		return nil
	}
	pct := math.Round(float64(sumCr)/float64(sumIn)*1000) / 10
	return &pct
}

// deriveFocusSession 按 pinned→live 推导焦点会话 id（fallback 在调用侧——
// 需复用 baseQ）；返回焦点 id（""=信号表均未命中）与实时 part ts（焦点会话
// 在 part 窗内的最新 time_updated，0=窗内无该会话行）。part 扫描无条件
// 执行：pinned 命中（用户刚发送）后的长流式期同样需要逐秒级 part 信号，
// 否则 active 只剩 message 粒度（~80s）→ 流式中状态点误示 idle（P1）。
func deriveFocusSession(db *sql.DB, parentMap map[string]string) (string, int64) {
	liveID, liveTS, tsByRoot := scanPartWindow(db, parentMap)
	if sid, ok := pinnedFocus(db); ok {
		return sid, tsByRoot[sid]
	}
	if liveID != "" {
		return liveID, liveTS
	}
	return "", 0
}

// pinnedFocus 查 input_history 最近用户输入（按会话取 MAX(time_created)
// 排序取首；契约·A SQL）。parent_id 列缺失（老 schema）→跳过主会话约束；
// 表/列缺失或最新行超 15min 窗口→未命中（fail-open 转 live）。
func pinnedFocus(db *sql.DB) (string, bool) {
	cols, err := probeTableCols(db, "input_history")
	if err != nil || !cols["session_id"] || !cols["time_created"] {
		return "", false
	}
	q := "SELECT session_id, MAX(time_created) FROM input_history"
	if sCols, err := probeTableCols(db, "session"); err == nil && sCols["parent_id"] {
		q += " WHERE session_id IN (SELECT id FROM session WHERE parent_id IS NULL)"
	}
	q += " GROUP BY session_id ORDER BY 2 DESC LIMIT 1"
	var sid sql.NullString
	var ts sql.NullInt64
	if err := db.QueryRow(q).Scan(&sid, &ts); err != nil ||
		!sid.Valid || sid.String == "" || !ts.Valid {
		return "", false
	}
	if time.Now().UnixMilli()-ts.Int64 > usagePinnedWindowMs {
		return "", false
	}
	return sid.String, true
}

// scanPartWindow 单次扫 part 最近 400 行（rowid DESC，新→旧；大表只准此
// 形态访问），累计各焦点根（子代理归并 ≤3 层）的最新 part ts 并取 live
// 焦点（首行根——新→旧首个命中即最新活跃会话）。tsByRoot 首见即最新，
// 再取 max 防 NULL time_updated 行遮蔽后续有效值；禁新增按会话聚合查询。
func scanPartWindow(db *sql.DB, parentMap map[string]string) (liveID string, liveTS int64, tsByRoot map[string]int64) {
	tsByRoot = map[string]int64{}
	rows, err := db.Query("SELECT session_id, time_updated FROM part ORDER BY rowid DESC LIMIT 400")
	if err != nil {
		return "", 0, tsByRoot
	}
	defer rows.Close()
	for rows.Next() {
		var sid sql.NullString
		var ts sql.NullInt64
		if err := rows.Scan(&sid, &ts); err != nil {
			return liveID, liveTS, tsByRoot
		}
		if !sid.Valid || sid.String == "" {
			continue
		}
		var partTS int64
		if ts.Valid {
			partTS = ts.Int64
		}
		root := focusRoot(sid.String, parentMap)
		if cur, ok := tsByRoot[root]; !ok || partTS > cur {
			tsByRoot[root] = partTS
		}
		if liveID == "" {
			liveID, liveTS = root, partTS
		}
	}
	if rows.Err() != nil {
		return liveID, liveTS, tsByRoot
	}
	return liveID, liveTS, tsByRoot
}

// subagentParentMap 建子代理会话→父会话映射（session 表 parent_id 非空
// 行）；表/列缺失→nil（归并退化为按原 id，fail-open）。
func subagentParentMap(db *sql.DB) map[string]string {
	rows, err := db.Query("SELECT id, parent_id FROM session WHERE parent_id IS NOT NULL")
	if err != nil {
		return nil
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var id string
		var pid sql.NullString
		if err := rows.Scan(&id, &pid); err != nil {
			return nil
		}
		if pid.Valid && pid.String != "" {
			m[id] = pid.String
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return m
}

// focusRoot 沿 parent 链上溯焦点根（≤3 层；链断裂/未登记会话按当前节点，
// 契约「映射不可达时按原 id」）。实测子代理链 1 层，上限为防御。
func focusRoot(sid string, parentMap map[string]string) string {
	root := sid
	for i := 0; i < 3; i++ {
		parent, ok := parentMap[root]
		if !ok {
			break
		}
		root = parent
	}
	return root
}

// latestMessageTS 查焦点会话最新 message 行 time_updated（active 实时信号
// 之一，消息边界粒度）；表缺失/查询失败→ok=false（回退 completed_at 语义）。
func latestMessageTS(db *sql.DB, sid string) (int64, bool) {
	var ts sql.NullInt64
	if err := db.QueryRow(
		"SELECT time_updated FROM message WHERE session_id = ? AND time_updated IS NOT NULL ORDER BY rowid DESC LIMIT 1",
		sid).Scan(&ts); err != nil || !ts.Valid {
		return 0, false
	}
	return ts.Int64, true
}

// focusModelSelection 解析焦点会话 runtime/model_selection 行 data JSON 的
// modelSelection（modelId/providerId/options.reasoningLevel——M1 实测单一
// 实时来源）；表缺失/行缺失/解析失败→全空串（调用侧逐级回退 latest）。
func focusModelSelection(db *sql.DB, sid string) (model, provider, thinking string) {
	var data string
	if err := db.QueryRow(
		"SELECT data FROM session_entry WHERE session_id = ? AND type = 'runtime/model_selection' LIMIT 1",
		sid).Scan(&data); err != nil {
		return "", "", ""
	}
	var raw struct {
		ModelSelection struct {
			ProviderID string `json:"providerId"`
			ModelID    string `json:"modelId"`
			Options    struct {
				ReasoningLevel string `json:"reasoningLevel"`
			} `json:"options"`
		} `json:"modelSelection"`
	}
	if err := json.Unmarshal([]byte(data), &raw); err != nil {
		return "", "", ""
	}
	return raw.ModelSelection.ModelID, raw.ModelSelection.ProviderID,
		raw.ModelSelection.Options.ReasoningLevel
}

// isBigmodelProvider 是 quota 门控判定（大小写不敏感子串，覆盖
// builtin:bigmodel-coding-plan / account:bigmodel-* 家族）。
func isBigmodelProvider(provider string) bool {
	return strings.Contains(strings.ToLower(provider), "bigmodel")
}

// scanLiveRows 扫描 usage 行集（列序见 baseQ）并换算派生字段；负责关闭 rows。
func scanLiveRows(rows *sql.Rows) ([]usageLiveRow, error) {
	defer rows.Close()
	var out []usageLiveRow
	for rows.Next() {
		var r usageLiveRow
		var ttft, streamMs, cacheRead sql.NullInt64
		var provider, variant sql.NullString
		if err := rows.Scan(&r.SessionID, &r.Model, &provider, &variant, &r.Agent,
			&r.OutTokens, &r.CtxTokens, &ttft, &cacheRead, &streamMs, &r.CompletedAt); err != nil {
			return nil, err
		}
		r.ProviderID = provider.String
		r.Variant = variant.String
		if ttft.Valid {
			r.TTFTMs = ttft.Int64
		}
		if cacheRead.Valid {
			cr := cacheRead.Int64
			r.CacheReadTokens = &cr
			// cache_hit_pct = cache_read/input_tokens*100 保留 1 位；input=0
			// → null（除零守卫；input 口径含 cache_read）。
			if r.CtxTokens > 0 {
				pct := math.Round(float64(cr)/float64(r.CtxTokens)*1000) / 10
				r.CacheHitPct = &pct
			}
		}
		if streamMs.Valid && streamMs.Int64 > 0 {
			r.DurationMs = streamMs.Int64
			// 保留 1 位小数（契约）；同毫秒完成（stream<=0）不冒充速率。
			r.TokS = math.Round(float64(r.OutTokens)/(float64(streamMs.Int64)/1000)*10) / 10
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sessionTitle 查焦点会话标题；session 表缺失（PRAGMA 空集）/缺 title 列/
// 行缺失/查询失败一律 null，fail-open 不影响主数据路径（仿 loadSessionMeta）。
func sessionTitle(db *sql.DB, id string) *string {
	cols, err := probeTableCols(db, "session")
	if err != nil || !cols["title"] {
		return nil
	}
	var title sql.NullString
	if err := db.QueryRow("SELECT title FROM session WHERE id = ?", id).Scan(&title); err != nil || !title.Valid {
		return nil
	}
	t := title.String
	return &t
}

// probeTableCols 返回表的现存列名集合（表名来自内部白名单，同
// analyze.modelUsagePerfCols 的探测语义，此处返回全集合供多列判定）。
func probeTableCols(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
