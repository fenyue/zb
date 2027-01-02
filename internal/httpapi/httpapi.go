// Package httpapi 实现 zb serve 的 HTTP 端：REST /api/*（JSON UTF-8）与
// embed 嵌入静态 UI（无框架无 CDN 原生 HTML/JS）。读接口免鉴权（本机
// 127.0.0.1）；写接口（promote/dismiss）须带 X-ZB-Token 头（T6），
// 写入一律走 store.PutEntry 唯一写路径。
package httpapi

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"zb/internal/ops"
	"zb/internal/parser"
	"zb/internal/query"
	"zb/internal/store"
)

//go:embed all:static
var staticFS embed.FS

// resolveStatic 决定 UI 静态资源来源，是 /static/ FileServer 与
// servePageWithToken 双读点的统一入口（T3）：env ZB_WEBUI_STATIC 非空 →
// os.DirFS(dir) 覆盖 embed（前端 dev 改动免 rebuild/deploy）；未设置 →
// embed static 子树（与既有行为逐字节一致）。目录不存在直接 panic
// fail-fast——显式配置错静默回退 embed 会让 dev 误以为改动已生效。
// 每次调用现读 env 而非包 init 定型：Handler 构造（serve 启动）时与
// 页面请求时各解析一次，双读点同源，测试也能用 t.Setenv 后构造的
// 服务验证覆盖。
func resolveStatic() fs.FS {
	if dir := os.Getenv("ZB_WEBUI_STATIC"); dir != "" {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			panic("httpapi: ZB_WEBUI_STATIC 指向的目录不存在: " + dir)
		}
		return os.DirFS(dir)
	}
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic("httpapi: embed static 子树缺失: " + err.Error())
	}
	return sub
}

// maxLessonsLimit 是 /api/lessons 检索模式 limit 硬上限（防一次拖全库）。
const maxLessonsLimit = 100

// maxKnowledgeLimit 是 /api/knowledge 检索模式 limit 硬上限（O12：
// full=1 时每条附全文正文，无上限会一次拖全库正文）。
const maxKnowledgeLimit = 200

// 浏览模式（q 空）limit：缺省值与硬上限（契约 v2——浏览全量清单，
// 上限比检索宽但仍有界）。
const (
	browseDefaultLimit = 200
	maxBrowseLimit     = 500
)

// API 持有 store、版本号、token 文件路径（写接口校验 + /kb 页注入）、
// ZCode db 路径（sessions/anomalies/ops 直查端点的只读数据源）、数据根
// 目录（pricing.json 等数据根配置文件定位）与 ops 服务（定时整理任务的
// 配置/报告/触发端点数据源）。
type API struct {
	store         *store.Store
	version       string
	tokenFile     string // zb.token 路径；空串=写接口一律 503
	zcodeDB       string // ZCode db.sqlite（mode=ro 直查；空串=直查端点 500）
	zcodeDBSet    bool   // WithZCodeDB 显式设置过（区分显式空串=固定直查 500 与未设置=回落 UserHomeDir）
	dataDir       string // 数据根（store.Open 的目录；成本估算 pricing.json 用）
	ops           *opsService
	quota         *quotaClient        // 额度客户端（/api/usage/live 的 quota 键数据源；New 兜底构造恒非 nil）
	homeDir       string              // 用户主目录覆盖（搜索 key 端点假根注入；空=每请求 os.UserHomeDir）
	latMu         sync.Mutex          // latStore 懒打开互斥（handler 并发）
	latStore      *store.LatencyStore // 耗时明细库句柄（懒打开，见 latency.go latencyStore）
	statusbarAsar string              // 状态条 asar 路径覆盖（状态条 state 端点；空=每请求 DefaultAsarPath 现探测）
	// statsSessionRows 短 TTL 缓存 + stale-while-revalidate（/sessions 前端按
	// limit/offset 分段顺序拉取复用同一次聚合；错误不缓存；返回切片副本防
	// 调用方原地修改污染缓存）。statsSessFlight=在飞计算（过期后台刷新、
	// 无缓存首算、启动预热共用同一次计算：完成信号与结果/错误都在 flight
	// 上，同一批等待者共享结果或同一次失败，不各自串行重算）；statsPrewarm=
	// New 末尾触发一次后台预热（serve 启动用）。
	statsSessMu     sync.Mutex
	statsSessAt     time.Time
	statsSessRows   []statRowJSON
	statsSessWindow string
	statsSessFlight *statsSessFlight
	statsPrewarm    bool
}

