// cliops 假根测试：install/uninstall/doctor 全程 t.TempDir() 假根，
// 绝不触碰真实 ~/.zcode（环境改动型测试零真实环境约束）。
// 显式传 home 参数 + 路径前缀断言双保险。
package cliops

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"zb/internal/store"
)

// fakeExe 造一个不要求真实存在的绝对 exe 路径（Install 只写字符串，不执行）。
func fakeExe(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "zb.exe")
}

// seedConfig 预置含其他工具注册的 config.json（验证读-改-写合并不破坏）。
func seedConfig(t *testing.T, home string) string {
	t.Helper()
	path := ConfigPath(home)
	raw := `{
  "plugins": {"cache": {"dir": "C:/plugins", "enabled": true}},
  "hooks": {"enabled": false, "timeoutMs": 5000, "events": {"SessionStart": [
    {"hooks": [{"type": "process", "command": "C:/other/tool.exe", "args": ["--x"], "timeoutMs": 1000}]}
  ]}},
  "mcp": {"servers": {"other": {"command": "C:/other/mcp.exe", "args": ["--y"]}}},
  "theme": "dark"
}`
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("config 非法 JSON: %v", err)
	}
	return m
}

func sessionGroupsOf(t *testing.T, cfg map[string]any) []any {
	t.Helper()
	hooks := cfg["hooks"].(map[string]any)
	events := hooks["events"].(map[string]any)
	g, ok := events["SessionStart"].([]any)
	if !ok {
		t.Fatalf("SessionStart 非数组: %v", events["SessionStart"])
	}
	return g
}

func mustInFakeHome(t *testing.T, path, home string) {
	t.Helper()
	if !strings.HasPrefix(filepath.Clean(path), filepath.Clean(home)) {
		t.Fatalf("CI 安全断言失败：路径 %s 不在假根 %s 内", path, home)
	}
}

func TestInstallFakeHomeMergeAndIdempotent(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "mydata")
	path := seedConfig(t, home)
	mustInFakeHome(t, path, home)

	// ① install：注入且不破坏既有键。
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookState != "registered" || rep.MCPState != "registered" {
		t.Fatalf("首次 install 期望 registered，得 %s/%s", rep.HookState, rep.MCPState)
	}
	cfg := loadJSON(t, path)
	// plugins/theme 原样。
	pl := cfg["plugins"].(map[string]any)
	if pl["theme"] != nil || cfg["theme"] != "dark" {
		t.Fatalf("无关顶层键被改动: %v", cfg)
	}
	if _, ok := pl["cache"].(map[string]any); !ok {
		t.Fatalf("plugins.cache 被破坏: %v", pl)
	}
	// hooks.enabled 被置 true；timeoutMs 保留用户值 5000。
	hooks := cfg["hooks"].(map[string]any)
	if hooks["enabled"] != true {
		t.Fatalf("hooks.enabled 应为 true: %v", hooks["enabled"])
	}
	if hooks["timeoutMs"] != float64(5000) {
		t.Fatalf("用户已设 timeoutMs 不应被覆盖: %v", hooks["timeoutMs"])
	}
	groups := sessionGroupsOf(t, cfg)
	if len(groups) != 2 {
		t.Fatalf("SessionStart 应有 2 组（他人 1 + 本 exe 1），得 %d", len(groups))
	}
	// 他人 hook 逐字保留。
	other := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if other["command"] != "C:/other/tool.exe" {
		t.Fatalf("他人 hook 被改动: %v", other)
	}
	// 本 exe hook 形态：type/process 三字段 + 模板变量。
	mine := groups[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if mine["command"] != exe || mine["type"] != "process" || mine["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("本 exe hook 形态不符: %v", mine)
	}
	args := mine["args"].([]any)
	if len(args) != 5 || args[0] != "inject" || args[1] != "--data" || args[2] != data ||
		args[3] != "--dir" || args[4] != "${ZCODE_PROJECT_DIR}" {
		t.Fatalf("hook args 不符: %v", args)
	}
	if len(mine) != 4 {
		t.Fatalf("type:process hook 只接受 command/args/timeoutMs/type，得 %d 键: %v", len(mine), mine)
	}
	// MCP：zb 注册、other 保留。
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if zb := servers["zb"].(map[string]any); zb["command"] != exe {
		t.Fatalf("mcp.servers.zb 不符: %v", zb)
	}
	if o := servers["other"].(map[string]any); o["command"] != "C:/other/mcp.exe" {
		t.Fatalf("他人 MCP server 被改动: %v", o)
	}

	// ② 幂等重跑（同 data）：无重复 hook，状态 exists。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookState != "exists" || rep.MCPState != "exists" {
		t.Fatalf("幂等重跑期望 exists，得 %s/%s", rep.HookState, rep.MCPState)
	}
	cfg = loadJSON(t, path)
	if got := len(sessionGroupsOf(t, cfg)); got != 2 {
		t.Fatalf("幂等重跑后 SessionStart 组数=%d（期望仍 2，无重复）", got)
	}

	// ③ data 迁移重跑：hook/MCP 原位更新而非追加。
	data2 := filepath.Join(t.TempDir(), "data2")
	rep, err = Install(home, exe, data2)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookState != "updated" || rep.MCPState != "updated" {
		t.Fatalf("data 变更重跑期望 updated，得 %s/%s", rep.HookState, rep.MCPState)
	}
	cfg = loadJSON(t, path)
	if got := len(sessionGroupsOf(t, cfg)); got != 2 {
		t.Fatalf("data 变更重跑后 SessionStart 组数=%d（期望原位更新仍 2）", got)
	}
	args = sessionGroupsOf(t, cfg)[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)["args"].([]any)
	if args[2] != data2 {
		t.Fatalf("hook args 未更新到新 data: %v", args)
	}
}

func TestInstallFreshHomeCreatesConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome2")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	path := ConfigPath(home)
	mustInFakeHome(t, path, home)
	cfg := loadJSON(t, path)
	if len(sessionGroupsOf(t, cfg)) != 1 {
		t.Fatal("全新假根应恰好注入 1 组 hook")
	}
	hooks := cfg["hooks"].(map[string]any)
	if hooks["timeoutMs"] != float64(3000) {
		t.Fatalf("缺省 timeoutMs 应为 3000: %v", hooks["timeoutMs"])
	}
}

// TestInstallMCPTimeoutMsBackfill：MCP server 级 timeoutMs 补齐语义（2026-09-29
// 教训 zcode#367：客户端默认 30000 与 run_script/run_exec 上限 600000 不匹配）
// ——①存量 zb 注册无 timeoutMs → install 补 620000（float64，含 exists 分支）；
// ②用户自定义 45000 → install 后保持（缺键才补，禁覆盖）。
func TestInstallMCPTimeoutMsBackfill(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-mcptimeout")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")

	// ①无 timeoutMs 的存量 zb 注册（旧版 install 产物形态）。
	path := seedConfig(t, home)
	cfg := loadJSON(t, path)
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	servers["zb"] = map[string]any{"command": exe, "args": []any{"serve", "--data", data}}
	writeConfig(t, home, cfg)
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	cfg = loadJSON(t, path)
	zb := cfg["mcp"].(map[string]any)["servers"].(map[string]any)["zb"].(map[string]any)
	if zb["timeoutMs"] != float64(620000) {
		t.Fatalf("存量无 timeoutMs 应补 620000，得 %v", zb["timeoutMs"])
	}
	if zb["command"] != exe || zb["args"].([]any)[2] != data {
		t.Fatalf("补 timeoutMs 不得破坏既有键: %v", zb)
	}

	// ②用户自定义 45000 → install 不覆盖（exists 分支）。
	cfg = loadJSON(t, path)
	cfg["mcp"].(map[string]any)["servers"].(map[string]any)["zb"].(map[string]any)["timeoutMs"] = float64(45000)
	writeConfig(t, home, cfg)
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	cfg = loadJSON(t, path)
	zb = cfg["mcp"].(map[string]any)["servers"].(map[string]any)["zb"].(map[string]any)
	if zb["timeoutMs"] != float64(45000) {
		t.Fatalf("用户已设 timeoutMs=45000 不应被覆盖，得 %v", zb["timeoutMs"])
	}

	// ③updated 分支（reviewer P1-2）：command 指向旧 exe（触发整体覆盖）
	// 且用户自定义 45000 → 覆盖前显式搬运，不得被 want 冲掉再补成 620000。
	oldExe := filepath.Join(t.TempDir(), "old-zb.exe")
	cfg = loadJSON(t, path)
	zb = cfg["mcp"].(map[string]any)["servers"].(map[string]any)["zb"].(map[string]any)
	zb["command"] = oldExe
	writeConfig(t, home, cfg)
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MCPState != "updated" {
		t.Fatalf("旧 exe 注册应走 updated，得 %s", rep.MCPState)
	}
	cfg = loadJSON(t, path)
	zb = cfg["mcp"].(map[string]any)["servers"].(map[string]any)["zb"].(map[string]any)
	if zb["timeoutMs"] != float64(45000) {
		t.Fatalf("updated 分支应搬运用户自定义 timeoutMs=45000，得 %v", zb["timeoutMs"])
	}
	if zb["command"] != exe {
		t.Fatalf("updated 分支应改写指向新 exe，得 %v", zb["command"])
	}

	// ④registered 首装分支：config 无 zb 键 → install 注册并补 620000。
	home2 := filepath.Join(t.TempDir(), "fakehome-mcptimeout-fresh")
	path2 := seedConfig(t, home2)
	if _, err := Install(home2, exe, data); err != nil {
		t.Fatal(err)
	}
	cfg2 := loadJSON(t, path2)
	zb2 := cfg2["mcp"].(map[string]any)["servers"].(map[string]any)["zb"].(map[string]any)
	if zb2["timeoutMs"] != float64(620000) {
		t.Fatalf("首装应补 timeoutMs=620000，得 %v", zb2["timeoutMs"])
	}
}

