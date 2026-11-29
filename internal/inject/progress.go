// 进度段注入（B4，2026-11-02）：从项目 task/ 最新计划文件抽「进度」段尾部
// 拼进 SessionStart 注入文本——长会话/压缩恢复后模型对「做到哪」失忆的兜底。
package inject

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"zb/internal/ledger"
)

// ProgressTail 取 dir/task/*.md 中 mtime 最新文件的「## 进度」/「# 进度」
// 标题段，抽其尾部 maxLines 行并按 UTF-8 rune 边界截到 ≤maxBytes，返回带
// 标签头行的注入文本；无 task 目录/glob 失败/读失败/无进度段/内容截空一律
// 返回 ""（fail-open，调用方静默跳过）。
func ProgressTail(dir string, maxLines, maxBytes int) string {
	if dir == "" || maxLines <= 0 || maxBytes <= 0 {
		return ""
	}
	matches, err := filepath.Glob(filepath.Join(dir, "task", "*.md"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	latest := ""
	var latestMod int64 // UnixNano int64 比较，防 ModTime 零值形态干扰
	for _, p := range matches {
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		if m := fi.ModTime().UnixNano(); latest == "" || m > latestMod {
			latest, latestMod = p, m
		}
	}
	if latest == "" {
		return ""
	}
	data, err := os.ReadFile(latest)
	if err != nil {
		return ""
	}
	seg := progressSection(string(data))
	tail := tailBytes(tailLines(seg, maxLines), maxBytes)
	if tail == "" {
		return ""
	}
	// 尾行「注入≠已读」：防模型凭注入内容直接 Edit 本文件（2026-11-02
	// 实测 not-been-read 错误 136 次/30 天，其中注入类文件占 1/3）。
	return fmt.Sprintf("# 项目进度提醒（task/ 最新计划文件 %s；注入≠已读，更新本文件前先 Read）\n\n%s",
		filepath.Base(latest), tail)
}

// progressSection 抽「进度」标题段正文（不含标题行本身）：标题=行首 1~2 个
// # + 空白 + 「进度」开头；段止于下一个级别 ≤ 标题级别的标题行（更深层级
// 的子标题属于本段）。无标题/段体空白返回 ""。CRLF 先归一为 LF。
func progressSection(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	start, level := -1, 0
	for i, ln := range lines {
		if lv, ok := progressHeading(ln); ok {
			start, level = i, lv
			break
		}
	}
	if start < 0 {
		return ""
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if n := headingLevel(lines[i]); n > 0 && n <= level {
			end = i
			break
		}
	}
	return strings.TrimSpace(strings.Join(lines[start+1:end], "\n"))
}

// progressHeading 判定行是否进度标题（#×1 或 ×2 后接空白+「进度」开头），
// 返回级别与命中与否；### 及更深不算（task 计划文件的进度段约定为一级或
// 二级标题，三级「进度」视为小节不抢段）。
func progressHeading(line string) (int, bool) {
	n := headingLevel(line)
	if n != 1 && n != 2 {
		return 0, false
	}
	rest := strings.TrimLeft(strings.TrimLeft(line, "#"), " \t")
	return n, strings.HasPrefix(rest, "进度")
}

// headingLevel 报告行的 ATX 标题级别（# 数量 1~6）；非标题行返回 0。
// ATX 契约：# 后必须空白或行尾（"##x" 不是标题）。
func headingLevel(line string) int {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n == 0 || n > 6 {
		return 0
	}
	if rest := line[n:]; rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return 0
	}
	return n
}

// tailLines 取文本尾部至多 maxLines 行（按 \n 切，CRLF 已在段抽取时归一）。
func tailLines(text string, maxLines int) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// tailBytes 把文本按 UTF-8 rune 边界截到 ≤maxBytes：多字节 rune 中间下刀
// 时前退到 rune 起点（产出恒合法 UTF-8）。
func tailBytes(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// cpTailMaxLines SessionStart 尾段行数上限（设计读路径 2：≤5 行）。
const cpTailMaxLines = 5

// CheckpointTail SessionStart 普通路径「最新续接点」尾段（ProgressTail 之后
// 追加，设计读路径 2）：ts（UTC 定形，金样确定性）+kind+git head8+dirty+
// 叙事首行+计划文件名，≤5 行；仅 Raw（未知 payload 版本/坏 payload）降级
// 原文截 120 rune。row 为 nil（库不存在/查无/坏库）或字段全空返回 ""——
// 调用方零追加（fail-open，Mac 空 db 场景纯文件指针形态照常）。纯函数零
// IO——金样测试锚点（internal/inject/checkpoint_inject_test.go）。
func CheckpointTail(row *ledger.CheckpointRow) string {
	if row == nil {
		return ""
	}
	var lines []string
	if row.Parsed != nil {
		p := row.Parsed
		lines = append(lines, "# 最新续接点（台账库；注入≠已读）")
		meta := p.Ts.UTC().Format("2006-01-02 15:04") + " kind=" + p.Kind
		if p.GitHead != "" {
			meta += fmt.Sprintf(" git=%s 脏%d", head8(p.GitHead), p.Dirty)
		}
		lines = append(lines, meta)
		if p.Narrative != "" {
			nl := cpLines(p.Narrative, 1)
			lines = append(lines, "叙事: "+nl[len(nl)-1])
		}
		if p.PlanPath != "" {
			lines = append(lines, "计划: "+filepath.Base(p.PlanPath))
		}
	} else {
		lines = append(lines, "# 最新续接点（台账库；payload 版本未知；注入≠已读）")
		lines = append(lines, truncateRunes(row.Raw, 120))
	}
	if len(lines) <= 1 {
		return ""
	}
	return strings.Join(capLines(lines, cpTailMaxLines), "\n")
}
