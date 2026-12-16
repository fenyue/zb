package main

// task_verify 引擎单测：判定逻辑走可替换假件（taskVerifyBash/taskVerifyRun），
// 不依赖测试程序所在目录能否起 Git Bash；真实 Git Bash 路径由 TestTaskVerifyRealBash
// 探测可用后覆盖，低完整性 %TEMP% 下自动 skip。

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/taskfile"
)

type taskVerifyFakeCall struct {
	Cmd     string
	Dir     string
	Timeout time.Duration
}

type taskVerifyFake struct {
	results map[string]expExecResult
	calls   []taskVerifyFakeCall
}

// installTaskVerifyFakes 把引擎两个执行部件换成假件，并在用例结束时恢复。
func installTaskVerifyFakes(t *testing.T, results map[string]expExecResult) *taskVerifyFake {
	t.Helper()
	oldBash, oldRun := taskVerifyBash, taskVerifyRun
	t.Cleanup(func() {
		taskVerifyBash, taskVerifyRun = oldBash, oldRun
	})
	fake := &taskVerifyFake{results: results}
	taskVerifyBash = func() (string, error) { return "bash", nil }
	taskVerifyRun = func(c *exec.Cmd, timeout time.Duration) expExecResult {
		if len(c.Args) != 3 || c.Args[0] != "bash" || c.Args[1] != "-c" {
			t.Errorf("命令构造不符，期望 [bash -c <cmd>]，实际 args=%q", c.Args)
		}
		cmd := ""
		if len(c.Args) > 0 {
			cmd = c.Args[len(c.Args)-1]
		}
		fake.calls = append(fake.calls, taskVerifyFakeCall{Cmd: cmd, Dir: c.Dir, Timeout: timeout})
		if res, ok := fake.results[cmd]; ok {
			return res
		}
		return expExecResult{}
	}
	return fake
}

func writeVerifyPlan(t *testing.T, content string) (string, *taskfile.Doc) {
	t.Helper()
	dir := t.TempDir()
	planPath := filepath.Join(dir, "plan.md")
	if err := os.WriteFile(planPath, []byte(content), 0o644); err != nil {
		t.Fatalf("写临时计划文件: %v", err)
	}
	doc, err := taskfile.Parse(planPath)
	if err != nil {
		t.Fatalf("解析临时计划文件: %v", err)
	}
	return dir, doc
}

func runVerifyForTest(t *testing.T, doc *taskfile.Doc, dir string, only map[string]bool, timeout time.Duration, tail int) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := runTaskVerify(doc, taskVerifyOpts{
		Only:    only,
		Dir:     dir,
		Timeout: timeout,
		Tail:    tail,
	}, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func lastVerifyLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimRight(lines[len(lines)-1], "\r")
}

func TestTaskVerifyAutoPass(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hi":          {ExitCode: 0, Stdout: "hi\n"},
		"echo hello world": {ExitCode: 0, Stdout: "hello world\n"},
		"echo x":           {ExitCode: 0, Stdout: "x\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：省略期望\n" +
		"  验：[auto] `echo hi`\n" +
		"- A2 直译 R1：包含子串\n" +
		"  验：[auto] `echo hello world` → contains \"world\"\n" +
		"- A3 直译 R1：多期望\n" +
		"  验：[auto] `echo x` → rc=0 且 contains \"x\"\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 0 {
		t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{"PASS A1", "PASS A2", "PASS A3"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout 缺少 %q:\n%s", want, stdout)
		}
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=3 FAIL=0 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，期望 PASS=3 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
	if len(fake.calls) != 3 {
		t.Fatalf("执行次数=%d，期望 3", len(fake.calls))
	}
	for i, want := range []string{"echo hi", "echo hello world", "echo x"} {
		if fake.calls[i].Cmd != want {
			t.Fatalf("第 %d 次命令=%q，期望 %q", i, fake.calls[i].Cmd, want)
		}
		if fake.calls[i].Dir != dir {
			t.Fatalf("第 %d 次 Dir=%q，期望 %q", i, fake.calls[i].Dir, dir)
		}
		if fake.calls[i].Timeout != 5*time.Second {
			t.Fatalf("第 %d 次 Timeout=%v，期望 5s", i, fake.calls[i].Timeout)
		}
	}
}

func TestTaskVerifyRCMismatch(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"exit 3": {ExitCode: 3},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：退出码不符\n" +
		"  验：[auto] `exit 3` → rc=0\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "FAIL A1 期望 rc=0 实际 rc=3\n") {
		t.Fatalf("stdout 未包含 rc 不符判定:\n%s", stdout)
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=1 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，期望 FAIL=1 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("执行次数=%d，期望 1", len(fake.calls))
	}
}

