// matcher_ro_test.go：PreToolUse 围栏 matcher 负向排除只读工具（2026-11-26
// 批次 E）——常量编译与工具名匹配矩阵、install 假根 e2e（旧 .* 原位归位/
// 无双注册/重装幂等）、doctor「围栏 matcher」三态与「matcher 对账」SKIP/
// PASS/漂移 FAIL、auditMatcherNames 纯函数。零真实环境（假根+临时 sqlite）。
package cliops

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGuardMatcherMatrix：常量自证通过；skip 语义（matcherSkips，从名单
// 推导、禁用 regexp 判定）——名单 11 名 skip（=不孵化 guard），小写/前后缀
// 变体与设防名全设防（锚定+大小写敏感语义=名单成员判定）；形态校验拒绝
// 被篡改的常量；独立 oracle 锁定定案字面量。
func TestGuardMatcherMatrix(t *testing.T) {
	if err := verifyGuardMatcher(); err != nil {
		t.Fatalf("guardMatcher 自证失败: %v", err)
	}
	for _, n := range GuardMatcherExclusions {
		if !matcherSkips(n) {
			t.Fatalf("名单内 %q 应 skip（=不孵化 guard 进程）", n)
		}
		lower := strings.ToUpper(n) // 对大小写敏感：换成另一大小写形态即应设防
		if lower == n {
			lower = strings.ToLower(n)
		}
		if matcherSkips(lower) {
			t.Fatalf("大小写变体 %q 应设防（matcher 对工具名大小写敏感）", lower)
		}
		if matcherSkips(n+"X") || matcherSkips("X"+n) {
			t.Fatalf("前后缀变体 %q/%q 应设防（排除必须全名锚定）", n+"X", "X"+n)
		}
	}
	mustGuard := []string{
		"Bash", "Write", "Edit", "ApplyPatch", "Agent", "Task", // 三拦截器面+别名
		"mcp__demo__read", "OffPeakCreate", "TodoWrite", "ZbFutureTool", // MCP/未知新工具
		"mcp__zb__grepx", "mcp__zb__Grep", "mcp__zb__grep2", // 名单项的小写/前后缀变体恒设防
	}
	for _, n := range mustGuard {
		if matcherSkips(n) {
			t.Fatalf("设防名 %q 不应 skip（mcp__*/未知工具默认设防）", n)
		}
	}
	// 形态校验负例：拒绝被篡改的常量（异构漂移/括号不平衡/元字符注入）。
	for _, bad := range []string{
		`.*`,                       // 旧版全匹配（形态不符）
		`(?!(?:Read)$`,             // 括号不平衡（壳缺失）
		`^(?!(?:Read|Glob(|...)$)`, // 名单项含正则元字符（注入面）
		`^(?!(?:Read|Glob)$)`,      // 同构但名单与官方漂移
	} {
		if err := verifyGuardMatcherShape(bad); err == nil {
			t.Fatalf("形态校验应拒绝篡改值 %q", bad)
		}
	}
	// 独立 oracle：任务书定案形态逐字符比对。verifyGuardMatcherShape 的
	// 重构断言与常量共用壳常量，对壳本身的笔误是盲区（suffix 漏末位括号
	// 实测双双同错）——此处用外部定案值兜底。
	golden := "^(?!(?:Read|Glob|Grep|WebFetch|WebSearch|TodoRead|mcp__zb__grep|mcp__zb__glob|EnterPlanMode|ExitPlanMode|AskUserQuestion)$)"
	if guardMatcher != golden {
		t.Fatalf("guardMatcher 与定案形态不符:\n常量=%s\n定案=%s", guardMatcher, golden)
	}
}

