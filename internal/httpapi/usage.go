// usage.go 实现 GET /api/usage?days=N|all（/usage 页数据源，只读无需
// token，契约 v2）：以 usage_snapshot 为聚合源，产出逐日四维度序列、
// 每模型四维度分布（不截断）、总计与 top 会话 top10。
//   - days[] 各行附 models[]（v3 日×模型输入矩阵；v4.1 扩为 {model,in,
//     out,cache_read} 三段真实聚合——按模型日期轴数据源；旧快照行为空，
//     前端回退窗口占比推算）；
//   - days=all 为全期（usage_snapshot 全部日期跨度）；数字 N 取近 N 天
//     （上限 366；缺省 30）。days 升序；models 按总量降序；
//   - top_sessions 从 session_cache 按 tokens 降序，title/model/峰值/
//     请求数从窗口内 daily_report.top5_sessions 回填（session_cache 无
//     这些列），anomalies 原样输出 analyze.Anomaly 数组（{type,count}）；
//   - off_peak/non_off_peak 两节（2026-10-21）：闲时任务窗口聚合与 totals
//     差集，zcodeDB 未配置/查询失败整节省略（usage_offpeak.go）；
//   - token 数值原样输出（int64），K/M/B 格式化在前端做。
package httpapi

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"zb/internal/analyze"
	"zb/internal/pricing"
)

const (
	defaultUsageDays  = 30  // days 缺省值
	maxUsageDays      = 366 // days 数字上限（days=all 是全期主路径，N 上限放宽）
	topUsageSessionsN = 10  // top 会话条数
	// allRangeLowerBound 是 days=all 的日期下界（字典序小于任何合法日期，
	// 复用 ReadUsageSnapshotsRange 拉全量后在 Go 侧求最早日——避免给
	// store 加仅此处使用的查询函数）。
	allRangeLowerBound = "0000-00-00"
)

// DayModelRef 是 usageDay.models 一个元素：该日该模型的三段用量（真实
// 日×模型矩阵，前端按日堆叠柱直分段+按模型日期轴每日三段；in 已含
// cache_read）。v4.1 起 in/out/cache_read 同源直出 ReadDayModelMatrix 的
// SQL 聚合（usage_snapshot 建表即有 tok_out/cache_read 列，无缺列回退
// 口径——禁一半真一半推算）。缺日补零行与旧快照无矩阵时整字段省略
// （omitempty），前端回退占比推算。
type DayModelRef struct {
	Model     string `json:"model"`
	In        int64  `json:"in"`
	Out       int64  `json:"out"`
	CacheRead int64  `json:"cache_read"`
}

// usageDay 是 days 一行：该日聚合（主/子 in/out、cache 读写、推理、幻影
// 请求数；历史快照行迁移前列值 0）。
type usageDay struct {
	Date       string        `json:"date"`
	MainIn     int64         `json:"main_in"`
	MainOut    int64         `json:"main_out"`
	SubIn      int64         `json:"sub_in"`
	SubOut     int64         `json:"sub_out"`
	CacheRead  int64         `json:"cache_read"`
	CacheWrite int64         `json:"cache_write"`
	Reasoning  int64         `json:"reasoning"`
	Phantom    int64         `json:"phantom"`
	Models     []DayModelRef `json:"models,omitempty"`
}

// usageModel 是 models 一行（契约 v2：四维度不截断，UI 自取排序；
// 形状=analyze.ModelAgg，值自 usage_snapshot 聚合——同真实口径）。
type usageModel struct {
	Model      string `json:"model"`
	In         int64  `json:"in"`
	Out        int64  `json:"out"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	Sessions   int    `json:"sessions"`
}

// usageTotals 是窗口总计（sessions=distinct 会话数，phantom_sessions=
// 有幻影请求的会话数，days=窗口天数）。
type usageTotals struct {
	MainIn          int64 `json:"main_in"`
	MainOut         int64 `json:"main_out"`
	SubIn           int64 `json:"sub_in"`
	SubOut          int64 `json:"sub_out"`
	CacheRead       int64 `json:"cache_read"`
	CacheWrite      int64 `json:"cache_write"`
	Reasoning       int64 `json:"reasoning"`
	Sessions        int   `json:"sessions"`
	PhantomSessions int   `json:"phantom_sessions"`
	Days            int   `json:"days"`
}

// sessionTokensJSON 是 top_sessions/sessions 列表的 tokens 子对象
// （mock.js 契约形状：分项四维度 + 峰值水位 + 真实增量）。
type sessionTokensJSON struct {
	In         int64 `json:"in"`
	Out        int64 `json:"out"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Reasoning  int64 `json:"reasoning"`
	Peak       int64 `json:"peak"`
	NonCache   int64 `json:"non_cache"`
}

