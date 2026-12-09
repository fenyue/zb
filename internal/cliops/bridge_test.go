// bridge_test.go：桥接条目的 adopt/detach/status 与 install 刷新（全程假根，
// 不触碰真实 ~/.zcode 与真实 config.json）。
package cliops

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"zb/internal/mcpbridge"
)

const testBridgeExaURL = "https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa&dynamicHighlights=true"

// bridgeSeedConfig 写含无关顶层键 + 另一个 MCP server 的假根 config，
// 返回 (config 路径, exa 原始条目快照)。
func bridgeSeedConfig(t *testing.T, home string, exa map[string]any) (string, map[string]any) {
	t.Helper()
	path := ConfigPath(home)
	cfg := map[string]any{
		"plugins": map[string]any{"cache": map[string]any{"dir": "C:/plugins", "enabled": true}},
		"theme":   "dark",
		"custom":  map[string]any{"keep": true, "n": float64(7)},
		"mcp": map[string]any{"servers": map[string]any{
			"other": map[string]any{"command": "C:/other/mcp.exe", "args": []any{"--y"}},
		}},
	}
	if exa != nil {
		cfg["mcp"].(map[string]any)["servers"].(map[string]any)["exa"] = exa
	}
	if err := saveConfigAtomic(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var loaded map[string]any
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]any
	if exa != nil {
		eb, mErr := json.Marshal(loaded["mcp"].(map[string]any)["servers"].(map[string]any)["exa"])
		if mErr != nil {
			t.Fatal(mErr)
		}
		if uErr := json.Unmarshal(eb, &snapshot); uErr != nil {
			t.Fatal(uErr)
		}
	}
	return path, snapshot
}

func bridgeServersOf(t *testing.T, path string) (map[string]any, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg, cfg["mcp"].(map[string]any)["servers"].(map[string]any)
}

func TestBridgeAdoptDetachRoundTrip(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	if err := os.WriteFile(exe, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbDir := filepath.Join(t.TempDir(), "data", "db")
	original := map[string]any{
		"type":      "http",
		"url":       testBridgeExaURL,
		"headers":   map[string]any{"x-api-key": "old-key-123456"},
		"timeoutMs": float64(60000),
		"enabled":   true,
	}
	path, beforeExa := bridgeSeedConfig(t, home, original)
	beforeCfg, beforeServers := bridgeServersOf(t, path)
	beforeOther := beforeServers["other"]

	changed, err := BridgeAdopt(path, exe, dbDir, "exa")
	if err != nil || !changed {
		t.Fatalf("adopt: changed=%v err=%v", changed, err)
	}
	cfg, servers := bridgeServersOf(t, path)
	entry := servers["exa"].(map[string]any)
	if !mcpbridge.IsBridged(entry) {
		t.Fatalf("adopt 后不是桥接形态: %v", entry)
	}
	if !samePath(entry["command"].(string), exe) {
		t.Fatalf("command=%v want %v", entry["command"], exe)
	}
	spec, orig, err := mcpbridge.ParseBridged(entry)
	if err != nil {
		t.Fatalf("ParseBridged: %v", err)
	}
	if spec.URL != testBridgeExaURL || spec.Headers["x-api-key"] != "old-key-123456" {
		t.Fatalf("spec 内容不对: %+v", spec)
	}
	if !reflect.DeepEqual(orig, beforeExa) {
		t.Fatalf("ZB_BRIDGE_ORIGINAL 与原条目不等\nwant: %v\ngot:  %v", beforeExa, orig)
	}
	// 其它顶层键与其它 server 条目逐键不变。
	if !reflect.DeepEqual(cfg["plugins"], beforeCfg["plugins"]) || cfg["theme"] != "dark" {
		t.Fatalf("无关顶层键被改动: %v", cfg)
	}
	if !reflect.DeepEqual(cfg["custom"], beforeCfg["custom"]) {
		t.Fatalf("自定义顶层键被改动: %v", cfg["custom"])
	}
	if !reflect.DeepEqual(servers["other"], beforeOther) {
		t.Fatalf("其它 server 条目被改动: %v", servers["other"])
	}

	// 幂等：已桥接再 adopt → changed=false 且不写盘。
	st1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err = BridgeAdopt(path, exe, dbDir, "exa")
	if err != nil || changed {
		t.Fatalf("重复 adopt 应幂等: changed=%v err=%v", changed, err)
	}
	st2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("重复 adopt 不应写盘")
	}

	// detach：还原原条目（含全部原始键）。
	changed, err = BridgeDetach(path, "exa")
	if err != nil || !changed {
		t.Fatalf("detach: changed=%v err=%v", changed, err)
	}
	_, servers = bridgeServersOf(t, path)
	got := servers["exa"].(map[string]any)
	if mcpbridge.IsBridged(got) {
		t.Fatalf("detach 后仍是桥接形态: %v", got)
	}
	if !reflect.DeepEqual(got, beforeExa) {
		t.Fatalf("detach 未还原原条目\nwant: %v\ngot:  %v", beforeExa, got)
	}
	_, servers = bridgeServersOf(t, path)
	if !reflect.DeepEqual(servers["other"], beforeOther) {
		t.Fatalf("detach 改动了其它 server: %v", servers["other"])
	}
	changed, err = BridgeDetach(path, "exa")
	if err != nil || changed {
		t.Fatalf("非桥接 detach 应幂等: changed=%v err=%v", changed, err)
	}
}

