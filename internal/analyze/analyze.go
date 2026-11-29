// Package analyze 实现 zb analyze（T5+T6）：只读解析 ZCode cli db.sqlite，
// 产出用量聚合（usage_snapshot）、每日报告（daily_report）、会话体检
// （session_cache）与错误签名聚类（candidate，T6）。
//
// 只读契约（计划文件关键决策）：ZCode 库一律 mode=ro + busy_timeout(2000) 打开，
// 绝不写入；schema 探测 fail-closed——缺表/缺列即报"ZCode schema 变更"退出，
// 绝不输出半截数据。
package analyze

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"zb/internal/store"
)

// 幻影峰值判别常量。口径来源 knowledge/zcodecli-usage-db-analysis.md
// （2026-09-09 两次踩坑后定稿）：会话全量序列上（禁预过滤——预过滤会吞掉
// 紧邻致首尾误跳过）、input >300K 且与紧邻 i±1 相比均 >2.2x。
// non_cache（input-cache_read）≤2K 是 T5 补充的 pure 特征（全库 6 条实录中
// 5 条如此）；non_cache>2K（09-03 案例形态：285K 全量重计）记 partial——
// 知识库明确"判别式命中样本需剔除"，两种形态 equally 剔出真实用量。
const (
	phantomMinInput     int64 = 300_000
	phantomNeighborMul        = 2.2
	phantomPureNonCache int64 = 2048

	// 超限口径 v2（废弃会话累计 SUM 判限——缓存上下文重复计入严重失真）：
	// 请求级水位判限，input_tokens 含 cache_read 故水位不双计缓存。
	// >300K 计超纪律（ctx_over_discipline，对应子代理 200K 纪律与会话 300K
	// 纪律的请求级等价物）；≥900K 计逼近 GLM-5.3 1M 上下文硬限
	// （ctx_near_hardlimit）。non_cache=input−cache_read 是真实增量派生列。
	ctxOverDisciplineInput int64 = 300_000
	ctxNearHardLimitInput  int64 = 900_000

	highRetryLimit int = 5 // attempt_index≥2 的请求数 >5 → high_retry
)

// 会话归类与 anomaly 类型。
const (
	KindMain     = "main"
	KindSubagent = "subagent"
	// 子代理会话 id 前缀（scout 实测 session.id LIKE 'sess_subagent_agent_%'）。
	subagentPrefix = "sess_subagent_agent_"

	// 超限 anomaly（v2 请求级水位口径，主/子会话同限）。
	AnomalyCtxOverDiscipline = "ctx_over_discipline" // 请求级 input>300K
	AnomalyCtxNearHardlimit  = "ctx_near_hardlimit"  // 请求级 input≥900K（逼近 1M 硬限）
	AnomalyHighRetry         = "high_retry"
	AnomalyToolErrors        = "tool_errors"
)

// Options 是一次 analyze 的输入。Since/Until 均为本地时区日界：
// 窗口 = [Since 00:00, Until 00:00)，缺省（cmd 层）= 昨天 0 点 ~ 今天 0 点。
type Options struct {
	Since   time.Time
	Until   time.Time
	ZCodeDB string // ZCode db.sqlite 路径（只读打开）
	DataDir string // zkb 数据目录（usage_snapshot/daily_report/session_cache/candidate 所在）
	// ClusterMin 是错误签名聚类的入簇阈值（同签名出现次数 ≥ 此值才生成
	// candidate）。0 视为默认 3；1 也可用（孤例也入簇）。
	ClusterMin int
	// SkipCluster 跳过错误签名聚类（增量统计模式专用）：clusterCandidates
	// 的 WindowCounts 窗口键按「每次调用」累加，增量重跑会无限膨胀窗口
	// 计数；聚类由每日兜底 Run（SkipCluster=false）执行，增量只刷三表。
	SkipCluster bool
}

// Anomaly 是 session_cache.anomalies_json 数组的一个元素。
type Anomaly struct {
	Type   string         `json:"type"`
	Count  int            `json:"count,omitempty"` // high_retry / tool_errors / ctx_* 带计数
	Params map[string]any `json:"params,omitempty"`
	// ctx_* 携带水位上下文：peak_input/peak_time/over_300k_requests/
	// over_900k_requests/non_cache_total（map[string]any，JSON 键序由
	// encoding/json 字典序输出，重跑幂等）。
}

// TokensAgg 按会话类别的 token 聚合（tok 口径：model_usage 列，
// input_tokens 含 cache_read_input_tokens——知识库 raw_usage_json 实证；
// cache_write=cache_creation_input_tokens，reasoning 单列不加和进总量）。
type TokensAgg struct {
	MainIn         int64 `json:"main_in"`
	MainOut        int64 `json:"main_out"`
	SubIn          int64 `json:"sub_in"`
	SubOut         int64 `json:"sub_out"`
	CacheRead      int64 `json:"cache_read"`
	MainCacheWrite int64 `json:"main_cache_write"`
	SubCacheWrite  int64 `json:"sub_cache_write"`
	MainReasoning  int64 `json:"main_reasoning"`
	SubReasoning   int64 `json:"sub_reasoning"`
}

func (t *TokensAgg) add(sessionID string, in, out, cacheRead, cacheWrite, reasoning int64) {
	if isSubagent(sessionID) {
		t.SubIn += in
		t.SubOut += out
		t.SubCacheWrite += cacheWrite
		t.SubReasoning += reasoning
	} else {
		t.MainIn += in
		t.MainOut += out
		t.MainCacheWrite += cacheWrite
		t.MainReasoning += reasoning
	}
	t.CacheRead += cacheRead
}

// SessionBrief 是 top5_sessions 元素。Tokens 恒为窗口级真实口径（与
// session_cache.tokens 同源），跨日窗口的逐日日报中亦复用该窗口级值。
// v2 起携带请求级水位口径字段（peak/over_*/non_cache 等，供异常详情展示）。
type SessionBrief struct {
	SessionID       string    `json:"session_id"`
	Title           string    `json:"title"`
	AgentKind       string    `json:"agent_kind"`
	Model           string    `json:"model,omitempty"`     // 窗口内主力模型（请求数最多，并列取字典序最小）
	Tokens          int64     `json:"tokens"`              // 真实口径 in+out（剔幻影）
	PeakInput       int64     `json:"peak_input"`          // MAX(input_tokens)（剔幻影行）
	PeakTime        int64     `json:"peak_time,omitempty"` // peak 请求 started_at（epoch ms；无真实请求 0）
	NonCacheTotal   int64     `json:"non_cache_total"`     // SUM(input−cache_read)（剔幻影行，负值钳零）
	CacheWriteTotal int64     `json:"cache_write_total"`
	ReasoningTotal  int64     `json:"reasoning_total"`
	Requests        int       `json:"requests"`           // 全部请求行数（含幻影行）
	Turns           int       `json:"turns"`              // COUNT DISTINCT turn_id（空 turn_id 不计）
	Over300K        int       `json:"over_300k_requests"` // 请求级 input>300K 数（剔幻影行）
	Over900K        int       `json:"over_900k_requests"` // 请求级 input≥900K 数（剔幻影行）
	ErrorRequests   int       `json:"error_requests"`     // status!='completed' 且非空 的请求数
	Anomalies       []Anomaly `json:"anomalies"`
}

