// rulesfile_test.go：B2 规则文件化测试——LoadRules fail-open 矩阵（缺失/
// 坏 JSON/版本不识别）、SaveRules 原子写、ValidateUserRule、混合引擎判定
// 次序（内置 deny→用户 deny→内置 ask→用户 ask）、overrides 开关、用户规则
// tool 匹配三态、坏正则条目隔离、命中聚合。
package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// mustCompileRule 构造已编译的用户规则（引擎直测不落盘）。
func mustCompileRule(t *testing.T, id, kind, tool, pattern, reason string, enabled bool) UserRule {
	t.Helper()
	re, err := regexp.Compile(pattern)
	if err != nil {
		t.Fatalf("测试正则非法 %q: %v", pattern, err)
	}
	return UserRule{ID: id, Kind: kind, Tool: tool, Pattern: pattern, Reason: reason,
		Enabled: enabled, Source: RuleSourceManual, compiled: re}
}

func TestLoadRulesMissingFile(t *testing.T) {
	root := t.TempDir()
	rf, err := LoadRules(root)
	if err == nil {
		t.Fatal("文件缺失应返回 err（调用方 fail-open 吞掉）")
	}
	if rf.Version != 0 || rf.UserRules != nil || rf.BuiltinOverrides != nil {
		t.Fatalf("文件缺失应零值，得 %+v", rf)
	}
}