func TestBridgeAdoptMissingEntryIsError(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	path, _ := bridgeSeedConfig(t, home, nil)
	st1, _ := os.Stat(path)
	changed, err := BridgeAdopt(path, filepath.Join(t.TempDir(), "zb.exe"), filepath.Join(t.TempDir(), "db"), "exa")
	if changed {
		t.Fatal("条目不存在不应 changed=true")
	}
	if !errors.Is(err, ErrBridgeEntryNotFound) {
		t.Fatalf("err = %v, want ErrBridgeEntryNotFound（名字打错不能当成功）", err)
	}
	st2, _ := os.Stat(path)
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("条目不存在不应写盘")
	}
	// detach 不存在条目仍是幂等无操作。
	changed, err = BridgeDetach(path, "exa")
	if err != nil || changed {
		t.Fatalf("detach 不存在条目应无操作: changed=%v err=%v", changed, err)
	}
}

// TestBridgeAdoptRefreshesBridged：已桥接条目再次 adopt 时按当前 exe/数据目录
// 原地重建 command/args（不是静默 changed=false）；值已最新才不写盘。
func TestBridgeAdoptRefreshesBridged(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe1 := filepath.Join(t.TempDir(), "old", "zb.exe")
	exe2 := filepath.Join(t.TempDir(), "new", "zb.exe")
	db1 := filepath.Join(t.TempDir(), "data1", "db")
	db2 := filepath.Join(t.TempDir(), "data2", "db")
	original := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
	path, _ := bridgeSeedConfig(t, home, original)
	if changed, err := BridgeAdopt(path, exe1, db1, "exa"); err != nil || !changed {
		t.Fatalf("首次 adopt: changed=%v err=%v", changed, err)
	}
	// 换 exe 与数据目录 → changed=true 且 command/args 刷新。
	changed, err := BridgeAdopt(path, exe2, db2, "exa")
	if err != nil || !changed {
		t.Fatalf("已桥接刷新: changed=%v err=%v", changed, err)
	}
	_, servers := bridgeServersOf(t, path)
	entry := servers["exa"].(map[string]any)
	if !samePath(entry["command"].(string), exe2) {
		t.Fatalf("command 未刷新: %v", entry["command"])
	}
	spec, orig, perr := mcpbridge.ParseBridged(entry)
	if perr != nil {
		t.Fatal(perr)
	}
	if spec.URL != testBridgeExaURL {
		t.Fatalf("刷新改动了上游 spec: %+v", spec)
	}
	if orig["url"] != testBridgeExaURL {
		t.Fatalf("刷新改动了 ORIGINAL: %v", orig)
	}
	args, _ := entry["args"].([]any)
	if len(args) != 5 || args[2] != db2 {
		t.Fatalf("args 的 --data 未刷新: %v", args)
	}
	// 已是当前值 → 不写盘。
	st1, _ := os.Stat(path)
	changed, err = BridgeAdopt(path, exe2, db2, "exa")
	if err != nil || changed {
		t.Fatalf("已最新应幂等: changed=%v err=%v", changed, err)
	}
	st2, _ := os.Stat(path)
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("已最新不应写盘")
	}
}

