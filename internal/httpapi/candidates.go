// candidates.go 实现 T6 闭环的 HTTP 端：
//   - 写接口 token 校验中间件（X-ZB-Token == zb.token 文件内容，
//     subtle.ConstantTimeCompare；token 文件读不到 → 非 GET 一律 503）；
//   - /api/candidates 列表/详情、promote（走 store.PutEntry 完整写路径）、
//     dismiss；
//   - /api/report 只读日报接口（/sessions 页数据源）；
//   - /kb 页服务端注入 token（页面脚本内存变量，仅 127.0.0.1 本机场景）。
package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"zb/internal/analyze"
	"zb/internal/store"
)

// promote 的分片白名单校验已下沉 store.PromoteCandidate（LessonShards），
// HTTP 与 CLI candidate 两通道同源，防分头实现漂移。

// loadToken 读 token 文件内容（每次写请求现读——serve 启动即写好，
// 现读免去构造时序耦合，且天然支持外部轮换）。
func (a *API) loadToken() (string, error) {
	if a.tokenFile == "" {
		return "", fmt.Errorf("未配置 token 文件路径")
	}
	b, err := os.ReadFile(a.tokenFile)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("token 文件为空")
	}
	return tok, nil
}

// withWriteToken 包裹 mux：非 GET/HEAD 请求必须带 X-ZB-Token 头且与
// token 文件内容常数时间相等；读不到 token → 503，不匹配 → 401。
func (a *API) withWriteToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		tok, err := a.loadToken()
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable,
				map[string]string{"error": "token 不可用，写接口禁用: " + err.Error()})
			return
		}
		got := r.Header.Get("X-ZB-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			w.Header().Set("WWW-Authenticate", "X-ZB-Token")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "X-ZB-Token 缺失或不匹配"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// candListItem 是 GET /api/candidates 结果行（draft 摘要 + count）。
// Kind 是候选类型（lesson=错误聚类 / knowledge=知识人工提交，前端区分标识）。
// Title/Summary/Shard 是 knowledge 候选的入库材料（draft 平铺供列表头直接
// 渲染与前端搜索）；lesson 候选 draft 无这三字段（omitempty），下发空串——
// 显式空串非省略（禁 omitempty），既有消费者按字段存在性判形状不受影响，
// 前端 r.title||r.signature 空串 falsy 自然降级。Shard=知识域，与聚类的
// SuggestedShard 语义不同。
type candListItem struct {
	ID             int64  `json:"id"`
	Signature      string `json:"signature"`
	Status         string `json:"status"`
	Created        string `json:"created"`
	Kind           string `json:"kind"`
	Representative string `json:"representative"`
	Count          int    `json:"count"`
	SuggestedShard string `json:"suggested_shard"`
	SessionsCount  int    `json:"sessions_count"`
	Title          string `json:"title"`
	Summary        string `json:"summary"`
	Shard          string `json:"shard"`
}

// candDetail 是 GET /api/candidates/{id} 结果（含完整 draft 与 sessions 列表）。
type candDetail struct {
	candListItem
	Draft store.CandidateDraft `json:"draft"`
}

func parseDraft(raw string) (store.CandidateDraft, error) {
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return store.CandidateDraft{}, fmt.Errorf("draft 非法 JSON: %w", err)
	}
	return d, nil
}

// listVisibleCandidates 列举指定状态候选并应用 T3 忽略白名单读侧过滤：
// kind=lesson 且签名命中 ignored_signature 的行整体隐藏（不改写行状态，
// 取消忽略后存量待审行自然回审，零写路径）；knowledge 候选签名带
// "knowledge:" 前缀天然不入忽略表，仍按 kind 判定双保险。忽略表读失败
// 降级空集+日志（展示面 fail-open，与 v5 secret 处理同拍板）：待审短暂
// 重现被忽略行的代价，低于忽略表损坏拖垮 /kb 列表与 /api/stats 徽标。
// handleStats 的待审徽标同用本函数（列表长度与徽标数字同源，忽略后不失配）。
func (a *API) listVisibleCandidates(status string) ([]store.Candidate, error) {
	cands, err := a.store.ListCandidates(status)
	if err != nil {
		return nil, err
	}
	ignored, err := a.store.IgnoredSignatureSet()
	if err != nil {
		log.Printf("listVisibleCandidates: 读取忽略签名集失败，本次不过滤: %v", err)
		ignored = nil
	}
	if len(ignored) == 0 {
		return cands, nil
	}
	out := cands[:0:0]
	for _, c := range cands {
		if c.Kind == store.KindLesson && ignored[c.Signature] {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (a *API) handleCandidates(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status == "" {
		status = store.CandStatusCandidate
	}
	cands, err := a.listVisibleCandidates(status)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]candListItem, 0, len(cands))
	for _, c := range cands {
		d, err := parseDraft(c.Draft)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError,
				map[string]string{"error": fmt.Sprintf("candidate %d: %v", c.ID, err)})
			return
		}
		items = append(items, candListItem{
			ID: c.ID, Signature: c.Signature, Status: c.Status, Created: c.Created,
			Kind: c.Kind, Representative: d.Representative, Count: d.Count,
			SuggestedShard: d.SuggestedShard, SessionsCount: len(d.Sessions),
			Title: d.Title, Summary: d.Summary, Shard: d.Shard,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidates": items})
}

func (a *API) handleCandidate(w http.ResponseWriter, r *http.Request) {
	_, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	d, err := parseDraft(c.Draft)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"candidate": candDetail{candListItem{
		ID: c.ID, Signature: c.Signature, Status: c.Status, Created: c.Created,
		Kind: c.Kind, Representative: d.Representative, Count: d.Count,
		SuggestedShard: d.SuggestedShard, SessionsCount: len(d.Sessions),
		Title: d.Title, Summary: d.Summary, Shard: d.Shard,
	}, d}})
}

