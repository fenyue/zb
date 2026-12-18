package main

// opensync_fix_cli_test.go：2026-12-18 三路评审修正的 CLI 级回归测试
// （暂存区扫描、前置退出码、--commit 行为、提交失败还原、测试后复检、
// 永不强推、核验注入、测试输出脱敏/超时、ssh 环境清理、pushurl 核验、
// mirror 拒绝、路线顺序与 state）。密钥形态串一律运行时拼接。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
)

func opensyncTestGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func opensyncTestGitExit(t *testing.T, dir string, args ...string) int {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	t.Fatalf("运行 git %v 失败: %v", args, err)
	return -1
}

// opensyncTestEnableFakeGit 把测试二进制副本改名 git(.exe) 放到 PATH 最前，
// 配合 ZB_TEST_REAL_GIT 让假 git 只拦截 ls-remote，其余子命令透传真 git。
func opensyncTestEnableFakeGit(t *testing.T, mode string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if abs, aerr := filepath.Abs(realGit); aerr == nil {
		realGit = abs
	}
	dir := filepath.Join(t.TempDir(), "fakegit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dst, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(fakeGitEnv, mode)
	t.Setenv(realGitEnv, realGit)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func opensyncTestReadState(t *testing.T, root string) (last string, err error) {
	t.Helper()
	data, readErr := os.ReadFile(filepath.Join(root, "opensync.state.json"))
	if readErr != nil {
		return "", readErr
	}
	var st struct {
		LastOKStrategy string `json:"last_ok_strategy"`
		At             string `json:"at"`
	}
	if unmarshalErr := json.Unmarshal(data, &st); unmarshalErr != nil {
		return "", unmarshalErr
	}
	return st.LastOKStrategy, nil
}

func TestOpensyncCheckScansIndex(t *testing.T) {
	opensyncTestEnv(t)
	root := t.TempDir()
	repo := opensyncTestRepo(t, filepath.Join(root, "repo"))
	secret := opensyncTestRuntimeSecret("sk-", "zx9kp2qw7rt4yb8nm3vc6hf5")
	if len(guard.FindSecretHits(secret)) == 0 {
		t.Fatal("夹具密钥串未被 guard.FindSecretHits 命中")
	}
	// 暂存区里有密钥形态内容，工作区随后改干净但不暂存 → 索引仍是被推送版本。
	opensyncTestWrite(t, repo, "leak.txt", "token = "+secret+"\n")
	// 两个二进制文件（a.bin 工作区改动后与暂存区都仍是二进制）用于锁去重与排序。
	if err := os.WriteFile(filepath.Join(repo, "a.bin"), []byte{0x00, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "b.bin"), []byte{0x00, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	opensyncTestStage(t, repo)
	opensyncTestWrite(t, repo, "leak.txt", "clean now\n")
	if err := os.WriteFile(filepath.Join(repo, "a.bin"), []byte{0x00, 0x03, 0x04}, 0o644); err != nil {
		t.Fatal(err)
	}
	opensyncTestWrite(t, root, "words.txt", "zzzneutralword\n")
	cfg := filepath.Join(root, "opensync.json")
	opensyncTestWriteJSON(t, cfg, map[string]any{
		"open_repo":   "repo",
		"words_files": []string{"words.txt"},
	})

	code, out, errOut := opensyncTestCheck(t, "--config", cfg)
	if code != 2 {
		t.Fatalf("暂存区含密钥应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(out, "暂存区") || !strings.Contains(out, "leak.txt:1") {
		t.Fatalf("命中输出应标注暂存区与位置：%q", out)
	}
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("输出泄漏完整密钥串")
	}

	jcode, jout, jerr := opensyncTestCheck(t, "--config", cfg, "--json")
	if jcode != 2 {
		t.Fatalf("--json 暂存区含密钥应 exit 2，得 %d（stderr=%q）", jcode, jerr)
	}
	var rep struct {
		OK   bool `json:"ok"`
		Hits []struct {
			Path    string `json:"path"`
			Line    int    `json:"line"`
			Kind    string `json:"kind"`
			Rule    string `json:"rule"`
			Snippet string `json:"snippet"`
			Source  string `json:"source"`
		} `json:"hits"`
		BinarySkipped      int      `json:"binary_skipped"`
		BinarySkippedFiles []string `json:"binary_skipped_files"`
	}
	if err := json.Unmarshal([]byte(jout), &rep); err != nil {
		t.Fatalf("--json stdout 非法 JSON: %v（%q）", err, jout)
	}
	if rep.OK || len(rep.Hits) != 1 || rep.Hits[0].Path != "leak.txt" ||
		rep.Hits[0].Line != 1 || rep.Hits[0].Kind != "secret" || rep.Hits[0].Source != "暂存区" {
		t.Fatalf("--json 暂存区命中字段不符：%+v", rep)
	}
	// 二进制未扫清单：按路径排序，且 a.bin 工作区与暂存区都为二进制只计一次。
	if rep.BinarySkipped != 2 || rep.BinarySkippedFiles == nil ||
		len(rep.BinarySkippedFiles) != 2 ||
		rep.BinarySkippedFiles[0] != "a.bin" || rep.BinarySkippedFiles[1] != "b.bin" {
		t.Fatalf("binary_skipped_files 应为去重排序后的 [a.bin b.bin]（binary_skipped=2）：%s", jout)
	}
}

func TestOpensyncPushPrecheckExits(t *testing.T) {
	t.Run("分支不对", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		fx.writeConfig(t, nil)
		opensyncTestGit(t, fx.repo, "checkout", "-q", "-b", "feature")
		headBefore := opensyncTestHead(t, fx.repo)
		refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 3 {
			t.Fatalf("分支不等于 open_branch 应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rep := opensyncParsePushJSON(t, out)
		if rep.OK || rep.StepStopped != "precheck" {
			t.Fatalf("分支不对报告字段不符：%+v", rep)
		}
		if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
			t.Fatalf("前置不过远端不应变化：%q -> %q", refsBefore, refsAfter)
		}
		if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
			t.Fatalf("前置不过本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
		}
	})

	t.Run("已跟踪改动未给commit", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		fx.writeConfig(t, nil)
		opensyncTestWrite(t, fx.repo, "README.md", "dirty worktree\n")
		headBefore := opensyncTestHead(t, fx.repo)
		refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 3 {
			t.Fatalf("已跟踪改动且未给 --commit 应 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rep := opensyncParsePushJSON(t, out)
		if rep.OK || rep.StepStopped != "precheck" {
			t.Fatalf("改动未提交报告字段不符：%+v", rep)
		}
		if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
			t.Fatalf("前置不过远端不应变化：%q -> %q", refsBefore, refsAfter)
		}
		if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
			t.Fatalf("前置不过本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
		}
	})

	t.Run("只给message", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		fx.writeConfig(t, nil)
		refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")
		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--message", "msg", "--json")
		if code != 2 {
			t.Fatalf("只给 --message 不给 --commit 应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rep := opensyncParsePushJSON(t, out)
		if rep.OK || rep.StepStopped != "usage" {
			t.Fatalf("用法错报告字段不符：%+v", rep)
		}
		// 显式空 --message 同样视为只给了 --message。
		code2, out2, errOut2 := opensyncTestPush(t, "--config", fx.cfgPath, "--message", "", "--json")
		if code2 != 2 {
			t.Fatalf("显式空 --message 不给 --commit 也应 exit 2，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
		}
		if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
			t.Fatalf("用法错远端不应变化：%q -> %q", refsBefore, refsAfter)
		}
	})
}

func TestOpensyncPushCommitTrackedOnly(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	// 仓库级 followTags=true + 本地标签：推送命令必须显式 -c push.followTags=false。
	opensyncTestGit(t, fx.repo, "config", "push.followTags", "true")
	// 附注标签才会被 push.followTags=true 跟随；轻量标签锁不住该配置。
	opensyncTestGit(t, fx.repo, "tag", "-a", "local-tag", "-m", "local")
	opensyncTestWrite(t, fx.repo, "README.md", "hello updated\n")
	opensyncTestWrite(t, fx.repo, "notes.tmp", "untracked artifact\n")
	headBefore := opensyncTestHead(t, fx.repo)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--commit", "--message", "update readme", "--json")
	if code != 0 {
		t.Fatalf("--commit 应推送成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	headAfter := opensyncTestHead(t, fx.repo)
	if headAfter == headBefore {
		t.Fatalf("--commit 应产生新提交（HEAD 仍为 %s）", headBefore)
	}
	rep := opensyncParsePushJSON(t, out)
	if !rep.OK || rep.StepStopped != "" || rep.LocalHead != headAfter || rep.RemoteHead != headAfter {
		t.Fatalf("成功报告字段不符：%+v", rep)
	}
	if !containsString(rep.UntrackedFiles, "notes.tmp") {
		t.Fatalf("报告应列出未跟踪文件 notes.tmp：%+v", rep.UntrackedFiles)
	}
	if !strings.Contains(errOut, "未跟踪，未纳入: notes.tmp") {
		t.Fatalf("进度应列出未跟踪文件：%q", errOut)
	}
	committed := opensyncTestGitOut(t, fx.repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")
	if !strings.Contains(committed, "README.md") || strings.Contains(committed, "notes.tmp") {
		t.Fatalf("--commit 只应提交已跟踪改动，实际提交文件：%q", committed)
	}
	if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != headAfter+" refs/heads/main" {
		t.Fatalf("远端分支应指向新提交 %s，得 %q", headAfter, refs)
	}
	if tagRefs := opensyncTestBareRef(t, fx.bare, "refs/tags/local-tag"); tagRefs != "" {
		t.Fatalf("push.followTags 未关闭，远端出现了标签：%q", tagRefs)
	}

	// 紧接着再跑一次（不带 --commit）应 exit 0。
	code2, out2, errOut2 := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code2 != 0 {
		t.Fatalf("提交后立即再推送应 exit 0，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestOpensyncPushCommitFailureRestoresIndex(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	opensyncTestWrite(t, fx.repo, "README.md", "modified again\n")
	hookDir := filepath.Join(fx.repo, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hookDir, "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho pre-commit boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--commit", "--message", "should fail", "--json")
	if code != 1 {
		t.Fatalf("提交失败应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "commit" || !strings.Contains(rep.Error, "提交失败") {
		t.Fatalf("提交失败报告字段不符：%+v", rep)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("提交失败不应产生新提交：%s -> %s", headBefore, headAfter)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("提交失败远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
	content, err := os.ReadFile(filepath.Join(fx.repo, "README.md"))
	if err != nil || string(content) != "modified again\n" {
		t.Fatalf("工作区文件不应被改动：err=%v content=%q", err, content)
	}
	if rc := opensyncTestGitExit(t, fx.repo, "diff", "--cached", "--quiet"); rc != 0 {
		t.Fatalf("暂存区应还原到 add -u 之前（无暂存改动），git diff --cached --quiet rc=%d", rc)
	}
	if rc := opensyncTestGitExit(t, fx.repo, "diff", "--quiet"); rc != 1 {
		t.Fatalf("工作区改动应仍在，git diff --quiet rc=%d", rc)
	}
}

func TestOpensyncPushRescansAfterTests(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	secret := opensyncTestRuntimeSecret("sk-", "qw7er8ty9ui0op1as2df3gh4")
	if len(guard.FindSecretHits(secret)) == 0 {
		t.Fatal("夹具密钥串未被 guard.FindSecretHits 命中")
	}
	fx.writeConfig(t, map[string]any{
		"test_cmd": "echo token = " + secret + " > README.md",
	})
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--commit", "--message", "test write", "--json")
	if code != 2 {
		t.Fatalf("测试写入密钥后复检应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "check" || rep.Check == nil || len(rep.Check.Hits) == 0 {
		t.Fatalf("测试后复检报告字段不符：%+v", rep)
	}
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("复检报告泄漏完整密钥串")
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("复检有命中不应提交：%s -> %s", headBefore, headAfter)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("复检有命中远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
}

func TestOpensyncPushNeverForce(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	if code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json"); code != 0 {
		t.Fatalf("初始推送应成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	// 另一个克隆推一条新提交，使远端分支比本地新。
	other := filepath.Join(fx.root, "other")
	if out, err := exec.Command("git", "clone", "-q", "-b", "main", fx.bare, other).CombinedOutput(); err != nil {
		t.Fatalf("clone 裸库失败: %v\n%s", err, out)
	}
	opensyncTestGit(t, other, "config", "user.email", "o@example.com")
	opensyncTestGit(t, other, "config", "user.name", "o")
	opensyncTestWrite(t, other, "other.txt", "remote ahead\n")
	opensyncTestStage(t, other)
	opensyncTestGit(t, other, "commit", "-q", "-m", "remote ahead")
	opensyncTestGit(t, other, "push", "-q", "origin", "main")
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")
	headBefore := opensyncTestHead(t, fx.repo)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 5 {
		t.Fatalf("远端比本地新且永不 force 应 exit 5，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "push" {
		t.Fatalf("非快进被拒报告字段不符：%+v", rep)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("严禁强推：远端引用不应变化 %q -> %q", refsBefore, refsAfter)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
	}
}

func TestOpensyncPushVerify(t *testing.T) {
	t.Run("远端提交号不一致", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		fx.writeConfig(t, nil)
		head := opensyncTestHead(t, fx.repo)
		opensyncTestEnableFakeGit(t, "ls-remote-mismatch")

		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 6 {
			t.Fatalf("核验返回不同提交号应 exit 6，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rep := opensyncParsePushJSON(t, out)
		if rep.OK || rep.StepStopped != "verify" || rep.LocalHead != head ||
			rep.RemoteHead != strings.Repeat("0", 40) || !strings.Contains(rep.Error, "不一致") {
			t.Fatalf("核验不一致报告字段不符：%+v", rep)
		}
		// 推送本身已成功（核验失败不改变「这条路能推」的事实，state 仍写入）。
		if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
			t.Fatalf("推送应已更新远端到 %s，得 %q", head, refs)
		}
		state, err := opensyncTestReadState(t, fx.root)
		if err != nil {
			t.Fatalf("核验失败后 state 应仍写入：%v", err)
		}
		if state != "direct" {
			t.Fatalf("state 应记录成功路线 direct，得 %q", state)
		}
	})

	t.Run("核验命令失败", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		fx.writeConfig(t, nil)
		head := opensyncTestHead(t, fx.repo)
		opensyncTestEnableFakeGit(t, "ls-remote-fail")

		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 1 {
			t.Fatalf("核验命令失败应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rep := opensyncParsePushJSON(t, out)
		if rep.OK || rep.StepStopped != "verify" || !strings.Contains(rep.Error, "无法核验") {
			t.Fatalf("核验失败报告字段不符：%+v", rep)
		}
		if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
			t.Fatalf("推送应已更新远端到 %s，得 %q", head, refs)
		}
	})
}

func TestOpensyncPushTestOutputRedacted(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	outSecret := opensyncTestRuntimeSecret("sk-", "qw7er8ty9ui0op1as2df3gh4")
	errSecret := opensyncTestRuntimeSecret("ghp_", "b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6")
	if len(guard.FindSecretHits(outSecret)) == 0 || len(guard.FindSecretHits(errSecret)) == 0 {
		t.Fatal("夹具密钥串未被 guard.FindSecretHits 命中")
	}
	fx.writeConfig(t, map[string]any{
		"test_cmd": fmt.Sprintf("echo %s && echo %s 1>&2", outSecret, errSecret),
	})
	head := opensyncTestHead(t, fx.repo)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 0 {
		t.Fatalf("测试输出含密钥也应推送成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	for _, s := range []string{outSecret, errSecret} {
		if strings.Contains(out, s) || strings.Contains(errOut, s) {
			t.Fatalf("测试命令输出泄漏密钥明文（stdout=%q stderr=%q）", out, errOut)
		}
	}
	if !strings.Contains(errOut, "[REDACTED]") {
		t.Fatalf("测试输出应脱敏后转发：%q", errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if !rep.OK || rep.Tests.Skipped || rep.Tests.ExitCode != 0 || rep.Tests.TimedOut {
		t.Fatalf("测试成功报告字段不符：%+v", rep)
	}
	if strings.Contains(rep.Tests.Command, outSecret) || strings.Contains(rep.Tests.Command, errSecret) {
		t.Fatalf("报告 tests.command 泄漏密钥明文：%q", rep.Tests.Command)
	}
	if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
		t.Fatalf("远端应指向本地 HEAD %s，得 %q", head, refs)
	}
}

func TestOpensyncPushTestTimeout(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
	pidFile := filepath.Join(fx.root, "timeout.pid")
	t.Setenv(fakeSSHEnv, "hang")
	t.Setenv(fakeSSHArgsEnv, "")
	t.Setenv(fakeSSHPIDEnv, pidFile)
	t.Setenv(fakeSSHExtraStderrEnv, "")
	t.Setenv(fakeCredEnv, "")
	fx.writeConfig(t, map[string]any{
		"test_cmd":         `"` + helper + `"`,
		"test_timeout_sec": 1,
	})
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	start := time.Now()
	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	elapsed := time.Since(start)
	if code != 4 {
		t.Fatalf("测试超时应 exit 4，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "tests" || !rep.Tests.TimedOut || rep.Tests.Skipped {
		t.Fatalf("测试超时报告字段不符：%+v", rep)
	}
	if elapsed < 500*time.Millisecond || elapsed > 30*time.Second {
		t.Fatalf("测试超时应在合理时间内返回，实际耗时 %v", elapsed)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("测试超时不应产生新提交：%s -> %s", headBefore, headAfter)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("测试超时远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
	pidData, err := os.ReadFile(pidFile)
	if err == nil {
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidData)))
		if parseErr != nil {
			t.Fatalf("超时子进程 PID 文件非法: %v（%q）", parseErr, pidData)
		}
		t.Cleanup(func() {
			if testPIDAlive(pid) {
				testKillPID(pid)
			}
		})
		if testPIDAlive(pid) {
			t.Fatalf("测试超时后子进程 %d 仍存活（进程树未被整树击杀）", pid)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("读取超时子进程 PID 文件失败: %v", err)
	}
}

func TestOpensyncPushInheritedSSHEnvCleared(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
	keyPath := filepath.Join(fx.root, "id_test_key")
	if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyAbs, err := filepath.Abs(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(fx.root, "ssh-args.txt")
	fx.writeConfig(t, map[string]any{
		"strategies":       []string{"ssh", "direct"},
		"ssh_push_url":     "ssh://git@example.invalid:22/x.git",
		"push_timeout_sec": 5,
		"credentials": map[string]string{
			"ssh_key":     "id_test_key",
			"ssh_program": helper,
		},
	})
	head := opensyncTestHead(t, fx.repo)
	// 测试进程预置错误的 GIT_SSH_COMMAND 与 GIT_SSH：ssh 路线必须清掉它们。
	t.Setenv("GIT_SSH_COMMAND", `"bad-ssh" -i "bad-key" -o StrictHostKeyChecking=no`)
	t.Setenv("GIT_SSH", "bad-ssh")
	t.Setenv(fakeSSHEnv, "fail")
	t.Setenv(fakeSSHArgsEnv, argsFile)
	t.Setenv(fakeSSHPIDEnv, "")
	t.Setenv(fakeSSHExtraStderrEnv, "")
	t.Setenv(fakeCredEnv, "")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 0 {
		t.Fatalf("ssh 失败后 direct 应成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
		t.Fatalf("direct 回退应更新远端到 %s，得 %q", head, refs)
	}
	argsData, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("假 ssh 未写参数记录: %v", err)
	}
	argsText := string(argsData)
	normArgs := strings.ToLower(strings.ReplaceAll(argsText, `\`, "/"))
	for _, want := range []string{
		strings.ToLower(filepath.ToSlash(helper)),
		strings.ToLower(filepath.ToSlash(keyAbs)),
		"stricthostkeychecking=accept-new",
		"batchmode=yes",
	} {
		if !strings.Contains(normArgs, want) {
			t.Fatalf("假 ssh 参数缺 %q：%q", want, argsText)
		}
	}
	for _, bad := range []string{"bad-ssh", "bad-key", "stricthostkeychecking=no"} {
		if strings.Contains(strings.ToLower(argsText), bad) {
			t.Fatalf("继承的 ssh 环境变量泄漏到 ssh 路线（%q）：%q", bad, argsText)
		}
	}
}

func TestOpensyncPushUsesPushURL(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	pushBare := filepath.Join(fx.root, "push-remote.git")
	if err := os.MkdirAll(pushBare, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, pushBare, "init", "--bare", "-q")
	opensyncTestGit(t, fx.repo, "remote", "set-url", "--push", "origin", pushBare)
	fx.writeConfig(t, nil)
	head := opensyncTestHead(t, fx.repo)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 0 {
		t.Fatalf("pushurl 与抓取地址不同应推送并核验成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if !rep.OK || rep.LocalHead != head || rep.RemoteHead != head {
		t.Fatalf("核验应读 pushurl 并匹配本地 HEAD %s：%+v", head, rep)
	}
	if refs := opensyncTestBareRef(t, pushBare, "refs/heads/main"); refs != head+" refs/heads/main" {
		t.Fatalf("pushurl 远端应指向 %s，得 %q", head, refs)
	}
	if fetchRefs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); fetchRefs != "" {
		t.Fatalf("抓取地址远端不应被推送：%q", fetchRefs)
	}
}

func TestOpensyncPushRefusesMirrorRemote(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	opensyncTestGit(t, fx.repo, "config", "remote.origin.mirror", "true")
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 3 {
		t.Fatalf("mirror 远端应拒绝推送 exit 3，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "precheck" ||
		(!strings.Contains(rep.Error, "mirror") && !strings.Contains(rep.Error, "镜像")) {
		t.Fatalf("mirror 拒绝报告字段不符：%+v", rep)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("mirror 拒绝后远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("mirror 拒绝后本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
	}

	// ssh 路线用的推送地址（ssh_push_url）配置 mirror=true 时同样拒绝推送。
	fx2 := opensyncNewPushFixture(t)
	helper := opensyncTestCopySelf(t, filepath.Join(fx2.root, "bin"))
	if err := os.WriteFile(filepath.Join(fx2.root, "id_test_key"), []byte("placeholder key bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshURL := "ssh://git@example.invalid:22/x.git"
	fx2.writeConfig(t, map[string]any{
		"strategies":   []string{"ssh"},
		"ssh_push_url": sshURL,
		"credentials":  map[string]string{"ssh_key": "id_test_key", "ssh_program": helper},
	})
	opensyncTestGit(t, fx2.repo, "config", "remote."+sshURL+".mirror", "true")
	headBefore2 := opensyncTestHead(t, fx2.repo)
	refsBefore2 := opensyncTestBareRef(t, fx2.bare, "refs/heads/main")

	code2, out2, errOut2 := opensyncTestPush(t, "--config", fx2.cfgPath, "--json")
	if code2 != 3 {
		t.Fatalf("ssh_push_url mirror 远端应拒绝推送 exit 3，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
	rep2 := opensyncParsePushJSON(t, out2)
	if rep2.OK || rep2.StepStopped != "precheck" ||
		(!strings.Contains(rep2.Error, "mirror") && !strings.Contains(rep2.Error, "镜像")) {
		t.Fatalf("ssh mirror 拒绝报告字段不符：%+v", rep2)
	}
	if refsAfter2 := opensyncTestBareRef(t, fx2.bare, "refs/heads/main"); refsAfter2 != refsBefore2 {
		t.Fatalf("ssh mirror 拒绝后远端不应变化：%q -> %q", refsBefore2, refsAfter2)
	}
	if headAfter2 := opensyncTestHead(t, fx2.repo); headAfter2 != headBefore2 {
		t.Fatalf("ssh mirror 拒绝后本地 HEAD 不应变化：%s -> %s", headBefore2, headAfter2)
	}
}

func TestOpensyncPushRouteOrderAndState(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
	keyPath := filepath.Join(fx.root, "id_test_key")
	if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(fx.root, "opensync.state.json")
	if err := os.WriteFile(stateFile, []byte(`{"last_ok_strategy":"ssh","at":"2026-01-01T00:00:00Z"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(fx.root, "ssh-args.txt")
	fx.writeConfig(t, map[string]any{
		"strategies":       []string{"direct", "ssh"},
		"ssh_push_url":     "ssh://git@example.invalid:22/x.git",
		"push_timeout_sec": 5,
		"credentials": map[string]string{
			"ssh_key":     "id_test_key",
			"ssh_program": helper,
		},
	})
	t.Setenv(fakeSSHEnv, "fail")
	t.Setenv(fakeSSHArgsEnv, argsFile)
	t.Setenv(fakeSSHPIDEnv, "")
	t.Setenv(fakeSSHExtraStderrEnv, "")
	t.Setenv(fakeCredEnv, "")
	head := opensyncTestHead(t, fx.repo)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 0 {
		t.Fatalf("ssh 先失败后 direct 应成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if !rep.OK || len(rep.Strategies) != 2 ||
		rep.Strategies[0].Name != "ssh" || rep.Strategies[0].Status != "failed" ||
		rep.Strategies[1].Name != "direct" || rep.Strategies[1].Status != "ok" {
		t.Fatalf("路线顺序应 ssh 优先再 direct：%+v", rep.Strategies)
	}
	if _, err := os.Stat(argsFile); err != nil {
		t.Fatalf("假 ssh 未被先行尝试（参数记录缺失）：%v", err)
	}
	if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
		t.Fatalf("direct 应更新远端到 %s，得 %q", head, refs)
	}
	state, err := opensyncTestReadState(t, fx.root)
	if err != nil {
		t.Fatalf("读取 state: %v", err)
	}
	if state != "direct" {
		t.Fatalf("state 应更新为成功路线 direct，得 %q", state)
	}
}

// TestOpensyncPushCommitFailureKeepsPriorStaging 锁定提交失败时暂存区精确还原
// 到 add -u 之前：此前手工暂存的新文件仍在、内容不变，已跟踪改动回到未暂存，
// 工作区不动，远端不变。
func TestOpensyncPushCommitFailureKeepsPriorStaging(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	opensyncTestWrite(t, fx.repo, "staged-new.txt", "new staged content\n")
	opensyncTestGit(t, fx.repo, "add", "staged-new.txt")
	opensyncTestWrite(t, fx.repo, "README.md", "tracked modified\n")
	stagedBefore := opensyncTestGitOut(t, fx.repo, "diff", "--cached", "--name-only")
	if stagedBefore != "staged-new.txt" {
		t.Fatalf("夹具暂存区应只有 staged-new.txt，得 %q", stagedBefore)
	}
	hookDir := filepath.Join(fx.repo, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hookDir, "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho pre-commit boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--commit", "--message", "should fail", "--json")
	if code != 1 {
		t.Fatalf("提交失败应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "commit" || !strings.Contains(rep.Error, "提交失败") {
		t.Fatalf("提交失败报告字段不符：%+v", rep)
	}
	stagedAfter := opensyncTestGitOut(t, fx.repo, "diff", "--cached", "--name-only")
	if stagedAfter != stagedBefore {
		t.Fatalf("提交失败后暂存清单应与运行前一致：before=%q after=%q", stagedBefore, stagedAfter)
	}
	if showed := opensyncTestGitOut(t, fx.repo, "show", ":staged-new.txt"); showed != "new staged content" {
		t.Fatalf("此前手工暂存的新文件内容不应丢失，得 %q", showed)
	}
	if rc := opensyncTestGitExit(t, fx.repo, "diff", "--cached", "--quiet"); rc != 1 {
		t.Fatalf("新文件应仍处于已暂存状态，git diff --cached --quiet rc=%d", rc)
	}
	if unstaged := opensyncTestGitOut(t, fx.repo, "diff", "--name-only"); unstaged != "README.md" {
		t.Fatalf("已跟踪改动应回到未暂存状态，得 %q", unstaged)
	}
	readme, err := os.ReadFile(filepath.Join(fx.repo, "README.md"))
	if err != nil || string(readme) != "tracked modified\n" {
		t.Fatalf("工作区 README.md 不应被改动：err=%v content=%q", err, readme)
	}
	newFile, err := os.ReadFile(filepath.Join(fx.repo, "staged-new.txt"))
	if err != nil || string(newFile) != "new staged content\n" {
		t.Fatalf("工作区新文件不应被改动：err=%v content=%q", err, newFile)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("提交失败不应产生新提交：%s -> %s", headBefore, headAfter)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("提交失败远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
}

// TestOpensyncPushHidesURLCredentials 锁定核验失败错误里的网址凭据被整体
// 打码：推送地址是带运行时拼接用户与口令的不可达 https 地址，错误经
// GIT_CONFIG_VALUE_0 注入、响应文本由假 git 模拟连接失败写出，stdout 与
// stderr 都不得出现口令（与用户名）明文。
func TestOpensyncPushHidesURLCredentials(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	user := opensyncTestRuntimeSecret("zbuser", "7f3a9c")
	pass := opensyncTestRuntimeSecret("zbpass", "9d4e1b7a")
	pushURL := "https://" + user + ":" + pass + "@127.0.0.1:1/x.git"
	opensyncTestGit(t, fx.repo, "remote", "set-url", "--push", "origin", pushURL)
	fx.writeConfig(t, map[string]any{"strategies": []string{"direct"}})
	// 假 git 让 push 假装成功、ls-remote 把注入的推送地址写进错误输出。
	opensyncTestEnableFakeGit(t, "push-ok")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 1 {
		t.Fatalf("核验失败应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "verify" {
		t.Fatalf("核验失败报告字段不符：%+v", rep)
	}
	if strings.Contains(out, pass) || strings.Contains(errOut, pass) {
		t.Fatalf("stdout/stderr 泄漏口令明文：stdout=%q stderr=%q", out, errOut)
	}
	if strings.Contains(out, user) || strings.Contains(errOut, user) {
		t.Fatalf("stdout/stderr 泄漏用户名原文：stdout=%q stderr=%q", out, errOut)
	}
	if !strings.Contains(errOut, "[REDACTED]") {
		t.Fatalf("错误输出应含脱敏占位符：%q", errOut)
	}
}

// TestOpensyncPushRefusesMultiplePushURL 锁定远端配置多个推送地址时在推送
// 之前拒绝（退出码 1，说明核验只认一个），远端不变。
func TestOpensyncPushRefusesMultiplePushURL(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	push2 := filepath.Join(fx.root, "remote2.git")
	if err := os.MkdirAll(push2, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, push2, "init", "--bare", "-q")
	opensyncTestGit(t, fx.repo, "remote", "set-url", "--add", "--push", "origin", fx.bare)
	opensyncTestGit(t, fx.repo, "remote", "set-url", "--add", "--push", "origin", push2)
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 1 {
		t.Fatalf("多个推送地址应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "precheck" ||
		!strings.Contains(rep.Error, "多个推送地址") || !strings.Contains(rep.Error, "核验只认一个") {
		t.Fatalf("多推送地址报告字段不符：%+v", rep)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("拒绝后远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
	if refs2 := opensyncTestBareRef(t, push2, "refs/heads/main"); refs2 != "" {
		t.Fatalf("拒绝后第二个远端不应变化：%q", refs2)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("拒绝后本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
	}
}

// opensyncFakeGitRecord 是假 git 记录的一条核验调用（参数与相关环境）。
type opensyncFakeGitRecord struct {
	Args []string          `json:"args"`
	Env  map[string]string `json:"env"`
}

func opensyncTestReadFakeGitRecord(t *testing.T, path string) opensyncFakeGitRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取假 git 核验记录失败: %v", err)
	}
	var rec opensyncFakeGitRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("解析假 git 核验记录失败: %v", err)
	}
	return rec
}

func opensyncTestPreCommitFailHook(t *testing.T, repo string) {
	t.Helper()
	hookDir := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hookDir, "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho pre-commit boom >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestOpensyncPushCommitFailureSameSizeChange 锁定提交失败还原索引时恢复原
// 修改时间：同字节数的已跟踪改动在还原后仍显示为未暂存改动（不被 racy clean
// 误判为干净），且索引文件的修改时间回到运行前的值。
func TestOpensyncPushCommitFailureSameSizeChange(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	original := "hello opensync\n"
	modified := "HELLO opensync\n"
	if len(original) != len(modified) {
		t.Fatalf("夹具必须同字节数：%d vs %d", len(original), len(modified))
	}
	opensyncTestWrite(t, fx.repo, "README.md", modified)
	opensyncTestPreCommitFailHook(t, fx.repo)
	indexPath := filepath.Join(fx.repo, ".git", "index")
	indexBefore, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("读取索引文件状态失败: %v", err)
	}
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--commit", "--message", "should fail", "--json")
	if code != 1 {
		t.Fatalf("提交失败应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "commit" || !strings.Contains(rep.Error, "提交失败") {
		t.Fatalf("提交失败报告字段不符：%+v", rep)
	}
	indexAfter, err := os.Stat(indexPath)
	if err != nil {
		t.Fatalf("读取还原后索引文件状态失败: %v", err)
	}
	if !indexAfter.ModTime().Equal(indexBefore.ModTime()) {
		t.Fatalf("索引文件修改时间应恢复到运行前：before=%v after=%v", indexBefore.ModTime(), indexAfter.ModTime())
	}
	if unstaged := opensyncTestGitOut(t, fx.repo, "diff", "--name-only"); unstaged != "README.md" {
		t.Fatalf("同大小改动还原后仍应显示为未暂存改动，得 %q", unstaged)
	}
	if rc := opensyncTestGitExit(t, fx.repo, "diff", "--cached", "--quiet"); rc != 0 {
		t.Fatalf("暂存区应还原到 add -u 之前（无暂存改动），git diff --cached --quiet rc=%d", rc)
	}
	content, err := os.ReadFile(filepath.Join(fx.repo, "README.md"))
	if err != nil || string(content) != modified {
		t.Fatalf("工作区文件不应被改动：err=%v content=%q", err, content)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("提交失败不应产生新提交：%s -> %s", headBefore, headAfter)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("提交失败远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
}

// TestOpensyncPushVerifyArgsHideURL 锁定 ssh 路线核验命令不把推送地址放进
// 命令行参数：ls-remote 用一次性远端名，地址经 GIT_CONFIG_* 注入环境且等于
// 配置的 ssh_push_url。
func TestOpensyncPushVerifyArgsHideURL(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
	keyPath := filepath.Join(fx.root, "id_test_key")
	if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshURL := "ssh://git@example.invalid:22/x.git"
	fx.writeConfig(t, map[string]any{
		"strategies":       []string{"ssh"},
		"ssh_push_url":     sshURL,
		"push_timeout_sec": 5,
		"credentials": map[string]string{
			"ssh_key":     "id_test_key",
			"ssh_program": helper,
		},
	})
	recordPath := filepath.Join(fx.root, "fake-git-verify.json")
	t.Setenv(fakeGitRecordEnv, recordPath)
	opensyncTestEnableFakeGit(t, "push-ok")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 1 {
		t.Fatalf("核验失败应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "verify" {
		t.Fatalf("核验失败报告字段不符：%+v", rep)
	}
	rec := opensyncTestReadFakeGitRecord(t, recordPath)
	lsRemoteIdx := -1
	for i, a := range rec.Args {
		if a == "ls-remote" {
			lsRemoteIdx = i
			break
		}
	}
	if lsRemoteIdx < 0 || lsRemoteIdx+1 >= len(rec.Args) {
		t.Fatalf("假 git 未记录到 ls-remote 调用参数：%v", rec.Args)
	}
	for _, a := range rec.Args {
		if strings.Contains(a, sshURL) {
			t.Fatalf("核验命令参数不应包含推送地址 %q：%v", sshURL, rec.Args)
		}
	}
	if rec.Args[lsRemoteIdx+1] != "zb-opensync-verify" {
		t.Fatalf("ls-remote 目标应是一次性远端名 zb-opensync-verify，得 %q", rec.Args[lsRemoteIdx+1])
	}
	if gotKey := rec.Env["GIT_CONFIG_KEY_0"]; gotKey != "remote.zb-opensync-verify.url" {
		t.Fatalf("环境注入的一次性远端地址键不符：%q", gotKey)
	}
	if gotURL := rec.Env["GIT_CONFIG_VALUE_0"]; gotURL != sshURL {
		t.Fatalf("环境注入的一次性远端地址应等于 ssh_push_url：want %q got %q", sshURL, gotURL)
	}
}

// TestOpensyncPushVerifyCarriesRemoteConfig 锁定核验用一次性远端名时复制
// 真实远端的其余配置：推送地址与抓取地址不同，remote.origin 下的 proxy、
// proxyAuthMethod、uploadpack 应出现在核验环境里，url/pushurl/fetch/mirror
// 不重复复制。
func TestOpensyncPushVerifyCarriesRemoteConfig(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	pushBare := filepath.Join(fx.root, "push-remote.git")
	if err := os.MkdirAll(pushBare, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, pushBare, "init", "--bare", "-q")
	opensyncTestGit(t, fx.repo, "remote", "set-url", "--push", "origin", pushBare)
	proxyURL := "http://127.0.0.1:7890"
	opensyncTestGit(t, fx.repo, "config", "remote.origin.proxy", proxyURL)
	opensyncTestGit(t, fx.repo, "config", "remote.origin.proxyAuthMethod", "basic")
	opensyncTestGit(t, fx.repo, "config", "remote.origin.uploadpack", "upload-pack-custom")
	fx.writeConfig(t, map[string]any{"strategies": []string{"direct"}})
	recordPath := filepath.Join(fx.root, "fake-git-verify.json")
	t.Setenv(fakeGitRecordEnv, recordPath)
	opensyncTestEnableFakeGit(t, "ls-remote-mismatch")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 6 {
		t.Fatalf("核验提交号不一致应 exit 6，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rec := opensyncTestReadFakeGitRecord(t, recordPath)
	injected := make(map[string]string)
	for k, v := range rec.Env {
		if suffix, ok := strings.CutPrefix(k, "GIT_CONFIG_KEY_"); ok {
			injected[v] = rec.Env["GIT_CONFIG_VALUE_"+suffix]
		}
	}
	for wantKey, wantVal := range map[string]string{
		"remote.zb-opensync-verify.proxy":           proxyURL,
		"remote.zb-opensync-verify.proxyauthmethod": "basic",
		"remote.zb-opensync-verify.uploadpack":      "upload-pack-custom",
	} {
		if got, ok := injected[wantKey]; !ok || got != wantVal {
			t.Fatalf("核验环境应带上复制的远端配置 %s=%q：got %q ok=%v（全部注入=%v）",
				wantKey, wantVal, got, ok, injected)
		}
	}
	if got := injected["remote.zb-opensync-verify.url"]; !sameFSPath(got, pushBare) {
		t.Fatalf("一次性远端地址应是推送地址 %q，得 %q", pushBare, got)
	}
	for key := range injected {
		suffix := strings.TrimPrefix(key, "remote.zb-opensync-verify.")
		switch suffix {
		case "pushurl", "fetch", "mirror":
			t.Fatalf("不应复制排除项 %s（全部注入=%v）", key, injected)
		}
	}
}

// TestOpensyncPushRefusesExistingVerifyRemote 锁定仓库本地已存在同名一次性
// 远端配置时拒绝：推送前退出码 1、说明原因，远端与本地 HEAD 均不变。
func TestOpensyncPushRefusesExistingVerifyRemote(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, nil)
	opensyncTestGit(t, fx.repo, "remote", "add", "zb-opensync-verify", fx.bare)
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 1 {
		t.Fatalf("本地已有同名远端配置应 exit 1，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "precheck" ||
		!strings.Contains(rep.Error, "同名") || !strings.Contains(rep.Error, "zb-opensync-verify") {
		t.Fatalf("同名远端拒绝报告字段不符：%+v", rep)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("拒绝后远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("拒绝后本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
	}
}
