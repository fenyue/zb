// install_hint_test.go：PostToolUse 恰时注入 hook 注册面（A8）——install
// 第三条目（matcher/args 形态/幂等）、uninstall 移除、doctor 第 7 项双注册
// 检查（PreToolUse guard + PostToolUse hint 都 PASS 才 PASS）。
package cliops

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/guard"
)

// postToolUseGroupsOf 取 events.PostToolUse 组数组。
func postToolUseGroupsOf(t *testing.T, cfg map[string]any) []any {
	t.Helper()
	hooks := cfg["hooks"].(map[string]any)
	events := hooks["events"].(map[string]any)
	g, ok := events["PostToolUse"].([]any)
	if !ok {
		t.Fatalf("PostToolUse 非数组: %v", events["PostToolUse"])
	}
	return g
}

func TestInstallPostToolUseMerged(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-hint")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedConfig(t, home)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseState != "registered" {
		t.Fatalf("首次 install PostToolUse 期望 registered，得 %s", rep.PostToolUseState)
	}
	cfg := loadJSON(t, path)
	groups := postToolUseGroupsOf(t, cfg)
	// 2026-11-02 起 hint+steer+stale 三挂点并入单条目（后并入双派/敏感面源），恰 1 组。
	if len(groups) != 1 {
		t.Fatalf("PostToolUse 合并后应单组，得 %d", len(groups))
	}
	g, ok := groups[0].(map[string]any)
	if !ok {
		t.Fatalf("组形态非法: %v", groups[0])
	}
	if _, has := g["matcher"]; has {
		t.Fatalf("posttool 条目应无 matcher（全工具触发，内部自判命中），得 %v", g["matcher"])
	}
	hm := g["hooks"].([]any)[0].(map[string]any)
	if hm["command"] != exe || hm["type"] != "process" || hm["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("PostToolUse hook 形态不符: %v", hm)
	}
	args := hm["args"].([]any)
	if len(args) != 3 || args[0] != "posttool" || args[1] != "--data" || args[2] != data {
		t.Fatalf("posttool hook args 不符: %v", args)
	}

	// 幂等重跑：exists 且组数不增（已是 posttool 形态的条目不被清重建）。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseState != "exists" || rep.PostToolUseLegacyRemoved != 0 {
		t.Fatalf("幂等重跑期望 exists+零清理，得 state=%s removed=%d",
			rep.PostToolUseState, rep.PostToolUseLegacyRemoved)
	}
	cfg = loadJSON(t, path)
	if got := len(postToolUseGroupsOf(t, cfg)); got != 1 {
		t.Fatalf("幂等重跑后 PostToolUse 组数=%d（期望仍 1）", got)
	}

	// 判据函数：双注册均识别。
	if !PostToolUseRegistered(cfg, exe) || !PreToolUseRegistered(cfg, exe) {
		t.Fatal("install 后双注册判据应均 true")
	}

	// Uninstall：PostToolUse 清除。
	urep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.PostToolUseRemoved || !urep.PreToolUseRemoved {
		t.Fatalf("uninstall 应移除双围栏注册: %+v", urep)
	}
	cfg = loadJSON(t, path)
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	if _, still := events["PostToolUse"]; still {
		t.Fatalf("PostToolUse 删空应移除事件键，得 %v", events["PostToolUse"])
	}
}

// TestDoctorGuardDualRegistration：doctor 第 7 项双注册——全注册 PASS；
// 手删 PostToolUse 键后该项 FAIL 且文案点名 hint 侧（安全设施静默失效
// 自查，A8 设计定稿 5）。
func TestDoctorGuardDualRegistration(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-doc7")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	// 全注册：第 7 项 PASS 且文案含双事件。
	rep := Doctor(home, data, exe)
	item := rep.Items[findDoctorItem(t, rep, "围栏注册")]
	if item.Status != StatusPass ||
		!strings.Contains(item.Detail, "PreToolUse") || !strings.Contains(item.Detail, "PostToolUse") {
		t.Fatalf("全注册第 7 项应 PASS 且文案含双事件: %+v", item)
	}
	// 手删 PostToolUse 注册：第 7 项 FAIL 文案点名 hint 侧。
	cfg := loadJSON(t, ConfigPath(home))
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	delete(events, "PostToolUse")
	writeConfig(t, home, cfg)
	rep = Doctor(home, data, exe)
	item = rep.Items[findDoctorItem(t, rep, "围栏注册")]
	if item.Status != StatusFail || !strings.Contains(item.Detail, "PostToolUse") {
		t.Fatalf("缺 PostToolUse 应 FAIL 且点名 hint 侧: %+v", item)
	}
	// 手删 PreToolUse（只留 PostToolUse）：FAIL 点名 guard 侧。
	cfg = loadJSON(t, ConfigPath(home))
	events = cfg["hooks"].(map[string]any)["events"].(map[string]any)
	delete(events, "PreToolUse")
	writeConfig(t, home, cfg)
	rep = Doctor(home, data, exe)
	item = rep.Items[findDoctorItem(t, rep, "围栏注册")]
	if item.Status != StatusFail || !strings.Contains(item.Detail, "PreToolUse") {
		t.Fatalf("缺 PreToolUse 应 FAIL 且点名 guard 侧: %+v", item)
	}
}

