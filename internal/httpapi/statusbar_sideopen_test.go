package httpapi

// statusbar_sideopen_test.go：状态条配置 side_open（2026-11-26 侧栏入口重做，
// 2026-11-29 缺省改 overlay；2026-12-01 缺省改 external（内嵌各档实测卡））
// ——侧栏 zb 按钮点击后 zb 后台页面的打开方式：
// external（系统默认浏览器，缺省）｜overlay（独占右侧内容区、会话完全让位）
// 缩右下角浮动卡片）｜embedded（与内置浏览器并列）｜external（系统默认浏览器）。
// 契约：键名与四个取值在设置页/注入侧 statusbar.js/契约 mock 之间写死，本文件
// 锁 Go 侧：缺省 overlay、四值 POST 往返、非法值 400 且不动已存配置、旧/损坏
// 配置文件回缺省 overlay 而已存的合法值（含 fullscreen/embedded/external）
// 原样保留、未知键文案的白名单含 side_open。

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// postStatusbarConfig 发 POST /api/statusbar/config，返回状态码与响应体。
func postStatusbarConfig(t *testing.T, url, tok, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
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
	return resp.StatusCode, string(raw)
}

// getStatusbarSideOpen 读 GET /api/statusbar/config 的 side_open。
func getStatusbarSideOpen(t *testing.T, baseURL string) string {
	t.Helper()
	_, m := getJSON(t, baseURL+"/api/statusbar/config")
	cfg, _ := m["config"].(map[string]any)
	if cfg == nil {
		t.Fatalf("config 响应缺 config 对象: %#v", m)
	}
	s, _ := cfg["side_open"].(string)
	return s
}

