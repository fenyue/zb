package checkpoint

// checkpoint 测试（M2 退役后收敛）：仅 OSFiles.NewestPlan（mtime 最新者
// 胜；_ 模板排除）。ShouldCheckpoint/ReadHead/ExecGit 判定面已整支删除
// （见包注释），其表驱动/集成用例随之退役。

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestOSFilesNewestPlan mtime 最新者胜；_ 开头（模板）不参与。
func TestOSFilesNewestPlan(t *testing.T) {
	root := t.TempDir()
	taskDir := filepath.Join(root, "task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(taskDir, "2026-01-01-old.md")
	newest := filepath.Join(taskDir, "2026-01-02-new.md")
	tpl := filepath.Join(taskDir, "_TEMPLATE.md")
	for _, p := range []string{old, newest, tpl} {
		if err := os.WriteFile(p, []byte("# 计划\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-2 * time.Hour)
	t1 := time.Now().Add(-1 * time.Hour)
	t2 := time.Now()
	if err := os.Chtimes(old, t0, t0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newest, t1, t1); err != nil {
		t.Fatal(err)
	}
	// 模板 mtime 最新但必须被排除。
	if err := os.Chtimes(tpl, t2, t2); err != nil {
		t.Fatal(err)
	}
	got, ok := OSFiles{}.NewestPlan(root)
	if !ok {
		t.Fatal("应命中计划文件")
	}
	if got.Path != newest {
		t.Fatalf("最新计划=%s，期望 %s（_ 前缀应排除）", got.Path, newest)
	}

	if _, ok := (OSFiles{}).NewestPlan(filepath.Join(root, "nope")); ok {
		t.Fatal("无 task 目录应返回 false")
	}
}