// TestBridgeAdoptBridgedBrokenEnvErrors：已桥接但 env 损坏时 adopt 必须显式
// 报错（不能静默 changed=false 让操作面误以为成功）。
func TestBridgeAdoptBridgedBrokenEnvErrors(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	db := filepath.Join(t.TempDir(), "db")
	broken := map[string]any{
		"type": "stdio", "command": exe,
		"args": []any{"bridge", "--data", db, "--name", "exa"},
		"env":  map[string]any{mcpbridge.EnvUpstream: "not-json", mcpbridge.EnvOriginal: "{}"},
	}
	path, _ := bridgeSeedConfig(t, home, broken)
	if _, err := BridgeAdopt(path, exe, db, "exa"); err == nil {
		t.Fatal("env 损坏应显式报错")
	}
}

func TestBridgeAdoptBackupRolling(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	dbDir := filepath.Join(t.TempDir(), "data", "db")
	original := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "old-key-123456"}}
	path, _ := bridgeSeedConfig(t, home, original)

	for i := 0; i < bridgeBackupKeep+2; i++ {
		if changed, err := BridgeAdopt(path, exe, dbDir, "exa"); err != nil || !changed {
			t.Fatalf("第 %d 次 adopt: changed=%v err=%v", i, changed, err)
		}
		if changed, err := BridgeDetach(path, "exa"); err != nil || !changed {
			t.Fatalf("第 %d 次 detach: changed=%v err=%v", i, changed, err)
		}
	}
	backups, err := filepath.Glob(path + ".bridge.bak-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != bridgeBackupKeep {
		t.Fatalf("备份应滚动保留 %d 份，得 %d: %v", bridgeBackupKeep, len(backups), backups)
	}
}

