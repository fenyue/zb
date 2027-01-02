// doctor_test.go：doctor ⑨⑩ 注入面体积体检测试（提案 #1 配套防线）——
// 假 home 树构造超限/正常文件，断言三态（PASS/WARN/FAIL）与 exit code
// 语义（WARN 非阻断）。零真实环境。
package cliops

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"zb/internal/mcpbridge"
	"zb/internal/serve"
)

// findItem 取指定检查项（nil=缺失）。
func findItem(rep *DoctorReport, name string) *CheckItem {
	for i := range rep.Items {
		if rep.Items[i].Name == name {
			return &rep.Items[i]
		}
	}
	return nil
}

// writeSizedFile 写定长文件（体积体检只看字节数，内容用填充字节）。
func writeSizedFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeCharsFile 写入 chars 个中文字符（每字符 3 字节，用于钉字符口径）。
func writeCharsFile(t *testing.T, path string, chars int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("中", chars)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeLinesFile 写入 lines 行、每行一个 ASCII 字符（用于钉行数口径）。
func writeLinesFile(t *testing.T, path string, lines int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x\n", lines)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// doctorOnFakeHome 在假根上跑全量 doctor（前八项在假根上自然 FAIL/SKIP，
// 本测试只断言目标项，不关心其余）。
func doctorOnFakeHome(t *testing.T) *DoctorReport {
	t.Helper()
	return Doctor(t.TempDir(), t.TempDir(), `X:\nowhere\zb.exe`)
}

// TestDoctorInjectAgents：absent→PASS；在线内→PASS 带两值；超 16KB→WARN
// 且不影响 exit code。
func TestDoctorInjectAgents(t *testing.T) {
	// ① 两文件均缺：PASS "absent"。
	rep := doctorOnFakeHome(t)
	it := findItem(rep, "inject-agents")
	if it == nil || it.Status != StatusPass || !strings.Contains(it.Detail, "absent") {
		t.Fatalf("双缺应 PASS absent: %+v", it)
	}

	// ② 正常态：AGENTS.md 10KB（瘦身基线）+ REF 5KB。
	home := t.TempDir()
	writeSizedFile(t, filepath.Join(home, ".zcode", "AGENTS.md"), 10000)
	writeSizedFile(t, filepath.Join(home, ".zcode", "AGENTS-REF.md"), 5000)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "inject-agents")
	if it == nil || it.Status != StatusPass ||
		!strings.Contains(it.Detail, "AGENTS.md=10000B") ||
		!strings.Contains(it.Detail, "AGENTS-REF.md=5000B") {
		t.Fatalf("正常态应 PASS 带两值: %+v", it)
	}

	// ③ 超回归线：AGENTS.md 17KB → WARN（非阻断，exit code 不受影响）。
	home = t.TempDir()
	writeSizedFile(t, filepath.Join(home, ".zcode", "AGENTS.md"), 17000)
	writeSizedFile(t, filepath.Join(home, ".zcode", "AGENTS-REF.md"), 5000)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "inject-agents")
	if it == nil || it.Status != StatusWarn || !strings.Contains(it.Detail, "17000B") {
		t.Fatalf("超线应 WARN: %+v", it)
	}
	if rep.ExitCode() == 1 && countStatus(rep, StatusFail) == 0 {
		t.Fatalf("WARN 不应触发 exit 1（无 FAIL 项时）")
	}
}

