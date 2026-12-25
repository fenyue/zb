package ledger

// 测试轮次落库 / schema v6 迁移 / 历史轮次推算 / 提交全记号关联
// （2026-12-25 REQ-019）。假根零真实环境（newTestStore / t.TempDir）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestTraceRunRecord 一轮两用例（一过一败）→ test_runs 一行、test_results
// 两行、testcases 最新态更新、事件 payload 带 run_id/duration_ms、失败回滚。
func TestTraceRunRecord(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t1, _ := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	t2, _ := st.AddTest(rid, "用例二", "auto", "false", "rc=0")
	if t1 != "TC-001" || t2 != "TC-002" {
		t.Fatalf("用例号异常: %s %s", t1, t2)
	}
	err = st.RecordTestRun(&TestRun{
		Commit: "abc1234deadbeef", Scope: RunScopeReq, ScopeID: rid, Trigger: TriggerVerify,
		Total: 2, Pass: 1, Fail: 1, Skipped: 0, DurationMs: 1234, Fingerprint: "fp-x",
		Results: []TestResult{
			{TestID: t1, Status: TestStatusPass, RC: 0, DurationMs: 100, Output: "ok"},
			{TestID: t2, Status: TestStatusFail, RC: 1, DurationMs: 200, Output: "bad"},
		},
	})
	if err != nil {
		t.Fatalf("RecordTestRun: %v", err)
	}
	var runID, trigger, scope, scopeID, commit string
	var total, pass, fail, skipped int
	var durationMs int64
	if err := st.db.QueryRow(`SELECT id,trigger,scope,scope_id,"commit",total,pass,fail,skipped,duration_ms FROM test_runs`).
		Scan(&runID, &trigger, &scope, &scopeID, &commit, &total, &pass, &fail, &skipped, &durationMs); err != nil {
		t.Fatalf("读 test_runs: %v", err)
	}
	if !strings.HasPrefix(runID, "run:") || trigger != TriggerVerify || scope != RunScopeReq ||
		scopeID != rid || commit != "abc1234deadbeef" || total != 2 || pass != 1 || fail != 1 || skipped != 0 || durationMs != 1234 {
		t.Fatalf("test_runs 行不对: id=%s trigger=%s scope=%s scope_id=%s commit=%s t/p/f/s=%d/%d/%d/%d dur=%d",
			runID, trigger, scope, scopeID, commit, total, pass, fail, skipped, durationMs)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM test_results WHERE run_id=? AND req_id=?`, runID, rid).Scan(&n); err != nil || n != 2 {
		t.Fatalf("test_results 行数=%d err=%v 期望 2", n, err)
	}
	var rc1, rc2 int
	if err := st.db.QueryRow(`SELECT rc FROM test_results WHERE run_id=? AND test_id=?`, runID, t1).Scan(&rc1); err != nil || rc1 != 0 {
		t.Fatalf("TC-001 rc=%d err=%v", rc1, err)
	}
	if err := st.db.QueryRow(`SELECT rc FROM test_results WHERE run_id=? AND test_id=?`, runID, t2).Scan(&rc2); err != nil || rc2 != 1 {
		t.Fatalf("TC-002 rc=%d err=%v", rc2, err)
	}
	g1, _ := st.GetTest(t1)
	g2, _ := st.GetTest(t2)
	if g1.Status != TestStatusPass || g1.LastCommit != "abc1234deadbeef" || g1.LastRun == "" {
		t.Fatalf("TC-001 最新态未更新: %+v", g1)
	}
	if g2.Status != TestStatusFail || g2.LastCommit != "abc1234deadbeef" || g2.LastRun == "" {
		t.Fatalf("TC-002 最新态未更新: %+v", g2)
	}
	evs, _ := st.Events(10, "")
	runEvents := 0
	for _, e := range evs {
		if e.Kind != "test_run" {
			continue
		}
		runEvents++
		var p map[string]any
		if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
			t.Fatalf("test_run payload 非法: %v", err)
		}
		if p["run_id"] != runID {
			t.Fatalf("事件 payload.run_id=%v 期望 %s", p["run_id"], runID)
		}
		if _, ok := p["duration_ms"]; !ok {
			t.Fatalf("事件 payload 缺 duration_ms: %v", p)
		}
		if !strings.HasPrefix(e.Payload, "{") {
			t.Fatalf("payload 非法: %s", e.Payload)
		}
	}
	if runEvents != 2 {
		t.Fatalf("test_run 事件数=%d 期望 2", runEvents)
	}
	// 失败回滚：含不存在的用例 → 整轮失败不留半轮
	err = st.RecordTestRun(&TestRun{
		Total: 2, Pass: 2,
		Results: []TestResult{
			{TestID: t1, Status: TestStatusPass},
			{TestID: "TC-999", Status: TestStatusPass},
		},
	})
	if err == nil {
		t.Fatal("含不存在用例应报错")
	}
	var runs, results int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM test_runs`).Scan(&runs)
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM test_results`).Scan(&results)
	if runs != 1 || results != 2 {
		t.Fatalf("回滚失败: test_runs=%d test_results=%d", runs, results)
	}
	// 非法 trigger 拒绝
	if err := st.RecordTestRun(&TestRun{Trigger: "bogus"}); err == nil {
		t.Fatal("非法 trigger 应拒绝")
	}
}

// v5DDL v5 旧库夹具（meta/reqs/bugs/events/testcases/snapshots/trace_intakes）。
const v5DDL = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE reqs (id TEXT PRIMARY KEY, title TEXT NOT NULL, source TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'todo', deliverable TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE bugs (id TEXT PRIMARY KEY, title TEXT NOT NULL, severity TEXT NOT NULL DEFAULT 'P2',
  found TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'todo',
  detail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE events (seq INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, kind TEXT NOT NULL,
  item_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', source TEXT NOT NULL,
  ref TEXT NOT NULL DEFAULT '', dedup_key TEXT NOT NULL, payload TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX idx_events_dedup ON events(dedup_key);
CREATE INDEX idx_events_kind ON events(kind, seq);
CREATE TABLE testcases (id TEXT PRIMARY KEY, req_id TEXT NOT NULL, title TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'auto', cmd TEXT NOT NULL DEFAULT '', expect TEXT NOT NULL DEFAULT 'rc=0',
  status TEXT NOT NULL DEFAULT 'pending', last_run TEXT NOT NULL DEFAULT '',
  last_commit TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL) WITHOUT ROWID;
CREATE INDEX idx_testcases_req ON testcases(req_id);
CREATE TABLE snapshots (seq INTEGER PRIMARY KEY AUTOINCREMENT, commit_sha TEXT NOT NULL,
  ts TEXT NOT NULL, state_json TEXT NOT NULL);
CREATE UNIQUE INDEX idx_snapshots_commit ON snapshots(commit_sha);
CREATE TABLE trace_intakes (id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '', prompt TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'open',
  req_id TEXT NOT NULL DEFAULT '', reminded INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL);
CREATE INDEX idx_trace_intakes_status ON trace_intakes(status, id);
`

// TestSchemaV6Migrate v5 旧库打开后版本=6、新表新索引存在、旧行原样、
// 二次打开幂等；高于当前版本仍拒开。
func TestSchemaV6Migrate(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	raw, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(v5DDL); err != nil {
		t.Fatalf("建 v5 夹具: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO meta(key,value) VALUES('schema_version','5'),('project_root',?),('created_at','2026-12-01T00:00:00Z')`, CanonicalRoot(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at)
		VALUES('REQ-001','旧需求','用户','delivered','','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at)
		VALUES('TC-001','REQ-001','旧用例','auto','true','rc=0','pass','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES('2026-12-01T00:00:00Z','item','REQ-001','','cli','REQ-001','item:REQ-001','{"op":"open","title":"旧需求"}')`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("Open 迁移 v5→v6: %v", err)
	}
	if v, _ := st.MetaValue("schema_version"); v != "6" {
		t.Fatalf("迁移后 schema_version=%q 期望 6", v)
	}
	req, err := st.GetReq("REQ-001")
	if err != nil || req == nil || req.Title != "旧需求" || req.Status != "delivered" {
		t.Fatalf("旧需求丢失: %+v err=%v", req, err)
	}
	tc, err := st.GetTest("TC-001")
	if err != nil || tc == nil || tc.Status != "pass" {
		t.Fatalf("旧用例丢失: %+v err=%v", tc, err)
	}
	// 新表新索引存在
	for _, name := range []string{"test_runs", "test_results", "idx_test_results_req", "idx_events_item"} {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name=?`, name).Scan(&n); err != nil || n != 1 {
			t.Fatalf("迁移后缺 %s: n=%d err=%v", name, n, err)
		}
	}
	st.Close()

	// 二次打开幂等
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("二次 Open: %v", err)
	}
	if v, _ := st2.MetaValue("schema_version"); v != "6" {
		t.Fatalf("二次 Open 版本=%q", v)
	}
	var reqCount int
	_ = st2.db.QueryRow(`SELECT COUNT(*) FROM reqs WHERE id='REQ-001'`).Scan(&reqCount)
	if reqCount != 1 {
		t.Fatalf("二次 Open 后旧行丢失: %d", reqCount)
	}
	// 高于当前版本拒开
	if _, err := st2.db.Exec(`UPDATE meta SET value='99' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	st2.Close()
	if _, err := Open(dataDir, root); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("高版本库应拒开: err=%v", err)
	}
}

// insertLegacyRunEvent 直写一条历史 test_run 事件（payload 无 run_id）。
func insertLegacyRunEvent(t *testing.T, st *Store, ts, testID, commit, status string, rc int) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"status": status, "rc": rc, "commit": commit, "output": ""})
	_, err := st.db.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES(?,?,?,?,?,?,?,?)`, ts, "test_run", testID, "", "cli", testID,
		"legacy:"+testID+":"+ts+":"+commit, string(payload))
	if err != nil {
		t.Fatalf("写历史事件: %v", err)
	}
}

// TestLegacyRunsDeterministic 历史轮次推算：同提交靠 test_id 重复分界 → 2 轮；
// 间隔 >120 秒且用例编号回退才拆轮（编号递增=同一轮长耗时用例不拆）；带 run_id
// 但无 test_runs 行的事件归同步补录轮次，不计入历史推算；推算两次结果一致。
func TestLegacyRunsDeterministic(t *testing.T) {
	// 场景 A：同提交靠 test_id 重复分界 → 2 轮
	st, _, _ := newTestStore(t)
	rid, _ := st.AddReq("需求一", "用户", "doing", "", "")
	t1, _ := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	t2, _ := st.AddTest(rid, "用例二", "auto", "true", "rc=0")
	const c1 = "aaa1111"
	insertLegacyRunEvent(t, st, "2026-12-25T00:00:00.000000000Z", t1, c1, TestStatusPass, 0)
	insertLegacyRunEvent(t, st, "2026-12-25T00:00:10.000000000Z", t2, c1, TestStatusPass, 0)
	insertLegacyRunEvent(t, st, "2026-12-25T00:00:20.000000000Z", t1, c1, TestStatusFail, 1)
	insertLegacyRunEvent(t, st, "2026-12-25T00:00:30.000000000Z", t2, c1, TestStatusPass, 0)
	// 带 run_id 但 test_runs 无行的事件不参与历史推算 → 归同步补录轮次
	newPayload := `{"status":"pass","rc":0,"commit":"aaa1111","output":"","run_id":"run:1","duration_ms":5}`
	if _, err := st.db.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES(?,?,?,?,?,?,?,?)`, "2026-12-25T00:00:40.000000000Z", "test_run", t1, "", "cli", t1, "new:1", newPayload); err != nil {
		t.Fatal(err)
	}
	page1, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	page2, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage 二次: %v", err)
	}
	if len(page1.Runs) != 3 {
		t.Fatalf("场景 A 轮次数=%d 期望 3（2 历史推算 + 1 同步补录）: %+v", len(page1.Runs), page1.Runs)
	}
	for i, r := range page1.Runs[:2] {
		if r.Round != i+1 || r.Trigger != TriggerLegacy || !r.Legacy || r.Scope != RunScopeLegacy ||
			r.DurationMs != 0 || r.Skipped != 0 || r.Total != 2 {
			t.Fatalf("场景 A 轮次 %d 字段不对: %+v", i+1, r)
		}
	}
	if syn := page1.Runs[2]; syn.Trigger != TriggerSynced || syn.TriggerLabel != "同步补录" || syn.Scope != RunScopeLegacy {
		t.Fatalf("带 run_id 无行事件应为同步补录轮次: %+v", syn)
	}
	if page1.Runs[0].Ts != "2026-12-25T00:00:00.000000000Z" || page1.Runs[1].Ts != "2026-12-25T00:00:20.000000000Z" {
		t.Fatalf("场景 A 轮次时间不对: %s / %s", page1.Runs[0].Ts, page1.Runs[1].Ts)
	}
	if page1.Runs[0].Pass != 2 || page1.Runs[1].Fail != 1 || page1.Runs[1].Pass != 1 {
		t.Fatalf("场景 A 通过/失败计数不对: %+v / %+v", page1.Runs[0], page1.Runs[1])
	}
	if !jsonEqual(page1.Runs, page2.Runs) {
		t.Fatal("历史推算不确定：两次结果不同")
	}

	// 场景 B：编号回退（TC-002 → TC-001）且间隔只有 10 秒 → 必须拆成 2 轮
	stB, _, _ := newTestStore(t)
	ridB, _ := stB.AddReq("需求二", "用户", "doing", "", "")
	b1, _ := stB.AddTest(ridB, "用例一", "auto", "true", "rc=0")
	b2, _ := stB.AddTest(ridB, "用例二", "auto", "true", "rc=0")
	const c2 = "bbb2222"
	insertLegacyRunEvent(t, stB, "2026-12-25T01:00:00.000000000Z", b2, c2, TestStatusPass, 0)
	insertLegacyRunEvent(t, stB, "2026-12-25T01:00:10.000000000Z", b1, c2, TestStatusPass, 0)
	pageB1, err := ReadTracePage(stB.Path())
	if err != nil {
		t.Fatalf("ReadTracePage B: %v", err)
	}
	pageB2, err := ReadTracePage(stB.Path())
	if err != nil {
		t.Fatalf("ReadTracePage B 二次: %v", err)
	}
	if len(pageB1.Runs) != 2 {
		t.Fatalf("场景 B 轮次数=%d 期望 2（编号回退即切）: %+v", len(pageB1.Runs), pageB1.Runs)
	}
	if !jsonEqual(pageB1.Runs, pageB2.Runs) {
		t.Fatal("场景 B 历史推算不确定")
	}

	// 场景 C1：编号递增、间隔 ≤120 秒的慢用例（TC-001 → TC-002，间隔 110 秒）→ 不拆轮
	stC, _, _ := newTestStore(t)
	ridC, _ := stC.AddReq("需求三", "用户", "doing", "", "")
	c1t, _ := stC.AddTest(ridC, "用例一", "auto", "true", "rc=0")
	c2t, _ := stC.AddTest(ridC, "用例二", "auto", "true", "rc=0")
	const c3 = "ccc3333"
	insertLegacyRunEvent(t, stC, "2026-12-25T02:00:00.000000000Z", c1t, c3, TestStatusPass, 0)
	insertLegacyRunEvent(t, stC, "2026-12-25T02:01:50.000000000Z", c2t, c3, TestStatusPass, 0)
	pageC, err := ReadTracePage(stC.Path())
	if err != nil {
		t.Fatalf("ReadTracePage C1: %v", err)
	}
	if len(pageC.Runs) != 1 || pageC.Runs[0].Total != 2 {
		t.Fatalf("场景 C1 慢用例不应拆轮: %+v", pageC.Runs)
	}

	// 场景 C2：编号递增但间隔 >120 秒 → 切轮
	stC2, _, _ := newTestStore(t)
	ridC2, _ := stC2.AddReq("需求四", "用户", "doing", "", "")
	d1, _ := stC2.AddTest(ridC2, "用例一", "auto", "true", "rc=0")
	d2, _ := stC2.AddTest(ridC2, "用例二", "auto", "true", "rc=0")
	const c4 = "ddd4444"
	insertLegacyRunEvent(t, stC2, "2026-12-25T03:00:00.000000000Z", d1, c4, TestStatusPass, 0)
	insertLegacyRunEvent(t, stC2, "2026-12-25T03:02:10.000000000Z", d2, c4, TestStatusPass, 0)
	pageC2, err := ReadTracePage(stC2.Path())
	if err != nil {
		t.Fatalf("ReadTracePage C2: %v", err)
	}
	if len(pageC2.Runs) != 2 {
		t.Fatalf("场景 C2 间隔 >120 秒应拆轮: %+v", pageC2.Runs)
	}

	// 场景 D：真实 ea2a9aa 形态——TC-018..020 → 10 秒后 TC-001..020 → 114 秒后
	// TC-001..020 → 三轮规模依次 3/20/20（不是 20/20/3）
	stD, _, _ := newTestStore(t)
	ridD, _ := stD.AddReq("需求五", "用户", "doing", "", "")
	ids := make([]string, 0, 20)
	for i := 1; i <= 20; i++ {
		id, aerr := stD.AddTest(ridD, fmt.Sprintf("用例%d", i), "auto", "true", "rc=0")
		if aerr != nil {
			t.Fatal(aerr)
		}
		ids = append(ids, id)
	}
	const c5 = "ea2a9aa95c005d0da320a6cf1f49a6d9a6a5459b"
	insertLegacyRunEvent(t, stD, "2026-12-25T02:02:02.000000000Z", ids[17], c5, TestStatusPass, 0)
	insertLegacyRunEvent(t, stD, "2026-12-25T02:02:02.800000000Z", ids[18], c5, TestStatusPass, 0)
	insertLegacyRunEvent(t, stD, "2026-12-25T02:02:35.000000000Z", ids[19], c5, TestStatusPass, 0)
	insertLegacyRunEvent(t, stD, "2026-12-25T02:02:45.000000000Z", ids[0], c5, TestStatusPass, 0)
	for i := 1; i < 20; i++ {
		ts := time.Date(2026, 12, 25, 2, 2, 46+i, 0, time.UTC).Format("2006-01-02T15:04:05.000000000Z")
		insertLegacyRunEvent(t, stD, ts, ids[i], c5, TestStatusPass, 0)
	}
	insertLegacyRunEvent(t, stD, "2026-12-25T02:04:39.000000000Z", ids[0], c5, TestStatusPass, 0)
	for i := 1; i < 20; i++ {
		ts := time.Date(2026, 12, 25, 2, 4, 40+i, 0, time.UTC).Format("2006-01-02T15:04:05.000000000Z")
		insertLegacyRunEvent(t, stD, ts, ids[i], c5, TestStatusPass, 0)
	}
	pageD, err := ReadTracePage(stD.Path())
	if err != nil {
		t.Fatalf("ReadTracePage D: %v", err)
	}
	if len(pageD.Runs) != 3 {
		t.Fatalf("场景 D 轮次数=%d 期望 3: %+v", len(pageD.Runs), pageD.Runs)
	}
	gotSizes := []int{pageD.Runs[0].Total, pageD.Runs[1].Total, pageD.Runs[2].Total}
	if gotSizes[0] != 3 || gotSizes[1] != 20 || gotSizes[2] != 20 {
		t.Fatalf("场景 D 三轮规模=%v 期望 [3 20 20]", gotSizes)
	}

	// 场景 E：编号解析不出 → 退回「同一用例再次出现」（间隔 60 秒的不同 id 不拆，
	// 同 id 再现即拆）；间隔 >120 秒对不可解析编号同样切，见
	// destructive2_legacy_split_test.go「非标准编号间隔121秒切」。
	stE, _, _ := newTestStore(t)
	insertEventRaw(t, stE, "2026-12-25T04:00:00.000000000Z", "test_run", "weird-a", "weird-a", "leg:w1",
		`{"status":"pass","rc":0,"commit":"eee5555","output":""}`)
	insertEventRaw(t, stE, "2026-12-25T04:01:00.000000000Z", "test_run", "weird-b", "weird-b", "leg:w2",
		`{"status":"pass","rc":0,"commit":"eee5555","output":""}`)
	insertEventRaw(t, stE, "2026-12-25T04:02:00.000000000Z", "test_run", "weird-a", "weird-a", "leg:w3",
		`{"status":"pass","rc":0,"commit":"eee5555","output":""}`)
	pageE, err := ReadTracePage(stE.Path())
	if err != nil {
		t.Fatalf("ReadTracePage E: %v", err)
	}
	if len(pageE.Runs) != 2 || pageE.Runs[0].Total != 2 || pageE.Runs[1].Total != 1 {
		t.Fatalf("场景 E 非标准编号应退回同 id 重复切分: %+v", pageE.Runs)
	}
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// TestTraceCommitAllItems 提交标题含 REQ-019 与 REQ-020 → payload.items 两者
// 都有、item_id 仍取首个；旧事件无 items 时读层按 subject 重解析。
func TestTraceCommitAllItems(t *testing.T) {
	if got := AllItemIDs("fix: REQ-001 REQ-002 REQ-001 BUG-003"); strings.Join(got, ",") != "REQ-001,REQ-002,BUG-003" {
		t.Fatalf("AllItemIDs 去重/顺序不对: %v", got)
	}
	st, _, _ := newTestStore(t)
	r1, _ := st.AddReq("需求十九", "用户", "doing", "", "")
	r2, _ := st.AddReq("需求二十", "用户", "doing", "", "")
	if r1 != "REQ-001" || r2 != "REQ-002" {
		t.Fatalf("需求号异常: %s %s", r1, r2)
	}
	sha := "1111111111111111111111111111111111111111"
	if err := st.RecordCommit(sha, 1700000000, "fix: 双记号 REQ-001 REQ-002", "sess", []string{"a.go", "b.go"}); err != nil {
		t.Fatalf("RecordCommit: %v", err)
	}
	var itemID, payload string
	if err := st.db.QueryRow(`SELECT item_id,payload FROM events WHERE kind='commit' AND ref=?`, sha).Scan(&itemID, &payload); err != nil {
		t.Fatal(err)
	}
	if itemID != "REQ-001" {
		t.Fatalf("item_id=%q 期望首个记号 REQ-001", itemID)
	}
	var cp struct {
		Items []string `json:"items"`
		Files string   `json:"files"`
	}
	if err := json.Unmarshal([]byte(payload), &cp); err != nil {
		t.Fatal(err)
	}
	if strings.Join(cp.Items, ",") != "REQ-001,REQ-002" {
		t.Fatalf("payload.items=%v 期望两个记号", cp.Items)
	}
	// 旧事件（payload 无 items）→ 读层按 subject 重解析
	oldSHA := "2222222222222222222222222222222222222222"
	if _, err := st.db.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES(?,?,?,?,?,?,?,?)`, "2026-12-25T00:00:00.000000000Z", "commit", "REQ-001", "", "hook", oldSHA,
		"commit:"+oldSHA, `{"sha":"`+oldSHA+`","subject":"old: REQ-001 REQ-002","commit_unix":1,"files":""}`); err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Reqs) != 2 {
		t.Fatalf("reqs=%d", len(page.Reqs))
	}
	for _, row := range page.Reqs {
		if row.CommitCount != 2 {
			t.Fatalf("%s commit_count=%d 期望 2（新事件 items + 旧事件 subject 重解析）", row.ID, row.CommitCount)
		}
	}
}

// newV5Fixture 建一个「各表都有数据」的 v5 旧库（版本号可指定，用于制造
// 升级失败场景）；返回数据根/项目根/库路径。
func newV5Fixture(t *testing.T, version string) (string, string, string) {
	t.Helper()
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	raw, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(v5DDL); err != nil {
		t.Fatalf("建 v5 夹具: %v", err)
	}
	stmts := []string{
		`INSERT INTO meta(key,value) VALUES('schema_version','` + version + `'),('project_root','` + CanonicalRoot(root) + `'),('created_at','2026-12-01T00:00:00Z')`,
		`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at) VALUES
			('REQ-001','旧需求一','用户','delivered','交付A','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z'),
			('REQ-002','旧需求二','用户','doing','','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`,
		`INSERT INTO bugs(id,title,severity,found,status,detail,created_at,updated_at) VALUES
			('BUG-001','旧缺陷','P1','review','fixing','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`,
		`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload) VALUES
			('2026-12-01T00:00:00Z','item','REQ-001','','cli','REQ-001','item:REQ-001','{"op":"open","title":"旧需求一"}'),
			('2026-12-01T00:00:01Z','item','BUG-001','','cli','BUG-001','item:BUG-001','{"op":"open","title":"旧缺陷"}')`,
		`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at) VALUES
			('TC-001','REQ-001','旧自动用例','auto','true','rc=0','pass','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z'),
			('TC-002','REQ-002','旧人工用例','manual','','rc=0','pending','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`,
		`INSERT INTO snapshots(commit_sha,ts,state_json) VALUES('deadbeef','2026-12-01T00:00:00Z','{}')`,
		`INSERT INTO trace_intakes(ts,session_id,prompt,status,req_id,reminded,updated_at) VALUES
			('2026-12-01T00:00:00Z','s1','旧用户点一','open','',0,'2026-12-01T00:00:00Z'),
			('2026-12-01T00:00:01Z','s2','旧用户点二','dismissed','',0,'2026-12-01T00:00:01Z')`,
	}
	for _, q := range stmts {
		if _, err := raw.Exec(q); err != nil {
			raw.Close()
			t.Fatalf("填 v5 夹具: %v", err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir, root, dbPath
}

var v5Tables = []string{"reqs", "bugs", "events", "testcases", "snapshots", "trace_intakes"}

// v5RowCounts 只读统计旧表行数（迁移前后必须完全一致）。
func v5RowCounts(t *testing.T, dbPath string) map[string]int {
	t.Helper()
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("只读打开 %s: %v", dbPath, err)
	}
	defer db.Close()
	out := map[string]int{}
	for _, tbl := range v5Tables {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n); err != nil {
			t.Fatalf("统计 %s: %v", tbl, err)
		}
		out[tbl] = n
	}
	return out
}