// seedDotStarConfig 写入旧版全匹配（.*）形态的 PreToolUse 注册（模拟升级
// 前遗留），返回 config 路径。路径 ToSlash：JSON 串里 Windows 反斜杠是非法
// 转义（同 seedOldMatcherConfig 先例）。
func seedDotStarConfig(t *testing.T, home, exe, data string) string {
	t.Helper()
	exe, data = filepath.ToSlash(exe), filepath.ToSlash(data)
	raw := `{
  "hooks": {"enabled": true, "timeoutMs": 5000, "events": {"PreToolUse": [
    {"matcher": ".*", "hooks": [
      {"type": "process", "command": "` + exe + `", "args": ["guard", "--data", "` + data + `"], "timeoutMs": 5000}
    ]}
  ]}}
}`
	path := ConfigPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestInstallMatcherReadonlyUpgrade：旧 .* 遗留 → 新 install 原位归位负向
// matcher（updated），单组单条目无双注册，写入值与常量逐字符一致；幂等
// 重跑 exists 且组数不增。
func TestInstallMatcherReadonlyUpgrade(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-ro")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedDotStarConfig(t, home, exe, data)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseState != "updated" {
		t.Fatalf("旧 .* 应原位更新（updated），得 %s", rep.PreToolUseState)
	}
	cfg := loadJSON(t, path)
	groups := preToolUseGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("升级后应恰 1 组（无双注册），得 %d", len(groups))
	}
	g := groups[0].(map[string]any)
	if g["matcher"] != guardMatcher {
		t.Fatalf("matcher 应逐字符等于常量 %q，得 %v", guardMatcher, g["matcher"])
	}
	if hs := g["hooks"].([]any); len(hs) != 1 {
		t.Fatalf("本 exe 条目应恰 1 个，得 %d", len(hs))
	}

	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseState != "exists" {
		t.Fatalf("幂等重跑期望 exists，得 %s", rep.PreToolUseState)
	}
	cfg = loadJSON(t, path)
	if got := len(preToolUseGroupsOf(t, cfg)); got != 1 {
		t.Fatalf("幂等重跑后组数=%d（期望仍 1）", got)
	}
}

// mutatePreToolUseMatcher 把 config 中首个含 hook 条目的 PreToolUse 组的
// matcher 改为指定值（模拟旧版写入/手工漂移）。
func mutatePreToolUseMatcher(t *testing.T, cfg map[string]any, matcher string) {
	t.Helper()
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	for _, g := range events["PreToolUse"].([]any) {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		if hs := gm["hooks"].([]any); len(hs) > 0 {
			gm["matcher"] = matcher
			return
		}
	}
	t.Fatal("未找到含 hook 条目的 PreToolUse 组")
}

// saveJSON 写回 config（模拟外部改写）。
func saveJSON(t *testing.T, path string, cfg map[string]any) {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDoctorGuardMatcher：假根三态——未 install SKIP／install 后 PASS／
// matcher 漂移 FAIL／非法正则 FAIL；「matcher 对账」db 缺失 SKIP。
func TestDoctorGuardMatcher(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-doctor")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")

	// ① 未 install：围栏 matcher SKIP（无注册可对账），对账 SKIP（db 缺）。
	rep := Doctor(home, data, exe)
	if it := findItem(rep, "围栏 matcher"); it == nil || it.Status != StatusSkip {
		t.Fatalf("未 install 应 SKIP: %+v", it)
	}
	if it := findItem(rep, "matcher 对账"); it == nil || it.Status != StatusSkip {
		t.Fatalf("db 缺失应 SKIP（fail-open）: %+v", it)
	}

	// ② 合法 install：围栏 matcher PASS（detail 含排除名单数 9）。
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	rep = Doctor(home, data, exe)
	it := findItem(rep, "围栏 matcher")
	if it == nil || it.Status != StatusPass {
		t.Fatalf("install 后应 PASS: %+v", it)
	}
	if !strings.Contains(it.Detail, fmt.Sprintf("排除只读工具 %d 名", len(GuardMatcherExclusions))) {
		t.Fatalf("PASS detail 应含排除名单数: %+v", it)
	}

	// ③ 漂移 FAIL：手工把 matcher 改回 .*（模拟旧版写入；Go 可编译=合法
	// 形态但与常量漂移）。
	cfg := loadJSON(t, ConfigPath(home))
	mutatePreToolUseMatcher(t, cfg, ".*")
	saveJSON(t, ConfigPath(home), cfg)
	rep = Doctor(home, data, exe)
	it = findItem(rep, "围栏 matcher")
	if it == nil || it.Status != StatusFail || !strings.Contains(it.Detail, "漂移") {
		t.Fatalf("matcher 漂移应 FAIL: %+v", it)
	}

	// ④ 非法正则 FAIL：matcher 设为未闭合括号（Go 编不了+剥壳失败=疑似
	// 非法，引擎静默永不匹配=围栏全瞎）。
	cfg = loadJSON(t, ConfigPath(home))
	mutatePreToolUseMatcher(t, cfg, "(?!(?:Read)$")
	saveJSON(t, ConfigPath(home), cfg)
	rep = Doctor(home, data, exe)
	it = findItem(rep, "围栏 matcher")
	if it == nil || it.Status != StatusFail || !strings.Contains(it.Detail, "围栏全瞎") {
		t.Fatalf("非法正则应 FAIL: %+v", it)
	}
}

