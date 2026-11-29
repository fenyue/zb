package httpapi

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zb/internal/store"
)

// seedUsage 灌 2025-06-07/09/10 三天运行数据（06-08 缺失=补零用例）：
// sess_a=main 两日、sess_b=subagent 一日、sess_c=06-09 subagent + 06-10 main
// （首见=subagent，校验 kind 口径）、sess_d=session_cache 窗口外行（须排除）。
func seedUsage(t *testing.T) *store.Store {
	t.Helper()
	s := seedStore(t) // 复用 entry 种子（usage 接口不读 entry，仅为库非空）
	if err := s.UpsertUsageSnapshots([]store.UsageRow{
		{Date: "2025-06-07", SessionID: "sess_a", AgentKind: "main", Model: "glm-5.3",
			TokIn: 1000, TokOut: 2000, CacheRead: 5000, CacheWrite: 700, Reasoning: 90, Phantom: 2},
		{Date: "2025-06-09", SessionID: "sess_a", AgentKind: "main", Model: "glm-5.3",
			TokIn: 3000, TokOut: 4000, CacheRead: 7000, CacheWrite: 1100, Reasoning: 10},
		{Date: "2025-06-09", SessionID: "sess_b", AgentKind: "subagent", Model: "glm-5.3",
			TokIn: 500, TokOut: 300, CacheWrite: 200, Reasoning: 5},
		{Date: "2025-06-09", SessionID: "sess_c", AgentKind: "subagent", Model: "glm-4.7",
			TokIn: 100, TokOut: 50, Phantom: 1},
		{Date: "2025-06-10", SessionID: "sess_c", AgentKind: "main", Model: "glm-4.7",
			TokIn: 10, TokOut: 20, CacheWrite: 30, Reasoning: 40},
	}); err != nil {
		t.Fatalf("灌 usage_snapshot: %v", err)
	}
	if err := s.UpsertSessionHealth([]store.SessionHealthRow{
		{SessionID: "sess_d", Date: "2025-05-01", Tokens: 88888, AnomaliesJSON: `[]`},
		{SessionID: "sess_c", Date: "2025-06-09", Tokens: 99999,
			AnomaliesJSON: `[{"type":"subagent_over_200k","count":2},{"type":"high_retry","count":3}]`},
		{SessionID: "sess_a", Date: "2025-06-10", Tokens: 50000, AnomaliesJSON: `[]`},
	}); err != nil {
		t.Fatalf("灌 session_cache: %v", err)
	}
	// 日报仅 06-09 有 top5（sess_c → 标题/模型/峰值/增量/请求数回填源）。
	if err := s.UpsertDailyReport("2025-06-09",
		`{"top5_sessions":[{"session_id":"sess_c","title":"重构会话","tokens":1,`+
			`"model":"glm-4.7","peak_input":260000,"non_cache_total":3000,"requests":42,"anomalies":[]}]}`); err != nil {
		t.Fatalf("灌 daily_report: %v", err)
	}
	return s
}