// candidateByID 解析路径 id 并点查 candidate；失败时已写好错误响应。
func (a *API) candidateByID(w http.ResponseWriter, r *http.Request) (int64, store.Candidate, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id 须为正整数"})
		return 0, store.Candidate{}, false
	}
	c, ok, err := a.store.GetCandidate(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return 0, store.Candidate{}, false
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("candidate %d 不存在", id)})
		return 0, store.Candidate{}, false
	}
	return id, c, true
}

// promoteReq 是 POST /api/candidates/{id}/promote 的请求体。
type promoteReq struct {
	Shard     string `json:"shard"`
	Summary   string `json:"summary"`
	RootCause string `json:"root_cause"`
	Fix       string `json:"fix"`
	Date      string `json:"date"` // 缺省=今天；格式透传（MM-DD / YYYY-MM-DD 均可，同 lessons 惯例）
}

// promotedEntry 是 promote 成功响应（新条目，立即可被 query/inject 命中）。
type promotedEntry struct {
	EntryID  string `json:"entry_id"`
	Shard    string `json:"shard"`
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	DateRaw  string `json:"date_raw"`
	Body     string `json:"body"`
	HitCount int64  `json:"hit_count"`
}

// escapePipes/rejectNewlines 与取号拼行逻辑已下沉 store.PromoteCandidate
// （HTTP 与 CLI candidate 同源）。HTTP 层只做：id 解析、请求体解码、
// 哨兵错误→状态码映射。

