// plancheck.go：plan-check（R-plan，2026-11-03 全流程节点强化批次 2）——
// 新建计划文件的内容合规纯文本断言。触发面（Write + <root>/task/*.md +
// 文件当前不存在）由 cmd 壳侧判定后调用；Edit 与已存在文件一律放行（壳侧
// 不触发，防误伤既有文件）。零 IO：模板骨架全文由壳侧读盘后以字符串传入
// 渲染（guard 包毫秒级不变量，guard.go:1-4）。
//
// 五项必备（task/_TEMPLATE.md 骨架契约）：
//   1) 「需求点」节存在且 ≥1 个非空列表项；
//   2) 问题重述含「要什么」且含「不要什么」；
//   3) 「预期改动文件」节存在且 ≥1 个非空列表项；
//   4) 「验收标准」节存在且 ≥1 行含反引号或 go test/test.sh/pytest；
//   5) 「领域致命项」节存在且数字编号条目 ≥3。
// 缺项聚合返回，deny 文案附模板骨架或模板路径指引。

package guard

import (
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode"
)

// IsPlanFilePath 报告 filePath 是否项目 task/ 下的 .md 计划文件路径。
// 平台口径：Windows 大小写不敏感并剥离路径分量末尾点/空格（Win32 落盘
// 归一：task/x.md. 实际落盘为 task/x.md）；macOS 大小写不敏感但不剥尾
// 点/空格；Linux 全敏感。
func IsPlanFilePath(filePath, projectRoot string) bool {
	fold := runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	return planFilePathKind(filePath, projectRoot, fold, runtime.GOOS == "windows")
}

