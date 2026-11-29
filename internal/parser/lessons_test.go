package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 真实样本拷贝位于仓库 testdata/（导入测试红线：绝不触碰 ~/.zcode 原目录）。
const testdataLessons = "../../testdata/lessons"

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testdataLessons, name))
	if err != nil {
		t.Fatalf("读 testdata: %v", err)
	}
	return string(data)
}

func TestParseLessonsShardRealCounts(t *testing.T) {
	want := map[string]int{
		"cpp": 7, "general": 23, "experiment": 10, "toolchain": 9, "windows": 4, "zcode": 13,
	}
	total := 0
	for shard, n := range want {
		items, err := ParseLessonsShard(shard, readTestdata(t, shard+".md"))
		if err != nil {
			t.Fatalf("分片 %s 解析失败: %v", shard, err)
		}
		if len(items) != n {
			t.Errorf("分片 %s 条目数=%d 期望 %d", shard, len(items), n)
		}
		total += len(items)
	}
	if total != 66 {
		t.Errorf("总条目=%d 期望 66", total)
	}
}

func TestParseLessonsShardSpecialSamples(t *testing.T) {
	// toolchain.md:10 转义竖线样本：必须切出恰好 5 字段且分隔不误伤 "\|"。
	toolchain, err := ParseLessonsShard("toolchain", readTestdata(t, "toolchain.md"))
	if err != nil {
		t.Fatal(err)
	}
	var escaped *LessonItem
	for _, it := range toolchain {
		if strings.Contains(it.Body, `\|`) {
			escaped = &it
			break
		}
	}
	if escaped == nil {
		t.Fatal("toolchain.md 中未找到含 \\| 的条目（样本缺失）")
	}
	fields := SplitLessonFields(escaped.Body)
	if len(fields) != 5 {
		t.Fatalf("转义竖线条目字段数=%d 期望 5: %s", len(fields), escaped.Body)
	}
	if !strings.Contains(fields[3]+fields[4], "|") {
		t.Errorf("转义竖线应保留在字段内: %q / %q", fields[3], fields[4])
	}

	// 复合编号/复合日期（toolchain.md:3 = "32/76 | 08-24/26 | ..."）。
	var compound *LessonItem
	for _, it := range toolchain {
		if it.Ref == "32/76" {
			compound = &it
		}
	}
	if compound == nil {
		t.Fatal("未找到复合编号条目 32/76")
	}
	if compound.Date != "08-24/26" {
		t.Errorf("复合日期=%q 期望 08-24/26", compound.Date)
	}

	// zcode.md:11 超长单行（~1100 字符）。
	zcode, err := ParseLessonsShard("zcode", readTestdata(t, "zcode.md"))
	if err != nil {
		t.Fatal(err)
	}
	maxLen := 0
	for _, it := range zcode {
		if len(it.Body) > maxLen {
			maxLen = len(it.Body)
		}
	}
	if maxLen < 1000 {
		t.Errorf("超长行样本缺失：最长条目 %d 字节（期望 >=1000）", maxLen)
	}
}

// TestParseLessonsShardFixture 构造 fixture：CRLF/emoji/三种引号/反引号/转义竖线/超长行。
func TestParseLessonsShardFixture(t *testing.T) {
	long := "超长字段" + strings.Repeat("①②③④⑤⑥⑦⑧⑨⑩", 110) // 5+110*30=3305 字节
	lines := []string{
		"# lessons 片段·fixture",
		"# 头注说明：行格式：编号 | 日期 | 摘要 | Root Cause | 正确模式",
		`1 | 09-10 | 摘要 ` + "`code`" + ` "双引号" '单引号' 🚀✅ | 根因 tasklist \| grep | 模式 x \| y`,
		`19/20 | 08-24/26 | 复合编号+复合日期 | 根因 | 模式`,
		`2 | 2026-09-10 | ` + long + ` | 根因 | 模式`,
		"",
	}
	content := strings.Join(lines, "\r\n") // 全 CRLF fixture
	items, err := ParseLessonsShard("fixture", content)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("条目数=%d 期望 3", len(items))
	}
	first := items[0]
	if first.Ref != "1" || first.Date != "09-10" {
		t.Errorf("首条 ref/date = %q/%q", first.Ref, first.Date)
	}
	// 字节精确：Body 必须等于源行去掉 CRLF 后的原样。
	if first.Body != lines[2] {
		t.Errorf("Body 字节不精确:\n got=%q\nwant=%q", first.Body, lines[2])
	}
	if strings.ContainsRune(first.Body, '\r') {
		t.Error("CRLF 的 \\r 残留在 Body 中")
	}
	if items[1].Ref != "19/20" || items[1].Date != "08-24/26" {
		t.Errorf("复合条目 ref/date=%q/%q", items[1].Ref, items[1].Date)
	}
	if len(items[2].Body) < 1100 {
		t.Errorf("超长条目 Body=%d 字节（期望 >=1100）", len(items[2].Body))
	}
	if SplitLessonFields(first.Body)[3] != "根因 tasklist \\| grep" {
		t.Errorf("转义竖线字段=%q", SplitLessonFields(first.Body)[3])
	}
}