func TestTaskVerifyExpectFailures(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo abc": {ExitCode: 0, Stdout: "abc\n"},
		"echo x":   {ExitCode: 0, Stdout: "x\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：contains 未命中\n" +
		"  验：[auto] `echo abc` → contains \"xyz\"\n" +
		"- A2 直译 R1：lacks 命中\n" +
		"  验：[auto] `echo abc` → lacks \"b\"\n" +
		"- A3 直译 R1：empty 不满足\n" +
		"  验：[auto] `echo x` → empty\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	wants := []string{
		"FAIL A1 期望 contains \"xyz\" 未命中",
		"FAIL A2 期望 lacks \"b\" 但输出命中",
		"FAIL A3 期望输出为空，实际 1 字节",
	}
	for _, want := range wants {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout 缺少 %q:\n%s", want, stdout)
		}
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=3 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，期望 FAIL=3 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
	if len(fake.calls) != 3 {
		t.Fatalf("执行次数=%d，期望 3", len(fake.calls))
	}
}

func TestTaskVerifyTimeout(t *testing.T) {
	t.Run("超时", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"sleep 30": {TimedOut: true, Duration: time.Second},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：超时\n" +
			"  验：[auto] `sleep 30` → rc=0\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, time.Second, 0)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL A1 超时(1s)，已终止进程树\n") {
			t.Fatalf("stdout 未包含超时判定:\n%s", stdout)
		}
		if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=1 MANUAL=0 ERROR=0" {
			t.Fatalf("末行=%q，期望 FAIL=1 汇总行", got)
		}
		if stderr != "" {
			t.Fatalf("stderr 应为空，实际: %q", stderr)
		}
	})
	t.Run("超时且 StartErr 未能确认终止", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"sleep 30": {TimedOut: true, StartErr: errors.New("杀树失败")},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：超时\n" +
			"  验：[auto] `sleep 30` → rc=0\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, time.Second, 0)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL A1 超时(1s)，未能确认进程树已终止：杀树失败\n") {
			t.Fatalf("stdout 未包含超时且未确认终止的文案:\n%s", stdout)
		}
		if strings.Contains(stdout, "已终止进程树；") {
			t.Fatalf("超时文案不应自相矛盾:\n%s", stdout)
		}
		if stderr != "" {
			t.Fatalf("stderr 应为空，实际: %q", stderr)
		}
	})
}