// zbBinName 返回本平台 zb 二进制名（旧/新 exe 路径构造用，跨平台可移植）。
func zbBinName() string {
	if runtime.GOOS == "windows" {
		return "zb.exe"
	}
	return "zb"
}

// writeConfig 用 map 构造+落盘 config.json（避免手写 JSON 的转义错误）。
func writeConfig(t *testing.T, home string, cfg map[string]any) string {
	t.Helper()
	path := ConfigPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// countZbHooks 统计 SessionStart 里指向 basename 为 zb 二进制名的 hook 数
// （含大小写变体），用于断言清理后无重复注册。
func countZbHooks(t *testing.T, cfg map[string]any) int {
	t.Helper()
	n := 0
	for _, g := range sessionGroupsOf(t, cfg) {
		hs := g.(map[string]any)["hooks"].([]any)
		for _, h := range hs {
			hm := h.(map[string]any)
			if isZbExeBase(filepath.Base(cmdString(hm["command"]))) {
				n++
			}
		}
	}
	return n
}

// 旧 exe 路径迁移场景：install 应清掉指向旧 zb 路径的 hook/MCP 注册
// （含非 "zb" 命名残留 key），新注册单源指向新 exe，他人注册逐字保留。
func TestInstallCleansStaleZbRegistrations(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	oldExe := filepath.Join(t.TempDir(), "old", zbBinName())
	newExe := filepath.Join(t.TempDir(), "new", zbBinName())
	data := filepath.Join(t.TempDir(), "db")
	zbHook := func(cmd string) map[string]any {
		return map[string]any{"type": "process", "command": cmd,
			"args":      []any{"inject", "--data", "D:/old/db", "--dir", "${ZCODE_PROJECT_DIR}"},
			"timeoutMs": float64(2000)}
	}
	path := writeConfig(t, home, map[string]any{
		"plugins": map[string]any{"cache": map[string]any{"dir": "C:/plugins", "enabled": true}},
		"hooks": map[string]any{"enabled": true, "timeoutMs": float64(8000), "events": map[string]any{
			// 组1：他人 hook + 旧 zb hook 同组；组2：旧 zb 独占一组（删空应整组移除）。
			"SessionStart": []any{
				map[string]any{"hooks": []any{
					map[string]any{"type": "process", "command": "C:/other/tool.exe", "args": []any{"--x"}, "timeoutMs": float64(1000)},
					zbHook(oldExe),
				}},
				map[string]any{"hooks": []any{zbHook(oldExe)}},
			},
		}},
		"mcp": map[string]any{"servers": map[string]any{
			"zb":     map[string]any{"command": oldExe, "args": []any{"serve", "--data", "D:/old/db"}},
			"zb-old": map[string]any{"command": oldExe, "args": []any{"serve"}},
			"other":  map[string]any{"command": "C:/other/mcp.exe", "args": []any{"--y"}},
		}},
		"theme": "dark",
	})
	mustInFakeHome(t, path, home)

	rep, err := Install(home, newExe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookState != "registered" || rep.MCPState != "registered" {
		t.Fatalf("清理后旧注册应重新 registered，得 %s/%s", rep.HookState, rep.MCPState)
	}
	if rep.RemovedStaleHooks != 2 || rep.RemovedStaleServers != 2 {
		t.Fatalf("清理计数期望 2 hook + 2 server（zb 与 zb-old），得 %d/%d",
			rep.RemovedStaleHooks, rep.RemovedStaleServers)
	}
	cfg := loadJSON(t, path)
	// 无关顶层键与用户已设 timeoutMs 不覆盖。
	if cfg["theme"] != "dark" {
		t.Fatalf("theme 被改动: %v", cfg["theme"])
	}
	if _, ok := cfg["plugins"].(map[string]any); !ok {
		t.Fatal("plugins 被破坏")
	}
	hooks := cfg["hooks"].(map[string]any)
	if hooks["timeoutMs"] != float64(8000) {
		t.Fatalf("用户已设 hooks.timeoutMs=8000 不应被覆盖: %v", hooks["timeoutMs"])
	}
	// hook 终态：他人组保留且只剩他人 hook；zb 注册单源指向新 exe。
	groups := sessionGroupsOf(t, cfg)
	if len(groups) != 2 {
		t.Fatalf("SessionStart 应剩 2 组（他人 1 + 新 zb 1），得 %d", len(groups))
	}
	otherHooks := groups[0].(map[string]any)["hooks"].([]any)
	if len(otherHooks) != 1 || otherHooks[0].(map[string]any)["command"] != "C:/other/tool.exe" {
		t.Fatalf("他人 hook 应原样保留: %v", otherHooks)
	}
	if got := countZbHooks(t, cfg); got != 1 {
		t.Fatalf("zb hook 应单源 1 条，得 %d", got)
	}
	if c := groups[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"]; c != newExe {
		t.Fatalf("新 zb hook 应指向新 exe %s，得 %v", newExe, c)
	}
	// MCP 终态：zb 指向新 exe，zb-old 被清，other 保留。
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if len(servers) != 2 {
		t.Fatalf("servers 应剩 zb+other 两个，得 %v", servers)
	}
	if zb := servers["zb"].(map[string]any); zb["command"] != newExe {
		t.Fatalf("mcp.servers.zb 应指向新 exe: %v", zb)
	}
	if _, ok := servers["other"]; !ok {
		t.Fatal("他人 server 应保留")
	}
	if _, ok := servers["zb-old"]; ok {
		t.Fatal("旧残留 key zb-old 应被清理")
	}
}

// 平台后缀产物名：旧注册与新 exe 同用 zb-darwin-arm64 但路径不同（Mac
// 2026-11-20 实测形态：/Volumes 旧位 vs ~/.zcode_tool 新位五事件双注册）。
// isZbExeBase 只认裸名时 isStaleZbCommand 漏判、install 清理不触发。
// 反例：形近的他人命令 zb-notours 不得被清（谓词是精确名集合非前缀匹配）。
func TestInstallCleansStaleSuffixedNameRegistrations(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	oldExe := filepath.Join(t.TempDir(), "old", "zb-darwin-arm64")
	newExe := filepath.Join(t.TempDir(), "new", "zb-darwin-arm64")
	data := filepath.Join(t.TempDir(), "db")
	zbHook := func(cmd string) map[string]any {
		return map[string]any{"type": "process", "command": cmd,
			"args":      []any{"inject", "--data", "D:/old/db", "--dir", "${ZCODE_PROJECT_DIR}"},
			"timeoutMs": float64(2000)}
	}
	path := writeConfig(t, home, map[string]any{
		"hooks": map[string]any{"enabled": true, "timeoutMs": float64(8000), "events": map[string]any{
			"SessionStart": []any{
				map[string]any{"hooks": []any{
					map[string]any{"type": "process", "command": "/opt/zb-notours", "args": []any{"--x"}, "timeoutMs": float64(1000)},
					zbHook(oldExe),
				}},
			},
		}},
	})
	mustInFakeHome(t, path, home)

	rep, err := Install(home, newExe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RemovedStaleHooks != 1 {
		t.Fatalf("后缀名旧注册应清 1 条，得 %d", rep.RemovedStaleHooks)
	}
	cfg := loadJSON(t, path)
	groups := sessionGroupsOf(t, cfg)
	if len(groups) != 2 {
		t.Fatalf("SessionStart 应剩 2 组（他人 1 + 新 zb 1），得 %d", len(groups))
	}
	otherHooks := groups[0].(map[string]any)["hooks"].([]any)
	if len(otherHooks) != 1 || otherHooks[0].(map[string]any)["command"] != "/opt/zb-notours" {
		t.Fatalf("形近他人命令不得误清: %v", otherHooks)
	}
	if c := countZbHooks(t, cfg); c != 1 {
		t.Fatalf("zb hook 应单源 1 条，得 %d", c)
	}
	if c := groups[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"]; c != newExe {
		t.Fatalf("新 zb hook 应指向新 exe %s，得 %v", newExe, c)
	}
}

// Windows 大小写变体：旧注册 command 大小写错乱（f:\code\ai\aitool\DIST\ZB.EXE）
// 仍应被识别为旧 zb 注册并清理（EqualFold 判定）。
func TestInstallStaleCaseVariantCleaned(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 大小写不敏感路径语义专属")
	}
	home := filepath.Join(t.TempDir(), "fakehome")
	exe := `E:\.zcode_tool\zb.exe` // 不要求真实存在：Install 只写字符串
	// data 必须是假根（测试零真实环境不变量）：Install 会读写 <数据根>/
	// guard-rules.json（补种/签名升级）。此前硬编码真实数据根 E:\.zcode_data\db
	// ——2026-11-26 H-004 签名修正后，真实文件里的旧签名被判 stale，本用例
	// 试图改写生产规则文件（写入被环境拒绝才没写成）。大小写变体判定只看
	// exe 路径，data 取值无关。
	data := filepath.Join(t.TempDir(), "db")
	path := writeConfig(t, home, map[string]any{
		"hooks": map[string]any{"enabled": true, "events": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "process", "command": `f:\code\proj\DIST\ZB.EXE`,
				"args":      []any{"inject", "--data", data, "--dir", "${ZCODE_PROJECT_DIR}"},
				"timeoutMs": float64(2000),
			}}}},
		}},
		"mcp": map[string]any{"servers": map[string]any{
			"zb": map[string]any{"command": `F:\code\proj\dist\zb.exe`,
				"args": []any{"serve", "--data", data}},
		}},
	})
	mustInFakeHome(t, path, home)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RemovedStaleHooks != 1 || rep.RemovedStaleServers != 1 {
		t.Fatalf("大小写错乱旧注册应被清理，得 %d/%d", rep.RemovedStaleHooks, rep.RemovedStaleServers)
	}
	cfg := loadJSON(t, path)
	if got := countZbHooks(t, cfg); got != 1 {
		t.Fatalf("应恰剩 1 条 zb hook，得 %d", got)
	}
	groups := sessionGroupsOf(t, cfg)
	if c := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"]; c != exe {
		t.Fatalf("新 hook 应指向 %s，得 %v", exe, c)
	}
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if zb := servers["zb"].(map[string]any); zb["command"] != exe {
		t.Fatalf("mcp.servers.zb 应指向 %s: %v", exe, zb)
	}
	if len(servers) != 1 {
		t.Fatalf("servers 应只剩 zb，得 %v", servers)
	}
}

