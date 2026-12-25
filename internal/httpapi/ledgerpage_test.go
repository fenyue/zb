package httpapi

// 台账四端点 + /projects 页测试（假根）：正常项目/孤儿库/坏库占位三态、
// pending 排序（P0→P3 bug 在前 req 在后）、{id} 形态守卫、页面可达。

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
	"zb/internal/store"
)

// jsonDecode 测试解码助手。
func jsonDecode(r io.Reader, v any) error { return json.NewDecoder(r).Decode(v) }

// seedLedgerAPI 假根三态台账：valid（有 req/bug/note 事件）、orphan（根
// 路径不存在）、corrupt（非 db 字节）。返回服务与 valid id。
func seedLedgerAPI(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	dataDir := t.TempDir()
	s, err := store.Open(dataDir) // API 构造需要 store 句柄（a.dataDir 数据源）
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddReq("需求甲", "用户", "todo", "交付一", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddBug("缺陷甲", "P2", "审计", "fixing", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddBug("缺陷乙", "P1", "审计", "todo", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddReq("需求乙", "", "delivered", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := lst.Note("REQ-001", "备注一", ""); err != nil {
		t.Fatal(err)
	}
	// 追踪数据（REQ-016 展示面）：用例/用户点/提交快照/回归门
	if _, err := lst.AddTest("REQ-001", "用例甲", "auto", "true", "rc=0"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lst.RecordIntake("sess-web", "后台能看追踪数据吗"); err != nil {
		t.Fatal(err)
	}
	if err := lst.SetTraceGate("fp", "pass", "abc123", 1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.SnapshotState("abc123"); err != nil {
		t.Fatal(err)
	}
	validID := ledger.ProjectID(root)
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	// 孤儿库：meta 根指向不存在路径
	orphanRoot := filepath.Join(t.TempDir(), "gone")
	lst2, err := ledger.Open(dataDir, orphanRoot)
	if err != nil {
		t.Fatal(err)
	}
	lst2.Close()
	// 坏库占位：合法 id 形态的非 db 字节
	badID := "badbadbadbad"
	if err := os.WriteFile(filepath.Join(ledger.Dir(dataDir), badID+".db"), []byte("junk-not-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	return ts, validID
}

func TestLedgerProjectsEndpoint(t *testing.T) {
	ts, validID := seedLedgerAPI(t)
	resp, err := http.Get(ts.URL + "/api/ledger/projects")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var d struct {
		Projects []struct {
			ID          string `json:"id"`
			Root        string `json:"root"`
			Orphan      bool   `json:"orphan"`
			ReqsOpen    int    `json:"reqs_open"`
			BugsOpen    int    `json:"bugs_open"`
			ReqsTotal   int    `json:"reqs_total"`
			BugsTotal   int    `json:"bugs_total"`
			TestsTotal  int    `json:"tests_total"`
			IntakesOpen int    `json:"intakes_open"`
			GateStatus  string `json:"gate_status"`
			Error       string `json:"error"`
		} `json:"projects"`
	}
	if err := jsonDecode(resp.Body, &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Projects) != 3 {
		t.Fatalf("projects=%d 期望 3（valid/orphan/corrupt）", len(d.Projects))
	}
	var valid, orphan, corrupt bool
	for _, p := range d.Projects {
		switch p.ID {
		case validID:
			valid = true
			if p.ReqsTotal != 2 || p.BugsTotal != 2 || p.ReqsOpen != 1 || p.BugsOpen != 2 {
				t.Fatalf("valid 计数失真: %+v", p)
			}
			if p.TestsTotal != 1 || p.IntakesOpen != 1 || p.GateStatus != "pass" {
				t.Fatalf("valid 追踪计数失真: %+v", p)
			}
			if p.Error != "" || p.Orphan {
				t.Fatalf("valid 不应有错/孤儿: %+v", p)
			}
		case orphanProjID(t, ts):
			orphan = true
			if !p.Orphan {
				t.Fatalf("orphan 应标记孤儿: %+v", p)
			}
			if p.Error != "" {
				t.Fatalf("orphan 空库不应判坏（空表 SUM NULL 回归）: %+v", p)
			}
		case "badbadbadbad":
			corrupt = true
			if p.Error == "" {
				t.Fatal("corrupt 库应有 error 占位（fail-soft）")
			}
		}
	}
	if !valid || !orphan || !corrupt {
		t.Fatalf("三态不全: valid=%v orphan=%v corrupt=%v (%s)", valid, orphan, corrupt, validID)
	}
}

// orphanProjID 从列表响应找孤儿 id（避免测试内部重复推哈希）。
func orphanProjID(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp, err := http.Get(ts.URL + "/api/ledger/projects")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var d struct {
		Projects []struct {
			ID     string `json:"id"`
			Root   string `json:"root"`
			Orphan bool   `json:"orphan"`
		} `json:"projects"`
	}
	if err := jsonDecode(resp.Body, &d); err != nil {
		t.Fatal(err)
	}
	for _, p := range d.Projects {
		if p.Orphan {
			return p.ID
		}
	}
	t.Fatal("无孤儿项目")
	return ""
}

func TestLedgerProjectDetailAndEvents(t *testing.T) {
	ts, validID := seedLedgerAPI(t)
	resp, err := http.Get(ts.URL + "/api/ledger/projects/" + validID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var d struct {
		Root   string                          `json:"root"`
		Reqs   []struct{ ID, Status string }   `json:"reqs"`
		Bugs   []struct{ ID, Severity string } `json:"bugs"`
		Events []struct{ Kind string }         `json:"events"`
		Tests  []struct {
			ID     string `json:"id"`
			ReqID  string `json:"req_id"`
			Status string `json:"status"`
		} `json:"tests"`
		Intakes   []struct{ Prompt, Status string } `json:"intakes"`
		Snapshots []struct {
			CommitSHA string                    `json:"commit_sha"`
			Counts    struct{ Reqs, Tests int } `json:"counts"`
		} `json:"snapshots"`
		Gate *struct {
			Status string `json:"status"`
			Commit string `json:"commit"`
			Pass   int    `json:"pass"`
		} `json:"gate"`
		TraceError string `json:"trace_error"`
		Error      string `json:"error"`
	}
	if err := jsonDecode(resp.Body, &d); err != nil {
		t.Fatal(err)
	}
	if d.Error != "" || d.Root == "" {
		t.Fatalf("详情失真: %+v", d)
	}
	// 事件=4 开项 + 1 备注 + 1 建用例 + 1 用户点 = 7
	if len(d.Reqs) != 2 || len(d.Bugs) != 2 || len(d.Events) != 7 {
		t.Fatalf("计数失真: reqs=%d bugs=%d events=%d", len(d.Reqs), len(d.Bugs), len(d.Events))
	}
	// 追踪数据展示面（REQ-016）：用例/用户点/快照/回归门均随详情返回
	if d.TraceError != "" || len(d.Tests) != 1 || d.Tests[0].ReqID != "REQ-001" ||
		len(d.Intakes) != 1 || d.Intakes[0].Status != "open" ||
		len(d.Snapshots) != 1 || d.Snapshots[0].CommitSHA != "abc123" || d.Snapshots[0].Counts.Tests != 1 ||
		d.Gate == nil || d.Gate.Status != "pass" || d.Gate.Pass != 1 {
		t.Fatalf("追踪数据失真: tests=%+v intakes=%+v snaps=%+v gate=%+v err=%s", d.Tests, d.Intakes, d.Snapshots, d.Gate, d.TraceError)
	}
	// {id} 形态守卫：非 12 hex 拒 404（路径穿越防线）
	if resp2, err := http.Get(ts.URL + "/api/ledger/projects/..%2F..%2Fetc"); err != nil || resp2.StatusCode != 404 {
		t.Fatalf("非法 id 应 404: %v %v", resp2, err)
	} else {
		resp2.Body.Close()
	}
	// 不存在的合法 id → 404
	if resp3, err := http.Get(ts.URL + "/api/ledger/projects/000000000000"); err != nil || resp3.StatusCode != 404 {
		t.Fatalf("缺失 id 应 404: %v %v", resp3, err)
	} else {
		resp3.Body.Close()
	}
	// events 子端点：limit=1 且 item 过滤
	resp4, err := http.Get(ts.URL + "/api/ledger/projects/" + validID + "/events?limit=1&item=REQ-001")
	if err != nil {
		t.Fatal(err)
	}
	defer resp4.Body.Close()
	var ev struct {
		Events []struct {
			Kind   string `json:"kind"`
			ItemID string `json:"item_id"`
		} `json:"events"`
	}
	if err := jsonDecode(resp4.Body, &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Events) != 1 || ev.Events[0].ItemID != "REQ-001" {
		t.Fatalf("events 过滤失真: %+v", ev.Events)
	}
}

func TestLedgerPendingOrder(t *testing.T) {
	ts, _ := seedLedgerAPI(t)
	resp, err := http.Get(ts.URL + "/api/ledger/pending")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var d struct {
		Pending []struct {
			Kind   string `json:"kind"`
			ID     string `json:"id"`
			Sev    string `json:"severity"`
			Status string `json:"status"`
		} `json:"pending"`
	}
	if err := jsonDecode(resp.Body, &d); err != nil {
		t.Fatal(err)
	}
	// 期望：P1 BUG-002（todo）→ P2 BUG-001（fixing）→ REQ-001（todo）；
	// delivered 需求不进未决。bug 在前按 P0→P3，req 恒后。
	if len(d.Pending) != 3 {
		t.Fatalf("pending=%d 期望 3: %+v", len(d.Pending), d.Pending)
	}
	want := []struct {
		kind, id string
	}{{"bug", "BUG-002"}, {"bug", "BUG-001"}, {"req", "REQ-001"}}
	for i, w := range want {
		if d.Pending[i].Kind != w.kind || d.Pending[i].ID != w.id {
			t.Fatalf("pending[%d]=%s/%s 期望 %s/%s", i, d.Pending[i].Kind, d.Pending[i].ID, w.kind, w.id)
		}
	}
}

func TestProjectsPageServed(t *testing.T) {
	ts, _ := seedLedgerAPI(t)
	resp, err := http.Get(ts.URL + "/projects")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	buf := make([]byte, 4096)
	n, _ := resp.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "项目台账") || !strings.Contains(string(buf[:n]), "data-page=\"projects\"") {
		t.Fatalf("页面内容失真: %q", string(buf[:n]))
	}
}

// TestLedgerCheckpointEndpoint 最新续接点端点三态（M4）：有 checkpoint（字段
// 全等+parsed+raw 版本标记）、无（null 不报错）、坏库（fail-open null+error）；
// 附 mock.js 契约一致性断言（新端点路由+结构字段名，防 mock 漂移）。
func TestLedgerCheckpointEndpoint(t *testing.T) {
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	// 有 checkpoint 库（走 M1 写路径落一条 manual）
	root := t.TempDir()
	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UTC().Truncate(time.Second)
	cp := ledger.Checkpoint{Kind: "manual", Narrative: "M4 端点验证叙事", PlanPath: "task/plan.md",
		GitHead: "abcdef1234567890", SessionID: "sess-m4", Dirty: 2, Ts: ts}
	if err := lst.WriteCheckpoint(cp, ledger.ManualDedupKey("sess-m4", ts)); err != nil {
		t.Fatal(err)
	}
	validID := ledger.ProjectID(root)
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	// 无 checkpoint 空库
	emptyRoot := t.TempDir()
	lst2, err := ledger.Open(dataDir, emptyRoot)
	if err != nil {
		t.Fatal(err)
	}
	emptyID := ledger.ProjectID(emptyRoot)
	if err := lst2.Close(); err != nil {
		t.Fatal(err)
	}
	// 坏库占位：合法 id 形态的非 db 字节
	badID := "badbadbadbad"
	if err := os.WriteFile(filepath.Join(ledger.Dir(dataDir), badID+".db"), []byte("junk-not-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(srv.Close)

	// ① 有 checkpoint：字段全等+parsed+raw 含 v1 标记
	resp, err := http.Get(srv.URL + "/api/ledger/projects/" + validID + "/checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var d struct {
		Checkpoint *struct {
			Seq       int64  `json:"seq"`
			Ts        string `json:"ts"`
			SessionID string `json:"session_id"`
			Kind      string `json:"kind"`
			Narrative string `json:"narrative"`
			PlanPath  string `json:"plan_path"`
			GitHead   string `json:"git_head"`
			Dirty     int    `json:"dirty"`
			Parsed    bool   `json:"parsed"`
			Raw       string `json:"raw"`
		} `json:"checkpoint"`
		Error string `json:"error"`
	}
	if err := jsonDecode(resp.Body, &d); err != nil {
		t.Fatal(err)
	}
	if d.Checkpoint == nil {
		t.Fatalf("有 checkpoint 库应非 null: %+v", d)
	}
	c := d.Checkpoint
	if c.Kind != "manual" || c.Narrative != cp.Narrative || c.PlanPath != cp.PlanPath ||
		c.GitHead != cp.GitHead || c.Dirty != 2 || c.SessionID != "sess-m4" || !c.Parsed ||
		c.Seq <= 0 || !strings.Contains(c.Raw, `"v":1`) {
		t.Fatalf("字段全等失配: %+v", c)
	}

	// ② 无 checkpoint 空库：200 + null 不报错
	resp2, err := http.Get(srv.URL + "/api/ledger/projects/" + emptyID + "/checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var d2 struct {
		Checkpoint *json.RawMessage `json:"checkpoint"`
		Error      string           `json:"error"`
	}
	if err := jsonDecode(resp2.Body, &d2); err != nil {
		t.Fatal(err)
	}
	if d2.Checkpoint != nil || d2.Error != "" {
		t.Fatalf("空库应 checkpoint=null 无 error: %+v", d2)
	}

	// ③ 坏库 fail-open：200 + null + error 占位
	resp3, err := http.Get(srv.URL + "/api/ledger/projects/" + badID + "/checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	var d3 struct {
		Checkpoint *json.RawMessage `json:"checkpoint"`
		Error      string           `json:"error"`
	}
	if err := jsonDecode(resp3.Body, &d3); err != nil {
		t.Fatal(err)
	}
	if d3.Checkpoint != nil || d3.Error == "" {
		t.Fatalf("坏库应 checkpoint=null+error: %+v", d3)
	}

	// ④ mock 契约一致性：mock.js 须含新端点路由与结构字段名（防 mock 漂移）
	mb, err := os.ReadFile(filepath.Join("static", "mock.js"))
	if err != nil {
		t.Fatalf("读 mock.js: %v", err)
	}
	mockSrc := string(mb)
	for _, want := range []string{"/checkpoint$", "plan_path", "git_head", "narrative", "dirty", "parsed", "checkpoint",
		"tests_total", "intakes_open", "gate_status", "snapshots", "last_commit", "reminded",
		// REQ-019 新追踪三接口（/trace、/trace/reqs/{REQ}、/trace/timeline）契约片段
		"/trace$/", "/trace\\/reqs\\/", "/trace\\/timeline$/",
		"TRACE_MOCK.trace", "TRACE_MOCK.reqDetail", "TRACE_MOCK.timeline",
		"status_label", "trigger_label", "last_change", "item_ids", "before_seq", "legacy"} {
		if !strings.Contains(mockSrc, want) {
			t.Fatalf("mock.js 缺契约片段 %q", want)
		}
	}
}
