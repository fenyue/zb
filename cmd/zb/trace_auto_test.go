package main

// 追踪自动化测试（task/2026-12-24-追踪自动化触发.md）：
//   - TestTraceCommitGate：commit 前回归门（未运行/失败/树变化拒绝，通过放行）；
//   - TestTraceGateEscapeAndNoop：逃生阀（--no-verify/env）与无库/无 auto 用例零副作用；
//   - TestTaskVerifyTraceGate：zb task verify 自动附 trace 回归门；
//   - TestStopIntakeGate：Stop hook 对未处理用户点 block 一次。
// 假根 + 假执行件（沙箱起不了 Git Bash，traceExecFn 可替换）。

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// recordTracePass 以当前输入指纹记录一条用例通过结果（新门语义：按用例
// 新鲜度判定，status=pass 且 input_fp==当前指纹才放行）。
func recordTracePass(t *testing.T, st *ledger.Store, root string, tc ledger.TestCase, commit string) {
	t.Helper()
	fp, err := ledger.TestInputFingerprint(root, tc)
	if err != nil {
		t.Fatalf("TestInputFingerprint(%s): %v", tc.ID, err)
	}
	if err := st.RecordTestRun(&ledger.TestRun{
		Commit: commit, Scope: ledger.RunScopeAffected, Trigger: ledger.TriggerCLI, Total: 1, Pass: 1,
		Results: []ledger.TestResult{{TestID: tc.ID, ReqID: tc.ReqID, Status: ledger.TestStatusPass, RC: 0, InputFP: fp}},
	}); err != nil {
		t.Fatalf("RecordTestRun(%s): %v", tc.ID, err)
	}
}

