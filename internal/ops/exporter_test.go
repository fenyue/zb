// exporter_test.go：ops-export 形状断言（fixture db 假根，零真实环境）。
package ops

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// fxE 是 fixture 基准时刻（2026-09-10 09:00，本地时区）。
var fxE = time.Date(2026, 9, 10, 9, 0, 0, 0, time.Local)

// buildFixtureDB 建带 directory 列的 mini ZCode db（五表齐备过
// verifySchema；ops 需要 session.directory 做 workdir 聚合）。
func buildFixtureDB(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "db.sqlite")
	db, err := sql.Open("sqlite", path)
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
	mu := func(id, sid, model string, ts time.Time, in, out, cr int64, turn string) {
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, 1, sid, model, ts.UnixMilli(), in, out, cr, 0, 0, turn, "completed", nil, nil)
	}
	at := func(h, m int) time.Time { return fxE.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	// 主会话 a（workdir）：2 请求，input 100K/200K（缓存命中 95K/190K）。
	mu("a1", "sess_a", "GLM-5.3", at(0, 0), 100000, 1000, 95000, "t1")
	mu("a2", "sess_a", "GLM-5.3", at(0, 5), 200000, 2000, 190000, "t2")
	// 子代理 b（同 workdir）：1 请求 50K。
	mu("b1", "sess_subagent_agent_b", "GLM-5.3-Flash", at(0, 8), 50000, 500, 10000, "u1")
	// 窗口外会话 c（昨日，必须被排除）。
	mu("c1", "sess_c", "GLM-5.3", at(-25, 0), 999999, 999, 0, "t9")
	// 带错误的会话 d：tool_usage 主源 1 条。
	mu("d1", "sess_d", "GLM-5.3", at(1, 0), 10000, 100, 5000, "e1")
	must(`INSERT INTO tool_usage(id,session_id,tool_call_id,tool_name,status,started_at,error_message)
		VALUES(?,?,?,?,?,?,?)`,
		"tu1", "sess_d", "call1", "Edit", "error", at(1, 1).UnixMilli(),
		`File has not been read yet`)
	addSess := func(id, title, dir string, ts time.Time) {
		must(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			id, title, "C:/w", dir, ts.UnixMilli())
	}
	addSess("sess_a", "整理输入会话", `F:\ops\workdir`, at(0, 0))
	addSess("sess_subagent_agent_b", "子代理", `F:\ops\workdir`, at(0, 7))
	addSess("sess_c", "窗口外", "C:/other", at(-25, 0))
	addSess("sess_d", "错误会话", "C:/d", at(1, 0))
	return path
}

// decodeExport 读回导出 JSON（形状断言用松散 map）。
func decodeExport(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("导出非法 JSON: %v", err)
	}
	return doc
}

