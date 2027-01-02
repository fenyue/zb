package main

// REQ-019 敏感面破坏性测试第二轮（2026-12-25）：trace run 写失败回滚与分级
// 退出码、混合计数口径、零结果轮次锚点字段（全人工 / --only 指向不存在用例 /
// --only 只匹配人工）、慢用例时间戳口径、真实旧库拷贝（v3/v5）经 --if-exists
// 升级并落轮次、只读库行为、超时真实 bash 执行。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

const d2CmdRealLedgerDir = `E:\.zcode_data\db\ledger`

func d2CmdRealFile(t *testing.T, name string) string {
	t.Helper()
	dir := os.Getenv("ZB_REAL_LEDGER_DIR")
	if dir == "" {
		dir = d2CmdRealLedgerDir
	}
	p := filepath.Join(dir, name)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		t.Skipf("真实旧库 %s 不存在或不可读（仅本机验证真实升级；可设 ZB_REAL_LEDGER_DIR）", p)
	}
	return p
}

// d2CmdCopyRealDB 真实旧库只读拷贝到临时数据根并把 meta.project_root 改成
// 临时根（库名=新根 ProjectID）。
func d2CmdCopyRealDB(t *testing.T, name string, readOnly bool) (dataDir, root, dbPath string) {
	t.Helper()
	src := d2CmdRealFile(t, name)
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读真实旧库 %s: %v", src, err)
	}
	dataDir = t.TempDir()
	root = t.TempDir()
	if err := os.MkdirAll(ledger.Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath = ledger.DBPath(dataDir, root)
	if err := os.WriteFile(dbPath, raw, 0o644); err != nil {
		t.Fatalf("写临时拷贝: %v", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE meta SET value=? WHERE key='project_root'`, ledger.CanonicalRoot(root)); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if readOnly {
		if err := os.Chmod(dbPath, 0o444); err != nil {
			t.Fatalf("设只读属性: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dbPath, 0o666) })
	}
	return dataDir, root, dbPath
}

func d2CmdScalarStr(t *testing.T, dbPath, query string, args ...any) string {
	t.Helper()
	db, err := ledger.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	var s string
	if err := db.QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatalf("查询 %q: %v", query, err)
	}
	return s
}

func d2CmdScalarInt(t *testing.T, dbPath, query string, args ...any) int64 {
	t.Helper()
	db, err := ledger.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	var n int64
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("查询 %q: %v", query, err)
	}
	return n
}

func d2CmdFileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func d2DropTable(t *testing.T, dbPath, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
		t.Fatalf("DROP TABLE %s: %v", table, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name=?`, table).Scan(&n); err != nil || n != 0 {
		t.Fatalf("DROP 后 %s 仍在: n=%d err=%v", table, n, err)
	}
}

func d2AddReqAndTest(t *testing.T, repo, data string, extraTestArgs ...string) {
	t.Helper()
	base := []string{"--dir", repo, "--data", data}
	if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	args := append([]string{"add-test", "--req", "REQ-001"}, extraTestArgs...)
	if rc, out, errOut := traceRunCapture(t, append(args, base...)...); rc != 0 {
		t.Fatalf("add-test %v rc=%d out=%s err=%s", extraTestArgs, rc, out, errOut)
	}
}

// TestDestructive2TraceRunStorageFailureRollback 入库失败（缺 test_results 表）
// 三类语义：全过 exit 1、失败 exit 2、解析失败 exit 2；且单事务回滚不留半轮
// （test_runs 0 行、testcases 仍 pending）。
func TestDestructive2TraceRunStorageFailureRollback(t *testing.T) {
	stubTraceExec(t)
	cases := []struct {
		name      string
		cmd       string
		expect    string
		wantRC    int
		wantFailN int
	}{
		{"全过但缺test_results", "echo ok", "rc=0", 1, 0},
		{"失败且缺test_results", "false", "rc=0", 2, 1},
		{"解析失败且缺test_results", "echo ok", "bogus", 2, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := d2GitRepo(t)
			data := filepath.Join(t.TempDir(), "data")
			d2AddReqAndTest(t, repo, data, "--title", "用例一", "--cmd", tc.cmd, "--expect", tc.expect)
			dbPath := ledger.DBPath(data, repo)
			d2DropTable(t, dbPath, "test_results")
			rc, out, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", repo, "--data", data)
			if rc != tc.wantRC {
				t.Errorf("[FINDING-P1] %s: rc=%d 期望 %d（stdout=%s stderr=%s）", tc.name, rc, tc.wantRC, out, errOut)
			}
			if !strings.Contains(errOut, "本轮结果未入库") {
				t.Errorf("%s: stderr 应明确「本轮结果未入库」，实得 %q", tc.name, errOut)
			}
			if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM test_runs`); n != 0 {
				t.Errorf("[FINDING-P1] %s: 入库失败后 test_runs 残留 %d 行（应整轮回滚）", tc.name, n)
			}
			if st := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id='TC-001'`); st != "pending" {
				t.Errorf("[FINDING-P1] %s: 回滚后 testcases.status=%q 期望 pending（不得留半轮最新态）", tc.name, st)
			}
			if lr := d2CmdScalarStr(t, dbPath, `SELECT last_run FROM testcases WHERE id='TC-001'`); lr != "" {
				t.Errorf("%s: 回滚后 testcases.last_run=%q 期望空", tc.name, lr)
			}
			if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM events WHERE kind='test_run'`); n != 0 {
				t.Errorf("%s: 回滚后不应残留 test_run 事件，实得 %d", tc.name, n)
			}
		})
	}
}

// TestDestructive2TraceRunCountMixed 混合用例计数：total 恒等于
// pass+fail+skipped（通过 / 失败 / 判定条件解析失败 / 人工 / --only 筛掉）。
func TestDestructive2TraceRunCountMixed(t *testing.T) {
	stubTraceExec(t)
	repo := d2GitRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	addTest := func(args ...string) {
		t.Helper()
		if rc, out, errOut := traceRunCapture(t, append(append([]string{"add-test", "--req", "REQ-001"}, args...), base...)...); rc != 0 {
			t.Fatalf("add-test %v rc=%d out=%s err=%s", args, rc, out, errOut)
		}
	}
	addTest("--title", "通过", "--cmd", "echo ok", "--expect", "rc=0")   // TC-001 pass
	addTest("--title", "失败", "--cmd", "false", "--expect", "rc=0")     // TC-002 fail
	addTest("--title", "坏期望", "--cmd", "echo ok", "--expect", "bogus") // TC-003 解析失败=fail
	addTest("--title", "人工", "--kind", "manual")                       // TC-004 manual=skipped
	addTest("--title", "被筛掉", "--cmd", "echo ok", "--expect", "rc=0")  // TC-005 --only 筛掉=skipped

	rc, out, errOut := traceRunCapture(t, append([]string{"run", "--only", "TC-001,TC-002,TC-003,TC-004"}, base...)...)
	if rc != 2 {
		t.Fatalf("混合（含失败/解析失败）应 exit 2，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
	}
	page, err := ledger.ReadTracePage(ledger.DBPath(data, repo))
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("runs=%d 期望 1", len(page.Runs))
	}
	r := page.Runs[0]
	want := struct{ total, pass, fail, skipped int }{5, 1, 2, 2}
	if r.Total != want.total || r.Pass != want.pass || r.Fail != want.fail || r.Skipped != want.skipped {
		t.Errorf("[FINDING-P1] 混合计数 total=%d pass=%d fail=%d skipped=%d 期望 %d/%d/%d/%d",
			r.Total, r.Pass, r.Fail, r.Skipped, want.total, want.pass, want.fail, want.skipped)
	}
	if r.Total != r.Pass+r.Fail+r.Skipped {
		t.Errorf("计数不变量破坏: total=%d != pass+fail+skipped=%d", r.Total, r.Pass+r.Fail+r.Skipped)
	}
	if r.Scope != ledger.RunScopeOnly || r.ScopeID != "TC-001,TC-002,TC-003,TC-004" {
		t.Errorf("scope=%q scope_id=%q 期望 only / TC-001,TC-002,TC-003,TC-004", r.Scope, r.ScopeID)
	}
	if len(page.Results) != 3 {
		t.Errorf("结果行=%d 期望 3（pass+fail+解析失败，不含 manual/筛掉）: %+v", len(page.Results), page.Results)
	}
	gotStatus := map[string]string{}
	for _, res := range page.Results {
		gotStatus[res.TestID] = res.Status
	}
	if gotStatus["TC-001"] != "pass" || gotStatus["TC-002"] != "fail" || gotStatus["TC-003"] != "fail" {
		t.Errorf("结果状态不符: %v", gotStatus)
	}
	if _, ok := gotStatus["TC-004"]; ok {
		t.Errorf("人工用例不应有结果行: %v", gotStatus)
	}
	if _, ok := gotStatus["TC-005"]; ok {
		t.Errorf("--only 筛掉用例不应有结果行: %v", gotStatus)
	}
	dbPath := ledger.DBPath(data, repo)
	if row := d2CmdScalarStr(t, dbPath, `SELECT status||'|'||CAST(rc AS TEXT)||'|'||output FROM test_results WHERE test_id='TC-003'`); !strings.HasPrefix(row, "fail|-1|") || !strings.Contains(row, "expect 解析失败") {
		t.Errorf("解析失败结果行=%q 期望 fail|-1|含 expect 解析失败", row)
	}
	for id, wantStatus := range map[string]string{"TC-001": "pass", "TC-002": "fail", "TC-003": "fail", "TC-004": "pending", "TC-005": "pending"} {
		if got := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id=?`, id); got != wantStatus {
			t.Errorf("testcases %s status=%q 期望 %q", id, got, wantStatus)
		}
	}
}

