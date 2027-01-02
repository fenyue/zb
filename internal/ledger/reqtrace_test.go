package ledger

// 需求-用例追踪测试（task/2026-12-24-需求与用例追踪体系.md）：
//   - schema v4 建表与 v3 旧库迁移（数据保留、幂等）；
//   - 需求/用例登记与互查、校验门（auto 必须有 cmd、需求必须存在）；
//   - 运行结果回写与事件流、提交快照（显式 + commit hook 自动）、
//     前缀查提交、进度汇总与 Markdown 导出。
// 假根零真实环境（newTestStore / t.TempDir）。

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTraceSchemaAndMigration：新库 schema=4 且有 testcases/snapshots；
// v3 旧库（只有 reqs/bugs/events/meta）打开后迁移到 v4 且旧数据保留。
func TestTraceSchemaAndMigration(t *testing.T) {
	st, _, _ := newTestStore(t)
	if v, _ := st.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("新库 schema_version 应为 %s，实得 %q", schemaVersion, v)
	}
	if _, err := st.ListTests(""); err != nil {
		t.Fatalf("新库缺 testcases 表: %v", err)
	}
	if _, err := st.ListSnapshots(1); err != nil {
		t.Fatalf("新库缺 snapshots 表: %v", err)
	}

	// 构造 v3 旧库夹具：只有 reqs/bugs/events/meta，schema_version=3（独立假根）。
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	raw, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	v3ddl := `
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
`
	if _, err := raw.Exec(v3ddl); err != nil {
		t.Fatalf("建 v3 夹具: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO meta(key,value) VALUES('schema_version','3'),('project_root',?),('created_at','2026-12-01T00:00:00Z')`, CanonicalRoot(root)); err != nil {
		t.Fatalf("写 meta: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at) VALUES('REQ-001','旧需求','用户','delivered','','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatalf("写旧需求: %v", err)
	}
	raw.Close()

	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("Open 迁移: %v", err)
	}
	defer st2.Close()
	if v, _ := st2.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("迁移后 schema_version 应为 %s，实得 %q", schemaVersion, v)
	}
	req, err := st2.GetReq("REQ-001")
	if err != nil || req == nil || req.Title != "旧需求" {
		t.Fatalf("迁移后旧需求丢失: req=%+v err=%v", req, err)
	}
	if _, err := st2.AddTest("REQ-001", "旧需求用例", "auto", "true", "rc=0"); err != nil {
		t.Fatalf("迁移后 AddTest 失败: %v", err)
	}
}

// TestTraceAddReqTestAndList：需求/用例登记、互查与校验门。
func TestTraceAddReqTestAndList(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户原话", "doing", "", "背景")
	if err != nil || rid != "REQ-001" {
		t.Fatalf("AddReq: id=%s err=%v", rid, err)
	}
	tid, err := st.AddTest(rid, "用例一", "auto", "echo ok", "rc=0")
	if err != nil || tid != "TC-001" {
		t.Fatalf("AddTest: id=%s err=%v", tid, err)
	}
	mid, err := st.AddTest(rid, "人工确认", "manual", "", "")
	if err != nil || mid != "TC-002" {
		t.Fatalf("AddTest manual: id=%s err=%v", mid, err)
	}
	if _, err := st.AddTest("REQ-999", "孤儿", "auto", "true", "rc=0"); err == nil {
		t.Fatal("不存在的需求应拒绝建用例")
	}
	if _, err := st.AddTest(rid, "缺命令", "auto", "", "rc=0"); err == nil {
		t.Fatal("auto 用例缺 cmd 应拒绝")
	}
	tests, err := st.ListTests(rid)
	if err != nil || len(tests) != 2 {
		t.Fatalf("ListTests: len=%d err=%v", len(tests), err)
	}
	got, err := st.GetTest("tc-001")
	if err != nil || got == nil || got.ReqID != rid || got.Kind != "auto" || got.Status != "pending" {
		t.Fatalf("GetTest: %+v err=%v", got, err)
	}
	// 更新用例
	if changed, err := st.UpdateTest("TC-001", TestUpdate{Expect: `contains "ok"`, HasExpect: true}); err != nil || !changed {
		t.Fatalf("UpdateTest: changed=%v err=%v", changed, err)
	}
	got, _ = st.GetTest("TC-001")
	if got.Expect != `contains "ok"` {
		t.Fatalf("UpdateTest 未生效: %q", got.Expect)
	}
	// 事件流有 test 开项事件
	evs, err := st.Events(10, "TC-001")
	if err != nil || len(evs) == 0 {
		t.Fatalf("TC-001 事件流为空: %v", err)
	}
}