// sessionListItemJSON 是 top_sessions 与 /api/sessions 列表共用的行形状
// （anomalies 为 analyze.Anomaly 数组 {type,count,params?}，前端按
// type 渲染徽标、忽略多余字段）。
type sessionListItemJSON struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	AgentKind string `json:"agent_kind"`
	Model     string `json:"model,omitempty"`
	// Directory 是会话工作目录（仅 /api/sessions 日列表注入；top_sessions
	// 来源 SessionBrief 无此数据，omitempty 输出空）。
	Directory string            `json:"directory,omitempty"`
	Tokens    sessionTokensJSON `json:"tokens"`
	Requests  int               `json:"requests"`
	Anomalies []analyze.Anomaly `json:"anomalies"`
}

// briefAcc 是 top_sessions 回填聚合器：窗口内同一会话多天日报合并——
// title/model 取最后活动日，peak 取各天 max，requests 取各天 sum
// （每日日报是单日窗口切片，跨日求和即窗口总量、无重叠双计）。
type briefAcc struct {
	title    string
	model    string
	peak     int64
	nonCache int64
	requests int
	seen     bool
}

func (b *briefAcc) merge(v analyze.SessionBrief) {
	b.seen = true
	if v.Title != "" {
		b.title = v.Title
	}
	if v.Model != "" {
		b.model = v.Model
	}
	if v.PeakInput > b.peak {
		b.peak = v.PeakInput
	}
	if v.NonCacheTotal > b.nonCache {
		b.nonCache = v.NonCacheTotal
	}
	b.requests += v.Requests
}

