// allowpaths_test.go：allow_paths 白名单测试——匹配矩阵（目录前缀分隔符
// 边界负例/文件精确/大小写/正反斜杠/相对条目/空条目 fail-closed）、次序
// 契约（白名单不豁免任何 deny 组与用户 deny/ask 规则）、混合目标段
// （白名单外照常 ask）、$VAR 锚定前缀判定（R1 语义重构 2026-09-18：白
// 名单/项目根/tempDirs 豁免+首段变量 deny）、overrides 开关、留痕审计
// 判定形状、往返与旧版兼容（json.Unmarshal 非严格核实）。
package guard

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestAllowMatchMatrix 匹配矩阵直测（导出面 AllowMatch，与判定热路径
// analysis.allowListed 同口径）。
func TestAllowMatchMatrix(t *testing.T) {
	root, _, temps, _ := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{
		`E:\.zcode_tool\`,    // 目录（反斜杠形态）
		"C:/Users/u/.zcode/", // 目录（正斜杠形态）
		`D:\logs\app.log`,    // 文件精确
		"rel/sub/",           // 相对目录条目（projectRoot 基准）
	}}
	cases := []struct {
		target string
		want   bool
	}{
		// —— 目录前缀（含分隔符边界负例，致命项 3） ——
		{`E:\.zcode_tool\zb.exe`, true},
		{"e:/.zcode_tool", true},            // 目录本身（prefixMatch n==root）
		{"/e/.zcode_tool/sub/x", true},      // MSYS 挂载形态
		{"E:/.ZCODE_TOOL/deep/f.txt", true}, // 大小写不敏感
		{`E:\.zcode_tool-hack`, false},      // 分隔符边界：不命中
		{"E:/.zcode_to", false},             // 前缀截断不命中
		{`C:\Users\u\.zcode\AGENTS.md`, true},
		{"~/.zcode/x", true},     // ~ 展开家目录（USERPROFILE=C:\Users\u）
		{"$HOME/.zcode/y", true}, // $HOME 同义形态
		// —— 文件精确（normalize 后全等） ——
		{"D:/LOGS/app.log", true},
		{`D:\logs\app.log`, true},
		{"D:/logs/app.log.bak", false},
		{"D:/logs/other.log", false},
		{"D:/logs/", false}, // 目录目标不命中文件条目
		// —— 相对条目（projectRoot=F:\proj 基准） ——
		{"F:/proj/rel/sub/x", true},
		{"F:/proj/rel/sub", true},
		{"F:/proj/rel/subx", false},
		// —— 无关路径 ——
		{"/e/outside/x", false},
		{"F:/proj/src/main.go", false},
	}
	for _, tc := range cases {
		if got := rf.AllowMatch(tc.target, root, temps); got != tc.want {
			t.Errorf("AllowMatch(%q)=%v want %v", tc.target, got, tc.want)
		}
	}
	// 空/空白条目跳过（fail-closed：不匹配任何目标）。
	blank := RulesFile{AllowPaths: []string{"", "   "}}
	if blank.AllowMatch("E:/x", root, temps) {
		t.Error("空条目不得匹配任何目标")
	}
	// 零值规则文件（旧版/文件缺失回退）=白名单面失效。
	var zero RulesFile
	if zero.AllowMatch("E:/x", root, temps) {
		t.Error("零值 RulesFile 白名单应恒不命中")
	}
}

// TestAllowPathsExemptWriteDel 白名单全量豁免 R-write/R-del：折为放行判定
// 且带 Rule/Paths 供出口留痕（action=allow）；保护名单命中不再改变档位。
func TestAllowPathsExemptWriteDel(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`}}

	// Bash 面 R-del（E:\.zcode_tool 同时在保护名单——档位仍放行，note 只作标注）。
	v := Analyze("Bash", "rm -rf /e/.zcode_tool/zb.exe.locked-1", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-del" {
		t.Fatalf("白名单目录 rm 应放行留痕，得 decision=%v rule=%s", v.Decision, v.Rule)
	}
	if len(v.Paths) != 1 || v.Paths[0] != "/e/.zcode_tool/zb.exe.locked-1" {
		t.Fatalf("放行留痕 Paths 应为豁免目标：%v", v.Paths)
	}
	// Bash 面 R-write（cp 目标端）。
	v = Analyze("Bash", "cp F:/proj/a /e/.zcode_tool/zb.exe", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("白名单目录写目标应放行留痕，得 decision=%v rule=%s", v.Decision, v.Rule)
	}
	// Write 工具面（file_path）。
	v = Analyze("Write", "", `E:\.zcode_tool\zb.exe`, cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" || len(v.Paths) != 1 {
		t.Fatalf("Write 白名单路径应放行留痕：%+v", v)
	}
	// 分隔符边界负例：白名单外照常 ask。
	v = Analyze("Bash", "rm -rf /e/.zcode_tool-hack/x", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "R-del" {
		t.Fatalf("tool-hack 边界外应 ask，得 decision=%v rule=%s", v.Decision, v.Rule)
	}
	// 文件精确条目：同级同前缀不命中。
	rfFile := RulesFile{AllowPaths: []string{`D:\logs\app.log`}}
	v = Analyze("Write", "", "D:/logs/app.log.bak", cwd, root, temps, protects, rfFile)
	if v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("文件条目精确语义：兄弟文件应 ask（2026-11-15 三策），得 %v/%s", v.Decision, v.Rule)
	}
	v = Analyze("Write", "", `d:\LOGS\app.log`, cwd, root, temps, protects, rfFile)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("文件条目大小写/斜杠归一命中：%v/%s", v.Decision, v.Rule)
	}
}

