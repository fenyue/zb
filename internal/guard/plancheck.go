// plancheck.go：plan-check（R-plan，2026-11-03 全流程节点强化批次 2）——
// 新建计划文件的内容合规纯文本断言。触发面（Write + <root>/task/*.md +
// 文件当前不存在）由 cmd 壳侧判定后调用；Edit 与已存在文件一律放行（壳侧
// 不触发，防误伤既有文件）。零 IO：模板骨架全文由壳侧读盘后以字符串传入
// 渲染（guard 包毫秒级不变量，guard.go:1-4）。
//
// 四项必备（task/_TEMPLATE.md 骨架契约）：
//   1) 问题重述含「要什么」且含「不要什么」；
//   2) 「预期改动文件」节存在且 ≥1 个非空列表项；
//   3) 「验收标准」节存在且 ≥1 行含反引号或 go test/test.sh/pytest；
//   4) 「领域致命项」节存在且数字编号条目 ≥3。
// 缺项聚合返回，deny 文案附模板骨架或模板路径指引。

package guard

import (
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// IsPlanFilePath 报告 filePath 是否项目 task/ 下的 .md 计划文件路径。
// 分隔符两种形态归一后判定；前缀比较 Windows 大小写不敏感（盘符/目录大小
// 写漂移常见，与 cliops.samePath 同思路——本包自持实现不跨包耦合）。
func IsPlanFilePath(filePath, projectRoot string) bool {
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(filePath) == "" {
		return false
	}
	fp := filepath.ToSlash(filepath.Clean(strings.TrimSpace(filePath)))
	root := filepath.ToSlash(filepath.Clean(strings.TrimSpace(projectRoot)))
	if runtime.GOOS == "windows" {
		// 根后必须紧跟 '/'：防「<root>任意字符task/...」前缀伪命中（ToSlash 后恒正斜杠）
		if len(fp) <= len(root) || !strings.EqualFold(fp[:len(root)], root) || fp[len(root)] != '/' {
			return false
		}
	} else if !strings.HasPrefix(fp, root+"/") {
		return false
	}
	rel := fp[len(root)+1:]
	if !strings.HasPrefix(rel, "task/") || !strings.HasSuffix(rel, ".md") {
		return false
	}
	// 只认 task/ 直接子文件（12-06 审计 A8：子目录文档——tester 的 BUG 报告、
	// architect 约定的 design/acceptance——被误当计划要求凑骨架）；嵌套一层
	// 即不算计划文件。
	rest := rel[len("task/"):]
	return !strings.Contains(rest, "/")
}

// planNumItemRe 领域致命项的数字编号行形态（「1. 」「2、」）；序号后须有
// 非空白正文——模板原样「1. 」占位不计入（防逐字照抄骨架骗过门禁）。
var planNumItemRe = regexp.MustCompile(`^\d+[.、]\s*\S`)

// CheckPlanFile 校验新建计划文件内容，返回缺失项清单（空=合规）。逐行
// 状态机：``` 围栏内内容不参与判定（代码块里的 #/文本不得扰动节状态）；
// 节名按标题行子串匹配（模型自拟计划常带「（≥3 条…）」类后缀）。
// 标题级别规则：活跃节内的**更深子标题**（### 等）继承当前节不重置——
// 「验收标准/领域致命项」下用子标题分批是合规写法，重置会漏计误拦；
// 同级或更浅标题才切换节状态。
func CheckPlanFile(filePath, content string) []string {
	_ = filePath // 内容校验与路径无关；参数位保留对齐契约（触发判定在壳侧）
	lines := strings.Split(content, "\n")
	// 「要什么/不要什么」双口径（2026-11-03 P2 收紧）：raw=全文扫（文档无
	// 三问节时沿用，防合法计划被拦）；Sec=仅「三问/盲区」节内命中（节存在
	// 时只认节内，文档前部游离字样不算）。循环后按 sawSanwen 选口径。
	hasWantRaw, hasNotWantRaw := false, false
	hasWantSec, hasNotWantSec := false, false
	inFiles, inAccept, inFatal, inSanwen := false, false, false, false
	sawFiles, sawAccept, sawFatal, sawSanwen := false, false, false, false
	filesNonEmpty, acceptHasCmd := false, false
	fatalCount := 0
	inCode := false
	activeLevel := 0
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		if strings.HasPrefix(t, "#") { // 节标题行
			level := strings.Count(t, "#")
			if (inFiles || inAccept || inFatal || inSanwen) && level > activeLevel {
				continue // 活跃节的子标题：继承当前节，正文继续计入
			}
			inFiles = strings.Contains(t, "预期改动文件")
			inAccept = strings.Contains(t, "验收标准")
			inFatal = strings.Contains(t, "领域致命项")
			inSanwen = strings.Contains(t, "三问") || strings.Contains(t, "盲区")
			activeLevel = level
			sawFiles = sawFiles || inFiles
			sawAccept = sawAccept || inAccept
			sawFatal = sawFatal || inFatal
			sawSanwen = sawSanwen || inSanwen
			continue
		}
		if t == "" {
			continue
		}
		if strings.Contains(ln, "要什么") {
			hasWantRaw = true
			hasWantSec = hasWantSec || inSanwen
		}
		if strings.Contains(ln, "不要什么") {
			hasNotWantRaw = true
			hasNotWantSec = hasNotWantSec || inSanwen
		}
		if inFiles && strings.HasPrefix(t, "- ") && strings.TrimSpace(strings.TrimPrefix(t, "- ")) != "" {
			filesNonEmpty = true
		}
		// 验收命令判定排除模板占位「<命令>」形态（反引号内占位非真命令）
		if inAccept && !strings.Contains(t, "<命令>") &&
			(strings.Contains(t, "`") || strings.Contains(t, "go test") ||
				strings.Contains(t, "test.sh") || strings.Contains(t, "pytest")) {
			acceptHasCmd = true
		}
		if inFatal && planNumItemRe.MatchString(t) {
			fatalCount++
		}
	}
	// 口径选择：文档存在三问节 → 只认节内命中（收紧形态）；节缺失 → 全文
	// 扫维持原行为（放行方向优先，reviewer 定性）。
	hasWant, hasNotWant := hasWantRaw, hasNotWantRaw
	if sawSanwen {
		hasWant, hasNotWant = hasWantSec, hasNotWantSec
	}
	var missing []string
	if !hasWant {
		missing = append(missing, "缺「要什么」（问题重述：目标与验收线）")
	}
	if !hasNotWant {
		missing = append(missing, "缺「不要什么」（问题重述：明确排除面）")
	}
	if !sawFiles {
		missing = append(missing, "缺「预期改动文件」节")
	} else if !filesNonEmpty {
		missing = append(missing, "「预期改动文件」节无非空清单项（至少一条真实路径或「新建:」前缀）")
	}
	if !sawAccept {
		missing = append(missing, "缺「验收标准」节")
	} else if !acceptHasCmd {
		missing = append(missing, "「验收标准」节无可执行命令（每条须含反引号命令或 go test/test.sh/pytest）")
	}
	if !sawFatal {
		missing = append(missing, "缺「领域致命项」节")
	} else if fatalCount < 3 {
		missing = append(missing, "「领域致命项」不足 3 条数字编号项（现 "+strconv.Itoa(fatalCount)+" 条）")
	}
	return missing
}