func TestRunExportShape(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	out := filepath.Join(root, "input.json")
	since, until := fxE, fxE.Add(3*time.Hour)
	if err := RunExport(dbPath, "", TaskIntegrate, since, until, out, TunePaths{}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	win := doc["window"].(map[string]any)
	if win["since"] == "" || win["until"] == "" {
		t.Fatalf("window 缺 since/until: %+v", win)
	}
	sessions := doc["sessions"].([]any)
	if len(sessions) != 3 { // a/b/d（c 在窗口外）
		t.Fatalf("应有 3 个会话，得 %d", len(sessions))
	}
	// 排序：真实口径 tokens 降序（a 303K > b 50.5K > d 10.1K）。
	first := sessions[0].(map[string]any)
	if first["id"] != "sess_a" {
		t.Fatalf("首行应为 tokens 最大的 sess_a: %v", first["id"])
	}
	if first["title"] != "整理输入会话" || first["agent_kind"] != "main" ||
		first["model"] != "GLM-5.3" || first["directory"] != `F:\ops\workdir` {
		t.Fatalf("会话元数据不符: %+v", first)
	}
	tok := first["tokens"].(map[string]any)
	if int64(tok["in"].(float64)) != 300000 || int64(tok["out"].(float64)) != 3000 ||
		int64(tok["cache_read"].(float64)) != 285000 || int64(tok["peak"].(float64)) != 200000 {
		t.Fatalf("tokens 分项不符: %+v", tok)
	}
	if int64(tok["non_cache"].(float64)) != 15000 { // (100K-95K)+(200K-190K)
		t.Fatalf("non_cache 应为 15000: %v", tok["non_cache"])
	}
	if first["requests"].(float64) != 2 || first["turns"].(float64) != 2 {
		t.Fatalf("requests/turns 不符: %v/%v", first["requests"], first["turns"])
	}
	// 子代理归类。
	second := sessions[1].(map[string]any)
	if second["agent_kind"] != "subagent" {
		t.Fatalf("子代理会话归类不符: %v", second["agent_kind"])
	}
	// 错误明细（十类分类+tool）。
	third := sessions[2].(map[string]any)
	errs := third["errors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("sess_d 应带 1 条错误，得 %d", len(errs))
	}
	e := errs[0].(map[string]any)
	if e["tool"] != "Edit" || e["category"] != "not-read-yet" {
		t.Fatalf("错误分类不符: %+v", e)
	}
	// days 聚合（同口径：a+b+d 的真实 in/out）。
	days := doc["days"].([]any)
	if len(days) != 1 {
		t.Fatalf("应聚合为 1 天，得 %d", len(days))
	}
	day := days[0].(map[string]any)
	if day["date"] != "2026-09-10" || day["sessions"].(float64) != 3 ||
		int64(day["in"].(float64)) != 360000 || int64(day["out"].(float64)) != 3600 {
		t.Fatalf("days 聚合不符: %+v", day)
	}
}

func TestRunExportEmptyWindow(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	out := filepath.Join(root, "input.json")
	// 远未来窗口：空数据同样产出合法文档（sessions/days 空数组非 null）。
	if err := RunExport(dbPath, "", TaskIntegrate, fxE.Add(100*time.Hour), fxE.Add(101*time.Hour), out, TunePaths{}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	if len(doc["sessions"].([]any)) != 0 || len(doc["days"].([]any)) != 0 {
		t.Fatalf("空窗口应产出空数组: %+v", doc)
	}
}

func TestRunExportBadWindow(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	err := RunExport(dbPath, "", TaskIntegrate, fxE, fxE, filepath.Join(root, "x.json"), TunePaths{})
	if err == nil {
		t.Fatal("since==until 应报错")
	}
}

// buildIndexDB（P5）建带两天两模型快照+单日日报的 zkb-index.db fixture，
// 返回库文件路径（collectStats 只读源）。
func buildIndexDB(t *testing.T, dir string) string {
	t.Helper()
	dbDir := filepath.Join(dir, "zkbdata")
	s, err := store.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertUsageSnapshots([]store.UsageRow{
		{Date: "2026-09-08", SessionID: "s1", AgentKind: "main", Model: "glm", TokIn: 1000, TokOut: 100, CacheRead: 600},
		{Date: "2026-09-08", SessionID: "s2", AgentKind: "subagent", Model: "glm", TokIn: 500, TokOut: 50},
		{Date: "2026-09-09", SessionID: "s1", AgentKind: "main", Model: "glm", TokIn: 2000, TokOut: 200},
		{Date: "2026-09-09", SessionID: "s3", AgentKind: "main", Model: "claude", TokIn: 800, TokOut: 80},
	}); err != nil {
		t.Fatalf("灌 usage_snapshot: %v", err)
	}
	if err := s.UpsertDailyReport("2026-09-09", `{"tool_errors_total":3}`); err != nil {
		t.Fatalf("灌 daily_report: %v", err)
	}
	return filepath.Join(dbDir, "zkb-index.db")
}

// TestRunExportStatistics（P5）：statistics 节聚合数值——totals（含
// zcodeDB 请求数）、by_model（in 降序+share）、by_day（errors 日报回填）、
// window_days、top_errors（十类聚合）。
func TestRunExportStatistics(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root) // model_usage 5 行 + 1 条 tool 错误
	indexDB := buildIndexDB(t, root)
	out := filepath.Join(root, "input.json")
	if err := RunExport(dbPath, indexDB, TaskIntegrate, fxE, fxE.Add(3*time.Hour), out, TunePaths{}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	st, ok := doc["statistics"].(map[string]any)
	if !ok {
		t.Fatalf("缺 statistics 节: %v", doc)
	}
	if st["generated_at"] == "" {
		t.Errorf("generated_at 缺失: %v", st)
	}
	if st["window_days"] != float64(2) {
		t.Errorf("window_days=%v want 2", st["window_days"])
	}
	tot := st["totals"].(map[string]any)
	// requests=ZCode db model_usage 全量 5 行（a1/a2/b1/c1/d1）。
	for k, v := range map[string]float64{
		"requests": 5, "in": 4300, "out": 430, "cache_read": 600, "sessions": 3,
	} {
		if tot[k] != v {
			t.Errorf("totals.%s=%v want %v", k, tot[k], v)
		}
	}
	byModel := st["by_model"].([]any)
	if len(byModel) != 2 {
		t.Fatalf("by_model 行数=%d want 2: %v", len(byModel), byModel)
	}
	m0 := byModel[0].(map[string]any) // glm in=3500 降序在前
	m1 := byModel[1].(map[string]any)
	if m0["model"] != "glm" || m0["in"] != float64(3500) || m0["out"] != float64(350) ||
		m0["sessions"] != float64(2) || math.Abs(m0["share"].(float64)-3500.0/4300.0) > 1e-9 {
		t.Errorf("by_model[0] 异常: %v", m0)
	}
	if m1["model"] != "claude" || m1["in"] != float64(800) || m1["sessions"] != float64(1) ||
		math.Abs(m1["share"].(float64)-800.0/4300.0) > 1e-9 {
		t.Errorf("by_model[1] 异常: %v", m1)
	}
	byDay := st["by_day"].([]any)
	if len(byDay) != 2 {
		t.Fatalf("by_day 行数=%d want 2: %v", len(byDay), byDay)
	}
	d0 := byDay[0].(map[string]any)
	d1 := byDay[1].(map[string]any)
	if d0["date"] != "2026-09-08" || d0["in"] != float64(1500) || d0["out"] != float64(150) ||
		d0["errors"] != float64(0) { // 无日报=0
		t.Errorf("by_day[0] 异常: %v", d0)
	}
	if d1["date"] != "2026-09-09" || d1["in"] != float64(2800) || d1["out"] != float64(280) ||
		d1["errors"] != float64(3) { // 日报 tool_errors_total 回填
		t.Errorf("by_day[1] 异常: %v", d1)
	}
	topErrs := st["top_errors"].([]any)
	if len(topErrs) != 1 {
		t.Fatalf("top_errors 行数=%d want 1: %v", len(topErrs), topErrs)
	}
	te := topErrs[0].(map[string]any)
	if te["category"] != "not-read-yet" || te["count"] != float64(1) {
		t.Errorf("top_errors[0] 异常: %v", te)
	}
}

// TestRunExportStatisticsFailOpen：indexDB 路径不存在 → 导出仍成功、
// statistics 节省略（会话增量主路径不受统计源故障影响）。
func TestRunExportStatisticsFailOpen(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	out := filepath.Join(root, "input.json")
	bad := filepath.Join(root, "missing", "zkb-index.db")
	if err := RunExport(dbPath, bad, TaskIntegrate, fxE, fxE.Add(3*time.Hour), out, TunePaths{}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	if _, has := doc["statistics"]; has {
		t.Fatalf("统计源故障应省略 statistics 节: %v", doc["statistics"])
	}
	if len(doc["sessions"].([]any)) != 3 {
		t.Fatalf("会话增量不应受统计故障影响: %v", doc["sessions"])
	}
}

// ---- candidates 节（M2：integrate 待审候选注入）----

// buildIndexDBWithCandidates 在 buildIndexDB 的库上再灌 n 条待审候选
// （draft 含代表文本/会话/计数/时间线/建议分片），返回 index 库路径。
func buildIndexDBWithCandidates(t *testing.T, dir string, n int) string {
	t.Helper()
	path := buildIndexDB(t, dir)
	s, err := store.Open(filepath.Join(dir, "zkbdata"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < n; i++ {
		d, err := json.Marshal(store.CandidateDraft{
			Representative: "File has not been read yet",
			Sessions:       []string{"sess_a", "sess_b"},
			Count:          3,
			FirstSeen:      "2026-09-08",
			LastSeen:       "2026-09-10",
			SuggestedShard: "zcode",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.InsertCandidate(store.Candidate{
			SourceSession: "sess_a", Signature: fmt.Sprintf("sig-%d", i),
			Draft: string(d), Created: "2026-09-08"}); err != nil {
			t.Fatalf("灌候选: %v", err)
		}
	}
	return path
}

// TestRunExportCandidates：candidates 节注入——draft 摘要字段展平、status
// 恒 candidate、无截断时 candidates_omitted 省略。
func TestRunExportCandidates(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	indexDB := buildIndexDBWithCandidates(t, root, 2)
	out := filepath.Join(root, "input.json")
	if err := RunExport(dbPath, indexDB, TaskIntegrate, fxE, fxE.Add(3*time.Hour), out, TunePaths{}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	cands, ok := doc["candidates"].([]any)
	if !ok || len(cands) != 2 {
		t.Fatalf("candidates 节应 2 条: %v", doc["candidates"])
	}
	c0 := cands[0].(map[string]any)
	if c0["status"] != "candidate" || c0["signature"] != "sig-0" ||
		c0["representative"] != "File has not been read yet" ||
		c0["count"] != float64(3) || c0["first_seen"] != "2026-09-08" ||
		c0["last_seen"] != "2026-09-10" || c0["suggested_shard"] != "zcode" {
		t.Fatalf("candidate 字段不符: %v", c0)
	}
	if ss, _ := c0["sessions"].([]any); len(ss) != 2 || ss[0] != "sess_a" {
		t.Fatalf("sessions 不符: %v", c0["sessions"])
	}
	if _, has := doc["candidates_omitted"]; has {
		t.Fatalf("未截断应省略 candidates_omitted: %v", doc["candidates_omitted"])
	}
}

// TestRunExportCandidatesTruncate：超 MaxExportCandidates 截断为上限条数
// （id 升序取前 N），余数进 candidates_omitted（防 input.json 膨胀与
// agent context 爆）。
func TestRunExportCandidatesTruncate(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	indexDB := buildIndexDBWithCandidates(t, root, MaxExportCandidates+5)
	out := filepath.Join(root, "input.json")
	if err := RunExport(dbPath, indexDB, TaskIntegrate, fxE, fxE.Add(3*time.Hour), out, TunePaths{}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	cands := doc["candidates"].([]any)
	if len(cands) != MaxExportCandidates {
		t.Fatalf("应截断为 %d 条，得 %d", MaxExportCandidates, len(cands))
	}
	if doc["candidates_omitted"] != float64(5) {
		t.Fatalf("candidates_omitted=%v want 5", doc["candidates_omitted"])
	}
	first := cands[0].(map[string]any)
	last := cands[len(cands)-1].(map[string]any)
	if first["id"] != float64(1) || last["id"] != float64(MaxExportCandidates) {
		t.Fatalf("应保 id 升序前 %d 条: %v..%v", MaxExportCandidates, first["id"], last["id"])
	}
}

// TestRunExportCandidatesFailOpen：indexDB 空串（禁用）/不可达 → 节省略，
// 会话增量主路径不受影响（对齐 statistics 节容错模式）。
func TestRunExportCandidatesFailOpen(t *testing.T) {
	for name, indexDB := range map[string]string{
		"禁用":  "",
		"不可达": filepath.Join(t.TempDir(), "missing", "zkb-index.db"),
	} {
		root := t.TempDir()
		dbPath := buildFixtureDB(t, root)
		out := filepath.Join(root, "input.json")
		if err := RunExport(dbPath, indexDB, TaskIntegrate, fxE, fxE.Add(3*time.Hour), out, TunePaths{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		doc := decodeExport(t, out)
		if _, has := doc["candidates"]; has {
			t.Fatalf("%s: 应省略 candidates 节: %v", name, doc["candidates"])
		}
		if len(doc["sessions"].([]any)) != 3 {
			t.Fatalf("%s: 会话增量不受候选源故障影响: %v", name, doc["sessions"])
		}
	}
}

// ---- tune 节（M3：调优任务数据契约）----

// buildIndexDBWithEntries 在 buildIndexDB 的库上再灌 entry 行（date_norm
// 可控——近 7 天新增断言依据；until=fxE+3h=2026-09-10，起日=2026-09-03）。
func buildIndexDBWithEntries(t *testing.T, dir string) string {
	t.Helper()
	path := buildIndexDB(t, dir)
	s, err := store.Open(filepath.Join(dir, "zkbdata"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	add := func(kind, shard, ref, dateNorm string) {
		if _, err := s.AddEntry(store.Payload{
			Kind: kind, Shard: shard, Ref: ref, Title: ref + " 标题",
			Summary: "摘要", DateRaw: dateNorm, DateNorm: dateNorm, Body: ref + " 正文",
		}); err != nil {
			t.Fatalf("灌 entry: %v", err)
		}
	}
	add(store.KindLesson, "general", "g1", "2026-01-01") // 旧条目（不计入 new_7d）
	add(store.KindLesson, "general", "g2", "2026-09-09")
	add(store.KindLesson, "general", "g3", "2026-09-09")
	add(store.KindLesson, "zcode", "z1", "2026-09-08")
	add(store.KindKnowledge, "general", "k1", "2026-09-10")
	return path
}

// buildTuneDirs 造 agents/skills/pending 三目录 fixture（.md 镜像清单、
// 嵌套相对路径、非 .md 排除、pending 窗口/上限/前缀过滤断言依据）。
func buildTuneDirs(t *testing.T, root string) (agentsDir, skillsDir, pendingDir string) {
	t.Helper()
	agentsDir = filepath.Join(root, "agents")
	skillsDir = filepath.Join(root, "skills")
	pendingDir = filepath.Join(root, "pending")
	for d := range map[string]struct{}{agentsDir: {}, skillsDir: {}, pendingDir: {}} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// agents：长文件（>20 行验截断标记）+短文件+非 .md（必排除）。
	long := make([]string, 30)
	for i := range long {
		long[i] = fmt.Sprintf("line-%02d", i)
	}
	write(filepath.Join(agentsDir, "coder.md"), strings.Join(long, "\n"))
	write(filepath.Join(agentsDir, "README.md"), "---\nname: readme\n---\n短文件")
	write(filepath.Join(agentsDir, "logo.txt"), "非定义文件")
	// skills：各 skill 一目录（<name>/SKILL.md 嵌套相对路径）。
	write(filepath.Join(skillsDir, "dispatch", "SKILL.md"), "---\nname: dispatch\n---\n并行派发")
	write(filepath.Join(skillsDir, "visibility-judge", "SKILL.md"), "---\nname: vj\n---\n可见度判定")
	// pending：窗内 7 个（cap=5 取最新 5）+窗外 1+坏日期 1+tune 前缀 1。
	for _, d := range []string{"2026-09-10", "2026-09-09", "2026-09-08", "2026-09-07",
		"2026-09-06", "2026-09-05", "2026-09-04"} {
		write(filepath.Join(pendingDir, TaskIntegrate+"-"+d+".md"), "P"+d[8:])
	}
	write(filepath.Join(pendingDir, TaskIntegrate+"-2026-09-02.md"), "窗外")
	write(filepath.Join(pendingDir, TaskIntegrate+"-notes.md"), "坏日期")
	write(filepath.Join(pendingDir, TaskTune+"-2026-09-10.md"), "tune 前缀")
	return agentsDir, skillsDir, pendingDir
}

// runExportTune 跑一次 tune 导出并返回解码文档（共用步骤收口）。
func runExportTune(t *testing.T, dbPath, indexDB string, tp TunePaths) map[string]any {
	t.Helper()
	out := filepath.Join(t.TempDir(), "input.json")
	if err := RunExport(dbPath, indexDB, TaskTune, fxE, fxE.Add(3*time.Hour), out, tp); err != nil {
		t.Fatal(err)
	}
	return decodeExport(t, out)
}

// TestRunExportTuneSection：tune 节各子节注入——库分布（分片×条数+近 7 天
// 新增）、top_errors（十类）、by_model（statistics 同源）、agents/skills
// 清单（rel 字典序+字节数+头部截断+非 .md 排除）、recent_pending（窗口
// 过滤+前缀过滤+上限 5+日期降序）。
func TestRunExportTuneSection(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	indexDB := buildIndexDBWithEntries(t, root)
	agentsDir, skillsDir, pendingDir := buildTuneDirs(t, filepath.Join(root, "defs"))
	doc := runExportTune(t, dbPath, indexDB, TunePaths{
		AgentsDir: agentsDir, SkillsDir: skillsDir, PendingDir: pendingDir})
	tune, ok := doc["tune"].(map[string]any)
	if !ok {
		t.Fatalf("缺 tune 节: %v", doc)
	}
	// 库分布：lessons=[{general,3,2},{zcode,1,1}]（shard 升序），
	// knowledge=[{general,1,1}]；起日=2026-09-03。
	lib := tune["library"].(map[string]any)
	lessons := lib["lessons"].([]any)
	if len(lessons) != 2 {
		t.Fatalf("lessons 行数=%d want 2: %v", len(lessons), lessons)
	}
	l0 := lessons[0].(map[string]any)
	if l0["shard"] != "general" || l0["count"] != float64(3) || l0["new_7d"] != float64(2) {
		t.Fatalf("lessons[0] 不符: %v", l0)
	}
	l1 := lessons[1].(map[string]any)
	if l1["shard"] != "zcode" || l1["count"] != float64(1) || l1["new_7d"] != float64(1) {
		t.Fatalf("lessons[1] 不符: %v", l1)
	}
	know := lib["knowledge"].([]any)
	if len(know) != 1 || know[0].(map[string]any)["new_7d"] != float64(1) {
		t.Fatalf("knowledge 不符: %v", know)
	}
	// top_errors：fixture db 1 条 not-read-yet。
	te := tune["top_errors"].([]any)
	if len(te) != 1 || te[0].(map[string]any)["category"] != "not-read-yet" {
		t.Fatalf("top_errors 不符: %v", te)
	}
	// by_model：与 statistics 同源（glm 3500 首行）。
	bm := tune["by_model"].([]any)
	if len(bm) != 2 || bm[0].(map[string]any)["model"] != "glm" {
		t.Fatalf("by_model 不符: %v", bm)
	}
	// agents 清单：README.md < coder.md（字典序）；.txt 排除；头部截断。
	ag := tune["agents"].(map[string]any)
	if ag["dir"] != agentsDir {
		t.Fatalf("agents.dir 不符: %v", ag["dir"])
	}
	afs := ag["files"].([]any)
	if len(afs) != 2 {
		t.Fatalf("agents 应 2 个 .md（.txt 排除），得 %d: %v", len(afs), afs)
	}
	f0 := afs[0].(map[string]any) // README.md
	if f0["rel"] != "README.md" || f0["bytes"] != float64(len("---\nname: readme\n---\n短文件")) {
		t.Fatalf("agents[0] 不符: %v", f0)
	}
	if !strings.Contains(f0["head"].(string), "短文件") {
		t.Fatalf("短文件头部应含全文: %q", f0["head"])
	}
	f1 := afs[1].(map[string]any) // coder.md
	if !strings.Contains(f1["head"].(string), "line-00") ||
		!strings.Contains(f1["head"].(string), "line-19") ||
		strings.Contains(f1["head"].(string), "line-20") ||
		!strings.Contains(f1["head"].(string), "截断") {
		t.Fatalf("长文件头部应止于 line-19 带截断标记: %q", f1["head"])
	}
	// skills 清单：嵌套相对路径（斜杠分隔）。
	sk := tune["skills"].(map[string]any)
	sfs := sk["files"].([]any)
	if len(sfs) != 2 || sfs[0].(map[string]any)["rel"] != "dispatch/SKILL.md" ||
		sfs[1].(map[string]any)["rel"] != "visibility-judge/SKILL.md" {
		t.Fatalf("skills 清单不符: %v", sfs)
	}
	// recent_pending：窗内 7 个取最新 5（降序），窗外/坏日期/tune 前缀排除。
	pend := tune["recent_pending"].([]any)
	if len(pend) != MaxTunePendingFiles {
		t.Fatalf("pending 应截断为 %d，得 %d", MaxTunePendingFiles, len(pend))
	}
	wantDates := []string{"2026-09-10", "2026-09-09", "2026-09-08", "2026-09-07", "2026-09-06"}
	got := ""
	for i, p := range pend {
		pm := p.(map[string]any)
		if pm["file"] != TaskIntegrate+"-"+wantDates[i]+".md" || pm["date"] != wantDates[i] {
			t.Fatalf("pending[%d] 不符（应降序取最新）: %v", i, pm)
		}
		got += pm["content"].(string)
	}
	if got != "P10P09P08P07P06" {
		t.Fatalf("pending 内容拼接不符: %q", got)
	}
}

// TestRunExportTuneOnlyForTuneTask：integrate 导出恒无 tune 节（两任务的
// agent 数据契约隔离）；task 参数传导正确。
func TestRunExportTuneOnlyForTuneTask(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	indexDB := buildIndexDBWithEntries(t, root)
	agentsDir, skillsDir, pendingDir := buildTuneDirs(t, filepath.Join(root, "defs"))
	out := filepath.Join(root, "input.json")
	if err := RunExport(dbPath, indexDB, TaskIntegrate, fxE, fxE.Add(3*time.Hour), out,
		TunePaths{AgentsDir: agentsDir, SkillsDir: skillsDir, PendingDir: pendingDir}); err != nil {
		t.Fatal(err)
	}
	doc := decodeExport(t, out)
	if _, has := doc["tune"]; has {
		t.Fatalf("integrate 导出不得有 tune 节: %v", doc["tune"])
	}
}

// TestRunExportTuneFailOpen：子节独立容错——indexDB 不可达（statistics/
// library/by_model 缺席）但 top_errors（zcode 源）/agents/skills/pending
// 照常；TunePaths 零值（目录未注入）时三节省略、库分布照常。
func TestRunExportTuneFailOpen(t *testing.T) {
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	badIndex := filepath.Join(root, "missing", "zkb-index.db")
	goodIndex := buildIndexDBWithEntries(t, root)
	agentsDir, skillsDir, pendingDir := buildTuneDirs(t, filepath.Join(root, "defs"))

	doc := runExportTune(t, dbPath, badIndex, TunePaths{
		AgentsDir: agentsDir, SkillsDir: skillsDir, PendingDir: pendingDir})
	tune := doc["tune"].(map[string]any)
	if _, has := doc["statistics"]; has {
		t.Fatal("indexDB 不可达应省略 statistics 节")
	}
	if _, has := tune["library"]; has {
		t.Fatal("indexDB 不可达应省略 tune.library")
	}
	if _, has := tune["by_model"]; has {
		t.Fatal("statistics 缺席应省略 tune.by_model")
	}
	if te := tune["top_errors"].([]any); len(te) != 1 {
		t.Fatalf("zcode 源正常时 top_errors 应在: %v", te)
	}
	if _, has := tune["agents"]; !has {
		t.Fatal("agents 清单应注入")
	}
	if _, has := tune["recent_pending"]; !has {
		t.Fatal("pending 应注入")
	}

	doc = runExportTune(t, dbPath, goodIndex, TunePaths{})
	tune = doc["tune"].(map[string]any)
	if _, has := tune["library"]; !has {
		t.Fatal("库分布应注入")
	}
	if _, has := tune["by_model"]; !has {
		t.Fatal("by_model 应注入")
	}
	for _, sub := range []string{"agents", "skills", "recent_pending"} {
		if _, has := tune[sub]; has {
			t.Fatalf("目录未注入应省略 tune.%s", sub)
		}
	}
}
