// task_cli_test.go：zb task check 的 S1-S12 规则表驱动测试、退出码与入口测试。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func taskPlanText(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func runTaskCheckPlan(t *testing.T, content string, args ...string) (int, string, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	all := append([]string{p}, args...)
	var out, errBuf bytes.Buffer
	code := cmdTaskCheck(all, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// triggeredRules 从输出收集出现 FAIL/WARN 行的规则编号集合（S1..S12）。
func triggeredRules(out string) []string {
	seen := make(map[string]bool)
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "FAIL ") && !strings.HasPrefix(line, "WARN ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			seen[fields[1]] = true
		}
	}
	var rules []string
	for r := range seen {
		rules = append(rules, r)
	}
	sort.Strings(rules)
	return rules
}

func TestTaskCheckRules(t *testing.T) {
	goodPlan := taskPlanText(
		"# 测试计划（2026-01-01）",
		"",
		"## 需求点（验收条目的唯一来源）",
		"",
		"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
		"",
		"## 验收标准",
		"",
		"### 功能验收（做成之后能看到什么）",
		"",
		"- A1 直译 R1：打印 hello",
		"  验：[auto] `echo hello` → contains \"hello\"",
		"",
		"### 回归保障（旧功能没坏）",
		"",
		"1. `true` → rc=0",
	)

	cases := []struct {
		name          string
		content       string
		strict        bool
		wantExit      int
		wantTriggered []string
		wantContains  []string
	}{
		{
			name:     "全规则正例",
			content:  goodPlan,
			wantExit: 0,
			wantContains: []string{
				"PASS S1 需求点 1 条",
				"PASS S5 对账一致",
				"PASS S12 有「回归保障」节",
				"结论：FAIL=0 WARN=0（任务文件：",
			},
		},
		{
			name: "S1 缺需求点节",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 验收标准",
				"### 功能验收",
				"- A1 补充 -：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S1"},
			wantContains:  []string{"FAIL S1 缺「需求点」节或没有条目"},
		},
		{
			name: "S1 需求点节为空",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- 普通说明，没有 R 条目",
				"## 验收标准",
				"### 功能验收",
				"- A1 补充 -：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S1", "S3"},
			wantContains:  []string{"FAIL S1 缺「需求点」节或没有条目", "FAIL S3 第 4 行：需求点格式不合法"},
		},
		{
			name: "S2 缺功能验收节（需求点因此无人覆盖）",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"- `echo hello` → rc=0",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S2", "S4"},
			wantContains:  []string{"FAIL S2 缺「功能验收」节或没有格式合法的条目"},
		},
		{
			name: "S3 条目缺验行",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"- A2 补充 -：打印 bye",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S3"},
			wantContains:  []string{"FAIL S3 第 ", "A2 缺验行"},
		},
		{
			name: "S4 需求点遗漏",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"- [x] R2 再做一桩。（来源：用户原话「再做一桩」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S4"},
			wantContains:  []string{"FAIL S4 R2 没有任何验收条目覆盖（第 "},
		},
		{
			name: "S5 引用不存在的需求点",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1,R9：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S5"},
			wantContains:  []string{"FAIL S5 A1 引用了不存在的 R9（第 "},
		},
		{
			name: "S5 补充桶引用需求点",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"- A2 补充 R1：打印 bye",
				"  验：[auto] `echo bye` → contains \"bye\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S5"},
			wantContains:  []string{"FAIL S5 补充桶不得引用需求点：A2（第 "},
		},
		{
			name: "S5 直译桶缺引用",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 -：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"- A2 直译 R1：打印 bye",
				"  验：[auto] `echo bye` → contains \"bye\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S5"},
			wantContains:  []string{"FAIL S5 直译或存疑桶必须引用需求点：A1（第 "},
		},
		{
			name: "S6 描述模糊词",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：大概打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      0,
			wantTriggered: []string{"S6"},
			wantContains:  []string{"WARN S6 A1 描述含模糊词「大概」（第 "},
		},
		{
			name: "S6 描述模糊词 --strict 升级为 FAIL",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：大概打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			strict:        true,
			wantExit:      2,
			wantTriggered: []string{"S6"},
			wantContains:  []string{"FAIL S6 A1 描述含模糊词「大概」（第 ", "结论：FAIL=1 WARN=0"},
		},
		{
			name: "S7 悬空词且只查退出码",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：运行正常",
				"  验：[auto] `echo hello` → rc=0",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S7"},
			wantContains:  []string{"FAIL S7 A1 描述含悬空词「正常」但只查退出码，无法判定；改成输出子串或标 manual（第 "},
		},
		{
			name: "S7 正例：悬空词配输出子串不触发",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：运行正常",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit: 0,
		},
		{
			name: "S8 命令含副作用词",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：执行部署",
				"  验：[auto] `deploy app` → rc=0",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S8"},
			wantContains:  []string{"FAIL S8 A1 命令含副作用词「deploy」，有副作用的验收必须标 manual（第 "},
		},
		{
			name: "S3 需求点编号重复",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"- [x] R1 第二条需求。（来源：用户原话「第二条」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S3"},
			wantContains:  []string{"FAIL S3 R1 重复出现（第 5 行）"},
		},
		{
			name: "S9 需求点正文占位符未替换",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 <一句话需求>",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S9"},
			wantContains:  []string{"FAIL S9 R1 占位符未替换：<一句话需求>（第 4 行）"},
		},
		{
			name: "S9 期望子串占位符未替换",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"<输出里的子串>\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S9"},
			wantContains:  []string{"FAIL S9 A1 占位符未替换：<输出里的子串>（第 7 行）"},
		},
		{
			name: "S9 命令占位符未替换",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `<命令>` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      2,
			wantTriggered: []string{"S9"},
			wantContains:  []string{"FAIL S9 A1 占位符未替换：<命令>（第 "},
		},
		{
			name: "S10 manual 说明没点明由谁来看",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[manual] 看一下输出",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      0,
			wantTriggered: []string{"S10"},
			wantContains:  []string{"WARN S10 A1 的 manual 说明没点明由谁来看（第 "},
		},
		{
			name: "S10 正例：manual 说明点明用户目视",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[manual] 需用户目视：核对 hello",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit: 0,
		},
		{
			name: "S11 存在存疑桶条目",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 存疑 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      0,
			wantTriggered: []string{"S11"},
			wantContains:  []string{"WARN S11 存疑 1 条、待确认需求点 0 条：等用户拍板，超时默认不放行"},
		},
		{
			name: "S11 需求点来源含待确认",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：模型解读-待确认）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantExit:      0,
			wantTriggered: []string{"S11"},
			wantContains:  []string{"WARN S11 存疑 0 条、待确认需求点 1 条：等用户拍板，超时默认不放行"},
		},
		{
			name: "S12 缺回归保障节",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
			),
			wantExit:      0,
			wantTriggered: []string{"S12"},
			wantContains:  []string{"WARN S12 缺「回归保障」节"},
		},
		{
			name: "S12 缺回归保障节 --strict 升级为 FAIL",
			content: taskPlanText(
				"# 测试计划",
				"",
				"## 需求点",
				"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
			),
			strict:        true,
			wantExit:      2,
			wantTriggered: []string{"S12"},
			wantContains:  []string{"FAIL S12 缺「回归保障」节", "结论：FAIL=1 WARN=0"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var args []string
			if c.strict {
				args = append(args, "--strict")
			}
			code, out, errOut := runTaskCheckPlan(t, c.content, args...)
			if code != c.wantExit {
				t.Fatalf("exit=%d want %d（stdout=%q stderr=%q）", code, c.wantExit, out, errOut)
			}
			if errOut != "" {
				t.Fatalf("stdout 模式不应写 stderr，得 %q", errOut)
			}
			gotTriggered := triggeredRules(out)
			if strings.Join(gotTriggered, ",") != strings.Join(c.wantTriggered, ",") {
				t.Fatalf("触发规则=%v want %v（输出：%q）", gotTriggered, c.wantTriggered, out)
			}
			for _, sub := range c.wantContains {
				if !strings.Contains(out, sub) {
					t.Fatalf("stdout 缺 %q（输出：%q）", sub, out)
				}
			}
		})
	}
}