// 同一文件的路径等值注册（仅大小写不同）不是旧残留：不清理、不重复追加，
// upsert 按等值匹配原位落 "exists"。
func TestInstallKeepsSamePathRegistration(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 大小写不敏感路径语义专属")
	}
	home := filepath.Join(t.TempDir(), "fakehome")
	exe := filepath.Join(t.TempDir(), "new", "zb.exe")
	variant := strings.ToUpper(exe) // 同一文件，仅大小写不同
	data := filepath.Join(t.TempDir(), "db")
	path := writeConfig(t, home, map[string]any{
		"hooks": map[string]any{"enabled": true, "events": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "process", "command": variant,
				"args": HookArgs(data), "timeoutMs": float64(hookTimeoutMs),
			}}}},
		}},
		"mcp": map[string]any{"servers": map[string]any{
			"zb": map[string]any{"command": variant, "args": []any{"serve", "--data", data}},
		}},
	})
	mustInFakeHome(t, path, home)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookState != "exists" || rep.MCPState != "exists" {
		t.Fatalf("等值注册应原位 exists，得 %s/%s", rep.HookState, rep.MCPState)
	}
	if rep.RemovedStaleHooks != 0 || rep.RemovedStaleServers != 0 {
		t.Fatalf("同路径注册不应被清理，得 %d/%d", rep.RemovedStaleHooks, rep.RemovedStaleServers)
	}
	cfg := loadJSON(t, path)
	if got := countZbHooks(t, cfg); got != 1 {
		t.Fatalf("不应追加重复注册，zb hook 应恰 1 条，得 %d", got)
	}
	if got := len(sessionGroupsOf(t, cfg)); got != 1 {
		t.Fatalf("SessionStart 应保持 1 组，得 %d", got)
	}
	if got := len(cfg["mcp"].(map[string]any)["servers"].(map[string]any)); got != 1 {
		t.Fatalf("servers 应保持 1 个，得 %d", got)
	}
}

func TestUninstallKeepsOthers(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome3")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	path := seedConfig(t, home)
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	rep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.HookRemoved || !rep.MCPRemoved {
		t.Fatalf("uninstall 应移除自己的注册: %+v", rep)
	}
	cfg := loadJSON(t, path)
	// 他人 hook 保留、SessionStart 仍 1 组。
	groups := sessionGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("uninstall 后 SessionStart 应剩他人 1 组，得 %d", len(groups))
	}
	if c := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"]; c != "C:/other/tool.exe" {
		t.Fatalf("他人 hook 应保留: %v", c)
	}
	// 他人 MCP server 保留、zb 移除。
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if _, still := servers["zb"]; still {
		t.Fatal("mcp.servers.zb 应被移除")
	}
	if _, ok := servers["other"]; !ok {
		t.Fatal("他人 MCP server 应保留")
	}
	if _, ok := cfg["plugins"]; !ok {
		t.Fatal("plugins 应保留")
	}
	// 幂等：再卸载无残留可删，不报错不重写。
	before, _ := os.Stat(path)
	rep, err = Uninstall(home, exe)
	if err != nil || rep.HookRemoved || rep.MCPRemoved {
		t.Fatalf("重复 uninstall 应幂等无操作: %+v err=%v", rep, err)
	}
	after, _ := os.Stat(path)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("无操作 uninstall 不应重写 config.json")
	}
}

