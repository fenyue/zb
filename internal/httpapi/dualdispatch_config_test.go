package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/dualdispatch"
)

// TestDualDispatchConfigEndpoints：GET 默认全 false；POST 无 token=401；
// 部分键只改该键（其余保持原值）；非布尔=400 不落盘；落盘文件内容断言。
func TestDualDispatchConfigEndpoints(t *testing.T) {
	dir := t.TempDir()
	s := newStoreIn(t, dir)
	tokFile := filepath.Join(t.TempDir(), "zb.token")
	if err := os.WriteFile(tokFile, []byte("tok123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPITok(t, s, tokFile, WithZCodeDB("")).Handler())
	defer ts.Close()

	readCfg := func(t *testing.T, m map[string]any) map[string]any {
		t.Helper()
		cfg, _ := m["config"].(map[string]any)
		if cfg == nil {
			t.Fatalf("响应缺 config: %#v", m)
		}
		return cfg
	}
	eqCfg := func(t *testing.T, m map[string]any, scout, reviewer, architect bool) {
		t.Helper()
		cfg := readCfg(t, m)
		if cfg["version"] != float64(1) {
			t.Fatalf("version 应为 1: %#v", cfg)
		}
		for k, want := range map[string]bool{"scout": scout, "reviewer": reviewer, "architect": architect} {
			if cfg[k] != want {
				t.Fatalf("config[%s]=%v，期望 %v（cfg=%#v）", k, cfg[k], want, cfg)
			}
		}
	}

	// GET 配置缺失：默认全 false。
	code, m := getJSON(t, ts.URL+"/api/dualdispatch/config")
	if code != 200 || m["ok"] != true {
		t.Fatalf("GET 默认: code=%d m=%#v", code, m)
	}
	eqCfg(t, m, false, false, false)

	post := func(body, tok string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/dualdispatch/config", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("X-ZB-Token", tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var rm map[string]any
		if err := json.Unmarshal(raw, &rm); err != nil {
			t.Fatalf("响应非 JSON %q: %v", string(raw), err)
		}
		return resp.StatusCode, rm
	}

	// 无 token → 401（withWriteToken 统一拦截），且不落盘。
	if code, _ := post(`{"scout":true}`, ""); code != 401 {
		t.Fatalf("POST 无 token 应 401，得 %d", code)
	}
	if _, err := os.Stat(dualdispatch.ConfigPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("401 不应落盘，stat err=%v", err)
	}

	// 部分键：只改 scout，其余保持默认 false。
	code, m = post(`{"scout":true}`, "tok123")
	if code != 200 {
		t.Fatalf("POST scout: code=%d m=%#v", code, m)
	}
	eqCfg(t, m, true, false, false)
	// 再只改 reviewer：scout 保持 true（部分更新非全量替换）。
	code, m = post(`{"reviewer":true}`, "tok123")
	if code != 200 {
		t.Fatalf("POST reviewer: code=%d m=%#v", code, m)
	}
	eqCfg(t, m, true, true, false)
	// 未知键忽略：状态不变。
	code, m = post(`{"bogus":1,"unknown":"x"}`, "tok123")
	if code != 200 {
		t.Fatalf("未知键应忽略，code=%d m=%#v", code, m)
	}
	eqCfg(t, m, true, true, false)
	// 白名单键非布尔 → 400 且不落盘。
	code, _ = post(`{"architect":"yes"}`, "tok123")
	if code != 400 {
		t.Fatalf("architect 非布尔应 400，得 %d", code)
	}
	// 落盘文件内容断言（400 后 architect 仍 false）。
	raw, err := os.ReadFile(dualdispatch.ConfigPath(dir))
	if err != nil {
		t.Fatalf("配置应落盘: %v", err)
	}
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("落盘非合法 JSON: %v（%s）", err, raw)
	}
	if disk["version"] != float64(1) || disk["scout"] != true || disk["reviewer"] != true || disk["architect"] != false {
		t.Fatalf("落盘内容不符: %#v（%s）", disk, raw)
	}
	// GET 复读与 POST 回显一致；architect 开启后持久化。
	if code, m = post(`{"architect":true}`, "tok123"); code != 200 {
		t.Fatalf("POST architect: code=%d m=%#v", code, m)
	}
	eqCfg(t, m, true, true, true)
	code, m = getJSON(t, ts.URL+"/api/dualdispatch/config")
	if code != 200 {
		t.Fatalf("GET 复读: code=%d", code)
	}
	eqCfg(t, m, true, true, true)
}
