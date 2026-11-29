// dispatch.go：dispatch-check（R-dispatch）——Agent 派发 prompt 的锚点合规
// 纯文本断言。零 IO：引用文件的 os.Stat 由
// cmd 壳侧（guardRun 分流）完成后经 DispatchInput.RefExists 传入，本文件只
// 做字符串运算（guard 包毫秒级不变量，guard.go:1-4）。
//
// 三态判定：
//   - prompt 无任何代码文件引用（纯调研/视觉/翻译派发）→ 恒放行；
//   - file:line 引用盘上不存在且未标注「(新建)」→ 存在性违例（行号不校验
//     内容，只验文件存在——锚点真伪由人审/reviewer 兜底）；
//   - subagent_type ∈ {coder,coder53} 且引用了代码文件但 prompt 不含
//     「Read」→「Edit/Write 前先 Read 目标窗口」条款违例。
//
// deny 聚合全部违例单次报（每次 deny≈一次模型输出）。

package guard

import (
	"regexp"
	"strconv"
	"strings"
)

// codeFileRefRe 匹配 file:line 锚点引用（internal/guard/guard.go:87 形态）。
// 路径段用 \p{L}\p{N} 宽字符类：\w 是纯 ASCII，本仓 task 计划文件名大量
// 中文（2026-11-03-全流程节点强化.md:28 形态）漏拦是第一实测坑；(?:[A-Za-z]:)?
// 前缀覆盖 Windows 盘符（`F:` 的冒号在路径字符类外，漏掉会把 F:\x 吃成
// \x 致壳侧 stat 必败误报）。扩展名白名单保留：无扩展名约束会把「见 2:30
// 时间戳」类文本误当引用。:line 后缀是锚点的区分特征——裸文件名只进
// 「有无引用」布尔判定，不进存在性核验（无行号无法定位读窗）。
var codeFileRefRe = regexp.MustCompile(fileRefBody + `(?:go|py|ts|js|md|c|cpp|h|rs|sh|cmd|ps1|toml|json|yaml|yml):\d+`)

// fileRefBody 引用路径段公共形态：可选盘符 + 宽字符类路径段 + 扩展名点。
const fileRefBody = `(?:[A-Za-z]:)?[\p{L}\p{N}_.\/\\-]+\.`

// bareCodeFileRe 匹配裸代码文件名（无 :line 后缀；只供 coder 系「引用了
// 文件却没提 Read」的有无判定，不产出核验条目）。\b 防扩展名子串误配
// （如 .godoc/.pytest 不算 .py 面——\b 在扩展名后要求非词字符）。
var bareCodeFileRe = regexp.MustCompile(fileRefBody + `(?:go|py|ts|js|md|c|cpp|h|rs|sh|cmd|ps1)\b`)

// DispatchRef prompt 中的单个 file:line 引用。
type DispatchRef struct {
	Text string // 原文（含 :line，壳侧核验键与文案回显）
	Path string // 剥 :line 后的路径（壳侧 os.Stat 面）
	New  bool   // 所在行含新建标注（新建文件盘上不存在属预期，不构成违例）
}

// ExtractDispatchRefs 提取 prompt 中全部 file:line 引用（出现序、原文去重）。
// New 按引用所在行是否含「(新建)」/「新建:」/「新建：」标注判定——按行
// 而非全文：多文件清单里只给新建者标注，逐行判定才不误豁免既有文件。
func ExtractDispatchRefs(prompt string) []DispatchRef {
	lines := strings.Split(prompt, "\n")
	seen := map[string]bool{}
	var out []DispatchRef
	for _, ln := range lines {
		refs := codeFileRefRe.FindAllString(ln, -1)
		if len(refs) == 0 {
			continue
		}
		markedNew := strings.Contains(ln, "(新建)") || strings.Contains(ln, "（新建）") ||
			strings.Contains(ln, "新建:") || strings.Contains(ln, "新建：")
		for _, r := range refs {
			if seen[r] {
				continue
			}
			seen[r] = true
			p := r
			if i := strings.LastIndex(p, ":"); i > 0 {
				p = p[:i] // 最后一个冒号后是行号（F:\ 盘符冒号不是最后一次出现，无碍）
			}
			out = append(out, DispatchRef{Text: r, Path: p, New: markedNew})
		}
	}
	return out
}