// TestDestructive2TraceRunAnchorFields 零结果轮次锚点字段与时间线接线：
// ①仅人工用例全量 run（exit 0）；②--only 指向不存在用例（auto+manual 全被筛，
// exit 2）；③--only 只匹配人工用例（exit 2）。
func TestDestructive2TraceRunAnchorFields(t *testing.T) {
	stubTraceExec(t)

	checkAnchor := func(t *testing.T, repo, data string, wantTotal, wantSkipped int, wantScope, wantScopeID string) (runID string, anchorSeq int64) {
		t.Helper()
		dbPath := ledger.DBPath(data, repo)
		head, _, _, err := ledger.GitHead(repo, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		runID = d2CmdScalarStr(t, dbPath, `SELECT id FROM test_runs`)
		var runTs, commit, scope, scopeID, trigger string
		var total, pass, fail, skipped int
		db, err := ledger.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		err = db.QueryRow(`SELECT ts,"commit",scope,scope_id,trigger,total,pass,fail,skipped FROM test_runs WHERE id=?`, runID).
			Scan(&runTs, &commit, &scope, &scopeID, &trigger, &total, &pass, &fail, &skipped)
		db.Close()
		if err != nil {
			t.Fatalf("读 test_runs: %v", err)
		}
		if total != wantTotal || pass != 0 || fail != 0 || skipped != wantSkipped {
			t.Errorf("test_runs 计数 total=%d pass=%d fail=%d skipped=%d 期望 %d/0/0/%d", total, pass, fail, skipped, wantTotal, wantSkipped)
		}
		if scope != wantScope || scopeID != wantScopeID || trigger != "cli" {
			t.Errorf("test_runs scope=%q scope_id=%q trigger=%q 期望 %q/%q/cli", scope, scopeID, trigger, wantScope, wantScopeID)
		}
		if commit != head {
			t.Errorf("test_runs.commit=%q 期望 HEAD=%q", commit, head)
		}
		// 锚点事件：唯一一条 kind=test_run，item_id 空串，dedup=testrun:<run_id>
		var seq int64
		var itemID, dedup, source, payload, evTs string
		db, err = ledger.OpenReadOnly(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		err = db.QueryRow(`SELECT seq,item_id,dedup_key,source,payload,ts FROM events WHERE kind='test_run'`).
			Scan(&seq, &itemID, &dedup, &source, &payload, &evTs)
		db.Close()
		if err != nil {
			t.Fatalf("读锚点事件（应恰 1 条）: %v", err)
		}
		if itemID != "" {
			t.Errorf("锚点 item_id=%q 期望空串", itemID)
		}
		if dedup != "testrun:"+runID {
			t.Errorf("锚点 dedup=%q 期望 testrun:%s", dedup, runID)
		}
		if source != "cli" {
			t.Errorf("锚点 source=%q 期望 cli（trigger）", source)
		}
		var p struct {
			RunID   string `json:"run_id"`
			Status  string `json:"status"`
			Commit  string `json:"commit"`
			Total   int    `json:"total"`
			Scope   string `json:"scope"`
			Trigger string `json:"trigger"`
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			t.Fatalf("锚点 payload 非法: %v (%q)", err, payload)
		}
		if p.RunID != runID || p.Status != "" || p.Commit != head || p.Total != wantTotal || p.Scope != wantScope || p.Trigger != "cli" {
			t.Errorf("锚点 payload 字段不符: %+v（期望 run_id=%s total=%d scope=%s trigger=cli）", p, runID, wantTotal, wantScope)
		}
		if _, perr := time.Parse(time.RFC3339, evTs); perr != nil {
			t.Errorf("锚点 ts 非 RFC3339: %q (%v)", evTs, perr)
		}
		if _, perr := time.Parse(time.RFC3339, runTs); perr != nil {
			t.Errorf("test_runs.ts 非 RFC3339: %q (%v)", runTs, perr)
		}
		// 读层：轮次表 1 行、无结果行；时间线条目 seq=锚点 seq，无 ItemIDs
		page, err := ledger.ReadTracePage(dbPath)
		if err != nil {
			t.Fatalf("ReadTracePage: %v", err)
		}
		if len(page.Runs) != 1 || len(page.Results) != 0 {
			t.Fatalf("读层 runs=%d results=%d 期望 1/0", len(page.Runs), len(page.Results))
		}
		if page.Runs[0].ID != runID || page.Runs[0].Total != wantTotal || page.Runs[0].Skipped != wantSkipped {
			t.Errorf("读层轮次字段不符: %+v", page.Runs[0])
		}
		tl, err := ledger.ReadTraceTimeline(dbPath, "", 50, 0, "")
		if err != nil {
			t.Fatalf("ReadTraceTimeline: %v", err)
		}
		var tlItem *ledger.TraceTimelineItem
		for i := range tl.Items {
			if tl.Items[i].Kind == "test_run" {
				tlItem = &tl.Items[i]
			}
		}
		if tlItem == nil {
			t.Fatalf("时间线缺 test_run 条目: %+v", tl.Items)
		}
		if tlItem.Seq != seq {
			t.Errorf("时间线轮次 seq=%d 期望锚点事件 seq=%d", tlItem.Seq, seq)
		}
		if tlItem.ItemID != "" || len(tlItem.ItemIDs) != 0 {
			t.Errorf("零结果轮次时间线不应挂条目: ItemID=%q ItemIDs=%v", tlItem.ItemID, tlItem.ItemIDs)
		}
		if tlItem.Text != "第 1 轮 0/0 通过（手动）" {
			t.Errorf("零结果轮次时间线正文=%q", tlItem.Text)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM test_results`); n != 0 {
			t.Errorf("test_results 行数=%d 期望 0", n)
		}
		// 人工/被筛用例保持 pending 且 last_run 空
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM testcases WHERE last_run<>''`); n != 0 {
			t.Errorf("被跳过用例不应更新 last_run，实得有 %d 条", n)
		}
		return runID, seq
	}

	t.Run("仅人工用例全量run", func(t *testing.T) {
		repo := d2GitRepo(t)
		data := filepath.Join(t.TempDir(), "data")
		base := []string{"--dir", repo, "--data", data}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
			t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
		}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "人工确认", "--kind", "manual"}, base...)...); rc != 0 {
			t.Fatalf("add-test rc=%d out=%s err=%s", rc, out, errOut)
		}
		rc, out, errOut := traceRunCapture(t, append([]string{"run", "--full"}, base...)...)
		if rc != 0 {
			t.Fatalf("仅人工用例全量 run 应 exit 0，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if !strings.Contains(out, "MANUAL TC-001") || !strings.Contains(out, "无 auto 用例") {
			t.Errorf("输出缺人工/无 auto 用例提示:\n%s", out)
		}
		checkAnchor(t, repo, data, 1, 1, ledger.RunScopeFull, "")
	})

	t.Run("only指向不存在用例", func(t *testing.T) {
		repo := d2GitRepo(t)
		data := filepath.Join(t.TempDir(), "data")
		base := []string{"--dir", repo, "--data", data}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
			t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
		}
		for _, args := range [][]string{
			{"add-test", "--req", "REQ-001", "--title", "自动", "--cmd", "echo ok", "--expect", "rc=0"},
			{"add-test", "--req", "REQ-001", "--title", "人工", "--kind", "manual"},
		} {
			if rc, out, errOut := traceRunCapture(t, append(args, base...)...); rc != 0 {
				t.Fatalf("%v rc=%d out=%s err=%s", args, rc, out, errOut)
			}
		}
		rc, out, errOut := traceRunCapture(t, append([]string{"run", "--only", "TC-999"}, base...)...)
		if rc != 2 {
			t.Errorf("[FINDING-P2] --only 指向不存在用例且有 auto+manual 应 exit 2，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if !strings.Contains(errOut, "没有匹配的可执行 auto 用例") {
			t.Errorf("stderr 应为没有匹配的可执行 auto 用例，实得 %q", errOut)
		}
		checkAnchor(t, repo, data, 2, 2, ledger.RunScopeOnly, "")
	})

	t.Run("only只匹配人工用例", func(t *testing.T) {
		repo := d2GitRepo(t)
		data := filepath.Join(t.TempDir(), "data")
		base := []string{"--dir", repo, "--data", data}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
			t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
		}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "人工", "--kind", "manual"}, base...)...); rc != 0 {
			t.Fatalf("add-test rc=%d out=%s err=%s", rc, out, errOut)
		}
		rc, out, errOut := traceRunCapture(t, append([]string{"run", "--only", "TC-001"}, base...)...)
		if rc != 2 {
			t.Errorf("--only 只匹配人工用例应 exit 2，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if !strings.Contains(errOut, "没有匹配的可执行 auto 用例") {
			t.Errorf("stderr 应为没有匹配的可执行 auto 用例，实得 %q", errOut)
		}
		checkAnchor(t, repo, data, 1, 1, ledger.RunScopeOnly, "TC-001")
	})
}