// PlanDenyReason 渲染 plan-check deny 文案：缺失项全列 + 骨架指引 + 内容
// 指纹（2026-11-16 闲时批）：客户端 hook 载荷异常（截断/陈旧 content）曾致
// 合规计划被误拦且不可自证（七探针矩阵不可复现）——deny 附指纹后，模型可
// 一眼判「内容没到」还是「内容违规」，异常时原样重发即可自愈。
//
// 零 IO 契约：skeleton 由壳侧传入——项目模板可读时为其全文（fromDisk=true），
// 读不到时为 internal/templates 的内置 plan 骨架（fromDisk=false，文案按
// 「未初始化」指路 `zb template init plan`）。2026-11-29 起骨架单源在
// internal/templates/assets/plan.md，本包不再内置第二份。
func PlanDenyReason(filePath, content string, missing []string, skeleton, templatePath string, fromDisk bool) string {
	var b strings.Builder
	b.WriteString("新建计划文件被拒（plan-check）：")
	b.WriteString(filePath)
	b.WriteString(" 缺以下必备项，全部补齐后重写该文件：\n")
	for i, m := range missing {
		b.WriteString(strconv.Itoa(i + 1))
		b.WriteString(". ")
		b.WriteString(m)
		b.WriteString("\n")
	}
	if c := strings.TrimSpace(content); c != "" {
		first := ""
		for _, l := range strings.Split(c, "\n") {
			if t := strings.TrimSpace(l); t != "" {
				first = t
				break
			}
		}
		fr := []rune(first)
		if len(fr) > 40 {
			fr = fr[:40]
		}
		b.WriteString("\n内容指纹：" + strconv.Itoa(len([]rune(c))) + " runes，首行「" + string(fr) +
			"」。若与你本次提交的内容不符，说明 hook 载荷异常（截断/陈旧），原样重发一次即可。")
	}
	switch sk := strings.TrimSpace(skeleton); {
	case sk != "" && fromDisk:
		b.WriteString("\n按项目模板重写，骨架全文如下（节名与层级照抄，内容自填）：\n")
		b.WriteString(sk)
	case sk != "":
		b.WriteString("\n项目模板未初始化：运行 `zb template init plan` 落盘后重写")
		if templatePath != "" {
			b.WriteString("（模板路径：")
			b.WriteString(templatePath)
			b.WriteString("）")
		}
		b.WriteString("；本次按内置骨架（节名与层级照抄，内容自填）：\n")
		b.WriteString(sk)
	default:
		// 正常路径不会走到（壳侧恒传内置骨架）；保留 init 指路兜底。
		b.WriteString("\n项目模板未初始化：运行 `zb template init plan` 落盘后重写")
		if templatePath != "" {
			b.WriteString("（模板路径：")
			b.WriteString(templatePath)
			b.WriteString("）")
		}
		b.WriteString("。\n")
	}
	return truncateRunes(b.String(), reasonMaxRunes)
}