func TestLoadRulesBadJSON(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(RulesFilePath(root), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	rf, err := LoadRules(root)
	if err == nil || rf.Version != 0 || rf.UserRules != nil {
		t.Fatalf("坏 JSON 应 err+零值，得 err=%v rf=%+v", err, rf)
	}
}

func TestLoadRulesUnknownVersion(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(RulesFilePath(root), []byte(`{"version":99,"user_rules":[{"id":"U-001","kind":"deny","tool":"bash","pattern":"x","reason":"r","enabled":true,"source":"manual","created":""}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rf, err := LoadRules(root)
	if err == nil || rf.Version != 0 || rf.UserRules != nil {
		t.Fatalf("版本不识别应 err+零值（不吞半解析内容），得 err=%v rf=%+v", err, rf)
	}
}

func TestLoadRulesFullRoundTrip(t *testing.T) {
	root := t.TempDir()
	lesson := 166
	in := RulesFile{
		Version:          currentRulesVersion,
		BuiltinOverrides: map[string]BuiltinOverride{"R-sed": {Enabled: false}, "R-unknown": {Enabled: false}},
		UserRules: []UserRule{
			{ID: "U-001", Kind: RuleKindDeny, Tool: RuleToolBash, Pattern: `rsync\s+--delete`,
				Reason: "rsync --delete 需人工确认", LessonID: &lesson, Enabled: true,
				Source: RuleSourceManual, Created: "2026-09-14T10:00:00+08:00", HitsNote: "高频"},
		},
		Hints: []Hint{{ID: "H-001", Signature: `not read yet`, Context: "前置读红线", LessonID: &lesson, Enabled: true}},
	}
	if err := SaveRules(root, in); err != nil {
		t.Fatalf("SaveRules: %v", err)
	}
	got, err := LoadRules(root)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if got.Version != currentRulesVersion || len(got.UserRules) != 1 || len(got.Hints) != 1 {
		t.Fatalf("读回结构不符：%+v", got)
	}
	u := got.UserRules[0]
	if u.ID != "U-001" || u.Kind != RuleKindDeny || u.Tool != RuleToolBash ||
		u.Pattern != `rsync\s+--delete` || !u.Enabled || u.Source != RuleSourceManual ||
		u.LessonID == nil || *u.LessonID != 166 || u.compiled == nil || !u.Usable() {
		t.Fatalf("用户规则字段往返不符：%+v", u)
	}
	if o, ok := got.BuiltinOverrides["R-sed"]; !ok || o.Enabled {
		t.Fatalf("builtin_overrides 往返不符：%v", got.BuiltinOverrides)
	}
	// 无 .tmp 残留（原子写契约；修复轮 ② tmp 名带 pid，glob 全形态查）。
	if left, _ := filepath.Glob(RulesFilePath(root) + ".tmp*"); len(left) != 0 {
		t.Fatalf("不应残留 .tmp 文件：%v", left)
	}
}

// TestRetiredBuiltinOverrideIgnored 已退役内置规则（R-dispatch-cli，2026-11-26
// 随 zb dispatch 代码删除）留在存量规则文件里的孤儿覆盖键：读取成功不报错、
// 不进内置清单、其余内置规则的启停判定与无孤儿键时逐条相同；读侧不剥除
// （zb 不主动改写用户文件——存盘原样往返，由用户自行清理）。
func TestRetiredBuiltinOverrideIgnored(t *testing.T) {
	const retired = "R-dispatch-cli"
	for _, b := range BuiltinRules() {
		if b.ID == retired {
			t.Fatalf("已退役规则 %s 不得再入内置清单", retired)
		}
	}
	load := func(overrides map[string]BuiltinOverride) (string, RulesFile) {
		t.Helper()
		root := t.TempDir()
		if err := SaveRules(root, RulesFile{BuiltinOverrides: overrides}); err != nil {
			t.Fatalf("SaveRules: %v", err)
		}
		onDisk, err := os.ReadFile(RulesFilePath(root))
		if err != nil {
			t.Fatal(err)
		}
		for id := range overrides {
			if !strings.Contains(string(onDisk), `"`+id+`"`) {
				t.Fatalf("夹具落盘缺覆盖键 %s：%s", id, onDisk)
			}
		}
		rf, err := LoadRules(root)
		if err != nil {
			t.Fatalf("LoadRules（孤儿键不得致读取失败）: %v", err)
		}
		return root, rf
	}
	orphanRoot, withOrphan := load(map[string]BuiltinOverride{
		retired: {Enabled: false}, // 生产存量形态：旧版 zb rule disable 写下的条目
		"R-pyc": {Enabled: false},
	})
	_, control := load(map[string]BuiltinOverride{"R-pyc": {Enabled: false}})
	for _, b := range BuiltinRules() {
		if withOrphan.BuiltinDisabled(b.ID) != control.BuiltinDisabled(b.ID) {
			t.Fatalf("规则 %s 的启停判定受孤儿键影响：%v vs %v", b.ID,
				withOrphan.BuiltinDisabled(b.ID), control.BuiltinDisabled(b.ID))
		}
	}
	if !withOrphan.BuiltinDisabled("R-pyc") || withOrphan.BuiltinDisabled("R-sed") {
		t.Fatalf("其余规则的显式覆盖应照常生效：R-pyc=%v R-sed=%v",
			withOrphan.BuiltinDisabled("R-pyc"), withOrphan.BuiltinDisabled("R-sed"))
	}
	if _, ok := withOrphan.BuiltinOverrides[retired]; !ok {
		t.Fatal("读侧不得剥除孤儿键")
	}
	if err := SaveRules(orphanRoot, withOrphan); err != nil {
		t.Fatalf("SaveRules 回写: %v", err)
	}
	again, err := LoadRules(orphanRoot)
	if err != nil {
		t.Fatalf("LoadRules 回读: %v", err)
	}
	if _, ok := again.BuiltinOverrides[retired]; !ok {
		t.Fatal("存盘往返后孤儿键应原样保留")
	}
}

// 坏正则条目：LoadRules 打 stderr 提示+该条 compiled=nil（禁用），其他条目
// 与 hints 正常。
func TestLoadRulesBadRegexIsolated(t *testing.T) {
	root := t.TempDir()
	in := RulesFile{Version: currentRulesVersion, UserRules: []UserRule{
		{ID: "U-001", Kind: RuleKindDeny, Tool: RuleToolBash, Pattern: `[unclosed`, Reason: "坏", Enabled: true, Source: RuleSourceManual},
		{ID: "U-002", Kind: RuleKindDeny, Tool: RuleToolBash, Pattern: `good`, Reason: "好", Enabled: true, Source: RuleSourceManual},
	}}
	if err := SaveRules(root, in); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRules(root)
	if err != nil {
		t.Fatalf("坏正则不应使整文件失败: %v", err)
	}
	if got.UserRules[0].compiled != nil || got.UserRules[0].Usable() {
		t.Fatal("坏正则条目应禁用（compiled=nil）")
	}
	if got.UserRules[1].compiled == nil {
		t.Fatal("好条目不受坏条目影响")
	}
}

// SaveRules 原子写：Version=0 起步补当前版本；覆盖已有文件不残留 .tmp。
func TestSaveRulesSkeletonAndOverwrite(t *testing.T) {
	root := t.TempDir()
	if err := SaveRules(root, RulesFile{}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(RulesFilePath(root))
	if err != nil {
		t.Fatal(err)
	}
	var rf RulesFile
	if err := json.Unmarshal(b, &rf); err != nil {
		t.Fatalf("骨架应合法 JSON: %v", err)
	}
	if rf.Version != currentRulesVersion {
		t.Fatalf("骨架应补版本 %d，得 %d", currentRulesVersion, rf.Version)
	}
	// 二次覆盖。
	if err := SaveRules(root, RulesFile{Version: currentRulesVersion,
		UserRules: []UserRule{mustCompileRule(t, "U-001", RuleKindDeny, RuleToolBash, "x", "r", true)}}); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(RulesFilePath(root) + ".tmp*"); len(left) != 0 {
		t.Fatalf("覆盖写后不应残留 .tmp：%v", left)
	}
}

func TestValidateUserRule(t *testing.T) {
	lesson := 3
	base := UserRule{ID: "U-001", Kind: RuleKindDeny, Tool: RuleToolBash,
		Pattern: `rsync\s+--delete`, Reason: "理由", Enabled: true, Source: RuleSourceManual, LessonID: &lesson}
	if err := ValidateUserRule(base, nil); err != nil {
		t.Fatalf("合法规则不应报错: %v", err)
	}
	existing := []UserRule{{ID: "U-001"}}
	cases := []struct {
		name string
		mut  func(*UserRule)
	}{
		{"kind 非法", func(r *UserRule) { r.Kind = "block" }},
		{"tool 非法", func(r *UserRule) { r.Tool = "shell" }},
		{"pattern 空", func(r *UserRule) { r.Pattern = "  " }},
		{"pattern 正则非法", func(r *UserRule) { r.Pattern = `[x` }},
		{"reason 空", func(r *UserRule) { r.Reason = " " }},
		{"reason 超长", func(r *UserRule) { r.Reason = strings.Repeat("长", userReasonMaxRunes+1) }},
		{"source 非法", func(r *UserRule) { r.Source = "auto" }},
		{"id 重复", func(r *UserRule) { /* 与 existing 同 id */ }},
		{"id 空", func(r *UserRule) { r.ID = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			tc.mut(&r)
			if err := ValidateUserRule(r, existing); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
	// 边界：reason 恰 2000 rune 合法。
	r := base
	r.Reason = strings.Repeat("长", userReasonMaxRunes)
	if err := ValidateUserRule(r, nil); err != nil {
		t.Fatalf("2000 rune 边界应放行: %v", err)
	}
}

// ---- 混合引擎判定次序与开关（B2 定稿：内置 deny→用户 deny→内置 ask→用户 ask） ----

func engineEnv(t *testing.T) (cwd, root string, temps, protects []string) {
	t.Helper()
	t.Setenv("USERPROFILE", `C:\Users\u`)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", `C:\Users\u\AppData\Local\Temp`)
	t.Setenv("TMP", `C:\Users\u\AppData\Local\Temp`)
	return `F:\proj`, `F:\proj`, EnvTempDirs(), []string{`E:\.zcode_data`}
}

// 用户 deny 优先于内置 ask：同命令双命中（rm 项目外=内置 ask+用户 deny 正则）
// → deny 且 Rule=用户规则 id。
func TestUserDenyPrecedesBuiltinAsk(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-010", RuleKindDeny, RuleToolBash, `rm\s+-rf\s+/e/data`, "数据根删除绝对禁止", true),
	}}
	v := Analyze("Bash", `rm -rf /e/data/x`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || v.Rule != "U-010" {
		t.Fatalf("用户 deny 应先于内置 ask，得 %+v", v)
	}
	for _, sub := range []string{"U-010", "数据根删除绝对禁止", "建议"} {
		if !strings.Contains(v.Reason, sub) {
			t.Fatalf("deny 理由缺 %q：%q", sub, v.Reason)
		}
	}
}

// 内置 deny 优先于用户 ask：taskkill //IM 同命中内置 deny 与用户 ask 正则
// → deny 且 Rule=R-taskkill。
func TestBuiltinDenyPrecedesUserAsk(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-011", RuleKindAsk, RuleToolBash, `taskkill`, "通杀要问", true),
	}}
	v := Analyze("Bash", `taskkill //IM node.exe`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || v.Rule != "R-taskkill" {
		t.Fatalf("内置 deny 应先于用户 ask，得 %+v", v)
	}
}

// 内置 ask 先于用户 ask：rm 项目外双命中 → R-del（内置）。
func TestBuiltinAskPrecedesUserAsk(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-012", RuleKindAsk, RuleToolBash, `rm\s+/e`, "外盘 rm 要问", true),
	}}
	v := Analyze("Bash", `rm /e/data/x`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "R-del" {
		t.Fatalf("内置 ask 应先于用户 ask，得 %+v", v)
	}
	// 内置未命中时用户 ask 兜底：ls 非内置面，用户 ask 正则命中。
	rf2 := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-013", RuleKindAsk, RuleToolBash, `^ls\s+-la`, "全量列目录要问", true),
	}}
	v = Analyze("Bash", `ls -la /e`, "", cwd, root, temps, protects, rf2)
	if v.Decision != DecisionAsk || v.Rule != "U-013" || !strings.Contains(v.Reason, "需用户批准") {
		t.Fatalf("用户 ask 兜底不符：%+v", v)
	}
}

// overrides：关 R-sed 后 sed -i 放行；未知 id 忽略（fail-open）；cmd //c
// 内层串递归同受开关控制。
func TestBuiltinOverridesDisableSed(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{
		"R-sed":      {Enabled: false},
		"R-nonsense": {Enabled: false},
	}}
	if v := Analyze("Bash", `sed -i s/a/b/ x`, "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("关 R-sed 后应放行，得 %+v", v)
	}
	if v := Analyze("Bash", `cmd //c "sed -i s/a/b/ x"`, "", cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("内层串递归同受开关控制，得 %+v", v)
	}
	// 未关的内置规则照常。
	if v := Analyze("Bash", `taskkill //IM x`, "", cwd, root, temps, protects, rf); v.Decision != DecisionDeny {
		t.Fatal("未知 override 不得影响其他内置规则")
	}
}

