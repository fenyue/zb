// compact_test.go：MEMORY 索引压缩规则钉死（2026-11-28 记忆治理 B）。
// 夹具用真实索引形态（中文 + 3 条同 file 重复 + 2 条失效 + 1 条超长 hook），
// 目标/口径与 cmd/zb memory compact 契约一致。

package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

const dupLastMarker = "最新内容-保留我"

// buildMemoryFixture 构造 ≥26,000 字符索引；填充条目 hook 均 ≤700 字符，
// 保证规则 4（按序补压）必须参与才能达标。
func buildMemoryFixture(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("# MEMORY.md\n\n## 活跃任务与待拍板\n")
	b.WriteString("- [重复主题 旧](dup-topic.md) — 旧内容 AAA\n")
	b.WriteString("- [重复主题 中](dup-topic.md) — 中间内容 BBB\n")
	b.WriteString("- [重复主题 新](dup-topic.md) — " + dupLastMarker + "\n")
	b.WriteString("- [旧方案（已退役）](retired-a.md) — 旧实现细节\n")
	b.WriteString("- [普通标题](retired-b.md) — 该方案已删除，不再使用\n")
	b.WriteString("- ~~早已压缩~~（已退役，见 [old.md](old.md)）\n")
	b.WriteString("- [超长条目](long-hook.md) — " + strings.Repeat("超长说明", 200) + "\n")
	b.WriteString("\n## 工作纪律\n")
	for i := 0; utf8.RuneCountInString(b.String()) < 26000; i++ {
		if i > 400 {
			t.Fatalf("夹具构建未收敛（i=%d）", i)
		}
		b.WriteString(fmt.Sprintf("- [填充条目 %03d](fill-%03d.md) — %s\n", i, i, strings.Repeat("可读记忆正文", 15)))
	}
	b.WriteString("\n## 归档\n- [archived-index-2026-11-20.md](archived-index-2026-11-20.md)\n")
	return b.String()
}

// TestMemoryCompactRules 验收 2/5：26K 夹具 → ≤24K、重复留最后、失效变一行
// 标记、超长进归档、非条目行原样保留、二次压缩幂等。
func TestMemoryCompactRules(t *testing.T) {
	content := buildMemoryFixture(t)
	beforeChars := utf8.RuneCountInString(content)
	if beforeChars < 26000 {
		t.Fatalf("夹具字符数不足: %d", beforeChars)
	}

	out, rep, err := Compact(content, DefaultTargetChars)
	if err != nil {
		t.Fatalf("Compact 报错: %v", err)
	}
	afterChars := utf8.RuneCountInString(out)
	if afterChars > DefaultTargetChars {
		t.Fatalf("压缩后 %d 字符 > 目标 %d", afterChars, DefaultTargetChars)
	}
	if rep.BeforeChars != beforeChars || rep.AfterChars != afterChars {
		t.Fatalf("Report 字符口径不一致: before=%d/%d after=%d/%d",
			rep.BeforeChars, beforeChars, rep.AfterChars, afterChars)
	}
	if !rep.Changed {
		t.Fatalf("26K 夹具应发生压缩")
	}
	if rep.RemovedDuplicates != 2 {
		t.Fatalf("重复应删 2 条（3 留 1），实际 %d", rep.RemovedDuplicates)
	}
	if rep.Retired != 1 {
		t.Fatalf("失效应标记 1 条（只认标题括注），实际 %d", rep.Retired)
	}
	if rep.OverlongArchived != 1 {
		t.Fatalf("超长应归档 1 条，实际 %d", rep.OverlongArchived)
	}
	if rep.TailArchived == 0 {
		t.Fatalf("26K→24K 必须触发按序补压（TailArchived 应 >0）")
	}
	if !regexp.MustCompile(`^archived-index-\d{8}\.md$`).MatchString(rep.ArchiveName) {
		t.Fatalf("归档文件名形态不符: %q", rep.ArchiveName)
	}
	if len(rep.ArchiveLines) != rep.OverlongArchived+rep.TailArchived {
		t.Fatalf("归档行数与计数不一致: lines=%d overlong=%d tail=%d",
			len(rep.ArchiveLines), rep.OverlongArchived, rep.TailArchived)
	}
	if !strings.Contains(strings.Join(rep.ArchiveLines, "\n"), "[超长条目](long-hook.md)") {
		t.Fatalf("归档内容缺超长条目原行")
	}

	// 重复：只剩最后一条（最新内容），更早两条及其正文消失。
	if got := strings.Count(out, "dup-topic.md"); got != 1 {
		t.Fatalf("重复主题应只剩 1 行，实际 %d", got)
	}
	if !strings.Contains(out, dupLastMarker) {
		t.Fatalf("保留的应是最后一条（含 %q）", dupLastMarker)
	}
	for _, gone := range []string{"旧内容 AAA", "中间内容 BBB"} {
		if strings.Contains(out, gone) {
			t.Fatalf("更早的重复条目未删除: %q", gone)
		}
	}

	// 失效：只认标题括注；hook 提到「已删除」但标题正常的条目不得整条退役。
	if !strings.Contains(out, "- ~~旧方案（已退役）~~（已退役，见") {
		t.Fatalf("标题括注命中失效未变标记行")
	}
	if strings.Contains(out, "- ~~普通标题~~") {
		t.Fatalf("hook 提到已删除不应整条退役（只认标题括注）")
	}
	if !strings.Contains(out, "该方案已删除") {
		t.Fatalf("负例条目的正文应保留")
	}

	// 已是标记形态的行原样保留（不重复处理）。
	if got := strings.Count(out, "~~早已压缩~~"); got != 1 {
		t.Fatalf("既有标记行应原样保留 1 份，实际 %d", got)
	}

	// 超长：索引留指针，原 hook 不再出现。
	if !strings.Contains(out, "— 详见 "+rep.ArchiveName) {
		t.Fatalf("超长条目应留归档指针（%s）", rep.ArchiveName)
	}
	if strings.Contains(out, strings.Repeat("超长说明", 60)) {
		t.Fatalf("超长 hook 应已移出索引")
	}

	// 非条目行原样保留。
	for _, keep := range []string{"# MEMORY.md", "## 活跃任务与待拍板", "## 工作纪律", "## 归档", "archived-index-2026-11-20.md"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("非条目行丢失: %q", keep)
		}
	}

	// 幂等：二次压缩无变化且逐字节相等。
	out2, rep2, err2 := Compact(out, DefaultTargetChars)
	if err2 != nil {
		t.Fatalf("二次 Compact 报错: %v", err2)
	}
	if rep2.Changed {
		t.Fatalf("二次压缩应 changed=false（动作计数 %+v）", rep2)
	}
	if out2 != out {
		t.Fatalf("二次压缩输出与首次不一致（幂等破坏）")
	}
	if rep2.AfterChars != rep.AfterChars {
		t.Fatalf("二次压缩字符数漂移: %d → %d", rep.AfterChars, rep2.AfterChars)
	}
}

