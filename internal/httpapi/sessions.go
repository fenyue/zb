// sessions.go 实现 GET /api/sessions?date=YYYY-MM-DD 与
// GET /api/sessions/{id}/anomalies（契约 v2，只读）。数据源是 ZCode
// db.sqlite 直查（analyze 包只读口径），覆盖 analyze 定时任务尚未跑过的
// 最新会话；时间字段格式化为本地时区字符串（mock.js 形态）。
package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"zb/internal/analyze"
	"zb/internal/sessionexport"
	"zb/internal/store"
)

// sessionAnomalyTokenJSON 是详情页 token 水位卡（mock.js 契约字段名）。
type sessionAnomalyTokenJSON struct {
	PeakInput     int64  `json:"peak_input"`
	PeakTime      string `json:"peak_time"` // "2006-01-02 15:04:05"；无真实请求空串
	Over300K      int    `json:"over_300k_requests"`
	Over900K      int    `json:"over_900k_requests"`
	NonCacheTotal int64  `json:"non_cache_total"`
	SumIn         int64  `json:"sum_in"`
	SumOut        int64  `json:"sum_out"`
	SumCacheRead  int64  `json:"sum_cache_read"`
	SumCacheWrite int64  `json:"sum_cache_write"`
	SumReasoning  int64  `json:"sum_reasoning"`
	Requests      int    `json:"requests"`
	Turns         int    `json:"turns"`
}

// overflowJSON 是超水位请求行（input>300K；phantom 标注区分缓存双计伪峰）。
type overflowJSON struct {
	Time      string `json:"time"` // "15:04:05"
	Model     string `json:"model"`
	Input     int64  `json:"input"`
	CacheRead int64  `json:"cache_read"`
	NonCache  int64  `json:"non_cache"`
	Agent     string `json:"agent"` // 会话类别 main|subagent
	Phantom   bool   `json:"phantom,omitempty"`
}

// sessionErrorJSON 是工具错误明细行（双源归一化，analyze.ToolError 映射）。
type sessionErrorJSON struct {
	Time       string `json:"time"` // "15:04:05"
	Tool       string `json:"tool"`
	Category   string `json:"category"`
	Message    string `json:"message"`
	Target     string `json:"target,omitempty"`
	Status     string `json:"status"`
	Healed     bool   `json:"healed"`                // 错误后 5 分钟内同工具 completed（已自愈）
	LessonHint string `json:"lesson_hint,omitempty"` // 会话级教训提示（近 3 天新增相关教训计数；空=无）
}

type errorSummaryJSON struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
}

type sessionDetailJSON struct {
	SessionID    string                  `json:"session_id"`
	Title        string                  `json:"title"`
	AgentKind    string                  `json:"agent_kind"`
	Model        string                  `json:"model,omitempty"`
	Token        sessionAnomalyTokenJSON `json:"token"`
	Overflow     []overflowJSON          `json:"overflow_requests"`
	Errors       []sessionErrorJSON      `json:"errors"`
	ErrorSummary []errorSummaryJSON      `json:"error_summary"`
}

// fmtDayTime 把 epoch 毫秒格式化为本地时区 "15:04:05"。
func fmtDayTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).In(time.Local).Format("15:04:05")
}

// fmtFullTime 把 epoch 毫秒格式化为本地时区 "2006-01-02 15:04:05"。
func fmtFullTime(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).In(time.Local).Format("2006-01-02 15:04:05")
}

// handleSessions 是 GET /api/sessions?date=YYYY-MM-DD：返回该日会话列表
// （tokens 降序）。日期无数据返回 200+空数组（空态是正常态）；非法日期
// 400；ZCode db 未配置/不可读 500。
func (a *API) handleSessions(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date == "" {
		date = time.Now().In(time.Local).Format("2006-01-02")
	}
	if _, err := time.ParseInLocation("2006-01-02", date, time.Local); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date 须为 YYYY-MM-DD"})
		return
	}
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	list, err := analyze.DaySessions(a.zcodeDB, date)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]sessionListItemJSON, 0, len(list))
	for _, s := range list {
		out = append(out, sessionListItemJSON{
			SessionID: s.SessionID, Title: s.Title, AgentKind: s.AgentKind,
			Model: s.Model, Directory: s.Directory,
			Tokens: sessionTokensJSON{
				In: s.In, Out: s.Out, CacheRead: s.CacheRead,
				CacheWrite: s.CacheWrite, Reasoning: s.Reasoning,
				Peak: s.Peak, NonCache: s.NonCache,
			},
			Requests:  s.Requests,
			Anomalies: s.Anomalies,
		})
	}
	if out == nil {
		out = []sessionListItemJSON{} // JSON 输出 [] 而非 null
	}
	writeJSON(w, http.StatusOK, map[string]any{"date": date, "sessions": out})
}