func TestBridgeStatusStates(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	if err := os.WriteFile(exe, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataRoot := t.TempDir()
	dbDir := filepath.Join(dataRoot, "db")
	original := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
	path, _ := bridgeSeedConfig(t, home, original)
	if _, err := BridgeAdopt(path, exe, dbDir, "exa"); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(dataRoot, "bridge", "exa", mcpbridge.CacheFileName)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(cachePath, old, old); err != nil {
		t.Fatal(err)
	}
	list, err := BridgeStatuses(path, exe, dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应列出 2 个条目，得 %d: %+v", len(list), list)
	}
	byName := map[string]BridgeStatus{}
	for _, st := range list {
		byName[st.Name] = st
	}
	if byName["exa"].State != "bridged" || !byName["exa"].ExeExists || byName["exa"].CacheAge < time.Minute {
		t.Fatalf("exa 状态不对: %+v", byName["exa"])
	}
	if !byName["exa"].CommandMatches {
		t.Fatalf("command 应等于当前 exe: %+v", byName["exa"])
	}
	if byName["other"].State != "direct" {
		t.Fatalf("other 应为 direct: %+v", byName["other"])
	}
}

func TestInstallRefreshesBridgeEntry(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	oldExe := filepath.Join(t.TempDir(), "old", "zb.exe")
	newExe := filepath.Join(t.TempDir(), "new", "zb.exe")
	dbDir := filepath.Join(t.TempDir(), "data", "db")
	bridged := map[string]any{
		"type":    "http",
		"url":     testBridgeExaURL,
		"headers": map[string]any{"x-api-key": "k"},
	}
	if err := mcpbridge.BuildBridged(bridged, oldExe, dbDir, "exa"); err != nil {
		t.Fatal(err)
	}
	path, _ := bridgeSeedConfig(t, home, bridged)
	// 另一个指向旧 zb.exe 路径的 serve 条目应被当旧注册清理。
	cfg, servers := bridgeServersOf(t, path)
	servers["oldsrv"] = map[string]any{"type": "stdio", "command": oldExe, "args": []any{"serve"}}
	if err := saveConfigAtomic(path, cfg); err != nil {
		t.Fatal(err)
	}

	rep, err := Install(home, newExe, dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BridgeRefreshed != 1 {
		t.Fatalf("BridgeRefreshed=%d want 1", rep.BridgeRefreshed)
	}
	if rep.RemovedStaleServers != 1 {
		t.Fatalf("RemovedStaleServers=%d want 1", rep.RemovedStaleServers)
	}
	_, servers = bridgeServersOf(t, path)
	entry, ok := servers["exa"].(map[string]any)
	if !ok || !mcpbridge.IsBridged(entry) {
		t.Fatalf("install 后桥接条目丢失: %v", servers)
	}
	if !samePath(entry["command"].(string), newExe) {
		t.Fatalf("桥接条目 command 未刷新: %v", entry["command"])
	}
	if _, has := servers["oldsrv"]; has {
		t.Fatal("其他路径 zb.exe 条目应被清理")
	}
	// 幂等：再跑 install 不再刷新。
	rep, err = Install(home, newExe, dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BridgeRefreshed != 0 {
		t.Fatalf("重复 install BridgeRefreshed=%d want 0", rep.BridgeRefreshed)
	}
}

func TestRemoveStaleMCPServersKeepsBridgeOfCurrentExe(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "zb.exe")
	other := filepath.Join(t.TempDir(), "other", "zb.exe")
	bridged := map[string]any{"type": "http", "url": "https://x/mcp"}
	if err := mcpbridge.BuildBridged(bridged, exe, filepath.Join(t.TempDir(), "db"), "exa"); err != nil {
		t.Fatal(err)
	}
	staleBridge := map[string]any{"type": "http", "url": "https://x/mcp"}
	if err := mcpbridge.BuildBridged(staleBridge, other, filepath.Join(t.TempDir(), "db"), "exa2"); err != nil {
		t.Fatal(err)
	}
	servers := map[string]any{
		"exa":   bridged,
		"exa2":  staleBridge,
		"other": map[string]any{"command": "C:/other/mcp.exe"},
	}
	if n := removeStaleMCPServers(servers, exe); n != 1 {
		t.Fatalf("removeStaleMCPServers=%d want 1", n)
	}
	if _, has := servers["exa"]; !has {
		t.Fatal("指向本 exe 的桥接条目被误删")
	}
	if _, has := servers["exa2"]; has {
		t.Fatal("指向其他 exe 的桥接条目应被当旧注册清理")
	}
	if _, has := servers["other"]; !has {
		t.Fatal("他人 server 被误删")
	}
}

func TestDoctorBridgeCheck(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		bridgeSeedConfig(t, home, nil)
		rep := Doctor(home, filepath.Join(t.TempDir(), "db"), filepath.Join(t.TempDir(), "zb.exe"))
		it := findItem(rep, "桥接入口")
		if it == nil {
			t.Fatal("doctor 缺少桥接入口检查项")
		}
		if it.Status != StatusSkip {
			t.Fatalf("未 adopt 应为 SKIP: %+v", it)
		}
	})
	t.Run("broken", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		exe := filepath.Join(t.TempDir(), "zb.exe")
		entry := map[string]any{
			"type": "stdio", "command": exe,
			"args": []any{"bridge", "--data", filepath.Join(t.TempDir(), "db"), "--name", "exa"},
			"env":  map[string]any{mcpbridge.EnvUpstream: "not-json", mcpbridge.EnvOriginal: "{}"},
		}
		path, _ := bridgeSeedConfig(t, home, entry)
		cfg, servers := bridgeServersOf(t, path)
		servers["exa2"] = map[string]any{
			"type": "stdio", "command": exe,
			"args": []any{"bridge", "--data", filepath.Join(t.TempDir(), "db"), "--name", "exa2"},
			"env":  map[string]any{mcpbridge.EnvUpstream: "not-json", mcpbridge.EnvOriginal: "{}"},
		}
		if err := saveConfigAtomic(path, cfg); err != nil {
			t.Fatal(err)
		}
		rep := Doctor(home, filepath.Join(t.TempDir(), "db"), exe)
		it := findItem(rep, "桥接入口")
		if it == nil || it.Status != StatusFail {
			t.Fatalf("env 解析失败应 FAIL: %+v", it)
		}
		if strings.Contains(it.Detail, "not-json") {
			t.Fatalf("detail 不应回显 env 原始值: %s", it.Detail)
		}
		// 修复文案必须按实际失败项列名（不能只提 names[0]），并给出备份救援。
		if !strings.Contains(it.Detail, "exa2") || !strings.Contains(it.Detail, "bridge.bak") {
			t.Fatalf("修复文案缺失败项/备份指引: %s", it.Detail)
		}
	})
	t.Run("valid", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		exe := filepath.Join(t.TempDir(), "zb.exe")
		if err := os.WriteFile(exe, []byte("fake"), 0o755); err != nil {
			t.Fatal(err)
		}
		dataRoot := t.TempDir()
		dbDir := filepath.Join(dataRoot, "db")
		if err := os.MkdirAll(dbDir, 0o755); err != nil {
			t.Fatal(err)
		}
		entry := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
		if err := mcpbridge.BuildBridged(entry, exe, dbDir, "exa"); err != nil {
			t.Fatal(err)
		}
		bridgeSeedConfig(t, home, entry)
		cachePath := filepath.Join(dataRoot, "bridge", "exa", mcpbridge.CacheFileName)
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cachePath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		rep := Doctor(home, dbDir, exe)
		it := findItem(rep, "桥接入口")
		if it == nil || it.Status != StatusPass {
			t.Fatalf("桥接健康应 PASS: %+v", it)
		}
		if !strings.Contains(it.Detail, "缓存") {
			t.Fatalf("detail 应含缓存年龄: %s", it.Detail)
		}
	})
}