// DispatchInput dispatch-check 判定输入：RefExists 键=DispatchRef.Text
// （引用原文），值=壳侧核验结果（相对 cwd 与 projectRoot 各试一次的 stat
// 结论）；未列出的引用按不存在处理（壳侧漏核验=从严，不静默放行）。
type DispatchInput struct {
	Prompt       string
	SubagentType string
	RefExists    map[string]bool
}

// coderLikeSubagents 「先 Read」条款适用面：coder 与升级档 coder53。
var coderLikeSubagents = map[string]bool{"coder": true, "coder53": true}

// ReadClauseApplies 报告 coder 系派发的「Edit/Write 前先 Read」条款是否适用
// （仅当 prompt 引用了代码文件）。**观测统计必须复用本函数**——若观测侧自行
// 实现正则或近似子集，会与拦截器实际触发集合漂移（2026-11-04 实测：全类型
// 混算报 76.9%，而真实触发集合 17/17=100%，差异全来自分母口径不同源）。
func ReadClauseApplies(subagentType, prompt string) bool {
	sub := strings.ToLower(strings.TrimSpace(subagentType))
	return coderLikeSubagents[sub] && bareCodeFileRe.MatchString(prompt)
}

// promptHasReadClause prompt 是否已含 Read 条款。ASCII 大小写不敏感：原先
// 区分大小写的 Contains 会把 prompt 里的小写 "read" 误判为缺条款（2026-11-04
// 修正），与观测侧 ToLower 统计口径对齐后两者不再可能打架。
func promptHasReadClause(prompt string) bool {
	return strings.Contains(strings.ToLower(prompt), "read")
}

// CheckDispatch 返回违例清单（空=放行）。存在性违例与条款违例聚合返回
// （deny 单次全报契约）；无任何代码文件引用（含裸文件名）恒 nil。
func CheckDispatch(in DispatchInput) []string {
	refs := ExtractDispatchRefs(in.Prompt)
	if len(refs) == 0 && !bareCodeFileRe.MatchString(in.Prompt) {
		return nil // 无引用的纯调研/视觉/翻译派发 → 放行（不误伤）
	}
	var bad []string
	for _, r := range refs {
		if r.New {
			continue
		}
		if !in.RefExists[r.Text] {
			bad = append(bad, "引用文件不存在："+r.Text+"（若为计划新建的文件，请在该引用同行标注「(新建)」）")
		}
	}
	sub := strings.ToLower(strings.TrimSpace(in.SubagentType))
	if coderLikeSubagents[sub] && !promptHasReadClause(in.Prompt) {
		bad = append(bad, "coder 系派发 prompt 引用了代码文件但未含「Read」条款：请在 prompt 补「Edit/Write 前先 Read 目标窗口（按 file:line 锚点 ±15 行窄读）」后重发")
	}
	return bad
}

// DispatchDenyReason 渲染聚合 deny 文案（含怎么改的可执行指引，按
// reasonMaxRunes 截断防撕裂中文）。
func DispatchDenyReason(bad []string) string {
	var b strings.Builder
	b.WriteString("派发被拒（dispatch-check）：prompt 的锚点/条款不合规，全部违例如下：\n")
	for i, s := range bad {
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(". ")
		b.WriteString(s)
		b.WriteString("\n")
	}
	b.WriteString("修正 prompt 后原样重发本 Agent 调用（其余参数不变）。")
	return truncateRunes(b.String(), reasonMaxRunes)
}
