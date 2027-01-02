package main

// zb trace run --trigger 端到端测试（2026-12-25 REQ-019）：非法 trigger exit 2；
// 合法 trigger 落库且 scope/scope_id 正确；verify 路径记 verify。

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

func TestTraceRunTrigger(t *testing.T) {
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

	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	withBase := func(args ...string) []string { return append(args, base...) }

	if rc, _, _ := traceTestCapture(t, withBase("add-req", "需求一")...); rc != 0 {
		t.Fatalf("add-req rc=%d", rc)
	}
	if rc, _, _ := traceTestCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "必通过", "--cmd", "echo ok", "--expect", "rc=0")...); rc != 0 {
		t.Fatalf("add-test auto rc=%d", rc)
	}
	if rc, _, _ := traceTestCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "人工确认", "--kind", "manual")...); rc != 0 {
		t.Fatalf("add-test manual rc=%d", rc)
	}

	// 非法 trigger → exit 2
	var rc int
	errOut := captureStderr(t, func() {
		rc = cmdTrace(withBase("run", "--trigger", "bogus"))
	})
	if rc != 2 {
		t.Fatalf("非法 trigger rc=%d 期望 2", rc)
	}
	if !strings.Contains(errOut, "--trigger") {
		t.Fatalf("非法 trigger 报错缺提示: %q", errOut)
	}

	// 合法 trigger：全量 deploy
	out := captureStdout(t, func() {
		rc = cmdTrace(withBase("run", "--trigger", "deploy"))
	})
	if rc != 0 {
		t.Fatalf("run --trigger deploy rc=%d\n%s", rc, out)
	}
	// --req → scope=req + trigger=test
	out = captureStdout(t, func() {
		rc = cmdTrace(withBase("run", "--req", "REQ-001", "--trigger", "test"))
	})
	if rc != 0 {
		t.Fatalf("run --req --trigger test rc=%d\n%s", rc, out)
	}
	// --only → scope=only + trigger=regress
	out = captureStdout(t, func() {
		rc = cmdTrace(withBase("run", "--only", "TC-001", "--trigger", "regress"))
	})
	if rc != 0 {
		t.Fatalf("run --only --trigger regress rc=%d\n%s", rc, out)
	}
	// 验收重跑路径（task verify 门）→ trigger=verify；TC-001 已通过且输入
	// 未变（新鲜）→ 受影响 0，不产生新轮次
	var vOut, vErr bytes.Buffer
	if vrc := runTraceGateForVerify(data, repo, 30*time.Second, &vOut, &vErr); vrc != 0 {
		t.Fatalf("runTraceGateForVerify rc=%d out=%s err=%s", vrc, vOut.String(), vErr.String())
	}
	if !strings.Contains(vOut.String(), "受影响 0 / 共 1") {
		t.Fatalf("验收门应打印受影响 0: %s", vOut.String())
	}

	page, err := ledger.ReadTracePage(ledger.DBPath(data, repo))
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 3 {
		t.Fatalf("轮次数=%d 期望 3（verify 全部新鲜不产生新轮）: %+v", len(page.Runs), page.Runs)
	}
	want := []struct {
		trigger, scope, scopeID string
		total, pass, skipped    int
	}{
		// 默认受影响模式：只跑受影响 auto 用例（人工用例不进候选，不计 skipped）
		{ledger.TriggerDeploy, ledger.RunScopeAffected, "", 1, 1, 0},
		{ledger.TriggerTest, ledger.RunScopeReq, "REQ-001", 2, 1, 1},
		// --only 筛掉的 TC-002（人工）计入 skipped：total = pass + fail + skipped
		{ledger.TriggerRegress, ledger.RunScopeOnly, "TC-001", 2, 1, 1},
	}
	for i, w := range want {
		r := page.Runs[i]
		if r.Trigger != w.trigger || r.Scope != w.scope || r.ScopeID != w.scopeID ||
			r.Total != w.total || r.Pass != w.pass || r.Skipped != w.skipped || r.Legacy {
			t.Fatalf("第 %d 轮字段不对: %+v 期望 %+v", i+1, r, w)
		}
	}
	if page.Runs[0].TriggerLabel != "部署前" {
		t.Fatalf("trigger_label 不对: %s", page.Runs[0].TriggerLabel)
	}
}