// TestDoctorMemoryIndex：无匹配→PASS "none"；线内→PASS；超 21K 字符预警→
// WARN；超 25K 字符或 200 行→FAIL（exit 1）。detail 列 pid:字数/行数。
// 中文口径钉死：17,000 字（约 51KB 字节）必须 PASS——旧字节口径会假 FAIL。
func TestDoctorMemoryIndex(t *testing.T) {
	// ① 无项目记忆：PASS "none"。
	rep := doctorOnFakeHome(t)
	it := findItem(rep, "memory-index")
	if it == nil || it.Status != StatusPass || !strings.Contains(it.Detail, "none") {
		t.Fatalf("无匹配应 PASS none: %+v", it)
	}

	// ② 正常态：两项目均线内。
	home := t.TempDir()
	mem := func(pid string) string {
		return filepath.Join(home, ".zcode", "cli", "memories", "projects", pid, "memory", "MEMORY.md")
	}
	writeSizedFile(t, mem("projA"), 9000)
	writeSizedFile(t, mem("projB"), 100)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusPass || !strings.Contains(it.Detail, "2 个项目") {
		t.Fatalf("线内应 PASS: %+v", it)
	}

	// ③ 预警线：22000 字（>21000 且 <=25000）→ WARN 带 pid:字数/行数。
	home = t.TempDir()
	writeSizedFile(t, mem("projWarn"), 22000)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusWarn ||
		!strings.Contains(it.Detail, "projWarn:22000字/1行") {
		t.Fatalf("预警线应 WARN 带 pid:字数/行数: %+v", it)
	}

	// ④ 硬顶：26000 字（>25000）→ FAIL + exit 1；混合态取最重（FAIL 优先）。
	home = t.TempDir()
	writeSizedFile(t, mem("projWarn"), 23000)
	writeSizedFile(t, mem("projFail"), 26000)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusFail ||
		!strings.Contains(it.Detail, "projFail:26000字/1行") ||
		!strings.Contains(it.Detail, "projWarn:23000字/1行") {
		t.Fatalf("硬顶应 FAIL 且 detail 列全部超限者: %+v", it)
	}
	if rep.ExitCode() != 1 {
		t.Fatalf("含 FAIL 应 exit 1: %d", rep.ExitCode())
	}

	// ⑤ 字符口径：中文 17000 字（约 51KB 字节）→ PASS（旧字节口径会假 FAIL）。
	home = t.TempDir()
	writeCharsFile(t, mem("projCN"), 17000)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusPass {
		t.Fatalf("中文 17000 字应 PASS（字符口径）: %+v", it)
	}

	// ⑥ 行数硬顶：201 行（字符数远低于 25K）→ FAIL。字符口径=剥离首尾
	// 空白后的 UTF-16 code unit（尾部换行不计：201 个 x + 200 个换行=401）。
	home = t.TempDir()
	writeLinesFile(t, mem("projLines"), 201)
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusFail ||
		!strings.Contains(it.Detail, "projLines:401字/201行(FAIL)") {
		t.Fatalf("201 行应 FAIL（行数口径）: %+v", it)
	}

	// ⑦ UTF-16 口径：12000 个 emoji = 24000 code unit → WARN（按 rune 计会
	// 误判 PASS：12000 < 21000，与客户端 JS String.length 截断不顺）。
	home = t.TempDir()
	emojiPath := mem("projEmoji")
	if err := os.MkdirAll(filepath.Dir(emojiPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emojiPath, []byte(strings.Repeat("😀", 12000)), 0o644); err != nil {
		t.Fatal(err)
	}
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusWarn || !strings.Contains(it.Detail, "projEmoji:24000字") {
		t.Fatalf("emoji 应按 UTF-16 code unit 计 24000 字 WARN: %+v", it)
	}

	// ⑧ frontmatter 与 HTML 注释不参与计数（客户端只统计注入正文）。
	home = t.TempDir()
	fmPath := mem("projFM")
	if err := os.MkdirAll(filepath.Dir(fmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\ntitle: x\n" + strings.Repeat("x", 30000) + "\n---\n" +
		"<!-- " + strings.Repeat("c", 30000) + " -->\n真实正文\n"
	if err := os.WriteFile(fmPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	rep = Doctor(home, t.TempDir(), `X:\nowhere\zb.exe`)
	it = findItem(rep, "memory-index")
	if it == nil || it.Status != StatusPass {
		t.Fatalf("frontmatter/HTML 注释应剥离后计数（短正文 PASS）: %+v", it)
	}
}

// countStatus 统计指定状态项数（exit code 语义断言辅助）。
func countStatus(rep *DoctorReport, status string) int {
	n := 0
	for _, it := range rep.Items {
		if it.Status == status {
			n++
		}
	}
	return n
}

// ---- 挂点完整性 / 默认端口 / 路径比较同口径 ----

// TestMain 把默认端口探测换成确定性桩（恒「空闲」）：Doctor 全量用例
// （含 install_test 的 TestDoctorAllPass）不得依赖跑测试那台机器上 7900
// 的真实占用态（被别的进程占着就会环境相关地红）。真实探测实现由
// TestProbeDefaultPort 直调覆盖。
func TestMain(m *testing.M) {
	defaultPortProbe = func(string) (portState, string) { return portFree, "" }
	// adopt 的缓存预热在测试里一律用毫秒级策略：绝大多数用例的夹具 URL 不是
	// 真实可达上游，不能按生产 10s→20s 等；预热专用用例会自行覆盖。
	bridgeWarmPolicy = mcpbridge.Policy{
		ConnectTimeouts: []time.Duration{time.Millisecond},
		ControlTimeouts: []time.Duration{time.Millisecond},
		ControlBudget:   3 * time.Millisecond,
	}
	os.Exit(m.Run())
}

// expectItem 断言检查项状态与 detail 关键词。
func expectItem(t *testing.T, it *CheckItem, status string, detailHas ...string) {
	t.Helper()
	if it == nil || it.Status != status {
		t.Fatalf("期望 %s，得 %+v", status, it)
	}
	for _, s := range detailHas {
		if !strings.Contains(it.Detail, s) {
			t.Fatalf("期望 %s 且 detail 含 %q，得 %+v", status, s, it)
		}
	}
}

// installedFakeHome 在假根跑真实 Install 并备好库——doctor 对账的基准是
// install 的注册结果而非测试手写的 config。
func installedFakeHome(t *testing.T) (home, exe, data string) {
	t.Helper()
	home = filepath.Join(t.TempDir(), "fakehome")
	exe = filepath.Join(t.TempDir(), "zb.exe")
	data = filepath.Join(t.TempDir(), "data")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatalf("Install: %v", err)
	}
	seedStore(t, data).Close()
	return home, exe, data
}

func loadFakeCfg(t *testing.T, home string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(ConfigPath(home))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("解析 config.json: %v", err)
	}
	return cfg
}

func saveFakeCfg(t *testing.T, home string, cfg map[string]any) {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ConfigPath(home), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// dropOwnHook 删除 event 下指向 exe 且子命令==sub 的 hook 条目（跨全部
// matcher 组；组清空留空数组）。返回删除条数。
func dropOwnHook(cfg map[string]any, event, sub, exe string) int {
	events := hookEvents(cfg)
	groups, _ := events[event].([]any)
	kept := make([]any, 0, len(groups))
	removed := 0
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		hs, _ := gm["hooks"].([]any)
		keptHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			hm, ok := h.(map[string]any)
			if ok && samePath(cmdString(hm["command"]), exe) && hookSubcommand(hm) == sub {
				removed++
				continue
			}
			keptHooks = append(keptHooks, h)
		}
		if len(keptHooks) == 0 {
			continue
		}
		gm["hooks"] = keptHooks
		kept = append(kept, gm)
	}
	events[event] = kept
	return removed
}

// dupOwnHook 把 event 下指向 exe 且子命令==sub 的首个 hook 条目复制到
// 一个新组（模拟重复注册）。
func dupOwnHook(t *testing.T, cfg map[string]any, event, sub, exe string) {
	t.Helper()
	var proto map[string]any
	for _, hm := range ownHooks(hookEvents(cfg), event, sub, exe) {
		proto = hm
		break
	}
	if proto == nil {
		t.Fatalf("前置失败：%s/%s 未注册，无从复制", event, sub)
	}
	b, err := json.Marshal(proto)
	if err != nil {
		t.Fatal(err)
	}
	var clone map[string]any
	if err := json.Unmarshal(b, &clone); err != nil {
		t.Fatal(err)
	}
	events := hookEvents(cfg)
	events[event] = append(events[event].([]any), map[string]any{"hooks": []any{clone}})
}

// rewriteOwnCommands 把 config 中指向 exe（samePath）的 command 全部改写为
// to（hook 条目跨全部事件与 matcher 组 + MCP server zb）。
func rewriteOwnCommands(cfg map[string]any, exe, to string) {
	events := hookEvents(cfg)
	for _, v := range events {
		groups, _ := v.([]any)
		for _, g := range groups {
			for _, h := range groupHooks(g) {
				if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exe) {
					hm["command"] = to
				}
			}
		}
	}
	mcp, _ := cfg["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	if zb, ok := servers["zb"].(map[string]any); ok && samePath(cmdString(zb["command"]), exe) {
		zb["command"] = to
	}
}