func TestAPIUsage(t *testing.T) {
	t.Parallel()
	s := seedUsage(t)
	ts := httptest.NewServer(newTestAPI(t, s, WithZCodeDB("")).Handler())
	defer ts.Close()

	// days=4：窗口 2025-06-07..06-10（右端点=max 日期），06-08 缺日补零。
	code, m := getJSON(t, ts.URL+"/api/usage?days=4")
	if code != 200 {
		t.Fatalf("usage code=%d: %v", code, m)
	}
	days, _ := m["days"].([]any)
	if len(days) != 4 {
		t.Fatalf("days 应为 4 行（含缺日补零），实得 %d: %v", len(days), m)
	}
	first, _ := days[0].(map[string]any)
	last, _ := days[3].(map[string]any)
	if first["date"] != "2025-06-07" || last["date"] != "2025-06-10" {
		t.Fatalf("days 应升序 06-07→06-10: %v → %v", first["date"], last["date"])
	}
	mid, _ := days[1].(map[string]any)
	for _, k := range []string{"main_in", "main_out", "sub_in", "sub_out", "cache_read",
		"cache_write", "reasoning", "phantom"} {
		if mid[k] != float64(0) {
			t.Errorf("缺日 06-08 的 %s 应补零，实得 %v", k, mid[k])
		}
	}
	// 06-07 行：main 独占 + cache 读写/推理 + phantom。
	if first["main_in"] != float64(1000) || first["main_out"] != float64(2000) ||
		first["cache_read"] != float64(5000) || first["cache_write"] != float64(700) ||
		first["reasoning"] != float64(90) || first["phantom"] != float64(2) {
		t.Errorf("06-07 聚合异常: %v", first)
	}

	// days[].models（v3 日×模型真实矩阵；v4.1 三段 {in,out,cache_read}——
	// 按模型日期轴数据源）：06-07 单模型（cache_read>in 的钳制用例归前端）；
	// 06-08 缺日无该字段（omitempty）；06-09 同日两会话同模型合并+双模型
	// in 降序；06-10 模型翻转。Σin 恒等于当日 main_in+sub_in、Σout 恒等于
	// main_out+sub_out（正交不变量）。
	checkDayModels := func(day map[string]any, want ...[4]any) {
		t.Helper()
		if len(want) == 0 {
			if _, has := day["models"]; has {
				t.Errorf("%v 不应带 models 字段: %v", day["date"], day["models"])
			}
			return
		}
		ms, _ := day["models"].([]any)
		if len(ms) != len(want) {
			t.Fatalf("%v models 行数=%d want %d: %v", day["date"], len(ms), len(want), ms)
		}
		sumIn, sumOut := 0.0, 0.0
		for i, w := range want {
			m, _ := ms[i].(map[string]any)
			if m["model"] != w[0] || m["in"] != w[1] || m["out"] != w[2] || m["cache_read"] != w[3] {
				t.Errorf("%v models[%d]=%v want %v（model/in/out/cache_read）", day["date"], i, m, w)
			}
			if v, ok := m["in"].(float64); !ok || v < 0 {
				t.Errorf("%v models[%d].in=%v 应为非负数", day["date"], i, m["in"])
			}
			if v, ok := m["out"].(float64); !ok || v < 0 {
				t.Errorf("%v models[%d].out=%v 应为非负数", day["date"], i, m["out"])
			}
			if v, ok := m["cache_read"].(float64); !ok || v < 0 {
				t.Errorf("%v models[%d].cache_read=%v 应为非负数", day["date"], i, m["cache_read"])
			}
			sumIn += m["in"].(float64)
			sumOut += m["out"].(float64)
		}
		if sumIn != float64(day["main_in"].(float64))+float64(day["sub_in"].(float64)) {
			t.Errorf("%v models Σin=%v 应等于当日输入 %v+%v",
				day["date"], sumIn, day["main_in"], day["sub_in"])
		}
		if sumOut != float64(day["main_out"].(float64))+float64(day["sub_out"].(float64)) {
			t.Errorf("%v models Σout=%v 应等于当日输出 %v+%v",
				day["date"], sumOut, day["main_out"], day["sub_out"])
		}
	}
	checkDayModels(first, [4]any{"glm-5.3", float64(1000), float64(2000), float64(5000)})
	checkDayModels(mid) // 06-08 缺日补零行：无 models 字段
	d09, _ := days[2].(map[string]any)
	checkDayModels(d09,
		[4]any{"glm-5.3", float64(3500), float64(4300), float64(7000)},
		[4]any{"glm-4.7", float64(100), float64(50), float64(0)})
	checkDayModels(last, [4]any{"glm-4.7", float64(10), float64(20), float64(0)})

	totals, _ := m["totals"].(map[string]any)
	want := map[string]float64{
		"main_in": 4010, "main_out": 6020, "sub_in": 600, "sub_out": 350,
		"cache_read": 12000, "cache_write": 2030, "reasoning": 145,
		"sessions": 3, "phantom_sessions": 2, "days": 4,
	}
	for k, v := range want {
		if totals[k] != v {
			t.Errorf("totals.%s=%v 期望 %v", k, totals[k], v)
		}
	}

	// models（契约 v2 四维度）：总量降序（glm-5.3=4500+6300 > glm-4.7=110+70）。
	models, _ := m["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("models 应 2 行: %v", m)
	}
	m0, _ := models[0].(map[string]any)
	m1, _ := models[1].(map[string]any)
	if m0["model"] != "glm-5.3" || m0["in"] != float64(4500) || m0["out"] != float64(6300) ||
		m0["cache_read"] != float64(12000) || m0["cache_write"] != float64(2000) ||
		m0["sessions"] != float64(2) {
		t.Errorf("models[0] 异常: %v", m0)
	}
	if m1["model"] != "glm-4.7" || m1["in"] != float64(110) || m1["out"] != float64(70) ||
		m1["cache_write"] != float64(30) || m1["sessions"] != float64(1) {
		t.Errorf("models[1] 异常: %v", m1)
	}

	// top_sessions（契约 v2）：窗口外 sess_d 排除；tokens 降序；title/model/
	// peak/non_cache/requests 从日报 top5 回填；agent_kind=usage 首见；
	// anomalies 为 {type,count} 对象数组。
	tops, _ := m["top_sessions"].([]any)
	if len(tops) != 2 {
		t.Fatalf("top_sessions 应 2 行（sess_d 窗口外排除）: %v", m)
	}
	t0, _ := tops[0].(map[string]any)
	if t0["session_id"] != "sess_c" || t0["title"] != "重构会话" ||
		t0["agent_kind"] != "subagent" || t0["model"] != "glm-4.7" ||
		t0["requests"] != float64(42) {
		t.Errorf("top_sessions[0] 异常: %v", t0)
	}
	tk, _ := t0["tokens"].(map[string]any)
	for k, v := range map[string]float64{
		"in": 110, "out": 70, "cache_read": 0, "cache_write": 30,
		"reasoning": 40, "peak": 260000, "non_cache": 3000,
	} {
		if tk[k] != v {
			t.Errorf("top_sessions[0].tokens.%s=%v 期望 %v", k, tk[k], v)
		}
	}
	anoms, _ := t0["anomalies"].([]any)
	if len(anoms) != 2 {
		t.Fatalf("anomalies 应 2 条: %v", anoms)
	}
	a0, _ := anoms[0].(map[string]any)
	a1, _ := anoms[1].(map[string]any)
	if a0["type"] != "subagent_over_200k" || a0["count"] != float64(2) ||
		a1["type"] != "high_retry" || a1["count"] != float64(3) {
		t.Errorf("anomalies 应为 {type,count} 对象数组: %v", anoms)
	}
	t1, _ := tops[1].(map[string]any)
	if t1["session_id"] != "sess_a" || t1["agent_kind"] != "main" || t1["requests"] != float64(0) {
		t.Errorf("top_sessions[1] 异常（无日报回填 requests=0）: %v", t1)
	}
	if anoms1, _ := t1["anomalies"].([]any); len(anoms1) != 0 {
		t.Errorf("空 anomalies 应为 [] 非 null: %v", t1)
	}
}