// ModelAgg 是窗口内按模型的 token 聚合（真实口径；v2 起不再截 top8，
// 由 UI 自取排序）。Sessions=该模型出现过的去重会话数；纯幻影行也注册
// 模型键（token 记 0），与 usage_snapshot 分组口径一致。
type ModelAgg struct {
	Model      string `json:"model"`
	In         int64  `json:"in"`
	Out        int64  `json:"out"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	Sessions   int    `json:"sessions"`
}

// PhantomStat 汇总幻影峰值：Requests/Sessions 为剔除行数与涉及会话数，
// Pure/Partial 按 non_cache ≤2K 分类（判别式两种实录形态）。
type PhantomStat struct {
	Requests int `json:"requests"`
	Sessions int `json:"sessions"`
	Pure     int `json:"pure"`
	Partial  int `json:"partial"`
}

// Result 是一次分析窗口的摘要（stdout 打印 + daily_report.summary_json 载体）。
type Result struct {
	Window           string         `json:"window"` // "YYYY-MM-DD~YYYY-MM-DD"（含首尾）
	SessionsTotal    int            `json:"sessions_total"`
	SubagentSessions int            `json:"subagent_sessions"`
	MainSessions     int            `json:"main_sessions"`
	Tokens           TokensAgg      `json:"tokens"`     // 真实口径（幻影行已剔除）
	TokensRaw        TokensAgg      `json:"tokens_raw"` // 含幻影口径
	Models           []ModelAgg     `json:"models"`     // 按模型聚合（真实口径，In 降序）
	Phantom          PhantomStat    `json:"phantom"`
	Top5Sessions     []SessionBrief `json:"top5_sessions"`
	ToolErrorsTotal  int            `json:"tool_errors_total"`
	// Cluster 仅窗口级 Result 携带（日报为逐日切片，聚类跨整窗，不重复计入）。
	Cluster *ClusterStat `json:"cluster,omitempty"`
}

// usageRow 对应 model_usage 一行（=一次 attempt；scout 实测当前库
// logical_request_id 与行 1:1，attempt_index 保留以支持未来重试多行）。
// v2 起扩列：cache_write/reasoning/turn_id/status/error_*（水位重算与
// 会话详情数据源；error_* 仅留存，聚类错误源在 tool_usage/part）。
type usageRow struct {
	ID               string
	LogicalRequestID string
	AttemptIndex     int64
	SessionID        string
	ModelID          string
	StartedAt        int64 // epoch 毫秒（scout 实测）
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64 // cache_creation_input_tokens
	ReasoningTokens  int64
	TurnID           string // 可空（NULL→""，不进 distinct turns 计数）
	Status           string // 可空；'' != error 不计数（与 SQL NULL 语义对齐）
	ErrorType        string // 留存（请求级错误明细，T1b 会话详情用）
	ErrorMessage     string // 同上
	QuerySource      string // 软信号列（subagent/main_turn/compact/...）；旧库缺列降级为 ""
}

type phantomInfo struct{ pure bool }

type sessionMeta struct{ Title string }

// sessionStat 是会话体检的窗口级累计。real 与全部水位字段（peak/over_*/
// nonCache/cacheWrite/reasoning）为真实口径（幻影行剔除——幻影是缓存
// 双计伪峰，计入会把超限纪律误报到 artifact 上）；requests/turns/
// errorRequests/retries 为事件口径（请求确实发生过，幻影行也计）。
type sessionStat struct {
	id       string
	sub      bool
	real     int64 // 真实口径 in+out（幻影行剔除）
	retries  int   // attempt_index≥2 的 distinct logical_request_id 数
	errParts int
	lastDate string

	peakInput       int64           // MAX(input_tokens)（真实口径）
	peakTime        int64           // peak 请求 started_at（epoch ms；并列取首现）
	firstTime       int64           // 首条请求 started_at（epoch ms；v15 first_ts 数据源）
	over300k        int             // input>300K 请求数（真实口径）
	over900k        int             // input≥900K 请求数（真实口径）
	nonCacheTotal   int64           // SUM(input−cache_read)，负值钳零（真实口径）
	cacheWriteTotal int64           // SUM(cache_creation)（真实口径）
	reasoningTotal  int64           // SUM(reasoning)（真实口径）
	inTotal         int64           // SUM(input)（真实口径；v2 会话详情/API 分维度展示）
	outTotal        int64           // SUM(output)（真实口径）
	cacheReadTotal  int64           // SUM(cache_read)（真实口径）
	requests        int             // 全部请求行数（含幻影行）
	turnsSeen       map[string]bool // distinct 非空 turn_id
	modelCount      map[string]int  // 模型 → 请求数（主力模型选举）
	errorRequests   int             // status 非空且 !='completed' 的请求数
}

// ToolError 是一条工具错误的归一化记录。主源 tool_usage 结构化列，
// part 表作补充源（同事件双源按 callID 去重）；Message 为归一化文本
// （"String:" 截断）并截 errMaxRunes rune；聚类签名即从 Message 派生。
type ToolError struct {
	Category   string `json:"category"` // 十类分类（categorizeError，顺序敏感）
	Tool       string `json:"tool"`
	Message    string `json:"message"`
	Target     string `json:"target,omitempty"` // part 源 state.input 的 file_path/url/command/description（tool_usage 源无入参，恒空）
	Time       int64  `json:"time"`             // epoch 毫秒（tool_usage.started_at / part.time_created）
	SessionID  string `json:"session_id"`
	RawStatus  string `json:"raw_status"`            // tool_usage.status / part state.status
	Healed     bool   `json:"healed"`                // 同 (session_id,tool_name) 错误后 healedWindowMs 内有 completed 行（仅 tool_usage 主源判定；part 补充源无结构化对照恒 false）
	LessonHint string `json:"lesson_hint,omitempty"` // 会话级教训提示（httpapi 侧按最早错误日期注入 zkb entry 计数；空=无相关教训）
}

// healedWindowMs 是自愈判定窗口：错误行之后该毫秒数内同 (session_id,
// tool_name) 出现 status='completed' 视为已自愈（5 分钟覆盖工具重试节奏）。
const healedWindowMs = 300000

// errMaxRunes 是 ToolError.Message/Target 的展示截断（原 110 对齐 AIAgent
// export_report.py；2026-09-13 提至 300 与 representMaxRunes 对齐）。
// 不变量：errMaxRunes ≥ cluster.go 的 signatureMaxRunes，否则 Message 截断
// 泄漏进聚类签名——全文长度落在 (signatureMaxRunes, errMaxRunes] 或归一
// 膨胀跨过 errMaxRunes 的错误，因运行版本不同产生不同签名 → 同错误分两簇。
const errMaxRunes = 300

// RoDSN 生成只读 DSN：mode=ro + busy_timeout（绝不写 ZCode 库）。
// 路径 URI 元字符转义与 store.dsn 同款。导出供 scheduler（增量变化
// 检测）/ops exporter（统计快照）复用同一转义语义。
func RoDSN(path string) string {
	p := filepath.ToSlash(path)
	p = strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(p)
	return "file:" + p + "?mode=ro&_pragma=busy_timeout(2000)"
}

// MinStartedAtDate 返回 ZCode db 最早请求的本地自然日 00:00——供 CLI
// --backfill 的缺省窗口起点。背景：自动统计链（CLI 缺省=昨天/每日兜底/
// incrLoop=今日）窗口上限都是"昨天+今天"，历史空档（换机/首次部署前）
// 需显式回填，否则 usage_snapshot 早期日期永远缺行（2026-09-12 8 月
// 全零事故的根因）。
func MinStartedAtDate(zcodeDB string) (time.Time, error) {
	db, err := sql.Open("sqlite", RoDSN(zcodeDB))
	if err != nil {
		return time.Time{}, fmt.Errorf("打开 ZCode db %s: %w", zcodeDB, err)
	}
	defer db.Close()
	var ms *int64
	if err := db.QueryRow(`SELECT MIN(started_at) FROM model_usage`).Scan(&ms); err != nil {
		return time.Time{}, fmt.Errorf("查 MIN(started_at): %w", err)
	}
	if ms == nil || *ms == 0 {
		return time.Time{}, fmt.Errorf("ZCode db 无 model_usage 数据，无法回填")
	}
	t := time.UnixMilli(*ms).In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location()), nil
}

// Run 执行一次分析窗口：读 ZCode 库 → 幻影判别 → 三表幂等写入，
// 返回窗口级摘要。空窗口（无任何数据）同样产出零值日报（有追溯信号）。
func Run(opts Options) (*Result, error) {
	if opts.ZCodeDB == "" || opts.DataDir == "" {
		return nil, fmt.Errorf("analyze: ZCodeDB 与 DataDir 必填")
	}
	if !opts.Since.Before(opts.Until) {
		return nil, fmt.Errorf("analyze: 窗口非法 since=%s until=%s（since 须早于 until）",
			opts.Since.Format("2006-01-02"), opts.Until.Format("2006-01-02"))
	}
	// modernc.org/sqlite driver 由 store 包 blank import 注册。
	db, err := sql.Open("sqlite", RoDSN(opts.ZCodeDB))
	if err != nil {
		return nil, fmt.Errorf("打开 ZCode db %s: %w", opts.ZCodeDB, err)
	}
	defer db.Close()
	if err := verifySchema(db); err != nil {
		return nil, err
	}

	rows, err := loadUsage(db, opts.Since, opts.Until)
	if err != nil {
		return nil, err
	}
	sentinels, err := loadSentinels(db, &opts.Since)
	if err != nil {
		return nil, err
	}
	phantoms := detectPhantoms(rows, sentinels)
	retries := retryCounts(rows)
	meta := loadSessionMeta(db, sessionIDs(rows))
	errParts, err := loadToolErrors(db, opts.Since, opts.Until)
	if err != nil {
		return nil, err
	}
	stats := computeSessionStats(rows, phantoms, retries, errParts)

	st, err := store.Open(opts.DataDir)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	if err := st.UpsertUsageSnapshots(buildSnapshots(rows, phantoms)); err != nil {
		return nil, err
	}
	healthRows := make([]store.SessionHealthRow, 0, len(stats))
	for id, hs := range stats {
		aj, err := json.Marshal(anomaliesFor(hs))
		if err != nil {
			return nil, err
		}
		healthRows = append(healthRows, store.SessionHealthRow{
			SessionID: id, Date: hs.lastDate, Tokens: hs.real, AnomaliesJSON: string(aj)})
	}
	if err := st.UpsertSessionHealth(healthRows); err != nil {
		return nil, err
	}

	window := windowString(opts.Since, opts.Until)
	for _, d := range eachDay(opts.Since, opts.Until) {
		dayRows := rowsInRange(rows, d, d.AddDate(0, 0, 1))
		res := buildResult(window, dayRows, phantoms, stats, meta, errCountIn(errParts, dateOfStr(d)))
		aj, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		if err := st.UpsertDailyReport(dateOfStr(d), string(aj)); err != nil {
			return nil, err
		}
	}
	res := buildResult(window, rows, phantoms, stats, meta, len(errParts))
	if opts.SkipCluster {
		// 增量模式：三表 upsert 已完成即返回，聚类交每日兜底 Run——
		// 增量重跑会使 clusterCandidates 的 WindowCounts 窗口键膨胀。
		return &res, nil
	}
	// T6 聚类阶段（同窗口、接体检后）：error part → 签名分组 → candidate upsert。
	cluster, err := opts.clusterCandidates(st, errParts, time.Now())
	if err != nil {
		return nil, err
	}
	res.Cluster = cluster
	return &res, nil
}

// schemaRequired 列出 analyze 依赖的表与列（message 本版未查询，
// 属 T6 错误聚类预留契约，一并 fail-closed 探测）。v2 扩：model_usage
// 水位/状态列、tool_usage 结构化错误源（缺列即报 schema 变更，绝不降级）。
var schemaRequired = map[string][]string{
	"model_usage": {"id", "logical_request_id", "attempt_index", "session_id",
		"model_id", "started_at", "input_tokens", "output_tokens",
		"cache_read_input_tokens", "cache_creation_input_tokens",
		"reasoning_tokens", "turn_id", "status", "error_type", "error_message"},
	"session": {"id", "title", "time_created"},
	"message": {"id", "session_id", "time_created", "data"},
	"part":    {"session_id", "time_created", "data"},
	// tool_usage 时间列实测为 started_at（无 time_created）；error_code
	// 属同族结构化错误契约一并探测，本版未查询。
	"tool_usage": {"session_id", "tool_call_id", "tool_name", "status",
		"error_type", "error_code", "error_message", "exit_code", "started_at"},
}

// verifySchema fail-closed：缺表/缺列报"ZCode schema 变更，需升级 zb"。
func verifySchema(db *sql.DB) error {
	tables := make([]string, 0, len(schemaRequired))
	for t := range schemaRequired {
		tables = append(tables, t)
	}
	sort.Strings(tables) // map 迭代序随机，排序保证报错稳定
	for _, table := range tables {
		rows, err := db.Query("PRAGMA table_info(" + table + ")") // 表名来自内部白名单，无注入
		if err != nil {
			return fmt.Errorf("ZCode schema 变更，需升级 zb：读 %s 失败: %w", table, err)
		}
		cols := map[string]bool{}
		for rows.Next() {
			var cid int
			var name, ctype string
			var notNull, pk int
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
				rows.Close()
				return fmt.Errorf("ZCode schema 变更，需升级 zb：%s 元数据异常: %w", table, err)
			}
			cols[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("ZCode schema 变更，需升级 zb：%s 元数据读取: %w", table, err)
		}
		rows.Close()
		for _, c := range schemaRequired[table] {
			if !cols[c] {
				return fmt.Errorf("ZCode schema 变更，需升级 zb：%s 缺列 %q", table, c)
			}
		}
	}
	return nil
}

func loadUsage(db *sql.DB, since, until time.Time) ([]usageRow, error) {
	return loadUsageIn(db, &since, &until, "")
}

// loadUsageIn 是 loadUsage 的可参数化内核：since/until 为 nil 时不限时间，
// sessionID 非空时只取该会话的行（/api/sessions/{id}/anomalies 会话详情用）。
func loadUsageIn(db *sql.DB, since, until *time.Time, sessionID string) ([]usageRow, error) {
	// query_source 是软信号列（真库 2026-10 起才有）：缺列降级为空串继续，
	// 不入 schemaRequired fail-closed——它只服务压缩豁免（防误剔的防御性
	// 优化），缺信号不应阻断统计；旧库/测试夹具行为与现状完全一致。
	hasQS := hasColumn(db, "model_usage", "query_source")
	q := `SELECT id, logical_request_id, attempt_index, session_id, model_id,
		started_at, input_tokens, output_tokens, cache_read_input_tokens,
		cache_creation_input_tokens, reasoning_tokens, turn_id, status, error_type, error_message`
	if hasQS {
		q += `, query_source`
	}
	q += ` FROM model_usage WHERE 1=1`
	args := []any{}
	if since != nil {
		q += ` AND started_at >= ?`
		args = append(args, since.UnixMilli())
	}
	if until != nil {
		q += ` AND started_at < ?`
		args = append(args, until.UnixMilli())
	}
	if sessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("读 model_usage: %w", err)
	}
	defer rows.Close()
	var out []usageRow
	for rows.Next() {
		var r usageRow
		var turnID, status, errType, errMsg sql.NullString // 可空列（schema 只保证存在不保证 NOT NULL）
		dest := []any{&r.ID, &r.LogicalRequestID, &r.AttemptIndex, &r.SessionID,
			&r.ModelID, &r.StartedAt, &r.InputTokens, &r.OutputTokens, &r.CacheReadTokens,
			&r.CacheWriteTokens, &r.ReasoningTokens, &turnID, &status, &errType, &errMsg}
		var querySource sql.NullString
		if hasQS {
			dest = append(dest, &querySource)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("读 model_usage 行: %w", err)
		}
		r.TurnID, r.Status, r.ErrorType, r.ErrorMessage =
			turnID.String, status.String, errType.String, errMsg.String
		if hasQS {
			r.QuerySource = querySource.String
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// hasColumn 只读探测列是否存在（表名来自内部白名单，无注入面）。
// 服务软信号列：探测失败按缺列处理（false），由调用方降级。
func hasColumn(db *sql.DB, table, col string) bool {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false
		}
		if name == col {
			return true
		}
	}
	return false
}

// loadSentinels 取「窗口起点前、每会话最后一行」作午夜哨兵：incrLoop/每日
// 窗口按 00:00 切，跨午夜会话的首行在窗口内只剩 i+1 单邻居，连续大会话
// （昨 900K/今 900K）会被单邻比误判孤峰剔除。按 session 分组取 MAX 一行，
// 窗口内会话数有限，无放大风险。同 MAX 时刻并列行按 (attempt_index,id) 取
// 尾（与 detectPhantoms 排序尾一致，确定性）。哨兵只参与幻影邻比，绝不进
// 统计。since=nil（全时段查询）无窗口起点即无哨兵，返回 nil。
func loadSentinels(db *sql.DB, since *time.Time) (map[string]usageRow, error) {
	if since == nil {
		return nil, nil
	}
	q := `SELECT m.session_id, m.attempt_index, m.id, m.started_at, m.input_tokens
		FROM model_usage m
		JOIN (SELECT session_id, MAX(started_at) AS mx FROM model_usage
			WHERE started_at < ? GROUP BY session_id) t
		ON m.session_id = t.session_id AND m.started_at = t.mx`
	rows, err := db.Query(q, since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("读幻影哨兵: %w", err)
	}
	defer rows.Close()
	out := map[string]usageRow{}
	for rows.Next() {
		var r usageRow
		if err := rows.Scan(&r.SessionID, &r.AttemptIndex, &r.ID, &r.StartedAt, &r.InputTokens); err != nil {
			return nil, fmt.Errorf("读幻影哨兵行: %w", err)
		}
		if cur, ok := out[r.SessionID]; ok &&
			(r.AttemptIndex < cur.AttemptIndex ||
				(r.AttemptIndex == cur.AttemptIndex && r.ID < cur.ID)) {
			continue // 同刻并列取尾
		}
		out[r.SessionID] = r
	}
	return out, rows.Err()
}

// detectPhantoms 按会话全量序列（窗口内切片，started_at 升序）判幻影峰值。
// 返回 幻影行ID → pure 标记。禁预过滤（知识库教训：WHERE input>300K 预筛
// 会使紧邻消失致误判）；首尾元素与仅有的一个紧邻比较，无邻居不判定。
// sentinels（可 nil）：每会话「窗口起点前最后一行」哨兵，前插 seq[0] 参与
// i-1 邻比，自身绝不判定、绝不进 out（下标 start=1 显式跳过）——哨兵
// started_at < 窗口起点 ≤ 窗口内任意行，前插后升序天然成立，无需重排。
// compact 行豁免：压缩轮是平台行为非重复计费，真库实测 in=379K/
// non_cache=2135 与 pure 形态仅差 87 tokens，一旦邻居 input<172K 即被误
// 剔，系统性低估真实消耗——故不判幻影、绝不进 out；但仍正常计入 token
// 统计与 over_300k（压缩=上下文超限证据，计入是正确信号）。
func detectPhantoms(rows []usageRow, sentinels map[string]usageRow) map[string]phantomInfo {
	bySess := map[string][]usageRow{}
	for _, r := range rows {
		bySess[r.SessionID] = append(bySess[r.SessionID], r)
	}
	out := map[string]phantomInfo{}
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
		start := 0
		if sent, ok := sentinels[sid]; ok {
			seq = append([]usageRow{sent}, seq...)
			start = 1 // 哨兵只作 i-1 邻居，自身不判定
		}
		for i := start; i < len(seq); i++ {
			r := seq[i]
			if r.QuerySource == "compact" {
				continue // 压缩轮豁免（见上注释）
			}
			if r.InputTokens <= phantomMinInput {
				continue
			}
			peak, hasNeighbor := true, false
			for _, j := range [2]int{i - 1, i + 1} {
				if j < 0 || j >= len(seq) {
					continue
				}
				hasNeighbor = true
				if float64(r.InputTokens) <= phantomNeighborMul*float64(seq[j].InputTokens) {
					peak = false
					break
				}
			}
			if !peak || !hasNeighbor {
				continue
			}
			nonCache := r.InputTokens - r.CacheReadTokens
			if nonCache < 0 {
				nonCache = 0 // 防御：实测恒 input>=cache_read，负值钳零
			}
			out[r.ID] = phantomInfo{pure: nonCache <= phantomPureNonCache}
		}
	}
	return out
}

// retryCounts 统计每会话 attempt_index≥2 的 distinct logical_request_id 数。
func retryCounts(rows []usageRow) map[string]int {
	seen := map[string]map[string]bool{}
	for _, r := range rows {
		if r.AttemptIndex >= 2 {
			if seen[r.SessionID] == nil {
				seen[r.SessionID] = map[string]bool{}
			}
			seen[r.SessionID][r.LogicalRequestID] = true
		}
	}
	m := map[string]int{}
	for sid, rids := range seen {
		m[sid] = len(rids)
	}
	return m
}

// loadSessionMeta 批量读窗口内会话的 title（分批 IN，避免变量数上限）。
func loadSessionMeta(db *sql.DB, ids []string) map[string]sessionMeta {
	out := map[string]sessionMeta{}
	const batch = 500
	for start := 0; start < len(ids); start += batch {
		end := start + batch
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := "SELECT id, title FROM session WHERE id IN (?" +
			strings.Repeat(",?", len(chunk)-1) + ")"
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := db.Query(q, args...)
		if err != nil {
			continue // title 缺失不致命（fail-open：体检降级为无标题）
		}
		for rows.Next() {
			var id string
			var title sql.NullString
			if rows.Scan(&id, &title) == nil {
				out[id] = sessionMeta{Title: title.String}
			}
		}
		rows.Close()
	}
	return out
}

// loadToolErrors 读窗口内工具错误，双源合一：
//   - 主源 tool_usage 结构化列（status='error'，时间列 started_at）；
//   - 补充源 part 表（data JSON 顶层 tool 名 + state.error/state.input）——
//     同一错误事件双源各记一行，按 callID（part 顶层 callID ↔
//     tool_usage.tool_call_id）去重，tool_usage 未覆盖的 part 错误
//     （旧数据/未入表工具）才计入补充。
//
// part 侧沿用 LIKE 预筛 status:"error"（实测库为紧凑 JSON 序列化）+ Go 侧
// 精判。输出按 (Time, SessionID, Tool, Message) 排序保证重跑幂等。
func loadToolErrors(db *sql.DB, since, until time.Time) ([]ToolError, error) {
	return loadToolErrorsIn(db, &since, &until, "")
}

// loadToolErrorsIn 是 loadToolErrors 的可参数化内核：since/until 为 nil 时
// 不限时间，sessionID 非空时两个源都按会话过滤（会话详情端点用）。
func loadToolErrorsIn(db *sql.DB, since, until *time.Time, sessionID string) ([]ToolError, error) {
	out, seenCalls, err := toolUsageErrorsIn(db, since, until, sessionID)
	if err != nil {
		return nil, err
	}

	pq := `SELECT session_id, time_created, data FROM part
		WHERE data LIKE ?`
	pargs := []any{`%"status":"error"%`}
	if since != nil {
		pq += ` AND time_created >= ?`
		pargs = append(pargs, since.UnixMilli())
	}
	if until != nil {
		pq += ` AND time_created < ?`
		pargs = append(pargs, until.UnixMilli())
	}
	if sessionID != "" {
		pq += ` AND session_id = ?`
		pargs = append(pargs, sessionID)
	}
	prows, err := db.Query(pq, pargs...)
	if err != nil {
		return nil, fmt.Errorf("读 part: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var sid string
		var tc int64
		var data string
		if err := prows.Scan(&sid, &tc, &data); err != nil {
			return nil, fmt.Errorf("读 part 行: %w", err)
		}
		var p struct {
			Type   string `json:"type"`
			CallID string `json:"callID"`
			Tool   string `json:"tool"`
			State  *struct {
				Status string `json:"status"`
				Error  any    `json:"error"`
				Input  any    `json:"input"`
			} `json:"state"`
		}
		if json.Unmarshal([]byte(data), &p) != nil {
			continue // 预筛命中的脏行跳过（非 tool 或非法 JSON 不计数）
		}
		if p.Type != "tool" || p.State == nil {
			continue
		}
		if p.State.Status != "error" && p.State.Error == nil {
			continue
		}
		if p.CallID != "" && seenCalls[p.CallID] {
			continue // tool_usage 主源已计（同事件去重）
		}
		msg := normalizeErrorText(errText(p.State.Error))
		// part JSON 无 errorType 字段，取消只能按客户端文案子串兜底——
		// 客户端文案变更即失效（版本敏感豁免，属已知残留）；权威剔除
		// 信号是主源 error_type（T2，2026-09-20）。
		if strings.Contains(msg, " was cancelled") ||
			strings.Contains(msg, "interrupted during streaming recovery") {
			continue
		}
		out = append(out, ToolError{
			Category: categorizeError(msg), Tool: p.Tool,
			Message: truncateRunes(msg, errMaxRunes),
			Target:  targetOf(p.State.Input),
			Time:    tc, SessionID: sid, RawStatus: p.State.Status})
	}
	if err := prows.Err(); err != nil {
		return nil, fmt.Errorf("读 part 读取: %w", err)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Time != out[j].Time {
			return out[i].Time < out[j].Time
		}
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		if out[i].Tool != out[j].Tool {
			return out[i].Tool < out[j].Tool
		}
		return out[i].Message < out[j].Message
	})
	return out, nil
}

// cancelledErrTypes 是错误统计链统一剔除的取消类 error_type 集合
// （2026-09-20 拍板：取消不构成"该吸取教训的错误"；db 无信号区分用户
// 主动 Esc 与系统中断，取消类整体剔除，量小损失可忽略）。sessionquery.go
// 三个聚合出口与 trendCompletedBy 子查询共用 cancelExcludePredicate，
// 两侧集合必须同步维护。
var cancelledErrTypes = map[string]bool{
	"tool_cancelled":                   true,
	"stream_recovery_interrupted_tool": true,
}

// cancelExcludePredicate 是 cancelledErrTypes 的 SQL 谓词形态（常量字符串
// 拼接，无用户输入参与=无注入面；集合变更须同步上方 map）。error_type
// IS NULL 必须显式放行——SQL 三值逻辑下 NULL NOT IN (...) 结果为 NULL，
// WHERE 视为假，历史/fixture 的未分类错误行会被整体误剔除。
const cancelExcludePredicate = ` AND (error_type IS NULL OR error_type NOT IN ('tool_cancelled','stream_recovery_interrupted_tool'))`

// toolUsageErrorsIn 只读 tool_usage 主源（结构化列，行数少）。日列表的
// tool_errors 计数单用此源（不扫 part LIKE 全表）；返回 seenCalls 供
// 双源调用方做 part 补充源去重。取消类 error_type 行不进输出但照常计入
// seenCalls——part 补充源按 callID 去重，取消行不填会出现 callID 缺口，
// part 侧同名行成孪生泄漏（T2 领域致命项）。
func toolUsageErrorsIn(db *sql.DB, since, until *time.Time, sessionID string) ([]ToolError, map[string]bool, error) {
	var out []ToolError
	seenCalls := map[string]bool{}

	tq := `SELECT session_id, tool_call_id, tool_name, status, error_type, error_message, started_at
		FROM tool_usage WHERE status='error'`
	targs := []any{}
	if since != nil {
		tq += ` AND started_at >= ?`
		targs = append(targs, since.UnixMilli())
	}
	if until != nil {
		tq += ` AND started_at < ?`
		targs = append(targs, until.UnixMilli())
	}
	if sessionID != "" {
		tq += ` AND session_id = ?`
		targs = append(targs, sessionID)
	}
	trows, err := db.Query(tq, targs...)
	if err != nil {
		return nil, nil, fmt.Errorf("读 tool_usage: %w", err)
	}
	defer trows.Close()
	for trows.Next() {
		var sid, tool, status string
		var callID, errType, errMsg sql.NullString
		var ts int64
		if err := trows.Scan(&sid, &callID, &tool, &status, &errType, &errMsg, &ts); err != nil {
			return nil, nil, fmt.Errorf("读 tool_usage 行: %w", err)
		}
		if callID.String != "" {
			seenCalls[callID.String] = true // part 补充源按此去重（取消行也填，防孪生泄漏）
		}
		if cancelledErrTypes[errType.String] {
			continue // 取消类剔除：不进输出（限定 error_type 精确集合，禁文案匹配）
		}
		msg := normalizeErrorText(errMsg.String)
		// 自愈判定：错误全库仅数百行，逐行 EXISTS 可接受（不改主查询结构；
		// tool_usage(session_id,tool_name) 组合小，索引压力可控）。
		healed := false
		err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM tool_usage c
			WHERE c.session_id=? AND c.tool_name=? AND c.status='completed'
			AND c.started_at > ? AND c.started_at <= ?)`,
			sid, tool, ts, ts+healedWindowMs).Scan(&healed)
		if err != nil && err != sql.ErrNoRows {
			return nil, nil, fmt.Errorf("查自愈: %w", err)
		}
		out = append(out, ToolError{
			Category: categorizeError(msg), Tool: tool,
			Message: truncateRunes(msg, errMaxRunes),
			Time:    ts, SessionID: sid, RawStatus: status, Healed: healed})
	}
	if err := trows.Err(); err != nil {
		return nil, nil, fmt.Errorf("读 tool_usage 读取: %w", err)
	}
	return out, seenCalls, nil
}