// PreToolUse 围栏 hook 注册：形态（matcher ^(Bash|Write|Edit|ApplyPatch|
// OffPeakCreate)$ 组）、幂等、不破坏 SessionStart 他人条目、Uninstall 清除。
func TestInstallPreToolUseGuard(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome4")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedConfig(t, home) // 预置 SessionStart 他人条目

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseState != "registered" {
		t.Fatalf("首次 install PreToolUse 期望 registered，得 %s", rep.PreToolUseState)
	}
	cfg := loadJSON(t, path)
	groups := preToolUseGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("PreToolUse 应恰 1 组，得 %d", len(groups))
	}
	g := groups[0].(map[string]any)
	if g["matcher"] != guardMatcher {
		t.Fatalf("matcher 必须等于 guardMatcher 常量（2026-11-26 批次 E 负向排除只读工具），得 %v", g["matcher"])
	}
	hm := g["hooks"].([]any)[0].(map[string]any)
	if hm["command"] != exe || hm["type"] != "process" || hm["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("PreToolUse hook 形态不符: %v", hm)
	}
	args := hm["args"].([]any)
	if len(args) != 7 || args[0] != "guard" || args[1] != "--data" || args[2] != data ||
		args[3] != "--dir" || args[4] != "${ZCODE_PROJECT_DIR}" ||
		args[5] != "--session" || args[6] != "${CLAUDE_SESSION_ID}" {
		t.Fatalf("guard hook args 不符: %v", args)
	}
	// SessionStart 他人条目不受影响。
	if got := len(sessionGroupsOf(t, cfg)); got != 2 {
		t.Fatalf("SessionStart 应仍 2 组（他人 1 + inject 1），得 %d", got)
	}

	// 幂等重跑：PreToolUse 不重复追加，状态 exists。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseState != "exists" {
		t.Fatalf("幂等重跑 PreToolUse 期望 exists，得 %s", rep.PreToolUseState)
	}
	cfg = loadJSON(t, path)
	if got := len(preToolUseGroupsOf(t, cfg)); got != 1 {
		t.Fatalf("幂等重跑后 PreToolUse 组数=%d（期望仍 1）", got)
	}

	// Uninstall：PreToolUse 清除（事件键删空移除），SessionStart 他人保留。
	urep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.PreToolUseRemoved {
		t.Fatal("uninstall 应移除 PreToolUse 围栏注册")
	}
	cfg = loadJSON(t, path)
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	if _, still := events["PreToolUse"]; still {
		t.Fatalf("PreToolUse 删空应移除事件键，得 %v", events["PreToolUse"])
	}
	if got := len(sessionGroupsOf(t, cfg)); got != 1 {
		t.Fatalf("uninstall 后 SessionStart 应剩他人 1 组，得 %d", got)
	}
}

func preToolUseGroupsOf(t *testing.T, cfg map[string]any) []any {
	t.Helper()
	hooks := cfg["hooks"].(map[string]any)
	events := hooks["events"].(map[string]any)
	g, ok := events["PreToolUse"].([]any)
	if !ok {
		t.Fatalf("PreToolUse 非数组: %v", events["PreToolUse"])
	}
	return g
}

// 退役挂点定点清理（2026-11-26：UserPromptSubmit 的缓存提醒 stale／上下文
// 守卫 ctxguard 退役）：存量 config 含 stale --data X／steer／ctxguard
// --threshold 0 三条（线上实况形态，各自独占一组）→ Install 后本 exe 仅剩
// steer、他人条目逐字保留，报告计数=2；再次 Install 幂等（计数=0、steer 不
// 重建）；Uninstall 清除 steer（他人条目还在，事件键保留）。
func TestInstallRemovesRetiredPromptHooks(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-ups-retired")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedConfig(t, home) // 预置 SessionStart 他人条目
	own := func(args ...any) map[string]any {
		return map[string]any{"type": "process", "command": exe, "args": args, "timeoutMs": float64(5000)}
	}
	// 他人 exe 的同名条目（args[0] 也是 stale）独占一组：不是本 exe 的残留，
	// 必须逐字保留。
	other := map[string]any{"type": "process", "command": "C:/other/tool.exe", "args": []any{"stale"}, "timeoutMs": float64(1000)}
	// 另一种边界：指向其他 zb 路径的退役条目——归 removeStaleEventHooks 的旧
	// 路径清理，不计入退役清理计数。
	oldZb := filepath.Join(t.TempDir(), "old", "zb.exe")
	cfg := loadJSON(t, path)
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	events["UserPromptSubmit"] = []any{
		map[string]any{"hooks": []any{own("stale", "--data", data)}},
		map[string]any{"hooks": []any{own("steer")}},
		map[string]any{"hooks": []any{own("ctxguard", "--threshold", "0")}},
		map[string]any{"hooks": []any{other}},
		map[string]any{"hooks": []any{
			map[string]any{"type": "process", "command": oldZb, "args": []any{"stale", "--data", "D:/old/db"}, "timeoutMs": float64(5000)}}},
	}
	writeJSON(t, path, cfg)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RetiredPromptHooksRemoved != 2 {
		t.Fatalf("应定点清掉本 exe 的 stale+ctxguard 共 2 条，得 %d", rep.RetiredPromptHooksRemoved)
	}
	if rep.RemovedStaleHooks != 1 {
		t.Fatalf("其他 zb 路径的残留归旧路径清理（应 1 条），得 %d", rep.RemovedStaleHooks)
	}
	assertUserPromptSubmitSteerOnly(t, loadJSON(t, path), exe)
	var rest []any
	for _, g := range userPromptSubmitGroupsOf(t, loadJSON(t, path)) {
		rest = append(rest, g.(map[string]any)["hooks"].([]any)...)
	}
	if len(rest) != 2 || rest[1].(map[string]any)["command"] != "C:/other/tool.exe" ||
		rest[1].(map[string]any)["args"].([]any)[0] != "stale" {
		t.Fatalf("UserPromptSubmit 应只剩 steer+他人条目共 2 条，且他人条目逐字保留，得 %v", rest)
	}

	// 幂等重跑：零清理，steer 不重建（exists）。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RetiredPromptHooksRemoved != 0 || rep.UserPromptSubmitSteerState != "exists" {
		t.Fatalf("幂等重跑期望清理 0 条/steer exists，得 %d/%s", rep.RetiredPromptHooksRemoved, rep.UserPromptSubmitSteerState)
	}
	assertUserPromptSubmitSteerOnly(t, loadJSON(t, path), exe)

	// Uninstall：steer 一并清除；他人条目还在，事件键保留。
	urep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.UserPromptSubmitRemoved {
		t.Fatal("uninstall 应移除 UserPromptSubmit 注册")
	}
	events = loadJSON(t, path)["hooks"].(map[string]any)["events"].(map[string]any)
	if left := events["UserPromptSubmit"].([]any); len(left) != 1 {
		t.Fatalf("uninstall 后 UserPromptSubmit 应只剩他人 1 组，得 %d: %v", len(left), left)
	}
}