// TestDoctorHookMounts：挂点完整性检查项——install 后 PASS（UserPromptSubmit
// 恰 steer 一个挂点）；重复注册 FAIL 且 zb install 重跑可收敛；参数归用户
// （steer 追加自定义参数）仍 PASS；缺注册 FAIL 并点名挂点；hooks.enabled=
// false FAIL；无 config.json FAIL。
func TestDoctorHookMounts(t *testing.T) {
	home, exe, data := installedFakeHome(t)
	mountItems := func() (ups, stop *CheckItem) {
		rep := Doctor(home, data, exe)
		return findItem(rep, "UserPromptSubmit 挂点"), findItem(rep, "Stop hook")
	}

	// ① install 后正常态：两项 PASS；UserPromptSubmit 只有 steer（缓存提醒
	// stale／上下文守卫 ctxguard 2026-11-26 退役，不再注册）。
	ups, stop := mountItems()
	expectItem(t, ups, StatusPass, "steer")
	if strings.Contains(ups.Detail, "stale") || strings.Contains(ups.Detail, "ctxguard") {
		t.Fatalf("UserPromptSubmit 挂点不应再含已退役子命令: %+v", ups)
	}
	expectItem(t, stop, StatusPass, "hook-stop")

	// ② 重复注册：steer 两份 → FAIL 点名；zb install 重跑收敛回一份。
	cfg := loadFakeCfg(t, home)
	dupOwnHook(t, cfg, "UserPromptSubmit", "steer", exe)
	saveFakeCfg(t, home, cfg)
	if n := len(ownHooks(hookEvents(loadFakeCfg(t, home)), "UserPromptSubmit", "steer", exe)); n != 2 {
		t.Fatalf("前置失败：steer 应有 2 份，得 %d", n)
	}
	ups, _ = mountItems()
	expectItem(t, ups, StatusFail, "重复", "steer×2")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatalf("重跑 install: %v", err)
	}
	if n := len(ownHooks(hookEvents(loadFakeCfg(t, home)), "UserPromptSubmit", "steer", exe)); n != 1 {
		t.Fatalf("重跑 install 应收敛重复挂点到 1 份，得 %d", n)
	}
	ups, stop = mountItems()
	expectItem(t, ups, StatusPass)
	expectItem(t, stop, StatusPass)

	// ③ 参数归用户：steer 被追加自定义参数，身份只看子命令 → 仍 PASS。
	cfg = loadFakeCfg(t, home)
	for _, hm := range ownHooks(hookEvents(cfg), "UserPromptSubmit", "steer", exe) {
		hm["args"] = append(hm["args"].([]any), "--extra", "x")
	}
	saveFakeCfg(t, home, cfg)
	ups, _ = mountItems()
	expectItem(t, ups, StatusPass)

	// ④ 缺注册：删 steer → UserPromptSubmit 项 FAIL 点名 steer；Stop 项不受影响。
	if n := dropOwnHook(cfg, "UserPromptSubmit", "steer", exe); n != 1 {
		t.Fatalf("删 steer 应删 1 条，得 %d", n)
	}
	saveFakeCfg(t, home, cfg)
	ups, stop = mountItems()
	expectItem(t, ups, StatusFail, "steer", "zb install")
	expectItem(t, stop, StatusPass)

	// ⑤ 缺 Stop hook：Stop 项 FAIL（带 --no-hook-stop 刻意关闭的提示）。
	if n := dropOwnHook(cfg, "Stop", "hook-stop", exe); n != 1 {
		t.Fatalf("删 hook-stop 应删 1 条，得 %d", n)
	}
	saveFakeCfg(t, home, cfg)
	_, stop = mountItems()
	expectItem(t, stop, StatusFail, "hook-stop", "--no-hook-stop")

	// ⑤' 缺 PostToolUseFailure hook（install 复用 PostToolArgs 模板）：该项
	// FAIL 点名事件与子命令。
	if n := dropOwnHook(cfg, "PostToolUseFailure", "posttool", exe); n != 1 {
		t.Fatalf("删 PostToolUseFailure 应删 1 条，得 %d", n)
	}
	saveFakeCfg(t, home, cfg)
	repF := Doctor(home, data, exe)
	expectItem(t, findItem(repF, "PostToolUseFailure 挂点"), StatusFail, "PostToolUseFailure", "posttool")

	// ⑥ hooks.enabled=false：注册再全也不触发 → 两项 FAIL。
	home2, exe2, data2 := installedFakeHome(t)
	cfg2 := loadFakeCfg(t, home2)
	cfg2["hooks"].(map[string]any)["enabled"] = false
	saveFakeCfg(t, home2, cfg2)
	rep := Doctor(home2, data2, exe2)
	expectItem(t, findItem(rep, "UserPromptSubmit 挂点"), StatusFail, "enabled")
	expectItem(t, findItem(rep, "Stop hook"), StatusFail, "enabled")

	// ⑦ 无 config.json：两项 FAIL（引导 zb install）。
	rep = Doctor(filepath.Join(t.TempDir(), "nohome"), t.TempDir(), exe2)
	expectItem(t, findItem(rep, "UserPromptSubmit 挂点"), StatusFail, "zb install")
	expectItem(t, findItem(rep, "Stop hook"), StatusFail, "zb install")
}

