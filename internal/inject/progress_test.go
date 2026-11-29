// ProgressTail 单测（B4，2026-11-02）：段抽取正反例/mtime 最新选取/rune
// 安全截断/行数截断。全程 t.TempDir() 假根，零真实环境。
package inject

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func writeTaskFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, "task")
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProgressTailSection(t *testing.T) {
	dir := t.TempDir()
	writeTaskFile(t, dir, "plan.md", "# 计划\n目标 A\n\r\n## 进度\nstep1\nstep2\n\n### 子项\nsub\n## 验收\n验收标准\n")
	got := ProgressTail(dir, 15, 1500)
	// 标签头行 + 段正文（含 ### 子项——更深层级属于本段；不含「## 验收」段）。
	for _, want := range []string{
		"# 项目进度提醒（task/ 最新计划文件 plan.md；注入≠已读，更新本文件前先 Read）", "step1", "step2", "sub",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("进度段应含 %q，得 %q", want, got)
		}
	}
	if strings.Contains(got, "验收标准") {
		t.Fatalf("段应在同级标题处截止，混入验收段: %q", got)
	}
}

func TestProgressTailNone(t *testing.T) {
	// 无 task 目录。
	if got := ProgressTail(t.TempDir(), 15, 1500); got != "" {
		t.Fatalf("无 task 目录应返回空串，得 %q", got)
	}
	// 有文件但无进度段。
	dir := t.TempDir()
	writeTaskFile(t, dir, "plan.md", "# 计划\n无进度标题\n")
	if got := ProgressTail(dir, 15, 1500); got != "" {
		t.Fatalf("无进度段应返回空串，得 %q", got)
	}
	// 参数非法。
	if got := ProgressTail(dir, 0, 1500); got != "" {
		t.Fatalf("maxLines=0 应返回空串，得 %q", got)
	}
}

func TestProgressTailLatestMtime(t *testing.T) {
	dir := t.TempDir()
	writeTaskFile(t, dir, "old.md", "## 进度\nOLD\n")
	writeTaskFile(t, dir, "new.md", "## 进度\nNEW\n")
	old := time.Now().Add(-time.Hour)
	newTime := time.Now()
	for _, tc := range []struct {
		file string
		mod  time.Time
	}{
		{"old.md", old}, {"new.md", newTime},
	} {
		if err := os.Chtimes(filepath.Join(dir, "task", tc.file), tc.mod, tc.mod); err != nil {
			t.Fatal(err)
		}
	}
	if got := ProgressTail(dir, 15, 1500); !strings.Contains(got, "NEW") || strings.Contains(got, "OLD") {
		t.Fatalf("应取 mtime 最新的 new.md，得 %q", got)
	}
}

func TestProgressTailRuneSafeCut(t *testing.T) {
	dir := t.TempDir()
	// 「进」3 字节 ×N：maxBytes 卡在多字节 rune 中间，产出必须仍合法 UTF-8。
	writeTaskFile(t, dir, "plan.md", "## 进度\n"+strings.Repeat("进", 40)+"\n")
	got := ProgressTail(dir, 15, 7)
	if got == "" {
		t.Fatal("截断后不应为空（标签头行仍在）")
	}
	if !utf8.ValidString(got) {
		t.Fatalf("rune 中间下刀产出非法 UTF-8: %q", got)
	}
	// 正文段恰被截到 ≤7 字节：找正文（头行之后的尾部）验证字节上限。
	body := got[strings.LastIndex(got, "\n\n")+2:]
	if len(body) > 7 {
		t.Fatalf("正文应 ≤7 字节，得 %d: %q", len(body), body)
	}
}

func TestProgressTailLineCap(t *testing.T) {
	dir := t.TempDir()
	writeTaskFile(t, dir, "plan.md", "## 进度\nL1\nL2\nL3\nL4\nL5\n")
	got := ProgressTail(dir, 2, 1500)
	if !strings.Contains(got, "L5") || strings.Contains(got, "L3") {
		t.Fatalf("应只保留尾部 2 行（L4/L5），得 %q", got)
	}
}