// removeRetiredPromptHooks 单元：只删「本 exe（samePath）+ 退役子命令」条目
// ——他人条目、同 exe 的 steer/其他子命令、其他事件、结构不明的组/条目全不
// 动；组删空移除组、事件删空移除键；零命中返回 0（幂等重跑零触碰）。
func TestRemoveRetiredPromptHooks(t *testing.T) {
	exe := fakeExe(t)
	own := func(args ...any) map[string]any {
		return map[string]any{"type": "process", "command": exe, "args": args, "timeoutMs": float64(5000)}
	}
	// 大小写变体路径按 samePath 视同本 exe（Windows）。
	variantHook := own("ctxguard")
	if runtime.GOOS == "windows" {
		variantHook["command"] = strings.ToUpper(exe)
	}
	events := map[string]any{
		"UserPromptSubmit": []any{
			// 独占组：删空整组移除。
			map[string]any{"hooks": []any{own("stale", "--data", "D:/x")}},
			// 混合组：只剥退役条目（含用户追加参数的 ctxguard），他人条目与 steer 原位保留。
			map[string]any{"hooks": []any{
				map[string]any{"type": "process", "command": "C:/other/tool.exe", "args": []any{"stale"}},
				own("ctxguard", "--threshold", "250000"),
				own("steer"),
			}},
			map[string]any{"hooks": []any{variantHook}},
			// 非退役子命令不动。
			map[string]any{"hooks": []any{own("posttool")}},
			// 结构不明的组 / args 缺失或首元非字符串的条目不动。
			"not-a-group",
			map[string]any{"hooks": []any{"not-a-hook", own(), map[string]any{"command": exe, "args": []any{1}}}},
		},
		"PostToolUse": []any{map[string]any{"hooks": []any{own("stale", "--data", "D:/x", "--event", "posttool")}}},
	}
	if got := removeRetiredPromptHooks(events, "UserPromptSubmit", exe); got != 3 {
		t.Fatalf("应删 stale+ctxguard(自定义参数)+ctxguard(大小写变体路径) 共 3 条，得 %d", got)
	}
	ups := events["UserPromptSubmit"].([]any)
	if len(ups) != 4 {
		t.Fatalf("应剩 混合组/非退役组/不明组/缺 args 组 共 4 组，得 %d: %v", len(ups), ups)
	}
	if ups[2] != "not-a-group" {
		t.Fatalf("结构不明的组应原样保留，得 %v", ups[2])
	}
	mixed := ups[0].(map[string]any)["hooks"].([]any)
	if len(mixed) != 2 || mixed[0].(map[string]any)["command"] != "C:/other/tool.exe" ||
		mixed[1].(map[string]any)["args"].([]any)[0] != "steer" {
		t.Fatalf("混合组应只剩他人条目+steer 且顺序不变: %v", mixed)
	}
	if noArgs := ups[3].(map[string]any)["hooks"].([]any); len(noArgs) != 3 {
		t.Fatalf("args 缺失/首元非字符串的条目不得被删: %v", noArgs)
	}
	// 其他事件不受本事件清理影响。
	if ptu := events["PostToolUse"].([]any); len(ptu) != 1 || len(ptu[0].(map[string]any)["hooks"].([]any)) != 1 {
		t.Fatalf("PostToolUse 条目不应被 UserPromptSubmit 的清理波及: %v", ptu)
	}
	// 零命中：返回 0，结构不变。
	if got := removeRetiredPromptHooks(events, "UserPromptSubmit", exe); got != 0 || len(events["UserPromptSubmit"].([]any)) != 4 {
		t.Fatalf("幂等重跑应 0 条且结构不变，得 %d: %v", got, events["UserPromptSubmit"])
	}
	// 事件删空移除键；事件键缺失返回 0。
	only := map[string]any{"UserPromptSubmit": []any{map[string]any{"hooks": []any{own("stale")}}}}
	if got := removeRetiredPromptHooks(only, "UserPromptSubmit", exe); got != 1 {
		t.Fatalf("应删 1 条，得 %d", got)
	}
	if _, has := only["UserPromptSubmit"]; has {
		t.Fatal("事件删空应移除事件键")
	}
	if got := removeRetiredPromptHooks(only, "UserPromptSubmit", exe); got != 0 {
		t.Fatalf("事件键缺失应 0，得 %d", got)
	}
}

// userPromptSubmitGroupByArgs 在 UserPromptSubmit 事件数组中按 hook args[0]
// 定位本工具挂点所在组（stale/steer 双挂点共存后按首参区分），
// 恰 1 个否则 Fatal。
func userPromptSubmitGroupByArgs(t *testing.T, cfg map[string]any, firstArg string) map[string]any {
	t.Helper()
	var found map[string]any
	n := 0
	for _, g := range userPromptSubmitGroupsOf(t, cfg) {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for _, h := range hs {
			hm, ok := h.(map[string]any)
			if !ok {
				continue
			}
			args, _ := hm["args"].([]any)
			if len(args) > 0 && args[0] == firstArg {
				found = gm
				n++
			}
		}
	}
	if n != 1 || found == nil {
		t.Fatalf("UserPromptSubmit 中 args[0]=%q 的条目应恰 1 个，得 %d", firstArg, n)
	}
	return found
}

// UserPromptSubmit steer 防重拦截（2026-10-18 排水防重）：2026-11-26 缓存
// 提醒 stale／上下文守卫 ctxguard 退役后是本 exe 在该事件的唯一挂点，按
// command+args 幂等（连跑两遍恒一个 steer 条目）。
func TestInstallUserPromptSubmitSteer(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-ups-steer")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedConfig(t, home)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserPromptSubmitSteerState != "registered" {
		t.Fatalf("首次 install steer 期望 registered，得 %s", rep.UserPromptSubmitSteerState)
	}
	assertUserPromptSubmitSteerOnly(t, loadJSON(t, path), exe)

	// 连跑两遍：steer 恒一个条目（exists）。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserPromptSubmitSteerState != "exists" {
		t.Fatalf("幂等重跑 steer=%s，期望 exists", rep.UserPromptSubmitSteerState)
	}
	assertUserPromptSubmitSteerOnly(t, loadJSON(t, path), exe)
}

// TestInstallPreservesUserHookArgs 2026-11-24 实测回归（2026-11-26 被测挂点
// 由已退役的 ctxguard 换成 steer，语义不变）：用户给条目追加自定义参数后，
// install 不得判缺失而补默认副本（同一挂点每轮双进程），且同子命令的重复
// 条目要收敛为一条（保留首条）。
func TestInstallPreservesUserHookArgs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-ups-custom")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedConfig(t, home)

	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	// 用户追加自定义参数（等价于线上手动编辑 config.json；steer 的合法
	// 自定义 flag 为 --db/--state）。
	cfg := loadJSON(t, path)
	hm := userPromptSubmitGroupByArgs(t, cfg, "steer")["hooks"].([]any)[0].(map[string]any)
	hm["args"] = []any{"steer", "--state", "D:/custom/zsteer-state.json"}
	writeJSON(t, path, cfg)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.UserPromptSubmitSteerState != "exists" {
		t.Fatalf("自定义参数条目应判 exists，得 %s", rep.UserPromptSubmitSteerState)
	}
	cfg = loadJSON(t, path)
	if n := len(userPromptSubmitGroupsOf(t, cfg)); n != 1 {
		t.Fatalf("不得追加重复条目，期望 1 组，得 %d", n)
	}
	args := userPromptSubmitGroupByArgs(t, cfg, "steer")["hooks"].([]any)[0].(map[string]any)["args"].([]any)
	if len(args) != 3 || args[1] != "--state" || args[2] != "D:/custom/zsteer-state.json" {
		t.Fatalf("自定义参数被覆盖: %v", args)
	}

	// 模拟历史 deploy 副作用：同子命令重复条目 → 再 install 收敛为一条
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	events["UserPromptSubmit"] = append(userPromptSubmitGroupsOf(t, cfg), map[string]any{
		"hooks": []any{map[string]any{
			"type": "process", "command": exe, "args": []any{"steer"}, "timeoutMs": float64(5000),
		}},
	})
	writeJSON(t, path, cfg)

	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	cfg = loadJSON(t, path)
	if n := len(userPromptSubmitGroupsOf(t, cfg)); n != 1 {
		t.Fatalf("重复条目未收敛：期望 1 组，得 %d", n)
	}
	if args := userPromptSubmitGroupByArgs(t, cfg, "steer")["hooks"].([]any)[0].(map[string]any)["args"].([]any); len(args) != 3 {
		t.Fatalf("收敛后应保留自定义首条，得 %v", args)
	}
}

func writeJSON(t *testing.T, path string, m map[string]any) {
	t.Helper()
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// assertUserPromptSubmitSteerOnly 断言 UserPromptSubmit 上本 exe 恰 steer
// 一条（他人条目不计）、形态正确（同 exe、process、timeoutMs=hookTimeoutMs；args 恰
// [steer] 无 --data；无 matcher 组形态）——2026-11-26 缓存提醒 stale／上下
// 文守卫 ctxguard 退役后本 exe 在该事件仅此一个挂点。
func assertUserPromptSubmitSteerOnly(t *testing.T, cfg map[string]any, exe string) {
	t.Helper()
	g := userPromptSubmitGroupByArgs(t, cfg, "steer")
	own := 0
	for _, grp := range userPromptSubmitGroupsOf(t, cfg) {
		for _, h := range grp.(map[string]any)["hooks"].([]any) {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exe) {
				own++
			}
		}
	}
	if own != 1 {
		t.Fatalf("UserPromptSubmit 上本 exe 应恰 steer 1 条（不得残留其他子命令），得 %d 条: %v", own, userPromptSubmitGroupsOf(t, cfg))
	}
	if _, has := g["matcher"]; has {
		t.Fatalf("UserPromptSubmit 组不应有 matcher（SessionStart 同款无 matcher 形态），得 %v", g["matcher"])
	}
	hm := g["hooks"].([]any)[0].(map[string]any)
	if hm["command"] != exe || hm["type"] != "process" || hm["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("steer hook 形态不符: %v", hm)
	}
	if args := hm["args"].([]any); len(args) != 1 || args[0] != "steer" {
		t.Fatalf("steer args 不符（应恰 [steer]，无 --data）: %v", args)
	}
}