func TestParseLessonDate(t *testing.T) {
	d := func(s string) time.Time {
		ts, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	cases := []struct {
		raw   string
		today string
		want  string // "" 表示 ok=false
	}{
		{"08-24", "2026-09-10", "2026-08-24"},      // MM-DD 补当年
		{"2026-09-07", "2026-09-10", "2026-09-07"}, // YYYY-MM-DD 原样
		{"2026-9-7", "2026-09-10", "2026-09-07"},   // 单位数字月日
		{"01-07", "2025-01-05", "2024-01-07"},      // 未来 → 回退一年
		{"02-29", "2024-12-31", "2024-02-29"},      // 闰年 2-29 已过去：原样
		{"08-24/26", "2026-09-10", ""},             // 复合日期 fail-closed
		{"02-29", "2024-01-15", ""},                // 2024-02-29 未来 → 2023 非闰 → 无效
		{"02-30", "2026-09-10", ""},                // 非法日
		{"13-01", "2026-09-10", ""},                // 非法月
		{"2026-13-01", "2026-09-10", ""},           // 非法月（全格式）
		{"abc", "2026-09-10", ""},                  // 垃圾
		{"2026-09-07x", "2026-09-10", ""},          // 尾杂
	}
	for _, c := range cases {
		got, ok := ParseLessonDate(c.raw, d(c.today))
		if c.want == "" && ok {
			t.Errorf("ParseLessonDate(%q, %s)=%q 期望失败", c.raw, c.today, got)
		}
		if c.want != "" && (!ok || got != c.want) {
			t.Errorf("ParseLessonDate(%q, %s)=%q ok=%v 期望 %q", c.raw, c.today, got, ok, c.want)
		}
	}
}

// TestParseLessonsShardFourFieldReal：真实数据存在 4 字段合条形态
// （experiment#153：根因/模式合并，朴素分割仅 3 个分隔符），解析必须容纳且 Body 完整。
func TestParseLessonsShardFourFieldReal(t *testing.T) {
	experiment, err := ParseLessonsShard("experiment", readTestdata(t, "experiment.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(experiment) != 10 {
		t.Fatalf("experiment 条目=%d 期望 10", len(experiment))
	}
	var four *LessonItem
	for _, it := range experiment {
		if it.FieldsN == 4 {
			four = &it
		}
	}
	if four == nil {
		t.Fatal("未找到 4 字段真实样本 experiment#153")
	}
	if four.Ref != "153" || four.Title == "" || four.Root == "" || four.Fix != "" {
		t.Errorf("4 字段形态解析: ref=%s title_len=%d root_len=%d fix=%q",
			four.Ref, len(four.Title), len(four.Root), four.Fix)
	}
	// <3 字段（编号/日期/摘要不全）仍是数据损坏。
	if _, err := ParseLessonsShard("bad", "1 | 08-24\n"); err == nil {
		t.Error("<3 字段应报错")
	}
}

func TestLeadingNum(t *testing.T) {
	if n, _ := LeadingNum("19/20"); n != 19 {
		t.Errorf("LeadingNum(19/20)=%d 期望 19", n)
	}
	if n, _ := LeadingNum("152"); n != 152 {
		t.Errorf("LeadingNum(152)=%d 期望 152", n)
	}
	if _, err := LeadingNum("x"); err == nil {
		t.Error("LeadingNum(无数字) 应报错")
	}
}

// TestDisplayLessonBody：展示层把正文首字段数字替换为短句柄（T5）。
// 四形态 + 多行合并条目 + 防御边界（空 handle/空 body）。
func TestDisplayLessonBody(t *testing.T) {
	cases := []struct {
		name         string
		handle, body string
		want         string
	}{
		{"普通数字", "ce1e", "152 | 08-23 | 摘要 | 根因 | 模式", "#ce1e 08-23 | 摘要 | 根因 | 模式"},
		{"复合编号", "ce1e", "19/20 | 08-23 | 摘要", "#ce1e 08-23 | 摘要"},
		{"无数字前缀", "ce1e", "行1 内容", "#ce1e 行1 内容"},
		{"空 body", "ce1e", "", "#ce1e"},
		{"空 handle 剥离数字", "", "152 | 08-23 | 摘要", "08-23 | 摘要"},
		{"空 handle 无数字", "", "行1 内容", "行1 内容"},
		// 历史合并条目：多行 body 每行都带编号，逐行剥离、前缀只在首行。
		{"多行合并条目", "ce1e", "147 | 2026-09-07 | 甲\n315 | 2026-08-29 | 乙\n",
			"#ce1e 2026-09-07 | 甲\n2026-08-29 | 乙\n"},
		{"多行后续非编号行保留", "ce1e", "147 | 2026-09-07 | 甲\n  代码: foo(1)\n",
			"#ce1e 2026-09-07 | 甲\n  代码: foo(1)\n"},
		{"空 handle 多行", "", "147 | 甲\n315 | 乙\n", "甲\n乙\n"},
	}
	for _, c := range cases {
		if got := DisplayLessonBody(c.handle, c.body); got != c.want {
			t.Errorf("%s: DisplayLessonBody(%q,%q)=%q 期望 %q", c.name, c.handle, c.body, got, c.want)
		}
	}
	// 反例：非行首数字（行中出现 " | "）不得被当作编号剥离；后续行同理。
	if got := DisplayLessonBody("ce1e", "前缀 152 | 08-23"); got != "#ce1e 前缀 152 | 08-23" {
		t.Errorf("非行首编号不应剥离: %q", got)
	}
	if got := DisplayLessonBody("ce1e", "147 | 甲\n前缀 315 | 续"); got != "#ce1e 甲\n前缀 315 | 续" {
		t.Errorf("后续行非行首编号不应剥离: %q", got)
	}
}