// promoteErrStatus 按共用写通道的哨兵错误映射 HTTP 状态码（文案原样透传，
// 与逻辑下沉前的响应逐字一致）。
func promoteErrStatus(err error) int {
	switch {
	case errors.Is(err, store.ErrCandidateNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrNotCandidateState), errors.Is(err, store.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, store.ErrInput):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func (a *API) handlePromote(w http.ResponseWriter, r *http.Request) {
	id, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	if c.Status != store.CandStatusCandidate {
		writeJSON(w, http.StatusConflict,
			map[string]string{"error": fmt.Sprintf("candidate %d 状态=%q，仅 candidate 可入库", id, c.Status)})
		return
	}
	var req promoteReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体须为 JSON: " + err.Error()})
		return
	}
	res, err := a.store.PromoteCandidate(store.PromoteInput{
		ID: id, Shard: req.Shard, Summary: req.Summary, RootCause: req.RootCause,
		Fix: req.Fix, Date: req.Date, Now: time.Now(),
	})
	if err != nil {
		writeJSON(w, promoteErrStatus(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"op": store.OpAdd,
		"entry": promotedEntry{EntryID: res.EntryID, Shard: res.Shard, Ref: res.Ref,
			Title: res.Title, DateRaw: res.DateRaw, Body: res.Body, HitCount: 1},
	})
}

func (a *API) handleDismiss(w http.ResponseWriter, r *http.Request) {
	id, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	if c.Status == store.CandStatusPromoted {
		writeJSON(w, http.StatusConflict,
			map[string]string{"error": fmt.Sprintf("candidate %d 已 promoted，不可 dismiss", id)})
		return
	}
	if c.Status == store.CandStatusDismissed {
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": c.Status}) // 幂等
		return
	}
	if err := a.store.SetCandidateStatus(id, store.CandStatusDismissed); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": store.CandStatusDismissed})
}

// handleUndismiss 是 POST /api/candidates/{id}/undismiss（dismiss 的对称恢复
// 通道，误忽略候选的补救入口）：仅 dismissed 行可翻回 candidate。守卫与
// dismiss 同型：promoted/rejected 已定性终态（analyze 重跑不回退的不变量），
// 恢复将使终态语义失守 → 409；candidate 态恢复无意义 → 幂等 200 返回现状
// （对齐 dismiss 对 dismissed 的幂等分支）。写路径与 dismiss 同型走
// SetCandidateStatus 纯状态翻转——candidate 表状态不属 changelog 同步范围
// （changelog 只记 entry 侧 add/update/retire/delete），零事件与 dismiss
// 现状一致，不旁路开新写入口。
func (a *API) handleUndismiss(w http.ResponseWriter, r *http.Request) {
	id, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	if c.Status == store.CandStatusPromoted || c.Status == store.CandStatusRejected {
		writeJSON(w, http.StatusConflict,
			map[string]string{"error": fmt.Sprintf("candidate %d 状态=%q，已定性终态不可恢复待审", id, c.Status)})
		return
	}
	if c.Status == store.CandStatusCandidate {
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": c.Status}) // 幂等
		return
	}
	if err := a.store.SetCandidateStatus(id, store.CandStatusCandidate); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": store.CandStatusCandidate})
}

// handleIgnore 是 POST /api/candidates/{id}/ignore（T3 签名级持久忽略）：
// 按 id 点查 candidate 取 signature 入 ignored_signature 表；行状态不动
// （读侧过滤，与 dismiss 的单次行级忽略正交）。终态守卫：promoted/rejected
// 已定性不可忽略（409）；dismissed 允许——用户可把单次忽略升级为永久忽略。
// 签名已在表 → INSERT OR IGNORE 幂等 200（created/note 首写定档）。
func (a *API) handleIgnore(w http.ResponseWriter, r *http.Request) {
	id, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	if c.Status == store.CandStatusPromoted || c.Status == store.CandStatusRejected {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("candidate %d 状态=%q，已定性终态不可忽略", id, c.Status)})
		return
	}
	// kind 守卫：忽略表语义是"同签名错误教训不再打扰"，knowledge 候选走
	// 人工双模式通道，混入忽略表会使名单统计口径错乱（UI 不暴露入口，此处
	// 拦 API 直调）。
	if c.Kind != store.KindLesson {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("candidate %d kind=%q，仅错误教训候选支持签名级忽略", id, c.Kind)})
		return
	}
	note := fmt.Sprintf("候选 #%d（%s）", id, c.Status)
	if err := a.store.AddIgnoredSignature(c.Signature, note); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "signature": c.Signature, "ignored": true})
}

// handleUnignore 是 POST /api/candidates/{id}/unignore：按 id 反查 signature
// 删忽略表行（签名含 <path> 尖括号+空格，禁做 URL 路径参数——故走 id 锚点，
// 名单接口下发该锚点）。签名不在表 → DELETE 零匹配幂等 200。对终态行不设
// 守卫：撤销忽略只是清白名单条目，无状态机交叉。
func (a *API) handleUnignore(w http.ResponseWriter, r *http.Request) {
	id, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	if err := a.store.RemoveIgnoredSignature(c.Signature); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "signature": c.Signature, "ignored": false})
}

// ignoredItem 是 GET /api/candidates/ignored 结果行：名单字段 + Candidates=
// 该签名当前待审行数（取消忽略后回审条数预览）+ ID=代表行 id（unignore 的
// id 锚点；忽略入口必经某条 candidate 行故恒有，0=无行防御值）。
type ignoredItem struct {
	Signature  string `json:"signature"`
	Created    string `json:"created"`
	Note       string `json:"note"`
	Candidates int    `json:"candidates"`
	ID         int64  `json:"id"`
}

