// plan-check 纯函数表驱动测试（批次 2）：四缺项各自 deny + 齐全放行 +
// 路径判定（两种分隔符/非 task/非 md/根前缀不匹配）。

package guard

import (
	"strings"
	"testing"
)

const planOKContent = `# 测试计划

- 要什么：实现拦截器（验收线：测试全绿）
- 不要什么：不动既有规则面

## 需求点

- [ ] R1 实现拦截器

## 预期改动文件

- internal/guard/dispatch.go

## 领域致命项

1. 零 IO 不变量
2. 不破坏既有规则
3. deny 聚合单次全报

## 验收标准

1. ` + "`go test ./internal/guard/`" + ` → 全绿
`

func TestCheckPlanFile(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		wantMissN int
		contains  string // 首条缺失项须含的子串（空=不验）
	}{
		{name: "齐全放行", content: planOKContent},
		{
			name:      "缺不要什么",
			content:   "- 要什么：x\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "不要什么",
		},
		{
			name:      "缺预期改动文件节",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "预期改动文件",
		},
		{
			name:      "预期改动文件节空清单",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- \n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "非空清单项",
		},
		{
			name:      "缺验收标准节",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c",
			wantMissN: 1,
			contains:  "验收标准",
		},
		{
			name:      "验收标准无命令形态",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n1. 测试通过即可",
			wantMissN: 1,
			contains:  "可执行命令",
		},
		{
			name:      "缺领域致命项节",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "领域致命项",
		},
		{
			name:      "致命项仅 2 条",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "不足 3 条",
		},
		{
			name:      "代码块内容不扰动节状态",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n```\n# 这是代码块不是标题\n```\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- pytest 全绿",
			wantMissN: 0,
		},
		{
			name:      "三问节内齐备放行",
			content:   "# 计划\n\n## 三问\n\n- 要什么：x\n- 不要什么：y\n\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "三问节存在但节内缺要什么（节前游离字样不算）",
			content:   "# 计划\n\n前部游离字样 要什么 在节外不算\n\n## 三问\n\n（待填）\n\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 2,
			contains:  "要什么",
		},
		{
			name:      "盲区节只缺不要什么",
			content:   "# 计划\n\n## 盲区\n\n- 要什么：x\n\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "不要什么",
		},
		{
			name:      "代码块内三问标题不启用节口径（维持全文扫）",
			content:   "# 计划\n\n- 要什么：x\n- 不要什么：y\n```\n## 三问\n```\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "缺需求点节",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "缺「需求点」节",
		},
		{
			name:      "需求点节空清单",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- \n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "需求点",
		},
		{
			name:      "BOM 后紧跟需求点节可识别",
			content:   "\ufeff## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿\n- 要什么：x\n- 不要什么：y",
			wantMissN: 0,
		},
		{
			name:      "需求点节仅空勾选框视为空",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] \n- [x]  \n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "非空清单项",
		},
		{
			name:      "预期改动文件节仅空勾选框视为空",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [x] R1 x\n## 预期改动文件\n- [ ]\n- [x]   \n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "非空清单项",
		},
		{
			name:      "带正文勾选框仍算非空",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [x] R1 x\n## 预期改动文件\n- [x] a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "一级标题含节名不扰动后续节识别",
			content:   "# 验收标准试行（2026-12-16）\n\n- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "需求点标题含验收标准只算需求点（后另有真正验收标准节）",
			content:   "# 计划\n\n- 要什么：x\n- 不要什么：y\n## 需求点（验收标准的唯一来源）\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "需求点标题含验收标准不算验收标准节",
			content:   "# 计划\n\n- 要什么：x\n- 不要什么：y\n## 需求点（验收标准的唯一来源）\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c",
			wantMissN: 1,
			contains:  "验收标准",
		},
		{
			name:      "四级标题冒充需求点节仍报缺节",
			content:   "- 要什么：x\n- 不要什么：y\n#### 需求点（验收条目的唯一来源）\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "缺「需求点」节",
		},
		{
			name:      "验收节内四级未知标题继承当前节",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [ ] R1 x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n### 功能验收（做成之后能看到什么）\n#### 需求点说明\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "需求点节仅波浪号勾选框视为空",
			content:   "- 要什么：x\n- 不要什么：y\n## 需求点\n- [~] \n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "非空清单项",
		},
		{
			name:      "空内容缺全部必备节",
			content:   "",
			wantMissN: 6,
			contains:  "缺「要什么」",
		},
		{
			name:      "纯空白缺全部必备节",
			content:   "  \n\t\n",
			wantMissN: 6,
			contains:  "缺「要什么」",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CheckPlanFile("F:/p/task/x.md", c.content)
			if len(got) != c.wantMissN {
				t.Fatalf("缺失项数不符：want %d got %d（%v）", c.wantMissN, len(got), got)
			}
			if c.contains != "" && len(got) > 0 && !strings.Contains(got[0], c.contains) {
				t.Fatalf("首缺失项不含 %q：%q", c.contains, got[0])
			}
		})
	}
	// 路径大小写变体：task/x.md、task/x.MD、Task/x.md 视为同一计划文件，
	// 不合格内容都判缺节；非 .md、子目录与非 task 目录不校验。
	badPlan := "- 要什么：x\n- 不要什么：y\n"
	pathCases := []struct {
		name string
		path string
		on   bool
	}{
		{"小写路径", "F:/p/task/x.md", true},
		{"后缀大写", "F:/p/task/x.MD", true},
		{"目录首字母大写", "F:/p/Task/x.md", true},
		{"非 md 后缀", "F:/p/task/x.txt", false},
		{"task 子目录", "F:/p/task/sub/x.md", false},
		{"非 task 目录", "F:/p/docs/x.md", false},
	}
	for _, pc := range pathCases {
		t.Run("路径/"+pc.name, func(t *testing.T) {
			if got := IsPlanFilePath(pc.path, "F:/p"); got != pc.on {
				t.Fatalf("IsPlanFilePath(%q)=%v want %v", pc.path, got, pc.on)
			}
			if !pc.on {
				return
			}
			miss := CheckPlanFile(pc.path, badPlan)
			if len(miss) == 0 || !strings.Contains(miss[0], "缺「需求点」节") {
				t.Fatalf("%s 不合格计划应判缺节：%v", pc.path, miss)
			}
		})
	}
	// deny 文案：项目模板（PlanTemplateDisk）、未初始化兜底
	// （PlanTemplateUninitialized，2026-11-29 骨架由壳侧从 internal/templates
	// 传入）、旧版模板（PlanTemplateLegacy，改用内置骨架并提示 --force）。
	tplPath := "F:/p/task/_TEMPLATE.md"
	r1 := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a", "缺 b"}, "# 模板骨架\n", tplPath, PlanTemplateDisk)
	if len([]rune(r1)) > reasonMaxRunes {
		t.Fatal("deny 文案超限")
	}
	if !strings.Contains(r1, "按项目模板重写") || strings.Contains(r1, "zb template init plan") {
		t.Fatalf("项目模板分支文案不符：%q", r1)
	}
	r2 := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a"}, "", tplPath, PlanTemplateUninitialized)
	if len([]rune(r2)) > reasonMaxRunes {
		t.Fatal("deny 文案超限")
	}
	if !strings.Contains(r2, "zb template init plan") || !strings.Contains(r2, tplPath) {
		t.Fatalf("缺模板分支应指路 zb template init plan 并保留模板路径：%q", r2)
	}
	builtin := "## 问题重述\n- 要什么：x"
	r3 := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a"}, builtin, tplPath, PlanTemplateUninitialized)
	if !strings.Contains(r3, "内置骨架") || !strings.Contains(r3, builtin) || !strings.Contains(r3, "zb template init plan") {
		t.Fatalf("内置骨架分支文案不符：%q", r3)
	}
	// 内容指纹：非空 content 必附「N runes，首行」；载荷异常时可自诊断。
	if !strings.Contains(r1, "内容指纹：7 runes") || !strings.Contains(r1, "首行「# 计划」") {
		t.Fatalf("deny 文案应附内容指纹：%q", r1)
	}
	rEmpty := PlanDenyReason("F:/p/task/x.md", "", []string{"缺 a"}, "# 模板骨架\n", tplPath, PlanTemplateDisk)
	if strings.Contains(rEmpty, "内容指纹") {
		t.Fatalf("空 content 不应附指纹：%q", rEmpty)
	}
	// 旧版项目模板：文案改用内置骨架，并提示 --force 更新。
	legacyBuiltin := "## 需求点\n- [ ] R1 x\n\n### 功能验收\n- `go test`"
	rLegacy := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a"}, legacyBuiltin, tplPath, PlanTemplateLegacy)
	if len([]rune(rLegacy)) > reasonMaxRunes {
		t.Fatal("旧版模板 deny 文案超限")
	}
	for _, sub := range []string{"项目模板是旧版", "zb template init plan --force", legacyBuiltin, "内置骨架"} {
		if !strings.Contains(rLegacy, sub) {
			t.Fatalf("旧版模板分支缺 %q：%q", sub, rLegacy)
		}
	}
	if strings.Contains(rLegacy, "按项目模板重写") {
		t.Fatalf("旧版模板不应照抄盘上模板：%q", rLegacy)
	}
	// 旧版模板判定：只认标题行，正文提及不算。
	if IsLegacyPlanTemplate(legacyBuiltin) {
		t.Fatal("含需求点与功能验收标题的模板不应判旧版")
	}
	legacyNoReq := "# 旧模板\n## 问题重述\n- 要什么：x\n## 验收标准\n### 功能验收\n1. x\n"
	if !IsLegacyPlanTemplate(legacyNoReq) {
		t.Fatal("缺需求点标题应判旧版")
	}
	legacyNoFunc := "## 需求点\n- [ ] x\n## 验收标准\n- `go test`\n"
	if !IsLegacyPlanTemplate(legacyNoFunc) {
		t.Fatal("缺功能验收标题应判旧版")
	}
	legacyBodyOnly := "## 问题重述\n正文提到需求点与功能验收\n## 验收标准\n"
	if !IsLegacyPlanTemplate(legacyBodyOnly) {
		t.Fatal("仅正文提及节名不算标题")
	}
}