// handleSessionAnomalies 是 GET /api/sessions/{id}/anomalies：token 水位卡
// + 超水位逐请求（幻影标注）+ 双源错误明细与分类计数。会话不存在 404。
func (a *API) handleSessionAnomalies(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "会话 id 必填"})
		return
	}
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	det, err := analyze.SessionDetail(a.zcodeDB, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if det == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话 " + id + " 不存在"})
		return
	}
	a.injectLessonHint(det)
	overflow := make([]overflowJSON, 0, len(det.Overflow))
	for _, o := range det.Overflow {
		overflow = append(overflow, overflowJSON{
			Time: fmtDayTime(o.Time), Model: o.Model,
			Input: o.Input, CacheRead: o.CacheRead, NonCache: o.NonCache,
			Agent: det.AgentKind, Phantom: o.Phantom,
		})
	}
	errs := make([]sessionErrorJSON, 0, len(det.Errors))
	for _, e := range det.Errors {
		errs = append(errs, sessionErrorJSON{
			Time: fmtDayTime(e.Time), Tool: e.Tool, Category: e.Category,
			Message: e.Message, Target: e.Target, Status: e.RawStatus,
			Healed: e.Healed, LessonHint: e.LessonHint,
		})
	}
	summary := make([]errorSummaryJSON, 0, len(det.ErrorSummary))
	for _, s := range det.ErrorSummary {
		summary = append(summary, errorSummaryJSON{Category: s.Category, Count: s.Count})
	}
	writeJSON(w, http.StatusOK, sessionDetailJSON{
		SessionID: det.SessionID, Title: det.Title, AgentKind: det.AgentKind,
		Model: det.Model,
		Token: sessionAnomalyTokenJSON{
			PeakInput: det.PeakInput, PeakTime: fmtFullTime(det.PeakTime),
			Over300K: det.Over300K, Over900K: det.Over900K,
			NonCacheTotal: det.NonCacheTotal,
			SumIn:         det.SumIn, SumOut: det.SumOut,
			SumCacheRead: det.SumCacheRead, SumCacheWrite: det.SumCacheWrite,
			SumReasoning: det.SumReasoning,
			Requests:     det.Requests, Turns: det.Turns,
		},
		Overflow:     overflow,
		Errors:       errs,
		ErrorSummary: summary,
	})
}

// injectLessonHint 为详情错误行注入会话级教训提示：取会话内最早错误日期
// （Errors 已按 Time 升序），统计 zkb entry 中 kind=lesson 且 status=active
// 且 date_norm ∈ [错误日前 3 天, 错误日] 的条目数，全错误行同值；计数 0
// 或读库失败保持空串（fail-open，不阻断详情）。会话→shard 无映射，故意
// 不限 shard（宽口径「相关教训」）。
func (a *API) injectLessonHint(det *analyze.SessionDetailData) {
	if a.store == nil || len(det.Errors) == 0 {
		return
	}
	// 双源（tool_usage+part）合流无 ORDER BY 保证，显式取最早错误时间
	first := det.Errors[0].Time
	for _, e := range det.Errors[1:] {
		if e.Time < first {
			first = e.Time
		}
	}
	t := time.UnixMilli(first).In(time.Local)
	day := t.Format("2006-01-02")
	from := t.AddDate(0, 0, -2).Format("2006-01-02") // [day-2,day]=3 个日历日，对齐「近3天」文案
	entries, err := a.store.ListEntries(store.KindLesson)
	if err != nil {
		return // fail-open：教训提示缺失不影响错误明细
	}
	n := 0
	for _, e := range entries {
		if e.Status == "active" && e.DateNorm >= from && e.DateNorm <= day {
			n++
		}
	}
	if n == 0 {
		return
	}
	hint := fmt.Sprintf("近3天新增 %d 条相关教训", n)
	for i := range det.Errors {
		det.Errors[i].LessonHint = hint
	}
}

// errorsSummaryJSON 是 /api/errors/summary 聚合行（全库主源口径）。
type errorsSummaryJSON struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
	LastSeen int64  `json:"last_seen"` // epoch 毫秒
}

// handleErrorsSummary 是 GET /api/errors/summary：全库 tool_usage 主源错误
// 按十类聚合，count 降序（并列类名升序）。ZCode db 未配置/不可读 500；
// 无错误返回 200+空数组（空态是正常态）。
func (a *API) handleErrorsSummary(w http.ResponseWriter, r *http.Request) {
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	list, err := analyze.ErrorsSummary(a.zcodeDB)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]errorsSummaryJSON, 0, len(list))
	for _, c := range list {
		out = append(out, errorsSummaryJSON{Category: c.Category, Count: c.Count, LastSeen: c.LastSeen})
	}
	if out == nil {
		out = []errorsSummaryJSON{} // JSON 输出 [] 而非 null
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": out})
}