// TestDestructive2TraceRunSlowTimestamps 慢用例（执行 2 秒）：test_runs.ts=开始
// 时刻；test_results.ts / test_run 事件 ts / testcases.last_run=入库时刻，
// 两者相差 ≥1 秒。
func TestDestructive2TraceRunSlowTimestamps(t *testing.T) {
	oldExec := traceExecFn
	traceExecFn = func(_ string, _ string, _ time.Duration) (int, string, bool) {
		time.Sleep(2 * time.Second)
		return 0, "ok\n", false
	}
	t.Cleanup(func() { traceExecFn = oldExec })

	repo := d2GitRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	if rc, out, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "慢用例", "--cmd", "sleep 2", "--expect", "rc=0"}, base...)...); rc != 0 {
		t.Fatalf("add-test rc=%d out=%s err=%s", rc, out, errOut)
	}
	startBefore := time.Now()
	rc, out, errOut := traceRunCapture(t, append([]string{"run"}, base...)...)
	if rc != 0 {
		t.Fatalf("慢用例应通过 exit 0，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
	}
	if time.Since(startBefore) < 2*time.Second {
		t.Errorf("慢用例未真正等待 2 秒（%v），夹具失效", time.Since(startBefore))
	}
	dbPath := ledger.DBPath(data, repo)
	head, _, _, err := ledger.GitHead(repo, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	runID := d2CmdScalarStr(t, dbPath, `SELECT id FROM test_runs`)
	runTsStr := d2CmdScalarStr(t, dbPath, `SELECT ts FROM test_runs WHERE id=?`, runID)
	resTsStr := d2CmdScalarStr(t, dbPath, `SELECT ts FROM test_results WHERE run_id=? AND test_id='TC-001'`, runID)
	evTsStr := d2CmdScalarStr(t, dbPath, `SELECT ts FROM events WHERE kind='test_run' AND item_id='TC-001'`)
	lastRun := d2CmdScalarStr(t, dbPath, `SELECT last_run FROM testcases WHERE id='TC-001'`)
	updatedAt := d2CmdScalarStr(t, dbPath, `SELECT updated_at FROM testcases WHERE id='TC-001'`)
	lastCommit := d2CmdScalarStr(t, dbPath, `SELECT last_commit FROM testcases WHERE id='TC-001'`)
	parse := func(name, s string) time.Time {
		t.Helper()
		tt, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatalf("%s 非 RFC3339: %q (%v)", name, s, err)
		}
		return tt
	}
	runTs := parse("test_runs.ts", runTsStr)
	resTs := parse("test_results.ts", resTsStr)
	evTs := parse("event.ts", evTsStr)
	lastRunTs := parse("testcases.last_run", lastRun)
	updatedTs := parse("testcases.updated_at", updatedAt)
	if d := resTs.Sub(runTs); d < time.Second {
		t.Errorf("[FINDING-P1] 2 秒慢用例下 test_results.ts 早于 test_runs.ts 不足 1 秒: run=%s result=%s diff=%v（期望结果行=入库时刻）", runTsStr, resTsStr, d)
	}
	if evTs != resTs {
		t.Errorf("test_run 事件 ts=%s 期望等于结果行 ts=%s", evTsStr, resTsStr)
	}
	if !lastRunTs.Equal(resTs) {
		t.Errorf("[FINDING-P1] testcases.last_run=%s 期望等于入库时刻（结果行 ts）%s", lastRun, resTsStr)
	}
	if !updatedTs.Equal(resTs) {
		t.Errorf("testcases.updated_at=%s 期望等于入库时刻 %s", updatedAt, resTsStr)
	}
	if lastCommit != head {
		t.Errorf("testcases.last_commit=%q 期望 HEAD=%q", lastCommit, head)
	}
	if runTs.Before(startBefore.Add(-2 * time.Second)) {
		t.Errorf("test_runs.ts=%s 过早（开始前 %v 采集）", runTsStr, startBefore)
	}
	resDur := d2CmdScalarInt(t, dbPath, `SELECT duration_ms FROM test_results WHERE test_id='TC-001'`)
	runDur := d2CmdScalarInt(t, dbPath, `SELECT duration_ms FROM test_runs`)
	if resDur < 1500 || runDur < 1500 {
		t.Errorf("duration_ms 异常: result=%d run=%d 期望均 ≥1500", resDur, runDur)
	}
	var payload string
	db, err := ledger.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT payload FROM events WHERE kind='test_run' AND item_id='TC-001'`).Scan(&payload); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	var p struct {
		Status     string `json:"status"`
		Commit     string `json:"commit"`
		RunID      string `json:"run_id"`
		DurationMs int64  `json:"duration_ms"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		t.Fatalf("test_run payload 非法: %v", err)
	}
	if p.Status != "pass" || p.Commit != head || p.RunID != runID || p.DurationMs < 1500 {
		t.Errorf("test_run payload 字段不符: %+v（期望 pass/commit=%s/run_id=%s/duration≥1500）", p, head, runID)
	}
}