func TestIsPlanFilePath(t *testing.T) {
	cases := []struct {
		fp, root string
		want     bool
	}{
		{"F:/code/proj/task/2026-11-03-x.md", "F:/code/proj", true},
		{`F:\code\proj\task\2026-11-03-x.md`, `F:\code\proj`, true},
		{"F:/code/proj/task/sub.md", "F:/code/proj", true},                // task/ 直接子文件
		{"F:/code/proj/task/ledger/BUG-001.md", "F:/code/proj", false},    // 子目录文档不算计划（12-06 A8）
		{"F:/code/proj/task/design/acceptance.md", "F:/code/proj", false}, // architect 三件套落子目录不拦
		{"F:/code/proj/task/x.MD", "F:/code/proj", true},                  // 后缀大小写不敏感（Windows 同一文件）
		{"F:/code/proj/Task/x.md", "F:/code/proj", true},                  // task 目录大小写不敏感
		{"F:/code/proj/task/x.txt", "F:/code/proj", false},                // 非 .md
		{"F:/code/proj/internal/guard/x.md", "F:/code/proj", false},       // 非 task/
		{"F:/code/proj/taskx.md", "F:/code/proj", false},                  // task/ 需目录边界
		{"F:/other/task/x.md", "F:/code/proj", false},                     // 根前缀不匹配
		{"task/x.md", "", false},                                          // 空根 fail-open
		{"F:/code/proj/task/_TEMPLATE.md", "F:/code/proj", true},          // 模板路径形态上属 task/*.md（壳侧已存在文件放行兜底）
	}
	for _, c := range cases {
		if got := IsPlanFilePath(c.fp, c.root); got != c.want {
			t.Fatalf("IsPlanFilePath(%q,%q)=%v want %v", c.fp, c.root, got, c.want)
		}
	}
}