// TestAuditMatcherNames：纯函数两态——正常（命中降序+未覆盖空集）与漂移
// 形态（matcher 排除面>名单 → 未覆盖非空）。
func TestAuditMatcherNames(t *testing.T) {
	official := officialExclusionSet()
	usage := map[string]int{"Read": 11005, "WebSearch": 326, "AskUserQuestion": 49,
		"Bash": 33085, "mcp__zb__run_script": 2230}
	skipped, uncovered := auditMatcherNames(usage, official, official)
	if len(uncovered) != 0 {
		t.Fatalf("matcher==常量时未覆盖应空集: %v", uncovered)
	}
	if len(skipped) != 3 || skipped[0] != "Read" {
		t.Fatalf("命中应按次数降序: %v", skipped)
	}
	// 漂移形态：matcher 排除 Read+GlobX（排除面>名单），GlobX 不在官方名单
	//（官方名单本身含 Glob，不能作漂移例——必须构造「跳过∧不在官方名单」）。
	validDrift := matcherValidExclusions("^(?!(?:Read|GlobX)$)")
	_, uncovered2 := auditMatcherNames(map[string]int{"GlobX": 5, "Read": 2, "Bash": 1}, official, validDrift)
	if len(uncovered2) != 1 || uncovered2[0] != "GlobX" {
		t.Fatalf("排除面>名单应报未覆盖: %v", uncovered2)
	}
	// matcherValidExclusions 保守形态：旧版 .* 与异构值 → 空集（无跳过）。
	if got := matcherValidExclusions(".*"); len(got) != 0 {
		t.Fatalf("异构 matcher 有效排除集应空: %v", got)
	}
	if got := matcherValidExclusions("(?!(?:Read)$"); len(got) != 0 {
		t.Fatalf("非法 matcher 有效排除集应空: %v", got)
	}
}

// TestDoctorMatcherAuditWithDB：假根造 ZCode db（tool_usage 表），「matcher
// 对账」PASS 且命中分布含名单名、未覆盖=0。
func TestDoctorMatcherAuditWithDB(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-audit")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE tool_usage (tool_name TEXT)`); err != nil {
		t.Fatal(err)
	}
	seed := []string{"Read", "Read", "Read", "Bash", "Bash", "mcp__zb__run_exec"}
	for _, name := range seed {
		if _, err := db.Exec(`INSERT INTO tool_usage (tool_name) VALUES (?)`, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	rep := Doctor(home, data, exe)
	it := findItem(rep, "matcher 对账")
	if it == nil || it.Status != StatusPass {
		t.Fatalf("有 db 应 PASS: %+v", it)
	}
	if !strings.Contains(it.Detail, "Read×3") || !strings.Contains(it.Detail, "未覆盖=0") {
		t.Fatalf("PASS detail 应含命中分布与未覆盖=0: %+v", it)
	}
}
