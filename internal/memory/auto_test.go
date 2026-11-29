// auto_test.go：CompactFileIfNeeded 与项目定位（2026-11-28 记忆治理 B3）。
// 覆盖：未超阈值零写入、超阈值压缩写盘（备份+归档）、行数触发、只读文件
// 错误返回且不改文件、文件不存在静默跳过、非普通文件错误（fail-open 前置）。

package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestMemoryCompactFileIfNeededNoop 未超阈值：零 Report、不写盘、零备份。
func TestMemoryCompactFileIfNeededNoop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "MEMORY.md")
	content := "# MEMORY.md\n- [甲](a.md) — 短 hook\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写夹具: %v", err)
	}
	rep, changed, err := CompactFileIfNeeded(path)
	if err != nil {
		t.Fatalf("未超阈值不应报错: %v", err)
	}
	if changed {
		t.Fatalf("未超阈值不应写盘: %+v", rep)
	}
	if rep.Path != "" || rep.BeforeChars != 0 || rep.AfterChars != 0 || rep.Changed {
		t.Fatalf("未超阈值应返回零 Report: %+v", rep)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Fatalf("未超阈值不得改文件（err=%v）", err)
	}
	if baks, _ := filepath.Glob(path + ".bak-*"); len(baks) != 0 {
		t.Fatalf("未超阈值不应产生备份: %v", baks)
	}
}

// TestMemoryCompactFileIfNeededCompacts 超阈值：压缩写回、备份归档齐备、
// 二次调用不再写盘（幂等）。
func TestMemoryCompactFileIfNeededCompacts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "MEMORY.md")
	content := buildMemoryFixture(t)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写夹具: %v", err)
	}

	rep, changed, err := CompactFileIfNeeded(path)
	if err != nil {
		t.Fatalf("CompactFileIfNeeded: %v", err)
	}
	if !changed || !rep.Changed {
		t.Fatalf("26K 夹具应触发压缩: changed=%v rep=%+v", changed, rep)
	}
	if rep.Path != path {
		t.Fatalf("Report.Path 应为目标路径 %s，实际 %q", path, rep.Path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读压缩后文件: %v", err)
	}
	afterChars := utf8.RuneCountInString(string(got))
	if afterChars > DefaultTargetChars {
		t.Fatalf("压缩后 %d 字符 > 目标 %d", afterChars, DefaultTargetChars)
	}
	if afterChars != rep.AfterChars {
		t.Fatalf("Report.AfterChars=%d 与落盘字符数 %d 不一致", rep.AfterChars, afterChars)
	}
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("应产生 1 个备份，实际 %d", len(baks))
	}
	if bak, err := os.ReadFile(baks[0]); err != nil || string(bak) != content {
		t.Fatalf("备份应保存压缩前全文（err=%v）", err)
	}
	if _, err := os.Stat(filepath.Join(dir, rep.ArchiveName)); err != nil {
		t.Fatalf("归档文件应落盘 %s: %v", rep.ArchiveName, err)
	}

	// 二次调用：文件仍在触发线之上但不该再写盘/再备份（幂等兜底）。
	_, changed2, err := CompactFileIfNeeded(path)
	if err != nil {
		t.Fatalf("二次压缩: %v", err)
	}
	if changed2 {
		t.Fatalf("二次压缩不应写盘")
	}
	got2, err := os.ReadFile(path)
	if err != nil || string(got2) != string(got) {
		t.Fatalf("二次压缩改动了文件（err=%v）", err)
	}
	if baks2, _ := filepath.Glob(path + ".bak-*"); len(baks2) != 1 {
		t.Fatalf("二次压缩不应新增备份，实际 %d", len(baks2))
	}
}

// TestMemoryCompactFileIfNeededLineTrigger 字符数未超但行数超阈值也触发
// 压缩（豁免提示语行数上限）；无条目可移时 Changed=false 不写盘。
func TestMemoryCompactFileIfNeededLineTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "MEMORY.md")
	var b strings.Builder
	b.WriteString("# MEMORY.md\n")
	for i := 0; i < TriggerLines+20; i++ {
		fmt.Fprintf(&b, "- [甲](file-%03d.md) — x\n", i) // 文件名唯一：本用例只测行数触发
	}
	content := b.String()
	if utf8.RuneCountInString(content) > TriggerChars {
		t.Fatalf("夹具字符数 %d 不应超过 %d（本用例只测行数触发）",
			utf8.RuneCountInString(content), TriggerChars)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写夹具: %v", err)
	}
	rep, changed, err := CompactFileIfNeeded(path)
	if err != nil {
		t.Fatalf("行数触发: %v", err)
	}
	if rep.BeforeLines != TriggerLines+21 { // 标题行 + N 条
		t.Fatalf("行数触发应进入压缩（BeforeLines=%d，期望 %d）", rep.BeforeLines, TriggerLines+21)
	}
	if changed {
		t.Fatalf("无重复/失效/超长条目时压缩应无变化（不写盘）: %+v", rep)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Fatalf("无变化时不得改文件（err=%v）", err)
	}
}