func TestTraceCommitGate(t *testing.T) {
	repo := expNewRepo(t)
	data := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	defer st.Close()
	rid, _ := st.AddReq("门", "", "", "", "")
	tid, err := st.AddTest(rid, "用例", "auto", "echo ok", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTest(tid, ledger.TestUpdate{Impact: "work.txt", HasImpact: true}); err != nil {
		t.Fatal(err)
	}
	// 未跑（status=pending）→ 拒绝，文案列需重跑用例 + 提示 zb trace run
	reason, denied := traceCommitGateShell(data, repo, "git commit -m x")
	if !denied || !strings.Contains(reason, "需重跑") || !strings.Contains(reason, "TC-001") || !strings.Contains(reason, "zb trace run") {
		t.Fatalf("未跑应拒绝: denied=%v reason=%q", denied, reason)
	}
	// 通过且输入未变 → 放行
	tc, _ := st.GetTest(tid)
	recordTracePass(t, st, repo, *tc, "abc1234")
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); denied {
		t.Fatal("通过且影响输入未变应放行")
	}
	// 无关文件改动（不在影响点内）→ 仍放行
	if err := os.WriteFile(filepath.Join(repo, "docs-unrelated.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ledger.ResetImpactCache()
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); denied {
		t.Fatal("无关文件改动应放行")
	}
	// 影响文件改动 → 拒绝（输入变化）
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ledger.ResetImpactCache()
	reason, denied = traceCommitGateShell(data, repo, "git commit -m x")
	if !denied || !strings.Contains(reason, "TC-001") || !strings.Contains(reason, "输入变化") {
		t.Fatalf("影响文件改动应拒绝: denied=%v reason=%q", denied, reason)
	}
	// 重跑通过后放行
	recordTracePass(t, st, repo, *tc, "abc1235")
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); denied {
		t.Fatal("重跑通过后应放行")
	}
	// 失败结果 → 拒绝（未通过）
	if err := st.RecordTestRun(&ledger.TestRun{
		Commit: "abc1235", Scope: ledger.RunScopeAffected, Trigger: ledger.TriggerCLI, Total: 1, Fail: 1,
		Results: []ledger.TestResult{{TestID: tid, ReqID: rid, Status: ledger.TestStatusFail, RC: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	reason, denied = traceCommitGateShell(data, repo, "git commit -m x")
	if !denied || !strings.Contains(reason, "未通过") {
		t.Fatalf("失败结果应拒绝: denied=%v reason=%q", denied, reason)
	}
}

func TestTraceGateEscapeAndNoop(t *testing.T) {
	repo := expNewRepo(t)
	data := t.TempDir()
	// 无台账库 → 放行
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); denied {
		t.Fatal("无台账库应放行")
	}
	// 有库但无 auto 用例 → 放行
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rid, _ := st.AddReq("门", "", "", "", "")
	_, _ = st.AddTest(rid, "人工", "manual", "", "")
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); denied {
		t.Fatal("无 auto 用例应放行")
	}
	// 有 auto 用例未过 → 拒绝；--no-verify / env off 逃生
	if _, err := st.AddTest(rid, "auto", "auto", "true", "rc=0"); err != nil {
		t.Fatal(err)
	}
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); !denied {
		t.Fatal("未过门应拒绝")
	}
	if _, denied := traceCommitGateShell(data, repo, "git commit --no-verify -m x"); denied {
		t.Fatal("--no-verify 应放行")
	}
	t.Setenv("ZB_TRACE_GATE", "off")
	if _, denied := traceCommitGateShell(data, repo, "git commit -m x"); denied {
		t.Fatal("ZB_TRACE_GATE=off 应放行")
	}
}

func TestTaskVerifyTraceGate(t *testing.T) {
	repo := expNewRepo(t)
	data := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatal(err)
	}
	rid, _ := st.AddReq("门", "", "", "", "")
	_, _ = st.AddTest(rid, "通过", "auto", "echo ok", "rc=0")
	st.Close()

	plan := filepath.Join(t.TempDir(), "plan.md")
	content := "# t\n\n## 需求点\n\n- [ ] R1 门\n\n## 验收标准\n\n### 功能验收\n\n- A1 直译 R1：占位\n  验：[auto] `true` → rc=0\n"
	if err := os.WriteFile(plan, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	oldRun := taskVerifyRun
	taskVerifyRun = func(c *exec.Cmd, timeout time.Duration) expExecResult { return expExecResult{ExitCode: 0} }
	oldExec := traceExecFn
	traceExecFn = func(_ string, cmd string, _ time.Duration) (int, string, bool) {
		switch cmd {
		case "echo ok":
			return 0, "ok\n", false
		case "false":
			return 1, "", false
		}
		return 127, "", false
	}
	t.Cleanup(func() { taskVerifyRun = oldRun; traceExecFn = oldExec })

	var out, errOut bytes.Buffer
	rc := cmdTaskVerify([]string{plan, "--dir", repo, "--data", data}, &out, &errOut)
	if rc != 0 || !strings.Contains(out.String(), "trace 回归门") || !strings.Contains(out.String(), "受影响 1 / 共 1") ||
		!strings.Contains(out.String(), "PASS TC-001") {
		t.Fatalf("task verify 应附 trace 门并通过: rc=%d out=%s err=%s", rc, out.String(), errOut.String())
	}
	// 全部新鲜：验收门只打印受影响 0，不再重跑
	out.Reset()
	errOut.Reset()
	rc = cmdTaskVerify([]string{plan, "--dir", repo, "--data", data}, &out, &errOut)
	if rc != 0 || !strings.Contains(out.String(), "受影响 0 / 共 1") || strings.Contains(out.String(), "PASS TC-001") {
		t.Fatalf("全部新鲜应跳过重跑: rc=%d out=%s err=%s", rc, out.String(), errOut.String())
	}
	// 加一条失败用例（新用例未通过→受影响）→ 只跑受影响用例，验收 rc=2
	st2, _ := ledger.Open(data, repo)
	_, _ = st2.AddTest(rid, "失败", "auto", "false", "rc=0")
	st2.Close()
	out.Reset()
	errOut.Reset()
	rc = cmdTaskVerify([]string{plan, "--dir", repo, "--data", data}, &out, &errOut)
	if rc != 2 {
		t.Fatalf("失败用例应使 task verify rc=2，得 %d\n%s", rc, out.String())
	}
	if !strings.Contains(out.String(), "受影响 1 / 共 2") || !strings.Contains(out.String(), "FAIL TC-002") ||
		strings.Contains(out.String(), "PASS TC-001") {
		t.Fatalf("验收门应只跑受影响用例: out=%s", out.String())
	}
	// --no-trace 逃生：只跑计划条目不跑 trace 门
	out.Reset()
	errOut.Reset()
	rc = cmdTaskVerify([]string{plan, "--dir", repo, "--data", data, "--no-trace"}, &out, &errOut)
	if rc != 0 || strings.Contains(out.String(), "trace 回归门") {
		t.Fatalf("--no-trace 应跳过 trace 门: rc=%d out=%s", rc, out.String())
	}
}

func TestStopIntakeGate(t *testing.T) {
	// 非 git 目录：避免 GapNote（未入账提交）在第二次调用时抢答，聚焦 intake 门。
	repo := t.TempDir()
	data := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordIntake("sess-intake", "把用户点自动登记成需求并建用例"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	stdin := `{"cwd":` + quoteJSON(filepath.ToSlash(repo)) + `,"session_id":"sess-intake"}`
	args := []string{"--data", data, "--db", filepath.Join(t.TempDir(), "none.sqlite")}
	var out bytes.Buffer
	code := hookStopRun(args, strings.NewReader(stdin), &out, nil)
	if code != 0 {
		t.Fatalf("Stop hook 恒 exit 0，得 %d", code)
	}
	if !strings.Contains(out.String(), `"decision":"block"`) || !strings.Contains(out.String(), "需求-用例追踪") {
		t.Fatalf("应 block 提醒用户点: %q", out.String())
	}
	// 同一点已 reminded → 不再 block
	out.Reset()
	code = hookStopRun(args, strings.NewReader(stdin), &out, nil)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("已提醒不应再 block: code=%d out=%q", code, out.String())
	}
}

// quoteJSON 把字符串安全转成 JSON 字面量（测试用）。
func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