// TestAllowPathsDenyGroupUnaffected 次序契约（致命项 1）：白名单（含覆盖
// 项目根与整盘的宽条目）不得豁免任何内置 deny。
func TestAllowPathsDenyGroupUnaffected(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\`, `F:\proj\`}}
	cases := []struct {
		name, command, rule string
	}{
		{"R-taskkill", "taskkill //IM node.exe", "R-taskkill"},
		{"R-pyc", `python -c "print('a\\b')"`, "R-pyc"},
		{"R-sed（白名单盘内目标）", "sed -i s/a/b/ /e/.zcode_tool/x.go", "R-sed"},
		{"R-redirect-src（白名单含项目根）", "echo x > F:/proj/main.go", "R-redirect-src"},
		{"R-gitsecret（白名单盘内 secret）", "git add /e/secret/k.txt", "R-gitsecret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, rf)
			if v.Decision != DecisionDeny || v.Rule != tc.rule {
				t.Fatalf("deny 组不受白名单影响：得 %v/%s want deny/%s", v.Decision, v.Rule, tc.rule)
			}
		})
	}
}

// TestAllowPathsUserRulesUnaffected 次序契约：用户 deny 先于白名单、用户
// ask 后于白名单（白名单放行不豁免用户规则）。
func TestAllowPathsUserRulesUnaffected(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)

	// 用户 deny 命中（目标在白名单内）→ deny（白名单插在用户 deny 之后）。
	rfDeny := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`},
		UserRules: []UserRule{mustCompileRule(t, "U-001", RuleKindDeny, RuleToolBash, `deploy-lock`, "部署锁操作禁自动执行", true)}}
	v := Analyze("Bash", "mv F:/proj/a /e/.zcode_tool/deploy-lock-x", "", cwd, root, temps, protects, rfDeny)
	if v.Decision != DecisionDeny || v.Rule != "U-001" {
		t.Fatalf("用户 deny 应压过白名单：得 %v/%s", v.Decision, v.Rule)
	}

	// 用户 ask 命中（R-write 已被白名单全量豁免）→ 仍 ask。
	rfAsk := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`},
		UserRules: []UserRule{mustCompileRule(t, "U-002", RuleKindAsk, RuleToolBash, `\.zcode_tool`, "工具目录写入需确认", true)}}
	v = Analyze("Bash", "touch /e/.zcode_tool/x", "", cwd, root, temps, protects, rfAsk)
	if v.Decision != DecisionAsk || v.Rule != "U-002" {
		t.Fatalf("用户 ask 不被白名单豁免：得 %v/%s", v.Decision, v.Rule)
	}

	// Write 面：白名单释放后用户 ask 同样生效。
	rfAskW := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`},
		UserRules: []UserRule{mustCompileRule(t, "U-003", RuleKindAsk, RuleToolWrite, `\.zcode_tool`, "工具目录写入需确认", true)}}
	v = Analyze("Write", "", `E:\.zcode_tool\zb.exe`, cwd, root, temps, protects, rfAskW)
	if v.Decision != DecisionAsk || v.Rule != "U-003" {
		t.Fatalf("Write 面用户 ask 不被白名单豁免：得 %v/%s", v.Decision, v.Rule)
	}
}

