// searchkey_bridge_test.go：设置页的 Exa Key 管理在桥接形态下的读/写/URL
// 校验（2026-12-09 zb bridge）。全程假根，不触碰真实 config.json。
package httpapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/mcpbridge"
)

// writeBridgedExaConfig 写含桥接 exa 条目的假根 config，返回路径。
func writeBridgedExaConfig(t *testing.T, home string, entry map[string]any) string {
	t.Helper()
	path := zcodeConfigPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"top":  float64(42),
		"note": "keep",
		"mcp": map[string]any{"servers": map[string]any{
			"exa": entry,
			"zb":  map[string]any{"command": "C:/x/zb.exe", "args": []any{"serve"}},
		}},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// bridgedExaEntry 造一个真实形态的桥接条目（BuildBridged 与 adopt 同源）。
func bridgedExaEntry(t *testing.T, rawURL, key string) map[string]any {
	t.Helper()
	entry := map[string]any{
		"type":      "http",
		"url":       rawURL,
		"headers":   map[string]any{"x-api-key": key},
		"timeoutMs": float64(60000),
	}
	exe := filepath.Join(t.TempDir(), "zb.exe")
	dbDir := filepath.Join(t.TempDir(), "db")
	if err := mcpbridge.BuildBridged(entry, exe, dbDir, "exa"); err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestExaReadBridgedConfig(t *testing.T) {
	home := t.TempDir()
	key := "old-exa-key-123456"
	path := writeBridgedExaConfig(t, home, bridgedExaEntry(t, wantExaURL, key))
	cfg, _, err := loadConfigJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := exaKeyFromConfig(cfg)
	if !ok || got != key {
		t.Fatalf("桥接形态读 Key: got=%q ok=%v", got, ok)
	}
	if !exaEntryExists(cfg) {
		t.Fatal("桥接形态应判为 exa 条目存在")
	}
	st := exaState(path)
	if !st.Configured || st.Fingerprint == nil {
		t.Fatalf("桥接形态应判为已配置: %+v", st)
	}
}

func TestSetExaKeyBridged(t *testing.T) {
	home := t.TempDir()
	legacyURL := "https://mcp.exa.ai/mcp"
	path := writeBridgedExaConfig(t, home, bridgedExaEntry(t, legacyURL, "old-exa-key-123456"))

	// 桥接形态下 URL 缺 ?tools= → 形态检查 FAIL（与 http 形态同判据）。
	if ok, detail, err := CheckExaEntryURL(home); err != nil || ok || !strings.Contains(detail, "?tools=") {
		t.Fatalf("桥接形态缺 tools 参数应 FAIL: ok=%v detail=%q err=%v", ok, detail, err)
	}

	const newKey = "new-exa-key-abcdef"
	changed, err := setExaKey(path, newKey)
	if err != nil || !changed {
		t.Fatalf("桥接形态写 Key: changed=%v err=%v", changed, err)
	}
	cfg, _, err := loadConfigJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	entry := servers["exa"].(map[string]any)
	if !mcpbridge.IsBridged(entry) {
		t.Fatalf("写 Key 后桥接形态被破坏: %v", entry)
	}
	if _, has := entry["url"]; has {
		t.Fatal("桥接条目不应有顶层 url")
	}
	spec, original, err := mcpbridge.ParseBridged(entry)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Headers["x-api-key"] != newKey {
		t.Fatalf("ZB_BRIDGE_UPSTREAM Key 未更新: %q", spec.Headers["x-api-key"])
	}
	if spec.URL != wantExaURL {
		t.Fatalf("URL 未规范化: %q", spec.URL)
	}
	origHeaders, _ := original["headers"].(map[string]any)
	if origHeaders["x-api-key"] != newKey {
		t.Fatalf("ZB_BRIDGE_ORIGINAL Key 未同步: %v", origHeaders["x-api-key"])
	}
	if original["url"] != wantExaURL {
		t.Fatalf("ZB_BRIDGE_ORIGINAL URL 未同步: %v", original["url"])
	}

	// 读回一致（设置页显示新指纹）。
	st := exaState(path)
	if !st.Configured || st.Fingerprint == nil {
		t.Fatalf("写后应判为已配置: %+v", st)
	}
	if got, ok := exaKeyFromConfig(cfg); !ok || got != newKey {
		t.Fatalf("写后读 Key 不一致: got=%q", got)
	}
	// URL 已规范 → 形态检查 PASS。
	if ok, detail, err := CheckExaEntryURL(home); err != nil || !ok {
		t.Fatalf("规范 URL 应 PASS: ok=%v detail=%q err=%v", ok, detail, err)
	}

	// 同 Key 重存幂等（不写盘保 mtime）。
	st1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err = setExaKey(path, newKey)
	if err != nil || changed {
		t.Fatalf("同 Key 应幂等: changed=%v err=%v", changed, err)
	}
	st2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("同 Key 重存不应写盘")
	}

	// 空 Key：删除整个 exa 条目（桥接一并消失，语义与 http 形态一致）。
	changed, err = setExaKey(path, "")
	if err != nil || !changed {
		t.Fatalf("空 Key 应删条目: changed=%v err=%v", changed, err)
	}
	cfg, _, err = loadConfigJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := cfg["mcp"].(map[string]any)["servers"].(map[string]any)["exa"]; has {
		t.Fatal("空 Key 后 exa 条目仍在")
	}
}

func TestCheckExaEntryURLBridgedNoFalsePositive(t *testing.T) {
	home := t.TempDir()
	writeBridgedExaConfig(t, home, bridgedExaEntry(t, "https://self-hosted.example.com/mcp", "k-1234567899"))
	if ok, detail, err := CheckExaEntryURL(home); err != nil || !ok || detail != "" {
		t.Fatalf("非 exa.ai 上游不应误报: ok=%v detail=%q err=%v", ok, detail, err)
	}
}

// TestSetExaKeyRepairsStaleOriginal：UPSTREAM 已是新 Key、ORIGINAL 仍陈旧时，
// 即使重存同一个 Key 也必须 changed=true 并把 ORIGINAL 修好（否则 detach
// 会还原出旧 Key）。
func TestSetExaKeyRepairsStaleOriginal(t *testing.T) {
	home := t.TempDir()
	const newKey = "new-key-abcdef-123456"
	entry := bridgedExaEntry(t, wantExaURL, "old-key-000000")
	// 模拟历史版本：只改了 UPSTREAM，ORIGINAL 仍是旧 Key。
	spec, original, err := mcpbridge.ParseBridged(entry)
	if err != nil {
		t.Fatal(err)
	}
	spec.Headers["x-api-key"] = newKey
	if err := mcpbridge.RewriteBridged(entry, spec, original); err != nil {
		t.Fatal(err)
	}
	path := writeBridgedExaConfig(t, home, entry)

	changed, err := setExaKey(path, newKey)
	if err != nil || !changed {
		t.Fatalf("ORIGINAL 陈旧应 changed=true 修复: changed=%v err=%v", changed, err)
	}
	cfg, _, err := loadConfigJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	_, original2, err := mcpbridge.ParseBridged(servers["exa"].(map[string]any))
	if err != nil {
		t.Fatal(err)
	}
	headers, _ := original2["headers"].(map[string]any)
	if headers["x-api-key"] != newKey {
		t.Fatalf("ORIGINAL Key 未修复: %v", headers["x-api-key"])
	}
	// 再跑一次应幂等无变更。
	if changed, err := setExaKey(path, newKey); err != nil || changed {
		t.Fatalf("修复后应幂等: changed=%v err=%v", changed, err)
	}
}