// normalizeErrorText 归一化错误文本："String to replace not found" 类错误在
// "String:" 之后携带每次不同的 old_string 主体，在 "String:" 处截断归一，
// 使同因错误聚到同一签名/分类（AIAgent export_report.py 实证形态）。
func normalizeErrorText(msg string) string {
	if strings.Contains(msg, "String to replace not found") {
		if i := strings.Index(msg, "String:"); i >= 0 {
			msg = msg[:i]
		}
	}
	return strings.TrimSpace(msg)
}

// glmQuotaErrorCode 是 GLM 配额超限错误码（周/月限额；错误文本实证形态
// 如 "code: 1310"/"error 1310" 上下文）。匹配须锚定独立数字（前后非
// 数字），防 "13100"、"ts=11310" 等任意数字串误判。
const glmQuotaErrorCode = "1310"

// containsErrorCode 判 msg 是否含独立的错误码子串（前后均非数字——
// "11310"/"13100" 内嵌的 "1310" 不算命中）。
func containsErrorCode(msg, code string) bool {
	off := 0
	for {
		i := strings.Index(msg[off:], code)
		if i < 0 {
			return false
		}
		i += off // 命中绝对起点
		end := i + len(code)
		if (i == 0 || !isDigitByte(msg[i-1])) && (end == len(msg) || !isDigitByte(msg[end])) {
			return true
		}
		off = end
	}
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// categorizeError 十类分类（移植 AIAgent export_report.py categorize()，
// 子串匹配顺序敏感，禁重排）。空文本/未命中归 other。
func categorizeError(msg string) string {
	switch {
	case strings.Contains(msg, "has not been read yet"):
		return "not-read-yet"
	case strings.Contains(msg, "modified since read"):
		return "modified-since-read"
	case strings.Contains(msg, "String to replace not found"):
		return "old-string-not-found"
	case strings.Contains(msg, "off-peak"):
		return "off-peak-ticket"
	case containsErrorCode(msg, glmQuotaErrorCode) || strings.Contains(msg, "rate_limited"):
		return "quota-limit"
	case strings.Contains(msg, "Agent was cancelled"):
		return "agent-cancelled"
	case strings.Contains(msg, "Bash was cancelled"):
		return "bash-cancelled"
	case strings.Contains(msg, "ECONNRESET") || strings.Contains(msg, "TLS"):
		return "network-tls"
	case strings.Contains(msg, "inputSchema"):
		return "input-schema"
	}
	return "other"
}

// targetOf 从 part state.input 提取错误目标（file_path 首选，次 url/
// command/description——export_report.py 同序），截 errMaxRunes rune。
func targetOf(input any) string {
	m, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"file_path", "url", "command", "description"} {
		if v, ok := m[k].(string); ok && v != "" {
			return truncateRunes(v, errMaxRunes)
		}
	}
	return ""
}