func TestAPIUsageParams(t *testing.T) {
	t.Parallel()
	s := seedUsage(t)
	ts := httptest.NewServer(newTestAPI(t, s, WithZCodeDB("")).Handler())
	defer ts.Close()

	for _, q := range []string{"days=0", "days=-1", "days=abc"} {
		code, m := getJSON(t, ts.URL+"/api/usage?"+q)
		if code != http.StatusBadRequest {
			t.Errorf("%s 应 400，实得 %d: %v", q, code, m)
		}
	}
	// days 缺省=30（窗口右端点不变，长度=30）。
	code, m := getJSON(t, ts.URL+"/api/usage")
	if code != 200 {
		t.Fatalf("缺省 days code=%d", code)
	}
	if days, _ := m["days"].([]any); len(days) != 30 {
		t.Errorf("缺省 days 应 30 行，实得 %d", len(days))
	}
	// days 超上限 clamp=366（契约 v2 放宽）。
	code, m = getJSON(t, ts.URL+"/api/usage?days=5000")
	if code != 200 {
		t.Fatalf("超上限 days code=%d: %v", code, m)
	}
	if days, _ := m["days"].([]any); len(days) != 366 {
		t.Errorf("days=5000 应 clamp 366，实得 %d", len(days))
	}
	// days=all：全期=快照最早..最晚（06-07..06-10），totals.days=跨度 4。
	code, m = getJSON(t, ts.URL+"/api/usage?days=all")
	if code != 200 {
		t.Fatalf("days=all code=%d: %v", code, m)
	}
	days, _ := m["days"].([]any)
	if len(days) != 4 {
		t.Fatalf("days=all 应覆盖全期 4 行，实得 %d: %v", len(days), m)
	}
	if d0, _ := days[0].(map[string]any); d0["date"] != "2025-06-07" {
		t.Errorf("days=all 起点应为快照最早日 06-07: %v", d0["date"])
	}
	if totals, _ := m["totals"].(map[string]any); totals["days"] != float64(4) {
		t.Errorf("days=all totals.days 应 4: %v", totals)
	}
}

