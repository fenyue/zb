package httpapi

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/analyze"
	"zb/internal/store"
)

// ZCode fixture（假根 t.TempDir，零真实环境）：基准日（fxD9=昨天）单日
// 四会话——
//   - sess_main_big：3 行 input=90 万（水位超纪律且近硬限，相邻同量级非
//     幻影）+1 行普通请求（requests=4）；
//   - sess_main_ph：10K/1M/20K 序列，1M 行为 pure 幻影（列表 peak 剔除、
//     详情 overflow 标注 phantom）；
//   - sess_subagent_agent_s1：单请求 250K（<300K，子代理口径）；
//   - sess_main_err：无 usage 行，tool_usage 主源 + part 补充各 1 错误。
//
// fxD9 动态取昨天（v9：固定日期出 7 天窗后 stats session 断言空转）。
func fxDay(daysAgo int) time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, n.Location()).AddDate(0, 0, -daysAgo)
}

var (
	fxD9          = fxDay(1)
	fxSBig        = "sess_main_big"
	fxSPh         = "sess_main_ph"
	fxSSub        = "sess_subagent_agent_s1"
	fxSErr        = "sess_main_err"
	fxErrPartData = `{"type":"tool","callID":"call_supp_1","tool":"Read",` +
		`"state":{"status":"error","error":"File has not been read yet. (F:/x.go)",` +
		`"input":{"file_path":"F:/x.go"}}}`
)