// handleUsage 是 GET /api/usage?days=30|all：空库返回全空结构（前端渲染
// 空态），不报 404——「还没跑 analyze」是正常态而非错误。
func (a *API) handleUsage(w http.ResponseWriter, r *http.Request) {
	days := defaultUsageDays
	all := false
	if v := r.URL.Query().Get("days"); v != "" {
		if v == "all" {
			all = true
		} else {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "days 须为正整数或 all"})
				return
			}
			if n > maxUsageDays {
				n = maxUsageDays
			}
			days = n
		}
	}

	resp := map[string]any{
		"days":         []usageDay{},
		"models":       []usageModel{},
		"totals":       usageTotals{},
		"top_sessions": []sessionListItemJSON{},
		// cost 缺省空态：无快照=无消耗，priced=true（无模型即无未定价项）。
		"cost": pricing.Cost{Days: []pricing.CostDay{}, Priced: true, UnpricedModels: []string{}},
	}

	latest, ok, err := a.store.LatestUsageDate()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	endT, err := time.ParseInLocation("2006-01-02", latest, time.Local)
	if err != nil { // 防御：表内日期格式破损（正常写入路径恒 YYYY-MM-DD）
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "usage_snapshot 日期非法: " + err.Error()})
		return
	}
	startT := endT.AddDate(0, 0, -(days - 1))
	if all {
		// 全期：下界拉全量行后在 Go 侧求最早日（snapshot 只覆盖 analyze
		// 跑过的日期，全期=min..max 的日历跨度）。
		allRows, err := a.store.ReadUsageSnapshotsRange(allRangeLowerBound, latest)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if len(allRows) == 0 { // 理论不可达（latest 存在即有行），防御
			writeJSON(w, http.StatusOK, resp)
			return
		}
		earliest := allRows[0].Date
		for _, s := range allRows {
			if s.Date < earliest {
				earliest = s.Date
			}
		}
		startT, err = time.ParseInLocation("2006-01-02", earliest, time.Local)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "usage_snapshot 日期非法: " + err.Error()})
			return
		}
	}
	end := endT.Format("2006-01-02")
	start := startT.Format("2006-01-02")

	// 窗口天数：AddDate 日历日迭代计数（比毫秒差除法稳健，不受 DST
	// 边界影响）；骨架预分配后按索引取址——append 扩容会使既存指针失效。
	windowDays := 0
	for d := startT; !d.After(endT); d = d.AddDate(0, 0, 1) {
		windowDays++
	}
	daysOut := make([]usageDay, windowDays)
	dayIdx := make(map[string]*usageDay, windowDays)
	for i := range daysOut {
		daysOut[i].Date = startT.AddDate(0, 0, i).Format("2006-01-02")
		dayIdx[daysOut[i].Date] = &daysOut[i]
	}

	snaps, err := a.store.ReadUsageSnapshotsRange(start, end)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// 日×模型真实矩阵：与 days 同源边界（start/end 即窗口），按 date 分桶
	// 挂载；缺日桶自然无 models（omitempty 省略）。
	matrix, err := a.store.ReadDayModelMatrix(start, end)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	dayModels := make(map[string][]DayModelRef, len(matrix))
	for _, m := range matrix {
		dayModels[m.Date] = append(dayModels[m.Date], DayModelRef{
			Model: m.Model, In: m.TokIn, Out: m.TokOut, CacheRead: m.CacheRead})
	}
	for i := range daysOut {
		if ms := dayModels[daysOut[i].Date]; len(ms) > 0 {
			daysOut[i].Models = ms
		}
	}
	health, err := a.store.ReadSessionHealthRange(startT.Format("2006-01-02"), end)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	briefs, err := a.collectBriefs(start, end)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var tot usageTotals
	models := map[string]*usageModel{}
	modelSess := map[string]map[string]bool{}
	sessTok := map[string]*sessionTokensJSON{} // 每会话分项（top_sessions 用）
	kindBySession := map[string]string{}
	sessions := map[string]bool{}
	phantomSess := map[string]bool{}
	for _, s := range snaps {
		d := dayIdx[s.Date]
		if d == nil {
			continue // 理论不可达（SQL 已按窗口过滤），防御窗口计算回归
		}
		sub := s.AgentKind == "subagent"
		if sub {
			d.SubIn += s.TokIn
			d.SubOut += s.TokOut
			tot.SubIn += s.TokIn
			tot.SubOut += s.TokOut
		} else {
			d.MainIn += s.TokIn
			d.MainOut += s.TokOut
			tot.MainIn += s.TokIn
			tot.MainOut += s.TokOut
		}
		d.CacheRead += s.CacheRead
		d.CacheWrite += s.CacheWrite
		d.Reasoning += s.Reasoning
		d.Phantom += s.Phantom
		tot.CacheRead += s.CacheRead
		tot.CacheWrite += s.CacheWrite
		tot.Reasoning += s.Reasoning
		m := models[s.Model]
		if m == nil {
			m = &usageModel{Model: s.Model}
			models[s.Model] = m
		}
		m.In += s.TokIn
		m.Out += s.TokOut
		m.CacheRead += s.CacheRead
		m.CacheWrite += s.CacheWrite
		if modelSess[s.Model] == nil {
			modelSess[s.Model] = map[string]bool{}
		}
		modelSess[s.Model][s.SessionID] = true
		st := sessTok[s.SessionID]
		if st == nil {
			st = &sessionTokensJSON{}
			sessTok[s.SessionID] = st
		}
		st.In += s.TokIn
		st.Out += s.TokOut
		st.CacheRead += s.CacheRead
		st.CacheWrite += s.CacheWrite
		st.Reasoning += s.Reasoning
		if _, seen := kindBySession[s.SessionID]; !seen {
			kindBySession[s.SessionID] = s.AgentKind
		}
		sessions[s.SessionID] = true
		if s.Phantom > 0 {
			phantomSess[s.SessionID] = true
		}
	}
	tot.Sessions = len(sessions)
	tot.PhantomSessions = len(phantomSess)
	tot.Days = windowDays

	modelsOut := make([]usageModel, 0, len(models))
	for _, m := range models {
		m.Sessions = len(modelSess[m.Model])
		modelsOut = append(modelsOut, *m)
	}
	sort.Slice(modelsOut, func(i, j int) bool {
		a, b := modelsOut[i], modelsOut[j]
		if a.In+a.Out != b.In+b.Out {
			return a.In+a.Out > b.In+b.Out // 总量降序
		}
		return a.Model < b.Model // 同量按名次稳定
	})

	tops := make([]sessionListItemJSON, 0, topUsageSessionsN)
	for i, h := range health { // ReadSessionHealthRange 已按 tokens 降序
		if i >= topUsageSessionsN {
			break
		}
		k := kindBySession[h.SessionID]
		if k == "" {
			k = "main" // session_cache 有而 usage_snapshot 无（防御）：同 /api/report 口径
		}
		item := sessionListItemJSON{
			SessionID: h.SessionID, Title: "", AgentKind: k,
			Tokens:    sessionTokensJSON{}, // snapshot 分项缺省零值
			Anomalies: anomalyList(h.AnomaliesJSON),
		}
		if st := sessTok[h.SessionID]; st != nil {
			item.Tokens = *st
		}
		if b := briefs[h.SessionID]; b != nil {
			item.Title = b.title
			item.Model = b.model
			item.Tokens.Peak = b.peak
			item.Tokens.NonCache = b.nonCache
			item.Requests = b.requests
		}
		tops = append(tops, item)
	}

	resp["days"] = daysOut
	resp["models"] = modelsOut
	resp["totals"] = tot
	resp["top_sessions"] = tops
	// 闲时/非闲时两节（2026-10-21）：zcodeDB 未配置或 tasks-index 查询失败
	// 整节省略（fail-open，前端整块不渲染）；non_off_peak=totals 逐字段差，
	// requests 差集由 ZCode db 窗口全量 COUNT 同源补齐（usage_offpeak.go）。
	if op, winReq, ok := a.usageOffPeakAgg(startT); ok {
		resp["off_peak"] = op
		resp["non_off_peak"] = usageNonOffPeakJSON{
			In:        tot.MainIn + tot.SubIn - op.In,
			Out:       tot.MainOut + tot.SubOut - op.Out,
			CacheRead: tot.CacheRead - op.CacheRead,
			Requests:  winReq - op.Requests,
			Sessions:  int64(tot.Sessions) - op.Sessions,
		}
	}
	// cost 节与 days 同日历骨架对齐（窗口聚合一次乘，见 pricing.go 注释）。
	winDates := make([]string, len(daysOut))
	for i := range daysOut {
		winDates[i] = daysOut[i].Date
	}
	resp["cost"] = pricing.ComputeCost(a.dataDir, snaps, winDates)
	writeJSON(w, http.StatusOK, resp)
}