// errText 抽取 state.error 的文本形态：字符串原样（scout 实测形态）；
// 非字符串值（结构体等未来形态）兜底转紧凑 JSON 串——保聚类可用、不丢行。
func errText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "" // 不可序列化值（理论不可达）：文本为空，聚类侧跳过
		}
		return string(b)
	}
}

func computeSessionStats(rows []usageRow, phantoms map[string]phantomInfo,
	retries map[string]int, errParts []ToolError) map[string]*sessionStat {
	errCount := map[string]int{}
	for _, e := range errParts {
		errCount[e.SessionID]++
	}
	m := map[string]*sessionStat{}
	get := func(sid string) *sessionStat {
		st := m[sid]
		if st == nil {
			st = &sessionStat{id: sid, sub: isSubagent(sid),
				turnsSeen: map[string]bool{}, modelCount: map[string]int{}}
			m[sid] = st
		}
		return st
	}
	for _, r := range rows {
		st := get(r.SessionID)
		st.requests++
		if d := dateOf(r.StartedAt); d > st.lastDate {
			st.lastDate = d
		}
		// v15 first_ts 数据源：窗口内首条请求时刻（事件口径——幻影行也
		// 占时刻，与 requests 同层；0=尚未见行，首行必写）。
		if st.firstTime == 0 || r.StartedAt < st.firstTime {
			st.firstTime = r.StartedAt
		}
		// 事件口径（幻影行也计）：请求/turn/错误请求/主力模型选举。
		if r.TurnID != "" {
			st.turnsSeen[r.TurnID] = true
		}
		if r.Status != "" && r.Status != "completed" {
			st.errorRequests++
		}
		if r.ModelID != "" {
			st.modelCount[r.ModelID]++
		}
		if _, isPh := phantoms[r.ID]; isPh {
			continue // 幻影行不计真实口径（知识库：声称超限前先剔孤峰）
		}
		// 真实口径（水位重算，废弃会话累计判限）。
		st.real += r.InputTokens + r.OutputTokens
		st.inTotal += r.InputTokens
		st.outTotal += r.OutputTokens
		st.cacheReadTotal += r.CacheReadTokens
		if r.InputTokens > st.peakInput {
			st.peakInput, st.peakTime = r.InputTokens, r.StartedAt
		}
		if r.InputTokens > ctxOverDisciplineInput {
			st.over300k++
		}
		if r.InputTokens >= ctxNearHardLimitInput {
			st.over900k++
		}
		nonCache := r.InputTokens - r.CacheReadTokens
		if nonCache < 0 {
			nonCache = 0 // 防御：实测恒 input>=cache_read，负值钳零
		}
		st.nonCacheTotal += nonCache
		st.cacheWriteTotal += r.CacheWriteTokens
		st.reasoningTotal += r.ReasoningTokens
	}
	for sid, n := range retries {
		get(sid).retries = n
	}
	for sid, n := range errCount {
		get(sid).errParts = n
	}
	return m
}