// TestDestructive2TraceRunTimeoutJudgeStub 超时判定（假 exec 返回 traceExec
// 超时契约：rc=124、输出含 [timeout]、timedOut=true）：contains "ok" 与
// rc=124 两种期望都判失败、exit 2、test_results.status=fail。
func TestDestructive2TraceRunTimeoutJudgeStub(t *testing.T) {
	oldExec := traceExecFn
	traceExecFn = func(_ string, cmd string, _ time.Duration) (int, string, bool) {
		switch cmd {
		case `echo ok; sleep 3`:
			return 124, "ok\n[timeout]", true
		case `sleep 3`:
			return 124, "\n[timeout]", true
		}
		return 127, "unknown cmd", false
	}
	t.Cleanup(func() { traceExecFn = oldExec })
	repo := d2GitRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	for _, args := range [][]string{
		{"add-test", "--req", "REQ-001", "--title", "超时但含ok", "--cmd", `echo ok; sleep 3`, "--expect", `contains "ok"`},
		{"add-test", "--req", "REQ-001", "--title", "超时expect124", "--cmd", `sleep 3`, "--expect", "rc=124"},
	} {
		if rc, out, errOut := traceRunCapture(t, append(args, base...)...); rc != 0 {
			t.Fatalf("%v rc=%d out=%s err=%s", args, rc, out, errOut)
		}
	}
	rc, out, errOut := traceRunCapture(t, append([]string{"run", "--timeout", "1s"}, base...)...)
	if rc != 2 {
		t.Errorf("[FINDING-P1] 超时用例（contains ok 与 rc=124 两种期望）应一律判失败 exit 2，实得 %d\nstdout=%s\nstderr=%s", rc, out, errOut)
	}
	if n := strings.Count(out, "执行超时（rc=124）"); n != 2 {
		t.Errorf("输出应有 2 条「执行超时（rc=124）」失败原因（含 rc=124 显式期望也不放行），实得 %d:\n%s", n, out)
	}
	page, err := ledger.ReadTracePage(ledger.DBPath(data, repo))
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("runs=%d 期望 1", len(page.Runs))
	}
	r := page.Runs[0]
	if r.Total != 2 || r.Pass != 0 || r.Fail != 2 || r.Skipped != 0 {
		t.Errorf("超时轮次计数 total=%d pass=%d fail=%d skipped=%d 期望 2/0/2/0", r.Total, r.Pass, r.Fail, r.Skipped)
	}
	dbPath := ledger.DBPath(data, repo)
	for _, id := range []string{"TC-001", "TC-002"} {
		row := d2CmdScalarStr(t, dbPath, `SELECT status||'|'||CAST(rc AS TEXT)||'|'||output FROM test_results WHERE test_id=?`, id)
		if !strings.HasPrefix(row, "fail|124|") || !strings.Contains(row, "[timeout]") {
			t.Errorf("%s 结果行=%q 期望 fail|124|含 [timeout]", id, row)
		}
		if st := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id=?`, id); st != "fail" {
			t.Errorf("testcases %s status=%q 期望 fail", id, st)
		}
	}
}

// TestDestructive2TraceRunTimeoutReal 真实 traceExec（bash -c）执行 `sleep 3`
// + `--timeout 1s`：contains "ok" 与 rc=124 两种期望都判失败、exit 2、
// test_results.status=fail、rc=124、输出带 [timeout]。
// 受限沙箱无法启动 Git Bash（0xC0000142）时跳过并在报告列为覆盖缺口；
// 判定逻辑由 TestDestructive2TraceRunTimeoutJudgeStub 恒覆盖。
func TestDestructive2TraceRunTimeoutReal(t *testing.T) {
	if rc, out, timedOut := traceExec(t.TempDir(), "true", 5*time.Second); rc != 0 || timedOut {
		t.Skipf("当前环境无法真实启动 Git Bash（traceExec 探针 rc=%d timedOut=%v out=%q，受限沙箱已知 0xC0000142）；真实 --timeout 1s + sleep 3 用例需在可运行 bash 的环境执行", rc, timedOut, out)
	}
	oldExec := traceExecFn
	traceExecFn = traceExec // 生产真实执行部件
	t.Cleanup(func() { traceExecFn = oldExec })
	repo := d2GitRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	for _, args := range [][]string{
		{"add-test", "--req", "REQ-001", "--title", "超时但含ok", "--cmd", `echo ok; sleep 3`, "--expect", `contains "ok"`},
		{"add-test", "--req", "REQ-001", "--title", "超时expect124", "--cmd", `sleep 3`, "--expect", "rc=124"},
	} {
		if rc, out, errOut := traceRunCapture(t, append(args, base...)...); rc != 0 {
			t.Fatalf("%v rc=%d out=%s err=%s", args, rc, out, errOut)
		}
	}
	start := time.Now()
	rc, out, errOut := traceRunCapture(t, append([]string{"run", "--timeout", "1s"}, base...)...)
	elapsed := time.Since(start)
	if rc != 2 {
		t.Errorf("[FINDING-P1] 超时用例应一律判失败 exit 2，实得 %d（耗时 %v）\nstdout=%s\nstderr=%s", rc, elapsed, out, errOut)
	}
	if elapsed > 25*time.Second {
		t.Errorf("超时用例耗时 %v 过长（两条 1s 超时 + 杀进程树应远小于 25s）", elapsed)
	}
	page, err := ledger.ReadTracePage(ledger.DBPath(data, repo))
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("runs=%d 期望 1", len(page.Runs))
	}
	r := page.Runs[0]
	if r.Total != 2 || r.Pass != 0 || r.Fail != 2 || r.Skipped != 0 {
		t.Errorf("[FINDING-P1] 超时轮次计数 total=%d pass=%d fail=%d skipped=%d 期望 2/0/2/0", r.Total, r.Pass, r.Fail, r.Skipped)
	}
	dbPath := ledger.DBPath(data, repo)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT test_id,status,rc,output,duration_ms FROM test_results ORDER BY test_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, status, output string
		var rcode int
		var dur int64
		if err := rows.Scan(&id, &status, &rcode, &output, &dur); err != nil {
			t.Fatal(err)
		}
		n++
		if status != "fail" {
			t.Errorf("%s status=%q 期望 fail（超时一律失败）", id, status)
		}
		if rcode != 124 {
			t.Errorf("%s rc=%d 期望 124", id, rcode)
		}
		if !strings.Contains(output, "[timeout]") {
			t.Errorf("%s 输出缺 [timeout] 标记: %q", id, output)
		}
		if dur < 800 {
			t.Errorf("%s duration_ms=%d 期望接近 1000（--timeout 1s）", id, dur)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("test_results 行数=%d 期望 2", n)
	}
	for _, id := range []string{"TC-001", "TC-002"} {
		if st := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id=?`, id); st != "fail" {
			t.Errorf("testcases %s status=%q 期望 fail", id, st)
		}
	}
}