func TestPlanFilePathKind(t *testing.T) {
	cases := []struct {
		name       string
		fp, root   string
		fold, trim bool
		want       bool
	}{
		// fold=false trim=false（Linux 口径：全敏感、不剥尾点/空格）
		{"linux exact", "F:/p/task/x.md", "F:/p", false, false, true},
		{"linux root case", "f:/p/task/x.md", "F:/p", false, false, false},
		{"linux task case", "F:/p/Task/x.md", "F:/p", false, false, false},
		{"linux md case", "F:/p/task/x.MD", "F:/p", false, false, false},
		{"linux trailing dot", "F:/p/task/x.md.", "F:/p", false, false, false},
		{"linux trailing space", "F:/p/task/x.md ", "F:/p", false, false, false},
		// fold=true trim=false（macOS 口径：大小写不敏感、不剥尾点/空格）
		{"mac root fold", "f:/P/task/x.md", "F:/p", true, false, true},
		{"mac task fold", "F:/p/Task/x.md", "F:/p", true, false, true},
		{"mac md fold", "F:/p/task/x.MD", "F:/p", true, false, true},
		{"mac trailing dot", "F:/p/task/x.md.", "F:/p", true, false, false},
		{"mac trailing space", "F:/p/task/x.md ", "F:/p", true, false, false},
		// fold=true trim=true（Windows 口径）
		{"win trailing dot", "F:/p/task/x.md.", "F:/p", true, true, true},
		{"win trailing space", "F:/p/task/x.md ", "F:/p", true, true, true},
		{"win trailing dot space", "F:/p/task/x.md. ", "F:/p", true, true, true},
		{"win uppercase all", "F:/P/TASK/X.MD", "F:/p", true, true, true},
		{"win backslash", `F:\p\task\x.md`, `F:\p`, true, true, true},
		{"win dot components", "F:/p/./task/../task/x.md", "F:/p", true, true, true},
		{"win subdir", "F:/p/task/sub/x.md", "F:/p", true, true, false},
		{"win non-md trailing dot", "F:/p/task/x.txt.", "F:/p", true, true, false},
		// fold=false trim=true（参数组合补齐）
		{"trim only trailing dot", "F:/p/task/x.md.", "F:/p", false, true, true},
		{"trim only md case", "F:/p/task/x.MD.", "F:/p", false, true, false},
		{"trim only root case", "f:/p/task/x.md.", "F:/p", false, true, false},
		// 边界：根前缀须目录边界、task/ 须目录边界、只认直接子文件
		{"empty root", "F:/p/task/x.md", "", true, true, false},
		{"root prefix needs slash", "F:/pX/task/x.md", "F:/p", true, true, false},
		{"no task boundary", "F:/p/taskx/x.md", "F:/p", true, true, false},
		{"non task dir", "F:/p/docs/x.md", "F:/p", true, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := planFilePathKind(c.fp, c.root, c.fold, c.trim); got != c.want {
				t.Fatalf("planFilePathKind(%q,%q,fold=%v,trim=%v)=%v want %v",
					c.fp, c.root, c.fold, c.trim, got, c.want)
			}
		})
	}
}

