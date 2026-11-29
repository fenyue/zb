// Package parser 实现 lessons 分片 md 与 knowledge 条目文件的解析。
// 解析规则逐条复刻 ~/.zcode/lessons/lessons.py 与 scout 勘察报告
// （task/2026-09-10-zkb-scout.md），任何形态偏差一律返回错误（fail-closed）。
package parser

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// entryLineRe 复刻 lessons.py:58 的条目识别正则：^(\d+(?:/\d+)?) \| 。
// 复合编号（"19/20"）与普通编号（"152"）均命中；头注/空行自动不命中。
var entryLineRe = regexp.MustCompile(`^(\d+(?:/\d+)?) \| `)

// LessonItem 是 lessons 分片中的一条条目（解析自单行）。
type LessonItem struct {
	Ref     string // 编号原样（"19/20" 复合形态逐字保留，与 counts.json 键耦合）
	Date    string // 日期字段原样（含 "08-24/26" 复合形态）
	Title   string // 摘要字段 → entry.title
	Root    string // 根因字段（缺省 ""）
	Fix     string // 正确模式字段（缺省 ""）
	Body    string // 条目原始行全文（不含换行符，字节精确，往返对账基准）
	FieldsN int    // 朴素分割字段数（规范 5；真实数据存在 4 字段合条形态，见 experiment#153）
}

// SplitLessonFields 按 " | "（空格-竖线-空格）分割字段。
// 字段内竖线的约定转义形态是 "\|"：反斜杠插在竖线前，使 " | " 序列
// 不可能出现在字段内部——toolchain.md:10 的 "tasklist \| grep" 即此形态
// （scout 报告 #1 已验证：转义竖线天然不会命中分隔符，无需后顾断言）。
func SplitLessonFields(line string) []string {
	return strings.Split(line, " | ")
}

// DisplayLessonBody 生成展示层条目行：把正文首字段的数字编号替换为短句柄
// （`152 | 08-23 | …` → `#ce1e 08-23 | …`）。
//
// 编号不再是身份（schema v2 起 lesson 的 ref 允许重复），但库内 body 是 md
// 往返/导出契约的载体，剥离只发生在展示层（inject/MCP/HTTP），不改库内 body。
//
// 正文可含多行（历史合并条目：同一 body 内以 \n 串接多条 `n | date | …`），
// 故按行处理：
//   - 每行命中 entryLineRe 均剥离「数字 + " | "」首字段（不只首行）；
//   - `#<handle> ` 前缀只加在首行（即首行被替换的编号位置）；
//   - 首行未命中（异常形态/知识正文误入）时原样前置句柄，不吞内容；后续行
//     未命中（代码行、缩进续行等）逐字保留；
//   - handle 为空（HandleMap 失败/条目不在映射内）时退化为只剥编号、不加
//     '#'——防御分支，展示内容仍完整；
//   - body 为空时只输出句柄，不留尾随空格；行结构（含结尾空行）原样保持。
//
// 纯函数，无 IO。
func DisplayLessonBody(handle, body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if m := entryLineRe.FindStringIndex(line); m != nil {
			lines[i] = line[m[1]:] // 正则 ^ 锚定，m[1] 即本行首字段之后
		}
	}
	rest := strings.Join(lines, "\n")
	if handle == "" {
		return rest
	}
	if rest == "" {
		return "#" + handle
	}
	return "#" + handle + " " + rest // 前缀只作用于首行
}

// ParseLessonsShard 解析单个分片 md 内容，返回按文件行序的条目。
// 头注（# 开头）、空行、说明行自动跳过。
// 规范形态 5 字段（编号/日期/摘要/根因/正确模式）；编号/日期/摘要（前 3 字段）
// 缺一即数据损坏报错（fail-closed）。真实数据存在 4 字段合条形态
// （experiment#153：根因/模式两字符合并），根因/正确模式按存在取用，缺省空串；
// 条目原文 Body 与注入/往返逻辑不受字段数影响（恒为整行）。
func ParseLessonsShard(shard, content string) ([]LessonItem, error) {
	var items []LessonItem
	for i, raw := range strings.Split(content, "\n") {
		line := strings.TrimSuffix(raw, "\r") // CRLF 容错：\r 不属于行内容
		m := entryLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		fields := SplitLessonFields(line)
		if len(fields) < 3 {
			return nil, fmt.Errorf("lessons 分片 %s 第 %d 行字段数=%d（<3，编号/日期/摘要不全）: %.80s", shard, i+1, len(fields), line)
		}
		it := LessonItem{
			Ref:     m[1],
			Date:    strings.TrimSpace(fields[1]),
			Title:   fields[2],
			Body:    line,
			FieldsN: len(fields),
		}
		if len(fields) >= 4 {
			it.Root = fields[3]
		}
		if len(fields) >= 5 {
			it.Fix = fields[4]
		}
		items = append(items, it)
	}
	return items, nil
}

var (
	dateFullRe  = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`)
	dateShortRe = regexp.MustCompile(`^(\d{1,2})-(\d{1,2})$`)
	leadNumRe   = regexp.MustCompile(`^\d+`)
)

// ParseLessonDate 复刻 lessons.py:19-40 parse_item_date：
//   - YYYY-M-D / YYYY-MM-DD：年份原样；
//   - MM-DD：无年份取当年，落在未来（>today）回退一年（跨年视角）；
//   - 复合日期（"08-24/26"）或其他非法形态：ok=false（fail-closed，
//     不参与近 7 天保底，date_norm 置空）。
//
// 返回规范串 YYYY-MM-DD（等价 Python date.isoformat()，月日补零）。
func ParseLessonDate(raw string, today time.Time) (string, bool) {
	today = dayOf(today.Year(), int(today.Month()), today.Day())
	var y, mo, dy int
	if m := dateFullRe.FindStringSubmatch(raw); m != nil {
		y, mo, dy = atoi(m[1]), atoi(m[2]), atoi(m[3])
	} else if m := dateShortRe.FindStringSubmatch(raw); m != nil {
		y, mo, dy = today.Year(), atoi(m[1]), atoi(m[2])
	} else {
		return "", false
	}
	if !validMonthDay(y, mo, dy) {
		return "", false // Python datetime.date ValueError → None
	}
	if dayOf(y, mo, dy).After(today) {
		y-- // 未来日期回退一年（lessons.py:36-37）
		if !validMonthDay(y, mo, dy) {
			return "", false // 02-29 落非闰年：replace(year=y-1) ValueError → None
		}
	}
	return fmt.Sprintf("%04d-%02d-%02d", y, mo, dy), true
}

// LeadingNum 取编号串首段数字（"19/20"→19），
// 复刻 lessons.py:87 的 int(re.match(r'\d+', x[0]).group())——top 排序次键。
func LeadingNum(ref string) (int, error) {
	s := leadNumRe.FindString(ref)
	if s == "" {
		return 0, fmt.Errorf("编号串 %q 无前导数字", ref)
	}
	return strconv.Atoi(s)
}

// validMonthDay 校验 mo/dy 在 y 年是否为真实存在的日期。
func validMonthDay(y, mo, dy int) bool {
	if mo < 1 || mo > 12 || dy < 1 {
		return false
	}
	// 当月最后一天 = 下月第 0 天（time 归一化）
	last := time.Date(y, time.Month(mo)+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return dy <= last
}

func dayOf(y, mo, dy int) time.Time {
	return time.Date(y, time.Month(mo), dy, 0, 0, 0, 0, time.UTC)
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