func TestAPIUsageEmpty(t *testing.T) {
	t.Parallel()
	s := seedStore(t) // 无任何 usage_snapshot 行
	ts := httptest.NewServer(newTestAPI(t, s, WithZCodeDB("")).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/usage?days=7")
	if code != 200 {
		t.Fatalf("空库应 200（空态非错误），实得 %d: %v", code, m)
	}
	for _, k := range []string{"days", "models", "top_sessions"} {
		arr, _ := m[k].([]any)
		if len(arr) != 0 {
			t.Errorf("空库 %s 应为 []: %v", k, m[k])
		}
	}
}

// —— off_peak/non_off_peak 两节（计划 2026-10-21）：fixture 布局镜像真机
// （zcodeDB=<tmp>/.zcode/cli/db/db.sqlite 上溯四级=tmp 根，tasks-index=
// <tmp>/.zcode/v2/tasks-index.sqlite），零真实环境；时刻用固定本地串，与
// usage 窗口端点（ParseInLocation Local）同源，无 now 依赖 ——

// opMS 固定本地时刻 → unix ms（fixture 专用；解析失败直接 Fatal）。
func opMS(t *testing.T, s string) int64 {
	t.Helper()
	v, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		t.Fatalf("fixture 时刻 %q: %v", s, err)
	}
	return v.UnixMilli()
}

