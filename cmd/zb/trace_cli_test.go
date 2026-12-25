package main

// trace CLI 端到端测试（2026-12-24）：真实 flag 解析 + 临时 git 仓库/数据根，
// 覆盖帮助、登记、列表/状态/导出、快照与按提交回看、run 失败门（exit 2）。

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func traceTestCapture(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var rc int
	out := captureStdout(t, func() {
		rc = cmdTrace(args)
	})
	return rc, out, ""
}

func TestTraceCLIHelpAndList(t *testing.T) {
	// 帮助列出子命令
	var rc int
	errOut := captureStderr(t, func() {
		rc = cmdTrace([]string{"help"})
	})
	if rc != 0 {
		t.Fatalf("help rc=%d，期望 0", rc)
	}
	for _, want := range []string{"add-req", "add-test", "run", "timeline", "at", "status", "snapshot", "export"} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("帮助缺子命令 %q", want)
		}
	}

	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	withBase := func(args ...string) []string { return append(args, base...) }

	// add-req
	rc, out, _ := traceTestCapture(t, withBase("add-req", "需求一", "--source", "用户原话")...)
	if rc != 0 || strings.TrimSpace(out) != "REQ-001" {
		t.Fatalf("add-req rc=%d out=%q", rc, out)
	}
	// add-test
	rc, out, _ = traceTestCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "用例一", "--cmd", "true", "--expect", "rc=0")...)
	if rc != 0 || strings.TrimSpace(out) != "TC-001" {
		t.Fatalf("add-test rc=%d out=%q", rc, out)
	}
	// list
	rc, out, _ = traceTestCapture(t, withBase("list")...)
	if rc != 0 {
		t.Fatalf("list rc=%d", rc)
	}
	for _, want := range []string{"需求表", "用例表", "REQ-001", "TC-001", "pending"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list 输出缺 %q:\n%s", want, out)
		}
	}
	// status
	rc, out, _ = traceTestCapture(t, withBase("status")...)
	if rc != 0 || !strings.Contains(out, "需求 1") || !strings.Contains(out, "未覆盖 0") {
		t.Fatalf("status rc=%d out=%q", rc, out)
	}
	// export
	rc, out, _ = traceTestCapture(t, withBase("export")...)
	if rc != 0 || !strings.Contains(out, "提交状态快照") || !strings.Contains(out, "REQ-001") {
		t.Fatalf("export rc=%d out=%q", rc, out)
	}
	// snapshot + at
	rc, out, _ = traceTestCapture(t, withBase("snapshot", "--commit", "deadbeef")...)
	if rc != 0 || !strings.Contains(out, "已记录快照 deadbeef") {
		t.Fatalf("snapshot rc=%d out=%q", rc, out)
	}
	rc, out, _ = traceTestCapture(t, withBase("at", "deadbeef")...)
	if rc != 0 || !strings.Contains(out, "REQ-001") || !strings.Contains(out, "TC-001") {
		t.Fatalf("at rc=%d out=%q", rc, out)
	}
	// 不存在的提交 → exit 2
	rc, _, _ = traceTestCapture(t, withBase("at", "ffffffff")...)
	if rc != 2 {
		t.Fatalf("at 不存在提交 rc=%d，期望 2", rc)
	}
}

func TestTraceCLIRunFailGate(t *testing.T) {
	// 沙箱里起不了 Git Bash：替换执行部件按命令字面量模拟 rc/输出。
	oldExec := traceExecFn
	traceExecFn = func(_ string, cmd string, _ time.Duration) (int, string, bool) {
		switch cmd {
		case "false":
			return 1, "", false
		case "echo ok":
			return 0, "ok\n", false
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
	// 失败用例（false，期望 rc=0）
	if rc, _, _ := traceTestCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "必失败", "--cmd", "false", "--expect", "rc=0")...); rc != 0 {
		t.Fatalf("add-test 1 rc=%d", rc)
	}
	// 通过用例（echo ok，期望 contains "ok"）
	if rc, _, _ := traceTestCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "必通过", "--cmd", "echo ok", "--expect", `contains "ok"`)...); rc != 0 {
		t.Fatalf("add-test 2 rc=%d", rc)
	}

	// 全跑：有失败 → exit 2
	var rc int
	out := captureStdout(t, func() {
		rc = cmdTrace(withBase("run"))
	})
	if rc != 2 {
		t.Fatalf("run 含失败用例 rc=%d，期望 2\n%s", rc, out)
	}
	if !strings.Contains(out, "FAIL TC-001") || !strings.Contains(out, "PASS TC-002") {
		t.Fatalf("run 输出不对:\n%s", out)
	}

	// 只跑通过用例 → exit 0
	out = captureStdout(t, func() {
		rc = cmdTrace(withBase("run", "--only", "TC-002"))
	})
	if rc != 0 {
		t.Fatalf("run --only 通过用例 rc=%d，期望 0\n%s", rc, out)
	}

	// 状态已回写：list 显示 TC-001=fail、TC-002=pass
	rc, out, _ = traceTestCapture(t, withBase("list")...)
	if rc != 0 || !strings.Contains(out, "fail") || !strings.Contains(out, "pass") {
		t.Fatalf("list 未反映运行结果 rc=%d:\n%s", rc, out)
	}

	// show 用例带事件流（含 test_run）
	rc, out, _ = traceTestCapture(t, withBase("show", "TC-002")...)
	if rc != 0 || !strings.Contains(out, "test_run") {
		t.Fatalf("show TC-002 rc=%d:\n%s", rc, out)
	}
}
