package main

// 提交事件补记 CLI 入口测试（2026-12-25 REQ-019）：`zb trace list` 打开台账
// 时触发补记；`zb trace help` 不触发（不创建台账库）。git 环境隔离用户/系统
// 配置与向上查找边界。

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
)

func isolateTraceCLIGitEnv(t *testing.T, repo string) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(repo))
}

func TestTraceCLIBackfillOnOpen(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过端到端")
	}
	repo := t.TempDir()
	isolateTraceCLIGitEnv(t, repo)
	expTestGit(t, repo, "init", "-q")
	expTestGit(t, repo, "config", "user.email", "trace-test@example.com")
	expTestGit(t, repo, "config", "user.name", "trace-test")
	expTestGit(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expTestGit(t, repo, "add", "-A")
	expTestGit(t, repo, "commit", "-q", "-m", "feat: REQ-001 补记入口提交")
	sha := strings.TrimSpace(expTestGit(t, repo, "rev-parse", "HEAD"))

	data := filepath.Join(t.TempDir(), "data")
	dbPath := ledger.DBPath(data, repo)

	// help 不触发：不创建台账库
	rc, _, _ := traceTestCapture(t, "help")
	if rc != 0 {
		t.Fatalf("help rc=%d 期望 0", rc)
	}
	if ledger.DBExists(dbPath) {
		t.Fatalf("help 不应触发打开/补记（台账库不应存在）: %s", dbPath)
	}

	// list 触发补记：台账库出现且带该提交的 via=git 事件
	rc, _, _ = traceTestCapture(t, "list", "--dir", repo, "--data", data)
	if rc != 0 {
		t.Fatalf("list rc=%d 期望 0", rc)
	}
	if !ledger.DBExists(dbPath) {
		t.Fatalf("list 后台账库应存在: %s", dbPath)
	}
	events, err := ledger.ReadEvents(dbPath, 100, "")
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Kind == "commit" && e.Ref == sha {
			found = true
			if !strings.Contains(e.Payload, `"via":"git"`) {
				t.Fatalf("补记事件 payload 缺 via=git: %s", e.Payload)
			}
		}
	}
	if !found {
		t.Fatalf("list 后未见补记提交事件 %s: %+v", sha, events)
	}

	// 再次 list 幂等：commit 事件仍 1 条
	rc, _, _ = traceTestCapture(t, "list", "--dir", repo, "--data", data)
	if rc != 0 {
		t.Fatalf("二次 list rc=%d 期望 0", rc)
	}
	events, err = ledger.ReadEvents(dbPath, 100, "")
	if err != nil {
		t.Fatalf("二次 ReadEvents: %v", err)
	}
	commits := 0
	for _, e := range events {
		if e.Kind == "commit" {
			commits++
		}
	}
	if commits != 1 {
		t.Fatalf("二次 list 后 commit 事件数=%d 期望 1", commits)
	}
}