// anomaliesFor 恒定顺序输出体检异常（水位超限 → 高重试 → 工具错误）。
func anomaliesFor(st *sessionStat) []Anomaly {
	out := []Anomaly{}
	if st.over300k > 0 {
		out = append(out, Anomaly{Type: AnomalyCtxOverDiscipline, Count: st.over300k, Params: st.ctxParams()})
	}
	if st.over900k > 0 {
		out = append(out, Anomaly{Type: AnomalyCtxNearHardlimit, Count: st.over900k, Params: st.ctxParams()})
	}
	if st.retries > highRetryLimit {
		out = append(out, Anomaly{Type: AnomalyHighRetry, Count: st.retries})
	}
	if st.errParts > 0 {
		out = append(out, Anomaly{Type: AnomalyToolErrors, Count: st.errParts})
	}
	return out
}

// ctxParams 携带水位上下文（params 契约键：peak_input/peak_time/
// over_300k_requests/over_900k_requests/non_cache_total）。
func (st *sessionStat) ctxParams() map[string]any {
	return map[string]any{
		"peak_input":         st.peakInput,
		"peak_time":          st.peakTime,
		"over_300k_requests": st.over300k,
		"over_900k_requests": st.over900k,
		"non_cache_total":    st.nonCacheTotal,
	}
}