// TestMemoryCompactFileIfNeededErrors 错误路径：文件不存在=静默跳过；
// 路径本身是目录=读失败返回 error 且不产生任何写入。
func TestMemoryCompactFileIfNeededErrors(t *testing.T) {
	dir := t.TempDir()
	rep, changed, err := CompactFileIfNeeded(filepath.Join(dir, "absent.md"))
	if err != nil || changed {
		t.Fatalf("文件不存在应静默跳过: rep=%+v changed=%v err=%v", rep, changed, err)
	}
	if rep.Path != "" || rep.BeforeChars != 0 || rep.AfterChars != 0 {
		t.Fatalf("文件不存在应返回零 Report: %+v", rep)
	}

	// 目录占路径：os.ReadFile 必败（跨平台确定），且目录内容不被触碰。
	asDir := filepath.Join(dir, "MEMORY.md")
	if err := os.MkdirAll(asDir, 0o755); err != nil {
		t.Fatalf("建目录占位: %v", err)
	}
	rep, changed, err = CompactFileIfNeeded(asDir)
	if err == nil {
		t.Fatalf("路径为目录应返回错误")
	}
	if changed {
		t.Fatalf("出错不得报告已压缩: %+v", rep)
	}
	ents, rerr := os.ReadDir(asDir)
	if rerr != nil || len(ents) != 0 {
		t.Fatalf("出错不得在目录内写任何文件（err=%v n=%d）", rerr, len(ents))
	}
}

// TestMemoryCompactFileIfNeededReadOnly 只读文件：写回失败返回 error 且原
// 文件内容不变（Windows MoveFileEx 不能覆盖只读目标；POSIX rename 不受
// 文件只读位约束，无法构造该失败，跳过）。
func TestMemoryCompactFileIfNeededReadOnly(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("POSIX rename 可覆盖只读文件，无法构造写失败场景")
	}
	path := filepath.Join(t.TempDir(), "MEMORY.md")
	content := buildMemoryFixture(t)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写夹具: %v", err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("设只读: %v", err)
	}
	rep, changed, err := CompactFileIfNeeded(path)
	if err == nil {
		t.Fatalf("只读文件写回应失败（rep=%+v changed=%v）", rep, changed)
	}
	if changed {
		t.Fatalf("写回失败不得报告已压缩: %+v", rep)
	}
	got, rerr := os.ReadFile(path)
	if rerr != nil {
		t.Fatalf("读还原文件: %v", rerr)
	}
	if string(got) != content {
		t.Fatalf("压缩失败后原文件内容被改动（%d → %d 字节）", len(content), len(got))
	}
}

// TestMemoryFindProjectIndex 项目定位：pid 精确匹配、子目录向上回溯命中、
// 无匹配返回空串（绝不误压其他项目）。
func TestMemoryFindProjectIndex(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "proj")
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("建子目录: %v", err)
	}
	pid := ProjectID(root)
	if pid == "" {
		t.Fatalf("ProjectID(%s) 为空", root)
	}
	memDir := filepath.Join(home, ".zcode", "cli", "memories", "projects", pid, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("建记忆目录: %v", err)
	}
	path := filepath.Join(memDir, "MEMORY.md")
	if err := os.WriteFile(path, []byte("# MEMORY.md\n"), 0o644); err != nil {
		t.Fatalf("写索引: %v", err)
	}

	if got := FindProjectIndex(home, root); got != path {
		t.Fatalf("项目根应命中 %s，实际 %q", path, got)
	}
	if got := FindProjectIndex(home, sub); got != path {
		t.Fatalf("子目录应向上回溯命中 %s，实际 %q", path, got)
	}
	if got := FindProjectIndex(home, t.TempDir()); got != "" {
		t.Fatalf("无匹配目录应返回空串，实际 %q", got)
	}
	if got := FindProjectIndex("", root); got != "" {
		t.Fatalf("home 为空应返回空串，实际 %q", got)
	}
}