func TestTaskCheckCLIAndErrors(t *testing.T) {
	// 文件不存在：退出 1，stderr 有错误信息。
	missing := filepath.Join(t.TempDir(), "no-such-plan.md")
	var out, errBuf bytes.Buffer
	if code := cmdTaskCheck([]string{missing}, &out, &errBuf); code != 1 {
		t.Fatalf("不存在文件 exit=%d want 1", code)
	}
	if strings.TrimSpace(errBuf.String()) == "" || !strings.Contains(errBuf.String(), "读取任务文件") {
		t.Fatalf("不存在文件 stderr 应有读取错误：%q", errBuf.String())
	}

	// 缺文件参数：退出 1，stderr 有用法错误。
	out.Reset()
	errBuf.Reset()
	if code := cmdTaskCheck(nil, &out, &errBuf); code != 1 {
		t.Fatalf("缺文件参数 exit=%d want 1", code)
	}
	if !strings.Contains(errBuf.String(), "任务文件") {
		t.Fatalf("缺文件参数 stderr 应提示任务文件：%q", errBuf.String())
	}

	// 纯 WARN 计划：默认退出 0；flag 在位置参数之后也认，--strict 退出 2 且打印 FAIL S12。
	warnOnly := taskPlanText(
		"# 测试计划",
		"",
		"## 需求点",
		"- [x] R1 打印问候。（来源：用户原话「打印问候」）",
		"## 验收标准",
		"### 功能验收",
		"- A1 直译 R1：打印 hello",
		"  验：[auto] `echo hello` → contains \"hello\"",
	)
	p := filepath.Join(t.TempDir(), "warn-only.md")
	if err := os.WriteFile(p, []byte(warnOnly), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := cmdTaskCheck([]string{p}, &out, &errBuf); code != 0 {
		t.Fatalf("纯 WARN 默认 exit=%d want 0（%s）", code, out.String())
	}
	if !strings.Contains(out.String(), "WARN S12") || !strings.Contains(out.String(), "结论：FAIL=0 WARN=1") {
		t.Fatalf("默认输出应含 WARN S12 与 FAIL=0 WARN=1：%q", out.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cmdTaskCheck([]string{p, "--strict"}, &out, &errBuf); code != 2 {
		t.Fatalf("--strict（flag 在位置参数后）exit=%d want 2（stdout=%q stderr=%q）", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "FAIL S12 缺「回归保障」节") {
		t.Fatalf("--strict 输出应含 FAIL S12：%q", out.String())
	}

	// cmdTask 入口：无参数返回 0 并打印用法；未知子命令返回 1 且 stderr 报未知子命令。
	out.Reset()
	errBuf.Reset()
	if code := cmdTask(nil, &out, &errBuf); code != 0 {
		t.Fatalf("cmdTask 无参数 exit=%d want 0", code)
	}
	if !strings.Contains(out.String(), "zb task check") {
		t.Fatalf("无参数应打印 usage：%q", out.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cmdTask([]string{"bogus"}, &out, &errBuf); code != 1 {
		t.Fatalf("未知子命令 exit=%d want 1", code)
	}
	if !strings.Contains(errBuf.String(), "未知子命令") || strings.TrimSpace(out.String()) != "" {
		t.Fatalf("未知子命令应只写 stderr 报未知子命令：stdout=%q stderr=%q", out.String(), errBuf.String())
	}

	// --help / -h：用法打到 stdout 返回 0（stderr 空）；其它用法错误仍走 stderr 返回 1。
	for _, h := range []string{"--help", "-h"} {
		out.Reset()
		errBuf.Reset()
		if code := cmdTaskCheck([]string{h}, &out, &errBuf); code != 0 {
			t.Fatalf("task check %s exit=%d want 0", h, code)
		}
		if !strings.Contains(out.String(), "zb task check") || errBuf.Len() != 0 {
			t.Fatalf("task check %s 应把用法打到 stdout 且 stderr 为空：stdout=%q stderr=%q", h, out.String(), errBuf.String())
		}
	}
	out.Reset()
	errBuf.Reset()
	if code := cmdTaskCheck([]string{"--bogus"}, &out, &errBuf); code != 1 {
		t.Fatalf("task check 未知 flag exit=%d want 1", code)
	}
	if !strings.Contains(errBuf.String(), "flag provided but not defined") || out.Len() != 0 {
		t.Fatalf("未知 flag 应走 stderr：stdout=%q stderr=%q", out.String(), errBuf.String())
	}

	// 经 cmdTask 分发到 check。
	out.Reset()
	errBuf.Reset()
	if code := cmdTask([]string{"check", p, "--strict"}, &out, &errBuf); code != 2 {
		t.Fatalf("cmdTask check --strict exit=%d want 2（stdout=%q stderr=%q）", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "FAIL S12") {
		t.Fatalf("cmdTask check 应转发到 check：%q", out.String())
	}
}

func TestCmdTaskHelp(t *testing.T) {
	for _, h := range []string{"--help", "-h"} {
		t.Run(h, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := cmdTask([]string{h}, &out, &errBuf); code != 0 {
				t.Fatalf("zb task %s exit=%d want 0", h, code)
			}
			if !strings.Contains(out.String(), "zb task check") || !strings.Contains(out.String(), "zb task verify") {
				t.Fatalf("zb task %s 用法应打到 stdout 且含 check/verify：%q", h, out.String())
			}
			if errBuf.Len() != 0 {
				t.Fatalf("zb task %s stderr 应为空：%q", h, errBuf.String())
			}
		})
	}
}

func TestTaskCheckNewFormatProblems(t *testing.T) {
	cases := []struct {
		name        string
		content     string
		wantContain string
	}{
		{
			name: "contains空子串",
			content: taskPlanText(
				"# 测试计划",
				"## 需求点",
				"- [x] R1 打印 hello。（来源：用户原话「打印 hello」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantContain: "FAIL S3 第 7 行：期望写法不认识：contains \"\"（子串不能为空）",
		},
		{
			name: "rc负数",
			content: taskPlanText(
				"# 测试计划",
				"## 需求点",
				"- [x] R1 打印 hello。（来源：用户原话「打印 hello」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `true` → rc=-1",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantContain: "FAIL S3 第 7 行：期望写法不认识：rc=-1",
		},
		{
			name: "条目描述为空",
			content: taskPlanText(
				"# 测试计划",
				"## 需求点",
				"- [x] R1 打印 hello。（来源：用户原话「打印 hello」）",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：",
				"  验：[manual] 人工确认 hello",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantContain: "FAIL S3 第 6 行：A1 没写做成后能看到什么",
		},
		{
			name: "需求点非法行",
			content: taskPlanText(
				"# 测试计划",
				"## 需求点",
				"- [x] R1 打印 hello。（来源：用户原话「打印 hello」）",
				"- [ ] r1 小写",
				"## 验收标准",
				"### 功能验收",
				"- A1 直译 R1：打印 hello",
				"  验：[auto] `echo hello` → contains \"hello\"",
				"### 回归保障",
				"1. `true` → rc=0",
			),
			wantContain: "FAIL S3 第 4 行：需求点格式不合法，应为 `- [ ] R1 <一句话>`",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out, errOut := runTaskCheckPlan(t, c.content)
			if code != 2 {
				t.Fatalf("exit=%d want 2（stdout=%q stderr=%q）", code, out, errOut)
			}
			if errOut != "" {
				t.Fatalf("stderr 应为空，实际 %q", errOut)
			}
			if !strings.Contains(out, c.wantContain) {
				t.Fatalf("stdout 缺 %q：\n%s", c.wantContain, out)
			}
		})
	}
}
