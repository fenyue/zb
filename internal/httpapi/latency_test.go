package httpapi

// latency_test.go 覆盖耗时明细库 M2 四端点（零真实环境）：fixture=临时
// 目录自建 mini ZCode db（turn/model/tool_usage+session 四表）+ 数据根
// latency 库（直接 store.UpsertX 灌数）。覆盖矩阵（计划·测试与验收矩阵
// M2 部分）：
//   - turns 双源去重：latency 2 轮 + ZCode db 尾部 1 新 1 重叠 → 3 轮且
//     重叠轮取 latency 值（尾部行同键被丢弃）；
//   - 空会话 200 + 空数组（禁报错）；
//   - 单轮下钻明细齐（model/tool 行序、可空列 null）+ 404 + 特殊字符
//     turn_id（%2B unescape）；
//   - perf/sessions 聚合数字对拍 fixture 手算 + offpeak 真假两例 +
//     子代理判定 + 裸 id 补充降级 + limit/days；
//   - perf/tools p50/p90 插值对拍（Bash 3 值奇数组、Read 2 值偶数组）+
//     days 窗口过滤。
// 断言期望值一律经 fx.ms() 动态生成（毫秒时间戳不埋死数），浮点分位用
// 1e-6 容差（0.9 等系数二进制不精确，插值结果非整）。

import (
	"database/sql"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"zb/internal/store"
)

// fixture 源 id 采用真实 ZCode db 字符串主键形态（非数值）。fxMid3 与
// fxTid4 在 ZCode db 侧重复出现：构造补尾回退窗重叠场景——重叠行拉回后
// 必须按源 id 去重、取 latency 值（污染值 9999 被丢弃）。
var (
	fxMid1  = "usage_model_main_turn_msg_3f2a91b0_0"
	fxMid2  = "usage_model_main_turn_msg_3f2a91b0_1"
	fxMid3  = "usage_model_main_turn_msg_3f2a91b0_2"
	fxMid4  = "usage_model_main_turn_msg_5e11c2d4_0"
	fxMid5  = "usage_model_main_turn_msg_5e11c2d4_1"
	fxMid10 = "usage_model_main_turn_msg_7c88aa11_0"
	fxMid11 = "usage_model_main_turn_msg_7c88aa11_1"
	fxTid1  = "usage_tool_9a01bb_0"
	fxTid2  = "usage_tool_9a01bb_1"
	fxTid3  = "usage_tool_9a01bb_2"
	fxTid4  = "usage_tool_9a01bb_3"
	fxTid5  = "usage_tool_9a01bb_4"
	fxTid6  = "usage_tool_9a01bb_5"
	fxTid10 = "usage_tool_9a01bb_6"
	fxTid11 = "usage_tool_9a01bb_7"
)

// latFixture 持测试服务与时间基准（t0=now-1h，全部热数据落在 days=7 窗口）。
type latFixture struct {
	ts *httptest.Server
	t0 time.Time
}

// ms 把相对 t0 的毫秒偏移换算为绝对时间戳（期望值生成单一出口）。
func (f latFixture) ms(offMS int64) int64 {
	return f.t0.Add(time.Duration(offMS) * time.Millisecond).UnixMilli()
}

