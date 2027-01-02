package main

// zb trace confirm-test 端到端测试（2027-01-01）：manual 确认成功落库
// （状态 pass/最新轮次/事件）；auto 用例、不存在的 TC、非法 status、缺位置
// 参数一律 exit 2 且不改状态；不改回归门状态。

import (
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
)

func TestTraceConfirmTestCLI(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	withBase := func(args ...string) []string { return append(args, base...) }
	// traceTestCapture 不抓 stderr；本用例需要断言错误文案，统一双捕。
	runBoth := func(args []string) (int, string, string) {
		var rc int
		var errOut string
		out := captureStdout(t, func() {
			errOut = captureStderr(t, func() { rc = cmdTrace(args) })
		})
		return rc, out, errOut
	}

	if rc, out, errOut := runBoth(withBase("add-req", "需求一")); rc != 0 {
		t.Fatalf("add-req rc=%d out=%q err=%q", rc, out, errOut)
	}
	rc, out, errOut := runBoth(withBase("add-test", "--req", "REQ-001", "--title", "人工用例", "--kind", "manual"))
	if rc != 0 {
		t.Fatalf("add-test manual rc=%d out=%q err=%q", rc, out, errOut)
	}
	manualID := strings.TrimSpace(out)
	rc, out, errOut = runBoth(withBase("add-test", "--req", "REQ-001", "--title", "自动用例", "--cmd", "true", "--expect", "rc=0"))
	if rc != 0 {
		t.Fatalf("add-test auto rc=%d out=%q err=%q", rc, out, errOut)
	}
	autoID := strings.TrimSpace(out)

	// manual 确认 pass：成功文案 + 台账状态/事件
	out = captureStdout(t, func() {
		rc = cmdTrace(withBase("confirm-test", manualID, "--status", "pass", "--note", "主代理目视通过"))
	})
	if rc != 0 {
		t.Fatalf("confirm manual rc=%d out=%q", rc, out)
	}
	if !strings.Contains(out, "已确认") || !strings.Contains(out, manualID) {
		t.Fatalf("确认输出缺提示: %q", out)
	}
	st, err := ledger.OpenExisting(data, repo)
	if err != nil {
		t.Fatalf("OpenExisting: %v", err)
	}
	defer st.Close()
	tc, err := st.GetTest(manualID)
	if err != nil || tc == nil || tc.Status != ledger.TestStatusPass {
		t.Fatalf("manual 确认后状态应 pass: %+v err=%v", tc, err)
	}
	if evs, err := st.Events(10, manualID); err != nil || len(evs) == 0 {
		t.Fatalf("确认应写事件: evs=%v err=%v", evs, err)
	}
	if g, err := st.TraceGate(); err != nil || g != nil {
		t.Fatalf("确认不得写回归门: gate=%+v err=%v", g, err)
	}

	// auto 用例拒绝 → exit 2，状态仍 pending
	rc, _, errOut = runBoth(withBase("confirm-test", autoID, "--status", "pass"))
	if rc != 2 || !strings.Contains(errOut, "auto") {
		t.Fatalf("auto 用例应 exit2 且点名 auto: rc=%d err=%q", rc, errOut)
	}
	if tc, _ := st.GetTest(autoID); tc == nil || tc.Status != ledger.TestStatusPending {
		t.Fatalf("auto 用例状态不应被确认改动: %+v", tc)
	}

	// 非法 status → exit 2；状态不变
	rc, _, _ = runBoth(withBase("confirm-test", manualID, "--status", "pending"))
	if rc != 2 {
		t.Fatalf("status=pending 应 exit 2，得 %d", rc)
	}
	// 不存在的用例 → exit 2
	rc, _, _ = runBoth(withBase("confirm-test", "TC-999", "--status", "pass"))
	if rc != 2 {
		t.Fatalf("不存在用例应 exit 2，得 %d", rc)
	}
	// 缺位置参数 → exit 2
	rc, _, _ = runBoth(withBase("confirm-test", "--status", "pass"))
	if rc != 2 {
		t.Fatalf("缺 TC 参数应 exit 2，得 %d", rc)
	}
	// 以上失败均不得改状态
	if tc, _ := st.GetTest(manualID); tc == nil || tc.Status != ledger.TestStatusPass {
		t.Fatalf("失败确认不应改 manual 状态: %+v", tc)
	}
}