// planFilePathKind 是 IsPlanFilePath 的纯函数核心（fold=大小写不敏感，
// trimTrailingDot=剥离路径分量末尾点/空格）。根前缀、task/ 前缀、.md 后缀
// 三处共用同一 fold 口径；分隔符统一为正斜杠并清理 . / .. / 重复斜杠。
func planFilePathKind(filePath, projectRoot string, fold, trimTrailingDot bool) bool {
	if strings.TrimSpace(filePath) == "" || strings.TrimSpace(projectRoot) == "" {
		return false
	}
	fp := cleanPlanPath(normalizePlanPath(filePath))
	root := cleanPlanPath(normalizePlanPath(projectRoot))
	if trimTrailingDot {
		fp = trimPlanPathTrailingDotsSpaces(fp)
		root = trimPlanPathTrailingDotsSpaces(root)
	}
	eq := func(a, b string) bool {
		if fold {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	// 根后必须紧跟 '/'：防「<root>任意字符task/...」前缀伪命中。
	if len(fp) <= len(root) || !eq(fp[:len(root)], root) || fp[len(root)] != '/' {
		return false
	}
	rel := fp[len(root)+1:]
	if len(rel) < len("task/")+len(".md") {
		return false
	}
	if !eq(rel[:len("task/")], "task/") ||
		!eq(rel[len(rel)-len(".md"):], ".md") {
		return false
	}
	// 只认 task/ 直接子文件（12-06 审计 A8：子目录文档——tester 的 BUG 报告、
	// architect 约定的 design/acceptance——被误当计划要求凑骨架）；嵌套一层
	// 即不算计划文件。
	rest := rel[len("task/"):]
	return !strings.Contains(rest, "/")
}

// normalizePlanPath 在判定路径种类前做 Win32 落盘归一：正斜杠折成反斜杠；
// 剥掉扩展长度前缀 \\?\（\\?\UNC\ 还原成 \\）；剥掉最后一个路径分量上的
// NTFS 数据流后缀（::$DATA 大小写不敏感，或任意 :名字），按写这个文件本身
// 处理（示例：task\x.md::$DATA 实际落盘为 task\x.md）。
// UNC 管理共享路径（\\localhost\F$\…）故意不还原：它继续落通用「项目外，
// 需批准」规则（安全侧），不按项目内计划文件比对。
func normalizePlanPath(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	p = stripPlanExtPrefix(p)
	if i := strings.LastIndexByte(p, '\\'); i >= 0 {
		comp := p[i+1:]
		if j := strings.IndexByte(comp, ':'); j > 0 {
			p = p[:i+1] + comp[:j]
		}
	}
	return p
}

// stripPlanExtPrefix 去掉开头的 \\?\ 扩展长度前缀（\\?\UNC\ 还原成 \\）；
// 没有前缀原样返回。调用方须先把分隔符统一成反斜杠。
func stripPlanExtPrefix(p string) string {
	if !strings.HasPrefix(p, `\\?\`) {
		return p
	}
	rest := p[4:]
	if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
		return `\\` + rest[4:]
	}
	return rest
}

// StripPlanPathExtPrefix 只做一件事：路径带 \\?\（或 //?/）扩展长度前缀时
// 去掉它（\\?\UNC\ 还原成 \\），其余原样返回。给调用方归一钩子载荷里的
// cwd 用——cwd 带这个前缀时若直接比对，会被误判成项目外而退回项目根。
// 不带前缀的路径（含全部非 Windows 路径）按原字符串返回，分隔符不动。
// 前缀叠了几层就剥几层（`\\?\\?\F:\x` 一次性归到 `F:\x`），免得下游各自
// 再剥一层、剥与不剥判定不一。
func StripPlanPathExtPrefix(p string) string {
	folded := strings.ReplaceAll(p, "/", `\`)
	if !strings.HasPrefix(folded, `\\?\`) {
		return p
	}
	for strings.HasPrefix(folded, `\\?\`) {
		folded = stripPlanExtPrefix(folded)
	}
	return folded
}

// cleanPlanPath 统一分隔符并清理 . / .. / 重复斜杠（纯字符串，不依赖构建
// 平台的路径语义，便于跨平台单测）。
func cleanPlanPath(p string) string {
	return path.Clean(strings.ReplaceAll(p, `\`, "/"))
}

// trimPlanPathTrailingDotsSpaces 剥离各路径分量末尾点/空格（Win32 落盘
// 归一语义；"." / ".." 已由 cleanPlanPath 解析）。
func trimPlanPathTrailingDotsSpaces(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		parts[i] = strings.TrimRight(part, ". ")
	}
	return strings.Join(parts, "/")
}

// planBlankText 报告 s 是否只含空白或零宽字符（U+200B–U+200D、U+FEFF）。
func planBlankText(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || (r >= 0x200B && r <= 0x200D) || r == 0xFEFF {
			continue
		}
		return false
	}
	return true
}

// stripPlanLeadingCheckbox 去掉行首一个勾选框（半角 [] 或全角 ［］，框内
// 任意内容——x、空格、✓、待定、TODO 都算，不按字节）；不是勾选框形态时
// 原样返回。整行只有一个占位勾选框的条目（如 `- [待定] `）没有正文，不能
// 冒充需求点。
func stripPlanLeadingCheckbox(s string) string {
	var open, close rune
	switch {
	case strings.HasPrefix(s, "["):
		open, close = '[', ']'
	case strings.HasPrefix(s, "［"):
		open, close = '［', '］'
	default:
		return s
	}
	rest := s[len(string(open)):]
	rs := []rune(rest)
	for i, r := range rs {
		if r == close {
			return strings.TrimSpace(string(rs[i+1:]))
		}
	}
	return s
}

// planNonEmptyListItem 报告行是否为「- 」列表项且含正文；开头的勾选框
// （任意内容的 [...] 或全角 ［...］）视为无正文标记，剩余部分只含空白或
// 零宽字符时判空。
func planNonEmptyListItem(t string) bool {
	if !strings.HasPrefix(t, "- ") {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(t, "- "))
	rest = stripPlanLeadingCheckbox(rest)
	return !planBlankText(rest)
}

// planScanLine 是 scanPlanSections 的单行结果：Text 为剥除 HTML 注释后的
// 可见文本；Skip=true 表示该行位于围栏代码块/缩进代码块内，或仅含注释/
// 空白，不参与节标题与清单项判定。
type planScanLine struct {
	Text string
	Skip bool
}

// scanPlanSections 按行扫描内容，维护 CommonMark 精简版代码块状态：
//   - 围栏代码块：≤3 格缩进 + 连续 ≥3 个反引号或波浪号起始（反引号围栏的
//     信息串里不能再有反引号）；同行首字符、长度 ≥ 起始且其后只允许空白的
//     围栏行结束；未闭合则到文末都在围栏内；围栏内的标题与清单项都不算真
//     节/条目；
//   - 缩进代码块：缩进 ≥4 列（Tab 按 4 列制表位折算）的整行按代码块跳过；
//   - HTML 注释块：规则见 planVisibleLine，注释内文本不参与判定。
func scanPlanSections(content string) []planScanLine {
	content = strings.TrimPrefix(content, "\ufeff")
	rawLines := strings.Split(content, "\n")
	out := make([]planScanLine, 0, len(rawLines))
	var fenceChar byte
	fenceLen := 0
	inComment := false
	for _, raw := range rawLines {
		line := strings.TrimSuffix(raw, "\r")
		if fenceChar != 0 {
			if planFenceCloses(line, fenceChar, fenceLen) {
				fenceChar, fenceLen = 0, 0
			}
			out = append(out, planScanLine{Skip: true})
			continue
		}
		if !inComment {
			if cols, _ := planIndent(line); cols >= 4 {
				out = append(out, planScanLine{Skip: true})
				continue
			}
			if ch, n, ok := planFenceOpen(line); ok {
				fenceChar, fenceLen = ch, n
				out = append(out, planScanLine{Skip: true})
				continue
			}
		}
		visible := planVisibleLine(line, &inComment)
		out = append(out, planScanLine{
			Text: visible,
			Skip: strings.TrimSpace(visible) == "",
		})
	}
	return out
}

// planIndent 返回行首缩进的列数与所占字节数。Tab 折算成 4 列制表位
// （CommonMark 口径）：Tab 缩进的代码块里的假节因此不会被当成真节，Tab
// 缩进的续行也不会被误当成标题。
func planIndent(line string) (cols, offset int) {
	for offset < len(line) {
		switch line[offset] {
		case ' ':
			cols++
		case '\t':
			cols += 4 - cols%4
		default:
			return cols, offset
		}
		offset++
	}
	return cols, offset
}

// planFenceOpen 报告行是否为围栏代码块起始行，返回围栏字符与长度。反引号
// 围栏的信息串里不能再有反引号（CommonMark 规定），那种行只是普通段落。
func planFenceOpen(line string) (byte, int, bool) {
	cols, off := planIndent(line)
	if cols > 3 || off >= len(line) {
		return 0, 0, false
	}
	ch := line[off]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	j := off
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-off < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(line[j:], '`') {
		return 0, 0, false
	}
	return ch, j - off, true
}

// planFenceCloses 报告行是否闭合当前围栏：同种字符、连续长度 ≥ 起始长度、
// 其后只允许空白。
func planFenceCloses(line string, ch byte, n int) bool {
	cols, off := planIndent(line)
	if cols > 3 || off >= len(line) {
		return false
	}
	j := off
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-off < n {
		return false
	}
	return strings.TrimSpace(line[j:]) == ""
}

// planVisibleLine 返回该行注释之外的可见文本，并维护跨行注释状态：
//   - 接在上一行之后的跨行注释：本行到 --> 为止（连同其后同一行的残余）
//     都属于注释块，整行不可见；
//   - 行首（≤3 格缩进）以 <!-- 开始：按 CommonMark 是 HTML 块，整行不可见；
//     本行没有 --> 则注释延续到后面各行；
//   - 注释起在行中：同一行内成对的行内代码与反斜杠转义里的 <!-- 不算注释
//     开始；注释到本行的 --> 为止，其后文本可见，本行没有 --> 则延续。
func planVisibleLine(line string, inComment *bool) string {
	if *inComment {
		if strings.Contains(line, "-->") {
			*inComment = false
		}
		return ""
	}
	cols, off := planIndent(line)
	if cols <= 3 && strings.HasPrefix(line[off:], "<!--") {
		if !strings.Contains(line[off+4:], "-->") {
			*inComment = true
		}
		return ""
	}
	var b strings.Builder
	rest := line
	for rest != "" {
		idx := planCommentStart(rest)
		if idx < 0 {
			b.WriteString(rest)
			break
		}
		b.WriteString(rest[:idx])
		rest = rest[idx+4:]
		end := strings.Index(rest, "-->")
		if end < 0 {
			*inComment = true
			break
		}
		rest = rest[end+3:]
	}
	return b.String()
}

// planCommentStart 返回 rest 里真正的 <!-- 下标：跳过反斜杠转义与同一行内
// 成对的行内代码；没有返回 -1。
func planCommentStart(rest string) int {
	for i := 0; i < len(rest); {
		switch rest[i] {
		case '\\':
			i += 2
		case '`':
			n := 1
			for i+n < len(rest) && rest[i+n] == '`' {
				n++
			}
			if close := planCodeSpanClose(rest[i+n:], n); close >= 0 {
				i += n + close + n
				continue
			}
			i += n
		case '<':
			if strings.HasPrefix(rest[i:], "<!--") {
				return i
			}
			i++
		default:
			i++
		}
	}
	return -1
}

// planCodeSpanClose 返回 s 里第一段恰好 n 个反引号的起始下标（行内代码的
// 闭合位置）；没有返回 -1。
func planCodeSpanClose(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '`' {
			j++
		}
		if j-i == n {
			return i
		}
		i = j
	}
	return -1
}

// planHeadingLevel 返回行首 # 连续个数（非标题行返回 0）。
func planHeadingLevel(t string) int {
	level := 0
	for level < len(t) && t[level] == '#' {
		level++
	}
	return level
}

// planNumItemRe 领域致命项的数字编号行形态（「1. 」「2、」）；序号后须有
// 非空白正文——模板原样「1. 」占位不计入（防逐字照抄骨架骗过门禁）。
var planNumItemRe = regexp.MustCompile(`^\d+[.、]\s*\S`)

// planCheckSection 是 R-plan 跟踪的节类型（单一归属：标题里最靠前的节名）。
type planCheckSection int

const (
	planCheckNone planCheckSection = iota
	planCheckReq
	planCheckFiles
	planCheckAccept
	planCheckFatal
	planCheckSanwen
)

// classifyPlanCheckSection 按标题里最靠前的节名定类型；一个标题同时含多个
// 节名时只归最早出现的那个（如「需求点（验收标准的唯一来源）」只算需求点）。
func classifyPlanCheckSection(title string) planCheckSection {
	kind := planCheckNone
	pos := -1
	consider := func(name string, k planCheckSection) {
		p := strings.Index(title, name)
		if p >= 0 && (pos < 0 || p < pos) {
			pos = p
			kind = k
		}
	}
	consider("需求点", planCheckReq)
	consider("预期改动文件", planCheckFiles)
	consider("验收标准", planCheckAccept)
	consider("领域致命项", planCheckFatal)
	consider("三问", planCheckSanwen)
	consider("盲区", planCheckSanwen)
	return kind
}

// CheckPlanFile 校验新建计划文件内容，返回缺失项清单（空=合规）。逐行
// 状态机：scanPlanSections 屏蔽围栏/缩进代码块与 HTML 注释（其中的节标题、
// 清单项与正文不参与判定）；
// 节名按标题行子串匹配（模型自拟计划常带「（≥3 条…）」类后缀）。
// 标题级别规则：一级标题（单个 #）是文档标题，跳过且不改节状态；
// 与 internal/taskfile 解析器一致，只有二级、三级标题参与节识别；四级及
// 更深标题按「不含节名的标题」处理——活跃节内不含节名的更深子标题继承
// 当前节（「验收标准/领域致命项」下用子标题分批是合规写法），级别不高于
// 当前节或标题出现在节外则关闭当前节，防止 `#### 需求点` 冒充必备节。
func CheckPlanFile(filePath, content string) []string {
	_ = filePath // 内容校验与路径无关；参数位保留对齐契约（触发判定在壳侧）
	lines := scanPlanSections(content)
	// 「要什么/不要什么」双口径（2026-11-03 P2 收紧）：raw=全文扫（文档无
	// 三问节时沿用，防合法计划被拦）；Sec=仅「三问/盲区」节内命中（节存在
	// 时只认节内，文档前部游离字样不算）。循环后按 sawSanwen 选口径。
	hasWantRaw, hasNotWantRaw := false, false
	hasWantSec, hasNotWantSec := false, false
	inReq, inFiles, inAccept, inFatal, inSanwen := false, false, false, false, false
	sawReq, sawFiles, sawAccept, sawFatal, sawSanwen := false, false, false, false, false
	reqNonEmpty, filesNonEmpty, acceptHasCmd := false, false, false
	fatalCount := 0
	activeLevel := 0
	for _, pl := range lines {
		if pl.Skip {
			continue
		}
		t := strings.TrimSpace(pl.Text)
		if strings.HasPrefix(t, "#") { // 节标题行
			level := planHeadingLevel(t)
			if level == 1 {
				continue // 文档标题：不参与节识别，也不改任何节状态
			}
			kind := planCheckNone
			if level == 2 || level == 3 {
				kind = classifyPlanCheckSection(t)
			}
			active := inReq || inFiles || inAccept || inFatal || inSanwen
			if active && level > activeLevel && kind == planCheckNone {
				continue // 活跃节的更深子标题：继承当前节，正文继续计入
			}
			inReq = kind == planCheckReq
			inFiles = kind == planCheckFiles
			inAccept = kind == planCheckAccept
			inFatal = kind == planCheckFatal
			inSanwen = kind == planCheckSanwen
			activeLevel = level
			sawReq = sawReq || inReq
			sawFiles = sawFiles || inFiles
			sawAccept = sawAccept || inAccept
			sawFatal = sawFatal || inFatal
			sawSanwen = sawSanwen || inSanwen
			continue
		}
		if t == "" {
			continue
		}
		if strings.Contains(pl.Text, "要什么") {
			hasWantRaw = true
			hasWantSec = hasWantSec || inSanwen
		}
		if strings.Contains(pl.Text, "不要什么") {
			hasNotWantRaw = true
			hasNotWantSec = hasNotWantSec || inSanwen
		}
		if inReq && planNonEmptyListItem(t) {
			reqNonEmpty = true
		}
		if inFiles && planNonEmptyListItem(t) {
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
	if !sawReq {
		missing = append(missing, "缺「需求点」节")
	} else if !reqNonEmpty {
		missing = append(missing, "「需求点」节无非空清单项（至少一条 - [ ] R1 …）")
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

// PlanTemplateState 项目盘上 task/_TEMPLATE.md 的状态（决定 deny 文案的
// 骨架来源与指引）。
type PlanTemplateState int

const (
	// PlanTemplateUninitialized 盘上模板不存在/不可读：文案保持「未初始化」
	// 指引并使用内置骨架。
	PlanTemplateUninitialized PlanTemplateState = iota
	// PlanTemplateDisk 盘上模板为当前版：照抄盘上骨架。
	PlanTemplateDisk
	// PlanTemplateLegacy 盘上模板为旧版（缺「需求点」或「功能验收」标题）：
	// 改用内置骨架并提示 --force 更新，避免模型照抄旧骨架反复被拒。
	PlanTemplateLegacy
)

// IsLegacyPlanTemplate 报告项目模板骨架是否为旧版：缺真正的「需求点」节或
// 缺「功能验收」节（二三级标题、且不在代码块/HTML 注释内；正文提及与
// 四级标题不算）。
func IsLegacyPlanTemplate(skeleton string) bool {
	hasReq, hasFunc := false, false
	for _, pl := range scanPlanSections(skeleton) {
		if pl.Skip {
			continue
		}
		t := strings.TrimSpace(pl.Text)
		level := planHeadingLevel(t)
		if level != 2 && level != 3 {
			continue
		}
		if strings.Contains(t, "需求点") {
			hasReq = true
		}
		if strings.Contains(t, "功能验收") {
			hasFunc = true
		}
	}
	return !hasReq || !hasFunc
}

// PlanDenyReason 渲染 plan-check deny 文案：缺失项全列 + 骨架指引 + 内容
// 指纹（2026-11-16 闲时批）：客户端 hook 载荷异常（截断/陈旧 content）曾致
// 合规计划被误拦且不可自证（七探针矩阵不可复现）——deny 附指纹后，模型可
// 一眼判「内容没到」还是「内容违规」，异常时原样重发即可自愈。
//
// 零 IO 契约：skeleton 由壳侧传入——盘上模板可用（PlanTemplateDisk）时为
// 其全文；未初始化（PlanTemplateUninitialized）时为 internal/templates 的
// 内置 plan 骨架（文案按「未初始化」指路 `zb template init plan`）；旧版
// 模板（PlanTemplateLegacy）时壳侧已换成内置骨架，文案提示 --force 更新。
func PlanDenyReason(filePath, content string, missing []string, skeleton, templatePath string, tplState PlanTemplateState) string {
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
	sk := strings.TrimSpace(skeleton)
	switch {
	case sk != "" && tplState == PlanTemplateDisk:
		b.WriteString("\n按项目模板重写，骨架全文如下（节名与层级照抄，内容自填）：\n")
		b.WriteString(sk)
	case sk != "" && tplState == PlanTemplateLegacy:
		b.WriteString("\n项目模板是旧版：运行 `zb template init plan --force` 更新")
		if templatePath != "" {
			b.WriteString("（模板路径：")
			b.WriteString(templatePath)
			b.WriteString("）")
		}
		b.WriteString("；本次按内置骨架（节名与层级照抄，内容自填）：\n")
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