// withWarmPolicy 临时把 adopt 预热策略换成毫秒/秒级（测试不真等 10s→20s）。
func withWarmPolicy(t *testing.T, p mcpbridge.Policy) {
	t.Helper()
	old := bridgeWarmPolicy
	bridgeWarmPolicy = p
	t.Cleanup(func() { bridgeWarmPolicy = old })
}

// TestBridgeDetachOnlyOriginal：UPSTREAM 被删/改坏但 ORIGINAL 完好时 detach
// 仍能还原（doctor FAIL 文案推荐的救援路径）。
func TestBridgeDetachOnlyOriginal(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	db := filepath.Join(t.TempDir(), "db")
	original := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
	path, before := bridgeSeedConfig(t, home, original)
	if changed, err := BridgeAdopt(path, exe, db, "exa"); err != nil || !changed {
		t.Fatalf("adopt: changed=%v err=%v", changed, err)
	}
	cfg, servers := bridgeServersOf(t, path)
	entry := servers["exa"].(map[string]any)
	delete(entry["env"].(map[string]any), mcpbridge.EnvUpstream)
	if err := saveConfigAtomic(path, cfg); err != nil {
		t.Fatal(err)
	}
	changed, err := BridgeDetach(path, "exa")
	if err != nil || !changed {
		t.Fatalf("只缺 UPSTREAM 应可 detach: changed=%v err=%v", changed, err)
	}
	_, servers = bridgeServersOf(t, path)
	if got := servers["exa"].(map[string]any); !reflect.DeepEqual(got, before) {
		t.Fatalf("还原结果不符\nwant: %v\ngot:  %v", before, got)
	}
}

