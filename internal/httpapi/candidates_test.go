package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/analyze"
	"zb/internal/query"
	"zb/internal/store"
)

const testToken = "0123456789abcdef0123456789abcdef"

// seedCandidate 在库里灌入一条 candidate（含 draft），返回其 id。
func seedCandidate(t *testing.T, s *store.Store, signature string, sessions []string) int64 {
	t.Helper()
	draft := store.CandidateDraft{
		Representative: "File has not been read yet. Read it first before writing to it.",
		Sessions:       sessions, Count: 3,
		FirstSeen: "2026-09-09", LastSeen: "2026-09-09", SuggestedShard: "zcode",
		WindowCounts: map[string]int{"2026-09-09~2026-09-09": 3},
	}
	dj, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.InsertCandidate(store.Candidate{
		SourceSession: sessions[0], Signature: signature, Draft: string(dj),
		Created: "2026-09-10T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// createTokenFile 建临时 token 文件并返回路径（与 listen.go 的 writeTokenFile 区分）。
func createTokenFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "zb.token")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// doReq 执行请求并解析 JSON 响应。
func doReq(t *testing.T, method, url, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-ZB-Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("响应非 JSON %q: %v", string(raw), err)
	}
	return resp.StatusCode, m
}

// TestCandidateEndpointsAuth：无 token 401 / 错 token 401 / 未配置与读不到
// token 文件 503 / GET 免鉴权。
func TestCandidateEndpointsAuth(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	id := seedCandidate(t, s, "sig-auth", []string{"sess_a"})
	tokFile := createTokenFile(t, testToken)
	ts := httptest.NewServer(newTestAPITok(t, s, tokFile).Handler())
	defer ts.Close()
	url := ts.URL + fmt.Sprintf("/api/candidates/%d/promote", id)
	body := map[string]string{"shard": "zcode", "summary": "x", "root_cause": "y", "fix": "z"}

	// GET 列表免鉴权。
	if code, m := doReq(t, "GET", ts.URL+"/api/candidates", "", nil); code != 200 || m["candidates"] == nil {
		t.Errorf("GET /api/candidates 免鉴权失败: code=%d", code)
	}
	// 无 token / 错 token → 401。
	if code, _ := doReq(t, "POST", url, "", body); code != 401 {
		t.Errorf("无 token 应 401，实得 %d", code)
	}
	if code, _ := doReq(t, "POST", url, "deadbeef", body); code != 401 {
		t.Errorf("错 token 应 401，实得 %d", code)
	}
	// token 文件消失 → 503（写接口禁用，非 401）。
	if err := os.Remove(tokFile); err != nil {
		t.Fatal(err)
	}
	if code, _ := doReq(t, "POST", url, testToken, body); code != 503 {
		t.Errorf("token 文件不可读应 503，实得 %d", code)
	}

	// 未配置 token 路径（New 收空串）→ 503。
	ts2 := httptest.NewServer(newTestAPI(t, seedStore(t)).Handler())
	defer ts2.Close()
	if code, _ := doReq(t, "POST", ts2.URL+"/api/candidates/1/promote", "whatever", body); code != 503 {
		t.Errorf("未配置 token 应 503，实得 %d", code)
	}
}

// TestPromoteFullChain：对 token promote → PutEntry 完整写路径（FTS/changelog/
// content）→ query 命中新条目 → candidate 状态翻转 → 重复 promote 409 →
// dismiss 闭环。seedStore 已有 lesson ref 1/2 → 新编号 3。
func TestPromoteFullChain(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	id := seedCandidate(t, s, "sig-promote", []string{"sess_a", "sess_b"})
	ts := httptest.NewServer(newTestAPITok(t, s, createTokenFile(t, testToken)).Handler())
	defer ts.Close()

	// 列表：draft 摘要 + count。
	code, m := doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	if code != 200 {
		t.Fatalf("list code=%d", code)
	}
	list, _ := m["candidates"].([]any)
	if len(list) != 1 {
		t.Fatalf("candidate 列表 len=%d: %v", len(list), m)
	}
	item, _ := list[0].(map[string]any)
	if item["id"] != float64(id) || item["count"] != float64(3) ||
		item["suggested_shard"] != "zcode" || item["sessions_count"] != float64(2) {
		t.Errorf("列表项异常: %v", item)
	}
	if item["signature"] != "sig-promote" ||
		!strings.Contains(item["representative"].(string), "File has not been read") {
		t.Errorf("draft 摘要异常: %v", item)
	}

	// 详情：含 sessions 列表。
	code, m = doReq(t, "GET", ts.URL+fmt.Sprintf("/api/candidates/%d", id), "", nil)
	if code != 200 {
		t.Fatalf("detail code=%d", code)
	}
	det := m["candidate"].(map[string]any)["draft"].(map[string]any)
	sessions, _ := det["sessions"].([]any)
	if len(sessions) != 2 || sessions[0] != "sess_a" {
		t.Errorf("详情 sessions=%v", sessions)
	}

	// 校验失败路径：缺字段 400 / 非法 shard 400。
	promoteURL := ts.URL + fmt.Sprintf("/api/candidates/%d/promote", id)
	if code, _ := doReq(t, "POST", promoteURL, testToken,
		map[string]string{"shard": "zcode", "summary": "", "root_cause": "y", "fix": "z"}); code != 400 {
		t.Errorf("缺 summary 应 400，实得 %d", code)
	}
	if code, _ := doReq(t, "POST", promoteURL, testToken,
		map[string]string{"shard": "nope", "summary": "x", "root_cause": "y", "fix": "z"}); code != 400 {
		t.Errorf("非法 shard 应 400，实得 %d", code)
	}

	// 成功 promote（root_cause 含竖线 → body 内转义 \|，5 字段恒成立）。
	code, m = doReq(t, "POST", promoteURL, testToken, map[string]string{
		"shard": "zcode", "summary": "未读先写必失败", "root_cause": "Edit 前未 Read | 会话无缓存",
		"fix": "先 Read 再 Write", "date": "2026-09-10"})
	if code != 200 {
		t.Fatalf("promote code=%d: %v", code, m)
	}
	entry, _ := m["entry"].(map[string]any)
	if entry["ref"] != "3" || entry["shard"] != "zcode" {
		t.Fatalf("新条目异常: %v", entry)
	}
	entryID, _ := entry["entry_id"].(string)

	// PutEntry 完整写路径①：content 库正文=完整条目行（含转义竖线）。
	body, ok, err := s.GetBody(entryID)
	if err != nil || !ok {
		t.Fatalf("GetBody: ok=%v err=%v", ok, err)
	}
	wantBody := "3 | 2026-09-10 | 未读先写必失败 | Edit 前未 Read \\| 会话无缓存 | 先 Read 再 Write"
	if body != wantBody {
		t.Errorf("body=%q\nwant  %q", body, wantBody)
	}
	// ②：FTS 命中新条目（query 共用后端，inject 同源）。
	hits, err := query.Search(s, store.KindLesson, "未读先写")
	if err != nil || len(hits) != 1 || hits[0].Ref != "3" {
		t.Fatalf("query 命中新条目失败: hits=%+v err=%v", hits, err)
	}
	// ③：changelog 尾行是 add。
	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Op != store.OpAdd || last.Payload.Ref != "3" || last.Payload.Kind != store.KindLesson {
		t.Errorf("changelog 尾行=%+v", last)
	}
	// ④：candidate 状态翻转。
	c, _, err := s.GetCandidate(id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != store.CandStatusPromoted {
		t.Errorf("candidate 状态=%q want promoted", c.Status)
	}
	// 重复 promote → 409。
	if code, _ := doReq(t, "POST", promoteURL, testToken,
		map[string]string{"shard": "zcode", "summary": "x", "root_cause": "y", "fix": "z"}); code != 409 {
		t.Errorf("重复 promote 应 409，实得 %d", code)
	}

	// dismiss：另一条 candidate → dismissed；已 promoted 的 dismiss → 409。
	id2 := seedCandidate(t, s, "sig-dismiss", []string{"sess_c"})
	dismissURL := ts.URL + fmt.Sprintf("/api/candidates/%d/dismiss", id2)
	if code, m = doReq(t, "POST", dismissURL, testToken, nil); code != 200 || m["status"] != "dismissed" {
		t.Errorf("dismiss: code=%d %v", code, m)
	}
	if code, _ = doReq(t, "POST", promoteURL, testToken,
		map[string]string{"shard": "zcode", "summary": "x", "root_cause": "y", "fix": "z"}); code != 409 {
		t.Errorf("promoted 后 dismiss 目标已处理，promote 应 409，实得 %d", code)
	}
	if code, _ = doReq(t, "POST", ts.URL+fmt.Sprintf("/api/candidates/%d/dismiss", id), testToken, nil); code != 409 {
		t.Errorf("promoted candidate dismiss 应 409，实得 %d", code)
	}
}

// TestReportEndpoint：/api/report 形状（summary + sessions 带 agent_kind/
// anomalies）、缺日期 404、非法日期 400、缺省=最新日报。
func TestReportEndpoint(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	summary := analyze.Result{
		Window: "2026-09-09~2026-09-09", SessionsTotal: 2, MainSessions: 1, SubagentSessions: 1,
		Tokens:          analyze.TokensAgg{MainIn: 100, MainOut: 10, SubIn: 200, SubOut: 20, CacheRead: 50},
		ToolErrorsTotal: 2,
		Top5Sessions: []analyze.SessionBrief{
			{SessionID: "sess_r_main", Title: "主会话R", Tokens: 110, Anomalies: []analyze.Anomaly{{Type: "tool_errors", Count: 2}}},
			{SessionID: "sess_subagent_agent_r", Tokens: 220, Anomalies: []analyze.Anomaly{{Type: "subagent_over_200k"}}},
		},
	}
	sj, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDailyReport("2026-09-09", string(sj)); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertSessionHealth([]store.SessionHealthRow{
		{SessionID: "sess_r_main", Date: "2026-09-09", Tokens: 110,
			AnomaliesJSON: `[{"type":"tool_errors","count":2}]`},
		{SessionID: "sess_subagent_agent_r", Date: "2026-09-09", Tokens: 220,
			AnomaliesJSON: `[{"type":"subagent_over_200k"}]`},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertUsageSnapshots([]store.UsageRow{
		{Date: "2026-09-09", SessionID: "sess_r_main", AgentKind: "main", Model: "M", TokIn: 100, TokOut: 10},
		{Date: "2026-09-09", SessionID: "sess_subagent_agent_r", AgentKind: "subagent", Model: "M", TokIn: 200, TokOut: 20},
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	// 指定日期：形状断言。
	code, m := doReq(t, "GET", ts.URL+"/api/report?date=2026-09-09", "", nil)
	if code != 200 || m["date"] != "2026-09-09" {
		t.Fatalf("report code=%d date=%v", code, m["date"])
	}
	sm, _ := m["summary"].(map[string]any)
	if sm["sessions_total"] != float64(2) || sm["tool_errors_total"] != float64(2) {
		t.Errorf("summary 异常: %v", sm)
	}
	tok, _ := sm["tokens"].(map[string]any)
	if tok["main_in"] != float64(100) || tok["sub_out"] != float64(20) {
		t.Errorf("tokens 异常: %v", tok)
	}
	sessions, _ := m["sessions"].([]any)
	if len(sessions) != 2 {
		t.Fatalf("sessions len=%d", len(sessions))
	}
	first, _ := sessions[0].(map[string]any) // tokens 降序：subagent(220) 在前
	if first["session_id"] != "sess_subagent_agent_r" || first["agent_kind"] != "subagent" ||
		first["title"] != "" { // 非 top5 标题为空
		t.Errorf("sessions[0]=%v", first)
	}
	second, _ := sessions[1].(map[string]any)
	if second["title"] != "主会话R" || second["agent_kind"] != "main" {
		t.Errorf("sessions[1]=%v", second)
	}
	if an, _ := second["anomalies"].([]any); len(an) != 1 {
		t.Errorf("anomalies=%v", second["anomalies"])
	}

	// 缺省 date=最新有报告日期。
	code, m = doReq(t, "GET", ts.URL+"/api/report", "", nil)
	if code != 200 || m["date"] != "2026-09-09" {
		t.Errorf("缺省 date 应取最新: code=%d %v", code, m["date"])
	}
	// 无报告日期 → 200 空结构（前端空态卡契约：date 回显、summary=null、sessions=[]）。
	code, m = doReq(t, "GET", ts.URL+"/api/report?date=2020-01-01", "", nil)
	if code != 200 || m["date"] != "2020-01-01" {
		t.Errorf("无报告应 200 空结构: code=%d m=%v", code, m)
	}
	if sm, present := m["summary"]; present && sm != nil {
		t.Errorf("无报告 summary 应为 null: %v", sm)
	}
	if ss, _ := m["sessions"].([]any); len(ss) != 0 {
		t.Errorf("无报告 sessions 应为空数组: %v", ss)
	}
	if code, _ = doReq(t, "GET", ts.URL+"/api/report?date=20260909", "", nil); code != 400 {
		t.Errorf("非法 date 应 400，实得 %d", code)
	}
}

// TestKBPageTokenInjection：/ 与 /kb 响应注入真实 token（占位符不残留）；
// token 不可用时注入空串（页面仍 200）。
func TestKBPageTokenInjection(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPITok(t, s, createTokenFile(t, testToken)).Handler())
	defer ts.Close()
	for _, path := range []string{"/", "/kb"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		html := string(raw)
		if resp.StatusCode != 200 {
			t.Fatalf("%s code=%d", path, resp.StatusCode)
		}
		want := fmt.Sprintf("const ZB_TOKEN = %q", testToken)
		if !strings.Contains(html, want) {
			t.Errorf("%s 未注入 token（want %s）", path, want)
		}
		if strings.Contains(html, "__ZB_TOKEN__") {
			t.Errorf("%s 占位符残留", path)
		}
	}

	// token 文件缺失：注入空串，页面仍可用（写操作由后端 503 拦截）。
	ts2 := httptest.NewServer(newTestAPITok(t, seedStore(t),
		filepath.Join(t.TempDir(), "missing.token")).Handler())
	defer ts2.Close()
	resp, err := http.Get(ts2.URL + "/kb")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `const ZB_TOKEN = ""`) {
		t.Errorf("token 缺失应注入空串: code=%d", resp.StatusCode)
	}
}

// TestPromoteDateDefault：date 缺省=今天（条目行与 DateRaw 均为今日）。
func TestPromoteDateDefault(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	id := seedCandidate(t, s, "sig-date", []string{"sess_a"})
	ts := httptest.NewServer(newTestAPITok(t, s, createTokenFile(t, testToken)).Handler())
	defer ts.Close()
	code, m := doReq(t, "POST", ts.URL+fmt.Sprintf("/api/candidates/%d/promote", id), testToken,
		map[string]string{"shard": "general", "summary": "s", "root_cause": "r", "fix": "f"})
	if code != 200 {
		t.Fatalf("promote code=%d: %v", code, m)
	}
	entry, _ := m["entry"].(map[string]any)
	today := time.Now().Format("2006-01-02")
	if entry["date_raw"] != today {
		t.Errorf("date_raw=%v want %s", entry["date_raw"], today)
	}
}

// TestPromoteRejectsNewlinesAndBadDate（P1-5 / P2-1）：字段含 \n/\r 或日期非法
// → 400、错误文案与 CLI add 同款；库零写入、candidate 状态不翻转。
func TestPromoteRejectsNewlinesAndBadDate(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	id := seedCandidate(t, s, "sig-nl", []string{"sess_nl"})
	ts := httptest.NewServer(newTestAPITok(t, s, createTokenFile(t, testToken)).Handler())
	defer ts.Close()
	url := ts.URL + fmt.Sprintf("/api/candidates/%d/promote", id)

	lessonsBefore, err := s.ListEntries(store.KindLesson)
	if err != nil {
		t.Fatal(err)
	}
	eventsBefore, _ := s.ReadEvents()

	cases := []struct {
		name string
		body map[string]string
		want string
	}{
		{"summary LF", map[string]string{"shard": "zcode", "summary": "第一段\n第二段", "root_cause": "r", "fix": "f"},
			"字段禁换行，多段内容用分号/①②连接"},
		{"root_cause CRLF", map[string]string{"shard": "zcode", "summary": "s", "root_cause": "r\r\n续", "fix": "f"},
			"字段禁换行，多段内容用分号/①②连接"},
		{"fix CR", map[string]string{"shard": "zcode", "summary": "s", "root_cause": "r", "fix": "f\r尾"},
			"字段禁换行，多段内容用分号/①②连接"},
		{"date 非法", map[string]string{"shard": "zcode", "summary": "s", "root_cause": "r", "fix": "f", "date": "99-99"},
			"非法（须 MM-DD 或 YYYY-MM-DD）"},
	}
	for _, c := range cases {
		code, m := doReq(t, "POST", url, testToken, c.body)
		msg, _ := m["error"].(string)
		if code != 400 || !strings.Contains(msg, c.want) {
			t.Errorf("%s: 应 400 且含 %q，实得 code=%d error=%q", c.name, c.want, code, msg)
		}
	}

	lessonsAfter, _ := s.ListEntries(store.KindLesson)
	if len(lessonsAfter) != len(lessonsBefore) {
		t.Fatalf("拒绝路径库应零写入: before=%d after=%d", len(lessonsBefore), len(lessonsAfter))
	}
	if eventsAfter, _ := s.ReadEvents(); len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("拒绝路径 changelog 应零追加: before=%d after=%d", len(eventsBefore), len(eventsAfter))
	}
	c, _, err := s.GetCandidate(id)
	if err != nil || c.Status != store.CandStatusCandidate {
		t.Fatalf("拒绝路径 candidate 状态应仍为 candidate: %q err=%v", c.Status, err)
	}
}
