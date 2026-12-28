// statusbar.go：ZCode 桌面客户端状态条数据面（2026-11-24 M2）。
// 四端点（统一前缀 /api/statusbar/）：summary 复用 usageLiveDB 焦点三档
// 单一数据源（禁重新实现）；config 读改 <DataDir>/statusbar/config.json
// （POST 走全局 withWriteToken，全量替换语义）；state 汇总 asar 注入态
// （fail-open，Open 失败=inaccessible 绝不 500）；js 回编译期嵌入脚本。
// install/remove 端点刻意不做——任何自动路径绝不让 zb 静默弹 UAC
// （领域致命项 #2），只做检测+提示 CLI 命令。
//
// summary/config/state 三个 GET 开放 CORS（同 handleUsageLive 论证：状态
// 条 JS 注入在 ZCode Electron 页内 origin 不定，不开则 fetch 恒被拦；
// 本机回环 only + GET 只读零敏感面）。POST config 来自同源 Web UI 不需要。
package httpapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"zb/internal/analyze"
	"zb/internal/stale"
	"zb/internal/statusbar"
)

// statusbarConfig 是 /api/statusbar/config 的落盘/回显形状（键名与契约
// 一致，全量替换语义——POST 未提及的键回默认值）。
type statusbarConfig struct {
	Version       int    `json:"version"`
	Color         string `json:"color"`
	FontFamily    string `json:"font_family"`
	FontSize      int    `json:"font_size"`
	Gap           int    `json:"gap"`
	LetterSpacing int    `json:"letter_spacing"`
	// SideOpen 是侧栏 zb 按钮点击后 zb 后台页面的打开方式（2026-11-26）：
	// external=系统默认浏览器（缺省，2026-12-01 改：内嵌各档会把完整 zb UI
	// （echarts 等）挂进 ZCode 宿主窗口与其主线程竞争，实测特别卡）｜
	// overlay=独占·zb 覆盖层（会话完全让位）｜fullscreen=ZCode 全幅（会话缩
	// 右下角浮动卡片）｜embedded=并排·ZCode 内置浏览器。取值域见
	// statusbarSideOpen*；消费方是注入侧 statusbar.js，本包只存取与校验。
	SideOpen string `json:"side_open"`
}

// side_open 取值域（契约常量：设置页/注入侧 statusbar.js/契约 mock 同名同值，
// 禁改字面量）。fullscreen/overlay 为 2026-11-26 新增的两种「独占右侧内容区」
// 形态，均出自安装包代码静态分析（真机未验），故并列可选由用户实测定取舍。
const (
	statusbarSideOpenFullscreen = "fullscreen"
	statusbarSideOpenOverlay    = "overlay"
	statusbarSideOpenEmbedded   = "embedded"
	statusbarSideOpenExternal   = "external"
)

// statusbarSideOpenValid 报 s 是否为 side_open 合法取值（大小写敏感）。
func statusbarSideOpenValid(s string) bool {
	switch s {
	case statusbarSideOpenFullscreen, statusbarSideOpenOverlay,
		statusbarSideOpenEmbedded, statusbarSideOpenExternal:
		return true
	}
	return false
}

func defaultStatusbarConfig() statusbarConfig {
	return statusbarConfig{
		Version: 1,
		// Color 空串=auto：注入侧不设 color 即继承宿主文字色，亮暗主题零启发式
		// 自适应（2026-11-25 流内挂载版起；显式色仍可经设置页覆盖）。
		Color:      "",
		FontFamily: "Consolas, 'Cascadia Code', monospace",
		// 16=原生界面主体 14px + 等宽字体观感补偿 +2px（Consolas 数字 x-height
		// 小于界面字体，同 px 观感偏小；2026-11-25 用户两次加码「还是有点小，
		// 不如右侧那个汉字大」）。asar :root --ui-font-size:14px 为原生基准。
		FontSize:      16,
		Gap:           10,
		LetterSpacing: 1,
		SideOpen:      statusbarSideOpenExternal,
	}
}