// dominantModel 选会话主力模型：请求数最多，并列取字典序最小（确定性）。
func (st *sessionStat) dominantModel() string {
	best := ""
	bestN := -1
	for m, n := range st.modelCount {
		if n > bestN || (n == bestN && m < best) {
			best, bestN = m, n
		}
	}
	return best
}

// buildSnapshots 聚合真实口径 usage_snapshot 行（幻影行不进 token 列，
// 但其计数记入 phantom 列），按 (date,session,model) 分组、首现序稳定输出。
func buildSnapshots(rows []usageRow, phantoms map[string]phantomInfo) []store.UsageRow {
	type key struct{ date, sid, model string }
	type acc struct {
		in, out, cr, cw, rn, phantom int64
	}
	var order []key
	m := map[key]*acc{}
	for _, r := range rows {
		k := key{dateOf(r.StartedAt), r.SessionID, r.ModelID}
		a := m[k]
		if a == nil {
			a = &acc{}
			m[k] = a
			order = append(order, k)
		}
		if _, isPh := phantoms[r.ID]; isPh {
			a.phantom++
			continue
		}
		a.in += r.InputTokens
		a.out += r.OutputTokens
		a.cr += r.CacheReadTokens
		a.cw += r.CacheWriteTokens
		a.rn += r.ReasoningTokens
	}
	kind := func(sid string) string {
		if isSubagent(sid) {
			return KindSubagent
		}
		return KindMain
	}
	out := make([]store.UsageRow, 0, len(order))
	for _, k := range order {
		a := m[k]
		out = append(out, store.UsageRow{
			Date: k.date, SessionID: k.sid, AgentKind: kind(k.sid), Model: k.model,
			TokIn: a.in, TokOut: a.out, CacheRead: a.cr,
			CacheWrite: a.cw, Reasoning: a.rn, Phantom: a.phantom})
	}
	return out
}