// handleCandidatesIgnored 是 GET /api/candidates/ignored：忽略名单（只读，
// 免 token；字面量段比 {id} 通配更具体，ServeMux 优先命中本路由）。
func (a *API) handleCandidatesIgnored(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.ListIgnoredSignatures()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	stats, err := a.store.CandidateStatsBySignature()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]ignoredItem, 0, len(list))
	for _, ig := range list {
		st := stats[ig.Signature]
		items = append(items, ignoredItem{Signature: ig.Signature, Created: ig.Created,
			Note: ig.Note, Candidates: st.Pending, ID: st.AnyRowID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ignored": items})
}

// reportSession 是 /api/report 会话表行（anomalies 原样透传 JSON 数组）。
type reportSession struct {
	SessionID string          `json:"session_id"`
	Title     string          `json:"title"`
	AgentKind string          `json:"agent_kind"`
	Tokens    int64           `json:"tokens"`
	Anomalies json.RawMessage `json:"anomalies"`
}

// handleReport 是 GET /api/report?date=YYYY-MM-DD（只读，无需 token）：
// 返回 daily_report.summary_json + 当日 session_cache 行。
// 【外部脚本兼容端点】v2 UI 已改走 /api/sessions 与 /api/usage，本端点
// 无前端消费点；保留供既有外部脚本直连（删除有外部破坏风险）。
// date 缺省=最新有报告的日期；指定 date 无日报 → 200 空结构（summary=null、
// sessions=[]）而非 404：/sessions 首屏默认日期多为"今天"，无日报时前端渲染
// 空态卡引导跑 zb analyze，避免错误分支把页面卡死在 connecting。
func (a *API) handleReport(w http.ResponseWriter, r *http.Request) {
	date := r.URL.Query().Get("date")
	if date == "" {
		latest, ok, err := a.store.LatestDailyReportDate()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "尚无任何日报（先跑 zb analyze）"})
			return
		}
		date = latest
	} else if _, err := time.ParseInLocation("2006-01-02", date, time.Local); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "date 须为 YYYY-MM-DD"})
		return
	}
	raw, ok, err := a.store.ReadDailyReport(date)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"date": date, "summary": nil, "sessions": []reportSession{},
		})
		return
	}
	var summary analyze.Result
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "日报 summary_json 非法: " + err.Error()})
		return
	}

	health, err := a.store.ReadSessionHealthByDate(date)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	snaps, err := a.store.ReadUsageSnapshotsByDate(date)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	kind := map[string]string{}
	for _, s := range snaps {
		if _, seen := kind[s.SessionID]; !seen {
			kind[s.SessionID] = s.AgentKind
		}
	}
	titles := map[string]string{}
	for _, b := range summary.Top5Sessions {
		titles[b.SessionID] = b.Title
	}
	sessions := make([]reportSession, 0, len(health))
	for _, h := range health {
		k := kind[h.SessionID]
		if k == "" {
			k = "main" // session_cache 有而 usage_snapshot 无（防御）：按主会话展示
		}
		sessions = append(sessions, reportSession{
			SessionID: h.SessionID, Title: titles[h.SessionID], AgentKind: k,
			Tokens: h.Tokens, Anomalies: json.RawMessage(h.AnomaliesJSON),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"date": date, "summary": summary, "sessions": sessions,
	})
}

// kbTokenPlaceholder 位于 static/kb.html（index.html）；serveKB 将其替换为
// JSON 字符串字面量（含引号），实现服务端 token 注入页面内存变量。
const kbTokenPlaceholder = "__ZB_TOKEN__"

// serveKB 服务 kb 首页（"/" 与 "/kb"）：读 index.html 并注入 token。
// token 读不到时注入空串（页面渲染正常，写操作由后端 503 拦截）。
func (a *API) serveKB(w http.ResponseWriter, r *http.Request) {
	a.servePageWithToken(w, "static/index.html")
}

// serveReview 服务 review 页（"/review"）：同 serveKB 的 token 注入（v7
// 设置浮窗化后浮窗写操作仍需；四页均注入）。占位符唯一且首个的契约同样由
// review.html 维护。
func (a *API) serveReview(w http.ResponseWriter, r *http.Request) {
	a.servePageWithToken(w, "static/review.html")
}

// serveSettings 服务设置中心页（"/settings"，2026-11-29 M3）：同 serveReview
// 的 token 注入形态——本页 schedule/agent/search 三区（原 topbar 浮窗迁入）
// 与 subagent 两区的写接口均需携带 ZB_TOKEN。占位符唯一且首个的契约由
// settings.html 维护。
func (a *API) serveSettings(w http.ResponseWriter, r *http.Request) {
	a.servePageWithToken(w, "static/settings.html")
}

// servePageWithToken 读 UI 页面（embed 或 ZB_WEBUI_STATIC 覆盖目录，见
// resolveStatic）并单次 Replace 注入 token（JSON 字符串字面量）。token
// 读不到注入空串（页面渲染正常，写操作由后端 503 拦截）。
func (a *API) servePageWithToken(w http.ResponseWriter, name string) {
	// name 历史口径是 embed 全路径（static/index.html），而 resolveStatic
	// 返回的 FS（embed 子树与 dev DirFS 同口径）已剥 static/ 前缀——必须
	// TrimPrefix 归一，漏剥则页面在两种来源下一律 404。
	data, err := fs.ReadFile(resolveStatic(), strings.TrimPrefix(name, "static/"))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	tok := ""
	if t, err := a.loadToken(); err == nil {
		tok = t
	}
	tokJSON, err := json.Marshal(tok)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write([]byte(strings.Replace(string(data), kbTokenPlaceholder, string(tokJSON), 1))); err != nil {
		log.Printf("httpapi: 写页面 %s: %v", name, err)
	}
}