// handleErrorsTrend 是 GET /api/errors/trend?days=N：按日错误/自愈/请求
// maxTrendDays 钳制 days 上限（对齐 usage.go maxUsageDays=366 先例）：
// 全日历循环逐日分配，超大值可打满常驻 serve 的 CPU。
const maxTrendDays = 366

// parseTrendDays 解析趋势端点的 days 参数（三档 7/30/0，0=全部）：
// 非数字、负数或超上限回退 7（errors/perf/dirs 三端点同源同容错）。
func parseTrendDays(r *http.Request) int {
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= maxTrendDays {
			return n
		}
	}
	return 7
}

// 趋势（三档 7/30/0，0=全部）。days 解析容错：非数字、负数或超上限回退 7。
// requests 口径与 /api/sessions 一致（model_usage 窗口全行计数，含重试
// 与非 completed 行——见 analyze.ErrorsTrend 不变量）。ZCode db 未配置/
// 不可读 500；空库返回 200+空数组（空态是正常态）。
func (a *API) handleErrorsTrend(w http.ResponseWriter, r *http.Request) {
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	list, err := analyze.ErrorsTrend(a.zcodeDB, parseTrendDays(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if list == nil {
		list = []analyze.ErrorTrendDay{} // JSON 输出 [] 而非 null
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": list})
}

// handleSessionExport 是 GET /api/sessions/{id}/export?fmt=md：整会话导出
// Markdown 附件下载（v1 只 md，PDF 走 CLI export-session）。fmt 缺省 md、
// 其他值 400；装载期工具输出截 2000 字符，渲染用 DefaultOpts（含思考块，
// 与 CLI 缺省一致——Opts 零值会丢 reasoning，勿改）。ZCode db 未配置 500
// （同族 handleSessionAnomalies 口径：export 必须直读该库，无替代源）；
// 不存在的会话 404（sessionexport.ErrNotFound sentinel errors.Is 判定，
// 禁按错误文案匹配）。
func (a *API) handleSessionExport(w http.ResponseWriter, r *http.Request) {
	if f := r.URL.Query().Get("fmt"); f != "" && f != "md" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "仅支持 fmt=md"})
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "会话 id 必填"})
		return
	}
	if a.zcodeDB == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ZCode db 路径未配置"})
		return
	}
	opts := sessionexport.DefaultOpts()
	doc, err := sessionexport.LoadSessionWithLimit(a.zcodeDB, id, opts.ToolOutputLimit)
	if err != nil {
		if errors.Is(err, sessionexport.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", exportDisposition(id, doc.Title))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(sessionexport.RenderMarkdown(doc, opts)))
}

// exportDisposition 组 Content-Disposition：ASCII 回退段恒在（id 后 8 位，
// 非文件名字符压下划线）；标题可成 slug 时附 RFC5987 filename*（浏览器
// 优先取用，裸中文头部分客户端乱码）。
func exportDisposition(id, title string) string {
	id8 := id
	if len(id8) > 8 {
		id8 = id8[len(id8)-8:]
	}
	var b strings.Builder
	for _, r := range id8 {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	d := `attachment; filename="session-` + b.String() + `.md"`
	if slug := exportSlug(title); slug != "" {
		d += "; filename*=UTF-8''" + url.PathEscape(slug) + ".md"
	}
	return d
}

// exportSlug 标题→下载名 slug：控制符与文件名非法符号剔除（保留字母/数字
// /CJK 与 -_），空白压 '-'；40 字节预算按 rune 截断（防切破多字节字符）；
// 纯符号标题返回 ""（调用方只留 ASCII 回退段）。
func exportSlug(title string) string {
	var b strings.Builder
	budget := 40
	lastDash := true // 首部连字符不落（尾部由 Trim 兜底）
	for _, r := range title {
		switch {
		case unicode.IsControl(r):
			continue
		case unicode.IsSpace(r):
			if !lastDash && budget >= 1 {
				b.WriteByte('-')
				budget--
				lastDash = true
			}
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			n := utf8.RuneLen(r)
			if n > budget {
				return strings.Trim(b.String(), "-")
			}
			b.WriteRune(r)
			budget -= n
			lastDash = false
		default:
			// 其余符号剔除，连续符号不留空档
		}
	}
	return strings.Trim(b.String(), "-")
}