func findDoctorItem(t *testing.T, rep *DoctorReport, name string) int {
	t.Helper()
	for i, it := range rep.Items {
		if it.Name == name {
			return i
		}
	}
	t.Fatalf("doctor 项 %q 不存在: %+v", name, rep.Items)
	return -1
}

// TestInstallSeedsHints：装机种子落地（修复轮 2）——数据根无
// guard-rules.json 时 install 写入含全部种子的骨架；文件已存在且种子全量
// 在场 → 差集空不写盘（字节级/mtime 不变。原"零触碰"断言演进点：物理
// 删除的种子升级会复活=按 ID 差集文档化语义，见 TestInstallBackfillsHints）。
func TestInstallSeedsHints(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-seed")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	dataRoot := filepath.Dir(data)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.HintsSeeded {
		t.Fatal("首装应写种子骨架（HintsSeeded=true）")
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatalf("装后骨架应可读: %v", err)
	}
	want := guard.SeedHints()
	if len(rf.Hints) != len(want) {
		t.Fatalf("骨架应含 %d 条种子 hints，得 %d", len(want), len(rf.Hints))
	}
	byID := map[string]guard.Hint{}
	for _, h := range rf.Hints {
		byID[h.ID] = h
	}
	for _, w := range want {
		got, ok := byID[w.ID]
		if !ok || got.Signature != w.Signature || got.Context != w.Context || !got.Enabled {
			t.Fatalf("种子 %s 不符: %+v（want %+v）", w.ID, got, w)
		}
	}
	if len(rf.UserRules) != 0 {
		t.Fatalf("骨架 user_rules 应空: %+v", rf.UserRules)
	}

	// 二次 install（演进点）：文件已存在且种子全量在场=差集空 → 不写盘。
	// 字节级+mtime 双断言：内容相同不足以证明没写（同内容覆写字节不变，
	// mtime 必变——双证据钉死零写副作用）。
	before, err := os.ReadFile(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HintsSeeded {
		t.Fatal("文件已存在时不应再注入种子")
	}
	if len(rep.HintsBackfilled) != 0 {
		t.Fatalf("全量在场不应补种，得 %v", rep.HintsBackfilled)
	}
	after, err := os.ReadFile(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("差集空应字节级零触碰")
	}
	if !st2.ModTime().Equal(st.ModTime()) {
		t.Fatalf("差集空不得写盘（mtime %v → %v）", st.ModTime(), st2.ModTime())
	}
}