func TestPlanNonEmptyListItem(t *testing.T) {
	nonEmpty := []string{
		"- [ ] R1 做一件事",
		"- [x] R1 做一件事",
		"- [X] R1 做一件事",
		"- [~] R1 做一件事",
		"- [-] R1 做一件事",
		"- [ab] 文本",
		"- 普通条目",
	}
	for _, t2 := range nonEmpty {
		if !planNonEmptyListItem(t2) {
			t.Fatalf("planNonEmptyListItem(%q) 应为非空", t2)
		}
	}
	empty := []string{
		"- [ ] ",
		"- [ ]",
		"- [x] ",
		"- [X] ",
		"- [~] ",
		"- [-] ",
		"- [  ] ",
		"- ",
		"-",
		"1. [~] 文本",
		// 勾选框按字符不按字节，且框内任意内容都算勾选标记：多字节标记、
		// 三个字符、以及「待定」「TODO」这类占位词都不能冒充正文。
		"- [\u2713] ",
		"- [\uff58] ",
		"- [\u00d7\u00d7] ",
		"- [\u00b1] ",
		"- [] ",
		"- \uff3b \uff3d ",
		"- [ ]\u200b",
		"- [x] \u200b\ufeff",
		"- [ ]\u200c",
		"- [\u2713]\t ",
		"- [xxx] ",
		"- [   ] ",
		"- [\u5f85\u5b9a] ",
		"- [TODO]",
		"- \uff3b\u5f85\u5b9a\uff3d ",
	}
	for _, t2 := range empty {
		if planNonEmptyListItem(t2) {
			t.Fatalf("planNonEmptyListItem(%q) 应视为空", t2)
		}
	}
	nonEmptyMore := []string{
		"- [x] R1 做成甲",
		"- [\u6587\u6863](README.md) \u8bf4\u660e",
		"- [\u2713] \u6b63\u6587",
		"- \uff3b\u3000\uff3d x",
		"- [ ] [ ] ",
		"- [\u5f85\u5b9a] \u4e4b\u540e\u518d\u5199",
	}
	for _, t2 := range nonEmptyMore {
		if !planNonEmptyListItem(t2) {
			t.Fatalf("planNonEmptyListItem(%q) 应视为有正文", t2)
		}
	}
}