// buildOffPeakFixture 建假 ZCode db（model_usage 十行）与假 tasks-index
// （四窗口 + 一条 queued NULL 行），返回 zcodeDB 路径。窗口/行设计（请求窗=2025-06-07 00:00 起，
// 与 seedUsage 快照窗 days=4 右端 06-10 对齐）：
//   - T1 opA 06-06 22:00→06-07 10:00：起点在窗外 → 裁剪 [06-07 00:00,10:00]，
//     计 09:00 行（06-06 23:00 行排除）——跨天裁剪用例；
//   - T2 opA 06-09 20:00→NULL：ended 空 3h 兜底 → [20:00,23:00]，计 21:00 行；
//   - T3 opB 06-08 01:00→02:00（status failed 任意计）：完整在窗内，计 01:30 行；
//   - T4 opC 06-05 10:00→11:00：整窗在请求窗前 → 裁后零长剔除，行不计。
func buildOffPeakFixture(t *testing.T, withTasks bool) string {
	t.Helper()
	root := t.TempDir()
	zcodeDB := filepath.Join(root, ".zcode", "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(zcodeDB), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", zcodeDB) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, session_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, turn_id TEXT,
		provider_id TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	// session 表：子代理归并链（parent_id 非空=子代理会话，usage_live
	// subagentParentMap 同源口径）；sub_a1 挂 opA 下（孙代理 sub_a2 挂
	// sub_a1 下验证链式上溯），sub_b1 挂无窗口 plain 下（不归并任何闲时）。
	if _, err := db.Exec(`CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT);
		INSERT INTO session(id,parent_id) VALUES
		('opA',NULL),('opB',NULL),('plain',NULL),
		('sub_a1','opA'),('sub_a2','sub_a1'),('sub_b1','plain')`); err != nil {
		t.Fatal(err)
	}
	mu := func(id, sid, at string, in, out, cr int64, turn string) {
		if _, err := db.Exec(`INSERT INTO model_usage(id,session_id,started_at,
			input_tokens,output_tokens,cache_read_input_tokens,turn_id)
			VALUES(?,?,?,?,?,?,?)`, id, sid, opMS(t, at), in, out, cr, turn); err != nil {
			t.Fatalf("插 %s: %v", id, err)
		}
	}
	mu("oa0", "opA", "2025-06-06 23:00", 100, 10, 50, "ta")       // T1 裁剪起点前 → 不计
	mu("oa1", "opA", "2025-06-07 09:00", 200, 20, 80, "tb")       // T1 内
	mu("oa2", "opA", "2025-06-09 21:00", 400, 40, 160, "tc")      // T2 内
	mu("ob0", "opB", "2025-06-08 01:30", 800, 80, 300, "td")      // T3 内
	mu("oc0", "opC", "2025-06-05 10:30", 1600, 160, 640, "te")    // T4 窗外 → 不计
	mu("pl0", "plain", "2025-06-08 12:00", 3200, 320, 1000, "tf") // 无窗口 → 不计闲时
	// 子代理行（均落 T1 窗 06-06 22:00~06-07 10:00 内：sub_a1 挂 opA；孙代理
	// sub_a2 挂 sub_a1 验证链式上溯；sub_b1 挂 plain 不归并闲时）。
	mu("sa1", "sub_a1", "2025-06-07 09:00", 1000, 100, 400, "tg")
	mu("sa2", "sub_a2", "2025-06-07 09:30", 2000, 200, 800, "th")
	mu("sb1", "sub_b1", "2025-06-08 12:30", 6400, 640, 2000, "ti")
	// 通道标识（2026-11-26 口径订正）：只有走闲时票（provider_id 含 offpeak）
	// 的行才算闲时消耗。oa3＝opA 在 T1 窗内但走普通套餐的请求（闲时任务运行
	// 中用户插话后的形态）——按时间窗会被误计，新口径不计；它仍计入窗口全量
	// 请求数，落在 non_off_peak.requests。
	if _, err := db.Exec(`UPDATE model_usage SET provider_id='account:bigmodel-offpeak-idle-plan'
		WHERE id IN ('oa1','oa2','ob0','sa1','sa2')`); err != nil {
		t.Fatal(err)
	}
	mu("oa3", "opA", "2025-06-07 09:45", 500, 50, 200, "tj")

	if !withTasks { // tasks-index 缺失变体：fail-open 两节省略的实弹用例
		return zcodeDB
	}
	tasksPath := filepath.Join(root, ".zcode", "v2", "tasks-index.sqlite")
	if err := os.MkdirAll(filepath.Dir(tasksPath), 0o755); err != nil {
		t.Fatal(err)
	}
	tdb, err := sql.Open("sqlite", tasksPath)
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Close()
	if _, err := tdb.Exec(`CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, ended_at INTEGER, updated_at INTEGER)`); err != nil {
		t.Fatal(err)
	}
	tk := func(id, sid, status, s, e string) {
		var ended any
		if e != "" {
			ended = opMS(t, e)
		}
		if _, err := tdb.Exec(`INSERT INTO off_peak_tasks(off_peak_task_id,
			session_id,status,started_at,ended_at,updated_at) VALUES(?,?,?,?,?,?)`,
			id, sid, status, opMS(t, s), ended, opMS(t, s)); err != nil {
			t.Fatalf("插 %s: %v", id, err)
		}
	}
	tk("T1", "opA", "completed", "2025-06-06 22:00", "2025-06-07 10:00")
	tk("T2", "opA", "failed", "2025-06-09 20:00", "")
	tk("T3", "opB", "completed", "2025-06-08 01:00", "2025-06-08 02:00")
	tk("T4", "opC", "completed", "2025-06-05 10:00", "2025-06-05 11:00")
	// T5 排队中未开始（ZCode 实库真实形态）：session_id 与 started_at 均
	// NULL。回归（2026-11-02 面板整块消失）：NULL 扫进 string 报错会把
	// off_peak/non_off_peak 两整节 fail-open 吞掉；必须跳过残缺行而非失败。
	if _, err := tdb.Exec(`INSERT INTO off_peak_tasks(off_peak_task_id,
		session_id,status,started_at,ended_at,updated_at) VALUES('T5',NULL,'queued',NULL,NULL,?)`,
		opMS(t, "2025-06-10 00:00")); err != nil {
		t.Fatalf("插 T5(NULL session_id): %v", err)
	}
	return zcodeDB
}