// TestBridgeDetachTimeoutRestore：原条目没有 timeoutMs 时，adopt 注入的
// 60000 不得被 detach 凭空带回去；用户桥接期间改过的值才回写。
func TestBridgeDetachTimeoutRestore(t *testing.T) {
	newHome := func() (home, path string, original map[string]any) {
		home = filepath.Join(t.TempDir(), "home")
		original = map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
		path, _ = bridgeSeedConfig(t, home, original)
		return home, path, original
	}
	t.Run("原条目无 timeoutMs", func(t *testing.T) {
		_, path, before := newHome()
		exe := filepath.Join(t.TempDir(), "zb.exe")
		db := filepath.Join(t.TempDir(), "db")
		if changed, err := BridgeAdopt(path, exe, db, "exa"); err != nil || !changed {
			t.Fatalf("adopt: %v %v", changed, err)
		}
		_, servers := bridgeServersOf(t, path)
		if servers["exa"].(map[string]any)["timeoutMs"] != mcpbridge.BridgeTimeoutMs {
			t.Fatalf("adopt 应注入缺省 timeoutMs")
		}
		if changed, err := BridgeDetach(path, "exa"); err != nil || !changed {
			t.Fatalf("detach: %v %v", changed, err)
		}
		_, servers = bridgeServersOf(t, path)
		got := servers["exa"].(map[string]any)
		if _, has := got["timeoutMs"]; has {
			t.Fatalf("detach 不应凭空写回 timeoutMs: %v", got)
		}
		if !reflect.DeepEqual(got, before) {
			t.Fatalf("还原结果不符\nwant: %v\ngot:  %v", before, got)
		}
		backups, _ := filepath.Glob(path + ".bridge.bak-*")
		if len(backups) == 0 {
			t.Fatal("detach 也应产生滚动备份")
		}
	})
	t.Run("桥接期间用户改过 timeoutMs", func(t *testing.T) {
		_, path, _ := newHome()
		exe := filepath.Join(t.TempDir(), "zb.exe")
		db := filepath.Join(t.TempDir(), "db")
		if changed, err := BridgeAdopt(path, exe, db, "exa"); err != nil || !changed {
			t.Fatalf("adopt: %v %v", changed, err)
		}
		cfg, servers := bridgeServersOf(t, path)
		servers["exa"].(map[string]any)["timeoutMs"] = float64(45000)
		if err := saveConfigAtomic(path, cfg); err != nil {
			t.Fatal(err)
		}
		if changed, err := BridgeDetach(path, "exa"); err != nil || !changed {
			t.Fatalf("detach: %v %v", changed, err)
		}
		_, servers = bridgeServersOf(t, path)
		if got := servers["exa"].(map[string]any)["timeoutMs"]; got != float64(45000) {
			t.Fatalf("用户改过的 timeoutMs 应回写: %v", got)
		}
	})
}

// TestBridgeAdoptWarmCache 覆盖两态：假上游可达→缓存写入；不可达→adopt 仍
// 成功且无缓存文件（只 stderr 告警）。
func TestBridgeAdoptWarmCache(t *testing.T) {
	t.Run("成功写入缓存", func(t *testing.T) {
		withWarmPolicy(t, mcpbridge.Policy{
			ConnectTimeouts: []time.Duration{time.Second},
			ControlTimeouts: []time.Duration{time.Second},
			ControlBudget:   2 * time.Second,
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("解析上游请求: %v", err)
				return
			}
			var result string
			switch req.Method {
			case "initialize":
				result = `{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"fake","version":"1"}}`
			case "tools/list":
				result = `{"tools":[{"name":"web_search_exa"}]}`
			default:
				w.WriteHeader(http.StatusTeapot)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", req.ID, result)
		}))
		defer srv.Close()

		home := filepath.Join(t.TempDir(), "home")
		exe := filepath.Join(t.TempDir(), "zb.exe")
		dataRoot := t.TempDir()
		db := filepath.Join(dataRoot, "db")
		original := map[string]any{"type": "http", "url": srv.URL + "/mcp", "headers": map[string]any{"x-api-key": "k"}}
		path, _ := bridgeSeedConfig(t, home, original)
		if changed, err := BridgeAdopt(path, exe, db, "exa"); err != nil || !changed {
			t.Fatalf("adopt: changed=%v err=%v", changed, err)
		}
		c, err := mcpbridge.OpenCache(filepath.Join(dataRoot, "bridge", "exa"))
		if err != nil {
			t.Fatal(err)
		}
		initRes, ok := c.InitializeResult()
		if !ok || !strings.Contains(string(initRes), "2025-11-25") {
			t.Fatalf("缓存缺少 initialize 结果: %s", initRes)
		}
		tools, _, ok := c.ToolsList()
		if !ok || !strings.Contains(string(tools), "web_search_exa") {
			t.Fatalf("缓存缺少 tools 清单: %s", tools)
		}
	})
	t.Run("上游不可达仍成功且无缓存", func(t *testing.T) {
		withWarmPolicy(t, mcpbridge.Policy{
			ConnectTimeouts: []time.Duration{20 * time.Millisecond},
			ControlTimeouts: []time.Duration{20 * time.Millisecond},
			ControlBudget:   100 * time.Millisecond,
		})
		home := filepath.Join(t.TempDir(), "home")
		exe := filepath.Join(t.TempDir(), "zb.exe")
		dataRoot := t.TempDir()
		db := filepath.Join(dataRoot, "db")
		original := map[string]any{"type": "http", "url": "http://127.0.0.1:1/mcp", "headers": map[string]any{"x-api-key": "k"}}
		path, _ := bridgeSeedConfig(t, home, original)
		changed, err := BridgeAdopt(path, exe, db, "exa")
		if err != nil || !changed {
			t.Fatalf("上游不可达不应阻断 adopt: changed=%v err=%v", changed, err)
		}
		cachePath := filepath.Join(dataRoot, "bridge", "exa", mcpbridge.CacheFileName)
		if _, serr := os.Stat(cachePath); !os.IsNotExist(serr) {
			t.Fatalf("预热失败不应写缓存文件: err=%v", serr)
		}
	})
}