// TestTraceRunRecordAndSnapshot：运行结果回写、事件、提交快照与导出。
func TestTraceRunRecordAndSnapshot(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, _ := st.AddReq("需求一", "用户", "todo", "", "")
	tid, _ := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	if err := st.RecordTestRun(&TestRun{
		Commit: "abc1234", Scope: RunScopeFull, Trigger: TriggerCLI,
		Total: 1, Pass: 1, Results: []TestResult{{TestID: tid, Status: TestStatusPass, RC: 0, Output: "ok"}},
	}); err != nil {
		t.Fatalf("RecordTestRun: %v", err)
	}
	got, _ := st.GetTest(tid)
	if got.Status != "pass" || got.LastCommit != "abc1234" || got.LastRun == "" {
		t.Fatalf("结果未回写: %+v", got)
	}
	evs, _ := st.Events(20, tid)
	foundRun := false
	for _, e := range evs {
		if e.Kind == "test_run" {
			foundRun = true
		}
	}
	if !foundRun {
		t.Fatal("缺 test_run 事件")
	}
	if err := st.RecordTestRun(&TestRun{
		Results: []TestResult{{TestID: tid, Status: "nonsense"}},
	}); err == nil {
		t.Fatal("非法状态应拒绝")
	}

	// 显式快照 + 短 sha 前缀查询
	state, err := st.SnapshotState("abc1234deadbeef")
	if err != nil {
		t.Fatalf("SnapshotState: %v", err)
	}
	if state.Counts.Reqs != 1 || state.Counts.Tests != 1 || state.Counts.Pass != 1 || state.Counts.Covered != 1 {
		t.Fatalf("快照计数不对: %+v", state.Counts)
	}
	sn, err := st.GetSnapshot("abc1234")
	if err != nil || sn == nil || !strings.Contains(sn.StateJSON, "REQ-001") {
		t.Fatalf("前缀查快照失败: sn=%+v err=%v", sn, err)
	}
	if sn2, _ := st.GetSnapshot("ffffffff"); sn2 != nil {
		t.Fatal("不存在的提交应返回 nil")
	}

	// commit hook 自动快照
	if err := st.RecordCommit("deadbeef12345678", time.Now().Unix(), "REQ-001 提交", "sess", nil); err != nil {
		t.Fatalf("RecordCommit: %v", err)
	}
	if sn, _ := st.GetSnapshot("deadbeef"); sn == nil {
		t.Fatal("commit hook 未写快照")
	}

	// 汇总与导出
	sum, err := st.TraceSummary()
	if err != nil || sum.Reqs != 1 || sum.Covered != 1 || sum.Uncovered != 0 || sum.LastSnapshot == nil {
		t.Fatalf("TraceSummary: %+v err=%v", sum, err)
	}
	md, err := st.ExportTraceMarkdown()
	if err != nil {
		t.Fatalf("ExportTraceMarkdown: %v", err)
	}
	for _, want := range []string{"需求表", "用例表", "REQ-001", "TC-001", "提交状态快照"} {
		if !strings.Contains(md, want) {
			t.Fatalf("导出缺少 %q:\n%s", want, md)
		}
	}
}

// TestTraceIntake：用户点自动登记/过滤/去重/处理/忽略/Stop 提醒一次。
func TestTraceIntake(t *testing.T) {
	st, dataDir, root := newTestStore(t)
	for _, p := range []string{"", "好的", "/help", "嗯嗯", "ok"} {
		if _, ok, err := st.RecordIntake("s1", p); err != nil || ok {
			t.Fatalf("应跳过 %q: ok=%v err=%v", p, ok, err)
		}
	}
	id, ok, err := st.RecordIntake("s1", "把回归用例接到提交前自动卡住")
	if err != nil || !ok || id != 1 {
		t.Fatalf("RecordIntake: id=%d ok=%v err=%v", id, ok, err)
	}
	if _, ok2, _ := st.RecordIntake("s1", "把回归用例接到提交前自动卡住"); ok2 {
		t.Fatal("同会话 30 分钟内重复应去重")
	}
	if _, ok3, _ := st.RecordIntake("s2", "另一会话的新要求"); !ok3 {
		t.Fatal("另一会话应登记")
	}
	list, err := st.ListIntakes("open", 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListIntakes: len=%d err=%v", len(list), err)
	}
	it, _ := st.GetIntake(id)
	if it == nil || it.Status != "open" || it.ReqID != "" {
		t.Fatalf("GetIntake: %+v", it)
	}
	rid, _ := st.AddReq("回归门接入提交", "", "todo", "", "")
	if err := st.ProcessIntake(id, rid); err != nil {
		t.Fatalf("ProcessIntake: %v", err)
	}
	it, _ = st.GetIntake(id)
	if it.Status != "processed" || it.ReqID != rid {
		t.Fatalf("处理后: %+v", it)
	}
	if err := st.DismissIntake(2); err != nil {
		t.Fatalf("DismissIntake: %v", err)
	}
	if err := st.DismissIntake(999); err == nil {
		t.Fatal("不存在的用户点应报错")
	}
	// Stop 提醒：新增一条 open 点，取一次后不再返回（reminded=1）。
	id3, _, _ := st.RecordIntake("s1", "第三条用户点需要处理")
	got, err := TakeIntakeToRemind(dataDir, root, "s1")
	if err != nil || got == nil || got.ID != id3 {
		t.Fatalf("TakeIntakeToRemind: %+v err=%v", got, err)
	}
	if again, _ := TakeIntakeToRemind(dataDir, root, "s1"); again != nil {
		t.Fatalf("同一点不应重复提醒: %+v", again)
	}
	// TraceStatus 反映待处理点与覆盖
	ts, err := st.TraceStatus()
	if err != nil || ts.OpenIntakes != 1 || ts.Reqs != 1 || ts.Covered != 0 {
		t.Fatalf("TraceStatus: %+v err=%v", ts, err)
	}
}