// R-sleep（2026-11-15）：sleep N 空转轮询 deny——纯数字/小数/单位/变量
// 形态、复合命令分段、cmd //c 内层；wait-until/sleep-until 探针与无参
// sleep 不拦；overrides 可关。
func TestRSleepRule(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{}
	for _, cmd := range []string{
		"sleep 60", "sleep 0.5", "sleep 5m", "sleep $N",
		"echo x; sleep 300; ls", "cmd && sleep 60 && echo y",
	} {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "R-sleep" {
			t.Fatalf("%q 应 R-sleep deny，得 %+v", cmd, v)
		}
	}
	for _, cmd := range []string{
		"wait-until 300 tmp/x.log", "./sleep-until 60 x", "sleep", "echo sleep 60",
	} {
		if v := Analyze("Bash", cmd, "", cwd, root, temps, protects, rf); v.Rule == "R-sleep" {
			t.Fatalf("%q 不应命中 R-sleep：%+v", cmd, v)
		}
	}
	rf2 := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{"R-sleep": {Enabled: false}}}
	if v := Analyze("Bash", "sleep 60", "", cwd, root, temps, protects, rf2); v.Decision != DecisionAllow {
		t.Fatalf("关 R-sleep 后应放行，得 %+v", v)
	}
}

// tool 匹配三态：bash 规则不匹配 Write 面；write/edit 各自面；any 两面全匹配。
func TestUserRuleToolMatch(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-020", RuleKindDeny, RuleToolBash, `deploy\.sh`, "部署脚本禁直跑", true),
		mustCompileRule(t, "U-021", RuleKindDeny, RuleToolWrite, `\.env$`, "env 文件禁写", true),
		mustCompileRule(t, "U-022", RuleKindDeny, RuleToolEdit, `secret/`, "secret 禁改", true),
		mustCompileRule(t, "U-023", RuleKindDeny, RuleToolAny, `go\.mod`, "go.mod 全工具禁改", true),
	}}
	if v := Analyze("Bash", `bash deploy.sh`, "", cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "U-020" {
		t.Fatalf("bash 面应命中 U-020，得 %+v", v)
	}
	// bash 规则对 Write 面（file_path+命令串拼接）不生效：Write deploy.sh
	// 非项目外（项目内）→ 无内置 ask；U-020 是 bash 规则不匹配 → allow。
	if v := Analyze("Write", "", `F:\proj\deploy.sh`, cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("bash 规则不应匹配 Write 面，得 %+v", v)
	}
	if v := Analyze("Write", "", `F:\proj\.env`, cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "U-021" {
		t.Fatalf("write 面应命中 U-021，得 %+v", v)
	}
	if v := Analyze("Edit", "", `F:\proj\secret/k.txt`, cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "U-022" {
		t.Fatalf("edit 面应命中 U-022，得 %+v", v)
	}
	// any：两面全匹配（Write/Edit 的 ApplyPatch 归一化同面）。
	if v := Analyze("Write", "", `F:\proj\go.mod`, cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "U-023" {
		t.Fatalf("any 规则应匹配 Write 面，得 %+v", v)
	}
	if v := Analyze("Bash", `cat go.mod`, "", cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "U-023" {
		t.Fatalf("any 规则应匹配 bash 面，得 %+v", v)
	}
	// ApplyPatch 别名归一为 write 面。
	if v := Analyze("ApplyPatch", "", `F:\proj\.env`, cwd, root, temps, protects, rf); v.Decision != DecisionDeny || v.Rule != "U-021" {
		t.Fatalf("ApplyPatch 应按 write 面归一匹配，得 %+v", v)
	}
}

// 用户 deny 在 Write 面先于内置 R-write ask：file_path 项目外+用户 deny 正则
// → 用户 deny。
func TestUserDenyWriteFacePrecedesBuiltinAsk(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-030", RuleKindDeny, RuleToolAny, `E:\\.zcode_data`, "数据根禁写", true),
	}}
	v := Analyze("Write", "", `E:\.zcode_data\db\x.db`, cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || v.Rule != "U-030" {
		t.Fatalf("Write 面用户 deny 应先于内置 ask，得 %+v", v)
	}
}

// 用户 ask 在 Write 面兜底：项目内 file_path（内置 R-write 放行）+用户 ask
// 正则 → ask。
func TestUserAskWriteFaceFallback(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{UserRules: []UserRule{
		mustCompileRule(t, "U-031", RuleKindAsk, RuleToolWrite, `_test\.go$`, "测试文件改动要问", true),
	}}
	v := Analyze("Write", "", `F:\proj\x_test.go`, cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "U-031" {
		t.Fatalf("Write 面用户 ask 应兜底，得 %+v", v)
	}
}

// 禁用（Enabled=false）与坏正则（compiled=nil）条目静默跳过；lesson_id
// 指针出现在理由中。
func TestUserRuleDisabledAndLessonHint(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	bad := UserRule{ID: "U-040", Kind: RuleKindDeny, Tool: RuleToolBash, Pattern: "anything",
		Reason: "坏正则（构造 compiled=nil）", Enabled: true, Source: RuleSourceManual}
	bad.compiled = nil // 模拟 load 时编译失败
	off := mustCompileRule(t, "U-041", RuleKindDeny, RuleToolBash, `ls`, "关闭的规则", false)
	lesson := 147
	on := mustCompileRule(t, "U-042", RuleKindDeny, RuleToolBash, `danger`, "带教训指针", true)
	on.LessonID = &lesson
	rf := RulesFile{UserRules: []UserRule{bad, off, on}}
	v := Analyze("Bash", `ls danger`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || v.Rule != "U-042" {
		t.Fatalf("应跳过禁用/坏正则条目命中 U-042，得 %+v", v)
	}
	if !strings.Contains(v.Reason, "教训 #147") || !strings.Contains(v.Reason, "zb query") {
		t.Fatalf("理由应含 lesson 指针：%q", v.Reason)
	}
}

// 修复轮 ①（blocker）：overrides 关 R-write 后 Write/Edit 面不得再弹
// （原实现 pathHit 命中直接短路返回，未查 builtinDisabled）；Bash 面
// 对照=TestBuiltinOverridesDisableSed。
func TestBuiltinOverridesDisableWrite(t *testing.T) {
	cwd, root, temps, protects := engineEnv(t)
	rf := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{"R-write": {Enabled: false}}}
	// Edit 项目外 file_path：R-write 关闭后放行（用户 ask 无 → allow）。
	if v := Analyze("Edit", "", `/e/out/x.txt`, cwd, root, temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("关 R-write 后 Write/Edit 面应放行，得 %+v", v)
	}
	// 关闭不短路用户 ask 遍历：用户 ask 规则仍兜底。
	rf.UserRules = []UserRule{mustCompileRule(t, "U-050", RuleKindAsk, RuleToolEdit, `^/e/out/`, "外区改动要问", true)}
	if v := Analyze("Edit", "", `/e/out/x.txt`, cwd, root, temps, protects, rf); v.Decision != DecisionAsk || v.Rule != "U-050" {
		t.Fatalf("R-write 关闭后用户 ask 应兜底，得 %+v", v)
	}
	// 未关时内置 R-write 照常（2026-11-15 三策后项目外默认档=ask）。
	rf.BuiltinOverrides = nil
	if v := Analyze("Edit", "", `/e/out/x.txt`, cwd, root, temps, protects, rf); v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("未关时 R-write 应照常 ask，得 %+v", v)
	}
}

// 修复轮 ④：NextID 持久化水位——remove 不回收号，add→remove→add 得新号；
// 旧文件（无 next_id 字段）扫描回填；SaveRules 兜底推进防调用方漏写回。
func TestAllocateUserIDMonotonic(t *testing.T) {
	var rf RulesFile
	if got := rf.AllocateUserID(); got != "U-001" {
		t.Fatalf("空表应 U-001，得 %s", got)
	}
	if rf.NextID != 1 {
		t.Fatalf("分配应写回水位，得 %d", rf.NextID)
	}
	// 旧文件回填：NextID=0 但现存 U-007 → 下个=U-008。
	old := RulesFile{UserRules: []UserRule{{ID: "U-007"}}}
	if got := old.AllocateUserID(); got != "U-008" || old.NextID != 8 {
		t.Fatalf("旧文件应扫描回填，得 %s NextID=%d", got, old.NextID)
	}
	// remove 后不回收：水位 3，删 U-003，下个仍 U-004。
	rf2 := RulesFile{NextID: 3, UserRules: []UserRule{{ID: "U-003"}}}
	rf2.UserRules = nil // remove 全部
	if got := rf2.AllocateUserID(); got != "U-004" {
		t.Fatalf("remove 后不得回收号，得 %s", got)
	}
}

// 修复轮 ④：水位持久化往返——SaveRules 落 next_id，LoadRules 读回后续
// 分配不复用已删号（命中数代际不串）。
func TestNextIDPersistRoundTrip(t *testing.T) {
	root := t.TempDir()
	var rf RulesFile
	id1 := rf.AllocateUserID() // U-001
	rf.UserRules = append(rf.UserRules, UserRule{ID: id1, Kind: RuleKindDeny,
		Tool: RuleToolBash, Pattern: "x", Reason: "r", Enabled: true, Source: RuleSourceManual})
	if err := SaveRules(root, rf); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRules(root)
	if err != nil {
		t.Fatal(err)
	}
	if got.NextID != 1 {
		t.Fatalf("next_id 应持久化，得 %d", got.NextID)
	}
	// remove U-001 后保存；读回分配得 U-002（不复用 U-001）。
	got.UserRules = nil
	if err := SaveRules(root, got); err != nil {
		t.Fatal(err)
	}
	got2, err := LoadRules(root)
	if err != nil {
		t.Fatal(err)
	}
	if id := got2.AllocateUserID(); id != "U-002" {
		t.Fatalf("remove 后新 add 应得新号 U-002，得 %s（命中数代际污染风险）", id)
	}
}

// 修复轮 ⑥：MatchHint——预编译缓存复用（坏正则跳过）、禁用跳过、8KB
// rune 窗外不命中、多命中取首条。
func TestMatchHint(t *testing.T) {
	lesson := 166
	mkHint := func(id, sig string, enabled bool) Hint {
		re, err := regexp.Compile(sig)
		if err != nil { // 坏正则：compiled=nil 模拟 LoadRules 禁用态
			return Hint{ID: id, Signature: sig, Enabled: enabled}
		}
		return Hint{ID: id, Signature: sig, Enabled: enabled, compiled: re}
	}
	rf := RulesFile{Hints: []Hint{
		mkHint("H-001", `[unclosed`, true),       // 坏正则：跳过
		mkHint("H-002", "no such column", false), // 禁用：跳过
		mkHint("H-003", `not read yet`, true),    // 命中
		mkHint("H-004", `not read`, true),        // 也命中但序后（首条语义）
	}}
	h, ok := MatchHint(rf, "Edit failed: not read yet (file was modified-since-read)")
	if !ok || h.ID != "H-003" {
		t.Fatalf("应命中 H-003（首条），得 %+v ok=%v", h, ok)
	}
	if _, ok := MatchHint(rf, "unrelated output"); ok {
		t.Fatal("无匹配应 false")
	}
	// 8KB rune 窗外不命中。
	far := strings.Repeat("x", hintWindowMaxRunes) + "not read yet"
	if _, ok := MatchHint(rf, far); ok {
		t.Fatal("窗外签名不得命中")
	}
	near := strings.Repeat("x", hintWindowMaxRunes-20) + " not read yet"
	if h, ok := MatchHint(rf, near); !ok || h.ID != "H-003" {
		t.Fatalf("窗内应命中，得 %+v ok=%v", h, ok)
	}
	// LessonID 透传（乙侧留痕/注入文案消费）。
	rf.Hints = []Hint{mkHint("H-010", "gbk", true)}
	rf.Hints[0].LessonID = &lesson
	if h, ok := MatchHint(rf, "UnicodeDecodeError: gbk codec"); !ok || h.LessonID == nil || *h.LessonID != 166 {
		t.Fatalf("Hint 字段透传不符：%+v", h)
	}
}

func TestAggregateHits(t *testing.T) {
	root := t.TempDir()
	// 文件不存在：空计数 ok=true。
	if c, ok := AggregateHits(root); !ok || len(c) != 0 {
		t.Fatalf("文件不存在应空计数 ok=true，得 %v %v", c, ok)
	}
	lines := `{"ts":"t","rule":"R-sed","action":"deny","paths":[],"project":"p","cmd":"c"}
{"ts":"t","rule":"R-sed","action":"deny","paths":[],"project":"p","cmd":"c"}
{"ts":"t","rule":"U-001","action":"ask","paths":[],"project":"p","cmd":"c"}
坏行
`
	if err := os.WriteFile(filepath.Join(root, "guard-hits.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	c, ok := AggregateHits(root)
	if !ok || c["R-sed"] != 2 || c["U-001"] != 1 {
		t.Fatalf("聚合计数不符（坏行跳过）：%v %v", c, ok)
	}
	// 目录当文件读：ok=false（调用方显示 -）。
	root2 := t.TempDir()
	if err := os.Mkdir(filepath.Join(root2, "guard-hits.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := AggregateHits(root2); ok {
		t.Fatal("读失败应 ok=false")
	}
}

// TestMatchHintOn：双面匹配——On=command 只对 command 文本跑签名（response
// 含签名不触发）、缺省 On（含空值）只对 response 文本（command 含签名不
// 触发）；两窗各自独立 8KB rune 截断；大小写语义沿用各签名自身（(?i) 由
// 签名携带，H-006 正例另见 seedhints_test.go）。
func TestMatchHintOn(t *testing.T) {
	mk := func(id, sig, on string, enabled bool) Hint {
		return Hint{ID: id, Signature: sig, Context: "ctx-" + id, Enabled: enabled,
			On: on, compiled: regexp.MustCompile(sig)}
	}
	rf := RulesFile{Hints: []Hint{
		mk("H-R", `panic: runtime error`, "", true),            // response 面（缺省）
		mk("H-C", `(?i)\bdocker\s+run\b`, HintOnCommand, true), // command 面
		mk("H-CD", `docker ps`, HintOnCommand, false),          // 命令面但禁用
	}}
	// 面隔离：command 无签名 + response 有命令面签名 → 不注入。
	if _, ok := MatchHintOn(rf, "panic: docker run something", "echo hi"); ok {
		t.Fatal("command 面规则不得被 response 文本命中")
	}
	// 反向面隔离：response 面规则对 command 文本不触发（command 含其
	// 签名、response 干净=整体不注入）。
	if _, ok := MatchHintOn(rf, "all fine", "panic: runtime error"); ok {
		t.Fatal("response 面规则不得被 command 文本命中")
	}
	// 命中面归属：response 面命中。
	h, ok := MatchHintOn(rf, "panic: runtime error: index out of range", "apt update")
	if !ok || h.ID != "H-R" {
		t.Fatalf("response 面应命中 H-R，得 %+v ok=%v", h, ok)
	}
	// 命中面归属：command 面命中（response 为空串）。
	h, ok = MatchHintOn(rf, "", "docker run -d nginx")
	if !ok || h.ID != "H-C" {
		t.Fatalf("command 面应命中 H-C，得 %+v ok=%v", h, ok)
	}
	// 大小写：(?i) 由签名自带（MatchHintOn 不注入大小写语义）。
	if h, ok = MatchHintOn(rf, "", "DOCKER RUN -d nginx"); !ok || h.ID != "H-C" {
		t.Fatalf("(?i) 签名应大小写不敏感命中，得 %+v ok=%v", h, ok)
	}
	if _, ok := MatchHintOn(rf, "", "DOCKER PS"); ok {
		t.Fatal("大小写不敏感命中不得跨到禁用条目")
	}
	// 禁用条目（命令面）跳过。
	if _, ok := MatchHintOn(rf, "", "docker ps"); ok {
		t.Fatal("命令面禁用条目应跳过")
	}
	// 两窗独立 8KB rune：response 超长不得挤掉 command 窗（command 签名仍
	// 在窗内命中）；command 超长时窗外签名不命中。
	farResp := strings.Repeat("y", hintWindowMaxRunes+10)
	if h, ok := MatchHintOn(rf, farResp, "docker run alpine"); !ok || h.ID != "H-C" {
		t.Fatalf("response 超长不影响 command 窗命中，得 %+v ok=%v", h, ok)
	}
	farCmd := strings.Repeat("z", hintWindowMaxRunes+10) + " docker run"
	if _, ok := MatchHintOn(rf, "", farCmd); ok {
		t.Fatal("command 窗外签名不得命中")
	}
}