func TestScanPlanSections(t *testing.T) {
	bt := "```"
	cases := []struct {
		name     string
		content  string
		wantSkip []bool
		wantText map[int]string
	}{
		{
			name: "四反引号围栏嵌套三反引号",
			content: strings.Join([]string{
				"````", bt, "## 需求点", "- [ ] R1 x", bt, "````", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{true, true, true, true, true, true, false, true},
			wantText: map[int]string{6: "## 需求点"},
		},
		{
			name: "波浪号围栏内伪节被跳过",
			content: strings.Join([]string{
				"~~~", "## 需求点", "- [ ] R1 x", "~~~", "## 功能验收", "",
			}, "\n"),
			wantSkip: []bool{true, true, true, true, false, true},
			wantText: map[int]string{4: "## 功能验收"},
		},
		{
			name: "围栏未闭合直至文末",
			content: strings.Join([]string{
				"~~~", "## 需求点", "- [ ] R1 x", "",
			}, "\n"),
			wantSkip: []bool{true, true, true, true},
		},
		{
			name: "关闭围栏后缀非空白不闭合且短围栏不闭合",
			content: strings.Join([]string{
				"````", bt, "## 需求点", bt + " trailing", "`````", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{true, true, true, true, true, false, true},
			wantText: map[int]string{5: "## 需求点"},
		},
		{
			name: "缩进代码块前导四空格或 Tab 跳过",
			content: strings.Join([]string{
				"    ## 需求点", "- [ ] R1 x", "\t## 需求点", " \t## 需求点", "   \t## 需求点", "   ## 合法标题", "",
			}, "\n"),
			wantSkip: []bool{true, false, true, true, true, false, true},
			wantText: map[int]string{5: "   ## 合法标题"},
		},
		{
			name: "HTML 注释跨行与行内注释剥离",
			content: strings.Join([]string{
				"<!--", "## 需求点", "- [ ] R1 x", "-->", "## 功能验收 <!-- inline -->", "",
			}, "\n"),
			wantSkip: []bool{true, true, true, true, false, true},
			wantText: map[int]string{4: "## 功能验收 "},
		},
		{
			name: "信息串含反引号不是围栏",
			content: strings.Join([]string{
				"```go`bar", "文字", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{false, false, false, true},
			wantText: map[int]string{0: "```go`bar", 2: "## 需求点"},
		},
		{
			name: "四反引号信息串含反引号不是围栏",
			content: strings.Join([]string{
				"````go`bar", "文字", "## 需求点", "````", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{false, false, false, true, true, true},
			wantText: map[int]string{2: "## 需求点"},
		},
		{
			name: "行内代码与转义里的注释起始符不是注释",
			content: strings.Join([]string{
				"- 注释写法：`<!--` 单独出现不是注释。", "- 转义写法：\\<!-- 不是注释开始。", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{false, false, false, true},
			wantText: map[int]string{1: "- 转义写法：\\<!-- 不是注释开始。", 2: "## 需求点"},
		},
		{
			name: "行首注释同行标题整行不可见",
			content: strings.Join([]string{
				"<!-- x --> ## 需求点", "  <!-- y --> ## 需求点", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{true, true, false, true},
			wantText: map[int]string{2: "## 需求点"},
		},
		{
			name: "跨行注释收尾行残余不可见",
			content: strings.Join([]string{
				"<!--", "## 需求点", "--> ## 需求点", "## 功能验收", "",
			}, "\n"),
			wantSkip: []bool{true, true, true, false, true},
			wantText: map[int]string{3: "## 功能验收"},
		},
		{
			name: "行中未闭合注释延续到文末",
			content: strings.Join([]string{
				"正文 <!-- 未闭合", "## 需求点", "",
			}, "\n"),
			wantSkip: []bool{false, true, true},
			wantText: map[int]string{0: "正文 "},
		},
		{
			name:     "BOM 与 CRLF 行尾",
			content:  "\ufeff## 需求点\r\n正文\r\n",
			wantSkip: []bool{false, false, true},
			wantText: map[int]string{0: "## 需求点", 1: "正文"},
		},
		{
			name:     "紧贴信息的围栏起始非标题",
			content:  strings.Join([]string{bt + "#### 需求点", "- [ ] R1 x", bt, ""}, "\n"),
			wantSkip: []bool{true, true, true, true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := scanPlanSections(c.content)
			if len(got) != len(c.wantSkip) {
				t.Fatalf("行数不符 want %d got %d", len(c.wantSkip), len(got))
			}
			for i, want := range c.wantSkip {
				if got[i].Skip != want {
					t.Fatalf("第 %d 行 Skip=%v want %v（Text=%q）", i, got[i].Skip, want, got[i].Text)
				}
			}
			for i, want := range c.wantText {
				if got[i].Text != want {
					t.Fatalf("第 %d 行 Text=%q want %q", i, got[i].Text, want)
				}
			}
		})
	}
}

func TestStripPlanPathExtPrefix(t *testing.T) {
	cases := map[string]string{
		`\\?\F:\code\p`:     `F:\code\p`,
		`//?/F:/code/p`:     `F:\code\p`,
		`\\?\UNC\nas\share`: `\\nas\share`,
		`\\?\unc\nas\share`: `\\nas\share`,
		`\\?\\\?\F:\code\p`: `F:\code\p`, // 前缀叠两层（\\?\ 接 \\?\F:\…）：一次剥净
		`\\?\`:              ``,
		`F:\code\p`:         `F:\code\p`,     // 不带前缀：原样
		`/home/u/p`:         `/home/u/p`,     // 非 Windows 路径：原样
		`\\nas\share\x`:     `\\nas\share\x`, // 普通 UNC：原样
		`F:/code/p`:         `F:/code/p`,     // 正斜杠但无前缀：原样（分隔符不动）
	}
	for in, want := range cases {
		if got := StripPlanPathExtPrefix(in); got != want {
			t.Errorf("StripPlanPathExtPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckPlanFileFenceAndCommentAttacks(t *testing.T) {
	reqFake := func(req string) string {
		return "# 计划\n\n" + req +
			"\n## 问题重述\n\n- 要什么：x\n- 不要什么：y\n\n" +
			"## 预期改动文件\n\n- a.go\n\n" +
			"## 领域致命项\n\n1. a\n2. b\n3. c\n\n" +
			"## 验收标准\n\n- `go test` 绿\n"
	}
	cases := []struct {
		name     string
		content  string
		wantMiss int
		contains string
	}{
		{"四反引号围栏内伪需求点", reqFake("````\n```\n## 需求点\n- [ ] R1 做\n```\n````\n"), 1, "缺「需求点」节"},
		{"波浪号围栏内伪需求点", reqFake("~~~\n## 需求点\n- [ ] R1 做\n~~~\n"), 1, "缺「需求点」节"},
		{"缩进代码块内伪需求点", reqFake("    ## 需求点\n    - [ ] R1 做\n"), 1, "缺「需求点」节"},
		{"HTML 注释内伪需求点", reqFake("<!--\n## 需求点\n- [ ] R1 做\n-->\n"), 1, "缺「需求点」节"},
		{"围栏外合法需求点仍识别", reqFake("```\n## 假需求点\n- [ ] 假\n```\n## 需求点\n- [ ] R1 做\n"), 0, ""},
		{"未闭合围栏到文末伪需求点并吞后续节", reqFake("```\n## 需求点\n- [ ] R1 做\n"), 6, "缺「要什么」"},
		{"需求点节内围栏清单不算条目", reqFake("## 需求点\n```\n- [ ] R1 做\n```\n"), 1, "无非空清单项"},
		{"需求点节内注释清单不算条目", reqFake("## 需求点\n<!--\n- [ ] R1 做\n-->\n"), 1, "无非空清单项"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := CheckPlanFile("F:/p/task/x.md", c.content)
			if len(got) != c.wantMiss {
				t.Fatalf("缺失项数 want %d got %d（%v）", c.wantMiss, len(got), got)
			}
			if c.contains != "" && !strings.Contains(got[0], c.contains) {
				t.Fatalf("首缺失项应含 %q，得 %q", c.contains, got[0])
			}
		})
	}
}

func TestIsLegacyPlanTemplateFenceAndHeadingLevels(t *testing.T) {
	bt := "```"
	cases := []struct {
		name string
		tpl  string
		want bool
	}{
		{"四反引号围栏包裹节名判旧版", "# 旧模板\n````\n" + bt + "\n## 需求点\n### 功能验收\n" + bt + "\n````\n", true},
		{"波浪号围栏包裹节名判旧版", "# 旧模板\n~~~\n## 需求点\n### 功能验收\n~~~\n", true},
		{"需求点仅四级标题判旧版", "# 旧模板\n#### 需求点\n- [ ] x\n### 功能验收\n1. `true`\n", true},
		{"功能验收仅四级标题判旧版", "# 旧模板\n## 需求点\n- [ ] x\n#### 功能验收\n1. `true`\n", true},
		{"二三级真节当前版", "## 需求点\n- [ ] x\n### 功能验收\n1. `true`\n", false},
		{"三级需求点二级功能验收当前版", "### 需求点\n- [ ] x\n## 功能验收\n1. `true`\n", false},
		{"围栏未闭合隐藏节名判旧版", "# 旧模板\n" + bt + "\n## 需求点\n### 功能验收\n", true},
		{"注释内节名判旧版", "<!--\n## 需求点\n### 功能验收\n-->\n## 问题重述\n", true},
		{"一级标题节名不算", "# 需求点\n# 功能验收\n", true},
		{"正文与行内代码提及不算", "## 问题重述\n说明见 `## 需求点` 与 `### 功能验收`\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsLegacyPlanTemplate(c.tpl); got != c.want {
				t.Fatalf("IsLegacyPlanTemplate=%v want %v（tpl=%q）", got, c.want, c.tpl)
			}
		})
	}
}

func TestPlanPathWindowsNormalization(t *testing.T) {
	norm := []struct{ name, in, want string }{
		{"扩展前缀反斜杠", `\\?\F:\p\task\x.md`, `F:\p\task\x.md`},
		{"扩展前缀正斜杠", `//?/F:/p/task/x.md`, `F:\p\task\x.md`},
		{"扩展 UNC 还原", `\\?\UNC\server\share\task\x.md`, `\\server\share\task\x.md`},
		{"ADS 默认流", `F:\p\task\x.md::$DATA`, `F:\p\task\x.md`},
		{"ADS 名字流", `F:\p\task\x.md:stream`, `F:\p\task\x.md`},
		{"ADS 多冒号", `F:\p\task\x.md:a:b`, `F:\p\task\x.md`},
		{"UNC 管理共享保持不变", `\\localhost\F$\p\task\x.md`, `\\localhost\F$\p\task\x.md`},
	}
	for _, c := range norm {
		t.Run("norm/"+c.name, func(t *testing.T) {
			if got := normalizePlanPath(c.in); got != c.want {
				t.Fatalf("normalizePlanPath(%q)=%q want %q", c.in, got, c.want)
			}
		})
	}
	// 判定路径种类：三种 Win32 落盘形态均按项目 task/*.md 识别；合法/非法内容
	// 对照分别放行/拒绝。
	forms := []struct{ name, fp, root string }{
		{"扩展前缀", `\\?\F:\p\task\x.md`, `F:\p`},
		{"扩展前缀正斜杠", `//?/F:/p/task/x.md`, `F:/p`},
		{"ADS 默认流", `F:\p\task\x.md::$DATA`, `F:\p`},
		{"ADS 大小写", `F:\p\task\x.md::$data`, `F:\p`},
		{"ADS 名字流", `F:\p\task\x.md:stream`, `F:\p`},
	}
	for _, f := range forms {
		t.Run("path/"+f.name, func(t *testing.T) {
			if !IsPlanFilePath(f.fp, f.root) {
				t.Fatalf("IsPlanFilePath(%q,%q)=false want true", f.fp, f.root)
			}
			if got := CheckPlanFile(f.fp, planOKContent); len(got) != 0 {
				t.Fatalf("合法内容应放行，得 %v", got)
			}
			bad := CheckPlanFile(f.fp, "- 要什么：x\n- 不要什么：y\n")
			if len(bad) == 0 || !strings.Contains(bad[0], "缺「需求点」节") {
				t.Fatalf("非法内容应判缺节，得 %v", bad)
			}
		})
	}
	if IsPlanFilePath(`\\?\UNC\server\share\task\x.md`, `F:\p`) {
		t.Fatal("扩展 UNC 路径不应匹配本地项目根")
	}
	if IsPlanFilePath(`\\localhost\F$\p\task\x.md`, `F:/p`) {
		t.Fatal("UNC 管理共享路径保持项目外口径（不按项目内计划文件放行检查）")
	}
}