// TestBridgeAdoptWritesNothingButTarget：写盘前断言——故意改坏其它键必须被
// assertOnlyEntryChanged 拦下（adopt/detach 共用）。
func TestAssertOnlyEntryChanged(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	path, _ := bridgeSeedConfig(t, home, map[string]any{"type": "http", "url": testBridgeExaURL})
	cfg, _ := bridgeServersOf(t, path)
	before, err := bridgeConfigSnapshot(cfg, "exa")
	if err != nil {
		t.Fatal(err)
	}
	if err := assertOnlyEntryChanged(path, cfg, before, "exa"); err != nil {
		t.Fatalf("未改动其它键应通过: %v", err)
	}
	cfg["mcp"].(map[string]any)["servers"].(map[string]any)["other"].(map[string]any)["command"] = "C:/tampered.exe"
	if err := assertOnlyEntryChanged(path, cfg, before, "exa"); err == nil {
		t.Fatal("改动其它 server 必须被断言拦下")
	}
}

// TestUninstallRestoresBridgedEntry：卸载时桥接形态且 command 指向本 exe 的
// 条目先还原成 adopt 前的 http 形态（等价 detach，含备份）。
func TestUninstallRestoresBridgedEntry(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	db := filepath.Join(t.TempDir(), "data", "db")
	original := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
	path, before := bridgeSeedConfig(t, home, original)
	if changed, err := BridgeAdopt(path, exe, db, "exa"); err != nil || !changed {
		t.Fatalf("adopt: %v %v", changed, err)
	}
	rep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if rep.BridgeRestored != 1 {
		t.Fatalf("BridgeRestored=%d want 1", rep.BridgeRestored)
	}
	_, servers := bridgeServersOf(t, path)
	got := servers["exa"].(map[string]any)
	if mcpbridge.IsBridged(got) {
		t.Fatalf("卸载后仍是桥接形态: %v", got)
	}
	if !reflect.DeepEqual(got, before) {
		t.Fatalf("卸载后未还原原条目\nwant: %v\ngot:  %v", before, got)
	}
	backups, _ := filepath.Glob(path + ".bridge.bak-*")
	if len(backups) == 0 {
		t.Fatal("卸载还原桥接条目前应产生备份")
	}
}

// TestDoctorBridgeCustomDataDir：doctor 的缓存检查必须用条目 args 里的
// --data/--name，而不是 CLI 传进来的 dataDir。
func TestDoctorBridgeCustomDataDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	if err := os.WriteFile(exe, []byte("fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	customRoot := t.TempDir()
	customDB := filepath.Join(customRoot, "db")
	if err := os.MkdirAll(customDB, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := map[string]any{"type": "http", "url": testBridgeExaURL, "headers": map[string]any{"x-api-key": "k"}}
	if err := mcpbridge.BuildBridged(entry, exe, customDB, "exa"); err != nil {
		t.Fatal(err)
	}
	bridgeSeedConfig(t, home, entry)
	cachePath := filepath.Join(customRoot, "bridge", "exa", mcpbridge.CacheFileName)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// CLI --data 指向完全无关的目录：仍应 PASS（按条目 args 找到缓存）。
	otherDB := filepath.Join(t.TempDir(), "unrelated", "db")
	rep := Doctor(home, otherDB, exe)
	it := findItem(rep, "桥接入口")
	if it == nil || it.Status != StatusPass || !strings.Contains(it.Detail, "缓存") {
		t.Fatalf("自定义数据目录应 PASS: %+v", it)
	}
}