// TestAllowPathsMixedTargets 混合目标：白名单内+外同段（同命令）时，白名单
// 外照常 ask 且 Paths 只含未豁免目标；全量豁免（含跨段）才折为放行留痕。
func TestAllowPathsMixedTargets(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`}}

	// 同段双目标（touch 两文件）：deny（R-write deny 化），Paths 只含白名单外。
	v := Analyze("Bash", "touch /e/.zcode_tool/a /e/outside/b", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "R-write" {
		t.Fatalf("混合目标应 ask（2026-11-15 三策）：%v/%s", v.Decision, v.Rule)
	}
	if len(v.Paths) != 1 || v.Paths[0] != "/e/outside/b" {
		t.Fatalf("deny Paths 应只含白名单外目标：%v", v.Paths)
	}
	// 跨段混合：白名单段放行 + 白名单外段 ask。
	v = Analyze("Bash", "rm /e/.zcode_tool/a && rm /e/outside/b", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "R-del" || len(v.Paths) != 1 || v.Paths[0] != "/e/outside/b" {
		t.Fatalf("跨段混合应 ask R-del 且只含白名单外：%v/%s/%v", v.Decision, v.Rule, v.Paths)
	}
	// 同段全量豁免（双目标都在白名单）→ 放行留痕，Paths=两豁免目标。
	v = Analyze("Bash", "touch /e/.zcode_tool/a /e/.zcode_tool/b", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" || len(v.Paths) != 2 {
		t.Fatalf("同段全量豁免应放行留痕（双目标）：%v/%s/%v", v.Decision, v.Rule, v.Paths)
	}
	// 跨段全量豁免（含无命中尾段）→ 放行留痕不丢。
	v = Analyze("Bash", "touch /e/.zcode_tool/a && ls -la", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("跨段全量豁免+尾段无命中应保留放行留痕：%v/%s", v.Decision, v.Rule)
	}
	// 首段变量与白名单目标并存（R1 语义重构，2026-09-18）：锚定前缀空=
	// 升格 deny，压过同段白名单豁免（deny 档优先语义不变）。
	v = Analyze("Bash", "touch /e/.zcode_tool/a $MYVAR/b", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || !strings.Contains(v.Reason, "全路径展开") {
		t.Fatalf("首段变量应升格 deny 压过白名单豁免：%v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
}

// TestAllowPathsOverridesDisabled 内置规则被 overrides 关闭时不产生白名单
// 放行留痕（disabled 规则完全不参与判定，修复轮 ① 语义延续）。
func TestAllowPathsOverridesDisabled(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`},
		BuiltinOverrides: map[string]BuiltinOverride{"R-write": {Enabled: false}}}
	v := Analyze("Write", "", `E:\.zcode_tool\zb.exe`, cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "" {
		t.Fatalf("R-write 关闭后应常规放行（无留痕判定）：%v/%s", v.Decision, v.Rule)
	}
	v = Analyze("Bash", "touch /e/.zcode_tool/x", "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "" {
		t.Fatalf("Bash 面 R-write 关闭同样常规放行：%v/%s", v.Decision, v.Rule)
	}
	// overrides×varhead（R1 评审修复 2026-09-18 守卫固化）：首段变量升格
	// deny 挂在 R-write 命中之上——规则关闭即升格失效，不再 deny
	// （Write/Bash 两面同语义）。
	v = Analyze("Write", "", `$MYDATA/x`, cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "" {
		t.Fatalf("R-write 关闭后首段变量 Write 应常规放行：%v/%s", v.Decision, v.Rule)
	}
	v = Analyze("Bash", `touch $MYVAR/out.log`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "" {
		t.Fatalf("R-write 关闭后首段变量 Bash 应常规放行：%v/%s", v.Decision, v.Rule)
	}
}

// TestAllowPathsRoundTripAndCompat 往返+旧版兼容：条目原样保存读回；
// json.Unmarshal 非严格（未知节静默忽略——已核实的 LoadRules 行为）；
// omitempty 空白名单不写节；原子写无 .tmp 残留（非回归）。
func TestAllowPathsRoundTripAndCompat(t *testing.T) {
	root := t.TempDir()
	in := RulesFile{Version: currentRulesVersion, AllowPaths: []string{`E:\x\`, "~/y"}}
	if err := SaveRules(root, in); err != nil {
		t.Fatalf("SaveRules: %v", err)
	}
	got, err := LoadRules(root)
	if err != nil {
		t.Fatalf("LoadRules: %v", err)
	}
	if !reflect.DeepEqual(got.AllowPaths, in.AllowPaths) {
		t.Fatalf("allow_paths 往返不符：%v want %v", got.AllowPaths, in.AllowPaths)
	}
	// 旧版兼容：新文件含未知节（未来版本键）时 json.Unmarshal 静默忽略，
	// allow_paths 正常读出（核实 LoadRules 未启用 DisallowUnknownFields）。
	manual := `{"version":1,"allow_paths":["E:\\x\\"],"future_section":{"a":1}}`
	if err := os.WriteFile(RulesFilePath(root), []byte(manual), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = LoadRules(root)
	if err != nil {
		t.Fatalf("含未知节应容忍（非严格解析）：%v", err)
	}
	if len(got.AllowPaths) != 1 || got.AllowPaths[0] != `E:\x\` {
		t.Fatalf("未知节不得影响 allow_paths 读出：%v", got.AllowPaths)
	}
	// omitempty：空白名单不写节（降低旧版暴露面）。
	if err := SaveRules(root, RulesFile{Version: currentRulesVersion}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(RulesFilePath(root))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "allow_paths") {
		t.Fatalf("空白名单不应写出 allow_paths 节：%s", b)
	}
	if left, _ := filepath.Glob(RulesFilePath(root) + ".tmp*"); len(left) != 0 {
		t.Fatalf("原子写残留 .tmp：%v", left)
	}
}

// TestAllowPathsVarLiteralPrefixExempt $VAR 锚定前缀判定（R1 语义重构，
// 2026-09-18 用户拍板）：首个未识别 $VAR 之前的字面子串=锚定前缀，归一化
// 后命中 allow_paths/项目根/tempDirs → 豁免留痕放行（含 2026-09-15 白名单
// 字面前缀豁免面，`mv E:/.zcode_tool/zb.exe → zb.exe.locked-$ts` 实况）。
// $VAR 开头（锚定前缀空）升格 deny；白名单外/边界外锚定=项目外普通区域
// 正常 ask。项目根前缀+$VAR 归 allow 系 #180「恒 unverifiable ask」守卫
// 反转（决策推翻记录见计划文件「反馈轮 R1」）。
func TestAllowPathsVarLiteralPrefixExempt(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	rf := RulesFile{AllowPaths: []string{`E:\.zcode_tool\`, `E:\.zcode_data\`}}

	// 实况形态：工具目录内 $ts 后缀目标（touch）→ 放行留痕，Paths 含原路径。
	v := Analyze("Bash", `touch "/e/.zcode_tool/zb.exe.locked-$ts"`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("白名单前缀+$ts 应放行留痕，得 %v/%s", v.Decision, v.Rule)
	}
	if len(v.Paths) != 1 || v.Paths[0] != "/e/.zcode_tool/zb.exe.locked-$ts" {
		t.Fatalf("豁免留痕 Paths 应为原路径：%v", v.Paths)
	}
	// 实况 mv 双端（源字面+目标 $ts 后缀）同折放行留痕。2026-11-23 起 mv
	// 源端同时计入删除面（移走=原位置删除），R-del 先于 R-write 命中——
	// 白名单双端均豁免时仍为放行留痕，规则 id 取首个命中的 R-del。
	v = Analyze("Bash", `mv "E:/.zcode_tool/zb.exe" "E:/.zcode_tool/zb.exe.locked-$ts"`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || (v.Rule != "R-write" && v.Rule != "R-del") {
		t.Fatalf("mv 白名单双端（含 $ts）应放行留痕，得 %v/%s", v.Decision, v.Rule)
	}
	// 重定向目标同面：R-redirect-src 变量分支与字面同构（R1 评审修复
	// 2026-09-18）——锚定白名单不进源码 deny 面，非源码/源码后缀都按
	// 锚定豁免放行留痕（源码后缀不再尾段无条件 deny；同构断言另见
	// guard_test TestRedirectSrcVarAnchorIsomorphism）。
	v = Analyze("Bash", `echo x > /e/.zcode_tool/t-$n.exe`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("白名单前缀重定向（非源码后缀）应放行留痕，得 %v/%s", v.Decision, v.Rule)
	}
	v = Analyze("Bash", `echo x > /e/.zcode_tool/t-$n.go`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" {
		t.Fatalf("白名单前缀+变量+源码后缀应按锚定豁免放行留痕：%v/%s", v.Decision, v.Rule)
	}
	// Write 工具面同口径。
	v = Analyze("Write", "", `E:\.zcode_tool\zb.exe.locked-$ts`, cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" || len(v.Paths) != 1 {
		t.Fatalf("Write 白名单前缀 $VAR 应放行留痕：%+v", v)
	}

	// $VAR 开头（锚定前缀空）：升格 deny+全路径展开指引（白名单同伴目标
	// 不改变该判定；与上方 TestAllowPathsMixedTargets 尾例同形态双保险）。
	v = Analyze("Bash", `touch "/e/.zcode_tool/a" $MYVAR/b`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || !strings.Contains(v.Reason, "全路径展开") {
		t.Fatalf("$VAR 开头应升格 deny：%v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 锚定前缀白名单外=项目外普通区域：既有 R-del 正常 ask（常规文案）。
	v = Analyze("Bash", `rm -rf /e/other/$x`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "R-del" || strings.Contains(v.Reason, "无法静态核验") ||
		!strings.Contains(v.Reason, "项目外文件删除") {
		t.Fatalf("白名单外锚定应正常 ask：%v/%s/%q", v.Decision, v.Rule, v.Reason)
	}
	// 分隔符边界：tool-hack 前缀不命中白名单条目（致命项 3 延伸）——锚定
	// 白名单边界外=项目外普通区域，按既有 R-del 常规项目外 ask。
	v = Analyze("Bash", `rm -rf /e/.zcode_tool-hack/x-$n`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAsk || v.Rule != "R-del" {
		t.Fatalf("白名单边界外锚定应按项目外常规 ask：%v/%s", v.Decision, v.Rule)
	}
	// 项目根前缀+$VAR（R1 守卫反转，2026-09-18 拍板推翻 #180 保守项）：
	// 锚定前缀字面在项目内 → 放行留痕（尾缀变量不改变锚定归属）；重定向
	// 面源码后缀除外——R1 收尾补洞后由 R-redirect-src 尾段后缀判定直接
	// deny（#180 源码保护优先于锚定放行，两轴正交）。
	v = Analyze("Bash", `echo x > F:/proj/x-$n.txt`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionAllow || v.Rule != "R-write" || len(v.Paths) != 1 || v.Paths[0] != "F:/proj/x-$n.txt" {
		t.Fatalf("项目根 $VAR 目标应放行留痕：%v/%s/%v", v.Decision, v.Rule, v.Paths)
	}
	v = Analyze("Bash", `echo x > F:/proj/x-$n.go`, "", cwd, root, temps, protects, rf)
	if v.Decision != DecisionDeny || v.Rule != "R-redirect-src" {
		t.Fatalf("项目根 $VAR+源码后缀重定向应尾段判定 deny：%v/%s", v.Decision, v.Rule)
	}
}

// TestAllowPathsRedirPrefixEntry 重定向前缀条目（2026-10-30 用户反馈
// 「2>/dev/null 无法加入白名单」「1>/dev/null 这种应该很多」）：判定面目标
// 恒为操作符剥离后的裸路径，条目带前缀则永不匹配——录入侧按语义目标登记，
// 判定侧同口径兜历史数据，无文件目标的形态显式拒收。
func TestAllowPathsRedirPrefixEntry(t *testing.T) {
	cases := []struct {
		entry    string
		wantCore string
		wantForm RedirForm
	}{
		// —— 写族：剥前缀后按路径登记（fd 数字/流标记/操作符变体全覆盖） ——
		{"2>/dev/null", "/dev/null", FormWriteRedir},
		{"1>/dev/null", "/dev/null", FormWriteRedir},
		{">/dev/null", "/dev/null", FormWriteRedir},
		{"3>/tmp/x", "/tmp/x", FormWriteRedir},
		{"12>>/tmp/a.log", "/tmp/a.log", FormWriteRedir},
		{"2> /tmp/x", "/tmp/x", FormWriteRedir},
		{"2>|/tmp/x", "/tmp/x", FormWriteRedir},       // bash noclobber 强制覆盖
		{">|/tmp/x", "/tmp/x", FormWriteRedir},        //
		{"<>/tmp/x", "/tmp/x", FormWriteRedir},        // 读写打开，有写面
		{"&>/dev/null", "/dev/null", FormWriteRedir},  // stdout+stderr 合并
		{"&>>/dev/null", "/dev/null", FormWriteRedir}, //
		{"*>/dev/null", "/dev/null", FormWriteRedir},  // PowerShell 所有流
		{"{fd}>/tmp/x", "/tmp/x", FormWriteRedir},     // bash 动态 fd
		{"2>nul", "nul", FormWriteRedir},              // cmd 空设备
		{"2>/e/dir/", "/e/dir/", FormWriteRedir},      // 目录尾斜杠语义保留
		// —— 无文件目标：拒收（不静默收下） ——
		{"2>&1", "2>&1", FormFdDup},
		{">&2", ">&2", FormFdDup},
		{"2>&-", "2>&-", FormFdDup},
		{"2>", "2>", FormFdDup},
		{"</tmp/x", "</tmp/x", FormInputRedir},
		{"<<EOF", "<<EOF", FormInputRedir},
		{"<<<x", "<<<x", FormInputRedir},
		{"|", "|", FormNotPath},
		{"|&", "|&", FormNotPath},
		{"&", "&", FormNotPath},
		// —— 纯路径：原样（含 glob 字面，不得误判流标记） ——
		{"/dev/null", "/dev/null", FormPlain},
		{`E:\.zcode_tool\`, `E:\.zcode_tool\`, FormPlain},
		{"nul", "nul", FormPlain},
		{"/tmp/*", "/tmp/*", FormPlain},
	}
	for _, tc := range cases {
		core, form := ParseAllowEntry(tc.entry)
		if core != tc.wantCore || form != tc.wantForm {
			t.Fatalf("ParseAllowEntry(%q) = (%q,%v) want (%q,%v)", tc.entry, core, form, tc.wantCore, tc.wantForm)
		}
	}

	root, cwd, temps, protects := guardEnv(t)
	// 判定面：全族带前缀条目与裸路径条目同权（历史数据无需迁移）。
	for _, entry := range []string{
		"/dev/null", "2>/dev/null", "1>/dev/null", ">/dev/null", "2> /dev/null",
		"&>/dev/null", "&>>/dev/null", "*>/dev/null", ">|/dev/null", "<>/dev/null",
	} {
		rf := RulesFile{AllowPaths: []string{entry}}
		if !rf.AllowMatch("/dev/null", root, nil) {
			t.Fatalf("条目 %q 应命中目标 /dev/null", entry)
		}
	}
	// 目录条目（剥前缀后仍按分隔符边界匹配）。
	for _, entry := range []string{"2>/e/outside/", "&>/e/outside/", ">|/e/outside/"} {
		rfDir := RulesFile{AllowPaths: []string{entry}}
		if !rfDir.AllowMatch("/e/outside/x.log", root, nil) {
			t.Fatalf("目录条目 %q 应命中 /e/outside/x.log", entry)
		}
		// 红线：剥前缀不放大拦截面——分隔符边界外不命中。
		if rfDir.AllowMatch("/e/outside-hack/x.log", root, nil) {
			t.Fatalf("条目 %q 不得命中 /e/outside-hack/", entry)
		}
	}
	// 脏条目（无文件目标形态）不参与匹配：fail-closed，绝不放宽拦截面。
	for _, entry := range []string{"2>&1", "</tmp/x", "<<EOF", "|"} {
		rfDirty := RulesFile{AllowPaths: []string{entry}}
		for _, target := range []string{"/dev/null", "1", "/tmp/x", "/e/outside/x"} {
			if rfDirty.AllowMatch(target, root, nil) {
				t.Fatalf("脏条目 %q 不得命中目标 %q", entry, target)
			}
		}
	}
	// 端到端：空设备条目与内置放行并存（幂等）。
	v := Analyze("Bash", `echo x > /dev/null`, "", cwd, root, temps, protects, RulesFile{AllowPaths: []string{"2>/dev/null"}})
	if v.Decision != DecisionAllow {
		t.Fatalf("空设备目标应放行：%v/%s", v.Decision, v.Rule)
	}
}

// TestAllowPathsVarDotDot M1 ⑧：allow_paths 锚定×变量+字面 .. 形态（此前
// 零覆盖）。白名单锚定只保护「变量替换自己那一段」，锚定段之后的字面向上
// 一级（含 ${X:-..} 默认值与 ..$Y 粘连）不得经白名单放行（2026-12-16 拍板
// 收紧 + 2026-12-18 M1 ②④扩展）；正常变量锚定放行回归。
func TestAllowPathsVarDotDot(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	// 用非保护目录条目（E:\sandbox 不在 ProtectDirs）隔离 tail 判定面：
	// 保护名单命中会先行折 deny，盖不住 tail 语义的可观测差异。
	rf := RulesFile{AllowPaths: []string{`E:\sandbox\`}}
	cases := []struct {
		name    string
		tool    string
		command string
		file    string
		want    Decision
	}{
		{"白名单锚定+正常变量放行回归", "Bash", `touch E:\sandbox\$n\run.log`, "", DecisionAllow},
		{"白名单锚定+变量后字面 .. 不放行", "Bash", `touch E:\sandbox\$n\..\x`, "", DecisionAsk},
		{"白名单锚定+变量后 ..$Y 粘连不放行", "Bash", `touch E:\sandbox\$n\..\$Y`, "", DecisionAsk},
		{"白名单锚定+${X:-..} 默认值不放行", "Bash", `touch E:\sandbox\${X:-..}`, "", DecisionAsk},
		{"Write 面白名单锚定+字面 .. 不放行", "Write", "", `E:\sandbox\$d\..\x.txt`, DecisionAsk},
		{"Write 面白名单锚定正常变量放行回归", "Write", "", `E:\sandbox\$d\out.txt`, DecisionAllow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze(tc.tool, tc.command, tc.file, cwd, root, temps, protects, rf)
			if v.Decision != tc.want {
				t.Fatalf("得 %v/%s/%q，want %v", v.Decision, v.Rule, v.Reason, tc.want)
			}
		})
	}
}