// TestOpenExistingMigratesV5 旧库在 OpenExisting 路径上自动升级：版本=6、
// 新表新索引就位、各旧表行数原样、二次打开幂等；迁移失败不阻断打开。
func TestOpenExistingMigratesV5(t *testing.T) {
	dataDir, root, dbPath := newV5Fixture(t, "5")
	before := v5RowCounts(t, dbPath)
	wantCounts := map[string]int{"reqs": 2, "bugs": 1, "events": 2, "testcases": 2, "snapshots": 1, "trace_intakes": 2}
	for tbl, n := range wantCounts {
		if before[tbl] != n {
			t.Fatalf("夹具 %s 行数=%d 期望 %d（夹具应各表都有数据）", tbl, before[tbl], n)
		}
	}

	st, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("OpenExisting 旧库: %v", err)
	}
	if st.MigrateErr() != nil {
		st.Close()
		t.Fatalf("OpenExisting 迁移应成功，实得 MigrateErr=%v", st.MigrateErr())
	}
	if v, _ := st.MetaValue("schema_version"); v != "6" {
		st.Close()
		t.Fatalf("OpenExisting 迁移后 schema_version=%q 期望 6", v)
	}
	for _, name := range []string{"test_runs", "test_results", "idx_test_results_req", "idx_events_item"} {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name=?`, name).Scan(&n); err != nil || n != 1 {
			st.Close()
			t.Fatalf("迁移后缺 %s: n=%d err=%v", name, n, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	after := v5RowCounts(t, dbPath)
	for _, tbl := range v5Tables {
		if after[tbl] != before[tbl] {
			t.Fatalf("迁移改动了旧表 %s 行数: %d -> %d", tbl, before[tbl], after[tbl])
		}
	}

	// 二次打开幂等：版本仍 6、行数不变、无迁移错误
	st2, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("二次 OpenExisting: %v", err)
	}
	if st2.MigrateErr() != nil {
		st2.Close()
		t.Fatalf("二次打开 MigrateErr=%v 期望 nil", st2.MigrateErr())
	}
	if v, _ := st2.MetaValue("schema_version"); v != "6" {
		st2.Close()
		t.Fatalf("二次打开 schema_version=%q", v)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	again := v5RowCounts(t, dbPath)
	for _, tbl := range v5Tables {
		if again[tbl] != before[tbl] {
			t.Fatalf("二次打开改动了旧表 %s 行数: %d -> %d", tbl, before[tbl], again[tbl])
		}
	}
}

// TestOpenExistingMigrateFailure 迁移失败不阻断打开：仍返回可用库（可读旧
// 数据），MigrateErr 非空；库版本与旧表数据不被破坏。
func TestOpenExistingMigrateFailure(t *testing.T) {
	// schema_version=99 高于本 exe 支持版本 → migrateSchema 拒迁（跨平台确定失败）
	dataDir, root, dbPath := newV5Fixture(t, "99")
	st, err := OpenExisting(dataDir, root)
	if err != nil {
		t.Fatalf("迁移失败不应阻断 OpenExisting: %v", err)
	}
	defer st.Close()
	if st.MigrateErr() == nil {
		t.Fatal("高版本库 MigrateErr 应非空")
	}
	if !strings.Contains(st.MigrateErr().Error(), "schema_version") {
		t.Fatalf("MigrateErr 应说明 schema_version 问题: %v", st.MigrateErr())
	}
	req, gerr := st.GetReq("REQ-001")
	if gerr != nil || req == nil || req.Title != "旧需求一" {
		t.Fatalf("迁移失败后库仍应可读: req=%+v err=%v", req, gerr)
	}
	if v, _ := st.MetaValue("schema_version"); v != "99" {
		t.Fatalf("迁移失败不应改写 schema_version，实得 %q", v)
	}
	if n := v5RowCounts(t, dbPath)["reqs"]; n != 2 {
		t.Fatalf("迁移失败后旧表行数被改动: %d", n)
	}
}

// TestTraceRunZeroResultAnchor 零结果轮次（全人工）也写一条锚点 test_run
// 事件（item_id 空串、dedup=testrun:<run_id>），读层据此取到该轮 seq；
// 有结果的轮次不写锚点。
func TestTraceRunZeroResultAnchor(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTest(rid, "人工确认", "manual", "", "rc=0"); err != nil {
		t.Fatal(err)
	}
	runID := "run:anchor-test"
	oldTs := "2020-01-01T00:00:00.000000000Z"
	err = st.RecordTestRun(&TestRun{
		ID: runID, Ts: oldTs, Commit: "abc1234", Scope: RunScopeFull,
		Trigger: TriggerTest, Total: 1, Skipped: 1,
	})
	if err != nil {
		t.Fatalf("RecordTestRun 零结果轮次: %v", err)
	}
	rows, err := st.db.Query(`SELECT ts,item_id,source,dedup_key,payload FROM events WHERE kind='test_run'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type ev struct{ ts, itemID, source, dedup, payload string }
	var evs []ev
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.ts, &e.itemID, &e.source, &e.dedup, &e.payload); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("零结果轮次应恰有 1 条锚点事件，实得 %d", len(evs))
	}
	e := evs[0]
	if e.itemID != "" {
		t.Fatalf("锚点 item_id=%q 期望空串", e.itemID)
	}
	if e.dedup != "testrun:"+runID {
		t.Fatalf("锚点 dedup_key=%q 期望 testrun:%s", e.dedup, runID)
	}
	if e.source != TriggerTest {
		t.Fatalf("锚点 source=%q 期望 %s", e.source, TriggerTest)
	}
	if e.ts == oldTs {
		t.Fatalf("锚点 ts 应为入库时刻，不应等于轮次开始时间 %s", oldTs)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(e.payload), &p); err != nil {
		t.Fatalf("锚点 payload 非法: %v", err)
	}
	if p["run_id"] != runID || p["status"] != "" || p["commit"] != "abc1234" ||
		p["total"] != float64(1) || p["scope"] != RunScopeFull || p["trigger"] != TriggerTest {
		t.Fatalf("锚点 payload 字段不对: %v", p)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	found := false
	for _, r := range page.Runs {
		if r.ID == runID {
			found = true
		}
	}
	if !found {
		t.Fatalf("读层缺零结果轮次 %s: %+v", runID, page.Runs)
	}
	tl, err := ReadTraceTimeline(st.Path(), "", 30, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	seqOK := false
	for _, it := range tl.Items {
		if it.Kind == "test_run" && it.Seq > 0 {
			seqOK = true
		}
	}
	if !seqOK {
		t.Fatalf("零结果轮次时间线条目应带锚点事件 seq（>0），实得: %+v", tl.Items)
	}
}

// TestTraceRunTimestampAndSource 结果行 ts / testcases.last_run/updated_at
// 用入库时刻（不取轮次开始时间），事件 source 记本轮 trigger。
func TestTraceRunTimestampAndSource(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, _ := st.AddReq("需求一", "用户", "doing", "", "")
	t1, _ := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	oldTs := "2020-01-01T00:00:00.000000000Z"
	runID := "run:ts-test"
	err := st.RecordTestRun(&TestRun{
		ID: runID, Ts: oldTs, Commit: "c0ffee", Scope: RunScopeFull,
		Trigger: TriggerDeploy, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: t1, Status: TestStatusPass, RC: 0}},
	})
	if err != nil {
		t.Fatalf("RecordTestRun: %v", err)
	}
	var runTs string
	if err := st.db.QueryRow(`SELECT ts FROM test_runs WHERE id=?`, runID).Scan(&runTs); err != nil {
		t.Fatal(err)
	}
	if runTs != oldTs {
		t.Fatalf("test_runs.ts=%q 应保持轮次开始时间 %q", runTs, oldTs)
	}
	var resTs string
	if err := st.db.QueryRow(`SELECT ts FROM test_results WHERE run_id=? AND test_id=?`, runID, t1).Scan(&resTs); err != nil {
		t.Fatal(err)
	}
	if resTs == oldTs {
		t.Fatalf("结果行 ts 不应取轮次开始时间 %s", oldTs)
	}
	tc, _ := st.GetTest(t1)
	if tc.LastRun != resTs || tc.UpdatedAt != resTs {
		t.Fatalf("testcases.last_run=%q updated_at=%q 应等于入库时刻 %q", tc.LastRun, tc.UpdatedAt, resTs)
	}
	var evTs, evSource string
	if err := st.db.QueryRow(`SELECT ts,source FROM events WHERE kind='test_run' AND ref=?`, t1).Scan(&evTs, &evSource); err != nil {
		t.Fatal(err)
	}
	if evTs != resTs {
		t.Fatalf("事件 ts=%q 应等于入库时刻 %q", evTs, resTs)
	}
	if evSource != TriggerDeploy {
		t.Fatalf("事件 source=%q 期望本轮 trigger %q", evSource, TriggerDeploy)
	}
}