func TestTaskVerifyStartErr(t *testing.T) {
	installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hi": {StartErr: errors.New("启动失败：boom")},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：启动失败\n" +
		"  验：[auto] `echo hi` → rc=0\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "ERROR A1 启动失败：boom\n") {
		t.Fatalf("stdout 未包含 ERROR 行:\n%s", stdout)
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=0 MANUAL=0 ERROR=1" {
		t.Fatalf("末行=%q，期望 ERROR=1 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyBashMissing(t *testing.T) {
	oldBash, oldRun := taskVerifyBash, taskVerifyRun
	t.Cleanup(func() {
		taskVerifyBash, taskVerifyRun = oldBash, oldRun
	})
	bashCalls := 0
	taskVerifyBash = func() (string, error) {
		bashCalls++
		return "", errors.New("not found")
	}
	runCalls := 0
	taskVerifyRun = func(*exec.Cmd, time.Duration) expExecResult {
		runCalls++
		return expExecResult{}
	}
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：找不到 bash\n" +
		"  验：[auto] `echo a` → rc=0\n" +
		"- A2 直译 R1：同样找不到\n" +
		"  验：[auto] `echo b` → rc=0\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		"ERROR A1 bash 未找到：把 Git Bash 的 bin 加进 PATH\n",
		"ERROR A2 bash 未找到：把 Git Bash 的 bin 加进 PATH\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout 缺少 %q:\n%s", want, stdout)
		}
	}
	if bashCalls != 1 {
		t.Fatalf("bash 查找次数=%d，期望整个函数只查一次", bashCalls)
	}
	if runCalls != 0 {
		t.Fatalf("bash 缺失时执行次数=%d，期望 0", runCalls)
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=0 MANUAL=0 ERROR=2" {
		t.Fatalf("末行=%q，期望 ERROR=2 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyManual(t *testing.T) {
	t.Run("manual 计入且不计失败", func(t *testing.T) {
		fake := installTaskVerifyFakes(t, map[string]expExecResult{
			"echo ok": {ExitCode: 0, Stdout: "ok\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：自动\n" +
			"  验：[auto] `echo ok`\n" +
			"- A2 直译 R1：人工\n" +
			"  验：[manual] 人工检查界面\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 0 {
			t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "MANUAL A2 人工检查界面") {
			t.Fatalf("stdout 缺少 MANUAL 行:\n%s", stdout)
		}
		if got := lastVerifyLine(stdout); got != "重跑结果：PASS=1 FAIL=0 MANUAL=1 ERROR=0" {
			t.Fatalf("末行=%q，期望 mixed 汇总行", got)
		}
		if stderr != "" {
			t.Fatalf("stderr 应为空，实际: %q", stderr)
		}
		if len(fake.calls) != 1 || fake.calls[0].Cmd != "echo ok" {
			t.Fatalf("执行调用=%v，期望仅 echo ok", fake.calls)
		}
	})
	t.Run("只有 manual 返回 1", func(t *testing.T) {
		fake := installTaskVerifyFakes(t, nil)
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：人工\n" +
			"  验：[manual] 人工检查界面\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 1 {
			t.Fatalf("退出码=%d，期望 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "MANUAL A1 人工检查界面") {
			t.Fatalf("stdout 缺少 MANUAL 行:\n%s", stdout)
		}
		if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=0 MANUAL=1 ERROR=0" {
			t.Fatalf("末行=%q，期望 MANUAL=1 汇总行", got)
		}
		if stderr != "没有可重跑的 [auto] 条目\n" {
			t.Fatalf("stderr=%q，期望仅 [auto] 提示行", stderr)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("manual 不应执行命令，实际调用=%v", fake.calls)
		}
	})
}

func TestTaskVerifyProblems(t *testing.T) {
	t.Run("缺验行打印 FAIL 返回 2", func(t *testing.T) {
		fake := installTaskVerifyFakes(t, nil)
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：没写验行\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL ") || !strings.Contains(stdout, "缺验行") {
			t.Fatalf("stdout 未打印缺验行 FAIL:\n%s", stdout)
		}
		if strings.Contains(stdout, "→ ") {
			t.Fatalf("有问题的条目不应出现执行行:\n%s", stdout)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("有问题的条目不应执行，实际调用=%v", fake.calls)
		}
		if !strings.Contains(stderr, "[auto]") {
			t.Fatalf("缺验行条目无 auto 可跑时 stderr 应提示 [auto]，实际: %q", stderr)
		}
	})
	t.Run("有问题的条目不执行", func(t *testing.T) {
		fake := installTaskVerifyFakes(t, nil)
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：期望写法不认识\n" +
			"  验：[auto] `touch ran-marker` → bogus\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL ") || !strings.Contains(stdout, "期望写法不认识") {
			t.Fatalf("stdout 未打印格式问题 FAIL:\n%s", stdout)
		}
		if !strings.Contains(stdout, "FAIL A1 第 ") {
			t.Fatalf("选中的问题条目 FAIL 行应带编号（FAIL A1 …），实际:\n%s", stdout)
		}
		if strings.Contains(stdout, "→ ") {
			t.Fatalf("有问题的条目不应出现执行行:\n%s", stdout)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("有问题的条目不应执行，实际调用=%v", fake.calls)
		}
		if stderr != "" {
			t.Fatalf("stderr 应为空，实际: %q", stderr)
		}
	})
}

