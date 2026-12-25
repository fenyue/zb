package main

// REQ-019 评审修复 CLI 面测试（2026-12-25）：旧库经 --if-exists 自动升级、
// 迁移失败非零退出而验收门 fail-open、轮次入库失败分级退出码、计数口径。

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"zb/internal/ledger"
)

// v5CmdDDL 最小 v5 旧库夹具（与 internal/ledger/trace_run_test.go v5DDL 同形）。
const v5CmdDDL = `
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

// writeV5CmdFixture 写一个 v5 旧库（含 REQ-001/TC-001 自动用例）；version 可
// 指定（"99" 制造迁移失败）；返回库路径。
func writeV5CmdFixture(t *testing.T, dataDir, repo, version string, withAuto bool) string {
	t.Helper()
	if err := os.MkdirAll(ledger.Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := ledger.DBPath(dataDir, repo)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(v5CmdDDL); err != nil {
		t.Fatalf("建 v5 夹具: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO meta(key,value) VALUES('schema_version',?),('project_root',?),('created_at','2026-12-01T00:00:00Z')`,
		version, ledger.CanonicalRoot(repo)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at)
		VALUES('REQ-001','旧需求','用户','doing','','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES('2026-12-01T00:00:00Z','item','REQ-001','','cli','REQ-001','item:REQ-001','{"op":"open","title":"旧需求"}')`); err != nil {
		t.Fatal(err)
	}
	if withAuto {
		if _, err := db.Exec(`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at)
			VALUES('TC-001','REQ-001','旧自动用例','auto','echo ok','rc=0','pending','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

// traceRunCapture 同时捕获 stdout/stderr 的 cmdTrace 调用。
func traceRunCapture(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var rc int
	var out string
	errOut := captureStderr(t, func() {
		out = captureStdout(t, func() { rc = cmdTrace(args) })
	})
	return rc, out, errOut
}

// stubTraceExec 替换用例执行部件（沙箱/无 Git Bash 环境也能跑）。
func stubTraceExec(t *testing.T) {
	t.Helper()
	oldExec := traceExecFn
	traceExecFn = func(_ string, cmd string, _ time.Duration) (int, string, bool) {
		switch cmd {
		case "echo ok":
			return 0, "ok\n", false
		case "false":
			return 1, "", false
		}
		return 127, "unknown cmd", false
	}
	t.Cleanup(func() { traceExecFn = oldExec })
}

// TestTraceRunIfExistsMigratesV5 旧 v5 库走 --if-exists 路径自动升级，轮次
// 正常落库并回写 testcases 状态（修复前 OpenExisting 不迁移会静默丢轮次）。
func TestTraceRunIfExistsMigratesV5(t *testing.T) {
	stubTraceExec(t)
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	dbPath := writeV5CmdFixture(t, data, repo, "5", true)

	rc, out, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", repo, "--data", data)
	if rc != 0 {
		t.Fatalf("--if-exists 旧库升级后应 exit 0，实得 %d\nstdout=%s\nstderr=%s", rc, out, errOut)
	}
	if strings.Contains(errOut, "升级失败") {
		t.Fatalf("升级应成功，stderr=%s", errOut)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ver string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver); err != nil || ver != "6" {
		t.Fatalf("schema_version=%q err=%v 期望 6", ver, err)
	}
	var runs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM test_runs`).Scan(&runs); err != nil || runs != 1 {
		t.Fatalf("test_runs 行数=%d err=%v 期望 1", runs, err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM testcases WHERE id='TC-001'`).Scan(&status); err != nil || status != "pass" {
		t.Fatalf("testcases.status=%q err=%v 期望 pass（状态应回写）", status, err)
	}
}

// TestTraceRunMigrationFailure 迁移失败：trace run 明确报错并非零退出（不许
// 静默），验收门保持 fail-open 返回 0 且 stderr 一行提示。
func TestTraceRunMigrationFailure(t *testing.T) {
	stubTraceExec(t)
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	writeV5CmdFixture(t, data, repo, "99", true)

	rc, _, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", repo, "--data", data)
	if rc == 0 {
		t.Fatalf("迁移失败时 trace run 应非零退出，stderr=%s", errOut)
	}
	if !strings.Contains(errOut, "升级失败") || !strings.Contains(errOut, "本轮结果未入库") {
		t.Fatalf("trace run 应输出明确中文错误，stderr=%s", errOut)
	}
	var vOut, vErr bytes.Buffer
	if vrc := runTraceGateForVerify(data, repo, 30*time.Second, &vOut, &vErr); vrc != 0 {
		t.Fatalf("迁移失败时验收门应 fail-open 返回 0，实得 %d out=%s err=%s", vrc, vOut.String(), vErr.String())
	}
	if !strings.Contains(vErr.String(), "升级失败") {
		t.Fatalf("验收门应 stderr 一行提示迁移失败，err=%s", vErr.String())
	}
}

// TestTraceRunRecordFailureExitCodes 轮次入库失败三类退出语义：
// ① 有用例失败 → 2 且打印入库错误；② 全过但环境故障（缺表）→ 1 + 本轮结果
// 未入库；③ 已提交仅备份轮转失败 → 退出码不变（0）+ 单独一行提示。
func TestTraceRunRecordFailureExitCodes(t *testing.T) {
	stubTraceExec(t)
	setup := func(t *testing.T, cmd string) (repo, data string) {
		t.Helper()
		repo = expNewRepo(t)
		data = filepath.Join(t.TempDir(), "data")
		base := []string{"--dir", repo, "--data", data}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
			t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
		}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "用例一", "--cmd", cmd, "--expect", "rc=0"}, base...)...); rc != 0 {
			t.Fatalf("add-test rc=%d out=%s err=%s", rc, out, errOut)
		}
		return repo, data
	}
	dropTestRuns := func(t *testing.T, data, repo string) {
		t.Helper()
		db, err := sql.Open("sqlite", ledger.DBPath(data, repo))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`DROP TABLE test_runs`); err != nil {
			t.Fatalf("drop test_runs: %v", err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='test_runs'`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("drop 后 test_runs 仍在: n=%d err=%v", n, err)
		}
	}

	// ① 有失败用例 + 入库环境故障 → exit 2，且同时打印入库错误
	// （--if-exists 走 OpenExisting，不重跑建表 DDL，缺表故障才能暴露）
	repo, data := setup(t, "false")
	dropTestRuns(t, data, repo)
	rc, out, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", repo, "--data", data)
	if rc != 2 {
		t.Fatalf("含失败用例 rc=%d 期望 2（stdout=%s stderr=%s）", rc, out, errOut)
	}
	if !strings.Contains(errOut, "本轮结果未入库") {
		t.Fatalf("有失败用例时也应打印入库错误，stdout=%s stderr=%s", out, errOut)
	}

	// ② 用例全过但入库环境故障（缺 test_runs 表）→ exit 1
	repo, data = setup(t, "echo ok")
	dropTestRuns(t, data, repo)
	rc, out, errOut = traceRunCapture(t, "run", "--if-exists", "--dir", repo, "--data", data)
	if rc != 1 {
		t.Fatalf("全过但入库失败 rc=%d 期望 1（stdout=%s stderr=%s）", rc, out, errOut)
	}
	if !strings.Contains(errOut, "本轮结果未入库") {
		t.Fatalf("应明确提示本轮结果未入库，stdout=%s stderr=%s", out, errOut)
	}

	// ③ 已提交但备份轮转失败 → exit 0 + 单独一行提示
	repo, data = setup(t, "echo ok")
	bak3 := ledger.DBPath(data, repo) + ".bak3"
	_ = os.Remove(bak3)
	if err := os.MkdirAll(bak3, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bak3, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, _, errOut = traceRunCapture(t, "run", "--dir", repo, "--data", data)
	if rc != 0 {
		t.Fatalf("仅备份轮转失败 rc=%d 期望 0（stderr=%s）", rc, errOut)
	}
	if !strings.Contains(errOut, "已入库，备份轮转失败") {
		t.Fatalf("应单独提示已入库但备份轮转失败，stderr=%s", errOut)
	}
}

// TestTraceRunCountSemantics 计数口径：expect 解析失败计 fail 不计 skipped；
// total = pass + fail + skipped。
func TestTraceRunCountSemantics(t *testing.T) {
	stubTraceExec(t)
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	if rc, _, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
		t.Fatalf("add-req rc=%d err=%s", rc, errOut)
	}
	if rc, _, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "坏期望", "--cmd", "echo ok", "--expect", "bogus"}, base...)...); rc != 0 {
		t.Fatalf("add-test rc=%d err=%s", rc, errOut)
	}
	rc, _, _ := traceRunCapture(t, append([]string{"run"}, base...)...)
	if rc != 2 {
		t.Fatalf("解析失败应 exit 2，实得 %d", rc)
	}
	page, err := ledger.ReadTracePage(ledger.DBPath(data, repo))
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("轮次数=%d 期望 1", len(page.Runs))
	}
	r := page.Runs[0]
	if r.Total != 1 || r.Pass != 0 || r.Fail != 1 || r.Skipped != 0 {
		t.Fatalf("解析失败轮次计数不对: total=%d pass=%d fail=%d skipped=%d（期望 1/0/1/0）",
			r.Total, r.Pass, r.Fail, r.Skipped)
	}
}