// TestInstallBackfillsHints：升级幂等补种三态——①旧版文件（缺 H-006）
// 按 ID 差集补齐且用户自定义 hint 条目与 deny 用户规则原样保留；
// ②用户 disable（Enabled=false）H-006 → ID 在场不补不复活不重复；
// ③坏文件（非法 JSON）→ LoadRules 出错 fail-open 不阻断 install 也不
// 覆盖坏文件（CLI 写路径拒覆盖语义）。
func TestInstallBackfillsHints(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-backfill")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	dataRoot := filepath.Dir(data)

	// 旧版形态：缺最后一条种子的旧种子集 + 用户自定义 hint + 用户 deny 规则。
	seeds := guard.SeedHints()
	custom := guard.Hint{ID: "H-900", Signature: "custom-sig", Context: "用户自定义", Enabled: true}
	deny := guard.UserRule{ID: "U-001", Kind: guard.RuleKindDeny, Tool: guard.RuleToolBash,
		Pattern: `rsync\s+--delete`, Reason: "人工确认", Enabled: true, Source: guard.RuleSourceManual}
	old := guard.RulesFile{Version: 1, UserRules: []guard.UserRule{deny},
		Hints: append(append([]guard.Hint{}, seeds[:len(seeds)-1]...), custom)}
	if err := guard.SaveRules(dataRoot, old); err != nil {
		t.Fatal(err)
	}

	// ①缺最后新增种子（H-011 命令面增量分层）→ 补齐；自定义条目与用户规则保留。
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HintsSeeded || len(rep.HintsBackfilled) != 1 || rep.HintsBackfilled[0] != "H-011" {
		t.Fatalf("应按 ID 补种 H-011，得 seeded=%v backfilled=%v", rep.HintsSeeded, rep.HintsBackfilled)
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]guard.Hint{}
	for _, h := range rf.Hints {
		byID[h.ID] = h
		if h.ID == "H-011" {
			if !h.Enabled || h.Tool != "" || h.On != guard.HintOnCommand {
				t.Fatalf("补进的 H-011 应启用且为命令面(Tool 空、On=command): %+v", h)
			}
		}
	}
	if _, ok := byID["H-900"]; !ok {
		t.Fatal("用户自定义 hint 条目应保留")
	}
	if len(rf.UserRules) != 1 || rf.UserRules[0].ID != "U-001" || !rf.UserRules[0].Enabled {
		t.Fatalf("用户 deny 规则应原样保留: %+v", rf.UserRules)
	}
	for _, s := range seeds {
		if _, ok := byID[s.ID]; !ok {
			t.Fatalf("补种后种子 %s 应在场", s.ID)
		}
	}

	// ②disable 态：H-006 Enabled=false → ID 在场即不补不复活不重复。
	for i := range rf.Hints {
		if rf.Hints[i].ID == "H-006" {
			rf.Hints[i].Enabled = false
		}
	}
	if err := guard.SaveRules(dataRoot, rf); err != nil {
		t.Fatal(err)
	}
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.HintsBackfilled) != 0 {
		t.Fatalf("disable 态不应复活，得 %v", rep.HintsBackfilled)
	}
	rf2, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	count, enabled := 0, 0
	for _, h := range rf2.Hints {
		if h.ID == "H-006" {
			count++
			if h.Enabled {
				enabled++
			}
		}
	}
	if count != 1 || enabled != 0 {
		t.Fatalf("H-006 应恰 1 条且保持 disable（count=%d enabled=%d）", count, enabled)
	}

	// ③坏文件 fail-open：install 不报错、不覆盖坏文件。
	bad := []byte("{not json")
	if err := os.WriteFile(guard.RulesFilePath(dataRoot), bad, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(home, exe, data); err != nil {
		t.Fatalf("坏文件应 fail-open 不阻断 install: %v", err)
	}
	got, err := os.ReadFile(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bad) {
		t.Fatalf("坏文件不得被补种路径覆盖: %q", got)
	}
}