func TestTaskVerifyOnly(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo ok": {ExitCode: 0, Stdout: "ok\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：不应执行\n" +
		"  验：[auto] `touch skip-marker`\n" +
		"- A2 直译 R1：应执行\n" +
		"  验：[auto] `echo ok`\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, map[string]bool{"A2": true}, 5*time.Second, 0)
	if code != 0 {
		t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "→ A2 echo ok") || !strings.Contains(stdout, "PASS A2") {
		t.Fatalf("stdout 缺少 A2 执行/通过行:\n%s", stdout)
	}
	if strings.Contains(stdout, "A1") {
		t.Fatalf("Only 未选中 A1 不应打印:\n%s", stdout)
	}
	if len(fake.calls) != 1 || fake.calls[0].Cmd != "echo ok" {
		t.Fatalf("Only 应只执行 A2，实际调用=%v", fake.calls)
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=1 FAIL=0 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，期望 PASS=1 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyTail(t *testing.T) {
	t.Run("Tail=2 打印末两行", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"echo l1; echo l2; echo l3; echo l4": {ExitCode: 0, Stdout: "l1\nl2\nl3\n", Stderr: "l4\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：多行输出\n" +
			"  验：[auto] `echo l1; echo l2; echo l3; echo l4` → contains \"zzz\"\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 2)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "期望 contains \"zzz\" 未命中") {
			t.Fatalf("stdout 未包含未命中判定:\n%s", stdout)
		}
		var indented []string
		for _, ln := range strings.Split(stdout, "\n") {
			ln = strings.TrimRight(ln, "\r")
			if strings.HasPrefix(ln, "    ") {
				indented = append(indented, ln)
			}
		}
		if len(indented) != 2 || indented[0] != "    l3" || indented[1] != "    l4" {
			t.Fatalf("缩进输出行=%q，期望恰好 [    l3,     l4]\n完整 stdout:\n%s", indented, stdout)
		}
		if strings.Contains(stdout, "    l1") || strings.Contains(stdout, "    l2") {
			t.Fatalf("Tail=2 不应打印更早的行:\n%s", stdout)
		}
		if stderr != "" {
			t.Fatalf("stderr 应为空，实际: %q", stderr)
		}
	})
	t.Run("空输出打印占位", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"exit 3": {ExitCode: 3},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：无输出失败\n" +
			"  验：[auto] `exit 3` → rc=0\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 2)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "    (无输出)") {
			t.Fatalf("stdout 缺少空输出占位行:\n%s", stdout)
		}
		if stderr != "" {
			t.Fatalf("stderr 应为空，实际: %q", stderr)
		}
	})
}

func TestTaskVerifyUsesBashPath(t *testing.T) {
	oldBash, oldRun := taskVerifyBash, taskVerifyRun
	t.Cleanup(func() {
		taskVerifyBash, taskVerifyRun = oldBash, oldRun
	})
	const bashPath = "C:/custom/git/bin/bash.exe"
	taskVerifyBash = func() (string, error) { return bashPath, nil }
	ran := 0
	taskVerifyRun = func(c *exec.Cmd, timeout time.Duration) expExecResult {
		ran++
		if len(c.Args) != 3 || c.Args[0] != bashPath || c.Args[1] != "-c" {
			t.Fatalf("应以 taskVerifyBash 返回的路径启动，实际 args=%q 期望 [%s -c <cmd>]", c.Args, bashPath)
		}
		return expExecResult{ExitCode: 0, Stdout: "ok\n"}
	}
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：使用查到的 bash\n" +
		"  验：[auto] `echo ok` → contains \"ok\"\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 0 || !strings.Contains(stdout, "PASS A1") {
		t.Fatalf("退出码=%d stdout=%q stderr=%q，期望 PASS A1", code, stdout, stderr)
	}
	if ran != 1 {
		t.Fatalf("执行次数=%d，期望 1", ran)
	}
}

func TestTaskVerifyEmptyTrimmed(t *testing.T) {
	t.Run("仅空白判PASS", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"echo space": {ExitCode: 0, Stdout: " \n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：空白也算空\n" +
			"  验：[auto] `echo space` → empty\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 0 || !strings.Contains(stdout, "PASS A1") {
			t.Fatalf("退出码=%d stdout=%q stderr=%q，期望 PASS", code, stdout, stderr)
		}
	})
	t.Run("按去空白后字节数报实际长度", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"echo x": {ExitCode: 0, Stdout: "x\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：非空\n" +
			"  验：[auto] `echo x` → empty\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL A1 期望输出为空，实际 1 字节") {
			t.Fatalf("stdout 未含去空白后的字节数:\n%s", stdout)
		}
	})
}

