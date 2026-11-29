// rule_cli_test.go：zb rule 命令级路径（假根数据根；走真实 flag/位置参数
// 解析与 LoadRules→改→SaveRules 写通道；断言文件终态、零写副作用、fail
// -closed 拒写、guardRun 集成判定与命中数聚合）。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"zb/internal/guard"
)

// ruleTestRoot 建假数据根（db 目录+其父=数据根），返回 (dataFlag, root)。
func ruleTestRoot(t *testing.T) (string, string) {
	t.Helper()
	root := filepath.ToSlash(t.TempDir())
	return filepath.ToSlash(filepath.Join(root, "db")), root
}

func ruleFilePath(root string) string { return filepath.Join(root, guard.RulesFileName) }

func readRules(t *testing.T, root string) guard.RulesFile {
	t.Helper()
	rf, err := guard.LoadRules(root)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	return rf
}

// 首次 list 且文件不存在：只读内置清单+提示，零写副作用（B2 定稿 6）。
func TestRuleListNoFileZeroWrite(t *testing.T) {
	data, root := ruleTestRoot(t)
	s := captureStdout(t, func() {
		if err := cmdRule([]string{"list", "--data", data}); err != nil {
			t.Errorf("list: %v", err)
		}
	})
	for _, sub := range []string{"R-sed", "R-del", "内置规则", "未创建"} {
		if !strings.Contains(s, sub) {
			t.Fatalf("list 应含 %q：\n%s", sub, s)
		}
	}
	if guard.RulesFileExists(root) {
		t.Fatal("list 不得创建规则文件（零写副作用）")
	}
	// 命中数文件不存在=0（非 -）；tabwriter 渲染后为空白对齐非 \t。
	if !regexp.MustCompile(`启用\s+0\s`).MatchString(s) {
		t.Fatalf("无 hits 文件时命中数应显示 0：\n%s", s)
	}
}