// buildResult 由给定行集（窗口全量或日切片）构造 Result。
// top5/anomalies 恒取窗口级 sessionStat（与 session_cache 同源）。
// Models 为真实口径按模型聚合（幻影行注册模型键但不进 token），In 降序、
// 并列模型名字典序（重跑幂等）。
func buildResult(window string, rows []usageRow, phantoms map[string]phantomInfo,
	stats map[string]*sessionStat, meta map[string]sessionMeta, toolErrs int) Result {
	res := Result{Window: window, Top5Sessions: []SessionBrief{}, Models: []ModelAgg{}, ToolErrorsTotal: toolErrs}
	sess := map[string]bool{}
	phSess := map[string]bool{}
	type modelAcc struct {
		in, out, cr, cw int64
		sessions        map[string]bool
	}
	models := map[string]*modelAcc{}
	for _, r := range rows {
		sess[r.SessionID] = true
		res.TokensRaw.add(r.SessionID, r.InputTokens, r.OutputTokens,
			r.CacheReadTokens, r.CacheWriteTokens, r.ReasoningTokens)
		ma := models[r.ModelID]
		if ma == nil {
			ma = &modelAcc{sessions: map[string]bool{}}
			models[r.ModelID] = ma
		}
		ma.sessions[r.SessionID] = true
		if info, isPh := phantoms[r.ID]; isPh {
			phSess[r.SessionID] = true
			res.Phantom.Requests++
			if info.pure {
				res.Phantom.Pure++
			} else {
				res.Phantom.Partial++
			}
			continue // 幻影行不进真实口径
		}
		res.Tokens.add(r.SessionID, r.InputTokens, r.OutputTokens,
			r.CacheReadTokens, r.CacheWriteTokens, r.ReasoningTokens)
		ma.in += r.InputTokens
		ma.out += r.OutputTokens
		ma.cr += r.CacheReadTokens
		ma.cw += r.CacheWriteTokens
	}
	for sid := range sess {
		res.SessionsTotal++
		if isSubagent(sid) {
			res.SubagentSessions++
		} else {
			res.MainSessions++
		}
	}
	res.Phantom.Sessions = len(phSess)

	for model, ma := range models {
		res.Models = append(res.Models, ModelAgg{Model: model,
			In: ma.in, Out: ma.out, CacheRead: ma.cr, CacheWrite: ma.cw,
			Sessions: len(ma.sessions)})
	}
	sort.Slice(res.Models, func(i, j int) bool {
		if res.Models[i].In != res.Models[j].In {
			return res.Models[i].In > res.Models[j].In // in 降序
		}
		return res.Models[i].Model < res.Models[j].Model // 稳定 tie-break
	})

	ids := make([]string, 0, len(sess))
	for sid := range sess {
		ids = append(ids, sid)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := stats[ids[i]], stats[ids[j]]
		if a.real != b.real {
			return a.real > b.real // tokens 降序
		}
		return ids[i] < ids[j] // 稳定 tie-break
	})
	kind := func(sid string) string {
		if isSubagent(sid) {
			return KindSubagent
		}
		return KindMain
	}
	for i, sid := range ids {
		if i >= 5 {
			break
		}
		st := stats[sid]
		res.Top5Sessions = append(res.Top5Sessions, SessionBrief{
			SessionID: sid, Title: meta[sid].Title, AgentKind: kind(sid),
			Model: st.dominantModel(), Tokens: st.real,
			PeakInput: st.peakInput, PeakTime: st.peakTime,
			NonCacheTotal: st.nonCacheTotal, CacheWriteTotal: st.cacheWriteTotal,
			ReasoningTotal: st.reasoningTotal,
			Requests:       st.requests, Turns: len(st.turnsSeen),
			Over300K: st.over300k, Over900K: st.over900k,
			ErrorRequests: st.errorRequests,
			Anomalies:     anomaliesFor(st)})
	}
	return res
}

