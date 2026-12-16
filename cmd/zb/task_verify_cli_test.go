package main

// task_verify_cli_test.go：zb task verify 命令行接线单测（全部走假件，不依赖真 Git Bash）。

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const verifyCLIPlanOK = "## 验收标准\n\n### 功能验收\n\n" +
	"- A1 直译 R1：打印 hello\n" +
	"  验：[auto] `echo hello` → contains \"hello\"\n"

func writeVerifyCLIPlan(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func runTaskVerifyCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := cmdTaskVerify(args, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// TestTaskVerifyCLIDefaultDirRelative 任务文件写成相对路径、且人在子目录里
// 调用时，缺省工作目录仍要是任务文件向上找到的 git 根（不是停在子目录）。
func TestTaskVerifyCLIDefaultDirRelative(t *testing.T) {
	prevRun, prevBash := taskVerifyRun, taskVerifyBash
	t.Cleanup(func() { taskVerifyRun, taskVerifyBash = prevRun, prevBash })
	taskVerifyBash = func() (string, error) { return "bash", nil }
	var gotDir string
	taskVerifyRun = func(c *exec.Cmd, _ time.Duration) expExecResult {
		gotDir = c.Dir
		return expExecResult{ExitCode: 0, Stdout: "hello\n"}
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeVerifyCLIPlan(t, sub, "plan.md", verifyCLIPlanOK)
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(sub); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	for _, rel := range []string{"plan.md", "./plan.md"} {
		code, stdout, stderr := runTaskVerifyCLI(t, rel, "--tail", "0")
		if code != 0 {
			t.Fatalf("%s: 退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", rel, code, stdout, stderr)
		}
		// 子目录里没有 .git：工作目录里能找到 .git 才说明真的往上找到了 git 根。
		if _, err := os.Stat(filepath.Join(gotDir, ".git")); err != nil {
			t.Fatalf("%s: 工作目录 %q 不是 git 根（没往上找）: %v", rel, gotDir, err)
		}
	}
}

// TestTaskVerifyCLIOnlyBlank --only 写了但没给编号（空串、纯空白）是用法错，
// 不能当成没写而跑全量。
func TestTaskVerifyCLIOnlyBlank(t *testing.T) {
	installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hello": {ExitCode: 0, Stdout: "hello\n"},
	})
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", verifyCLIPlanOK)
	for _, args := range [][]string{{plan, "--only="}, {plan, "--only", "   "}} {
		code, stdout, stderr := runTaskVerifyCLI(t, args...)
		if code != 1 || stdout != "" || !strings.Contains(stderr, "--only 未给出编号") {
			t.Fatalf("%v: 期望退出 1 且提示未给出编号，实际 code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestTaskVerifyCLIPass(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hello": {ExitCode: 0, Stdout: "hello\n"},
	})
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", verifyCLIPlanOK)
	code, stdout, stderr := runTaskVerifyCLI(t, plan)
	if code != 0 {
		t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS A1") || !strings.Contains(stdout, "重跑结果：PASS=1 FAIL=0 MANUAL=0 ERROR=0") {
		t.Fatalf("stdout 缺 PASS 判定或汇总:\n%s", stdout)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
	if len(fake.calls) != 1 || fake.calls[0].Cmd != "echo hello" {
		t.Fatalf("执行调用=%v，期望仅 echo hello", fake.calls)
	}
}

func TestTaskVerifyCLIFail(t *testing.T) {
	installTaskVerifyFakes(t, map[string]expExecResult{
		"exit 3": {ExitCode: 3},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：退出码不符\n" +
		"  验：[auto] `exit 3` → rc=0\n"
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", content)
	code, stdout, stderr := runTaskVerifyCLI(t, plan)
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "FAIL A1 期望 rc=0 实际 rc=3\n") {
		t.Fatalf("stdout 缺 FAIL 判定:\n%s", stdout)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyCLIOldFormat(t *testing.T) {
	fake := installTaskVerifyFakes(t, nil)
	content := "## 需求点\n\n" +
		"- [x] R1 打印 hello。（来源：用户原话「打印 hello」）\n\n" +
		"## 验收标准\n\n" +
		"### 回归保障\n\n" +
		"1. `true` → rc=0\n"
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", content)
	code, stdout, stderr := runTaskVerifyCLI(t, plan)
	if code != 1 {
		t.Fatalf("退出码=%d，期望 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "功能验收") {
		t.Fatalf("stderr 未提示功能验收节: %q", stderr)
	}
	if stdout != "" {
		t.Fatalf("旧格式不应有 stdout 输出: %q", stdout)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("旧格式不应执行命令，实际调用=%v", fake.calls)
	}
}

func TestTaskVerifyCLIManualOnly(t *testing.T) {
	fake := installTaskVerifyFakes(t, nil)
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：人工\n" +
		"  验：[manual] 人工检查界面\n"
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", content)
	code, stdout, stderr := runTaskVerifyCLI(t, plan)
	if code != 1 {
		t.Fatalf("退出码=%d，期望 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "MANUAL A1 人工检查界面") {
		t.Fatalf("stdout 缺 MANUAL 行:\n%s", stdout)
	}
	if !strings.Contains(stderr, "[auto]") {
		t.Fatalf("stderr 未含 [auto] 提示: %q", stderr)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("manual 不应执行命令，实际调用=%v", fake.calls)
	}
}

func TestTaskVerifyCLIOnlyMissing(t *testing.T) {
	fake := installTaskVerifyFakes(t, nil)
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", verifyCLIPlanOK)
	code, stdout, stderr := runTaskVerifyCLI(t, plan, "--only", "A9,A8")
	if code != 1 {
		t.Fatalf("退出码=%d，期望 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "不存在") || !strings.Contains(stderr, "A9") || !strings.Contains(stderr, "A8") {
		t.Fatalf("stderr 未逐个列出不存在的编号: %q", stderr)
	}
	if stdout != "" {
		t.Fatalf("非法 --only 不应有 stdout 输出: %q", stdout)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("非法 --only 不应执行命令，实际调用=%v", fake.calls)
	}
}

func TestTaskVerifyCLIMissingFile(t *testing.T) {
	fake := installTaskVerifyFakes(t, nil)
	missing := filepath.Join(t.TempDir(), "no-such-plan.md")
	code, stdout, stderr := runTaskVerifyCLI(t, missing)
	if code != 1 {
		t.Fatalf("退出码=%d，期望 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "读取任务文件") {
		t.Fatalf("stderr 未含读取错误: %q", stderr)
	}
	if stdout != "" {
		t.Fatalf("文件不存在不应有 stdout 输出: %q", stdout)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("文件不存在不应执行命令，实际调用=%v", fake.calls)
	}
}

func TestTaskVerifyCLIFlagAfterPositionalAndOnly(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo a": {ExitCode: 0, Stdout: "a\n"},
		"echo b": {ExitCode: 0, Stdout: "b\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：打印 a\n" +
		"  验：[auto] `echo a` → contains \"a\"\n" +
		"- A2 直译 R1：打印 b\n" +
		"  验：[auto] `echo b` → contains \"b\"\n"
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", content)
	code, stdout, stderr := runTaskVerifyCLI(t, plan, "--only", "A2", "--timeout", "3s")
	if code != 0 {
		t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS A2") || strings.Contains(stdout, "A1") {
		t.Fatalf("--only A2 输出不符:\n%s", stdout)
	}
	if len(fake.calls) != 1 || fake.calls[0].Cmd != "echo b" {
		t.Fatalf("执行调用=%v，期望仅 echo b", fake.calls)
	}
	if fake.calls[0].Timeout != 3*time.Second {
		t.Fatalf("Timeout=%v，期望 3s（flag 在位置参数后应生效）", fake.calls[0].Timeout)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyCLIDefaultDirGitRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan := writeVerifyCLIPlan(t, root, filepath.Join("task", "x.md"), verifyCLIPlanOK)
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hello": {ExitCode: 0, Stdout: "hello\n"},
	})
	code, stdout, stderr := runTaskVerifyCLI(t, plan)
	if code != 0 {
		t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("执行次数=%d，期望 1", len(fake.calls))
	}
	if fake.calls[0].Dir != root {
		t.Fatalf("缺省目录=%q，期望 git 根 %q", fake.calls[0].Dir, root)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyCLIExplicitDir(t *testing.T) {
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", verifyCLIPlanOK)
	work := t.TempDir()
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hello": {ExitCode: 0, Stdout: "hello\n"},
	})
	code, stdout, stderr := runTaskVerifyCLI(t, plan, "--dir", work)
	if code != 0 {
		t.Fatalf("退出码=%d，期望 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("执行次数=%d，期望 1", len(fake.calls))
	}
	if fake.calls[0].Dir != work {
		t.Fatalf("--dir 传递目录=%q，期望 %q", fake.calls[0].Dir, work)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}

func TestTaskVerifyCLIUsage(t *testing.T) {
	var buf bytes.Buffer
	taskUsage(&buf)
	if !strings.Contains(buf.String(), "verify") || !strings.Contains(buf.String(), "zb task verify") {
		t.Fatalf("taskUsage 未包含 verify 用法:\n%s", buf.String())
	}
	// --help / -h：用法打到 stdout 返回 0（stderr 空），与 check 一致；其它用法错误仍走 stderr 返回 1。
	for _, h := range []string{"--help", "-h"} {
		var out, errBuf bytes.Buffer
		if code := cmdTaskVerify([]string{h}, &out, &errBuf); code != 0 {
			t.Fatalf("task verify %s 退出码=%d，期望 0", h, code)
		}
		if !strings.Contains(out.String(), "zb task verify") || errBuf.Len() != 0 {
			t.Fatalf("task verify %s 应把用法打到 stdout 且 stderr 为空: stdout=%q stderr=%q", h, out.String(), errBuf.String())
		}
	}
	var out, errBuf bytes.Buffer
	if code := cmdTaskVerify([]string{"--bogus"}, &out, &errBuf); code != 1 {
		t.Fatalf("task verify 未知 flag 退出码=%d，期望 1", code)
	}
	if !strings.Contains(errBuf.String(), "flag provided but not defined") || out.Len() != 0 {
		t.Fatalf("未知 flag 应走 stderr: stdout=%q stderr=%q", out.String(), errBuf.String())
	}
}

func TestTaskVerifyCLINoArgs(t *testing.T) {
	fake := installTaskVerifyFakes(t, nil)
	var out, errBuf bytes.Buffer
	code := cmdTask([]string{"verify"}, &out, &errBuf)
	if code != 1 {
		t.Fatalf("zb task verify 不带参数退出码=%d，期望 1", code)
	}
	if !strings.Contains(errBuf.String(), "任务文件") {
		t.Fatalf("stderr 应提示缺任务文件参数: %q", errBuf.String())
	}
	if len(fake.calls) != 0 {
		t.Fatalf("无参数不应执行命令，实际调用=%v", fake.calls)
	}
}

func TestTaskVerifyCLIValidationErrors(t *testing.T) {
	installTaskVerifyFakes(t, map[string]expExecResult{
		"echo hello": {ExitCode: 0, Stdout: "hello\n"},
	})
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", verifyCLIPlanOK)
	cases := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{"timeout 非正", []string{plan, "--timeout", "0s"}, "timeout"},
		{"tail 为负", []string{plan, "--tail", "-1"}, "tail"},
		{"工作目录不存在", []string{plan, "--dir", filepath.Join(t.TempDir(), "no-such-dir")}, "工作目录"},
		{"多余位置参数", []string{plan, plan}, "任务文件"},
		{"未知 flag", []string{plan, "--bogus"}, "bogus"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := cmdTaskVerify(c.args, &out, &errBuf)
			if code != 1 {
				t.Fatalf("退出码=%d，期望 1（stdout=%q stderr=%q）", code, out.String(), errBuf.String())
			}
			if !strings.Contains(errBuf.String(), c.wantStderr) {
				t.Fatalf("stderr=%q，应含 %q", errBuf.String(), c.wantStderr)
			}
		})
	}
}

func TestTaskVerifyCLIOnlyUnselectedProblems(t *testing.T) {
	fake := installTaskVerifyFakes(t, map[string]expExecResult{
		"echo ok": {ExitCode: 0, Stdout: "ok\n"},
	})
	content := "## 验收标准\n\n### 功能验收\n\n" +
		"- A1 直译 R1：好条目\n" +
		"  验：[auto] `echo ok` → contains \"ok\"\n" +
		"- A2 直译 R2：坏期望\n" +
		"  验：[auto] `echo bad` → 大于 3\n"
	dir := t.TempDir()
	plan := writeVerifyCLIPlan(t, dir, "plan.md", content)
	code, stdout, stderr := runTaskVerifyCLI(t, plan, "--only", "A1")
	if code != 2 {
		t.Fatalf("退出码=%d，期望 2\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "PASS A1") || !strings.Contains(stdout, "FAIL A2") || !strings.Contains(stdout, "未选中，未执行") {
		t.Fatalf("未选中坏条目应 FAIL 并说明未执行:\n%s", stdout)
	}
	if len(fake.calls) != 1 || fake.calls[0].Cmd != "echo ok" {
		t.Fatalf("执行调用=%v，期望仅 echo ok", fake.calls)
	}
	if stderr != "" {
		t.Fatalf("stderr 应为空，实际: %q", stderr)
	}
}
