// memcompact_test.go：integrate 收尾自动压缩 MEMORY 索引（2026-11-28 记忆
// 治理 B3）。假 HOME + 显式假 repo：全链跑通、当前项目索引被压缩且 note
// 留痕；其他项目的索引零触碰。

package ops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"zb/internal/memory"
)

// opsMemoryFixture 构造 ≥26,000 字符 / >180 行的规范索引（填充条目 hook 均
// ≤200 字符，逼规则 4 按序补压参与才能达标）。
func opsMemoryFixture(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("# MEMORY.md\n\n## 活跃任务\n")
	for i := 0; utf8.RuneCountInString(b.String()) < 26000; i++ {
		if i > 400 {
			t.Fatalf("夹具构建未收敛（i=%d）", i)
		}
		fmt.Fprintf(&b, "- [填充条目 %03d](fill-%03d.md) — %s\n", i, i, strings.Repeat("可读记忆正文", 15))
	}
	return b.String()
}

// TestIntegrateCompactsMemoryIndex integrate 全链：repo 对应项目的索引超阈值
// 时被压缩（备份+归档落盘），note 记 memory-compacted，任务仍 success；
// 同 HOME 下其他项目的索引不被触碰。
func TestIntegrateCompactsMemoryIndex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	r, dirs, _, _ := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("建假 repo: %v", err)
	}
	if err := SaveConfig(dirs, Config{Tasks: []TaskConfig{
		{Name: TaskIntegrate, Enabled: true, Time: "10:00"},
	}, PricingSource: ptrTo(""), RepoDir: repo}); err != nil {
		t.Fatal(err)
	}

	pid := memory.ProjectID(repo)
	if pid == "" {
		t.Fatalf("ProjectID(%s) 为空", repo)
	}
	memDir := filepath.Join(home, ".zcode", "cli", "memories", "projects", pid, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("建假记忆目录: %v", err)
	}
	path := filepath.Join(memDir, "MEMORY.md")
	content := opsMemoryFixture(t)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写假记忆索引: %v", err)
	}
	// 干扰项：同 HOME 下其他项目的索引必须逐字节不变。
	otherPath := filepath.Join(home, ".zcode", "cli", "memories", "projects", "other-0000000000000000", "memory", "MEMORY.md")
	if err := os.MkdirAll(filepath.Dir(otherPath), 0o755); err != nil {
		t.Fatal(err)
	}
	otherContent := "# MEMORY.md\n- [别的](b.md) — 别的项目内容\n"
	if err := os.WriteFile(otherPath, []byte(otherContent), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := r.Run(context.Background(), TaskIntegrate, false)
	if rec.Status != "success" {
		t.Fatalf("压缩不得影响 success 判定: %+v", rec)
	}
	if !strings.Contains(rec.Note, "memory-compacted: ") {
		t.Fatalf("note 应记 memory-compacted: %q", rec.Note)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读压缩后索引: %v", err)
	}
	if n := utf8.RuneCountInString(string(got)); n > memory.DefaultTargetChars {
		t.Fatalf("压缩后 %d 字符仍超目标 %d", n, memory.DefaultTargetChars)
	}
	if baks, _ := filepath.Glob(path + ".bak-*"); len(baks) != 1 {
		t.Fatalf("应留 1 个备份，实际 %d", len(baks))
	}
	if arcs, _ := filepath.Glob(filepath.Join(memDir, "archived-index-*.md")); len(arcs) != 1 {
		t.Fatalf("应产 1 个归档文件，实际 %d", len(arcs))
	}
	if other, err := os.ReadFile(otherPath); err != nil || string(other) != otherContent {
		t.Fatalf("其他项目索引被触碰（err=%v）", err)
	}
}

// TestIntegrateMemoryCompactSkipsUnmatchedRepo repo 无对应 ZCode 项目：跳过
// 且不产 note（避免天天噪音），任务照常 success。
func TestIntegrateMemoryCompactSkipsUnmatchedRepo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	r, dirs, _, _ := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("建假 repo: %v", err)
	}
	if err := SaveConfig(dirs, Config{Tasks: []TaskConfig{
		{Name: TaskIntegrate, Enabled: true, Time: "10:00"},
	}, PricingSource: ptrTo(""), RepoDir: repo}); err != nil {
		t.Fatal(err)
	}
	rec := r.Run(context.Background(), TaskIntegrate, false)
	if rec.Status != "success" {
		t.Fatalf("跳过压缩不得影响 success: %+v", rec)
	}
	if strings.Contains(rec.Note, "memory-compact") {
		t.Fatalf("无匹配项目不应产 note: %q", rec.Note)
	}
}