// Option 是 New 的可选配置。
type Option func(*API)

// WithStatsPrewarm 让 New 在解析完 ZCode db 路径后异步预热一次会话统计缓存
// （serve 启动时传；测试不传=零额外 goroutine）。
func WithStatsPrewarm() Option {
	return func(a *API) { a.statsPrewarm = true }
}

// WithZCodeDB 覆盖 ZCode db 缺省路径（测试注入 fixture 用）；显式空串
// 保留空（直查端点恒 500），New 不再回落 UserHomeDir 缺省。
func WithZCodeDB(path string) Option {
	return func(a *API) { a.zcodeDB = path; a.zcodeDBSet = true }
}

// WithQuota 覆盖额度客户端上游（测试注入 fake 上游；url/key 空串=Fetch
// 恒 available=false 且不出网——测试零真实网络用）。
func WithQuota(url, key string) Option {
	return func(a *API) { a.quota = newQuotaClient(url, key) }
}

// WithLatencyStore 注入已打开的耗时明细库句柄：懒打开短路（latency.go
// latencyStore 优先复用注入句柄），句柄生命周期归调用方——测试由此在
// t.Cleanup 关闭，Windows 下 TempDir 清理不被打开的 db 文件锁阻塞。
func WithLatencyStore(st *store.LatencyStore) Option {
	return func(a *API) { a.latStore = st }
}

// WithOps 启用 /api/ops/* 端点（serve 总是启用；独立构造的测试服务不传
// 则 ops 端点 503）。runner 同时是 /api/ops/run 的触发入口。
func WithOps(dirs ops.Dirs, runner *ops.Runner) Option {
	return func(a *API) { a.ops = &opsService{dirs: dirs, runner: runner} }
}

// New 构造 HTTP 端点；version 进 /api/health；tokenFile 为写接口
// X-ZB-Token 校验的数据源（serve 侧与端口文件同目录）。zcodeDB 缺省
// 解析 ~/.zcode/cli/db/db.sqlite（与 cmd 层 analyze/serve 同路径），
// 解析失败置空（直查端点报 500，其余端点不受影响）。
func New(s *store.Store, version, tokenFile string, opts ...Option) *API {
	a := &API{store: s, version: version, tokenFile: tokenFile}
	if s != nil {
		a.dataDir = s.DataDir()
	}
	// 缺省兜底统一在 opts 应用之后补齐（测试隔离：显式注入优先，生产
	// 无 opts 时兜底行为与旧实现完全一致）。
	for _, o := range opts {
		o(a)
	}
	// 额度客户端兜底（D1 修复：缺此兜底 a.quota 恒 nil → usage_live 的
	// quota 键整键省略，与「quota 键常在」契约不符）。凭据解析成功→真实
	// 客户端；失败→空 key 客户端（Fetch 恒 available=false 且不出网）。
	// 懒触发：此处只读本地 config 文件零网络请求，首 fetch 只发生在首个
	// /api/usage/live 请求。WithQuota 必置非 nil → nil 即未显式注入；
	// home 取 homeDir（WithHomeDir 可注入假根，测试零真实环境读取，
	// 真实 config.json mtime 变化不再拖动整包 testcache）。
	if a.quota == nil {
		quURL, quKey, quOK := defaultQuotaCreds(a.homeDir)
		if !quOK {
			quURL, quKey = defaultQuotaURL, ""
		}
		a.quota = newQuotaClient(quURL, quKey)
	}
	if !a.zcodeDBSet { // WithZCodeDB 显式设置（含显式空串）不回落
		if home, err := os.UserHomeDir(); err == nil {
			a.zcodeDB = filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
		}
	}
	if a.statsPrewarm && strings.TrimSpace(a.zcodeDB) != "" {
		a.prewarmStatsSession()
	}
	return a
}