// TestMemoryCompactEdgeCases 空/畸形/CRLF/极端 target 均不 panic、fail-open。
func TestMemoryCompactEdgeCases(t *testing.T) {
	// 空文件。
	out, rep, err := Compact("", DefaultTargetChars)
	if err != nil || out != "" || rep.Changed || rep.BeforeLines != 0 || rep.AfterChars != 0 {
		t.Fatalf("空文件应零变化: out=%q rep=%+v err=%v", out, rep, err)
	}

	// 畸形行原样保留（不匹配=others）。
	malformed := "# t\n- [缺右括号](x.md — y\n- 普通行\n- [标题没有文件](nofile)\n"
	out, rep, err = Compact(malformed, DefaultTargetChars)
	if err != nil {
		t.Fatalf("畸形输入不应报错: %v", err)
	}
	if out != malformed || rep.Changed {
		t.Fatalf("畸形输入应逐字节原样保留（fail-open）: %q", out)
	}

	// CRLF 文件未变更时必须逐字节还原（不因换行归一而假 Changed）。
	crlf := "# MEMORY.md\r\n- [A](a.md) — 短 hook\r\n"
	out, rep, err = Compact(crlf, DefaultTargetChars)
	if err != nil || out != crlf || rep.Changed {
		t.Fatalf("CRLF 未变更应逐字节相等: out=%q changed=%v err=%v", out, rep.Changed, err)
	}

	// target 极小：hook 长于指针行的条目全部归档，只剩指针行；不 panic、
	// 不死循环（指针行不再被当作可移候选）。
	small := "- [甲](a.md) — " + strings.Repeat("甲内容", 20) + "\n- [乙](b.md) — " + strings.Repeat("乙内容", 20) + "\n"
	out, rep, err = Compact(small, 10)
	if err != nil {
		t.Fatalf("极小 target 不应报错: %v", err)
	}
	if !rep.Changed || strings.Count(out, "详见 archived-index-") != 2 {
		t.Fatalf("极小 target 应把两条都转指针行: %q rep=%+v", out, rep)
	}
	if strings.Contains(out, "甲内容") || strings.Contains(out, "乙内容") {
		t.Fatalf("极小 target 下原 hook 应已移出索引: %q", out)
	}
}

// TestMemoryWriteAtomicAndArchive 原子写产生备份；归档重复追加去重。
func TestMemoryWriteAtomicAndArchive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "MEMORY.md")
	if err := os.WriteFile(path, []byte("old-content"), 0o644); err != nil {
		t.Fatalf("准备原文件: %v", err)
	}
	if err := WriteAtomic(path, []byte("new-content")); err != nil {
		t.Fatalf("WriteAtomic: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "new-content" {
		t.Fatalf("替换后内容不符: %q err=%v", got, err)
	}
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("应有 1 个备份，实际 %d", len(baks))
	}
	old, err := os.ReadFile(baks[0])
	if err != nil || string(old) != "old-content" {
		t.Fatalf("备份应保存原内容: %q err=%v", old, err)
	}

	lines := []string{"- [X](x.md) — 原行一", "- [Y](y.md) — 原行二"}
	if err := AppendArchive(dir, "archived-index-20260101.md", lines); err != nil {
		t.Fatalf("AppendArchive: %v", err)
	}
	if err := AppendArchive(dir, "archived-index-20260101.md", lines); err != nil {
		t.Fatalf("AppendArchive 二次: %v", err)
	}
	arc, err := os.ReadFile(filepath.Join(dir, "archived-index-20260101.md"))
	if err != nil {
		t.Fatalf("读归档: %v", err)
	}
	if strings.Count(string(arc), "原行一") != 1 || strings.Count(string(arc), "原行二") != 1 {
		t.Fatalf("重复追加未去重: %q", arc)
	}
	if !strings.Contains(string(arc), "# 归档索引 2026-01-01") {
		t.Fatalf("新归档文件缺头: %q", arc)
	}
}