// checkOffNodes 断言 off_peak/non_off_peak 节逐字段（JSON 数字= float64）。
func checkOffNodes(t *testing.T, node map[string]any, want map[string]float64) {
	t.Helper()
	for k, v := range want {
		if node[k] != v {
			t.Errorf("节字段 %s=%v 期望 %v", k, node[k], v)
		}
	}
}

func TestAPIUsageOffPeak(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedUsage(t),
		WithZCodeDB(buildOffPeakFixture(t, true))).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/usage?days=4")
	if code != 200 {
		t.Fatalf("usage code=%d: %v", code, m)
	}
	op, _ := m["off_peak"].(map[string]any)
	non, _ := m["non_off_peak"].(map[string]any)
	if op == nil || non == nil {
		t.Fatalf("应含 off_peak/non_off_peak 两节: %v", m)
	}
	// 多窗口聚合（含子代理归并）：in=200+400+800+1000(sub_a1)+2000(sub_a2
	// 孙代理链式上溯到 opA)、out=20+40+80+100+200、cr=80+160+300+400+800、
	// requests=5、sessions=opA/opB 去重 2（子代理不重复计）、tasks=相交窗口
	// 3（T4 剔除、跨天 T1 计入）；sub_b1 挂 plain 无窗口不归并。
	checkOffNodes(t, op, map[string]float64{
		"in": 4400, "out": 440, "cache_read": 1740,
		"requests": 5, "sessions": 2, "tasks": 3})
	// 差集（seedUsage totals：in=4010+600、out=6020+350、cr=12000、sessions=3；
	// 窗口全量请求=oa1/ob0/pl0/oa2/sa1/sa2/sb1/oa3 共 8）——non.requests 按 db
	// 全量同源＝8−闲时 5＝3（含 oa3：窗内但走普通套餐，不计闲时），其余按快照
	// totals 差（fixture 真全量≠快照，差集可为任意值，断言固定口径）：
	checkOffNodes(t, non, map[string]float64{
		"in": 210, "out": 5930, "cache_read": 10260,
		"requests": 3, "sessions": 1})
	if _, has := non["tasks"]; has {
		t.Errorf("non_off_peak 不应含 tasks 键: %v", non)
	}
}