// Handler 返回完整路由：REST /api/*、UI 页、未匹配一律 404 JSON。
// 方法不匹配（如 POST /api/health）落入 "/" 兜底，同样得到 404 JSON。
// 整体包裹写 token 中间件（非 GET/HEAD 校验 X-ZB-Token）。
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", a.handleHealth)
	mux.HandleFunc("GET /api/lessons", a.handleLessons)
	mux.HandleFunc("GET /api/knowledge", a.handleKnowledge)
	mux.HandleFunc("GET /api/env", a.handleEnv)
	mux.HandleFunc("POST /api/knowledge/submit", a.handleKnowledgeSubmit)
	mux.HandleFunc("POST /api/knowledge/approve", a.handleKnowledgeApprove)
	mux.HandleFunc("GET /api/candidates", a.handleCandidates)
	mux.HandleFunc("GET /api/candidates/{id}", a.handleCandidate)
	mux.HandleFunc("POST /api/candidates/{id}/promote", a.handlePromote)
	mux.HandleFunc("POST /api/candidates/{id}/dismiss", a.handleDismiss)
	mux.HandleFunc("POST /api/candidates/{id}/undismiss", a.handleUndismiss)
	// T3 签名级持久忽略白名单：字面量 ignored 段比 {id} 通配更具体，
	// ServeMux 优先命中列表路由；POST 两端点随全局 withWriteToken 受保护。
	mux.HandleFunc("POST /api/candidates/{id}/ignore", a.handleIgnore)
	mux.HandleFunc("POST /api/candidates/{id}/unignore", a.handleUnignore)
	mux.HandleFunc("GET /api/candidates/ignored", a.handleCandidatesIgnored)
	mux.HandleFunc("POST /api/candidates/{id}/draft", a.handleDraft)
	mux.HandleFunc("GET /api/report", a.handleReport)
	mux.HandleFunc("GET /api/usage", a.handleUsage)
	mux.HandleFunc("GET /api/usage/live", a.handleUsageLive)
	// 请求速度折线（usage 页速度卡，2026-11-16）：逐请求 tok/s 双口径点列。
	mux.HandleFunc("GET /api/usage/speed", a.handleUsageSpeed)
	// 状态条（2026-11-24 M2）：ZCode 桌面端注入 loader 的数据面——summary
	// 复用 usageLiveDB 焦点三档、config 走写 token、state 汇总 asar 注入态
	// （install/remove 端点刻意不做：UAC 弹窗只由 CLI 手动发起，致命项 #2）。
	mux.HandleFunc("GET /api/statusbar/summary", a.handleStatusbarSummary)
	// 失败请求列表（2026-12-08）：状态条「⚠ N」徽标点击后按需拉取（summary
	// 只带 count/last 标量，列表单独端点避免每 tick 白传几 KB）。
	mux.HandleFunc("GET /api/statusbar/failures", a.handleStatusbarFailures)
	mux.HandleFunc("GET /api/statusbar/config", a.handleStatusbarConfigGet)
	mux.HandleFunc("POST /api/statusbar/config", a.handleStatusbarConfigPost)
	// 双派开关（2026-12-02）：三源 scout/reviewer/architect 布尔配置，
	// GET 回显（缺失/损坏=全关）、POST 部分更新（withWriteToken 保护）；
	// 落点 <DataDir>/dualdispatch/config.json，与状态条 config 同口径。
	mux.HandleFunc("GET /api/dualdispatch/config", a.handleDualDispatchConfigGet)
	mux.HandleFunc("POST /api/dualdispatch/config", a.handleDualDispatchConfigPost)
	mux.HandleFunc("GET /api/statusbar/state", a.handleStatusbarState)
	mux.HandleFunc("GET /api/statusbar/js", a.handleStatusbarJS)
	// 模型上下文上限（2026-11-26 批次 B′）：ZCode provider_config.json 的
	// contextWindow 读写（写走 withWriteToken）——刻意不并进下方 config
	// 端点（那是 zb 自己 statusbar/config.json 的全量替换，落点不同）。
	mux.HandleFunc("GET /api/statusbar/ctxwindow", a.handleCtxWindowGet)
	mux.HandleFunc("POST /api/statusbar/ctxwindow", a.handleCtxWindowPost)
	// 子代理设置（2026-11-29 M1/M2）：toolConcurrency.maxConcurrency 与
	// agentAlwaysBackgroundEnabled 读写 + agent 模型钉扎（frontmatter 成对
	// 校验）；写接口随全局 withWriteToken 受保护。
	mux.HandleFunc("GET /api/settings/subagent", a.handleSettingsSubagentGet)
	mux.HandleFunc("POST /api/settings/subagent", a.handleSettingsSubagentPost)
	mux.HandleFunc("GET /api/settings/subagent-models", a.handleSettingsModelsGet)
	mux.HandleFunc("POST /api/settings/subagent-models", a.handleSettingsModelsPost)
	mux.HandleFunc("GET /api/sessions", a.handleSessions)
	mux.HandleFunc("GET /api/sessions/{id}/anomalies", a.handleSessionAnomalies)
	mux.HandleFunc("GET /api/sessions/{id}/export", a.handleSessionExport)
	// M2 耗时明细：{id}/turns 与两段 {id}/turns/{turnId}（多段通配与
	// anomalies/export 字面段互不冲突，ServeMux 按具体度优先）。
	mux.HandleFunc("GET /api/sessions/{id}/turns", a.handleSessionTurns)
	mux.HandleFunc("GET /api/sessions/{id}/turns/{turnId}", a.handleSessionTurnDetail)
	mux.HandleFunc("GET /api/errors/summary", a.handleErrorsSummary)
	mux.HandleFunc("GET /api/errors/trend", a.handleErrorsTrend)
	mux.HandleFunc("GET /api/perf/trend", a.handlePerfTrend)
	mux.HandleFunc("GET /api/perf/sessions", a.handlePerfSessions)
	mux.HandleFunc("GET /api/perf/tools", a.handlePerfTools)
	mux.HandleFunc("GET /api/dirs", a.handleDirs)
	mux.HandleFunc("GET /api/ops/summary", a.handleOpsSummary)
	mux.HandleFunc("GET /api/ops/schedule", a.handleOpsScheduleGet)
	mux.HandleFunc("POST /api/ops/schedule", a.handleOpsSchedulePost)
	mux.HandleFunc("POST /api/ops/apikey", a.handleOpsAPIKey)
	mux.HandleFunc("POST /api/ops/run", a.handleOpsRun)
	mux.HandleFunc("GET /api/ops/reports", a.handleOpsReports)
	mux.HandleFunc("GET /api/ops/reports/{date}", a.handleOpsReportFile)
	mux.HandleFunc("GET /api/ops/tune-suggest", a.handleOpsTuneSuggestList)
	mux.HandleFunc("POST /api/ops/tune-suggest", a.handleOpsTuneSuggestPost)
	mux.HandleFunc("GET /api/ops/stats", a.handleOpsStats)
	mux.HandleFunc("GET /api/ops/searchkeys", a.handleSearchKeysGet)
	mux.HandleFunc("POST /api/ops/searchkeys", a.handleSearchKeysPost)
	// 台账只读端点（2026-11-16 REQ-001，裁决 11）：全只读零写端点（写走
	// zb ledger CLI 单入口）；{id} 侧 events 子路径先注册具体段。
	mux.HandleFunc("GET /api/ledger/projects", a.handleLedgerProjects)
	mux.HandleFunc("GET /api/ledger/projects/{id}/events", a.handleLedgerEvents)
	mux.HandleFunc("GET /api/ledger/projects/{id}/checkpoint", a.handleLedgerCheckpoint)
	// 进度台账新只读接口（2026-12-25 REQ-019）：功能点×轮次 / 单功能点详情 / 项目时间线
	mux.HandleFunc("GET /api/ledger/projects/{id}/trace", a.handleLedgerTracePage)
	mux.HandleFunc("GET /api/ledger/projects/{id}/trace/reqs/{req}", a.handleLedgerTraceReq)
	mux.HandleFunc("GET /api/ledger/projects/{id}/trace/timeline", a.handleLedgerTraceTimeline)
	mux.HandleFunc("GET /api/ledger/projects/{id}", a.handleLedgerProject)
	mux.HandleFunc("GET /api/ledger/pending", a.handleLedgerPending)
	mux.HandleFunc("GET /api/trend/events", a.handleTrendEvents)
	mux.HandleFunc("GET /api/guard/hits", a.handleGuardHits)
	mux.HandleFunc("GET /api/guard/rules", a.handleGuardRulesGet)
	mux.HandleFunc("POST /api/guard/rules", a.handleGuardRulesPost)
	mux.HandleFunc("GET /api/stats", a.handleStats)
	mux.HandleFunc("GET /{$}", a.serveKB)
	mux.HandleFunc("GET /kb", a.serveKB)
	// v7：usage/sessions 改走 token 注入版页面服务——设置浮窗（原 /review
	// 定时设置卡）topbar 四页常驻，其写接口（ops schedule/apikey/run）在
	// 任意页打开都需携带 ZB_TOKEN。
	mux.HandleFunc("GET /usage", a.servePage("static/usage.html"))
	mux.HandleFunc("GET /sessions", a.servePage("static/sessions.html"))
	// 项目台账页（2026-11-16 REQ-001）：四件套之四，只读展示+mock 契约。
	mux.HandleFunc("GET /projects", a.servePage("static/projects.html"))
	// 状态条设置页（2026-11-24 M3）：安装态 5s 轮询+样式五键+实时预览；写
	// 接口仅 config POST（安装/卸载无端点，UAC 只由 CLI 手动发起——致命项 #2）。
	mux.HandleFunc("GET /statusbar", a.servePage("static/statusbar.html"))
	// 设置中心（2026-11-29 M3）：单页收拢定时/Agent/搜索 Key/界面/子代理五区
	// （状态条/围栏两区先放链接卡，M4 迁入）；写接口均随全局 withWriteToken。
	mux.HandleFunc("GET /settings", a.serveSettings)
	mux.HandleFunc("GET /review", a.serveReview)
	// 静态资源目录（theme.css/app.js/mock.js）：resolveStatic 统一来源
	// （embed 或 ZB_WEBUI_STATIC 覆盖目录）经 http.FS 包装，FileServer
	// 内建防穿越（StripPrefix 后仅剩合法相对路径）；staticETag 外包一层
	// 强 ETag 协商缓存（embed ModTime 零值 FileServer 发不出
	// Last-Modified/ETag，浏览器每次刷新全量重传）。
	staticFSys := resolveStatic()
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticETag(staticFSys, http.FileServer(http.FS(staticFSys)))))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	})
	return noStoreAPI(a.withWriteToken(mux))
}