func TestTaskVerifyDefaultRCZero(t *testing.T) {
	t.Run("仅contains时默认rc0反例", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"no-such-cmd": {ExitCode: 127, Stdout: "not found\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：输出碰巧命中但退出码非零\n" +
			"  验：[auto] `no-such-cmd` → contains \"not found\"\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "FAIL A1 期望 rc=0 实际 rc=127") {
			t.Fatalf("stdout 未含默认 rc=0 判定:\n%s", stdout)
		}
		if got := lastVerifyLine(stdout); got != "重跑结果：PASS=0 FAIL=1 MANUAL=0 ERROR=0" {
			t.Fatalf("末行=%q，期望 FAIL=1 汇总行", got)
		}
	})
	t.Run("显式rc127且contains命中判PASS", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"no-such-cmd": {ExitCode: 127, Stdout: "not found\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：显式允许 127\n" +
			"  验：[auto] `no-such-cmd` → rc=127 且 contains \"not found\"\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
		if code != 0 || !strings.Contains(stdout, "PASS A1") {
			t.Fatalf("退出码=%d stdout=%q stderr=%q，期望 PASS", code, stdout, stderr)
		}
	})
}

func TestTaskVerifyOutputTruncated(t *testing.T) {
	truncated := expExecResult{ExitCode: 0, Stdout: "\n", OutputTruncated: true}
	truncatedA := expExecResult{ExitCode: 0, Stdout: "ok\n", OutputTruncated: true}
	installTaskVerifyFakes(t, map[string]expExecResult{
		"echo a": truncatedA,
		"echo b": truncated,
		"echo c": truncated,
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：截断但contains命中\n" +
		"  验：[auto] `echo a` → contains \"ok\"\n" +
		"- A2 直译 R1：截断且contains未命中\n" +
		"  验：[auto] `echo b` → contains \"zzz\"\n" +
		"- A3 直译 R1：截断时lacks不可判\n" +
		"  验：[auto] `echo c` → lacks \"zzz\"\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		"WARN A1 输出超过上限，只保留了末尾部分\n",
		"WARN A2 输出超过上限，只保留了末尾部分\n",
		"WARN A3 输出超过上限，只保留了末尾部分\n",
		"PASS A1",
		"FAIL A2 期望 contains \"zzz\" 未命中（输出被截断，只比对了末尾部分）",
		"FAIL A3 输出超过上限被截断，无法确认不含 \"zzz\"",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("stdout 缺少 %q:\n%s", want, stdout)
		}
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=1 FAIL=2 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，期望 PASS=1 FAIL=2 汇总行", got)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyOnlyUnselectedProblems(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo ok": {ExitCode: 0, Stdout: "ok\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：好条目\n" +
		"  验：[auto] `echo ok` → contains \"ok\"\n" +
		"- A2 直译 R2：坏期望\n" +
		"  验：[auto] `echo bad` → 大于 3\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, map[string]bool{"A1": true}, 5*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS A1") {
		t.Fatalf("选中的 A1 应执行并 PASS:\n%s", stdout)
	}
	if !strings.Contains(stdout, "FAIL A2") || !strings.Contains(stdout, "未选中，未执行") {
		t.Fatalf("未选中坏条目应打印 FAIL A2 与未选中说明:\n%s", stdout)
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=1 FAIL=1 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，期望 PASS=1 FAIL=1 汇总行", got)
	}
	if len(fake.calls) != 1 || fake.calls[0].Cmd != "echo ok" {
		t.Fatalf("执行调用=%v，期望仅 echo ok", fake.calls)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyTailTrailingBlankLines(t *testing.T) {
	t.Run("末尾空行与CR去掉后取tail", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"echo A": {ExitCode: 0, Stdout: "A\r\n\r\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：输出带空行\n" +
			"  验：[auto] `echo A` → contains \"zzz\"\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 1)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		var indented []string
		for _, ln := range strings.Split(stdout, "\n") {
			ln = strings.TrimRight(ln, "\r")
			if strings.HasPrefix(ln, "    ") {
				indented = append(indented, ln)
			}
		}
		if len(indented) != 1 || indented[0] != "    A" {
			t.Fatalf("缩进输出行=%q，期望仅 [    A]\n完整 stdout:\n%s", indented, stdout)
		}
	})
	t.Run("去完为空打印占位", func(t *testing.T) {
		installTaskVerifyFakes(t, map[string]expExecResult{
			"echo nl": {ExitCode: 0, Stdout: "\n\n"},
		})
		content := "## 验收标准\n\n### 功能验收\n\n" +
			"- A1 直译 R1：只有空行\n" +
			"  验：[auto] `echo nl` → contains \"zzz\"\n"
		dir, doc := writeVerifyPlan(t, content)
		code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 1)
		if code != 2 {
			t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "    (无输出)\n") {
			t.Fatalf("stdout 缺少无输出占位:\n%s", stdout)
		}
	})
}

func TestTaskVerifySideEffectWarn(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo deploy": {ExitCode: 0, Stdout: "deploy\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：命令含副作用词但仍执行\n" +
		"  验：[auto] `echo deploy` → rc=0\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 0)
	if code != 0 || !strings.Contains(stdout, "PASS A1") {
		t.Fatalf("退出码=%d stdout=%q stderr=%q，期望 WARN 后仍 PASS", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "WARN A1 命令含副作用词「deploy」：确认它只是本地可逆操作\n") {
		t.Fatalf("stdout 缺少副作用词 WARN:\n%s", stdout)
	}
	if got := lastVerifyLine(stdout); got != "重跑结果：PASS=1 FAIL=0 MANUAL=0 ERROR=0" {
		t.Fatalf("末行=%q，WARN 不应计入汇总", got)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("执行次数=%d，期望 1", len(fake.calls))
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyMergeOutputNewline(t *testing.T) {
	installTaskVerifyFakes(t, map[string]expExecResult{
		"echo partial": {ExitCode: 0, Stdout: "abc", Stderr: "def\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：stdout与stderr分行\n" +
		"  验：[auto] `echo partial` → contains \"zzz\"\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 5*time.Second, 10)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "    abc\n") || !strings.Contains(stdout, "    def\n") {
		t.Fatalf("stdout 与 stderr 合并时应补换行再按行打印:\n%s", stdout)
	}
	if strings.Contains(stdout, "    abcdef") {
		t.Fatalf("stdout 与 stderr 不应粘连成同一行:\n%s", stdout)
	}
}

// TestTaskVerifyRealBash 用缺省部件验真实 Git Bash 路径；低完整性 %TEMP% 下
// 测试程序起不了 MSYS bash 时明确 skip（逻辑已由假件用例覆盖）。
func TestTaskVerifyRealBash(t *testing.T) {
	if _, err := taskVerifyBash(); err != nil {
		t.Skipf("当前测试程序所在目录下 Git Bash 无法启动（Windows 低完整性 %%TEMP%% 实证 0xC0000022）；逻辑已由假件用例覆盖，真 Bash 路径在 macOS/CI 与项目内构建的 zb 上验证")
	}
	probe := exec.Command("bash", "-c", "exit 0")
	probeRes := taskVerifyRun(probe, 5*time.Second)
	if probeRes.StartErr != nil || probeRes.TimedOut || probeRes.ExitCode != 0 {
		t.Skipf("当前测试程序所在目录下 Git Bash 无法启动（Windows 低完整性 %%TEMP%% 实证 0xC0000022）；逻辑已由假件用例覆盖，真 Bash 路径在 macOS/CI 与项目内构建的 zb 上验证")
	}

	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：打印 hello\n" +
		"  验：[auto] `echo hello` → contains \"hello\"\n" +
		"- A2 直译 R1：退出码不符\n" +
		"  验：[auto] `exit 3` → rc=0\n"
	dir, doc := writeVerifyPlan(t, content)
	code, stdout, stderr := runVerifyForTest(t, doc, dir, nil, 10*time.Second, 0)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS A1 (rc=0,") || !strings.Contains(stdout, "FAIL A2 期望 rc=0 实际 rc=3\n") {
		t.Fatalf("真实 bash 判定不符:\n%s", stdout)
	}
	if !strings.Contains(stdout, "重跑结果：PASS=1 FAIL=1 MANUAL=0 ERROR=0") {
		t.Fatalf("汇总行不符:\n%s", stdout)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}
