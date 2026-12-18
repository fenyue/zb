package opensync

// review_fix_test.go：2026-12-18 三路评审修正的回归锁（密钥重叠脱敏、
// 死规则配置校验、暂存区/子模块/符号链接扫描、git 输出截断报错）。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"zb/internal/guard"
)

func reviewFixRuntimeString(parts ...string) string {
	return strings.Join(parts, "")
}

// TestRedactSecretsOverlapping 锁定重叠命中区间先合并再替换：slack 命中
// 覆盖前段、sk-key 命中从内部开始并延伸出尾部；旧实现跳过重叠命中会残留
// 尾部明文。
func TestRedactSecretsOverlapping(t *testing.T) {
	token := reviewFixRuntimeString("xoxb-", "1234567890", "-sk-", "ab12cd34ef56gh78ij90", "_tail9")
	text := "前缀：" + token + " 尾"
	hits := guard.FindSecretHits(text)
	overlap := false
	for i := 0; i < len(hits); i++ {
		for j := i + 1; j < len(hits); j++ {
			a, b := hits[i], hits[j]
			if a.Start < b.End && b.Start < a.End {
				overlap = true
			}
		}
	}
	if !overlap {
		t.Fatalf("夹具未产生重叠命中（测试无效）：%+v", hits)
	}
	got := RedactSecrets(text)
	if !utf8.ValidString(got) {
		t.Fatalf("脱敏结果不是合法 UTF-8：%q", got)
	}
	if want := "前缀：[REDACTED] 尾"; got != want {
		t.Fatalf("重叠命中脱敏结果不符：want %q got %q", want, got)
	}
	for _, tail := range []string{"_tail9", "tail9", "ij90"} {
		if strings.Contains(got, tail) {
			t.Fatalf("脱敏后残留密钥尾部 %q：%q", tail, got)
		}
	}
}