// noStoreAPI 对 /api/ 前缀响应统一禁缓存：IAB webview 对无 Cache-Control
// 的 GET 响应走 HTTP 缓存，/kb 页 promote/dismiss 后 load() 重拉可能命中
// 旧缓存导致列表不更新（中间件层一处覆盖全部 /api/ 出口，含 404 兜底与
// export 等非 writeJSON 响应；静态页/静态资源不在此列不受影响）。
func noStoreAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// staticETagCache 缓存 /static/ 各文件强 ETag（相对路径 -> ETag）。仅
// embed 模式写入：embed 内容编译期定死、进程内不变；ZB_WEBUI_STATIC
// 覆盖目录是 dev 热更新场景，文件随时可改，缓存会让改动后浏览器仍命中
// 旧 ETag 得 304 陈旧内容，故该模式每请求重算。
var staticETagCache sync.Map

// staticETag 给 /static/ 响应补强 ETag + 再验证语义（包在 StripPrefix
// 内层，r.URL.Path 已是相对 fsys 根的路径）：首次请求读文件内容算
// sha256 强 ETag（embed 模式缓存进 staticETagCache，勿每请求重算 1MB
// echarts 的哈希）；Cache-Control: no-cache 强制每次再验证——部署新 exe
// 后 ETag 必变，不带 max-age 免陈旧窗口。If-None-Match 命中回 304 空体；
// 文件打不开（404/目录穿越等）直接透传内层 handler，不掺缓存头。
func staticETag(fsys fs.FS, inner http.Handler) http.Handler {
	cacheable := os.Getenv("ZB_WEBUI_STATIC") == ""
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		etag := staticETagOf(fsys, r.URL.Path, cacheable)
		if etag == "" {
			inner.ServeHTTP(w, r)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		if ifNoneMatchHit(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// staticETagOf 返回文件强 ETag（sha256 前 8 字节 hex，引号包裹）；读
// 失败返回空串。cacheable 时经 staticETagCache 缓存。
func staticETagOf(fsys fs.FS, name string, cacheable bool) string {
	if cacheable {
		if v, ok := staticETagCache.Load(name); ok {
			return v.(string)
		}
	}
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	if cacheable {
		staticETagCache.Store(name, etag)
	}
	return etag
}

// ifNoneMatchHit 判断 If-None-Match 是否命中：按 RFC 9110 头值可为
// 逗号分隔列表或 *；本服务只发强 ETag，不做 W/ 弱比较（浏览器原样
// 回传，弱形态不会出现）。
func ifNoneMatchHit(header, etag string) bool {
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		if strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}

func (a *API) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": a.version})
}

// lessonItem 是 /api/lessons 结果行；body 为展示行（"#ce1e 08-23 | 摘要 | 根因 | 正确模式"，
// 数字编号已由展示层替换为短句柄，T5；库内 body 原文不变，ref 字段仍是原编号）。
// date_norm 是前端排序键（date_raw 存在「08-23」/「2026-09-07」两种格式，
// 字典序错序；DateNorm 统一 YYYY-MM-DD，T2 /kb 日期排序用）。
type lessonItem struct {
	EntryID  string `json:"entry_id"`
	Shard    string `json:"shard"`
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	HitCount int64  `json:"hit_count"`
	DateRaw  string `json:"date_raw"`
	DateNorm string `json:"date_norm"`
}

// handleLessons 是 GET /api/lessons?q=&limit=：q 非空=FTS/LIKE 检索
// （limit 缺省 20 上限 100）；q 空=浏览模式（契约 v2——全量清单按
// hit_count 降序、并列 entry_id 升序，limit 缺省 200 上限 500）。
func (a *API) handleLessons(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	browse := q == ""
	limit := 20
	maxLimit := maxLessonsLimit
	if browse {
		limit, maxLimit = browseDefaultLimit, maxBrowseLimit
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit 须为正整数"})
			return
		}
		if n > maxLimit {
			n = maxLimit
		}
		limit = n
	}
	var entries []store.Entry
	if browse {
		var err error
		entries, err = a.store.ListEntries(store.KindLesson)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].HitCount != entries[j].HitCount {
				return entries[i].HitCount > entries[j].HitCount // 命中数降序
			}
			return entries[i].EntryID < entries[j].EntryID // 稳定 tie-break
		})
	} else {
		var err error
		entries, err = query.Search(a.store, store.KindLesson, q)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	if len(entries) > limit {
		entries = entries[:limit]
	}
	// 展示层句柄映射：一次取全表；失败 fail-open（body 原样直出，列表端点不 500）。
	handles, herr := a.store.HandleMap()
	if herr != nil {
		handles = nil
	}
	results := make([]lessonItem, 0, len(entries))
	for _, e := range entries {
		body, _, err := a.store.GetBody(e.EntryID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if handles != nil {
			body = parser.DisplayLessonBody(handles[e.EntryID], strings.TrimRight(body, "\r\n"))
		}
		results = append(results, lessonItem{
			EntryID: e.EntryID, Shard: e.Shard, Ref: e.Ref, Title: e.Title,
			Body: body, HitCount: e.HitCount, DateRaw: e.DateRaw, DateNorm: e.DateNorm,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// knowledgeItem 是 /api/knowledge 结果行；full=0 时 body 字段整个省略。
// id 是 Entry 自增主键（=入库先后序），前端「入库时间」排序键（T2：
// 知识条目无日期字段，id 倒序即最新入库在前）。
type knowledgeItem struct {
	ID      int64  `json:"id"`
	EntryID string `json:"entry_id"`
	Shard   string `json:"shard"`
	Title   string `json:"title"`
	Aliases string `json:"aliases"`
	Summary string `json:"summary"`
	Body    string `json:"body,omitempty"`
}

// handleKnowledge 是 GET /api/knowledge?q=&limit=：q 非空=检索（limit 缺省
// 20 对齐 /api/lessons（提案 4 收尾，调用方已核实均显式传 limit）；显式时
// clamp 到 [1,200]——O12，full=1 附全文须有界）；q 空=浏览模式（契约 v2——
// 按标题升序、并列 entry_id 升序，limit 缺省 200 上限 500）。响应回显生效
// limit（可观测：调用方可知被 clamp）。
func (a *API) handleKnowledge(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	browse := q == ""
	limit := 20 // 检索缺省 20（对齐 handleLessons；提案 4 收尾）
	if browse {
		limit = browseDefaultLimit
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit 须为正整数"})
			return
		}
		maxLimit := maxKnowledgeLimit
		if browse {
			maxLimit = maxBrowseLimit
		}
		if n > maxLimit {
			n = maxLimit
		}
		limit = n
	}
	var entries []store.Entry
	if browse {
		var err error
		entries, err = a.store.ListEntries(store.KindKnowledge)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].Title != entries[j].Title {
				return entries[i].Title < entries[j].Title // 标题升序（SQLite BINARY 同口径）
			}
			return entries[i].EntryID < entries[j].EntryID
		})
	} else {
		var err error
		entries, err = query.Search(a.store, store.KindKnowledge, q)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	// 检索/浏览两模式缺省与显式 limit 均恒正，无条件截断（原「0=不截断」
	// 缺省形态已随提案 4 收尾移除）。
	if len(entries) > limit {
		entries = entries[:limit]
	}
	results := make([]knowledgeItem, 0, len(entries))
	for _, e := range entries {
		item := knowledgeItem{
			ID: e.ID, EntryID: e.EntryID, Shard: e.Shard, Title: e.Title,
			Aliases: e.Aliases, Summary: e.Summary,
		}
		if full := r.URL.Query().Get("full") == "1"; full {
			body, _, err := a.store.GetBody(e.EntryID)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			item.Body = body
		}
		results = append(results, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results, "limit": limit})
}

// envItem 是 /api/env 结果行；full=0 时 body 字段整个省略（同 knowledgeItem）。
// handle 是展示层句柄（HandleMap 全表映射，fail-open 取不到=空串）；tags 为
// 逗号分隔受控标签（host/network 等维度，前端拆 pill 徽章）。
type envItem struct {
	ID       int64  `json:"id"`
	Handle   string `json:"handle"`
	EntryID  string `json:"entry_id"`
	Tags     string `json:"tags"`
	Title    string `json:"title"`
	Summary  string `json:"summary"`
	Body     string `json:"body,omitempty"`
	HitCount int64  `json:"hit_count"`
	LastHit  string `json:"last_hit"`
}

// handleEnv 是 GET /api/env?q=&limit=&full=：环境速查（kind=env 条目清单，
// /kb 页 env 栏数据源）。handler 形态复用 handleKnowledge：q 空=浏览模式
// （按 hit_count 降序、并列 entry_id 升序——速查=高频主机/命令优先展示，
// 与 lessons 浏览同口径）；q 非空=FTS/LIKE 检索（limit 缺省 20）；显式
// limit clamp 到 [1,上限] 且响应回显（可观测）；full=1 附全文须有界。
func (a *API) handleEnv(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	browse := q == ""
	limit := 20 // 检索缺省 20（对齐 handleKnowledge）
	if browse {
		limit = browseDefaultLimit
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit 须为正整数"})
			return
		}
		maxLimit := maxKnowledgeLimit
		if browse {
			maxLimit = maxBrowseLimit
		}
		if n > maxLimit {
			n = maxLimit
		}
		limit = n
	}
	var entries []store.Entry
	if browse {
		var err error
		entries, err = a.store.ListEntries(store.KindEnv)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].HitCount != entries[j].HitCount {
				return entries[i].HitCount > entries[j].HitCount // 命中数降序
			}
			return entries[i].EntryID < entries[j].EntryID // 稳定 tie-break
		})
	} else {
		var err error
		entries, err = query.Search(a.store, store.KindEnv, q)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	if len(entries) > limit {
		entries = entries[:limit]
	}
	// 展示层句柄映射：一次取全表；失败 fail-open（handle 空串，列表端点不 500）。
	handles, herr := a.store.HandleMap()
	if herr != nil {
		handles = nil
	}
	results := make([]envItem, 0, len(entries))
	for _, e := range entries {
		item := envItem{
			ID: e.ID, Handle: handles[e.EntryID], EntryID: e.EntryID, Tags: e.Tags,
			Title: e.Title, Summary: e.Summary, HitCount: e.HitCount, LastHit: e.LastHit,
		}
		if full := r.URL.Query().Get("full") == "1"; full {
			body, _, err := a.store.GetBody(e.EntryID)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			item.Body = body
		}
		results = append(results, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results, "limit": limit})
}