// TestDoctorRetiredPromptHooks：退役挂点残留检查项（2026-11-26 缓存提醒/
// 上下文守卫退役）两态——UserPromptSubmit 下残留本 exe 的 stale/ctxguard
// →FAIL（文案含「已退役」并指向 zb install）；zb install 定点清理后 →PASS。
// 他人 exe 的同名条目不是本 exe 的残留（归属判据 samePath），清理不动它。
func TestDoctorRetiredPromptHooks(t *testing.T) {
	home, exe, data := installedFakeHome(t)
	const name = "退役挂点残留"
	rep := Doctor(home, data, exe)
	n := 0
	for _, it := range rep.Items {
		if it.Name == name {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("检查项「%s」应恰 1 项（检查项总数 16→17），得 %d", name, n)
	}
	expectItem(t, findItem(rep, name), StatusPass, "无残留")

	// 回放退役前的注册形态：stale --data X 与 ctxguard --threshold 0 各一条
	//（线上实况），另放一条他人 exe 的同名条目作对照。
	cfg := loadFakeCfg(t, home)
	own := func(args ...any) map[string]any {
		return map[string]any{"type": "process", "command": exe, "args": args, "timeoutMs": float64(5000)}
	}
	other := map[string]any{"type": "process", "command": "C:/other/tool.exe", "args": []any{"stale"}, "timeoutMs": float64(5000)}
	events := hookEvents(cfg)
	events["UserPromptSubmit"] = append(events["UserPromptSubmit"].([]any),
		map[string]any{"hooks": []any{own("stale", "--data", data)}},
		map[string]any{"hooks": []any{own("ctxguard", "--threshold", "0")}},
		map[string]any{"hooks": []any{other}})
	saveFakeCfg(t, home, cfg)

	expectItem(t, findItem(Doctor(home, data, exe), name), StatusFail, "已退役", "stale/ctxguard", "zb install")

	// zb install 定点清理：两条退役条目消失、steer 与他人条目保留 → PASS。
	irep, err := Install(home, exe, data)
	if err != nil {
		t.Fatalf("重跑 install: %v", err)
	}
	if irep.RetiredPromptHooksRemoved != 2 {
		t.Fatalf("install 应清掉 2 条退役挂点，得 %d", irep.RetiredPromptHooksRemoved)
	}
	otherKept := 0
	for _, g := range hookEvents(loadFakeCfg(t, home))["UserPromptSubmit"].([]any) {
		for _, h := range groupHooks(g) {
			if hm, ok := h.(map[string]any); ok && hm["command"] == "C:/other/tool.exe" {
				otherKept++
			}
		}
	}
	if otherKept != 1 {
		t.Fatalf("他人 exe 的同名条目不应被当成残留清理，剩 %d 条", otherKept)
	}
	dr := Doctor(home, data, exe)
	expectItem(t, findItem(dr, name), StatusPass, "无残留")
	expectItem(t, findItem(dr, "UserPromptSubmit 挂点"), StatusPass, "steer")
}

// TestDoctorHookMountsMatchInstall：doctor 挂点身份表 ↔ 真实 Install 注册
// 结果集合相等——install 新增/变更/挪动挂点而 doctor 未同步时本测试红
// （否则 doctor 的「挂点是否已注册」检查面会静默漏项）。子命令取自 install
// 的 Args 模板，doctor 侧不手抄。
func TestDoctorHookMountsMatchInstall(t *testing.T) {
	home, exe, data := installedFakeHome(t)
	got := map[string]int{}
	for event, v := range hookEvents(loadFakeCfg(t, home)) {
		groups, _ := v.([]any)
		for _, g := range groups {
			for _, h := range groupHooks(g) {
				hm, ok := h.(map[string]any)
				if !ok || !samePath(cmdString(hm["command"]), exe) {
					continue
				}
				got[event+"/"+hookSubcommand(hm)]++
			}
		}
	}
	want := map[string]int{}
	for _, m := range doctorHookMounts(data) {
		want[m.event+"/"+m.sub]++
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("doctor 挂点身份表与 install 注册结果不一致（install 变更挂点时须同步 doctorHookMounts/挂点检查项）:\n got=%v\nwant=%v", got, want)
	}
}

// TestDoctorRegisteredPathVariants：路径比较与 install 同口径（samePath）——
// 注册路径出现归一化变体（./、../）时 install 判「已存在」不改写，doctor 的
// ①/围栏/MCP/挂点各项也必须 PASS；Windows 下大小写变体同理（旧实现 ①②
// 精确比较在这些变体下永久 FAIL）。
func TestDoctorRegisteredPathVariants(t *testing.T) {
	home, exe, data := installedFakeHome(t)
	dir, base := filepath.Dir(exe), filepath.Base(exe)
	variants := []string{
		filepath.Join(dir, ".", base),
		filepath.Join(dir, "sub", "..", base),
	}
	if runtime.GOOS == "windows" {
		variants = append(variants, strings.ToUpper(exe))
	}
	for _, v := range variants {
		if !samePath(v, exe) {
			t.Fatalf("前置失败：%q 与 %q 应被 samePath 视为同一路径", v, exe)
		}
		cfg := loadFakeCfg(t, home)
		rewriteOwnCommands(cfg, exe, v)
		saveFakeCfg(t, home, cfg)
		// install 侧：全部判「已存在」（不重写、不重复追加）。
		rep, err := Install(home, exe, data)
		if err != nil {
			t.Fatalf("变体 %q 下 Install: %v", v, err)
		}
		for field, state := range map[string]string{
			"HookState":                  rep.HookState,
			"PreToolUseState":            rep.PreToolUseState,
			"PostToolUseState":           rep.PostToolUseState,
			"UserPromptSubmitSteerState": rep.UserPromptSubmitSteerState,
			"HookStopState":              rep.HookStopState,
			"MCPState":                   rep.MCPState,
		} {
			if state != "exists" {
				t.Errorf("变体 %q 下 install.%s=%s，期望 exists（已存在不改写）", v, field, state)
			}
		}
		// doctor 侧：路径归属判据各项全部 PASS。
		dr := Doctor(home, data, exe)
		for _, name := range []string{"hook 注册", "围栏注册", "MCP 注册", "UserPromptSubmit 挂点", "Stop hook"} {
			expectItem(t, findItem(dr, name), StatusPass)
		}
	}
}

// TestDoctorDefaultPortStates：默认端口检查项四态接线——空闲/zb 监听
// PASS、非 zb 占用 FAIL（带降级后果与排查命令）、无法判定 SKIP；探测地址
// 恒为 127.0.0.1:7900（独立于端口文件）。
func TestDoctorDefaultPortStates(t *testing.T) {
	stub := defaultPortProbe
	t.Cleanup(func() { defaultPortProbe = stub })
	home, exe, data := installedFakeHome(t)
	for _, tc := range []struct {
		state    portState
		detail   string
		want     string
		detailIn []string
	}{
		{portFree, "", StatusPass, []string{"空闲"}},
		{portZB, "zb serve 监听中（/api/health version=" + serve.Version + "）", StatusPass, []string{"version=" + serve.Version}},
		{portForeign, "HTTP 200，/api/health 响应非 zb 形态: xx", StatusFail,
			[]string{"非 zb 进程占用", "仅 MCP", portOwnerHint(runtime.GOOS)}},
		{portUnknown, "端口可连接但 HTTP 探测失败: timeout", StatusSkip, []string{"无法判定", "timeout"}},
	} {
		var probed []string
		defaultPortProbe = func(addr string) (portState, string) {
			probed = append(probed, addr)
			return tc.state, tc.detail
		}
		rep := Doctor(home, data, exe)
		expectItem(t, findItem(rep, "默认端口 7900"), tc.want, tc.detailIn...)
		if len(probed) != 1 || probed[0] != "127.0.0.1:7900" {
			t.Fatalf("探测地址应恒为 127.0.0.1:7900，得 %v", probed)
		}
		wantExit := 0
		if tc.want == StatusFail {
			wantExit = 1
		}
		if rep.ExitCode() != wantExit {
			t.Fatalf("state=%d 时 exit code 期望 %d，得 %d", tc.state, wantExit, rep.ExitCode())
		}
	}
}

// TestProbeDefaultPort：真实探测实现——已监听端口按 health 响应分类（zb
// 形态 → zb；200 异形态/404/缺 version → foreign）；裸 TCP 不应答 →
// unknown（超时）；已释放端口 → free。端口全部取内核临时端口，禁触 7900。
func TestProbeDefaultPort(t *testing.T) {
	oldTimeout := portProbeTimeout
	portProbeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { portProbeTimeout = oldTimeout })

	probeHTTP := func(handler http.HandlerFunc, want portState, detailHas ...string) {
		t.Helper()
		ts := httptest.NewServer(handler)
		defer ts.Close()
		state, detail := probeDefaultPort(ts.Listener.Addr().String())
		if state != want {
			t.Fatalf("期望 state=%d，得 state=%d detail=%q", want, state, detail)
		}
		for _, s := range detailHas {
			if !strings.Contains(detail, s) {
				t.Fatalf("期望 state=%d 且 detail 含 %q，得 %q", want, s, detail)
			}
		}
	}
	probeHTTP(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true,"version":"` + serve.Version + `"}`))
	}, portZB, "version="+serve.Version)
	probeHTTP(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"ok"}`))
	}, portForeign, "HTTP 200")
	probeHTTP(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}, portForeign, "404")
	probeHTTP(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`)) // 缺 version：通用 health 形态，不认作 zb
	}, portForeign)

	// 裸 TCP：接受连接但不应答 → HTTP 超时=无法判定。
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if c, err := raw.Accept(); err != nil {
				return
			} else {
				defer c.Close()
			}
		}
	}()
	if state, detail := probeDefaultPort(raw.Addr().String()); state != portUnknown {
		t.Fatalf("裸 TCP 应无法判定，得 state=%d detail=%q", state, detail)
	}
	raw.Close()

	// 已释放端口：可绑定=空闲。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	if state, detail := probeDefaultPort(addr); state != portFree {
		t.Fatalf("已释放端口应判空闲，得 state=%d detail=%q", state, detail)
	}
}

// TestPortErrnoClassification：占用/拒绝两类错误的跨平台判据（Windows 的
// winsock 错误码不映射进 syscall.E* 常量族，须按 Errno 数值比对）用真实
// 网络错误核验。
func TestPortErrnoClassification(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_, err = net.Listen("tcp", addr)
	if err == nil || !isAddrInUse(err) || isConnRefused(err) {
		t.Fatalf("同端口二次监听应判「地址已占用」: err=%v", err)
	}
	ln.Close()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		conn.Close()
		t.Fatal("前置失败：已释放端口不应可连接")
	}
	if !isConnRefused(err) || isAddrInUse(err) {
		t.Fatalf("连接已释放端口应判「连接被拒」: err=%v", err)
	}
}

// TestDoctorStopHookTimeout：Stop hook 注册超时核验——install 后 PASS；条目
// timeoutMs 偏小 → FAIL（实际值+后果+修法）；重跑 install 会把已存在条目的
// timeoutMs 同步为当前默认（保留自定义 args）并 PASS（2027-01-01 起，本用
// 例钉住该事实：若回退成「不改写」则修法文案须同步改回）；改回/更大 →
// PASS；条目缺 timeoutMs 时回落 hooks.timeoutMs（install 缺省 3000 →
// FAIL）；卸载后未注册 → SKIP；卸载重装 → PASS（修法闭环）；无
// config.json → SKIP。
func TestDoctorStopHookTimeout(t *testing.T) {
	home, exe, data := installedFakeHome(t)
	item := func() *CheckItem {
		return findItem(Doctor(home, data, exe), "Stop 超时")
	}
	stopSub, _ := HookStopArgs()[0].(string)
	ownStops := func() []map[string]any {
		return ownHooks(hookEvents(loadFakeCfg(t, home)), "Stop", stopSub, exe)
	}
	// 改写全部 hook-stop 条目的 timeoutMs（nil=删除该键）。
	setTimeout := func(v any) {
		cfg := loadFakeCfg(t, home)
		for _, hm := range ownHooks(hookEvents(cfg), "Stop", stopSub, exe) {
			if v == nil {
				delete(hm, "timeoutMs")
			} else {
				hm["timeoutMs"] = v
			}
		}
		saveFakeCfg(t, home, cfg)
	}

	// ① install 后：条目 timeoutMs = HookTimeout → PASS。
	expectItem(t, item(), StatusPass)

	// ② 手改偏小 → FAIL：实际值、后果（Stop 输出被超时丢弃）、修法。
	setTimeout(float64(1000))
	expectItem(t, item(), StatusFail, "1s", "丢弃", "8000", "重跑 zb install")

	// ③ 事实钉住：重跑 install 改写 timeoutMs 并判 updated（改写了就如实
	// 报 updated，未改写才 exists），同步为当前默认（args 归用户不覆盖），
	// doctor 转 PASS。
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatalf("重跑 install: %v", err)
	}
	if rep.HookStopState != "updated" {
		t.Fatalf("重跑 install 改写了 timeoutMs 应报 updated，得 %q", rep.HookStopState)
	}
	stops := ownStops()
	if len(stops) != 1 || stops[0]["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("事实变化：install 重跑应把已存在 Stop 条目 timeoutMs 同步为 %d，得 %v", hookTimeoutMs, stops)
	}
	expectItem(t, item(), StatusPass)

	// ④ 手动改回默认 → PASS；更大值同样 PASS（只要求 ≥）。
	setTimeout(float64(hookTimeoutMs))
	expectItem(t, item(), StatusPass)
	setTimeout(float64(hookTimeoutMs + 1000))
	expectItem(t, item(), StatusPass)

	// ⑤ 条目缺 timeoutMs：回落 hooks.timeoutMs——install 的缺省总超时
	// 3000 不足 → FAIL 点名 3s；总超时抬高后 → PASS。
	setTimeout(nil)
	expectItem(t, item(), StatusFail, "3s")
	cfg := loadFakeCfg(t, home)
	cfg["hooks"].(map[string]any)["timeoutMs"] = float64(8000)
	saveFakeCfg(t, home, cfg)
	expectItem(t, item(), StatusPass)

	// ⑥ 非数字：条目已设即生效、不回落 → 无法取到数字 → FAIL。
	setTimeout("5000")
	expectItem(t, item(), StatusFail, "未设生效超时")

	// ⑦ 卸载：Stop 未注册 → SKIP（注册缺失由「Stop hook」项报）；
	// 重新 install → 新条目带默认超时 → PASS（修法闭环）。
	urep, err := Uninstall(home, exe)
	if err != nil || !urep.HookStopRemoved {
		t.Fatalf("uninstall: rep=%+v err=%v", urep, err)
	}
	expectItem(t, item(), StatusSkip)
	if _, err := Install(home, exe, data); err != nil {
		t.Fatalf("重新 install: %v", err)
	}
	expectItem(t, item(), StatusPass)

	// ⑧ 无 config.json → SKIP（不可读已由「hook 注册」项报）。
	repNo := Doctor(filepath.Join(t.TempDir(), "nohome"), t.TempDir(), exe)
	expectItem(t, findItem(repNo, "Stop 超时"), StatusSkip)
}