// collectBriefs 从窗口内 daily_report.summary_json 的 top5_sessions 收集
// 会话概要（后写日期覆盖 title/model；peak 取 max、requests 取 sum）。
// daily_report 日期升序返回，逐日 merge 即得窗口级合并值。
func (a *API) collectBriefs(start, end string) (map[string]*briefAcc, error) {
	reports, err := a.store.ReadDailyReportsRange(start, end)
	if err != nil {
		return nil, err
	}
	briefs := map[string]*briefAcc{}
	for _, rep := range reports {
		var sum analyze.Result
		if err := json.Unmarshal([]byte(rep.SummaryJSON), &sum); err != nil {
			continue // 单日快照破损不拖垮整个接口（其余日仍可回填）
		}
		for _, b := range sum.Top5Sessions {
			acc := briefs[b.SessionID]
			if acc == nil {
				acc = &briefAcc{}
				briefs[b.SessionID] = acc
			}
			acc.merge(b)
		}
	}
	return briefs, nil
}

// anomalyList 把 session_cache.anomalies_json 解析为 Anomaly 数组；
// 解析失败/空数组一律返回空数组（JSON 输出 [] 而非 null）。
func anomalyList(js string) []analyze.Anomaly {
	out := []analyze.Anomaly{}
	_ = json.Unmarshal([]byte(js), &out) // 失败=空数组（脏数据不拖垮接口）
	return out
}