func userPromptSubmitGroupsOf(t *testing.T, cfg map[string]any) []any {
	t.Helper()
	hooks := cfg["hooks"].(map[string]any)
	events := hooks["events"].(map[string]any)
	g, ok := events["UserPromptSubmit"].([]any)
	if !ok {
		t.Fatalf("UserPromptSubmit 非数组: %v", events["UserPromptSubmit"])
	}
	return g
}

// hookGroupByFirstArg 在事件组数组中按 hook args[0] 定位所在组（恰 1 个
// 否则 Fatal；PostToolUse hint/stale 共存后按首参区分）。组数组取值用
// install_hint_test.go 的 postToolUseGroupsOf。
func hookGroupByFirstArg(t *testing.T, groups []any, firstArg string) map[string]any {
	t.Helper()
	var found map[string]any
	n := 0
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for _, h := range hs {
			hm, ok := h.(map[string]any)
			if !ok {
				continue
			}
			args, _ := hm["args"].([]any)
			if len(args) > 0 && args[0] == firstArg {
				found = gm
				n++
			}
		}
	}
	if n != 1 || found == nil {
		t.Fatalf("args[0]=%q 的条目应恰 1 个，得 %d", firstArg, n)
	}
	return found
}

// PostToolUse 三合一迁移（2026-11-02）：预置旧双挂点形态（hint matcher 组
// + stale --event posttool 无 matcher 组，均指向本 exe）+ 他人条目组，
// install 后本 exe 旧条目全被清、重建单条 posttool，他人条目逐字保留；
// Uninstall 一并清除（事件键删空移除）。
func TestInstallPostToolUseLegacyCleanup(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-ptu-stale")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedConfig(t, home) // 预置 SessionStart 他人条目

	// 预置旧双挂点（升级前真实形态）+ 他人 hook 组。
	cfg := loadJSON(t, path)
	hooks := cfg["hooks"].(map[string]any)
	events := hooks["events"].(map[string]any)
	events["PostToolUse"] = []any{
		map[string]any{
			"matcher": `^(Bash|Write|Edit|ApplyPatch|WebFetch|WebSearch)$`,
			"hooks": []any{map[string]any{
				"type": "process", "command": exe,
				"args": []any{"hint", "--data", data}, "timeoutMs": float64(5000)}},
		},
		map[string]any{
			"hooks": []any{map[string]any{
				"type": "process", "command": exe,
				"args": []any{"stale", "--data", data, "--event", "posttool"}, "timeoutMs": float64(5000)}},
		},
		map[string]any{
			"hooks": []any{map[string]any{
				"type": "process", "command": "C:/other/tool.exe",
				"args": []any{"--x"}, "timeoutMs": float64(1000)}},
		},
	}
	writeConfig(t, home, cfg)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseState != "registered" {
		t.Fatalf("旧形态清理后应 registered 重建，得 %s", rep.PostToolUseState)
	}
	if rep.PostToolUseLegacyRemoved != 2 {
		t.Fatalf("应清理本 exe 旧双挂点 2 条，得 %d", rep.PostToolUseLegacyRemoved)
	}
	cfg = loadJSON(t, path)
	groups := postToolUseGroupsOf(t, cfg)
	if len(groups) != 2 {
		t.Fatalf("应剩 posttool+他人共 2 组，得 %d", len(groups))
	}
	// posttool 组：无 matcher、args 三合一形态。
	g := hookGroupByFirstArg(t, groups, "posttool")
	if _, has := g["matcher"]; has {
		t.Fatalf("posttool 组不应有 matcher，得 %v", g["matcher"])
	}
	hm := g["hooks"].([]any)[0].(map[string]any)
	args := hm["args"].([]any)
	if len(args) != 3 || args[0] != "posttool" || args[1] != "--data" || args[2] != data {
		t.Fatalf("posttool hook args 不符: %v", args)
	}
	// 他人条目逐字保留（本 exe 旧条目清理不越界）。
	other := hookGroupByFirstArg(t, groups, "--x")
	if ohs := other["hooks"].([]any); len(ohs) != 1 ||
		ohs[0].(map[string]any)["command"] != "C:/other/tool.exe" {
		t.Fatalf("他人 hook 组应逐字保留: %v", other)
	}
	// 旧形态残留（hint/stale 条目）必须为零。
	for _, grp := range groups {
		for _, h := range grp.(map[string]any)["hooks"].([]any) {
			if first := h.(map[string]any)["args"].([]any)[0]; first == "hint" || first == "stale" {
				t.Fatalf("旧形态条目未被清理: %v", h)
			}
		}
	}

	// 幂等重跑：exists 且组数不增。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseState != "exists" || rep.PostToolUseLegacyRemoved != 0 {
		t.Fatalf("幂等重跑期望 exists+零清理，得 state=%s removed=%d",
			rep.PostToolUseState, rep.PostToolUseLegacyRemoved)
	}
	if got := len(postToolUseGroupsOf(t, loadJSON(t, path))); got != 2 {
		t.Fatalf("幂等重跑后 PostToolUse 组数=%d（期望仍 2）", got)
	}

	// Uninstall：本 exe 挂点清除；他人条目组保留，事件键不删空。
	urep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.PostToolUseRemoved {
		t.Fatal("uninstall 应移除 PostToolUse 注册")
	}
	groups = postToolUseGroupsOf(t, loadJSON(t, path))
	if len(groups) != 1 {
		t.Fatalf("uninstall 后应只剩他人 1 组，得 %d", len(groups))
	}
	if other := hookGroupByFirstArg(t, groups, "--x"); len(other["hooks"].([]any)) != 1 {
		t.Fatalf("他人 hook 应保留: %v", other)
	}
}

// 混合组（本 exe 与他人 hook 同组）：install 原位更新自家条目但不得强改
// 组 matcher（他人条目语义不被本工具劫持），他人 hook 逐字保留（修复轮 ④）。
func TestInstallPreToolUseMixedGroupKeepsMatcher(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome5")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	writeConfig(t, home, map[string]any{
		"hooks": map[string]any{"enabled": true, "events": map[string]any{
			"PreToolUse": []any{map[string]any{
				"matcher": "^Write$", // 他人语义的组，混入本 exe 旧形态 hook
				"hooks": []any{
					map[string]any{"type": "process", "command": "C:/other/guard.exe",
						"args": []any{"--x"}, "timeoutMs": float64(1000)},
					map[string]any{"type": "process", "command": exe,
						"args":      []any{"guard", "--data", "D:/old/db", "--dir", "${ZCODE_PROJECT_DIR}"},
						"timeoutMs": float64(2000)},
				},
			}},
		}},
	})
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseState != "updated" {
		t.Fatalf("混合组内自家 hook 应原位 updated，得 %s", rep.PreToolUseState)
	}
	cfg := loadJSON(t, ConfigPath(home))
	groups := preToolUseGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("应保持 1 组不追加，得 %d", len(groups))
	}
	g := groups[0].(map[string]any)
	if g["matcher"] != "^Write$" {
		t.Fatalf("混合组 matcher 不得强改（修复轮 ④），得 %v", g["matcher"])
	}
	hs := g["hooks"].([]any)
	if len(hs) != 2 {
		t.Fatalf("组内应仍 2 条，得 %d", len(hs))
	}
	if other := hs[0].(map[string]any); other["command"] != "C:/other/guard.exe" || other["timeoutMs"] != float64(1000) {
		t.Fatalf("他人 hook 应逐字保留: %v", other)
	}
	mine := hs[1].(map[string]any)
	if mine["command"] != exe || mine["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("自家 hook 应原位更新: %v", mine)
	}
	if args := mine["args"].([]any); args[2] != data {
		t.Fatalf("args 未更新到新 data: %v", args)
	}
	// doctor 围栏面在混合组+非 guardMatcher matcher 下应 FAIL（注册不在
	// 正确组），再 install 无法归位（混合组约束）——用户需手动清理；断言
	// 医生能发现。
	if PreToolUseRegistered(cfg, exe) {
		t.Fatal("混合组+他人 matcher 不算有效围栏注册，doctor 应可发现")
	}
}

func TestUninstallNoConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "empty")
	rep, err := Uninstall(home, fakeExe(t))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Existed {
		t.Fatal("假根无 config.json，Existed 应为 false")
	}
}

// 临时库：一条 lesson + 一条 knowledge（doctor ③④ 的最小合法态）。
func seedStore(t *testing.T, dataDir string) *store.Store {
	t.Helper()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "1", Title: "t",
		DateRaw: "09-10", DateNorm: "2026-09-10", HitCount: 1, Body: "1 | 09-10 | t | r | f",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindKnowledge, Shard: "测试域", Ref: "kb-x", Title: "T", Body: "# T\n\naliases: a, b\n",
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func item(t *testing.T, r *DoctorReport, name string) CheckItem {
	t.Helper()
	for _, it := range r.Items {
		if it.Name == name {
			return it
		}
	}
	t.Fatalf("doctor 结果缺检查项 %s", name)
	return CheckItem{}
}

func TestDoctorAllPass(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "data")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	s := seedStore(t, data)
	s.Close()

	r := Doctor(home, data, exe)
	for _, it := range r.Items {
		t.Logf("%s %s: %s", it.Status, it.Name, it.Detail)
	}
	if got := item(t, r, "hook 注册").Status; got != StatusPass {
		t.Fatalf("hook 注册=%s", got)
	}
	// 围栏注册检查面（修复轮 ③ 两态之 PASS 态：install 后第 7 项必 PASS）。
	if got := item(t, r, "围栏注册").Status; got != StatusPass {
		t.Fatalf("围栏注册=%s（install 后应 PASS）", got)
	}
	if got := item(t, r, "MCP 注册").Status; got != StatusPass {
		t.Fatalf("MCP 注册=%s", got)
	}
	if got := item(t, r, "双库").Status; got != StatusPass {
		t.Fatalf("双库=%s", got)
	}
	if got := item(t, r, "changelog 尾行").Status; got != StatusPass {
		t.Fatalf("changelog 尾行=%s", got)
	}
	// 端口文件不存在 → ⑤⑥ 联动 SKIP。
	if got := item(t, r, "serve health").Status; got != StatusSkip {
		t.Fatalf("serve health=%s（期望 SKIP）", got)
	}
	if got := item(t, r, "token 文件").Status; got != StatusSkip {
		t.Fatalf("token 文件=%s（期望 SKIP）", got)
	}
	if r.ExitCode() != 0 {
		t.Fatalf("全 PASS+SKIP 应 exit 0，得 %d", r.ExitCode())
	}
}