// TestInstallUpgradesStaleHints：签名升级语义（2026-09-22）——已存在且
// enabled 的种子条目旧版签名漂移 → 以代码种子为准原位升级；disable 态与
// 自定义条目不动；升级幂等（二次 install 报告空）。
// 背景：2026-09-21 污染事故把中间版 H-006 提前种进数据根，按 ID 差集的
// 补种永不自愈（docker compose -f x.yml up 等 9 类命令漏提示）。
func TestInstallUpgradesStaleHints(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-upgrade")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	dataRoot := filepath.Dir(data)

	// 污染残留形态：11 条全在场（新增种子需同步本清单），H-006 是中间版
	// 旧签名（enabled），H-005 被用户 disable 且 context 漂移（不得被升级改写），
	// 另有自定义 H-900。
	seeds := guard.SeedHints()
	byID := make(map[string]guard.Hint, len(seeds))
	for _, s := range seeds {
		byID[s.ID] = s
	}
	staleH6 := byID["H-006"]
	staleH6.Signature = `(?i)\bdocker(\s+container)?\s+(run|start)\b|\bdocker\s+compose\s+up\b|\bdocker-compose\s+up\b|\butmctl\s+start\b|\bprlctl\s+start\b|\bvboxmanage\s+startvm\b|\bqemu-system`
	disabledH5 := byID["H-005"]
	disabledH5.Enabled = false
	disabledH5.Context = "用户改写过的旧文案"
	custom := guard.Hint{ID: "H-900", Signature: "custom-sig", Context: "用户自定义", Enabled: true}
	old := guard.RulesFile{Version: 1,
		Hints: []guard.Hint{byID["H-001"], byID["H-002"], byID["H-003"], byID["H-004"], disabledH5, staleH6, byID["H-007"], byID["H-008"], byID["H-009"], byID["H-010"], byID["H-011"], custom}}
	if err := guard.SaveRules(dataRoot, old); err != nil {
		t.Fatal(err)
	}

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HintsSeeded || len(rep.HintsBackfilled) != 0 {
		t.Fatalf("全量在场不应补种，得 seeded=%v backfilled=%v", rep.HintsSeeded, rep.HintsBackfilled)
	}
	if len(rep.HintsUpgraded) != 1 || rep.HintsUpgraded[0] != "H-006" {
		t.Fatalf("应只升级 H-006，得 upgraded=%v", rep.HintsUpgraded)
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rf.Hints {
		switch h.ID {
		case "H-006":
			if h.Signature != byID["H-006"].Signature || h.Context != byID["H-006"].Context || h.On != byID["H-006"].On {
				t.Fatalf("H-006 应为种子终版，得 signature=%s", h.Signature)
			}
		case "H-005":
			if h.Enabled || h.Context != "用户改写过的旧文案" {
				t.Fatalf("disable 态不得升级改写，得 %+v", h)
			}
		}
	}
	if len(rf.Hints) != len(seeds)+1 || rf.Hints[len(seeds)].ID != "H-900" {
		t.Fatalf("条目数与顺序应保持（升级原位、自定义保留），得 %d 条", len(rf.Hints))
	}

	// 幂等：升级后再跑一次 install，三报告位全空（字节级零触碰）。
	rep2, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.HintsSeeded || len(rep2.HintsBackfilled) != 0 || len(rep2.HintsUpgraded) != 0 {
		t.Fatalf("二次 install 应零触碰，得 seeded=%v backfilled=%v upgraded=%v",
			rep2.HintsSeeded, rep2.HintsBackfilled, rep2.HintsUpgraded)
	}
}

// TestInstallUpgradesToolGateMigration：P0 修复的旧机迁移面（2026-09-29
// reviewer 打回）——存量文件六条响应面种子 Tool=""（修复前形态）→ install
// 经 StaleSeedHints 的 Tool 比对原位升级为 Bash|Write|Edit|ApplyPatch；
// 命令面种子（H-006/H-008/H-009）与 H-010 不在升级列；升级幂等。
func TestInstallUpgradesToolGateMigration(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-toolgate")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	dataRoot := filepath.Dir(data)

	// 旧机形态：响应面六条 Tool=""（matcher 扩面前的产物）。
	seeds := guard.SeedHints()
	old := guard.RulesFile{Version: 1, Hints: append([]guard.Hint{}, seeds...)}
	for i := range old.Hints {
		if old.Hints[i].Tool == "Bash|Write|Edit|ApplyPatch" {
			old.Hints[i].Tool = ""
		}
	}
	if err := guard.SaveRules(dataRoot, old); err != nil {
		t.Fatal(err)
	}

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HintsSeeded || len(rep.HintsBackfilled) != 0 {
		t.Fatalf("全量在场不应补种，得 seeded=%v backfilled=%v", rep.HintsSeeded, rep.HintsBackfilled)
	}
	if len(rep.HintsUpgraded) != 6 {
		t.Fatalf("六条响应面种子应因 Tool 漂移升级，得 %v", rep.HintsUpgraded)
	}
	upgraded := map[string]bool{}
	for _, id := range rep.HintsUpgraded {
		upgraded[id] = true
	}
	for _, id := range []string{"H-001", "H-002", "H-003", "H-004", "H-005", "H-007"} {
		if !upgraded[id] {
			t.Fatalf("升级清单应含 %s，得 %v", id, rep.HintsUpgraded)
		}
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range rf.Hints {
		switch h.ID {
		case "H-001", "H-002", "H-003", "H-004", "H-005", "H-007":
			if h.Tool != "Bash|Write|Edit|ApplyPatch" {
				t.Fatalf("%s 应升级为门控 Tool，得 %q", h.ID, h.Tool)
			}
		case "H-006", "H-008", "H-009":
			if h.Tool != "" {
				t.Fatalf("命令面种子 %s Tool 应保持空，得 %q", h.ID, h.Tool)
			}
		case "H-010":
			if h.Tool != "WebFetch|WebSearch" {
				t.Fatalf("H-010 Tool 应保持 WebFetch|WebSearch，得 %q", h.Tool)
			}
		}
	}

	// 幂等：升级后二次 install 零触碰。
	rep2, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.HintsUpgraded) != 0 {
		t.Fatalf("二次 install 应零升级，得 %v", rep2.HintsUpgraded)
	}
}