var (
	statusbarHexColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{3,8}$`)
	statusbarRGBFuncRe  = regexp.MustCompile(`^rgba?\([^)]*\)$`)
	// statusbarSIDRe 是 summary 端点 sid 查询参数的合法性形态（ZCode 会话
	// id 的超集宽松接受：字母/数字/下划线/连字符，1~255 字节）。校验失败=
	// 按无 sid 处理（回落焦点三档）；sid 只作参数化过滤值，绝不拼进 SQL。
	statusbarSIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
)

// WithStatusbarAsar 覆盖状态条 asar 路径（测试注入合成 fixture，零真实
// 环境；生产不传→每请求现探测 DefaultAsarPath）。
func WithStatusbarAsar(path string) Option {
	return func(a *API) { a.statusbarAsar = path }
}

// statusbarSummary 是 summary 端点响应（latest 缺失→字段显式 null，
// 前端按 null 显示占位符）。
type statusbarSummary struct {
	OK     bool     `json:"ok"`
	TokS   *float64 `json:"tok_s"`
	TTFTMs *int64   `json:"ttft_ms"`
	// CtxTokens=最近完成请求 input_tokens（已含 cache_read，会话口径不变量）。
	CtxTokens *int64 `json:"ctx_tokens"`
	// ContextWindow=当前模型上下文窗口（T7）：~/.zcode/v2/provider_config.json
	// 的 providerModelRules 按 modelId 匹配（双键 providerId 优先，单键兜底）；
	// 文件缺失/解析失败/无匹配→nil→前端不显示百分比（fail-open 不猜窗口）。
	ContextWindow *int64 `json:"context_window"`
	// CacheHitPct=会话累计命中率 Σcache_read/Σinput（sessionCacheHitAvg 同一
	// helper，2026-11-25 用户实测圆圈 98.1%≈会话级 98.0% 定案对齐；原单请求
	// 口径与原生圆圈稳定差 1~2pp——早期冷启动请求拉低累计值）。两分支同源：
	// sid 分支=sessionCacheHitAvg(sid)；回落分支=usageLiveSession.CacheHitAvgPct。
	CacheHitPct *float64 `json:"cache_hit_pct"`
	// Turns/Requests 仅 sid 精确分支填充（2026-11-25 T4）：轮=turn_usage 按
	// session_id 计行（每行一个回合，进行中回合未落行不计）；次=model_usage
	// 按 session_id 计行（每行一次请求，会话口径不变量）。焦点三档分支恒
	// nil（sample 无 sid，拿不到不硬造），前端任一 null→隐藏该段。
	Turns    *int `json:"turns"`
	Requests *int `json:"requests"`
	// 会话起止时间（2026-11-25 T6 用户插单，RFC3339 UTC，前端转本地显示）：
	// 开始=session.time_created；末轮完成=turn_usage MAX(completed_at)（缺表/
	// 缺列→model_usage MAX(completed_at) 兜底）。两分支同源（sid 分支与焦点
	// 回落分支都走 sessionTimeBounds），查不出→nil→前端显示占位符。
	SessionStartedAt *string `json:"session_started_at"`
	LastTurnAt       *string `json:"last_turn_at"`
	// LastTurnStartedAt／TurnRunning（2026-12-09 末轮会话）：TurnRunning=true
	// 表示最后完成回合之后有一条 15 分钟内 promoted 的 sendText 消息（回合
	// 进行中，turn_usage 尚未落行），此时 LastTurnStartedAt=该消息 time_created
	// 且前端显示「开始 -」；LastTurnAt 语义不变（仍是最后完成回合的结束时间，
	// 进行中也可为 null）。缺表/缺列/查询失败→false + nil（fail-open，绝不 500）。
	LastTurnStartedAt *string `json:"last_turn_started_at"`
	TurnRunning       bool    `json:"turn_running"`
	UpdatedAt         string  `json:"updated_at"`
	// SteerConsumed（2026-11-26 任务 1）＝本会话已被模型读到的插话 id
	// （session_input.id，按注入时刻倒序、上限 statusbarSteerConsumedMax）：
	// 注入侧据此标记/清理对应待发送气泡。四条件见 statusbarSteerConsumedSQL；
	// 恒为数组（无 sid/查无/失败皆 []，绝不 null）。
	SteerConsumed []string `json:"steer_consumed"`
	// SteerInjectedAt 与 SteerConsumed 一一对应：id→注入时刻（ms）。注入侧
	// 用它取「注入时刻及之前」的气泡正文快照作基线，当前正文不同＝注入后
	// 被用户编辑过（引擎只改内存、库无痕）→不删，防静默丢输入。恒为映射
	// （无 sid/查无/失败皆 {}，绝不 null）。
	SteerInjectedAt map[string]int64 `json:"steer_injected_at"`
	// SteerDrainAt（2026-12-07）＝本会话最近一条 promoted sendText 行的
	// time_updated（ms），无则 0：回合边界信号（回合末引擎 auto-drain／用户
	// 发新消息即 promote 都会产生）。注入侧维护上一 tick 值，值变化且非首
	// tick 时才批量清理「已灰显送达∧基线匹配」的气泡（0＝无信号，不参与
	// 边沿比较）；失败/无 sid 恒 0（fail-open：不触发清理＝退回灰显保留）。
	SteerDrainAt int64 `json:"steer_drain_at"`
	// OffPeakRunning（任务 2）＝本会话是否挂着 running 闲时票（stale.
	// OffPeakSessionRunning，按 sid 缓存 10s）：注入侧据此渲染琥珀色「闲时」
	// 段并提示插话代价。查询失败/无合法 sid 恒 false（fail-open：宁可不提示，
	// 不误报）。
	OffPeakRunning bool `json:"off_peak_running"`
	// FailCount／FailLastAt（2026-12-08，2026-12-28 扩展口径）＝本会话及其
	// 直接子会话的失败数（模型请求失败＋工具调用失败＋模型重试前的失败尝试）
	// 与最近一次失败的发起时刻（ms，0=无失败）：注入侧据此渲染「⚠ N」徽标，
	// N=0 隐藏、title 用 FailLastAt 显示「最近失败 HH:MM」。口径与失败列表
	// 端点完全同源（同一对谓词常量 statusbarFailWhere/statusbarFailToolWhere，
	// 仅取 count/max 两个标量）：模型分支=status='error' 或 status='completed'
	// 且 error_message 非空（重试成功前的失败尝试）∧ cancelled_by_user=0 ∧
	// query_source IN ('main_turn','subagent') ∧ error_message 非闲时哨兵；
	// 工具分支=tool_usage.status='error' ∧ cancelled_by_user=0。查询失败/无合法
	// sid 恒 0/0（fail-open：宁可不提示，不误报；徽标数字是服务端 int，前端
	// 可信任）。
	FailCount  int   `json:"fail_count"`
	FailLastAt int64 `json:"fail_last_at"`
}

// handleStatusbarSummary 是 GET /api/statusbar/summary：带合法 ?sid= 且该
// 会话有有效完成行时按会话精确出数（statusbarSummaryBySID）；否则直接调用
// usageLiveDB 取焦点会话 latest 一行（焦点三档单一来源，禁重新实现）。
// 刻意不走 usageLive 缓存壳（其附带的 quota 探测对状态条是纯浪费，且
// 状态条 1s 轮询会放大它）；usageLiveDB 每调用开一次 ro 连接，1s 轮询
// 量级可接受。任何失败 fail-open：ok:true + null 字段，绝不 500。
func (a *API) handleStatusbarSummary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	resp := statusbarSummary{OK: true, UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		SteerConsumed:   []string{}, // 恒为数组/映射：无 sid/查无/失败皆 [] 与 {}
		SteerInjectedAt: map[string]int64{}}
	// sid 精确分支（2026-11-25 方案一 T1）：合法 sid 且该会话有行→按会话
	// 出数；其余一切（无参/非法形态/查无行/查询失败）原样回落下方焦点三档
	// （fail-open，回落是常态路径不是异常路径）。绝不 500 绝不空条。
	// 缓存命中率两分支同为会话累计口径（T5：用户实测圆圈 98.1% 定案对齐）。
	if sid := parseSid(r); sid != "" {
		// 插话清单与闲时标记只认请求里显式给出的合法 sid（注入侧读的是当前
		// pane 的 data-session-id）：精确分支与「合法 sid 但回落三档」分支都
		// 填；无 sid/非法 sid 的三档回落恒空/false——焦点会话可能是别的窗口
		// 的会话，宁缺勿错（不得误删/误报别的会话）。
		resp.SteerConsumed, resp.SteerInjectedAt, resp.SteerDrainAt = a.steerConsumedWithAt(sid)
		resp.OffPeakRunning = a.offPeakRunning(sid)
		// 失败徽标标量（2026-12-08，2026-12-28 扩展口径）：与
		// /api/statusbar/failures 同一对谓词常量（model+tool 双源），只取
		// count/max（查询本体不含开连接，不需要缓存）；失败/无行恒 0/0。
		resp.FailCount, resp.FailLastAt = a.statusbarFailStats(sid)
		if s, cnt, ok := a.statusbarSummaryBySID(sid); ok {
			resp.TokS = &s.TokS
			resp.TTFTMs = &s.TTFTMs
			resp.CtxTokens = &s.CtxTokens
			resp.CacheHitPct = cnt.CacheHitAvg
			resp.Turns = cnt.Turns
			resp.Requests = cnt.Requests
			resp.SessionStartedAt = cnt.SessionStart
			resp.LastTurnAt = cnt.LastTurn
			resp.LastTurnStartedAt = cnt.LastTurnStart
			resp.TurnRunning = cnt.TurnRunning
			// providerId 仅在 row 包装层，sample 拿不到→单键 modelId 匹配
			// （providerModelRules 各 modelId 窗口值无歧义冲突，见 helper 注释）。
			resp.ContextWindow = contextWindowFor(s.Model, "")
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	if data, _, ok := a.usageLiveDB(); ok {
		if s, ok := data["latest"].(usageLiveSample); ok {
			resp.TokS = &s.TokS
			resp.TTFTMs = &s.TTFTMs
			resp.CtxTokens = &s.CtxTokens
			resp.ContextWindow = contextWindowFor(s.Model, "") // 单键匹配（同上）
		}
		// 回落分支缓存=焦点会话累计（usageLiveDB 内部 sessionCacheHitAvg 同一
		// helper；session 对象缺失/类型断言失败→保持 nil=前端占位符，fail-open）。
		// T6：会话起止时间同源（焦点 sid→sessionTimeBounds 同两 helper，现开
		// 现关一次连接；usageLiveDB 连接已关，不硬塞它内部）。
		if sess, ok := data["session"].(usageLiveSession); ok && sess.ID != "" {
			resp.CacheHitPct = sess.CacheHitAvgPct
			if db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB)); err == nil {
				resp.SessionStartedAt = sessionStartTime(db, sess.ID)
				resp.LastTurnStartedAt, resp.LastTurnAt, resp.TurnRunning = sessionTurnState(db, sess.ID)
				db.Close()
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// statusbarSteerConsumedMax／statusbarSteerWindow 是插话已消费清单的上限与
// 注入时刻窗口（SQL 的 LIMIT 由前者格式化而来，单一事实源）。
const (
	statusbarSteerConsumedMax = 50
	// statusbarSteerWindow 于 2026-12-07 由 24h 放宽到 7d：灰显保留后气泡
	// 要等回合边界才清理，窗口过短会让「已送达但还没到清理点」的行退出
	// 清单→灰显标记消失。放宽只多不少：更多行进清单只会多标记/多清理，
	// 清理仍以「正文基线匹配」为准入，不产生新的删除面。
	statusbarSteerWindow = 7 * 24 * time.Hour
)

// statusbarSteerIDRe 是进清单的插话 id 形态白名单（与注入侧 STEER_ID_RE 同
// 值）：注入侧拿 id 拼 CSS 选择器，后端再拦一道，选择器敏感字符根本不下发。
var statusbarSteerIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// statusbarSteerConsumedSQL 取「已被模型读到的插话」清单（2026-11-26 任务
// 1）：本会话 session_input 里 status_reason='zb-steer-injected'（steer.
// markInjected 的标记即清单来源）∧ 注入时刻 time_updated 在窗内 ∧ 其后确有
// 主线完成请求 的 id，按注入时刻倒序（新在前：7d 窗下 id 非时间序，按 id
// 截断可能挤掉最新行）。全参数化（sid/标记/窗口起点/来源/状态都是绑定
// 值，SQL 红线）。
//
// 红线「未确认消费不得删」——MAX 子查询即条件④「其后确有模型请求」：注入
// 时刻 time_updated ≤ 本会话最近一条主线完成请求的发起时刻 ⟺ 其后确有主线
// 完成请求。注入标记写在 PostToolUse 进程退出前，其后发起的主线请求必带
// 这份 additionalContext；没有这一条，用户点停止等情形下模型没读到的插话
// 会被误删。较任务书字面（「该会话存在 started_at >= time_updated 的行」）
// 保守收紧两处，均出自 2026-11-26 真库只读取证，且只会让清单更短（少删不会
// 多删）：
//   - query_source='main_turn'：session_title/compact 行与本会话共用
//     session_id（真库 406/406、23/25），它们不读插话内容；
//   - status='completed'：model_usage 行在请求结束时才落（真库 5.6 万行无
//     一行 completed_at 为空），故 completed 不增加时延，却排除「请求出错
//     未达模型」与「用户 Stop 取消」两种模型未必读到的形态（退回现状：气泡
//     保留）。
//
// 致命项「1 秒轮询」两点：
//   - query_source/status 前的一元 + 禁止规划器拿这两列当索引驱动（同
//     usageLiveSidPred 注记的坑：真库 EXPLAIN 实测不加 + 时选
//     model_usage_query_source_idx，每次扫全部 main_turn 行，单次 249~287ms；
//     加 + 后走 model_usage_session_turn_idx (session_id=?)）。
//   - 子查询写成不相关标量子查询（按绑定参数 ?1 取本会话最近完成时刻，
//     SQLite 只求值一次），而不是逐行相关的 EXISTS：后者每个未消费行都要
//     把本会话 model_usage 索引项扫完一遍（夹具 20 个未消费行×2000 条请求
//     实测 12.6ms/次）；前者每请求只扫一遍，成本不随清单行数增长。两种写法
//     在真库 122 个有插话标记的会话上清单逐一全等。
//
// 计划由 TestStatusbarSteerConsumedQueryPlan 锁。
//
// time_updated（＝zb markInjected 写入的注入时刻，ms）随 id 一起下发
// （steer_injected_at）：注入侧据此取「注入时刻及之前」的气泡正文快照作
// 基线——2026-11-26 引擎取证：注入后再编辑气泡，引擎只改内存项
// （dii: o.input=newText，id 不变），落库语句只更新 status='admitted' 的行，
// 库里查不到「被改过」；不比对就会把用户改写后的气泡点掉＝静默丢输入。
var statusbarSteerConsumedSQL = fmt.Sprintf(`SELECT si.id, si.time_updated
FROM session_input si
WHERE si.session_id = ?1 AND si.status_reason = ?2 AND si.time_updated >= ?3
  AND si.time_updated <= (SELECT MAX(mu.started_at) FROM model_usage mu
                          WHERE mu.session_id = ?1
                            AND +mu.query_source = ?4 AND +mu.status = ?5)