// newSideOpenAPI 起带写 token 的测试实例（token 文件内容 tok123）。
func newSideOpenAPI(t *testing.T) (*API, *httptest.Server) {
	t.Helper()
	tokFile := filepath.Join(t.TempDir(), "zb.token")
	if err := os.WriteFile(tokFile, []byte("tok123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	api := newTestAPITok(t, seedStore(t), tokFile, WithZCodeDB(""))
	ts := httptest.NewServer(api.Handler())
	t.Cleanup(ts.Close)
	return api, ts
}

func TestStatusbarSideOpenDefault(t *testing.T) {
	_, ts := newSideOpenAPI(t)
	if got := getStatusbarSideOpen(t, ts.URL); got != "external" {
		t.Fatalf("缺省 side_open 应为 external（系统默认浏览器），got %q", got)
	}
	if d := defaultStatusbarConfig(); d.SideOpen != statusbarSideOpenExternal {
		t.Fatalf("defaultStatusbarConfig().SideOpen=%q，want %q", d.SideOpen, statusbarSideOpenExternal)
	}
}

// TestStatusbarSideOpenRoundTrip 四个合法值逐个 POST→响应回显→GET 复读→落盘
// 内容三处一致；最后验全量替换语义。
func TestStatusbarSideOpenRoundTrip(t *testing.T) {
	api, ts := newSideOpenAPI(t)
	for _, want := range []string{"embedded", "external", "fullscreen", "overlay"} {
		code, raw := postStatusbarConfig(t, ts.URL+"/api/statusbar/config", "tok123", `{"side_open":"`+want+`"}`)
		if code != http.StatusOK {
			t.Fatalf("POST %s: code=%d body=%s", want, code, raw)
		}
		if !strings.Contains(raw, `"side_open":"`+want+`"`) {
			t.Fatalf("POST %s 响应应回显该值: %s", want, raw)
		}
		if got := getStatusbarSideOpen(t, ts.URL); got != want {
			t.Fatalf("复读 side_open=%q，want %s", got, want)
		}
		b, err := os.ReadFile(api.statusbarConfigPath())
		if err != nil {
			t.Fatalf("读配置文件: %v", err)
		}
		if !strings.Contains(string(b), `"side_open": "`+want+`"`) {
			t.Fatalf("落盘内容应含 side_open %s: %s", want, b)
		}
	}
	// 全量替换：POST 不提 side_open → 回缺省 external（其余键同理）。
	code, raw := postStatusbarConfig(t, ts.URL+"/api/statusbar/config", "tok123", `{"gap":12}`)
	if code != http.StatusOK {
		t.Fatalf("POST 不带 side_open: code=%d body=%s", code, raw)
	}
	if got := getStatusbarSideOpen(t, ts.URL); got != "external" {
		t.Fatalf("全量替换语义：未提及的 side_open 应回缺省 external，got %q", got)
	}
}

func TestStatusbarSideOpenRejectsInvalid(t *testing.T) {
	_, ts := newSideOpenAPI(t)
	if code, raw := postStatusbarConfig(t, ts.URL+"/api/statusbar/config", "tok123", `{"side_open":"external"}`); code != http.StatusOK {
		t.Fatalf("预置 external: code=%d body=%s", code, raw)
	}
	for _, bad := range []string{
		`{"side_open":"browser"}`,
		`{"side_open":""}`,
		`{"side_open":"Embedded"}`,
		`{"side_open":"EXTERNAL"}`,
		`{"side_open":" external"}`,
		`{"side_open":1}`,
		`{"side_open":null}`,
		`{"side_open":["external"]}`,
	} {
		code, raw := postStatusbarConfig(t, ts.URL+"/api/statusbar/config", "tok123", bad)
		if code != http.StatusBadRequest {
			t.Errorf("POST %s 期望 400，got %d（body=%s）", bad, code, raw)
		}
		if !strings.Contains(raw, "side_open") {
			t.Errorf("POST %s 的 400 文案应点名 side_open: %s", bad, raw)
		}
	}
	if got := getStatusbarSideOpen(t, ts.URL); got != "external" {
		t.Fatalf("非法值不得影响已存配置: side_open=%q", got)
	}
}

// TestStatusbarSideOpenLegacyOrCorruptFile 旧版写出的配置文件没有 side_open、
// 或手工改坏——回显一律回落缺省 external（注入侧无需再判空）；已存盘的
// 合法取值四个都原样保留（fullscreen/embedded/overlay 是缺省变更前用户的
// 明确选择，读回不得被改写成 external）。
func TestStatusbarSideOpenLegacyOrCorruptFile(t *testing.T) {
	api := newTestAPI(t, seedStore(t), WithZCodeDB(""))
	ts := httptest.NewServer(api.Handler())
	defer ts.Close()
	p := api.statusbarConfigPath()
	write := func(content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"version":1,"color":"","font_family":"","font_size":12,"gap":10,"letter_spacing":1}`)
	if got := getStatusbarSideOpen(t, ts.URL); got != "external" {
		t.Fatalf("旧版配置（无 side_open 键）应回缺省 external，got %q", got)
	}
	for _, bad := range []string{
		`{"version":1,"side_open":"hacked"}`,
		`{"version":1,"side_open":""}`,
		`{"version":1,"side_open":"Fullscreen"}`,
	} {
		write(bad)
		if got := getStatusbarSideOpen(t, ts.URL); got != "external" {
			t.Errorf("损坏的 side_open 取值应回缺省 external：%s got %q", bad, got)
		}
	}
	for _, keep := range []string{"embedded", "external", "fullscreen", "overlay"} {
		write(`{"version":1,"side_open":"` + keep + `"}`)
		if got := getStatusbarSideOpen(t, ts.URL); got != keep {
			t.Errorf("合法取值应原样保留，want %s got %q", keep, got)
		}
	}
}

func TestStatusbarUnknownKeyListsSideOpen(t *testing.T) {
	_, ts := newSideOpenAPI(t)
	code, raw := postStatusbarConfig(t, ts.URL+"/api/statusbar/config", "tok123", `{"nope":1}`)
	if code != http.StatusBadRequest {
		t.Fatalf("未知键期望 400，got %d（body=%s）", code, raw)
	}
	if !strings.Contains(raw, "side_open") || !strings.Contains(raw, "letter_spacing") {
		t.Fatalf("未知键文案的白名单应含 side_open: %s", raw)
	}
}

// TestStatusbarSideOpenPatchDomain statusbarPatchConfig 的 side_open 取值域与
// 报错文案：四值放行；非法值（含大小写变体/非字符串）报错，文案列出全部
// 合法取值（设置页 validate 与契约 mock 同文案）。
func TestStatusbarSideOpenPatchDomain(t *testing.T) {
	for _, okv := range []string{"embedded", "external", "fullscreen", "overlay"} {
		cfg, err := statusbarPatchConfig(defaultStatusbarConfig(), map[string]any{"side_open": okv})
		if err != nil || cfg.SideOpen != okv {
			t.Errorf("side_open=%s 应放行，got side_open=%q err=%v", okv, cfg.SideOpen, err)
		}
	}
	for _, bad := range []any{"browser", "", "Fullscreen", " overlay", "OVERLAY", 1, nil, []any{"external"}} {
		_, err := statusbarPatchConfig(defaultStatusbarConfig(), map[string]any{"side_open": bad})
		if err == nil {
			t.Errorf("side_open=%#v 应报错", bad)
			continue
		}
		for _, name := range []string{"fullscreen", "overlay", "embedded", "external"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("side_open=%#v 的报错文案应列出合法取值 %s: %v", bad, name, err)
			}
		}
	}
}