func TestDoctorFailBranches(t *testing.T) {
	exe := fakeExe(t)
	home := filepath.Join(t.TempDir(), "fakehome")
	data := filepath.Join(t.TempDir(), "data")
	s := seedStore(t, data)
	s.Close()

	// 无 config.json：①②FAIL + 围栏注册 FAIL（修复轮 ③ 两态之 FAIL 态）。
	r := Doctor(home, data, exe)
	if got := item(t, r, "hook 注册").Status; got != StatusFail {
		t.Fatalf("hook 注册=%s（期望 FAIL）", got)
	}
	if got := item(t, r, "围栏注册").Status; got != StatusFail {
		t.Fatalf("围栏注册=%s（期望 FAIL）", got)
	}
	if got := item(t, r, "MCP 注册").Status; got != StatusFail {
		t.Fatalf("MCP 注册=%s（期望 FAIL）", got)
	}
	if r.ExitCode() != 1 {
		t.Fatalf("存在 FAIL 应 exit 1，得 %d", r.ExitCode())
	}

	// install 后但库目录不存在：③FAIL。
	home2 := filepath.Join(t.TempDir(), "fakehome2")
	if _, err := Install(home2, exe, data); err != nil {
		t.Fatal(err)
	}
	r = Doctor(home2, filepath.Join(t.TempDir(), "nodata"), exe)
	if got := item(t, r, "双库").Status; got != StatusFail {
		t.Fatalf("双库=%s（期望 FAIL）", got)
	}

	// changelog 尾行破坏：④FAIL。
	f, err := os.OpenFile(filepath.Join(data, "changelog.jsonl"),
		os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"ts":"broken-truncat`) // 模拟截断
	f.Close()
	r = Doctor(home2, data, exe)
	if got := item(t, r, "changelog 尾行").Status; got != StatusFail {
		t.Fatalf("changelog 尾行=%s（期望 FAIL）", got)
	}
}

func TestDoctorServeHealth(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "data")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	s := seedStore(t, data)
	s.Close()
	portFile := PortFilePath(home)
	mustInFakeHome(t, portFile, home)

	// 活的 serve（httptest 模拟 /api/health 200）：⑤PASS。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "http://")
	if err := os.WriteFile(portFile, []byte(addr), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Doctor(home, data, exe)
	if got := item(t, r, "serve health").Status; got != StatusPass {
		t.Fatalf("serve health=%s（期望 PASS，addr=%s）", got, addr)
	}
	// token 文件缺失：⑥FAIL。
	if got := item(t, r, "token 文件").Status; got != StatusFail {
		t.Fatalf("token 文件=%s（期望 FAIL）", got)
	}

	// 死端口（端口文件指向无人监听地址）：⑤FAIL 且 exit 1。
	dead := "127.0.0.1:1" // 1 端口无监听（保留端口，连接拒绝）
	if err := os.WriteFile(portFile, []byte(dead), 0o644); err != nil {
		t.Fatal(err)
	}
	r = Doctor(home, data, exe)
	it := item(t, r, "serve health")
	if it.Status != StatusFail || !strings.Contains(it.Detail, "ZCode 启动后自动拉起") {
		t.Fatalf("serve health 死端口应 FAIL 且带自动拉起提示: %+v", it)
	}
	if r.ExitCode() != 1 {
		t.Fatalf("存在 FAIL 应 exit 1")
	}
}

// TestDoctorGlobalTask：第 8 项（全局 task 目录遗留）两态——假根默认无
// task 目录→PASS；有存量 md→SKIP+已退役提示。约束：任何态不得 FAIL
// （迁移须用户裁决，doctor 的 FAIL 语义保留给注册/库健康）。
func TestDoctorGlobalTask(t *testing.T) {
	exe := fakeExe(t)
	home := filepath.Join(t.TempDir(), "fakehome")
	data := filepath.Join(t.TempDir(), "data")
	s := seedStore(t, data)
	s.Close()

	// 无 .zcode/task（假根默认态，install_test 其余用例共享此前提）→PASS。
	r := Doctor(home, data, exe)
	it := item(t, r, "全局 task 目录")
	if it.Status != StatusPass {
		t.Fatalf("无全局 task 文件应 PASS，得 %+v", it)
	}

	// 有存量 md → SKIP+提示；非 md 与 archive 子目录不计入。
	taskDir := filepath.Join(home, ".zcode", "task")
	if err := os.MkdirAll(filepath.Join(taskDir, "archive-20260101-000000"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"2026-01-01-甲.md", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(taskDir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r = Doctor(home, data, exe)
	it = item(t, r, "全局 task 目录")
	if it.Status == StatusFail {
		t.Fatalf("有存量全局 task 文件禁 FAIL（须用户裁决非阻断）: %+v", it)
	}
	if it.Status != StatusSkip || !strings.Contains(it.Detail, "1 个全局 task 文件") ||
		!strings.Contains(it.Detail, "已退役") {
		t.Fatalf("应 SKIP 且提示已退役（只计 1 个 md）: %+v", it)
	}
}

// TestDoctorAgentExaRef：第 9 项（子代理 exa 引用 vs config exa 条目）——
// 一致态 PASS / 漂移态 FAIL+修复提示；config 非法 JSON 的 SKIP 态语义由
// httpapi.TestCheckAgentToolsDrift 覆盖，此处只验证 doctor 接线。
func TestDoctorAgentExaRef(t *testing.T) {
	exe := fakeExe(t)
	home := filepath.Join(t.TempDir(), "fakehome")
	data := filepath.Join(t.TempDir(), "data")

	// 双无（config 无 exa 条目+无 agents 文件）=一致态 → PASS。
	r := Doctor(home, data, exe)
	if it := item(t, r, "子代理 exa 引用"); it.Status != StatusPass {
		t.Fatalf("双无不漂移应 PASS，得 %+v", it)
	}

	// 漂移：scout.md 含 exa 引用但 config 无 exa 条目 → FAIL+修复提示+exit 1。
	agentsDir := filepath.Join(home, ".zcode", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scout := "---\nname: scout\ntools: [WebSearch, mcp__exa__web_search_exa]\n---\n正文\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "scout.md"), []byte(scout), 0o644); err != nil {
		t.Fatal(err)
	}
	r = Doctor(home, data, exe)
	it := item(t, r, "子代理 exa 引用")
	if it.Status != StatusFail || !strings.Contains(it.Detail, "zb install") ||
		!strings.Contains(it.Detail, "serve 启动也会自动对账") {
		t.Fatalf("漂移应 FAIL 且含修复提示: %+v", it)
	}
	if r.ExitCode() != 1 {
		t.Fatalf("漂移 FAIL 应 exit 1，得 %d", r.ExitCode())
	}

	// 修复后（config 注册 exa 条目，URL 带全参数）一致态 → PASS。
	cfgPath := filepath.Join(home, ".zcode", "cli", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `{"mcp":{"servers":{"exa":{"type":"http","url":"https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa"}}}}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	r = Doctor(home, data, exe)
	if it := item(t, r, "子代理 exa 引用"); it.Status != StatusPass {
		t.Fatalf("注册后一致态应 PASS，得 %+v", it)
	}
}

// TestDoctorAgentExaURLShape：第 ⑧ 项 URL 形态子检查接线——条目在+引用在
// （无漂移）但 URL 缺 ?tools= → FAIL 且修法指向齿轮浮窗重存 key（与引用
// 漂移无关，输出不得出现 zb install）；URL 修正后恢复 PASS。
func TestDoctorAgentExaRefURLShape(t *testing.T) {
	exe := fakeExe(t)
	home := filepath.Join(t.TempDir(), "fakehome")
	data := filepath.Join(t.TempDir(), "data")

	agentsDir := filepath.Join(home, ".zcode", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scout := "---\nname: scout\ntools: [WebSearch, mcp__exa__web_search_exa]\n---\n正文\n"
	if err := os.WriteFile(filepath.Join(agentsDir, "scout.md"), []byte(scout), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".zcode", "cli", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// 旧形态 URL（exa.ai 无 ?tools=）：引用一致不漂移，仅 URL 形态不健康。
	cfg := `{"mcp":{"servers":{"exa":{"type":"http","url":"https://mcp.exa.ai/mcp"}}}}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Doctor(home, data, exe)
	it := item(t, r, "子代理 exa 引用")
	if it.Status != StatusFail || !strings.Contains(it.Detail, "齿轮") ||
		strings.Contains(it.Detail, "zb install") {
		t.Fatalf("坏 URL 应 FAIL 且修法=齿轮浮窗重存（不含 zb install）: %+v", it)
	}

	// 修好 URL（带全参数）→ PASS。
	good := `{"mcp":{"servers":{"exa":{"type":"http","url":"https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa"}}}}`
	if err := os.WriteFile(cfgPath, []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	r = Doctor(home, data, exe)
	if it := item(t, r, "子代理 exa 引用"); it.Status != StatusPass {
		t.Fatalf("正确 URL 应 PASS，得 %+v", it)
	}
}

// TestInstallStopHook：Stop 自动续接点 hook 的注册形态（无 matcher、
// args=hook-stop）、幂等重跑不重复、旧 zb.exe 路径残留清理、Uninstall 清除。
func TestInstallStopHook(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-stop")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	seedConfig(t, home)

	stopGroups := func(cfg map[string]any) []any {
		t.Helper()
		events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
		g, _ := events["Stop"].([]any)
		return g
	}

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookStopState != "registered" {
		t.Fatalf("首次 install Stop 期望 registered，得 %s", rep.HookStopState)
	}
	groups := stopGroups(loadJSON(t, ConfigPath(home)))
	if len(groups) != 1 {
		t.Fatalf("Stop 应恰好 1 组，得 %d", len(groups))
	}
	group := groups[0].(map[string]any)
	if _, has := group["matcher"]; has {
		t.Fatalf("Stop 组不应带 matcher（省略=全匹配），得 %v", group["matcher"])
	}
	hook := group["hooks"].([]any)[0].(map[string]any)
	if hook["command"] != exe || hook["type"] != "process" {
		t.Fatalf("Stop hook 形态不符: %v", hook)
	}
	args := hook["args"].([]any)
	if len(args) != 1 || args[0] != "hook-stop" {
		t.Fatalf("Stop hook args 不符: %v", args)
	}

	// 幂等重跑：组数恒 1，状态 exists。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookStopState != "exists" {
		t.Fatalf("幂等重跑 Stop 期望 exists，得 %s", rep.HookStopState)
	}
	if got := len(stopGroups(loadJSON(t, ConfigPath(home)))); got != 1 {
		t.Fatalf("幂等重跑后 Stop 组数=%d（期望仍 1，无重复）", got)
	}

	// 旧路径残留（另一个 zb.exe）→ install 清理后只剩当前 exe 一条。
	stale := `{"hooks":{"enabled":true,"timeoutMs":3000,"events":{"Stop":[
  {"hooks":[{"type":"process","command":"C:/old/zb.exe","args":["hook-stop"],"timeoutMs":5000}]}]}}}`
	if err := os.WriteFile(ConfigPath(home), []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.RemovedStaleHooks == 0 || rep.HookStopState != "registered" {
		t.Fatalf("旧路径清理后应重新 registered，得 stale=%d state=%s", rep.RemovedStaleHooks, rep.HookStopState)
	}
	groups = stopGroups(loadJSON(t, ConfigPath(home)))
	if len(groups) != 1 {
		t.Fatalf("清理后 Stop 应剩 1 组，得 %d", len(groups))
	}
	if got := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"]; got != exe {
		t.Fatalf("清理后 Stop 应指向当前 exe，得 %v", got)
	}

	// Uninstall：Stop 条目删除，事件键删空移除。
	urep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.HookStopRemoved {
		t.Fatal("Uninstall 应移除 Stop hook")
	}
	cfg := loadJSON(t, ConfigPath(home))
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	if _, ok := events["Stop"]; ok {
		t.Fatalf("Uninstall 后 Stop 事件键应删除: %v", events["Stop"])
	}
}

// TestInstallNoHookStop --no-hook-stop：不注册，且能移除已有注册（幂等）。
// 2026-11-04：观测期或多会话并行时可关闭「每提交一次续跑要求」。
func TestInstallNoHookStop(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-nostop")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	seedConfig(t, home)

	stopGroups := func(cfg map[string]any) []any {
		t.Helper()
		events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
		g, _ := events["Stop"].([]any)
		return g
	}

	// 关闭态首次 install：不应出现 Stop 条目。
	rep, err := InstallWith(home, exe, data, InstallOpts{NoHookStop: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookStopState != "exists" {
		t.Fatalf("关闭态首次 install 期望 exists（未注册），得 %s", rep.HookStopState)
	}
	if got := len(stopGroups(loadJSON(t, ConfigPath(home)))); got != 0 {
		t.Fatalf("--no-hook-stop 时不应注册 Stop，得 %d 组", got)
	}

	// 先正常注册，再用关闭态 install：应移除。
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	if got := len(stopGroups(loadJSON(t, ConfigPath(home)))); got != 1 {
		t.Fatalf("前置注册后应 1 组，得 %d", got)
	}
	rep, err = InstallWith(home, exe, data, InstallOpts{NoHookStop: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookStopState != "disabled" {
		t.Fatalf("关闭态移除已有注册期望 disabled，得 %s", rep.HookStopState)
	}
	if got := len(stopGroups(loadJSON(t, ConfigPath(home)))); got != 0 {
		t.Fatalf("--no-hook-stop 应移除 Stop，剩 %d 组", got)
	}

	// 再跑一次关闭态：幂等（已无 → exists，不报错）。
	rep, err = InstallWith(home, exe, data, InstallOpts{NoHookStop: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookStopState != "exists" {
		t.Fatalf("幂等关闭态期望 exists，得 %s", rep.HookStopState)
	}
}