// handleStats 返回库规模概览（首页空态统计条数据源）：
// lessons/knowledge/env 按 kind 汇总条目数，candidates 为待处理（candidate
// 状态）计数。全部 SQL count/LIST 聚合，无正文拉取。
func (a *API) handleStats(w http.ResponseWriter, r *http.Request) {
	counts, err := a.store.CountEntries()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var lessons, knowledge, env int
	for _, n := range counts[store.KindLesson] {
		lessons += n
	}
	for _, n := range counts[store.KindKnowledge] {
		knowledge += n
	}
	for _, n := range counts[store.KindEnv] {
		env += n
	}
	// T3：待审徽标走 listVisibleCandidates（读侧忽略过滤同源）——列表长度
	// 与徽标数字一致，忽略签名后徽标同步收敛。
	cands, err := a.listVisibleCandidates(store.CandStatusCandidate)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"lessons": lessons, "knowledge": knowledge, "env": env, "candidates": len(cands),
	})
}

// servePage 是 token 注入版页面服务（v7）：HTML 页面统一走 servePageWithToken
// 注入 ZB_TOKEN（占位符缺省时 Replace 无效果，等价直读，fail-safe 到空 token）。
func (a *API) servePage(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { a.servePageWithToken(w, name) }
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// 头已发出无法改状态码；记录供诊断，不中断连接。
		log.Printf("httpapi: 写 JSON 响应: %v", err)
	}
}
