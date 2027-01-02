package ledger

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// TestConfirmManualTest 2027-01-01：人工用例确认落库契约——manual 用例写
// 一轮 scope=only/trigger=cli 轮次并更新最新态与事件流；auto 用例、不存在
// 用例、非法状态（含 pending）一律拒绝；确认不触碰回归门状态。
func TestConfirmManualTest(t *testing.T) {
	st, _, _ := newTestStore(t)
	defer st.Close()
	reqID, err := st.AddReq("人工确认需求", "", "doing", "", "")
	if err != nil {
		t.Fatalf("AddReq: %v", err)
	}
	manualID, err := st.AddTest(reqID, "人工用例", TestKindManual, "", "rc=0")
	if err != nil {
		t.Fatalf("AddTest manual: %v", err)
	}
	autoID, err := st.AddTest(reqID, "自动用例", TestKindAuto, "true", "rc=0")
	if err != nil {
		t.Fatalf("AddTest auto: %v", err)
	}

	for _, bad := range []string{"pending", "bogus", ""} {
		if err := st.ConfirmManualTest(manualID, bad, "x", ""); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("status=%q 应 os.ErrInvalid，得 %v", bad, err)
		}
	}
	if err := st.ConfirmManualTest(autoID, TestStatusPass, "x", ""); !errors.Is(err, os.ErrInvalid) || !strings.Contains(err.Error(), "auto") {
		t.Fatalf("auto 用例应拒绝且点名 auto，得 %v", err)
	}
	if err := st.ConfirmManualTest("TC-999", TestStatusPass, "x", ""); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("不存在用例应拒绝，得 %v", err)
	}
	// 以上失败均不得落轮次
	var runs int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM test_runs`).Scan(&runs); err != nil {
		t.Fatalf("数 test_runs: %v", err)
	}
	if runs != 0 {
		t.Fatalf("被拒确认不得落轮次，test_runs=%d", runs)
	}

	if err := st.ConfirmManualTest(manualID, TestStatusPass, "主代理 1600 宽目视通过", "abc1234"); err != nil {
		t.Fatalf("ConfirmManualTest: %v", err)
	}
	tc, err := st.GetTest(manualID)
	if err != nil || tc == nil {
		t.Fatalf("GetTest: %+v err=%v", tc, err)
	}
	if tc.Status != TestStatusPass {
		t.Fatalf("状态应 pass，得 %q", tc.Status)
	}
	if tc.LastCommit != "abc1234" || tc.LastRun == "" {
		t.Fatalf("最新态应记录 commit/last_run: %+v", tc)
	}
	var scope, scopeID, trigger string
	var total, pass, fail int
	if err := st.db.QueryRow(`SELECT scope,scope_id,trigger,total,pass,fail FROM test_runs`).
		Scan(&scope, &scopeID, &trigger, &total, &pass, &fail); err != nil {
		t.Fatalf("读轮次行: %v", err)
	}
	if scope != RunScopeOnly || scopeID != manualID || trigger != TriggerCLI || total != 1 || pass != 1 || fail != 0 {
		t.Fatalf("轮次行不对: scope=%s id=%s trigger=%s total=%d pass=%d fail=%d", scope, scopeID, trigger, total, pass, fail)
	}
	var out string
	if err := st.db.QueryRow(`SELECT output FROM test_results WHERE test_id=?`, manualID).Scan(&out); err != nil {
		t.Fatalf("读结果行: %v", err)
	}
	if out != "主代理 1600 宽目视通过" {
		t.Fatalf("结果 output 应记 note，得 %q", out)
	}
	evs, err := st.Events(10, manualID)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	found := false
	for _, e := range evs {
		if e.Kind == "test_run" {
			found = true
			if !strings.Contains(e.Payload, `"status":"pass"`) || !strings.Contains(e.Payload, "abc1234") {
				t.Fatalf("test_run 事件 payload 缺状态/提交: %s", e.Payload)
			}
		}
	}
	if !found {
		t.Fatalf("确认应写 test_run 事件: %+v", evs)
	}
	if g, err := st.TraceGate(); err != nil || g != nil {
		t.Fatalf("确认不得写回归门: gate=%+v err=%v", g, err)
	}
	// fail 状态：计数 fail=1、pass=0；note 空给缺省文案
	if err := st.ConfirmManualTest(manualID, TestStatusFail, "", ""); err != nil {
		t.Fatalf("ConfirmManualTest fail: %v", err)
	}
	var lastPass, lastFail int
	var lastOut string
	if err := st.db.QueryRow(`SELECT pass,fail FROM test_runs ORDER BY ts DESC, id DESC LIMIT 1`).Scan(&lastPass, &lastFail); err != nil {
		t.Fatalf("读最新轮次: %v", err)
	}
	if lastPass != 0 || lastFail != 1 {
		t.Fatalf("fail 轮次计数应为 pass=0 fail=1，得 %d/%d", lastPass, lastFail)
	}
	if err := st.db.QueryRow(`SELECT output FROM test_results WHERE test_id=? ORDER BY ts DESC, run_id DESC LIMIT 1`, manualID).Scan(&lastOut); err != nil {
		t.Fatalf("读最新结果行: %v", err)
	}
	if lastOut != "人工确认（无备注）" {
		t.Fatalf("空 note 应落缺省文案，得 %q", lastOut)
	}
}
