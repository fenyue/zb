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
			content:   "- 要什么：x\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "不要什么",
		},
		{
			name:      "缺预期改动文件节",
			content:   "- 要什么：x\n- 不要什么：y\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "预期改动文件",
		},
		{
			name:      "预期改动文件节空清单",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- \n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "非空清单项",
		},
		{
			name:      "缺验收标准节",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c",
			wantMissN: 1,
			contains:  "验收标准",
		},
		{
			name:      "验收标准无命令形态",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n1. 测试通过即可",
			wantMissN: 1,
			contains:  "可执行命令",
		},
		{
			name:      "缺领域致命项节",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- a.go\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "领域致命项",
		},
		{
			name:      "致命项仅 2 条",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "不足 3 条",
		},
		{
			name:      "代码块内容不扰动节状态",
			content:   "- 要什么：x\n- 不要什么：y\n## 预期改动文件\n- a.go\n```\n# 这是代码块不是标题\n```\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- pytest 全绿",
			wantMissN: 0,
		},
		{
			name:      "三问节内齐备放行",
			content:   "# 计划\n\n## 三问\n\n- 要什么：x\n- 不要什么：y\n\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
		},
		{
			name:      "三问节存在但节内缺要什么（节前游离字样不算）",
			content:   "# 计划\n\n前部游离字样 要什么 在节外不算\n\n## 三问\n\n（待填）\n\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 2,
			contains:  "要什么",
		},
		{
			name:      "盲区节只缺不要什么",
			content:   "# 计划\n\n## 盲区\n\n- 要什么：x\n\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 1,
			contains:  "不要什么",
		},
		{
			name:      "代码块内三问标题不启用节口径（维持全文扫）",
			content:   "# 计划\n\n- 要什么：x\n- 不要什么：y\n```\n## 三问\n```\n## 预期改动文件\n- a.go\n## 领域致命项\n1. a\n2. b\n3. c\n## 验收标准\n- `go test` 绿",
			wantMissN: 0,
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
	// deny 文案：项目模板（fromDisk=true）与内置兜底（fromDisk=false，2026-11-29
	// 骨架由壳侧从 internal/templates 传入）两分支均 ≤4000 rune；缺模板分支
	// 必须指路 `zb template init plan` 且保留模板路径。
	tplPath := "F:/p/task/_TEMPLATE.md"
	r1 := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a", "缺 b"}, "# 模板骨架\n", tplPath, true)
	if len([]rune(r1)) > reasonMaxRunes {
		t.Fatal("deny 文案超限")
	}
	if !strings.Contains(r1, "按项目模板重写") || strings.Contains(r1, "zb template init plan") {
		t.Fatalf("项目模板分支文案不符：%q", r1)
	}
	r2 := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a"}, "", tplPath, false)
	if len([]rune(r2)) > reasonMaxRunes {
		t.Fatal("deny 文案超限")
	}
	if !strings.Contains(r2, "zb template init plan") || !strings.Contains(r2, tplPath) {
		t.Fatalf("缺模板分支应指路 zb template init plan 并保留模板路径：%q", r2)
	}
	builtin := "## 问题重述\n- 要什么：x"
	r3 := PlanDenyReason("F:/p/task/x.md", "# 计划\n正文", []string{"缺 a"}, builtin, tplPath, false)
	if !strings.Contains(r3, "内置骨架") || !strings.Contains(r3, builtin) || !strings.Contains(r3, "zb template init plan") {
		t.Fatalf("内置骨架分支文案不符：%q", r3)
	}
	// 内容指纹：非空 content 必附「N runes，首行」；载荷异常时可自诊断。
	if !strings.Contains(r1, "内容指纹：7 runes") || !strings.Contains(r1, "首行「# 计划」") {
		t.Fatalf("deny 文案应附内容指纹：%q", r1)
	}
	rEmpty := PlanDenyReason("F:/p/task/x.md", "", []string{"缺 a"}, "# 模板骨架\n", tplPath, true)
	if strings.Contains(rEmpty, "内容指纹") {
		t.Fatalf("空 content 不应附指纹：%q", rEmpty)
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
		{"F:/code/proj/task/x.MD", "F:/code/proj", false},                 // 后缀大小写敏感（.md 小写契约）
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