func TestAPIUsageOffPeakFailOpen(t *testing.T) {
	t.Parallel()
	// zcodeDB 未配置：两节整节省略（显式空串覆写 New 的 home 兜底，测试
	// 零真实环境——不注 fixture 时 New 会解析真实 ~/.zcode db）。
	ts := httptest.NewServer(newTestAPI(t, seedUsage(t), WithZCodeDB("")).Handler())
	defer ts.Close()
	code, m := getJSON(t, ts.URL+"/api/usage?days=4")
	if code != 200 {
		t.Fatalf("code=%d", code)
	}
	if _, has := m["off_peak"]; has {
		t.Errorf("zcodeDB 空不应有 off_peak 节: %v", m["off_peak"])
	}
	if _, has := m["non_off_peak"]; has {
		t.Errorf("zcodeDB 空不应有 non_off_peak 节: %v", m["non_off_peak"])
	}

	// zcodeDB 配置但 tasks-index 文件缺失：同路省略（fail-open）。
	ts2 := httptest.NewServer(newTestAPI(t, seedUsage(t),
		WithZCodeDB(buildOffPeakFixture(t, false))).Handler())
	defer ts2.Close()
	code, m = getJSON(t, ts2.URL+"/api/usage?days=4")
	if code != 200 {
		t.Fatalf("code=%d: %v", code, m)
	}
	if _, has := m["off_peak"]; has {
		t.Errorf("tasks-index 缺失不应有 off_peak 节: %v", m["off_peak"])
	}
	if _, has := m["non_off_peak"]; has {
		t.Errorf("tasks-index 缺失不应有 non_off_peak 节: %v", m["non_off_peak"])
	}
}

func TestAPIUsageOffPeakZeroWindows(t *testing.T) {
	t.Parallel()
	// tasks-index 在但零行：off_peak 全零空态（非省略），non_off_peak=totals
	// 原样（requests 差集仍查窗口全量=4，保持同源一致）。
	root := t.TempDir()
	zcodeDB := filepath.Join(root, ".zcode", "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(zcodeDB), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", zcodeDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, session_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, turn_id TEXT)`); err != nil {
		t.Fatalf("建表: %v", err)
	}
	// model_usage 灌一行窗内数据（零窗口时它应整体落在 non_off_peak 差集）。
	if _, err := db.Exec(`INSERT INTO model_usage VALUES('x','sx',?,100,10,50,'tx')`,
		opMS(t, "2025-06-08 10:00")); err != nil {
		t.Fatal(err)
	}
	// tasks-index 单独建库（派生路径），表在行零。
	tasksPath := filepath.Join(root, ".zcode", "v2", "tasks-index.sqlite")
	if err := os.MkdirAll(filepath.Dir(tasksPath), 0o755); err != nil {
		t.Fatal(err)
	}
	tdb, err := sql.Open("sqlite", tasksPath)
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Close()
	if _, err := tdb.Exec(`CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, ended_at INTEGER, updated_at INTEGER)`); err != nil {
		t.Fatalf("建 tasks-index: %v", err)
	}
	ts := httptest.NewServer(newTestAPI(t, seedUsage(t),
		WithZCodeDB(filepath.Join(root, ".zcode", "cli", "db", "db.sqlite"))).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/usage?days=4")
	if code != 200 {
		t.Fatalf("code=%d: %v", code, m)
	}
	op, _ := m["off_peak"].(map[string]any)
	non, _ := m["non_off_peak"].(map[string]any)
	if op == nil || non == nil {
		t.Fatalf("tasks-index 在（零行）应有两节（全零空态）: %v", m)
	}
	checkOffNodes(t, op, map[string]float64{
		"in": 0, "out": 0, "cache_read": 0, "requests": 0, "sessions": 0, "tasks": 0})
	checkOffNodes(t, non, map[string]float64{
		"in": 4610, "out": 6370, "cache_read": 12000,
		"requests": 1, "sessions": 3})
}
