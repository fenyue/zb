package main

// 回归门接线破坏性测试（REQ-019）：--trigger 校验与超时判定语义。
// 临时 git 仓/台账库一律 t.TempDir；traceExecFn 用假件（同 trace_cli_test.go）。

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDestructiveTimeoutMustFailGate auto 用例执行超时（rc=124，输出带
// [timeout]）但 expect 仅含 contains 时，当前 judgeExpect 忽略超时直接 PASS，
// 回归门 exit 0。超时应恒判失败（除非显式期望 rc=124）。
func TestDestructiveTimeoutMustFailGate(t *testing.T) {
	oldExec := traceExecFn
	traceExecFn = func(_ string, cmd string, _ time.Duration) (int, string, bool) {
		if cmd == "hang-after-ok" {
			return 124, "ok\n[timeout]", true
		}
		return 0, "ok\n", false
	}
	t.Cleanup(func() { traceExecFn = oldExec })

	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	withBase := func(args ...string) []string { return append(args, base...) }
	if rc, _, _ := traceTestCapture(t, withBase("add-req", "需求一")...); rc != 0 {
		t.Fatalf("add-req rc=%d", rc)
	}
	if rc, _, _ := traceTestCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "超时但含ok",
		"--cmd", "hang-after-ok", "--expect", `contains "ok"`)...); rc != 0 {
		t.Fatalf("add-test rc=%d", rc)
	}
	var rc int
	out := captureStdout(t, func() {
		rc = cmdTrace(withBase("run", "--trigger", "deploy", "--timeout", "1s"))
	})
	if rc == 0 {
		t.Errorf("[FINDING-P2] auto 用例超时（rc=124, 输出含 [timeout]）仍被判 PASS 且回归门 exit 0；expect 仅含子串断言时 judgeExpect 不看 rc/超时标记。最小修正：traceExec 超时显式判失败（或 judgeExpect 在超时且 expect 未显式含 rc=124 时返回 false）\n输出:\n%s", out)
	}
}

// TestDestructiveTraceRunTriggerValidation --trigger 非法/空值必须 exit 2 且
// 报错含 --trigger（回归门脚本传参防线）。
func TestDestructiveTraceRunTriggerValidation(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	for _, trig := range []string{"", "bogus", "history", "legacy", "deployx", "deploy,test"} {
		var rc int
		errOut := captureStderr(t, func() {
			rc = cmdTrace([]string{"run", "--dir", repo, "--data", data, "--if-exists", "--trigger", trig})
		})
		if rc != 2 {
			t.Errorf("--trigger %q: rc=%d 期望 2（stderr=%q）", trig, rc, errOut)
		}
		if !strings.Contains(errOut, "--trigger") {
			t.Errorf("--trigger %q: stderr 缺 --trigger 明确错误: %q", trig, errOut)
		}
	}
}