ORDER BY si.time_updated DESC LIMIT %d`, statusbarSteerConsumedMax)

// steerConsumedRow 是清单一行：插话 id 与其注入时刻（ms）。
type steerConsumedRow struct {
	ID string
	At int64
}

// steerConsumedRowsOn 在调用方给的只读连接上取清单（吃连接不负责开关）。任何
// 失败（缺表/缺列/老 schema/坏库/锁忙）→空切片：fail-open，注入侧据此不
// 标记不点＝退回现状（气泡保留），方向安全。
func steerConsumedRowsOn(db *sql.DB, sid string, now time.Time) []steerConsumedRow {
	out := []steerConsumedRow{}
	rows, err := db.Query(statusbarSteerConsumedSQL, sid, "zb-steer-injected",
		now.Add(-statusbarSteerWindow).UnixMilli(), "main_turn", "completed")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var at sql.NullInt64 // WHERE 已用 time_updated 比较，恒非 NULL；仍按可空扫
		if err := rows.Scan(&id, &at); err != nil || !at.Valid {
			return out // 已收部分逐条满足四条件，照常下发
		}
		if statusbarSteerIDRe.MatchString(id) {
			out = append(out, steerConsumedRow{ID: id, At: at.Int64})
		}
	}
	if err := rows.Err(); err != nil {
		return out // 同上：部分清单仍然有效
	}
	return out
}

// steerConsumedOn 取清单的 id 序列（按注入时刻倒序）。
func steerConsumedOn(db *sql.DB, sid string, now time.Time) []string {
	rs := steerConsumedRowsOn(db, sid, now)
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return out
}

// statusbarSteerDrainSQL 取本会话最近一条「已正式投递」的用户消息行
// time_updated（ms）：回合边界信号（2026-12-07）。真库复核（30 天 promoted
// sendText 1168 条）：delivery 以 startNow 为主（用户发新消息即 promote，
// time_created≈time_updated，p50 0.2s），queue 仅 28 条——两类同为用户消息
// 进入正式投递，都是干净回合边界，故不按 delivery 过滤，只认
// kind='sendText' ∧ status='promoted'（≡ MAX(time_updated)）。全参数化
// （session_id/kind/status 都是绑定值）；查询由
// session_input_session_status_idx(session_id,status) 定位本会话 promoted
// 区间，再按 kind 残余过滤并求 MAX——该区间行量＝会话用户消息数，1 秒轮询
// 成本可忽略。计划由 TestStatusbarSteerDrainQueryPlan 锁。无行→NULL→0
// （fail-open）。
var statusbarSteerDrainSQL = `SELECT MAX(si.time_updated)
FROM session_input si
WHERE si.session_id = ?1 AND si.kind = ?2 AND si.status = ?3`

// steerDrainAtOn 在调用方给的只读连接上取回合边界信号（吃连接不负责开关）。
// 任何失败（缺表/缺列/老 schema/坏库/锁忙）→0：注入侧据此不触发清理＝退回
// 「灰显保留」，方向安全（少删不多删）。
func steerDrainAtOn(db *sql.DB, sid string) int64 {
	var at sql.NullInt64
	if err := db.QueryRow(statusbarSteerDrainSQL, sid, "sendText", "promoted").Scan(&at); err != nil || !at.Valid {
		return 0
	}
	return at.Int64
}

// steerConsumedWithAt 取 sid 会话的插话已消费清单及其注入时刻（id→ms，与
// 清单一一对应），外加回合边界信号 steer_drain_at（本会话最近一条 promoted
// sendText 行的 time_updated，ms，无则 0）：自开自关一次 ro 连接（同
// statusbarSummaryBySID 口径），两条查询共用同一连接——drain 查询由
// (session_id,status) 索引定位本会话 promoted 区间后求 MAX；该区间行量＝
// 会话用户消息数，成本可忽略，1 秒轮询无需另设缓存。zcodeDB 未配置→空切片
// ＋空映射＋0（恒非 nil：JSON 为 [] 与 {}）。
func (a *API) steerConsumedWithAt(sid string) ([]string, map[string]int64, int64) {
	ids, ats := []string{}, map[string]int64{}
	if sid == "" || a.zcodeDB == "" {
		return ids, ats, 0
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB))
	if err != nil {
		return ids, ats, 0
	}
	defer db.Close()
	for _, r := range steerConsumedRowsOn(db, sid, time.Now()) {
		ids = append(ids, r.ID)
		ats[r.ID] = r.At
	}
	return ids, ats, steerDrainAtOn(db, sid)
}

// steerConsumed 取 sid 会话的插话已消费清单（仅 id）。测试与基准用；handler
// 走 steerConsumedWithAt 一次连接出 id、注入时刻与回合边界信号。
func (a *API) steerConsumed(sid string) []string {
	ids, _, _ := a.steerConsumedWithAt(sid)
	return ids
}

// ---------- 失败请求徽标与列表（2026-12-08） ----------

// statusbarFailuresMax 是失败列表单次下发上限（summary 只给 count/last 两个
// 标量，列表按需拉取，每 tick 打开浮层时最多 50 行——上限只约束传输量，徽标
// 的 N 是 COUNT(*) 全量，不受此截断）。
const statusbarFailuresMax = 50

// statusbarFailWhere 是模型侧失败口径的单一定义（列表 SQL 与统计 SQL 共用，
// 禁两处手抄漂移）：[2026-12-08 原口径] status='error'（用户取消的真实形态
// status='cancelled' 自然不进，真库 45 行）∧ cancelled_by_user=0（2026-12-08
// 双评审口径锁：合成形态 status='error' ∧ cancelled_by_user=1 也不进——真库
// 现状无此形态，但引擎未来可能把取消记成 error，测试用夹具锁死）∧
// query_source IN ('main_turn','subagent')（session_title/compact 等内部请求
// 不算——它们与用户会话共用 session_id，双 scout 真库取证 17 行）∧
// error_message 排除两个闲时哨兵（'off_peak_round_completed'/
// 'off_peak_cancelled'：语义是「闲时回合正常结束」，不是失败）。
//
// [2026-12-28 扩展] 追加 status='completed' 且 error_message 非空的行：模型
// 首次请求失败（如限流/网络错误）后自动重试成功时，最终行是 completed 但
// error_message 留着上一次失败原因——这是真实失败尝试，用户要求也显示；
// 仍受 cancelled_by_user=0、query_source 与哨兵约束（completed 行 error_message
// 为哨兵时被 NOT IN 排除，NULL/空串不满足非空条件自然不进）。
//
// 范围=当前 sid ＋ 直接子会话（session.parent_id 一层）：全库会话树绝大多数
// 只有一层，不搞递归 CTE（selection_side_chat 等子会话由 parent_id 口径
// 自然涵盖）。
//
// 致命项「1 秒轮询」：`+mu.status`/`+mu.query_source` 前的一元 + 禁止规划器
// 拿这两列当索引驱动（model_usage_query_source_idx 会扫全部 main_turn 行，
// 同 statusbarSteerConsumedSQL 注记的坑）；加 + 后 OR 走 MULTI-INDEX OR，
// 两个分支都落到 model_usage_session_turn_idx(session_id=?)，子查询落
// session_parent_idx(parent_id=?)。查询本体亚毫秒～十毫秒量级（索引定位，
// 无全表扫），远低于 1s 轮询预算；不需要缓存。计划由
// TestStatusbarFailuresQueryPlan 锁。
//
// 全参数化（sid/status/来源/哨兵/完成态都是绑定值，SQL 红线）；error_message
// 为 NULL 的行被 NOT IN 连同 NULL 语义排除——真库 error 行 100% 填充，方向是
// 少数不报（安全侧），不为此加 COALESCE 改变口径。cancelled_by_user 列在
// 真 schema 恒存在（not null default 0）；万一未来缺列，查询报错→fail-open
// 0/[]（安全侧，不回退成另一套口径）。
const statusbarFailWhere = `(mu.session_id = ?1 OR mu.session_id IN
       (SELECT s.id FROM session s WHERE s.parent_id = ?1))
  AND +mu.cancelled_by_user = 0
  AND +mu.query_source IN (?3, ?4)
  AND mu.error_message NOT IN (?5, ?6)
  AND ((+mu.status = ?2) OR (+mu.status = ?7 AND mu.error_message IS NOT NULL AND mu.error_message != ''))`

// statusbarFailToolWhere 是工具调用失败口径的单一定义（列表 SQL 与统计 SQL
// 共用；2026-12-28 扩展）：tool_usage.status='error'（错误类型如
// tool_execution_failed/permission_denied/tool_timeout/configuration_error）
// ∧ cancelled_by_user=0（用户取消的 tool_cancelled 形态也排除；合成形态
// status='error' ∧ cancelled_by_user=1 同样不进——与模型侧同一口径锁）∧ 范围
// 同模型侧（当前 sid＋直接子会话一层）。status='running' 等非 error 状态不进。
// 一元 + 禁止规划器拿 status/cancelled_by_user 列驱动，走
// tool_usage_session_turn_idx(session_id=?) 与 session_parent_idx(parent_id=?)。
const statusbarFailToolWhere = `(tu.session_id = ?1 OR tu.session_id IN
       (SELECT s.id FROM session s WHERE s.parent_id = ?1))
  AND +tu.status = ?2 AND +tu.cancelled_by_user = ?8`

// statusbarFailureListSQL 取失败列表（新在前，上限 statusbarFailuresMax）：
// 模型失败与工具失败两源 UNION ALL，kind 区分来源（"model"/"tool"）；工具行
// agent 列填工具名（tool_name）、model_id 空串。error_message 是第三方
// provider/工具错误文本（不可信）：本端点只下发原文，前端渲染一律
// createElement+textContent（XSS 红线，见 statusbar.js）。
var statusbarFailureListSQL = fmt.Sprintf(`SELECT started_at, model_id, agent, error_type, error_message, kind FROM (
  SELECT mu.started_at AS started_at, COALESCE(mu.model_id, '') AS model_id, COALESCE(mu.agent, '') AS agent,
         COALESCE(mu.error_type, '') AS error_type, COALESCE(mu.error_message, '') AS error_message, 'model' AS kind
  FROM model_usage mu WHERE `+statusbarFailWhere+`
  UNION ALL
  SELECT tu.started_at AS started_at, '' AS model_id, COALESCE(tu.tool_name, '') AS agent,
         COALESCE(tu.error_type, '') AS error_type, COALESCE(tu.error_message, '') AS error_message, 'tool' AS kind
  FROM tool_usage tu WHERE `+statusbarFailToolWhere+`
) ORDER BY started_at DESC LIMIT %d`, statusbarFailuresMax)

// statusbarFailStatSQL 取失败统计（count 全量＋最近失败发起时刻 ms，无行→
// 0）：summary 徽标标量用，两谓词与列表同源。
var statusbarFailStatSQL = `SELECT COUNT(*), COALESCE(MAX(started_at), 0) FROM (
  SELECT mu.started_at AS started_at FROM model_usage mu WHERE ` + statusbarFailWhere + `
  UNION ALL
  SELECT tu.started_at AS started_at FROM tool_usage tu WHERE ` + statusbarFailToolWhere + `
)`

// statusbarFailArgs 是两条 SQL 的绑定参数（顺序与 ?1..?8 对应；单点定义防
// 调用两侧错位）。?7 只出现在模型谓词（completed），?8 只出现在工具谓词
// （cancelled_by_user=0），位置绑定按索引 1..8。
func statusbarFailArgs(sid string) []any {
	return []any{sid, "error", "main_turn", "subagent",
		"off_peak_round_completed", "off_peak_cancelled", "completed", 0}
}

// statusbarFailure 是失败列表一行。字段值原样来自 model_usage 或 tool_usage
// （可空列在 SQL 侧 COALESCE 成空串），JSON 键供注入侧渲染；Kind 区分来源
// （"model"/"tool"，工具行 Agent 实为工具名）；**error_message 按不可信文本
// 处理**。
type statusbarFailure struct {
	StartedAt    int64  `json:"started_at"` // ms（失败请求/工具调用的发起时刻）
	Model        string `json:"model_id"`
	Agent        string `json:"agent"`
	ErrorType    string `json:"error_type"`
	ErrorMessage string `json:"error_message"`
	Kind         string `json:"kind"` // "model" / "tool"
}

// statusbarFailuresBySID 在只读连接上取 sid 及其直接子会话的失败列表
// （ro 现开现关，同 statusbarSummaryBySID 口径）。任何失败（缺表/缺列/老
// schema/坏库/锁忙/无合法 sid）→空切片：fail-open，前端显示空态，绝不 500。
func (a *API) statusbarFailuresBySID(sid string) []statusbarFailure {
	out := []statusbarFailure{}
	if sid == "" || a.zcodeDB == "" {
		return out
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB))
	if err != nil {
		return out
	}
	defer db.Close()
	rows, err := db.Query(statusbarFailureListSQL, statusbarFailArgs(sid)...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var f statusbarFailure
		if err := rows.Scan(&f.StartedAt, &f.Model, &f.Agent, &f.ErrorType, &f.ErrorMessage, &f.Kind); err != nil {
			return out // 已收行照常下发（部分列表仍有效，同上注释）
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return out // 同上：部分清单仍然有效
	}
	return out
}

// statusbarFailStats 取失败统计（count/最近发起时刻 ms）：同一个 ro 连接跑
// 一条聚合 SQL。任何失败→0/0（fail-open：徽标不出现，宁缺勿错）。
func (a *API) statusbarFailStats(sid string) (int, int64) {
	if sid == "" || a.zcodeDB == "" {
		return 0, 0
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB))
	if err != nil {
		return 0, 0
	}
	defer db.Close()
	var n int
	var last int64
	if err := db.QueryRow(statusbarFailStatSQL, statusbarFailArgs(sid)...).Scan(&n, &last); err != nil {
		return 0, 0
	}
	return n, last
}

// handleStatusbarFailures 是 GET /api/statusbar/failures?sid=：失败请求列表
// （打开失败浮层时才拉，每 tick 一次）。CORS 同 summary（注入页 origin 不定，
// 本机回环 + GET 只读零敏感面）。响应体恒为数组：无 sid/非法 sid/查无/查询
// 失败皆 `[]`（绝不 null，绝不 500）。无合法 sid 刻意不回落焦点会话（那是
// 别的窗口的会话，宁缺勿错）。
func (a *API) handleStatusbarFailures(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, a.statusbarFailuresBySID(parseSid(r)))
}

// statusbarOffPeakTTL 是 off_peak_running 的缓存窗（2026-11-26 任务 2）：
// summary 1 秒轮询，而 OffPeakSessionRunning 每次都要开库（ZCode 并发写
// tasks-index 时还有最长 200ms 的 busy 等待）；票状态分钟级变化，10s 陈旧无损。
const statusbarOffPeakTTL = 10 * time.Second

// statusbarOffPeakCacheMax 是缓存条目上限：sid 来自客户端查询参数，不设界
// 即无界内存；到顶先清过期项，仍满则整体重置（纯缓存，重置无损）。
const statusbarOffPeakCacheMax = 512

type sbBoolEntry struct {
	val   bool
	until time.Time
}

// sbBoolCache 是「按 (home, sid) 缓存的布尔只读查询」。包级单例而非 API 字段：
// 结论只依赖 (home, sid, 时刻)，键含 home，多个 API 实例（测试各建假根）
// 共用互不串扰。查库在锁外做——某个 sid 的慢查询（锁忙等待）不得拖住别的
// sid 的缓存命中路径；代价仅是过期瞬间的并发未命中各查一次。now 由调用方
// 传入（handler 传 time.Now，测试传受控时钟），不设全局可变钩子。
type sbBoolCache struct {
	mu     sync.Mutex
	m      map[string]sbBoolEntry
	lookup func(home, sid string) (bool, error)
}

var statusbarOffPeakCache = &sbBoolCache{
	m:      make(map[string]sbBoolEntry),
	lookup: stale.OffPeakSessionRunning,
}

// get 取 (home, sid) 的缓存值，未命中/过期才查库。查库出错同样按 false 缓存
// 一个 TTL（fail-open；错误多半是锁忙/坏库，不缓存＝过期前每秒重试慢查询）。
func (c *sbBoolCache) get(home, sid string, now time.Time) bool {
	key := home + "\x00" + sid
	c.mu.Lock()
	e, ok := c.m[key]
	c.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.val
	}
	val, err := c.lookup(home, sid)
	if err != nil {
		val = false
	}
	c.mu.Lock()
	if len(c.m) >= statusbarOffPeakCacheMax {
		for k, v := range c.m {
			if !now.Before(v.until) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= statusbarOffPeakCacheMax {
			c.m = make(map[string]sbBoolEntry)
		}
	}
	c.m[key] = sbBoolEntry{val: val, until: now.Add(statusbarOffPeakTTL)}
	c.mu.Unlock()
	return val
}

// offPeakRunning 取 sid 会话的闲时运行态（任务 2）；home 解析失败→false。
func (a *API) offPeakRunning(sid string) bool {
	if sid == "" {
		return false
	}
	home, err := a.resolveHome()
	if err != nil {
		return false
	}
	return statusbarOffPeakCache.get(home, sid, time.Now())
}

// parseSid 取并校验 summary 请求的 sid 查询参数；缺失/非法形态返回空串
// （=按无 sid，调用侧走焦点三档）。
func parseSid(r *http.Request) string {
	sid := r.URL.Query().Get("sid")
	if !statusbarSIDRe.MatchString(sid) {
		return ""
	}
	return sid
}

// statusbarSidCounts 是 sid 精确分支附带的会话级统计（2026-11-25 T4/T5/T6）：
// 指针 nil=该项查不出（前端隐藏该段/显示占位）。
type statusbarSidCounts struct {
	Turns        *int
	Requests     *int
	CacheHitAvg  *float64 // 会话累计 Σcache_read/Σinput（sessionCacheHitAvg 同源）
	SessionStart *string  // RFC3339：session.time_created（T6）
	LastTurn     *string  // RFC3339：turn_usage MAX(completed_at)，model_usage 兜底（T6）
	// LastTurnStart（2026-12-09）：进行中=该回合消息 time_created，否则=最后
	// 完成回合 started_at（缺列→nil）；TurnRunning=是否正在对话（见
	// sessionTurnState）。
	LastTurnStart *string
	TurnRunning   bool
}

// statusbarSidSQL 拼按会话取最新完成行的 SQL：usageLiveBaseSQL（sessExpr=
// session_id——与 usageLiveDB 同一文本，列序/过滤不再手抄）＋会话限定谓词
// usageLiveSidPred（rowid-IN，2026-11-26 C3：旧谓词 " AND session_id = ?" 让
// 规划器每次扫全部 main_turn 行再排序）＋「最新一行」。可选列表达式由调用
// 方按 PRAGMA 探测传入（缺列传 "NULL"）。
func statusbarSidSQL(providerExpr, variantExpr, ttftExpr, cacheExpr string) string {
	return usageLiveBaseSQL("session_id", providerExpr, variantExpr, ttftExpr, cacheExpr) +
		usageLiveSidPred + " ORDER BY started_at DESC LIMIT 1"
}

// statusbarSummaryBySID 按会话 sid 精确取 model_usage 最近一条有效完成行
// （2026-11-25 方案一 T1）。口径=usageLiveDB sample 同源：SELECT/WHERE 文本
// 即 usageLiveBaseSQL（过滤五项 agent/query_source/status/completed_at/
// first_token_at 与列序由同一函数保证——scanLiveRows 依赖列序），字段换算
// 直接复用 scanLiveRows（tok_s/ttft/ctx/cache 与焦点三档同一实现，禁第二套
// 口径）；可选列（ttft/cache/provider/variant）缺列 fail-open 表达式同
// usageLiveDB。会话限定走 usageLiveSidPred（rowid-IN，2026-11-26 C3）。
// T4 起附带 Turns/Requests 会话计数（countBySession，同一连接）。连接模式
// 照抄 usageLiveDB（ro 现开现关）。查询失败/缺必需列/无行→(零值,空,false)，
// 调用侧回落焦点三档（fail-open，绝不 500）。
func (a *API) statusbarSummaryBySID(sid string) (usageLiveSample, statusbarSidCounts, bool) {
	if sid == "" || a.zcodeDB == "" {
		return usageLiveSample{}, statusbarSidCounts{}, false
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(a.zcodeDB))
	if err != nil {
		return usageLiveSample{}, statusbarSidCounts{}, false
	}
	defer db.Close()
	cols, err := probeTableCols(db, "model_usage")
	if err != nil {
		return usageLiveSample{}, statusbarSidCounts{}, false
	}
	var missing []string
	for _, c := range usageLiveRequiredCols {
		if !cols[c] {
			missing = append(missing, c)
		}
	}
	// session_id 列缺失（老 schema）时会话过滤不可用→false（回落路径自身
	// 按 P2-2 处理老 schema，不在本分支兜）。
	if len(missing) > 0 || !cols["session_id"] {
		return usageLiveSample{}, statusbarSidCounts{}, false
	}
	ttftExpr, cacheExpr := "NULL", "NULL"
	if cols["time_to_first_token_ms"] {
		ttftExpr = "time_to_first_token_ms"
	}
	if cols["cache_read_input_tokens"] {
		cacheExpr = "cache_read_input_tokens"
	}
	providerExpr, variantExpr := "NULL", "NULL"
	if cols["provider_id"] {
		providerExpr = "provider_id"
	}
	if cols["variant"] {
		variantExpr = "variant"
	}
	q := statusbarSidSQL(providerExpr, variantExpr, ttftExpr, cacheExpr)
	rows, err := db.Query(q, sid) // sid 已过包级正则且全参数化（SQL 红线）
	if err != nil {
		return usageLiveSample{}, statusbarSidCounts{}, false
	}
	out, err := scanLiveRows(rows)
	if err != nil || len(out) == 0 {
		return usageLiveSample{}, statusbarSidCounts{}, false
	}
	// 末轮三态与 T6 起止时间共用同一 ro 连接（sessionTurnState 内含
	// turn_usage/session_input 两次探测+查询，1s 轮询量级可接受）。
	lastStart, lastEnd, running := sessionTurnState(db, sid)
	return out[0].usageLiveSample, statusbarSidCounts{
		Turns:         countBySession(db, sid, "turn_usage", "session_id"),
		Requests:      countBySession(db, sid, "model_usage", "session_id"),
		CacheHitAvg:   sessionCacheHitAvg(db, sid, cols["cache_read_input_tokens"]),
		SessionStart:  sessionStartTime(db, sid),
		LastTurn:      lastEnd,
		LastTurnStart: lastStart,
		TurnRunning:   running,
	}, true
}

// countBySession 同一 ro 连接按 sid 计行（T4 口径定案，禁改）：轮/次均为
// 表内该会话全量 COUNT(*)，不看 status——进行中回合在 turn_usage 尚未落
// 行，与「完成时算平均值」同哲学。表/列缺失（老 schema）或查询失败→nil
// （fail-open 隐藏该段，绝不 500）。表名/列名是本文件字面量白名单非用户
// 输入，值全参数化（SQL 红线）。
func countBySession(db *sql.DB, sid, table, col string) *int {
	cols, err := probeTableCols(db, table)
	if err != nil || !cols[col] {
		return nil
	}
	var n int
	q := "SELECT COUNT(*) FROM " + table + " WHERE " + col + " = ?"
	if err := db.QueryRow(q, sid).Scan(&n); err != nil {
		return nil
	}
	return &n
}

// rfc3339Millis 是 epoch 毫秒→RFC3339 UTC 字符串（<=0→nil，前端显示占位）。
func rfc3339Millis(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	s := time.UnixMilli(ms).UTC().Format(time.RFC3339)
	return &s
}

// sessionStartTime 是会话开始时间（T6）：session.time_created（表/列/行
// 缺失或查询失败→nil，fail-open；sid 全参数化）。吃调用方连接。
func sessionStartTime(db *sql.DB, sid string) *string {
	cols, err := probeTableCols(db, "session")
	if err != nil || !cols["id"] || !cols["time_created"] {
		return nil
	}
	var ms sql.NullInt64
	if err := db.QueryRow(
		"SELECT time_created FROM session WHERE id = ?", sid).Scan(&ms); err != nil {
		return nil
	}
	return rfc3339Millis(ms.Int64)
}

// sessionLastTurn 是最后一轮完成时间（T6，last_turn_at 的单值视图）：
// turn_usage MAX(completed_at)；表/列缺失→model_usage MAX(completed_at) 兜底
// （「最近一次完成请求」近似，回合完成=其末请求完成，两者正常情况下同步
// 落库）。查询失败→nil fail-open。2026-12-09 起实现收敛到 sessionTurnState
// 的结束时间分量——单点维护，防两条口径漂移。
func sessionLastTurn(db *sql.DB, sid string) *string {
	_, ended, _ := sessionTurnState(db, sid)
	return ended
}

// statusbarTurnRunningWindow 是「进行中」判定的新鲜度窗口（15 分钟，沿用焦点
// 会话 pinned≤15min 的现行口径）：最后完成回合之后即使有 promoted 的
// sendText 消息，超窗即不算进行中。真库取证（2026-12-09）：249 个会话存在
// 「promoted 消息晚于最后完成回合」的历史残留，绝大多数是数月前旧会话；无
// 窗口会把它们永远显示成进行中。
const statusbarTurnRunningWindow = 15 * time.Minute

// sessionTurnState 是「末轮会话」展示三态（2026-12-09）：started=最后一轮
// 开始时间、ended=最后完成回合的结束时间（last_turn_at 语义不变）、running=
// 是否有回合进行中。后两者恒按「最后完成回合」取值，进行中时 ended 也不变。
//
// 进行中的判定（turn_usage 只在回合结束时落行，进行中回合没有行，只能
// 推断）：session_input 存在 kind='sendText' ∧ status='promoted' ∧
// time_created > 最后完成回合的 completed_at（无完成回合时只要存在）∧
// time_created > now-15min 的行；命中时 started=该行 time_created。一手依据
// （2026-12-09 只读探针）：已结束回合的 turn_usage.started_at 与对应用户消息
// session_input.time_created 相差 ≤144ms，故「最后回合之后已提交、尚未落
// 回合行」的新鲜用户消息即进行中的可靠信号。
//
// 缺表/缺列/查询失败一律 fail-open：running=false、started 退回最后完成回合
// 的 started_at（缺列→nil）、ended 沿用 turn_usage 缺 completed_at 列时对
// model_usage MAX(completed_at) 的现状兜底。sid 与全部比较值绑定参数（SQL
// 红线）；running 查询由 (session_id,status) 索引定位本会话 promoted 区间
// （同 statusbarSteerDrainSQL 的成本量级）。
func sessionTurnState(db *sql.DB, sid string) (started, ended *string, running bool) {
	var lastCompletedMs int64
	hasCompleted := false
	if cols, err := probeTableCols(db, "turn_usage"); err == nil && cols["completed_at"] {
		startExpr := "NULL"
		if cols["started_at"] {
			startExpr = "started_at"
		}
		var startMS, endMS sql.NullInt64
		if err := db.QueryRow(
			"SELECT "+startExpr+", completed_at FROM turn_usage WHERE session_id = ?"+
				" ORDER BY completed_at DESC LIMIT 1", sid).Scan(&startMS, &endMS); err == nil && endMS.Valid {
			hasCompleted = true
			lastCompletedMs = endMS.Int64
			ended = rfc3339Millis(endMS.Int64)
			if startMS.Valid {
				started = rfc3339Millis(startMS.Int64)
			}
		}
	} else {
		var ms sql.NullInt64
		if err := db.QueryRow(
			"SELECT MAX(completed_at) FROM model_usage WHERE session_id = ?", sid).
			Scan(&ms); err == nil && ms.Valid {
			hasCompleted = true
			lastCompletedMs = ms.Int64
			ended = rfc3339Millis(ms.Int64)
		}
	}
	if cols, err := probeTableCols(db, "session_input"); err == nil &&
		cols["session_id"] && cols["kind"] && cols["status"] && cols["time_created"] {
		q := `SELECT time_created FROM session_input
			WHERE session_id = ? AND kind = ? AND status = ? AND time_created > ?`
		args := []any{sid, "sendText", "promoted",
			time.Now().Add(-statusbarTurnRunningWindow).UnixMilli()}
		if hasCompleted {
			q += " AND time_created > ?"
			args = append(args, lastCompletedMs)
		}
		q += " ORDER BY time_created DESC LIMIT 1"
		var ms sql.NullInt64
		if err := db.QueryRow(q, args...).Scan(&ms); err == nil && ms.Valid {
			running = true
			started = rfc3339Millis(ms.Int64)
		}
	}
	return started, ended, running
}

// zcodeProviderConfigPath 是 ZCode 用户级 provider 配置（contextWindow 的
// 唯一事实源；sessionTimeBounds 同为只读，无写面）。
func zcodeProviderConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".zcode", "v2", "provider_config.json")
}

// contextWindowFor 按模型 id 查上下文窗口（T7，每请求现读——文件 ~3KB，
// 1s 轮询量级可接受，零缓存状态；测试假根 HOME 无此文件→nil=fail-open）。
// 匹配键：modelId+providerId 双键（EqualFold）优先，modelId 单键兜底；
// properties.contextWindow<=0 视为未配置。无匹配/文件缺失/解析失败→nil。
func contextWindowFor(modelID, providerID string) *int64 {
	b, err := os.ReadFile(zcodeProviderConfigPath())
	if err != nil {
		return nil
	}
	var pc struct {
		Config struct {
			ModelConfigRules struct {
				ProviderModelRules []struct {
					ModelID    string `json:"modelId"`
					ProviderID string `json:"providerId"`
					Config     struct {
						Properties struct {
							ContextWindow int64 `json:"contextWindow"`
						} `json:"properties"`
					} `json:"config"`
				} `json:"providerModelRules"`
			} `json:"modelConfigRules"`
		} `json:"config"`
	}
	if err := json.Unmarshal(b, &pc); err != nil {
		return nil
	}
	var single *int64
	for _, r := range pc.Config.ModelConfigRules.ProviderModelRules {
		if !strings.EqualFold(r.ModelID, modelID) || r.Config.Properties.ContextWindow <= 0 {
			continue
		}
		w := r.Config.Properties.ContextWindow
		if strings.EqualFold(r.ProviderID, providerID) {
			return &w // 双键命中=最准，立即返回
		}
		if single == nil {
			single = &w
		}
	}
	return single
}

// statusbarConfigPath 是配置文件落点：<DataDir>/statusbar/config.json。
// 注意与 asar 备份（<数据根本体>/statusbar/，见 handleStatusbarState）
// 分属两层：DataDir=数据根/db（双库所在），均为契约定死的既有约定。
func (a *API) statusbarConfigPath() string {
	return filepath.Join(a.dataDir, "statusbar", "config.json")
}

// readStatusbarConfig 读配置；缺失/损坏/版本不符一律整体回落默认值
// （fail-open，状态条绝不因配置文件损坏拒渲染）。
func (a *API) readStatusbarConfig() statusbarConfig {
	cfg := defaultStatusbarConfig()
	b, err := os.ReadFile(a.statusbarConfigPath())
	if err != nil {
		return cfg
	}
	var raw statusbarConfig
	if json.Unmarshal(b, &raw) != nil || raw.Version != 1 {
		return cfg
	}
	// side_open 取值非法/缺失（旧版写出的配置文件没有该键、手工改坏）→回
	// 缺省（取 defaultStatusbarConfig().SideOpen，2026-12-01 起=external；不
	// 硬编码防两处漂移）：回显恒为合法取值，注入侧无需再判空。已存盘的合法
	// 值（含 fullscreen/embedded/overlay）原样保留——那是用户的明确选择，
	// 缺省变更不替用户改口径。
	if !statusbarSideOpenValid(raw.SideOpen) {
		raw.SideOpen = defaultStatusbarConfig().SideOpen
	}
	return raw
}

func (a *API) handleStatusbarConfigGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": a.readStatusbarConfig()})
}

// handleStatusbarConfigPost 是 POST /api/statusbar/config（全局
// withWriteToken 已校验 X-ZB-Token）。校验前置：白名单外的键、非法值
// 一律 400 且不落盘（复读仍是旧值）；通过后按「全量替换」写整份文件
// （未提及键=默认值，POST 同一 JSON 幂等）。
func (a *API) handleStatusbarConfigPost(w http.ResponseWriter, r *http.Request) {
	var m map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体非法 JSON: " + err.Error()})
		return
	}
	cfg, err := statusbarPatchConfig(defaultStatusbarConfig(), m)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	p := a.statusbarConfigPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "建配置目录: " + err.Error()})
		return
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写配置: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})
}

// statusbarPatchConfig 把 POST 的键集套到 base 上（调用方传默认值即得
// 全量替换语义）。只认白名单六键；范围外的值返回错误（"clamp" 数值域
// 即合法域，越界=400，非静默裁剪）。
func statusbarPatchConfig(base statusbarConfig, m map[string]any) (statusbarConfig, error) {
	for k, v := range m {
		switch k {
		case "color":
			s, ok := v.(string)
			// 空串=auto（继承宿主文字色），与默认值同语义合法
			if !ok || !(s == "" || statusbarHexColorRe.MatchString(s) || statusbarRGBFuncRe.MatchString(s)) {
				return base, fmt.Errorf("color 非法（空串=自动跟随界面，或 ^#RGB 3~8 位十六进制 / rgb()/rgba() 表达式）: %v", v)
			}
			base.Color = s
		case "font_family":
			s, ok := v.(string)
			if !ok || utf8.RuneCountInString(s) > 80 {
				return base, errors.New("font_family 非法（字符串且 ≤80 字符）")
			}
			base.FontFamily = s
		case "font_size":
			n, err := statusbarJSONInt(v)
			if err != nil || n < 8 || n > 20 {
				return base, fmt.Errorf("font_size 非法（8~20 整数）: %v", v)
			}
			base.FontSize = n
		case "gap":
			n, err := statusbarJSONInt(v)
			if err != nil || n < 0 || n > 40 {
				return base, fmt.Errorf("gap 非法（0~40 整数）: %v", v)
			}
			base.Gap = n
		case "letter_spacing":
			n, err := statusbarJSONInt(v)
			if err != nil || n < -2 || n > 10 {
				return base, fmt.Errorf("letter_spacing 非法（-2~10 整数）: %v", v)
			}
			base.LetterSpacing = n
		case "side_open":
			s, ok := v.(string)
			// 取值域=契约常量（大小写敏感）；非字符串（数字/null/数组）同拒。
			// 文案与契约 mock（static/mock.js）同串。
			if !ok || !statusbarSideOpenValid(s) {
				return base, fmt.Errorf("side_open 非法（external=系统默认浏览器（缺省），overlay=独占·zb 覆盖层，fullscreen=ZCode 全幅，embedded=并排·ZCode 内置浏览器）: %v", v)
			}
			base.SideOpen = s
		default:
			return base, fmt.Errorf("未知键 %q（白名单: color/font_family/font_size/gap/letter_spacing/side_open）", k)
		}
	}
	return base, nil
}

// statusbarJSONInt 收敛 JSON number→int（解码层全是 float64，非整数拒绝）。
func statusbarJSONInt(v any) (int, error) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) {
		return 0, errors.New("非整数数值")
	}
	return int(f), nil
}

// handleStatusbarState 是 GET /api/statusbar/state：汇总 asar 注入态。
// statusbarAsar 空→现探测 DefaultAsarPath（未装 ZCode 得空串→Check 报
// inaccessible）；dataRoot=DataDir 父目录（DataDir=数据根/db，asar 备份
// 与提权结果文件约定在数据根本体 <数据根>/statusbar/）。port 读
// ~/.zcode/zb.port 缺省 7900。Open 失败 fail-open（ok:true +
// state:"inaccessible"），不 500——状态条/设置页按不可用态渲染即可。
func (a *API) handleStatusbarState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	asar := a.statusbarAsar
	if asar == "" {
		asar = statusbar.DefaultAsarPath()
	}
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "asar": asar,
			"state": "inaccessible", "error": "解析用户主目录: " + err.Error()})
		return
	}
	out := statusbar.Check(asar, filepath.Dir(a.dataDir), statusbar.DefaultPort(home))
	out["ok"] = true
	writeJSON(w, http.StatusOK, out)
}

// handleStatusbarJS 是 GET /api/statusbar/js：loader 拉取的脚本本体
// （?t=Date.now() 由 loader 侧禁缓存；响应另受 noStoreAPI 双保险）。
func (a *API) handleStatusbarJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(StatusbarJS()); err != nil {
		log.Printf("httpapi: 写 statusbar.js: %v", err)
	}
}