func isSubagent(sessionID string) bool { return strings.HasPrefix(sessionID, subagentPrefix) }

func sessionIDs(rows []usageRow) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range rows {
		if !seen[r.SessionID] {
			seen[r.SessionID] = true
			out = append(out, r.SessionID)
		}
	}
	return out
}

func eachDay(since, until time.Time) []time.Time {
	var days []time.Time
	for d := since; d.Before(until); d = d.AddDate(0, 0, 1) {
		days = append(days, d)
	}
	return days
}

func rowsInRange(rows []usageRow, lo, hi time.Time) []usageRow {
	var out []usageRow
	for _, r := range rows {
		t := time.UnixMilli(r.StartedAt)
		if !t.Before(lo) && t.Before(hi) {
			out = append(out, r)
		}
	}
	return out
}

// dateOf 将 epoch 毫秒转本地时区日期串（db 时间戳口径：scout 实测）。
func dateOf(ms int64) string { return time.UnixMilli(ms).In(time.Local).Format("2006-01-02") }

func dateOfStr(t time.Time) string { return t.In(time.Local).Format("2006-01-02") }

// windowString 返回 "since~until-1d"（until 排他上界转含尾日期展示）。
func windowString(since, until time.Time) string {
	return dateOfStr(since) + "~" + dateOfStr(until.AddDate(0, 0, -1))
}

func errCountIn(parts []ToolError, date string) int {
	n := 0
	for _, p := range parts {
		if dateOf(p.Time) == date {
			n++
		}
	}
	return n
}