// TestDestructive2TraceRunRealCopiesCLI 真实 v5/v3 库拷贝经 --if-exists 升级并
// 落轮次（v5 带预置 auto 用例一轮落库；v3 升级后登记再落轮次）。
func TestDestructive2TraceRunRealCopiesCLI(t *testing.T) {
	stubTraceExec(t)

	t.Run("v5拷贝_升级并落轮次", func(t *testing.T) {
		data, root, dbPath := d2CmdCopyRealDB(t, "63a0a0ac7c9d.db", false)
		if v := d2CmdScalarStr(t, dbPath, `SELECT value FROM meta WHERE key='schema_version'`); v != "5" {
			t.Fatalf("真实 v5 拷贝版本=%q 期望 5", v)
		}
		eventsBefore := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM events`)
		intakesBefore := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM trace_intakes`)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at)
			VALUES('REQ-001','真实旧库需求','用户','doing','','','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at)
			VALUES('TC-001','REQ-001','真实旧库用例','auto','echo ok','rc=0','pending','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()

		rc, out, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", root, "--data", data)
		if rc != 0 {
			t.Fatalf("真实 v5 拷贝 --if-exists 应 exit 0，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if v := d2CmdScalarStr(t, dbPath, `SELECT value FROM meta WHERE key='schema_version'`); v != "7" {
			t.Errorf("升级后版本=%q 期望 7", v)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM test_runs`); n != 1 {
			t.Errorf("test_runs 行数=%d 期望 1", n)
		}
		if row := d2CmdScalarStr(t, dbPath, `SELECT total||'/'||pass||'/'||fail||'/'||skipped||'/'||trigger FROM test_runs`); row != "1/1/0/0/cli" {
			t.Errorf("test_runs total/pass/fail/skipped/trigger=%q 期望 1/1/0/0/cli", row)
		}
		if st := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id='TC-001'`); st != "pass" {
			t.Errorf("testcases.status=%q 期望 pass", st)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM trace_intakes`); n != intakesBefore {
			t.Errorf("trace_intakes 行数 %d→%d 被迁移改动", intakesBefore, n)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM events`); n != eventsBefore+1 {
			t.Errorf("events 行数=%d 期望旧 %d + 1 条 test_run 事件 = %d", n, eventsBefore, eventsBefore+1)
		}
	})

	t.Run("v3拷贝_升级后登记再落轮次", func(t *testing.T) {
		data, root, dbPath := d2CmdCopyRealDB(t, "ce8321e971a4.db", false)
		if v := d2CmdScalarStr(t, dbPath, `SELECT value FROM meta WHERE key='schema_version'`); v != "3" {
			t.Fatalf("真实 v3 拷贝版本=%q 期望 3", v)
		}
		eventsBefore := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM events`)
		rc, out, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", root, "--data", data)
		if rc != 0 {
			t.Fatalf("真实 v3 拷贝 --if-exists（无 auto 用例）应 exit 0，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if v := d2CmdScalarStr(t, dbPath, `SELECT value FROM meta WHERE key='schema_version'`); v != "7" {
			t.Errorf("v3 升级后版本=%q 期望 7", v)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM test_runs`); n != 0 {
			t.Errorf("无 auto 用例时不应落轮次，test_runs=%d", n)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM events`); n != eventsBefore {
			t.Errorf("无 auto 用例时 events 行数 %d→%d 不应变化", eventsBefore, n)
		}
		// 升级后登记需求与用例并落轮次
		base := []string{"--dir", root, "--data", data}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "真实旧库需求"}, base...)...); rc != 0 {
			t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
		}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "升级后用例", "--cmd", "echo ok", "--expect", "rc=0"}, base...)...); rc != 0 {
			t.Fatalf("add-test rc=%d out=%s err=%s", rc, out, errOut)
		}
		rc, out, errOut = traceRunCapture(t, append([]string{"run", "--if-exists", "--trigger", "test"}, base...)...)
		if rc != 0 {
			t.Fatalf("v3 升级后 run 应 exit 0，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if row := d2CmdScalarStr(t, dbPath, `SELECT total||'/'||pass||'/'||trigger FROM test_runs`); row != "1/1/test" {
			t.Errorf("v3 升级后轮次=%q 期望 1/1/test", row)
		}
		if st := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id='TC-001'`); st != "pass" {
			t.Errorf("v3 升级后用例状态=%q 期望 pass", st)
		}
	})
}

