// reviewermag.go：reviewer 弹夹（R-reviewer-mag，2026-11-03 全流程节点强化
// 批次 5）纯文本断言。零 IO：diff 文件清单与 lessons 库命中由 cmd 壳侧
//（guard_workflow.go reviewerMagShell）完成后传入，本文件只做字符串运算
//（guard 包毫秒级不变量，guard.go:1-4）。
//
// 语义：reviewer 派发 prompt 未附与本 diff 相关的历史教训 → deny 并回带
// 命中摘要（要求重发时附加）；prompt 已含任一命中条目的句柄或标题前缀
// → 模型已自觉带上，判定为已合规。fail-open 边界（git 不可用/查询失败/
// 零命中放行）在壳侧，本文件只表达「命中且未附」这一明确缺项。

package guard

import (
	"fmt"
	"strconv"
	"strings"
)

// magSummaryRunes deny 文案中每条摘要保留长度（rune）；magTitleRefRunes 判
// 「prompt 已附」的标题前缀长度。标题只取前缀：模型转述教训时常带开头，
// 全等匹配会漏放（deny 一次≈一次模型输出，宁放不拦）。
const (
	magSummaryRunes  = 80
	magTitleRefRunes = 8
)

// HasLessonRefs prompt 是否已附任一命中条目：refs 元素为句柄（#xxxx 形态）
// 或标题前缀（guard.MagRefKeys 产出），任一出现即 true。句柄按去 # 后小写
// 不敏感比较（store.handle 归一化同口径），标题前缀逐字 contains。
func HasLessonRefs(prompt string, refs []string) bool {
	lower := strings.ToLower(prompt)
	for _, r := range refs {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(r)) {
			return true
		}
		if norm := strings.TrimPrefix(strings.ToLower(r), "#"); norm != "" && strings.Contains(lower, norm) {
			return true
		}
	}
	return false
}

// MagRefKeys 单条命中条目的「已附」判定键：句柄（# 前缀形态，HasLessonRefs
// 内再做去 # 容错）+ 标题前 magTitleRefRunes rune。
func MagRefKeys(handle, title string) []string {
	return []string{"#" + handle, truncateRunes(title, magTitleRefRunes)}
}

// MagEntryLine deny 文案中的单条行：#句柄 + 摘要首 magSummaryRunes rune
// （lesson 摘要=Title，与 zb query 输出口径一致）。
func MagEntryLine(handle, summary string) string {
	return "#" + handle + " " + truncateRunes(summary, magSummaryRunes)
}

// MagDenyReason 聚合 deny 文案：说明+逐条命中摘要+重发指引（含怎么改的
// 可执行指引，deny 单次全报契约），总长按 reasonMaxRunes 截断防撕裂中文。
func MagDenyReason(entries []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "派发被拒（reviewer-mag）：reviewer 派发未附相关历史教训，以下 %d 条与本 diff 改动文件相关，重发 prompt 时附加其摘要：\n", len(entries))
	for i, e := range entries {
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(". ")
		b.WriteString(e)
		b.WriteString("\n")
	}
	b.WriteString("把上述教训要点（含句柄 #xxxx 任一即可）并入派发 prompt 后原样重发本 Agent 调用（其余参数不变）。")
	return truncateRunes(b.String(), reasonMaxRunes)
}