// newLatencyFixture 构建双库 fixture 并起测试服务。
// latency 库（主源）：lat_s 2 轮（t1/t2，各带 model/tool 行）、lat_sub
// 1 轮（provider 含 offpeak）、lat_old 1 轮（20 天前，days 窗口外）、
// lat_esc 1 轮（turn_id 含 '+'，started_at NULL）。
// ZCode db（尾部）：lat_s 重叠轮 t2（started 晚于 latency 会话水位，
// 去重必须取 latency 值）+ 新轮 t3；model fxMid3 重叠（回退窗内拉回，按
// 源 id 去重取 latency 值）+ fxMid4/fxMid5 新行；tool fxTid4 重叠（污染
// 值证明去重取 latency 值）/fxTid5/fxTid6 新行；session 表 lat_s（主会话）
// 与 lat_sub（parent_id=lat_s），lat_old 故意无行（裸 id）。
func newLatencyFixture(t *testing.T) latFixture {
	t.Helper()
	dataDir := t.TempDir()
	zcodePath := filepath.Join(t.TempDir(), "db.sqlite")

	db, err := sql.Open("sqlite", zcodePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	exec(`CREATE TABLE turn_usage(session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
		started_at INTEGER, duration_ms INTEGER, time_to_first_token_ms INTEGER,
		model_request_count INTEGER, model_retry_count INTEGER, tool_call_count INTEGER,
		tool_error_count INTEGER, input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, status TEXT, cancelled_by_user INTEGER,
		error_type TEXT, UNIQUE(session_id, turn_id))`)
	exec(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, session_id TEXT NOT NULL,
		turn_id TEXT, agent TEXT, model_id TEXT, provider_id TEXT, query_source TEXT,
		status TEXT, started_at INTEGER, duration_ms INTEGER,
		time_to_first_token_ms INTEGER, retry_count INTEGER, input_tokens INTEGER,
		output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cancelled_by_user INTEGER, error_type TEXT)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT NOT NULL,
		turn_id TEXT, tool_call_id TEXT, tool_name TEXT, status TEXT,
		started_at INTEGER, duration_ms INTEGER, time_to_first_output_ms INTEGER,
		exit_code INTEGER, truncated INTEGER, cancelled_by_user INTEGER,
		error_type TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, directory TEXT,
		parent_id TEXT)`)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	t0 := time.Now().Add(-time.Hour)
	m := func(offMS int64) int64 { return t0.Add(time.Duration(offMS) * time.Millisecond).UnixMilli() }
	old := t0.AddDate(0, 0, -20).UnixMilli()

	// 尾部轮次：t2 重叠（dur 9999 等污染值用于证明去重取 latency 值）+ t3 新轮。
	must(`INSERT INTO turn_usage(session_id,turn_id,started_at,duration_ms,
		time_to_first_token_ms,model_request_count,model_retry_count,tool_call_count,
		tool_error_count,input_tokens,output_tokens,cache_read_input_tokens,status)
		VALUES('lat_s','t2',?,9999,999,9,9,9,9,9999,999,999,'completed')`, m(70000))
	must(`INSERT INTO turn_usage(session_id,turn_id,started_at,duration_ms,
		time_to_first_token_ms,model_request_count,tool_call_count,tool_error_count,
		input_tokens,output_tokens,cache_read_input_tokens,status)
		VALUES('lat_s','t3',?,10000,200,1,1,0,3000,300,2500,'completed')`, m(120000))
	// 尾部请求：fxMid3 重叠（回退窗内拉回，按源 id 去重取 latency 值——
	// 防御双保险）+ fxMid4（t2 补第三请求）+ fxMid5（t3）。
	must(`INSERT INTO model_usage(id,session_id,turn_id,agent,model_id,provider_id,
		query_source,status,started_at,duration_ms,time_to_first_token_ms,
		input_tokens,output_tokens)
		VALUES(?,'lat_s','t2','dup','dup','dup','dup','completed',?,9999,999,99,99)`, fxMid3, m(60200))
	must(`INSERT INTO model_usage(id,session_id,turn_id,agent,model_id,provider_id,
		query_source,status,started_at,duration_ms,time_to_first_token_ms,
		input_tokens,output_tokens)
		VALUES(?,'lat_s','t2','main','GLM-5.3','vol','main_turn','completed',?,5000,270,1500,150)`, fxMid4, m(60900))
	must(`INSERT INTO model_usage(id,session_id,turn_id,agent,model_id,provider_id,
		query_source,status,started_at,duration_ms,time_to_first_token_ms,
		input_tokens,output_tokens)
		VALUES(?,'lat_s','t3','main','GLM-5.3','vol','main_turn','completed',?,6000,200,3000,300)`, fxMid5, m(120100))
	// 尾部工具：fxTid4 重叠（污染值 9999，证明去重取 latency 值）+
	// fxTid5（t2 Bash completed）+ fxTid6（t3 Edit error）。
	must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_name,status,started_at,
		duration_ms,exit_code,error_type)
		VALUES(?,'lat_s','t2','Bash','completed',?,9999,0,NULL)`, fxTid4, m(60450))
	must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_name,status,started_at,
		duration_ms,exit_code,error_type)
		VALUES(?,'lat_s','t2','Bash','completed',?,800,0,NULL)`, fxTid5, m(60500))
	must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_name,status,started_at,
		duration_ms,exit_code,error_type)
		VALUES(?,'lat_s','t3','Edit','error',?,400,NULL,'timeout')`, fxTid6, m(120200))
	// session 补充信息：lat_old 无行（裸 id 断言点）。
	must(`INSERT INTO session(id,title,directory,parent_id)
		VALUES('lat_s','耗时主会话','F:/code/proj',NULL)`)
	must(`INSERT INTO session(id,title,directory,parent_id)
		VALUES('lat_sub','子代理乙','F:/code/proj','lat_s')`)

	// latency 主源灌数（源 id 与 ZCode db 尾部行 id 空间对齐便于推理）。
	// 句柄注入 API 并在 t.Cleanup 关闭——懒打开路径下句柄归 API 持有，
	// Windows TempDir 清理会撞文件锁（WithLatencyStore 注释说明）。
	st, err := store.OpenLatency(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	i64 := func(v int64) *int64 { return &v }
	str := func(v string) *string { return &v }
	err = st.UpsertTurns([]store.LatencyTurn{
		{SessionID: "lat_s", TurnID: "t1", StartedAt: i64(m(0)), DurationMs: i64(5000),
			TimeToFirstTokenMs: i64(300), InputTokens: i64(1000), OutputTokens: i64(100),
			CacheReadInputTokens: i64(800), Status: str("completed")},
		{SessionID: "lat_s", TurnID: "t2", StartedAt: i64(m(60000)), DurationMs: i64(8000),
			TimeToFirstTokenMs: i64(250), InputTokens: i64(2000), OutputTokens: i64(200),
			CacheReadInputTokens: i64(1500), Status: str("completed")},
		{SessionID: "lat_old", TurnID: "o1", StartedAt: i64(old), DurationMs: i64(2000),
			Status: str("completed")},
		{SessionID: "lat_sub", TurnID: "s1", StartedAt: i64(m(300000)), DurationMs: i64(500),
			TimeToFirstTokenMs: i64(100), Status: str("completed")},
		// 特殊字符轮 id + NULL started_at：PathValue unescape 与 NULL 排序口径。
		{SessionID: "lat_esc", TurnID: "turn+1", DurationMs: i64(111), Status: str("completed")},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = st.UpsertModels([]store.LatencyModel{
		{ID: fxMid1, SessionID: "lat_s", TurnID: str("t1"), Agent: str("main"),
			ModelID: str("GLM-5.3"), ProviderID: str("vol"), QuerySource: str("main_turn"),
			Status: str("completed"), StartedAt: i64(m(100)), DurationMs: i64(2000),
			TimeToFirstTokenMs: i64(300), RetryCount: i64(0), InputTokens: i64(1000), OutputTokens: i64(100)},
		{ID: fxMid2, SessionID: "lat_s", TurnID: str("t2"), Agent: str("main"),
			ModelID: str("GLM-5.3"), ProviderID: str("vol"), QuerySource: str("main_turn"),
			Status: str("completed"), StartedAt: i64(m(60100)), DurationMs: i64(3000),
			TimeToFirstTokenMs: i64(250), InputTokens: i64(1200), OutputTokens: i64(120)},
		{ID: fxMid3, SessionID: "lat_s", TurnID: str("t2"), Agent: str("main"),
			ModelID: str("GLM-5.3-Flash"), ProviderID: str("vol"), QuerySource: str("main_turn"),
			Status: str("completed"), StartedAt: i64(m(60500)), DurationMs: i64(4000),
			TimeToFirstTokenMs: i64(260), InputTokens: i64(800), OutputTokens: i64(80)},
		{ID: fxMid10, SessionID: "lat_sub", TurnID: str("s1"), Agent: str("sub"),
			ModelID: str("GLM-5.3-Flash"), ProviderID: str("offpeak-ticket-1"),
			QuerySource: str("main_turn"), Status: str("completed"),
			StartedAt: i64(m(300100)), DurationMs: i64(500), TimeToFirstTokenMs: i64(100)},
		{ID: fxMid11, SessionID: "lat_old", TurnID: str("o1"), Status: str("completed"),
			StartedAt: i64(old), DurationMs: i64(4000)},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = st.UpsertTools([]store.LatencyTool{
		// Bash 组（days=7）三值奇数：500/700/900。
		{ID: fxTid1, SessionID: "lat_s", TurnID: str("t1"), ToolName: str("Bash"),
			Status: str("completed"), StartedAt: i64(m(200)), DurationMs: i64(500), ExitCode: i64(0)},
		// Read 组两值偶数：100（error）/300。
		{ID: fxTid2, SessionID: "lat_s", TurnID: str("t1"), ToolName: str("Read"),
			Status: str("error"), ErrorType: str("not_found"), StartedAt: i64(m(300)), DurationMs: i64(100)},
		{ID: fxTid3, SessionID: "lat_s", TurnID: str("t2"), ToolName: str("Bash"),
			Status: str("completed"), StartedAt: i64(m(60300)), DurationMs: i64(700), ExitCode: i64(0)},
		{ID: fxTid4, SessionID: "lat_s", TurnID: str("t2"), ToolName: str("Read"),
			Status: str("completed"), StartedAt: i64(m(60400)), DurationMs: i64(300)},
		{ID: fxTid10, SessionID: "lat_sub", TurnID: str("s1"), ToolName: str("Bash"),
			Status: str("completed"), StartedAt: i64(m(300100)), DurationMs: i64(900), ExitCode: i64(0)},
		// Grep：20 天前，仅 days=30 窗口可见。
		{ID: fxTid11, SessionID: "lat_old", TurnID: str("o1"), ToolName: str("Grep"),
			Status: str("completed"), StartedAt: i64(old), DurationMs: i64(250)},
	})
	if err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ts := httptest.NewServer(New(s, "test-lat", "", WithHomeDir(t.TempDir()), WithZCodeDB(zcodePath), WithLatencyStore(st)).Handler())
	t.Cleanup(ts.Close)
	return latFixture{ts: ts, t0: t0}
}

// num 断言 map 字段为期望数值（JSON number → float64）。
func num(t *testing.T, row map[string]any, key string, want int64) {
	t.Helper()
	v, ok := row[key].(float64)
	if !ok {
		t.Fatalf("%s 应为数值, got %T=%v", key, row[key], row[key])
	}
	if int64(v) != want {
		t.Fatalf("%s=%v 期望 %d", key, v, want)
	}
}

// strVal 断言 map 字段为期望字符串（源 id 类字段为字符串主键）。
func strVal(t *testing.T, row map[string]any, key, want string) {
	t.Helper()
	if v, _ := row[key].(string); v != want {
		t.Fatalf("%s=%v 期望 %q", key, row[key], want)
	}
}

// fnum 断言 map 字段为期望浮点（1e-6 容差——插值系数二进制不精确）。
func fnum(t *testing.T, row map[string]any, key string, want float64) {
	t.Helper()
	v, ok := row[key].(float64)
	if !ok {
		t.Fatalf("%s 应为数值, got %T=%v", key, row[key], row[key])
	}
	if math.Abs(v-want) > 1e-6 {
		t.Fatalf("%s=%v 期望 %v", key, v, want)
	}
}

// null 断言 map 字段为 JSON null（键存在且值为 nil）。
func isNull(t *testing.T, row map[string]any, key string) {
	t.Helper()
	v, ok := row[key]
	if !ok || v != nil {
		t.Fatalf("%s 应为 null, got %T=%v", key, v, v)
	}
}

func TestSessionTurnsDualSource(t *testing.T) {
	t.Parallel()
	fx := newLatencyFixture(t)

	code, m := getJSON(t, fx.ts.URL+"/api/sessions/lat_s/turns")
	if code != http.StatusOK {
		t.Fatalf("turns code=%d: %v", code, m)
	}
	if m["session_id"] != "lat_s" {
		t.Fatalf("session_id=%v", m["session_id"])
	}
	// synced_until = latency 库该会话 MAX(started_at)（尾部行不计）。
	if su, _ := m["synced_until"].(float64); int64(su) != fx.ms(60000) {
		t.Fatalf("synced_until=%v 期望 %d", m["synced_until"], fx.ms(60000))
	}
	arr, _ := m["turns"].([]any)
	if len(arr) != 3 {
		t.Fatalf("应 3 轮（重叠 t2 去重取一）, got %d: %v", len(arr), m)
	}
	t1, t2, t3 := arr[0].(map[string]any), arr[1].(map[string]any), arr[2].(map[string]any)

	// t1：纯 latency 轮。
	if t1["turn_id"] != "t1" || t1["status"] != "completed" {
		t.Fatalf("t1=%v", t1)
	}
	num(t, t1, "seq", 1)
	num(t, t1, "started_at", fx.ms(0))
	num(t, t1, "duration_ms", 5000)
	num(t, t1, "ttft_ms", 300)
	num(t, t1, "model_requests", 1)
	num(t, t1, "model_duration_ms", 2000)
	num(t, t1, "tool_calls", 2)
	num(t, t1, "tool_duration_ms", 600)
	num(t, t1, "tool_errors", 1)
	num(t, t1, "input_tokens", 1000)
	num(t, t1, "output_tokens", 100)
	num(t, t1, "cache_read", 800)

	// t2：重叠轮——started/duration 必须取 latency 值（ZCode db 尾部行
	// started=+70s、dur=9999 被丢弃）；聚合含尾部 model fxMid4/tool fxTid5。
	if t2["turn_id"] != "t2" {
		t.Fatalf("第 2 轮应 t2: %v", t2)
	}
	num(t, t2, "seq", 2)
	num(t, t2, "started_at", fx.ms(60000))
	num(t, t2, "duration_ms", 8000)
	num(t, t2, "ttft_ms", 250)
	num(t, t2, "model_requests", 3)
	num(t, t2, "model_duration_ms", 12000)
	num(t, t2, "tool_calls", 3)
	num(t, t2, "tool_duration_ms", 1800)
	num(t, t2, "tool_errors", 0)
	num(t, t2, "input_tokens", 2000)
	num(t, t2, "output_tokens", 200)
	num(t, t2, "cache_read", 1500)

	// t3：纯 ZCode db 尾部轮。
	if t3["turn_id"] != "t3" {
		t.Fatalf("第 3 轮应 t3: %v", t3)
	}
	num(t, t3, "seq", 3)
	num(t, t3, "started_at", fx.ms(120000))
	num(t, t3, "duration_ms", 10000)
	num(t, t3, "ttft_ms", 200)
	num(t, t3, "model_requests", 1)
	num(t, t3, "model_duration_ms", 6000)
	num(t, t3, "tool_calls", 1)
	num(t, t3, "tool_duration_ms", 400)
	num(t, t3, "tool_errors", 1)
	num(t, t3, "input_tokens", 3000)
	num(t, t3, "output_tokens", 300)
	num(t, t3, "cache_read", 2500)
}

func TestSessionTurnsEmpty(t *testing.T) {
	t.Parallel()
	fx := newLatencyFixture(t)

	code, m := getJSON(t, fx.ts.URL+"/api/sessions/nope/turns")
	if code != http.StatusOK {
		t.Fatalf("空会话应 200, got %d: %v", code, m)
	}
	isNull(t, m, "synced_until")
	arr, ok := m["turns"].([]any)
	if !ok || len(arr) != 0 {
		t.Fatalf("turns 应空数组, got %T=%v", m["turns"], m["turns"])
	}
}

func TestSessionTurnDetail(t *testing.T) {
	t.Parallel()
	fx := newLatencyFixture(t)

	code, m := getJSON(t, fx.ts.URL+"/api/sessions/lat_s/turns/t2")
	if code != http.StatusOK {
		t.Fatalf("detail code=%d: %v", code, m)
	}
	turn, _ := m["turn"].(map[string]any)
	if turn == nil || turn["turn_id"] != "t2" {
		t.Fatalf("turn=%v", m["turn"])
	}
	num(t, turn, "seq", 2)
	num(t, turn, "duration_ms", 8000)

	// models：t2 三行按 started_at 升序（latency id2/id3 + 尾部 id4）。
	models, _ := m["models"].([]any)
	if len(models) != 3 {
		t.Fatalf("t2 应 3 条请求明细, got %v", m["models"])
	}
	m0, m1, m2 := models[0].(map[string]any), models[1].(map[string]any), models[2].(map[string]any)
	if m0["model_id"] != "GLM-5.3" || m1["model_id"] != "GLM-5.3-Flash" || m2["model_id"] != "GLM-5.3" {
		t.Fatalf("models 顺序异常: %v / %v / %v", m0, m1, m2)
	}
	strVal(t, m0, "id", fxMid2)
	num(t, m0, "duration_ms", 3000)
	num(t, m0, "ttft_ms", 250)
	num(t, m0, "input_tokens", 1200)
	num(t, m0, "output_tokens", 120)
	if m0["agent"] != "main" || m0["provider_id"] != "vol" || m0["query_source"] != "main_turn" || m0["status"] != "completed" {
		t.Fatalf("m0 元数据异常: %v", m0)
	}
	isNull(t, m0, "retry_count") // fxMid2 未灌 retry → JSON null
	strVal(t, m1, "id", fxMid3)
	num(t, m1, "duration_ms", 4000)
	strVal(t, m2, "id", fxMid4)
	num(t, m2, "duration_ms", 5000)
	num(t, m2, "ttft_ms", 270)

	// tools：t2 三行按 started_at 升序（latency fxTid3/fxTid4 + 尾部 fxTid5；
	// 重叠 fxTid4 拉回后被去重，tl1 必取 latency 值 300 而非污染值 9999）。
	tools, _ := m["tools"].([]any)
	if len(tools) != 3 {
		t.Fatalf("t2 应 3 条工具明细, got %v", m["tools"])
	}
	tl0, tl1, tl2 := tools[0].(map[string]any), tools[1].(map[string]any), tools[2].(map[string]any)
	strVal(t, tl0, "id", fxTid3)
	if tl0["tool_name"] != "Bash" || tl0["status"] != "completed" {
		t.Fatalf("tl0=%v", tl0)
	}
	num(t, tl0, "duration_ms", 700)
	num(t, tl0, "exit_code", 0)
	strVal(t, tl1, "id", fxTid4)
	if tl1["tool_name"] != "Read" {
		t.Fatalf("tl1=%v", tl1)
	}
	num(t, tl1, "duration_ms", 300)
	isNull(t, tl1, "exit_code")
	isNull(t, tl1, "truncated")
	strVal(t, tl2, "id", fxTid5)
	num(t, tl2, "duration_ms", 800)

	// 不存在的轮 → 404。
	code, m = getJSON(t, fx.ts.URL+"/api/sessions/lat_s/turns/zzz")
	if code != http.StatusNotFound {
		t.Fatalf("未知轮应 404, got %d: %v", code, m)
	}

	// 特殊字符轮 id：URL 编码 %2B → PathValue 还原 '+'。
	code, m = getJSON(t, fx.ts.URL+"/api/sessions/lat_esc/turns/turn%2B1")
	if code != http.StatusOK {
		t.Fatalf("特殊字符轮 code=%d: %v", code, m)
	}
	turn, _ = m["turn"].(map[string]any)
	if turn == nil || turn["turn_id"] != "turn+1" {
		t.Fatalf("turn_id 应 turn+1: %v", m["turn"])
	}
	isNull(t, turn, "started_at")
	num(t, turn, "duration_ms", 111)
	// 该轮无任何 model/tool 行 → 空数组禁 null。
	if arr, _ := m["models"].([]any); len(arr) != 0 {
		t.Fatalf("models 应空数组: %v", m["models"])
	}
	if arr, _ := m["tools"].([]any); len(arr) != 0 {
		t.Fatalf("tools 应空数组: %v", m["tools"])
	}
}

func TestPerfSessions(t *testing.T) {
	t.Parallel()
	fx := newLatencyFixture(t)

	code, m := getJSON(t, fx.ts.URL+"/api/perf/sessions?days=7")
	if code != http.StatusOK {
		t.Fatalf("perf/sessions code=%d: %v", code, m)
	}
	num(t, m, "days", 7)
	arr, _ := m["sessions"].([]any)
	if len(arr) != 2 {
		t.Fatalf("days=7 应 2 会话（lat_old 20 天前被窗口滤除）, got %d: %v", len(arr), m)
	}
	s0, s1 := arr[0].(map[string]any), arr[1].(map[string]any)

	// s0=lat_s：Σturn=5000+8000；请求/工具聚合仅 latency 库口径
	// （3 请求 2000+3000+4000；4 工具 500+100+700+300）。
	if s0["session_id"] != "lat_s" {
		t.Fatalf("排序首位应 lat_s: %v", s0)
	}
	if s0["title"] != "耗时主会话" || s0["directory"] != "F:/code/proj" {
		t.Fatalf("lat_s 补充信息异常: %v", s0)
	}
	isNull(t, s0, "parent_id")
	if s0["is_subagent"] != false || s0["offpeak"] != false {
		t.Fatalf("lat_s 标记异常: %v", s0)
	}
	num(t, s0, "turns", 2)
	num(t, s0, "model_requests", 3)
	num(t, s0, "model_duration_ms", 9000)
	num(t, s0, "tool_calls", 4)
	num(t, s0, "tool_duration_ms", 1600)
	num(t, s0, "total_duration_ms", 13000)
	num(t, s0, "ttft_sum", 550)
	num(t, s0, "input_tokens", 3000)
	num(t, s0, "output_tokens", 300)
	num(t, s0, "last_started_at", fx.ms(60000))

	// s1=lat_sub：子代理判定 + offpeak 命中（provider_id 含 offpeak）。
	if s1["session_id"] != "lat_sub" {
		t.Fatalf("排序次位应 lat_sub: %v", s1)
	}
	if s1["parent_id"] != "lat_s" || s1["is_subagent"] != true {
		t.Fatalf("lat_sub 子代理判定异常: %v", s1)
	}
	if s1["offpeak"] != true {
		t.Fatalf("lat_sub offpeak 应 true: %v", s1)
	}
	num(t, s1, "turns", 1)
	num(t, s1, "model_requests", 1)
	num(t, s1, "model_duration_ms", 500)
	num(t, s1, "tool_calls", 1)
	num(t, s1, "tool_duration_ms", 900)
	num(t, s1, "total_duration_ms", 500)

	// limit 截断与非法值。
	code, m = getJSON(t, fx.ts.URL+"/api/perf/sessions?days=7&limit=1")
	if code != http.StatusOK {
		t.Fatalf("limit=1 code=%d", code)
	}
	if arr, _ = m["sessions"].([]any); len(arr) != 1 {
		t.Fatalf("limit=1 应 1 行: %v", m)
	}
	code, _ = getJSON(t, fx.ts.URL+"/api/perf/sessions?days=7&limit=abc")
	if code != http.StatusBadRequest {
		t.Fatalf("limit=abc 应 400, got %d", code)
	}

	// days=30：lat_old 入窗（会话表无行 → 裸 id + null 补充字段）。
	code, m = getJSON(t, fx.ts.URL+"/api/perf/sessions?days=30")
	if code != http.StatusOK {
		t.Fatalf("days=30 code=%d: %v", code, m)
	}
	num(t, m, "days", 30)
	arr, _ = m["sessions"].([]any)
	if len(arr) != 3 {
		t.Fatalf("days=30 应 3 会话, got %d: %v", len(arr), m)
	}
	old := arr[1].(map[string]any) // Σ=2000，居中
	if old["session_id"] != "lat_old" {
		t.Fatalf("days=30 第 2 位应 lat_old: %v", old)
	}
	isNull(t, old, "title")
	isNull(t, old, "directory")
	isNull(t, old, "parent_id")
	if old["is_subagent"] != false || old["offpeak"] != false {
		t.Fatalf("lat_old 标记异常: %v", old)
	}
	num(t, old, "turns", 1)
	num(t, old, "total_duration_ms", 2000)
	num(t, old, "model_duration_ms", 4000)
	num(t, old, "tool_duration_ms", 250)
}

func TestPerfTools(t *testing.T) {
	t.Parallel()
	fx := newLatencyFixture(t)

	code, m := getJSON(t, fx.ts.URL+"/api/perf/tools?days=7")
	if code != http.StatusOK {
		t.Fatalf("perf/tools code=%d: %v", code, m)
	}
	num(t, m, "days", 7)
	arr, _ := m["tools"].([]any)
	// Edit 只在 ZCode db 尾部（latency-only 端点不可见）。
	if len(arr) != 2 {
		t.Fatalf("days=7 应 2 工具, got %d: %v", len(arr), m)
	}
	bash, read := arr[0].(map[string]any), arr[1].(map[string]any)
	if bash["tool_name"] != "Bash" || read["tool_name"] != "Read" {
		t.Fatalf("排序异常: %v / %v", bash, read)
	}
	// Bash：3 值奇数组 [500,700,900]——p50=700，p90=700+200*0.8=860（插值）。
	num(t, bash, "count", 3)
	num(t, bash, "total_ms", 2100)
	num(t, bash, "max_ms", 900)
	fnum(t, bash, "p50_ms", 700)
	fnum(t, bash, "p90_ms", 860)
	num(t, bash, "errors", 0)
	// Read：2 值偶数组 [100,300]——p50=200（偶数取中点插值），p90=280。
	num(t, read, "count", 2)
	num(t, read, "total_ms", 400)
	num(t, read, "max_ms", 300)
	fnum(t, read, "p50_ms", 200)
	fnum(t, read, "p90_ms", 280)
	num(t, read, "errors", 1) // 100ms 行 status=error

	// days=30：Grep（250ms，单值 p50=p90=max）入窗，按 total 升位插入末位。
	code, m = getJSON(t, fx.ts.URL+"/api/perf/tools?days=30")
	if code != http.StatusOK {
		t.Fatalf("days=30 code=%d: %v", code, m)
	}
	arr, _ = m["tools"].([]any)
	if len(arr) != 3 {
		t.Fatalf("days=30 应 3 工具, got %d: %v", len(arr), m)
	}
	grep := arr[2].(map[string]any)
	if grep["tool_name"] != "Grep" {
		t.Fatalf("days=30 末位应 Grep: %v", grep)
	}
	num(t, grep, "count", 1)
	num(t, grep, "total_ms", 250)
	num(t, grep, "max_ms", 250)
	fnum(t, grep, "p50_ms", 250)
	fnum(t, grep, "p90_ms", 250)

	// days 非法回退 7（同 trend 家族容错）。
	code, m = getJSON(t, fx.ts.URL+"/api/perf/tools?days=abc")
	if code != http.StatusOK {
		t.Fatalf("days=abc code=%d", code)
	}
	num(t, m, "days", 7)
	if arr, _ = m["tools"].([]any); len(arr) != 2 {
		t.Fatalf("days=abc 应回退 7 窗口: %v", m)
	}
}

// TestUsageSpeed 覆盖 GET /api/usage/speed（2026-11-25 v2 按模型分线）：
// 逐秒桶手算对拍（速度/桶中点/模型排序/小时合计 N）、超宽窗分桶均值、
// 非法参数钳制缺省 24h 窗、倒置钳制空窗（series 空数组非 null）。
func TestUsageSpeed(t *testing.T) {
	t.Parallel()
	fx := newLatencyFixture(t)

	// 窄窗 [m(0), m(70000)]：span=70s → bucket_ms=1000（逐秒桶，sampled=false）。
	// 有效点 fxMid1/2/3（fxMid10 无 output 整点丢弃）。手算：
	//   fxMid1 GLM-5.3   @m(100)   dur2000 ttft300 out100 → 58.8  idx0  mid=m(0)+500
	//   fxMid2 GLM-5.3   @m(60100) dur3000 ttft250 out120 → 43.6  idx60 mid=m(0)+60500
	//   fxMid3 Flash     @m(60500) dur4000 ttft260 out80  → 21.4  idx60 mid=m(0)+60500
	// 模型排序：计数 2:1 → GLM-5.3 先。
	from := fx.ms(0)
	to := fx.ms(70000)
	code, m := getJSON(t, fx.ts.URL+"/api/usage/speed?from="+strconv.FormatInt(from, 10)+
		"&to="+strconv.FormatInt(to, 10))
	if code != http.StatusOK {
		t.Fatalf("usage/speed code=%d: %v", code, m)
	}
	num(t, m, "bucket_ms", 1000)
	if m["sampled"] != false {
		t.Fatalf("70s 窗不应分桶: %v", m["sampled"])
	}
	if m["models_omitted"] != float64(0) {
		t.Fatalf("models_omitted 应 0: %v", m["models_omitted"])
	}
	models, _ := m["models"].([]any)
	if len(models) != 2 || models[0] != "GLM-5.3" || models[1] != "GLM-5.3-Flash" {
		t.Fatalf("models 排序不符: %v", models)
	}
	series, _ := m["series"].([]any)
	if len(series) != 2 {
		t.Fatalf("应 2 模型曲线, got %d", len(series))
	}
	type expPt struct {
		ts float64
		v  float64
		n  float64
	}
	check := func(si int, model string, want []expPt) {
		t.Helper()
		s, _ := series[si].(map[string]any)
		if s == nil || s["model"] != model {
			t.Fatalf("series[%d].model 应 %s: %v", si, model, s)
		}
		pts, _ := s["points"].([]any)
		if len(pts) != len(want) {
			t.Fatalf("%s 点数=%d 期望 %d: %v", model, len(pts), len(want), pts)
		}
		for i, w := range want {
			p, _ := pts[i].(map[string]any)
			if p == nil || p["ts"] != w.ts || p["v"] != w.v || p["n"] != w.n {
				t.Fatalf("%s 点[%d]=%v 期望 {ts:%v v:%v n:%v}", model, i, p, w.ts, w.v, w.n)
			}
		}
		// 小时聚合只锁合计 N（跨本地小时边界 nondeterministic，明细 store 层已锁）。
		hs, _ := s["hours"].([]any)
		var nSum float64
		for _, hh := range hs {
			hm, _ := hh.(map[string]any)
			if hm != nil {
				nSum += hm["n"].(float64)
			}
		}
		var wantN float64
		for _, w := range want {
			wantN += w.n
		}
		if nSum != wantN {
			t.Fatalf("%s 小时合计 N=%v 期望 %v", model, nSum, wantN)
		}
	}
	check(0, "GLM-5.3", []expPt{
		{float64(from + 500), 58.8, 1},
		{float64(from + 60500), 43.6, 1},
	})
	check(1, "GLM-5.3-Flash", []expPt{
		{float64(from + 60500), 21.4, 1},
	})

	// 超宽窗（from=0 合法=全部）：bucket_ms 巨大 → sampled=true，每模型单桶均值：
	// GLM-5.3=(58.8235+43.6363)/2=51.2 n2；Flash=21.4 n1；ts=from+bm/2。
	code, m = getJSON(t, fx.ts.URL+"/api/usage/speed?from=0&to=9999999999999")
	if code != http.StatusOK {
		t.Fatalf("超宽窗 code=%d: %v", code, m)
	}
	if m["sampled"] != true {
		t.Fatalf("超宽窗应 sampled=true: %v", m["sampled"])
	}
	series, _ = m["series"].([]any)
	if len(series) != 2 {
		t.Fatalf("超宽窗应 2 模型曲线, got %d", len(series))
	}
	s0, _ := series[0].(map[string]any)
	p0s, _ := s0["points"].([]any)
	if len(p0s) != 1 {
		t.Fatalf("GLM-5.3 超宽窗应单桶, got %d", len(p0s))
	}
	p0, _ := p0s[0].(map[string]any)
	fnum(t, p0, "v", 51.2)
	num(t, p0, "n", 2)
	s1, _ := series[1].(map[string]any)
	p1s, _ := s1["points"].([]any)
	if len(p1s) != 1 {
		t.Fatalf("Flash 超宽窗应单桶, got %d", len(p1s))
	}
	p1, _ := p1s[0].(map[string]any)
	fnum(t, p1, "v", 21.4)

	// 非法参数钳缺省（to=now、from=to−24h）：fixture 热数据全在近 1h → 2 模型 3 点。
	code, m = getJSON(t, fx.ts.URL+"/api/usage/speed?from=abc&to=xyz")
	if code != http.StatusOK {
		t.Fatalf("非法参数 code=%d: %v", code, m)
	}
	series, _ = m["series"].([]any)
	total := 0
	for _, sv := range series {
		sm, _ := sv.(map[string]any)
		ps, _ := sm["points"].([]any)
		total += len(ps)
	}
	if len(series) != 2 || total != 3 {
		t.Fatalf("缺省 24h 窗应 2 模型 3 点, got %d 模型 %d 点", len(series), total)
	}

	// 倒置钳制（from≥to → from=to−24h，to=1000 → 远古窗）：series 空数组非 null。
	code, m = getJSON(t, fx.ts.URL+"/api/usage/speed?from=5000&to=1000")
	if code != http.StatusOK {
		t.Fatalf("倒置钳制 code=%d: %v", code, m)
	}
	series, _ = m["series"].([]any)
	if series == nil || len(series) != 0 {
		t.Fatalf("倒置钳制后应空数组非 null: %v", m)
	}
}