// buildZCodeFixture 在假根建 mini ZCode db.sqlite（五表齐备满足
// verifySchema fail-closed；列对齐 scout 实测 schema）。
func buildZCodeFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	exec(`CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	mu := func(id, sid, model string, ts time.Time, in, out, cr, cw, rn int64, turn string) {
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, 1, sid, model, ts.UnixMilli(), in, out, cr, cw, rn, turn, "completed", nil, nil)
	}
	at := func(h, m int) time.Time { return fxD9.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	// 大上下文：3×900K（over300k=3 / over900k=3）+ 1×50K。
	for i := 0; i < 3; i++ {
		mu(fmt.Sprintf("bg%d", i), fxSBig, "GLM-5.3", at(16, i),
			900000, 500, 899000, 1000, 2000, fmt.Sprintf("g%d", i))
	}
	mu("bg3", fxSBig, "GLM-5.3", at(16, 3), 50000, 100, 49000, 200, 0, "g3")
	// 幻影：10K / 1M(pure) / 20K——1M > 2.2×两紧邻且 non_cache=1K≤2K。
	mu("ph0", fxSPh, "GLM-5.3", at(10, 0), 10000, 100, 5000, 0, 0, "p0")
	mu("ph1", fxSPh, "GLM-5.3", at(10, 1), 1000000, 500, 999000, 0, 0, "p1")
	mu("ph2", fxSPh, "GLM-5.3", at(10, 2), 20000, 200, 8000, 0, 0, "p2")
	// 子代理：250K < 300K（v2 请求级口径无超限）。
	mu("su0", fxSSub, "GLM-5.3-Flash", at(12, 0), 250000, 20000, 100000, 5000, 7000, "s0")
	addSess := func(id, title, dir string) {
		must(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			id, title, "C:/w", dir, fxD9.UnixMilli())
	}
	addSess(fxSBig, "大上下文会话", "F:/code/proj")
	addSess(fxSPh, "幻影会话", "F:/code/proj")
	addSess(fxSSub, "子代理甲", "F:/other/proj")
	addSess(fxSErr, "错误双源会话", "F:/code/proj")
	// 错误双源：tool_usage 主源（String: 截断归一）+ part 补充（带 target）。
	must(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
		VALUES(?,?,?,?,?,?,?)`,
		"tu1", fxSErr, "call_dup_1", "Edit", "error", at(17, 0).UnixMilli(),
		`String to replace not found in file. String: "abc different each time"`)
	// tu1 后 2 分钟同工具 completed → tu1 healed=true（300s 自愈窗口内）。
	must(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
		VALUES(?,?,?,?,?,?,?)`,
		"tu1c", fxSErr, "call_dup_1_retry", "Edit", "completed", at(17, 2).UnixMilli(), nil)
	must(`INSERT INTO part(id,message_id,session_id,time_created,data,sequence) VALUES(?,?,?,?,?,?)`,
		"ps", "m_ps", fxSErr, at(17, 1).UnixMilli(), fxErrPartData, 1)
	return path
}

// newZCodeAPIServer 起带 ZCode fixture 的测试服务（store 用 entry 种子即可
// ——直查端点不读 zkb 运行数据）。
func newZCodeAPIServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(buildZCodeFixture(t))).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// anomalyCount 从 anomalies 数组取指定 type 的 count（无则 0）。
func anomalyCount(arr []any, typ string) float64 {
	for _, v := range arr {
		if m, ok := v.(map[string]any); ok && m["type"] == typ {
			return m["count"].(float64)
		}
	}
	return 0
}

func TestSessionsDay(t *testing.T) {
	t.Parallel()
	ts := newZCodeAPIServer(t)

	code, m := getJSON(t, ts.URL+"/api/sessions?date="+fxD9.Format("2006-01-02"))
	if code != 200 {
		t.Fatalf("sessions code=%d: %v", code, m)
	}
	if m["date"] != fxD9.Format("2006-01-02") {
		t.Errorf("date 回显异常: %v", m["date"])
	}
	sessions, _ := m["sessions"].([]any)
	if len(sessions) != 4 {
		t.Fatalf("sessions 应 4 个会话，实得 %d: %v", len(sessions), m)
	}
	// tokens 降序：big(2751600) > sub(270000) > ph(30800) > err(0)。
	wantOrder := []string{fxSBig, fxSSub, fxSPh, fxSErr}
	for i, want := range wantOrder {
		s, _ := sessions[i].(map[string]any)
		if s["session_id"] != want {
			t.Fatalf("sessions[%d] 应 %s（tokens 降序），实得 %v", i, want, s["session_id"])
		}
	}
	big, _ := sessions[0].(map[string]any)
	if big["title"] != "大上下文会话" || big["agent_kind"] != "main" || big["model"] != "GLM-5.3" {
		t.Errorf("big 会话元数据异常: %v", big)
	}
	if big["directory"] != "F:/code/proj" {
		t.Errorf("big.directory=%v 期望 F:/code/proj", big["directory"])
	}
	tk, _ := big["tokens"].(map[string]any)
	for k, v := range map[string]float64{
		"in": 2750000, "out": 1600, "cache_read": 2746000,
		"cache_write": 3200, "reasoning": 6000, "peak": 900000, "non_cache": 4000,
	} {
		if tk[k] != v {
			t.Errorf("big.tokens.%s=%v 期望 %v", k, tk[k], v)
		}
	}
	if big["requests"] != float64(4) {
		t.Errorf("big.requests=%v 期望 4", big["requests"])
	}
	anoms, _ := big["anomalies"].([]any)
	if anomalyCount(anoms, "ctx_over_discipline") != 3 ||
		anomalyCount(anoms, "ctx_near_hardlimit") != 3 {
		t.Errorf("big anomalies 水位计数异常: %v", anoms)
	}
	// 幻影会话：峰值剔幻影（=20K）、无水位异常。
	ph, _ := sessions[2].(map[string]any)
	ptk, _ := ph["tokens"].(map[string]any)
	if ptk["peak"] != float64(20000) || ptk["in"] != float64(30000) {
		t.Errorf("ph tokens 应剔幻影（peak=20K in=30K）: %v", ptk)
	}
	if anoms, _ := ph["anomalies"].([]any); len(anoms) != 0 {
		t.Errorf("ph 应无水位异常（幻影剔除后 over300k=0）: %v", anoms)
	}
	// 子代理 agent_kind。
	sub, _ := sessions[1].(map[string]any)
	if sub["agent_kind"] != "subagent" || sub["model"] != "GLM-5.3-Flash" {
		t.Errorf("sub 会话元数据异常: %v", sub)
	}
	// 错误会话：零 token + tool_errors（tool_usage 主源计数=1；part 补充源
	// 仅详情端点计入——列表性能取舍，见 DaySessions 注释）。
	errSess, _ := sessions[3].(map[string]any)
	eAnoms, _ := errSess["anomalies"].([]any)
	if anomalyCount(eAnoms, "tool_errors") != 1 {
		t.Errorf("err 会话 tool_errors 应 1（主源口径）: %v", eAnoms)
	}

	// 空日：200 + 空数组（空态是正常态）。
	code, m = getJSON(t, ts.URL+"/api/sessions?date=2026-09-10")
	if code != 200 {
		t.Fatalf("空日 code=%d: %v", code, m)
	}
	if sessions, _ := m["sessions"].([]any); len(sessions) != 0 {
		t.Errorf("空日应 [] 非 null/非空: %v", m["sessions"])
	}
	// 非法日期 400。
	for _, d := range []string{"20260909", "2026-13-01", "abc"} {
		code, _ = getJSON(t, ts.URL+"/api/sessions?date="+d)
		if code != http.StatusBadRequest {
			t.Errorf("date=%s 应 400，实得 %d", d, code)
		}
	}
}

func TestSessionAnomalies(t *testing.T) {
	t.Parallel()
	ts := newZCodeAPIServer(t)

	// 大上下文会话：token 水位卡 + overflow 倒序 + 无错误。
	code, m := getJSON(t, ts.URL+"/api/sessions/"+fxSBig+"/anomalies")
	if code != 200 {
		t.Fatalf("anomalies code=%d: %v", code, m)
	}
	if m["title"] != "大上下文会话" || m["agent_kind"] != "main" || m["model"] != "GLM-5.3" {
		t.Errorf("big 元数据异常: %v", m)
	}
	tk, _ := m["token"].(map[string]any)
	for k, v := range map[string]float64{
		"peak_input": 900000, "over_300k_requests": 3, "over_900k_requests": 3,
		"non_cache_total": 4000, "sum_in": 2750000, "sum_out": 1600,
		"sum_cache_read": 2746000, "sum_cache_write": 3200, "sum_reasoning": 6000,
		"requests": 4, "turns": 4,
	} {
		if tk[k] != v {
			t.Errorf("big.token.%s=%v 期望 %v", k, tk[k], v)
		}
	}
	if tk["peak_time"] != fxD9.Format("2006-01-02")+" 16:00:00" {
		t.Errorf("peak_time 异常: %v", tk["peak_time"])
	}
	overflow, _ := m["overflow_requests"].([]any)
	if len(overflow) != 3 {
		t.Fatalf("overflow 应 3 行，实得 %d: %v", len(overflow), m)
	}
	o0, _ := overflow[0].(map[string]any)
	if o0["time"] != "16:02:00" || o0["input"] != float64(900000) ||
		o0["cache_read"] != float64(899000) || o0["non_cache"] != float64(1000) ||
		o0["agent"] != "main" || o0["phantom"] == true {
		t.Errorf("overflow[0] 应为最新 900K 行且非幻影: %v", o0)
	}
	if errs, _ := m["errors"].([]any); len(errs) != 0 {
		t.Errorf("big 无错误: %v", errs)
	}

	// 幻影会话：peak 剔幻影 + overflow 单行 phantom:true 标注。
	code, m = getJSON(t, ts.URL+"/api/sessions/"+fxSPh+"/anomalies")
	if code != 200 {
		t.Fatalf("ph anomalies code=%d: %v", code, m)
	}
	tk, _ = m["token"].(map[string]any)
	if tk["peak_input"] != float64(20000) || tk["over_300k_requests"] != float64(0) ||
		tk["sum_in"] != float64(30000) {
		t.Errorf("ph token 卡应剔幻影: %v", tk)
	}
	overflow, _ = m["overflow_requests"].([]any)
	if len(overflow) != 1 {
		t.Fatalf("ph overflow 应 1 行（幻影行也列出）: %v", m)
	}
	o0, _ = overflow[0].(map[string]any)
	if o0["input"] != float64(1000000) || o0["phantom"] != true {
		t.Errorf("ph overflow 幻影行应标 phantom:true: %v", o0)
	}

	// 错误会话：双源明细（tool_usage 归一 + part 补充带 target）+ 分类计数。
	code, m = getJSON(t, ts.URL+"/api/sessions/"+fxSErr+"/anomalies")
	if code != 200 {
		t.Fatalf("err anomalies code=%d: %v", code, m)
	}
	errs, _ := m["errors"].([]any)
	if len(errs) != 2 {
		t.Fatalf("err 应双源 2 条，实得 %d: %v", len(errs), m)
	}
	e0, _ := errs[0].(map[string]any) // tool_usage（17:00 早于 part 17:01）
	if e0["tool"] != "Edit" || e0["category"] != "old-string-not-found" ||
		e0["message"] != "String to replace not found in file." ||
		e0["status"] != "error" || e0["time"] != "17:00:00" {
		t.Errorf("errors[0]（tool_usage 主源，String: 截断归一）异常: %v", e0)
	}
	// tu1 后 2 分钟同工具 completed → 已自愈；lesson_hint 由独立测试覆盖
	// （seedStore 种子 date_norm 为空串，此处恒无注入）。
	if e0["healed"] != true {
		t.Errorf("errors[0].healed 应 true（300s 窗口内 completed）: %v", e0)
	}
	e1, _ := errs[1].(map[string]any)
	if e1["tool"] != "Read" || e1["category"] != "not-read-yet" ||
		e1["target"] != "F:/x.go" || e1["time"] != "17:01:00" {
		t.Errorf("errors[1]（part 补充源，target 提取）异常: %v", e1)
	}
	if e1["healed"] != false {
		t.Errorf("errors[1].healed 应 false（part 补充源无结构化对照）: %v", e1)
	}
	summary, _ := m["error_summary"].([]any)
	if len(summary) != 2 {
		t.Fatalf("error_summary 应 2 类: %v", summary)
	}
	s0, _ := summary[0].(map[string]any)
	if s0["category"] != "not-read-yet" || s0["count"] != float64(1) {
		t.Errorf("error_summary[0] 异常（count 并列按类名升序）: %v", s0)
	}
	tk, _ = m["token"].(map[string]any)
	if tk["requests"] != float64(0) || tk["sum_in"] != float64(0) {
		t.Errorf("err 会话零 usage: %v", tk)
	}

	// 不存在的会话 → 404。
	code, m = getJSON(t, ts.URL+"/api/sessions/sess_none/anomalies")
	if code != http.StatusNotFound {
		t.Errorf("不存在会话应 404，实得 %d: %v", code, m)
	}
}

func TestOpsSummary(t *testing.T) {
	t.Parallel()
	// 方案 A（2026-09-21）：total 读 usage_snapshot 快照聚合（与
	// /api/usage?days=all 同源）。不带 WithZCodeDB——覆盖「ZCode db 未
	// 配置也返回 200」的新行为（此前直读未配置即 500）。
	ts := httptest.NewServer(newTestAPI(t, seedUsage(t)).Handler())
	t.Cleanup(ts.Close)

	code, m := getJSON(t, ts.URL+"/api/ops/summary")
	if code != 200 {
		t.Fatalf("ops/summary code=%d: %v", code, m)
	}
	total, _ := m["total"].(map[string]any)
	// seedUsage 快照五行全量聚合（真实口径：幻影行 token 已剔除，只数
	// token 列）：in=1000+3000+500+100+10，out=2000+4000+300+50+20，
	// cache_read=5000+7000，cache_write=700+1100+200+30，reasoning=90+10+5+40。
	for k, v := range map[string]float64{
		"in": 4610, "out": 6370, "cache_read": 12000,
		"cache_write": 2030, "reasoning": 145,
	} {
		if total[k] != v {
			t.Errorf("total.%s=%v 期望 %v", k, total[k], v)
		}
	}
	// ops 本任务零值占位（T4 接 headless 整理链）。
	ops, _ := m["ops"].(map[string]any)
	if ops["last"] == nil || ops["cumulative"] == nil {
		t.Errorf("ops 应含 last/cumulative 零值结构: %v", ops)
	}
	if cum, _ := ops["cumulative"].(map[string]any); cum["runs"] != float64(0) {
		t.Errorf("ops.cumulative.runs 应 0: %v", cum)
	}
}

func TestKnowledgeBrowse(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	// q 空=浏览模式（契约 v2）：标题序 + limit 生效。
	code, m := getJSON(t, ts.URL+"/api/knowledge")
	if code != 200 {
		t.Fatalf("knowledge 浏览 code=%d: %v", code, m)
	}
	results, _ := m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("knowledge 浏览应 1 条，实得 %d: %v", len(results), m)
	}
	k0, _ := results[0].(map[string]any)
	if k0["title"] != "示例条目二" {
		t.Errorf("knowledge 浏览首条异常: %v", k0)
	}
	if _, present := k0["body"]; present {
		t.Errorf("浏览缺省不带 body: %v", k0)
	}
	code, _ = getJSON(t, ts.URL+"/api/knowledge?limit=abc")
	if code != http.StatusBadRequest {
		t.Errorf("limit=abc 应 400，实得 %d", code)
	}
}

// TestDaySessionsParity 校验 DaySessions 与 analyze.Run 的口径一致性
// （同一 fixture 跑 analyze 落库后 session_cache tokens 与直读列表吻合）。
func TestDaySessionsParity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	zdb := buildZCodeFixture(t)
	// analyze.Run 用独立 fixture 副本（buildZCodeFixture 每次新建）。
	if _, err := analyze.Run(analyze.Options{
		Since: fxD9, Until: fxD9.AddDate(0, 0, 1),
		ZCodeDB: zdb, DataDir: dir,
	}); err != nil {
		t.Fatalf("analyze.Run: %v", err)
	}
	list, err := analyze.DaySessions(zdb, fxD9.Format("2006-01-02"))
	if err != nil {
		t.Fatalf("DaySessions: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("DaySessions 应 4 会话，实得 %d", len(list))
	}
	// big 会话直读列表 tokens=in+out=2751600，与 analyze 真实口径一致。
	var big *analyze.DaySession
	for i := range list {
		if list[i].SessionID == fxSBig {
			big = &list[i]
		}
	}
	if big == nil || big.In+big.Out != 2751600 {
		t.Errorf("big 直读口径与 analyze 不一致: %+v", big)
	}
	if !strings.HasPrefix(big.Title, "大上下文") {
		t.Errorf("big title 异常: %+v", big)
	}
	if big.Directory != "F:/code/proj" {
		t.Errorf("big.Directory=%q 期望 F:/code/proj", big.Directory)
	}
}

// TestLessonHintInjection：详情错误行注入会话级教训提示——最早错误日
// （fixture=fxD9，动态昨天）前 3 天窗口内的 active lesson 计数；窗口外与
// retired 不计；两行错误同值。种子日期相对 fxD9 构造（随 fixture 走）。
func TestLessonHintInjection(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	seed := []store.Payload{
		{Kind: store.KindLesson, Shard: "general", Ref: "900", Title: "窗口内教训",
			DateNorm: fxD9.AddDate(0, 0, -1).Format("2006-01-02"), Body: "900 | d-1 | a | r | f"},
		{Kind: store.KindLesson, Shard: "general", Ref: "901", Title: "窗口内教训2",
			DateNorm: fxD9.Format("2006-01-02"), Body: "901 | d0 | a | r | f"},
		{Kind: store.KindLesson, Shard: "general", Ref: "902", Title: "窗口外教训",
			DateNorm: fxD9.AddDate(0, 0, -40).Format("2006-01-02"), Body: "902 | d-40 | a | r | f"},
	}
	for i, p := range seed {
		if _, _, err := s.PutEntry(p); err != nil {
			t.Fatalf("灌入 lesson %d: %v", i, err)
		}
	}
	ts := httptest.NewServer(newTestAPI(t, s, WithZCodeDB(buildZCodeFixture(t))).Handler())
	t.Cleanup(ts.Close)

	code, m := getJSON(t, ts.URL+"/api/sessions/"+fxSErr+"/anomalies")
	if code != 200 {
		t.Fatalf("code=%d: %v", code, m)
	}
	errs, _ := m["errors"].([]any)
	if len(errs) != 2 {
		t.Fatalf("errors 应 2 行，实得 %d", len(errs))
	}
	for i, e := range errs {
		em, _ := e.(map[string]any)
		if em["lesson_hint"] != "近3天新增 2 条相关教训" {
			t.Errorf("errors[%d].lesson_hint=%v 期望「近3天新增 2 条相关教训」: %v", i, em["lesson_hint"], em)
		}
	}
}

// TestErrorsSummary：全库主源错误聚合——count 降序、并列类名升序、
// last_seen 取该类最近一次错误时间；无错误日空态在 TestSessionsDay 已覆盖
// 形态，此处断言非空聚合顺序。
func TestErrorsSummary(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	exec(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER, input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
	addErr := func(id string, ts int64, msg string) {
		if _, err := db.Exec(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
			VALUES(?,?,?,?,?,?,?)`, id, "s_"+id, "call_"+id, "Edit", "error", ts, msg); err != nil {
			t.Fatalf("插入 %s: %v", id, err)
		}
	}
	addErr("q1", 100, "rate_limited by provider")
	addErr("q2", 200, "code: 1310")
	addErr("n1", 300, "File has not been read yet. (F:/x.go)")
	addErr("o1", 50, `String to replace not found in file. String: "x"`)
	// completed 行不进聚合（主源只收 status='error'）。
	if _, err := db.Exec(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
		VALUES(?,?,?,?,?,?,?)`, "ok1", "s_q1", "call_ok1", "Edit", "completed", 400, nil); err != nil {
		t.Fatal(err)
	}
	// T2 取消类剔除：两类取消行不进聚合——categories 仍 3 类且计数不变
	// 即剔除对照（若泄漏，两者均落入 other 成第 4 类）。
	cancel := func(id string, ts int64, errType string) {
		if _, err := db.Exec(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?)`, id, "s_"+id, "call_"+id, "Edit", "error", ts, errType,
			errType+" fixture msg"); err != nil {
			t.Fatalf("插入 %s: %v", id, err)
		}
	}
	cancel("cx1", 150, "tool_cancelled")
	cancel("cx2", 250, "stream_recovery_interrupted_tool")
	// model_usage 一行：LibraryStats 的 SUM 空表回 NULL 无法 Scan int64
	// （真实库恒有 usage 行，此处补最小行只为查询可跑）。
	if _, err := db.Exec(`INSERT INTO model_usage(id,session_id,started_at,input_tokens)
		VALUES(?,?,?,?)`, "mu1", "s_q1", 500, 1000); err != nil {
		t.Fatal(err)
	}
	db.Close()

	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(path)).Handler())
	t.Cleanup(ts.Close)
	code, m := getJSON(t, ts.URL+"/api/errors/summary")
	if code != 200 {
		t.Fatalf("code=%d: %v", code, m)
	}
	cats, _ := m["categories"].([]any)
	if len(cats) != 3 {
		t.Fatalf("categories 应 3 类，实得 %d: %v", len(cats), m)
	}
	want := []struct {
		cat  string
		n    float64
		last float64
	}{
		{"quota-limit", 2, 200},         // count 最高居首，last=最近一次
		{"not-read-yet", 1, 300},        // count 并列按类名升序
		{"old-string-not-found", 1, 50}, // String: 归一后同类
	}
	for i, w := range want {
		c, _ := cats[i].(map[string]any)
		if c["category"] != w.cat || c["count"] != w.n || c["last_seen"] != w.last {
			t.Errorf("categories[%d]=%v 期望 {%s %v %v}", i, c, w.cat, w.n, w.last)
		}
	}
	// LibraryStats（/api/ops/stats scope=all 的 errors 卡）同一谓词剔除：
	// 4 条非取消 error 行恒计 4，2 条取消行不增计。
	ls, err := analyze.LibraryStats(path)
	if err != nil {
		t.Fatal(err)
	}
	if ls.Errors != 4 {
		t.Fatalf("LibraryStats.Errors = %d, want 4（取消行已剔除）", ls.Errors)
	}
}