// TestOpensyncCheckRejectsDeadRules 锁定配置校验拒绝死规则：extra_patterns
// 空 pattern、词表空 re:、accepted_hits 能匹配空串的过宽 pattern 都报错
// （CLI 映射退出码 1），不会静默接受。
func TestOpensyncCheckRejectsDeadRules(t *testing.T) {
	cases := []struct {
		name     string
		write    func(t *testing.T, root string)
		wantSubs []string
	}{
		{
			name: "extra_patterns 空 pattern",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json",
					`{"open_repo":"repo","words_files":["words.txt"],"extra_patterns":[{"pattern":"","why":"空"}]}`)
			},
			wantSubs: []string{"extra_patterns[0]"},
		},
		{
			name: "extra_patterns 空白 pattern",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json",
					`{"open_repo":"repo","words_files":["words.txt"],"extra_patterns":[{"pattern":"   ","why":"空白"}]}`)
			},
			wantSubs: []string{"extra_patterns[0]"},
		},
		{
			name: "词表空 re:",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "words.txt", "validword\nre:\n")
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
			},
			wantSubs: []string{"re: 模式为空"},
		},
		{
			name: "accepted_hits 过宽 pattern 匹配空串",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json",
					`{"open_repo":"repo","words_files":["words.txt"],"accepted_hits":[{"path":"a.txt","pattern":".*","why":"过宽"}]}`)
			},
			wantSubs: []string{"accepted_hits[0]"},
		},
		{
			name: "accepted_hits 过宽 pattern 命中全部探针",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json",
					`{"open_repo":"repo","words_files":["words.txt"],"accepted_hits":[{"path":"a.txt","pattern":".+","why":"过宽"}]}`)
			},
			wantSubs: []string{"accepted_hits[0]", "过宽"},
		},
		{
			name: "accepted_hits 显式排除换行仍覆盖全部行",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json",
					`{"open_repo":"repo","words_files":["words.txt"],"accepted_hits":[{"path":"a.txt","pattern":"[^\\n]+","why":"过宽"}]}`)
			},
			wantSubs: []string{"accepted_hits[0]", "过宽"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			syncTestEnv(t)
			root := t.TempDir()
			syncTestGitRepo(t, filepath.Join(root, "repo"))
			syncTestWrite(t, root, "words.txt", "validword\n")
			tc.write(t, root)
			cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
			if err == nil {
				t.Fatalf("应拒绝死规则但 LoadConfig 成功：%+v", cfg)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("错误信息应包含 %q，得 %q", sub, err.Error())
				}
			}
		})
	}
	t.Run("正常模式不被误伤", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\nre:^prefix-[0-9]+$\n")
		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],`+
				`"extra_patterns":[{"pattern":"TOKEN[0-9]+","why":"令牌"}],`+
				`"accepted_hits":[{"path":"a.txt","pattern":"KEEP-[0-9]+","why":"既有"}]}`)
		cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("正常规则不应被拒绝：%v", err)
		}
		if len(cfg.words) != 2 || len(cfg.compiledPatterns) != 1 || len(cfg.acceptedHits) != 1 {
			t.Fatalf("正常规则应全部编译生效：words=%d patterns=%d accepted=%d",
				len(cfg.words), len(cfg.compiledPatterns), len(cfg.acceptedHits))
		}
	})
}

// TestOpensyncCheckScansDeletedWorktree 锁定工作区已删除但暂存区仍含密钥
// 形态内容的文件照样被扫出并标注「暂存区」，不得静默跳过。
func TestOpensyncCheckScansDeletedWorktree(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	secret := syncTestSecret(t)
	syncTestWrite(t, repo, "leak.txt", "token = "+secret+"\n")
	syncTestGit(t, repo, "add", "-A")
	if err := os.Remove(filepath.Join(repo, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	syncTestWrite(t, root, "words.txt", "cleanword\n")
	syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Unchecked) != 0 {
		t.Fatalf("删除工作区文件不应记未能检查：%+v", res.Unchecked)
	}
	if len(res.Hits) != 1 {
		t.Fatalf("工作区已删除的暂存文件应产生 1 条命中，得 %+v", res.Hits)
	}
	h := res.Hits[0]
	if h.Path != "leak.txt" || h.Line != 1 || h.Kind != KindSecret || h.Source != StagedSource {
		t.Fatalf("命中字段不符（应标注暂存区）：%+v", h)
	}
	rep := res.Report()
	if rep.OK || len(rep.Hits) != 1 || rep.Hits[0].Source != StagedSource {
		t.Fatalf("报告字段不符：%+v", rep)
	}
}

// TestOpensyncCheckConflictStages 锁定未合并冲突条目（stage != 0，同一路径
// 多版本）记 Unchecked 且错误说明含「存在未合并的冲突条目」，同一路径不重复
// 计数。
func TestOpensyncCheckConflictStages(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestWrite(t, repo, "base.txt", "base\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestGit(t, repo, "commit", "-q", "-m", "base")
	mainBranch := reviewFixGitOut(t, repo, "symbolic-ref", "--short", "HEAD")
	syncTestGit(t, repo, "checkout", "-q", "-b", "side")
	syncTestWrite(t, repo, "base.txt", "side\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestGit(t, repo, "commit", "-q", "-m", "side")
	syncTestGit(t, repo, "checkout", "-q", mainBranch)
	syncTestWrite(t, repo, "base.txt", "main\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestGit(t, repo, "commit", "-q", "-m", "main")
	cmd := exec.Command("git", "-C", repo, "merge", "side")
	if err := cmd.Run(); err == nil {
		t.Fatalf("夹具合并应产生冲突")
	}
	syncTestWrite(t, root, "words.txt", "cleanword\n")
	syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if len(res.Unchecked) != 1 {
		t.Fatalf("同一冲突路径应只记 1 条未能检查，得 %+v", res.Unchecked)
	}
	if res.Unchecked[0].Path != "base.txt" || !strings.Contains(res.Unchecked[0].Error, "存在未合并的冲突条目") {
		t.Fatalf("冲突条目未能检查说明不符：%+v", res.Unchecked[0])
	}
	if len(res.Hits) != 0 {
		t.Fatalf("冲突条目不应产生命中：%+v", res.Hits)
	}
	rep := res.Report()
	if rep.OK || rep.Unchecked != 1 || len(rep.UncheckedFiles) != 1 ||
		!strings.Contains(rep.UncheckedFiles[0].Error, "存在未合并的冲突条目") {
		t.Fatalf("冲突报告字段不符：%+v", rep)
	}
}

// TestOpensyncGitIgnoresTruncatedDiscardedOutput 锁定截断报错范围：输出不被
// 使用的写操作（add/commit/push/reset）输出被截断不报错；取数命令被截断仍报错。
func TestOpensyncGitIgnoresTruncatedDiscardedOutput(t *testing.T) {
	truncated := CmdResult{Started: true, ExitCode: 0, OutputTruncated: true, Stdout: "tail", Stderr: "noise"}
	for _, args := range [][]string{
		{"add", "-u"},
		{"commit", "-m", "msg"},
		{"-c", "push.followTags=false", "push", "origin", "refs/heads/main:refs/heads/main"},
		{"reset"},
	} {
		out, err := gitResult(args, truncated)
		if err != nil {
			t.Fatalf("写操作 %v 输出被截断不应报错，得 %v", args, err)
		}
		if out != "tail" {
			t.Fatalf("写操作 %v 应返回已保留输出，得 %q", args, out)
		}
	}
	for _, args := range [][]string{
		{"show", "HEAD:big.txt"},
		{"ls-files", "-s", "-z"},
		{"-c", "core.quotepath=false", "diff", "--name-only", "-z"},
		{"cat-file", "blob", "deadbeef"},
	} {
		if _, err := gitResult(args, truncated); err == nil {
			t.Fatalf("取数命令 %v 输出被截断应报错", args)
		} else if !strings.Contains(err.Error(), "截断") && !strings.Contains(err.Error(), "上限") {
			t.Fatalf("取数命令 %v 截断错误应说明输出超限：%v", args, err)
		}
	}
	failRes := CmdResult{Started: true, ExitCode: 1, Stderr: "boom"}
	if _, err := gitResult([]string{"push", "origin", "main"}, failRes); err == nil {
		t.Fatalf("写操作非零退出仍应报错")
	}
}

// TestOpensyncGitEnvClearsInheritedSSH 直接锁定构造 git 子进程环境的函数：
// 继承的 GIT_SSH_COMMAND 与 GIT_SSH 被清掉，opts.Env 配置的值生效。
func TestOpensyncGitEnvClearsInheritedSSH(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", `"inherited-ssh" -i "inherited-key"`)
	t.Setenv("GIT_SSH", "inherited-ssh")
	configured := `"configured-ssh" -i "configured-key"`
	env := buildGitEnv(GitOptions{
		Env:      []string{"GIT_SSH_COMMAND=" + configured},
		UnsetEnv: []string{"GIT_SSH_COMMAND", "GIT_SSH"},
	})
	got := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			got[k] = v
		}
	}
	if v, ok := got["GIT_SSH_COMMAND"]; !ok || v != configured {
		t.Fatalf("配置的 GIT_SSH_COMMAND 应生效：got %q ok=%v", v, ok)
	}
	if _, ok := got["GIT_SSH"]; ok {
		t.Fatalf("继承的 GIT_SSH 应被清掉")
	}
	if got["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT 应恒为 0，得 %q", got["GIT_TERMINAL_PROMPT"])
	}
}

// TestOpensyncGitReadOnlyHasOptionalLocks 锁定只读 git 调用的环境带
// GIT_OPTIONAL_LOCKS=0：readOnlyGitOpts 与 withReadOnly 构造的环境都把该键
// 置 0（覆盖继承值），并保留路线原有的 GIT_SSH_COMMAND 等设置。
func TestOpensyncGitReadOnlyHasOptionalLocks(t *testing.T) {
	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	envMap := func(env []string) map[string]string {
		m := make(map[string]string, len(env))
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return m
	}
	readOnlyEnv := envMap(buildGitEnv(readOnlyGitOpts()))
	if got := readOnlyEnv["GIT_OPTIONAL_LOCKS"]; got != "0" {
		t.Fatalf("只读 git 环境应带 GIT_OPTIONAL_LOCKS=0，得 %q", got)
	}
	opts := GitOptions{
		Config:   []string{"push.followTags=false"},
		Env:      []string{"GIT_SSH_COMMAND=configured", "GIT_CONFIG_COUNT=1"},
		UnsetEnv: []string{"GIT_SSH"},
	}.withReadOnly()
	withEnv := envMap(buildGitEnv(opts))
	if got := withEnv["GIT_OPTIONAL_LOCKS"]; got != "0" {
		t.Fatalf("withReadOnly 环境应带 GIT_OPTIONAL_LOCKS=0，得 %q", got)
	}
	if got := withEnv["GIT_SSH_COMMAND"]; got != "configured" {
		t.Fatalf("withReadOnly 应保留路线原有环境，GIT_SSH_COMMAND 得 %q", got)
	}
	if got := withEnv["GIT_CONFIG_COUNT"]; got != "1" {
		t.Fatalf("withReadOnly 应保留路线原有 GIT_CONFIG_COUNT，得 %q", got)
	}
}

// TestOpensyncCheckHandlesNonRegularEntries 锁定子模块（mode 160000）与
// 符号链接（mode 120000 / Lstat 符号链接）记「未扫」但不算失败、不进
// 未能检查列表；普通文件照常扫描。
func TestOpensyncCheckHandlesNonRegularEntries(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestWrite(t, repo, "clean.txt", "hello\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestGit(t, repo, "commit", "-q", "-m", "init")
	head := reviewFixGitOut(t, repo, "rev-parse", "HEAD")
	cleanBlob := reviewFixGitOut(t, repo, "rev-parse", "HEAD:clean.txt")

	// 子模块条目：gitlink 直接写入索引（无需真实子模块仓库）。
	syncTestGit(t, repo, "update-index", "--add", "--cacheinfo", "160000", head, "submod")
	// 符号链接条目：mode 120000；Windows 下 symlink 检出为普通文件，靠索引
	// mode 判定为符号链接未扫（Unix 真实 symlink 由 Lstat 通路覆盖）。
	syncTestGit(t, repo, "update-index", "--add", "--cacheinfo", "120000", cleanBlob, "link")
	syncTestWrite(t, repo, "link", "hello\n")

	syncTestWrite(t, root, "words.txt", "cleanword\n")
	syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res.SubmoduleSkipped != 1 || res.SymlinkSkipped != 1 {
		t.Fatalf("子模块/符号链接未扫计数不符：sub=%d symlink=%d res=%+v",
			res.SubmoduleSkipped, res.SymlinkSkipped, res)
	}
	if len(res.Unchecked) != 0 || len(res.Hits) != 0 || res.FilesScanned != 1 {
		t.Fatalf("子模块/符号链接不应算失败或命中：scanned=%d unchecked=%+v hits=%+v",
			res.FilesScanned, res.Unchecked, res.Hits)
	}
	rep := res.Report()
	if !rep.OK || rep.SubmoduleSkipped != 1 || rep.SymlinkSkipped != 1 || rep.Unchecked != 0 {
		t.Fatalf("报告字段不符：%+v", rep)
	}
	summary := rep.SkippedSummary()
	if !strings.Contains(summary, "子模块未扫") || !strings.Contains(summary, "符号链接未扫") {
		t.Fatalf("未扫摘要缺约定文案：%q", summary)
	}
}

func reviewFixGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestOpensyncGitOutputTruncationFails 锁定取数类 git 命令输出超过上限时
// 返回错误而不是静默使用截断数据：直接 Git.Run 报错；Check 读暂存区 blob
// 被截断时记未能检查、报告不通过（CLI 据此退出码 1）。
func TestOpensyncGitOutputTruncationFails(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	big := strings.Repeat("a", cmdOutputLimit+64*1024)
	syncTestWrite(t, repo, "big.txt", big)
	syncTestGit(t, repo, "add", "-A")
	syncTestGit(t, repo, "commit", "-q", "-m", "big")

	g := NewGit(repo)
	if _, err := g.Run(context.Background(), "show", "HEAD:big.txt"); err == nil {
		t.Fatalf("git show 超过 %d 字节应报错而不是静默返回截断输出", cmdOutputLimit)
	} else if !strings.Contains(err.Error(), "截断") && !strings.Contains(err.Error(), "上限") {
		t.Fatalf("截断错误信息应说明输出超限，得 %q", err.Error())
	}

	// 工作区改成干净内容但不暂存：Check 需要读暂存区 blob（超上限）→ 未能
	// 检查、报告不通过，不得静默放行。
	syncTestWrite(t, repo, "big.txt", "clean\n")
	syncTestWrite(t, root, "words.txt", "cleanword\n")
	syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, checkErr := Check(context.Background(), cfg)
	if checkErr != nil {
		// 直接把截断作为 Check 错误返回也可接受（最终 CLI 仍是退出码 1）。
		if !strings.Contains(checkErr.Error(), "截断") && !strings.Contains(checkErr.Error(), "上限") {
			t.Fatalf("Check 错误应说明输出超限：%v", checkErr)
		}
		return
	}
	if len(res.Unchecked) != 1 || !strings.Contains(res.Unchecked[0].Error, "截断") {
		t.Fatalf("暂存区 blob 被截断应记未能检查并含截断说明：unchecked=%+v hits=%+v", res.Unchecked, res.Hits)
	}
	rep := res.Report()
	if rep.OK || rep.Unchecked != 1 {
		t.Fatalf("截断时报告不应通过：%+v", rep)
	}
}

// TestPushDryRunListsUntracked 锁定 --dry-run 报告列出未跟踪文件（不纳入
// 提交/推送）且不写 state。
func TestPushDryRunListsUntracked(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestWrite(t, repo, "README.md", "hello\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestWrite(t, root, "words.txt", "cleanword\n")
	syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
	syncTestWrite(t, repo, "scratch.tmp", "untracked artifact\n")
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	var lines []string
	rep, code := Push(context.Background(), cfg, PushOptions{DryRun: true}, PushHooks{
		Progress: func(format string, args ...any) {
			lines = append(lines, fmt.Sprintf(format, args...))
		},
	})
	if code != 0 || !rep.OK || !rep.DryRun {
		t.Fatalf("dry-run 应 exit 0：code=%d rep=%+v", code, rep)
	}
	if len(rep.UntrackedFiles) != 1 || rep.UntrackedFiles[0] != "scratch.tmp" {
		t.Fatalf("dry-run 报告应列出未跟踪文件：%+v", rep.UntrackedFiles)
	}
	if joined := strings.Join(lines, "\n"); !strings.Contains(joined, "[dry-run] 未跟踪，未纳入: scratch.tmp") {
		t.Fatalf("dry-run 进度应列出未跟踪文件：%q", joined)
	}
	if _, err := os.Stat(statePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不应写 state：%v", err)
	}
}
