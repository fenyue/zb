package steer

// 用户点自动登记测试（task/2026-12-24-追踪自动化触发.md）：UserPromptSubmit
// 自动把用户消息落到项目台账库 trace_intakes；寒暄不登记；fail-open。

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
)

func TestSteerIntake(t *testing.T) {
	data := t.TempDir()
	repo := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	st.Close()
	old := traceDataDir
	traceDataDir = func() string { return data }
	t.Cleanup(func() { traceDataDir = old })

	// 非寒暄登记；寒暄不登记
	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: repo, Prompt: "把用户的新要求自动登记到需求表"})
	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: repo, Prompt: "好的"})

	// UserPromptSubmit 分支端到端（带 cwd）：再登记一条
	stdin := fmt.Sprintf(`{"session_id":"s2","hook_event_name":"UserPromptSubmit","prompt":"第二条要求也要自动登记","cwd":%q}`, repo)
	var out, errb bytes.Buffer
	rc := process(strings.NewReader(stdin), &out, &errb,
		filepath.Join(t.TempDir(), "none.sqlite"), filepath.Join(t.TempDir(), "state.json"),
		filepath.Join(t.TempDir(), "nohome"), false)
	if rc != 0 {
		t.Fatalf("UserPromptSubmit rc=%d stderr=%s", rc, errb.String())
	}

	st2, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatalf("ledger.Open 2: %v", err)
	}
	defer st2.Close()
	list, err := st2.ListIntakes("open", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应登记 2 条用户点（寒暄跳过），得 %d: %+v", len(list), list)
	}
}

// TestSteerIntakeAutoCreate 无库 git 仓库：首条用户消息自动在仓库根建库并登记
// 用户点（cwd 为子目录时也应落到 git 仓库根，而非子目录）。
func TestSteerIntakeAutoCreate(t *testing.T) {
	data := t.TempDir()
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	old := traceDataDir
	traceDataDir = func() string { return data }
	t.Cleanup(func() { traceDataDir = old })

	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: sub, Prompt: "无库仓库首条消息应自动建库并登记"})

	want := ledger.DBPath(data, repo)
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("git 仓库根应自动建库 %s: %v", want, err)
	}
	st, err := ledger.OpenExisting(data, repo)
	if err != nil {
		t.Fatalf("自动建库后 OpenExisting 应命中仓库根: %v", err)
	}
	defer st.Close()
	list, err := st.ListIntakes("open", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("应登记 1 条用户点，得 %d: %+v", len(list), list)
	}
}

// TestSteerIntakeExistingRepoNoExtraDB 已有库项目的子目录（评审 P1：致命项 2
// 「已有库优先、绝不另建」回归）：命中祖先已有库，不得再走 git 自动建库分支。
func TestSteerIntakeExistingRepoNoExtraDB(t *testing.T) {
	data := t.TempDir()
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	st.Close()
	old := traceDataDir
	traceDataDir = func() string { return data }
	t.Cleanup(func() { traceDataDir = old })

	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: sub, Prompt: "已有库项目的子目录消息应记到祖先库"})

	if _, err := ledger.OpenExisting(data, sub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("已有库项目的子目录不应另建库，OpenExisting err=%v", err)
	}
	entries, err := os.ReadDir(ledger.Dir(data))
	if err != nil {
		t.Fatal(err)
	}
	nDB := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".db") { // 备份 .bak1/2/3 不算库
			nDB++
		}
	}
	if nDB != 1 {
		t.Fatalf("应只有 1 个台账库（仓库根），得 %d", nDB)
	}
	st2, err := ledger.OpenExisting(data, repo)
	if err != nil {
		t.Fatalf("OpenExisting 仓库根: %v", err)
	}
	defer st2.Close()
	list, err := st2.ListIntakes("open", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("用户点应登记在仓库根库，得 %d: %+v", len(list), list)
	}
}

// TestSteerIntakeWorktreeGitFile worktree 的 .git 是普通文件（gitdir: ...）：
// 同样识别为仓库根自动建库（评审 P2：钉住 os.Stat 对文件/目录皆可的契约）。
func TestSteerIntakeWorktreeGitFile(t *testing.T) {
	data := t.TempDir()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: /tmp/fake-wt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := traceDataDir
	traceDataDir = func() string { return data }
	t.Cleanup(func() { traceDataDir = old })

	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: repo, Prompt: "worktree 的 .git 文件形态也应自动建库"})

	if _, err := os.Stat(ledger.DBPath(data, repo)); err != nil {
		t.Fatalf("worktree 根应自动建库: %v", err)
	}
}

// TestSteerIntakeNonGitNoCreate 非 git 目录（无 .git）不自动建库。
func TestSteerIntakeNonGitNoCreate(t *testing.T) {
	data := t.TempDir()
	dir := t.TempDir()
	old := traceDataDir
	traceDataDir = func() string { return data }
	t.Cleanup(func() { traceDataDir = old })

	recordTraceIntake(&hookIn{SessionID: "s1", Cwd: dir, Prompt: "非 git 目录不应自动建库"})

	if _, err := ledger.OpenExisting(data, dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("非 git 目录不应建库，OpenExisting err=%v", err)
	}
	if entries, err := os.ReadDir(ledger.Dir(data)); err == nil && len(entries) != 0 {
		t.Fatalf("非 git 目录不应产生台账库，目录条目 %d", len(entries))
	}
}