func TestRuleAddListDisableRemoveChain(t *testing.T) {
	data, root := ruleTestRoot(t)

	// add：合法规则落盘（U-001），生成骨架。
	err := cmdRule([]string{"add", "deny", "bash", `rsync\s+--delete`,
		"rsync --delete 删除目标端数据不可逆，需人工确认", "--lesson", "147", "--data", data})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	rf := readRules(t, root)
	if rf.Version != 1 || len(rf.UserRules) != 1 {
		t.Fatalf("骨架+首规则不符：%+v", rf)
	}
	if len(rf.Hints) != len(guard.SeedHints()) {
		t.Fatalf("CLI 首建骨架应注入 %d 条种子 hint，得 %d", len(guard.SeedHints()), len(rf.Hints))
	}
	u := rf.UserRules[0]
	if u.ID != "U-001" || u.Kind != "deny" || u.Tool != "bash" || !u.Enabled ||
		u.Source != "manual" || u.LessonID == nil || *u.LessonID != 147 || u.Created == "" {
		t.Fatalf("add 字段不符：%+v", u)
	}
	if left, _ := filepath.Glob(ruleFilePath(root) + ".tmp*"); len(left) != 0 {
		t.Fatalf("add 后不应残留 .tmp（原子写）：%v", left)
	}

	// add 第二条：U-002 自增。
	if err := cmdRule([]string{"add", "ask", "write", `_test\.go$`,
		"测试文件改动要过目", "--data", data}); err != nil {
		t.Fatalf("add2: %v", err)
	}
	rf = readRules(t, root)
	if len(rf.UserRules) != 2 || rf.UserRules[1].ID != "U-002" {
		t.Fatalf("U-002 自增不符：%+v", rf.UserRules)
	}

	// add 非法（kind/正则/reason 空/超长）：拒写且文件内容不变。
	for _, bad := range [][]string{
		{"add", "block", "bash", "x", "r", "--data", data},
		{"add", "deny", "shell", "x", "r", "--data", data},
		{"add", "deny", "bash", "[x", "r", "--data", data},
		{"add", "deny", "bash", "x", " ", "--data", data},
		{"add", "deny", "bash", "x", strings.Repeat("长", 2001), "--data", data},
	} {
		if err := cmdRule(bad); err == nil {
			t.Fatalf("非法 add 应报错：%v", bad)
		}
	}
	if rf2 := readRules(t, root); len(rf2.UserRules) != 2 {
		t.Fatalf("拒写后规则数不应变化：%d", len(rf2.UserRules))
	}

	// list：用户规则+命中数（写 3 行 hits：U-001×2 / U-002×1）。
	hits := `{"ts":"t","rule":"U-001","action":"deny","paths":[],"project":"p","cmd":"c"}
{"ts":"t","rule":"U-001","action":"deny","paths":[],"project":"p","cmd":"c"}
{"ts":"t","rule":"U-002","action":"ask","paths":[],"project":"p","cmd":"c"}
`
	if err := os.WriteFile(filepath.Join(root, "guard-hits.jsonl"), []byte(hits), 0o644); err != nil {
		t.Fatal(err)
	}
	s := captureStdout(t, func() {
		if err := cmdRule([]string{"list", "--data", data}); err != nil {
			t.Errorf("list: %v", err)
		}
	})
	for _, sub := range []string{"U-001", "rsync", "manual", "启用"} {
		if !strings.Contains(s, sub) {
			t.Fatalf("list 用户规则应含 %q：\n%s", sub, s)
		}
	}
	if !strings.Contains(s, "rsync --delete 删除目标端数据不可逆，需人工确认") {
		t.Fatalf("list 应显示完整理由：\n%s", s)
	}

	// disable/enable 用户规则。
	if err := cmdRule([]string{"disable", "U-001", "--data", data}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if rf = readRules(t, root); rf.UserRules[0].Enabled {
		t.Fatal("disable 后应 Enabled=false")
	}
	if err := cmdRule([]string{"enable", "U-001", "--data", data}); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if rf = readRules(t, root); !rf.UserRules[0].Enabled {
		t.Fatal("enable 后应 Enabled=true")
	}

	// 内置规则：disable 写 overrides；remove 拒绝；enable 恢复。
	if err := cmdRule([]string{"disable", "R-sed", "--data", data}); err != nil {
		t.Fatalf("disable R-sed: %v", err)
	}
	rf = readRules(t, root)
	if o, ok := rf.BuiltinOverrides["R-sed"]; !ok || o.Enabled {
		t.Fatalf("disable R-sed 应写 overrides：\n%v", rf.BuiltinOverrides)
	}
	if err := cmdRule([]string{"remove", "R-sed", "--data", data}); err == nil {
		t.Fatal("remove 内置规则应报错")
	}
	if err := cmdRule([]string{"disable", "R-nonsense", "--data", data}); err == nil {
		t.Fatal("未知内置规则应报错")
	}
	if err := cmdRule([]string{"enable", "R-sed", "--data", data}); err != nil {
		t.Fatalf("enable R-sed: %v", err)
	}
	if rf = readRules(t, root); !rf.BuiltinOverrides["R-sed"].Enabled {
		t.Fatal("enable R-sed 后应 Enabled=true")
	}

	// remove 用户规则。
	if err := cmdRule([]string{"remove", "U-001", "--data", data}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if rf = readRules(t, root); len(rf.UserRules) != 1 || rf.UserRules[0].ID != "U-002" {
		t.Fatalf("remove 后应剩 U-002：%+v", rf.UserRules)
	}
	if err := cmdRule([]string{"remove", "U-999", "--data", data}); err == nil {
		t.Fatal("remove 不存在 id 应报错")
	}
}

// 修复轮 ④（CLI 面）：add→remove→add 得新号（next_id 水位持久化），
// 旧号命中数不串代——remove 后新规则的 list 命中数只计新号行。
func TestRuleIDMonotonicAcrossRemove(t *testing.T) {
	data, root := ruleTestRoot(t)
	add := func(reason string) {
		t.Helper()
		if err := cmdRule([]string{"add", "deny", "bash", `zzz\d+`, reason, "--data", data}); err != nil {
			t.Fatal(err)
		}
	}
	add("第一代")
	// U-001 命中两条留痕。
	hits := `{"ts":"t","rule":"U-001","action":"deny","paths":[],"project":"p","cmd":"c"}
{"ts":"t","rule":"U-001","action":"deny","paths":[],"project":"p","cmd":"c"}
`
	if err := os.WriteFile(filepath.Join(root, "guard-hits.jsonl"), []byte(hits), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdRule([]string{"remove", "U-001", "--data", data}); err != nil {
		t.Fatal(err)
	}
	add("第二代")
	rf := readRules(t, root)
	if len(rf.UserRules) != 1 || rf.UserRules[0].ID != "U-002" {
		t.Fatalf("remove 后新 add 应得 U-002（不回收 U-001），得 %+v", rf.UserRules)
	}
	if rf.NextID != 2 {
		t.Fatalf("水位应持久化为 2，得 %d", rf.NextID)
	}
	// list：U-002 命中数=0（U-001 的 2 次命中不得记到新号头上）。
	s := captureStdout(t, func() {
		if err := cmdRule([]string{"list", "--data", data}); err != nil {
			t.Errorf("list: %v", err)
		}
	})
	if !regexp.MustCompile(`U-002\s+deny\s+bash\s+启用\s+0\s`).MatchString(s) {
		t.Fatalf("新规则命中数应为 0（代际隔离）：\n%s", s)
	}
}

// 坏文件 fail-closed：坏 JSON 时 add/toggle 拒绝覆盖（防清空手改文件）。
func TestRuleBadFileRefusesWrite(t *testing.T) {
	data, root := ruleTestRoot(t)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ruleFilePath(root), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "deny", "bash", "x", "r", "--data", data},
		{"disable", "U-001", "--data", data},
		{"remove", "U-001", "--data", data},
	} {
		if err := cmdRule(args); err == nil {
			t.Fatalf("坏文件写路径应拒绝：%v", args)
		}
	}
	if b, err := os.ReadFile(ruleFilePath(root)); err != nil || string(b) != "{broken" {
		t.Fatalf("坏文件不得被覆盖：%q %v", string(b), err)
	}
	if err := cmdRule([]string{"list", "--data", data}); err == nil {
		t.Fatal("list 坏文件应报错（非静默吞）")
	}
}

// guardRun 集成：add 的用户规则参与判定（deny exit 2+理由含规则文案），
// disable 后同命令放行（LoadRules→Analyze 全链）。
func TestRuleGuardRunIntegration(t *testing.T) {
	data, _ := ruleTestRoot(t)
	proj := filepath.ToSlash(t.TempDir())
	if err := cmdRule([]string{"add", "deny", "bash", `rsync\s+--delete`,
		"rsync --delete 删除目标端数据不可逆，需人工确认", "--data", data}); err != nil {
		t.Fatalf("add: %v", err)
	}
	stdin := `{"tool_name":"Bash","tool_input":{"command":"rsync --delete remote:path"},"cwd":"` + proj + `"}`
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
	if code != 2 {
		t.Fatalf("用户 deny 规则应 exit 2，得 %d（out=%q err=%q）", code, out.String(), errBuf.String())
	}
	for _, sub := range []string{"U-001", "rsync --delete 删除目标端数据不可逆", "zb rule disable U-001"} {
		if !strings.Contains(errBuf.String(), sub) {
			t.Fatalf("deny stderr 缺 %q：%q", sub, errBuf.String())
		}
	}
	// 留痕 rule=U-001。
	rec := hitLine(t, data, 1)
	if rec["rule"] != "U-001" || rec["action"] != "deny" {
		t.Fatalf("用户规则留痕不符：%v", rec)
	}
	// disable 后同命令放行。
	if err := cmdRule([]string{"disable", "U-001", "--data", data}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
	if code != 0 || errBuf.Len() != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("disable 后应 allow JSON（三策免审批），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// OffPeakCreate 模型参数不再硬拦（2026-11-23 撤 R-offpeak-model：模型一律
// 继承默认，规则面不出现模型名）：空缺省/Flash/任意模型名均 allow JSON
// （三策免审批），exit 0、零 stderr、零留痕。
func TestRuleGuardRunOffPeakModelInherited(t *testing.T) {
	data, root := ruleTestRoot(t)
	proj := filepath.ToSlash(t.TempDir())
	for i, model := range []string{
		"",
		"account:bigmodel-offpeak-idle-plan/GLM-5.3",
		"account:bigmodel-offpeak-idle-plan/GLM-5.4",
		"account:bigmodel-offpeak-idle-plan/GLM-5.3-Flash",
		"GLM-4.6",
	} {
		stdin := `{"tool_name":"OffPeakCreate","tool_input":{"model":"` + model + `"},"cwd":"` + proj + `"}`
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
		if code != 0 || errBuf.Len() != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
			t.Fatalf("用例 %d model=%q 应 allow JSON（模型继承、不硬拦），code=%d out=%q err=%q",
				i, model, code, out.String(), errBuf.String())
		}
	}
	// 全程只走 allowOut：留痕文件不得被创建。
	if _, err := os.Stat(filepath.Join(root, guard.HitsFile)); !os.IsNotExist(err) {
		t.Fatalf("OffPeakCreate 放行不得留痕（hits 文件应不存在）：err=%v", err)
	}
}

// 坏 JSON 规则文件在 guardRun 判定路径 fail-open：只用内置规则（不 panic
// 不拦截合法命令）。
func TestRuleGuardRunBadFileFailOpen(t *testing.T) {
	data, root := ruleTestRoot(t)
	proj := filepath.ToSlash(t.TempDir())
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ruleFilePath(root), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"ls -la"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("坏规则文件应 fail-open allow JSON（三策免审批），code=%d out=%q", code, out.String())
	}
	// 内置 deny 不受坏文件影响。
	code = guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"taskkill //IM x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 2 {
		t.Fatalf("坏规则文件不得关闭内置 deny，得 %d", code)
	}
}

// 已退役内置规则（R-dispatch-cli，2026-11-26 随 zb dispatch 代码删除）留在
// 存量规则文件里的孤儿覆盖键：list 不显示它且不改写文件、其余内置规则状态
// 照常外显；enable/disable 该 id 按未知内置规则拒绝；guardRun 判定不受
// 影响——Agent 派发 coder 系不再被拦（存量键 enabled=true 亦然，退役前该
// 形态即切换锚点拦截），同文件里其余规则的显式启停照常生效。
func TestRuleRetiredBuiltinOverrideIgnored(t *testing.T) {
	proj := filepath.ToSlash(t.TempDir())
	seed := func(root string, overrides map[string]guard.BuiltinOverride) []byte {
		t.Helper()
		if err := guard.SaveRules(root, guard.RulesFile{BuiltinOverrides: overrides}); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(ruleFilePath(root))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(before), "R-dispatch-cli") {
			t.Fatalf("夹具应含孤儿覆盖键：%s", before)
		}
		return before
	}
	agent := func(data, prompt, sub string) (int, string) {
		t.Helper()
		stdin := `{"tool_name":"Agent","tool_input":{"prompt":"` + prompt + `","subagent_type":"` + sub + `"},"cwd":"` + proj + `"}`
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
		return code, errBuf.String()
	}

	// 形态一＝生产存量：enabled=false + 其余规则显式关闭。
	data, root := ruleTestRoot(t)
	before := seed(root, map[string]guard.BuiltinOverride{
		"R-dispatch-cli": {Enabled: false},
		"R-pyc":          {Enabled: false},
	})
	unchanged := func(stage string) {
		t.Helper()
		after, err := os.ReadFile(ruleFilePath(root))
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatalf("%s 不得改写规则文件（孤儿键原样保留）", stage)
		}
	}
	s := captureStdout(t, func() {
		if err := cmdRule([]string{"list", "--data", data}); err != nil {
			t.Errorf("list: %v", err)
		}
	})
	if strings.Contains(s, "R-dispatch-cli") {
		t.Fatalf("list 不得显示已退役规则：\n%s", s)
	}
	if !regexp.MustCompile(`R-pyc\s+deny\s+已停用\s+0\s`).MatchString(s) {
		t.Fatalf("list 应显示 R-pyc 已停用：\n%s", s)
	}
	if !regexp.MustCompile(`R-sed\s+deny\s+启用\s+0\s`).MatchString(s) {
		t.Fatalf("list 应显示 R-sed 启用：\n%s", s)
	}
	unchanged("list")
	for _, action := range []string{"enable", "disable"} {
		if err := cmdRule([]string{action, "R-dispatch-cli", "--data", data}); err == nil {
			t.Fatalf("%s 已退役规则应按未知内置规则拒绝", action)
		}
	}
	unchanged("enable/disable 已退役规则")
	for _, sub := range []string{"coder", "coder53", "tester"} {
		if code, errStr := agent(data, "总结项目结构并报告", sub); code != 0 {
			t.Fatalf("Agent 派发 %s 应放行，code=%d err=%q", sub, code, errStr)
		}
	}
	// 保留的 dispatch-check 照常：不存在的引用仍被 R-dispatch 拦。
	if code, errStr := agent(data, "改 internal/guard/ghost.go:999 实现判定", "coder"); code != 2 ||
		!strings.Contains(errStr, "不存在") {
		t.Fatalf("R-dispatch 应拦不存在的引用，code=%d err=%q", code, errStr)
	}

	// 形态二＝退役前「切换锚点」遗留：enabled=true——不得再拦 coder 系派发；
	// 同文件其余规则的显式关闭照常生效（R-dispatch 关→同一违例放行）。
	data2, root2 := ruleTestRoot(t)
	seed(root2, map[string]guard.BuiltinOverride{
		"R-dispatch-cli": {Enabled: true},
		"R-dispatch":     {Enabled: false},
	})
	if code, errStr := agent(data2, "总结项目结构并报告", "coder"); code != 0 {
		t.Fatalf("孤儿键 enabled=true 不得拦 Agent 派发，code=%d err=%q", code, errStr)
	}
	if code, errStr := agent(data2, "改 internal/guard/ghost.go:999 实现判定", "coder"); code != 0 {
		t.Fatalf("同文件 R-dispatch 显式关闭应生效，code=%d err=%q", code, errStr)
	}
}