// TestDestructive2TraceRunReadOnlyDB 只读库：v5 旧库 --if-exists exit 1（升级
// 失败）且库不被改写；v6 读只读库执行全过用例但入库失败 exit 1（本轮结果未入库）。
func TestDestructive2TraceRunReadOnlyDB(t *testing.T) {
	stubTraceExec(t)

	t.Run("只读v5旧库_升级失败exit1", func(t *testing.T) {
		data, root, dbPath := d2CmdCopyRealDB(t, "63a0a0ac7c9d.db", true)
		hashBefore := d2CmdFileSHA(t, dbPath)
		rc, out, errOut := traceRunCapture(t, "run", "--if-exists", "--dir", root, "--data", data)
		if rc != 1 {
			t.Errorf("[FINDING-P1] 只读 v5 旧库 --if-exists 应 exit 1，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if !strings.Contains(errOut, "升级失败") || !strings.Contains(errOut, "本轮结果未入库") {
			t.Errorf("[FINDING-P1] 只读 v5 旧库 stderr 应含「升级失败」+「本轮结果未入库」，实得 %q（说明 OpenExisting 未走 MigrateErr 路径或直接报错）", errOut)
		}
		if v := d2CmdScalarStr(t, dbPath, `SELECT value FROM meta WHERE key='schema_version'`); v != "5" {
			t.Errorf("只读旧库版本被改写: %q 期望 5", v)
		}
		if got := d2CmdFileSHA(t, dbPath); got != hashBefore {
			t.Errorf("只读旧库文件被改写: %s → %s", hashBefore, got)
		}
	})

	t.Run("只读v6库_入库失败exit1", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("只读文件属性用例仅在 Windows 验证")
		}
		repo := d2GitRepo(t)
		data := filepath.Join(t.TempDir(), "data")
		base := []string{"--dir", repo, "--data", data}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-req", "需求一"}, base...)...); rc != 0 {
			t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
		}
		if rc, out, errOut := traceRunCapture(t, append([]string{"add-test", "--req", "REQ-001", "--title", "只读库用例", "--cmd", "echo ok", "--expect", "rc=0"}, base...)...); rc != 0 {
			t.Fatalf("add-test rc=%d out=%s err=%s", rc, out, errOut)
		}
		dbPath := ledger.DBPath(data, repo)
		if err := os.Chmod(dbPath, 0o444); err != nil {
			t.Fatalf("设只读属性: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dbPath, 0o666) })
		hashBefore := d2CmdFileSHA(t, dbPath)
		rc, out, errOut := traceRunCapture(t, append([]string{"run", "--if-exists"}, base...)...)
		if rc != 1 {
			t.Errorf("[FINDING-P1] 只读 v6 库全过但写入失败应 exit 1，实得 %d\nout=%s\nerr=%s", rc, out, errOut)
		}
		if !strings.Contains(errOut, "本轮结果未入库") && !strings.Contains(errOut, "readonly") {
			t.Errorf("只读 v6 库应明确入库失败，stderr=%q", errOut)
		}
		if n := d2CmdScalarInt(t, dbPath, `SELECT COUNT(*) FROM test_runs`); n != 0 {
			t.Errorf("只读库不应落 test_runs，实得 %d", n)
		}
		if st := d2CmdScalarStr(t, dbPath, `SELECT status FROM testcases WHERE id='TC-001'`); st != "pending" {
			t.Errorf("只读库 testcases.status=%q 期望 pending", st)
		}
		if got := d2CmdFileSHA(t, dbPath); got != hashBefore {
			t.Errorf("只读库文件被改写: %s → %s", hashBefore, got)
		}
	})
}