// TestTraceGateState：回归门按用例新鲜度判定（REQ-036）：未跑/未记录指纹
// 拒绝；git 异常 fail-open 放行；门状态 meta 仅作展示不参与判定。
func TestTraceGateState(t *testing.T) {
	st, _, root := newTestStore(t)
	rid, _ := st.AddReq("门", "", "", "", "")
	tid, _ := st.AddTest(rid, "用例", "auto", "true", "rc=0")
	enforced, ok, reason := st.TraceGateVerdict(root)
	if !enforced || ok || !strings.Contains(reason, "未通过") {
		t.Fatalf("未跑用例应 enforced 且未通过: enforced=%v ok=%v reason=%q", enforced, ok, reason)
	}
	// 写通过门展示态不改变新鲜度判定（用例仍 pending）
	if err := st.SetTraceGate("fp", "pass", "", 1, 0); err != nil {
		t.Fatal(err)
	}
	enforced, ok, _ = st.TraceGateVerdict(root)
	if !enforced || ok {
		t.Fatalf("门展示态不应让未跑用例放行: enforced=%v ok=%v", enforced, ok)
	}
	// 用例标 pass 且记了指纹，但非 git 目录算不出当前指纹 → fail-open（不拦）
	if err := st.RecordTestRun(&TestRun{
		Scope: RunScopeAffected, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tid, ReqID: rid, Status: TestStatusPass, InputFP: "fp-x"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, uerr := st.UpdateTest(tid, TestUpdate{Impact: "work.txt", HasImpact: true}); uerr != nil {
		t.Fatal(uerr)
	}
	enforced, ok, _ = st.TraceGateVerdict(root)
	if enforced && !ok {
		t.Fatal("git 指纹失败时应 fail-open 放行")
	}
}

// TestTraceDataPath：确认追踪数据落在台账库同一文件（持久化，不依赖 repo 文件）。
func TestTraceDataPath(t *testing.T) {
	st, dataDir, root := newTestStore(t)
	rid, _ := st.AddReq("需求一", "", "", "", "")
	_, _ = st.AddTest(rid, "用例", "auto", "true", "rc=0")
	want := DBPath(dataDir, root)
	if st.Path() != want {
		t.Fatalf("库路径 %s != %s", st.Path(), want)
	}
	if _, err := os.Stat(filepath.Clean(want)); err != nil {
		t.Fatalf("库文件不存在: %v", err)
	}
}

// TestReadTraceDataWeb：Web 只读聚合（用例/用户点/快照/门）与旧库缺表容错。
func TestReadTraceDataWeb(t *testing.T) {
	st, dataDir, root := newTestStore(t)
	rid, _ := st.AddReq("展示", "", "", "", "")
	tid, err := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordIntake("sess-web", "后台能看吗"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTraceGate("fp", "pass", "abc123", 1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SnapshotState("abc123"); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	td, err := ReadTraceData(dbPath)
	if err != nil {
		t.Fatalf("ReadTraceData: %v", err)
	}
	if len(td.Tests) != 1 || td.Tests[0].ID != tid || td.Tests[0].ReqID != rid {
		t.Fatalf("tests 失真: %+v", td.Tests)
	}
	if len(td.Intakes) != 1 || td.Intakes[0].Status != "open" {
		t.Fatalf("intakes 失真: %+v", td.Intakes)
	}
	if len(td.Snapshots) != 1 || td.Snapshots[0].CommitSHA != "abc123" || td.Snapshots[0].Counts.Tests != 1 {
		t.Fatalf("snapshots 失真: %+v", td.Snapshots)
	}
	if td.Gate == nil || td.Gate.Status != "pass" || td.Gate.Pass != 1 {
		t.Fatalf("gate 失真: %+v", td.Gate)
	}
	// 旧库容错：缺三张追踪表时按空返回不报错
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"testcases", "trace_intakes", "snapshots"} {
		if _, err := st2.db.Exec(`DROP TABLE ` + tbl); err != nil {
			t.Fatalf("drop %s: %v", tbl, err)
		}
	}
	st2.Close()
	td2, err := ReadTraceData(dbPath)
	if err != nil {
		t.Fatalf("旧库缺表不应报错: %v", err)
	}
	if len(td2.Tests) != 0 || len(td2.Intakes) != 0 || len(td2.Snapshots) != 0 {
		t.Fatalf("旧库应空: %+v", td2)
	}
}
