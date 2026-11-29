package httpapi

// 模型上下文上限端点测试（2026-11-26 批次 B′）。夹具按 2026-11-26 真机
// provider_config.json 形态构造（config.modelConfigRules.providerModelRules[*]
// 的 modelId/providerId/config.{enabled?,properties?}），密钥字段一律假值
// sk-fake；home 走 WithHomeDir 假根，零真实环境（禁 stat 用户真实文件）。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// ctxFixtureDoc 真机形态夹具（含 4 条规则：单键/双键重复/带 maxOutputTokens/
// 无 enabled 键各一；providerRules[1] 带 access.apiKey 假值用于泄密断言）。
const ctxFixtureDoc = `{
  "schemaVersion": 1,
  "config": {
    "providerOrder": ["prov-a"],
    "providerConfigRules": {
      "providerRules": [
        {"providerId": "prov-a", "providerName": "test-a",
         "config": {"personalModelIds": ["m-a1"], "modelOrder": ["m-a1"]}},
        {"providerId": "prov-b", "providerName": "test-b",
         "config": {"group": "standard-personal",
           "access": {"type": "api", "apiKey": "sk-fake"},
           "api": {"type": "anthropic-messages", "baseUrl": "http://127.0.0.1:9"},
           "personalModelIds": ["glm-t", "ds-t"], "modelOrder": ["glm-t", "ds-t"]}}
      ]
    },
    "modelConfigRules": {
      "providerModelRules": [
        {"modelId": "glm-t", "providerId": "prov-b",
         "config": {"enabled": true, "properties": {"contextWindow": 450000}}},
        {"modelId": "ds-t", "providerId": "prov-b",
         "config": {"enabled": true, "properties": {"contextWindow": 600000, "maxOutputTokens": 18000}}},
        {"modelId": "builtin-t", "providerId": "prov-a",
         "config": {"properties": {"contextWindow": 450000}}},
        {"modelId": "glm-t", "providerId": "prov-a",
         "config": {"properties": {"contextWindow": 100000}}}
      ],
      "manualProviderModelRules": []
    }
  }
}
`

// writeCtxFixture 写假根夹具并返回文件路径。
func writeCtxFixture(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, ".zcode", "v2", "provider_config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(ctxFixtureDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// newCtxServer 起带假根注入的最小测试服务（写接口走全局 withWriteToken）。
func newCtxServer(t *testing.T, home string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestAPITok(t, seedStore(t),
		createTokenFile(t, testToken), WithHomeDir(home)).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// doCtxReq 执行请求并返回状态码、解析后 JSON 与原始响应体（泄密子串断言
// 需要原始体，包内既有 doReq 不回传原文，故单列）。
func doCtxReq(t *testing.T, method, url, token string, body any) (int, map[string]any, string) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-ZB-Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	bs, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	_ = json.Unmarshal(bs, &m)
	return resp.StatusCode, m, string(bs)
}

// assertNoSecret 响应体零密钥回显断言（含 apiKey 字段名、access 字段名、
// 假密钥值三形态）。
func assertNoSecret(t *testing.T, body string, where string) {
	t.Helper()
	for _, bad := range []string{"apiKey", "access", "sk-fake"} {
		if strings.Contains(body, bad) {
			t.Fatalf("%s 响应体泄密：含 %q\n%s", where, bad, body)
		}
	}
}

// ctxRuleByID 从重读文件里按 modelId（可选 providerId）取 properties map。
func ctxRuleProps(t *testing.T, path, modelID, providerID string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("重读 %s: %v", path, err)
	}
	cfg, derr := decodeProviderConfig(raw)
	if derr != nil {
		t.Fatalf("重读解析: %v", derr)
	}
	arr, aerr := providerModelRulesArr(cfg)
	if aerr != nil {
		t.Fatalf("重读结构: %v", aerr)
	}
	for _, el := range arr {
		ru, ok := el.(map[string]any)
		if !ok {
			continue
		}
		mid, _ := ru["modelId"].(string)
		pid, _ := ru["providerId"].(string)
		if !strings.EqualFold(mid, modelID) {
			continue
		}
		if providerID != "" && pid != providerID {
			continue
		}
		return ru
	}
	t.Fatalf("重读未找到规则 model=%s provider=%s", modelID, providerID)
	return nil
}

// ctxAssertWindow 断言某规则落盘后的 contextWindow 值。
func ctxAssertWindow(t *testing.T, path, modelID, providerID string, want int64) {
	t.Helper()
	ru := ctxRuleProps(t, path, modelID, providerID)
	w, ok := ruleIntProp(ruleProps(ru), "contextWindow")
	if !ok || w != want {
		t.Fatalf("model=%s provider=%s 落盘 contextWindow=%d(ok=%v) 期望 %d", modelID, providerID, w, ok, want)
	}
}

// TestCtxWindowGet：正常读——4 条规则数值/压缩点/provider 候选/零密钥回显。
// 压缩点期望：450000→405000（0.08W=36000>21000，预留 min(32000,36000)=32000）；
// 600000+maxOut18000→569000（min(18000,48000)=18000）；100000→66000
// （0.08W=8000<21000，预留 21000）。
func TestCtxWindowGet(t *testing.T) {
	home := t.TempDir()
	writeCtxFixture(t, home)
	ts := newCtxServer(t, home)

	code, body, raw := doCtxReq(t, "GET", ts.URL+"/api/statusbar/ctxwindow", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", code, raw)
	}
	if body["ok"] != true || body["exists"] != true {
		t.Fatalf("ok/exists 不符: %v", body)
	}
	rules, _ := body["rules"].([]any)
	if len(rules) != 4 {
		t.Fatalf("规则数=%d 期望 4: %s", len(rules), raw)
	}
	type exp struct {
		model, provider string
		win, maxOut     any
		compact         float64
	}
	exps := []exp{
		{"glm-t", "prov-b", 450000.0, nil, 405000},
		{"ds-t", "prov-b", 600000.0, 18000.0, 569000},
		{"builtin-t", "prov-a", 450000.0, nil, 405000},
		{"glm-t", "prov-a", 100000.0, nil, 66000},
	}
	for i, e := range exps {
		ru, _ := rules[i].(map[string]any)
		if ru["model_id"] != e.model || ru["provider_id"] != e.provider {
			t.Fatalf("规则 %d 身份不符: %v", i, ru)
		}
		if ru["context_window"] != e.win {
			t.Fatalf("%s context_window=%v 期望 %v", e.model, ru["context_window"], e.win)
		}
		if ru["max_output_tokens"] != e.maxOut {
			t.Fatalf("%s max_output_tokens=%v 期望 %v", e.model, ru["max_output_tokens"], e.maxOut)
		}
		if ru["compact_point"] != e.compact {
			t.Fatalf("%s compact_point=%v 期望 %v", e.model, ru["compact_point"], e.compact)
		}
	}
	provs, _ := body["providers"].([]any)
	if len(provs) != 2 {
		t.Fatalf("provider 候选数=%d 期望 2", len(provs))
	}
	p0, _ := provs[0].(map[string]any)
	if p0["id"] != "prov-a" || p0["name"] != "test-a" {
		t.Fatalf("候选形态不符: %v", p0)
	}
	assertNoSecret(t, raw, "GET")
}

// TestCtxWindowGetMissing：文件不存在→200+exists:false+空列表，且不新建文件。
func TestCtxWindowGetMissing(t *testing.T) {
	home := t.TempDir()
	ts := newCtxServer(t, home)
	code, body, raw := doCtxReq(t, "GET", ts.URL+"/api/statusbar/ctxwindow", "", nil)
	if code != http.StatusOK || body["ok"] != true || body["exists"] != false {
		t.Fatalf("GET 空态不符: status=%d body=%s", code, raw)
	}
	if rules, _ := body["rules"].([]any); len(rules) != 0 {
		t.Fatalf("空态 rules 应为空列表: %s", raw)
	}
	path := filepath.Join(home, ".zcode", "v2", "provider_config.json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("GET 不得新建文件: err=%v", err)
	}
}

// TestCtxWindowPostUpdate：单键兜底原位更新（glm-t 首个命中=prov-b），落盘
// 正确、其余规则与密钥字段原样保留、备份 0600（POSIX；Windows 由 ACL 管
// 辖，跳过断言，同 httpapi_test.go P2-2 先例）、响应零密钥。
func TestCtxWindowPostUpdate(t *testing.T) {
	home := t.TempDir()
	path := writeCtxFixture(t, home)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ts := newCtxServer(t, home)

	code, body, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
		map[string]any{"model_id": "glm-t", "context_window": 500000})
	if code != http.StatusOK || body["ok"] != true || body["action"] != "updated" {
		t.Fatalf("POST status=%d body=%s", code, raw)
	}
	assertNoSecret(t, raw, "POST update")
	if bk, _ := body["backup"].(string); !strings.HasPrefix(bk, "provider_config.json.bak-") {
		t.Fatalf("backup 字段不符: %v", body["backup"])
	}
	ctxAssertWindow(t, path, "glm-t", "prov-b", 500000) // 单键兜底命中首条
	// 双键重复的另一条 glm-t@prov-a 不受牵连。
	ctxAssertWindow(t, path, "glm-t", "prov-a", 100000)
	ctxAssertWindow(t, path, "ds-t", "prov-b", 600000)

	// 密钥与其余结构原样保留。
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, derr := decodeProviderConfig(after)
	if derr != nil {
		t.Fatalf("写后解析: %v", derr)
	}
	c := cfg["config"].(map[string]any)
	prs := c["providerConfigRules"].(map[string]any)["providerRules"].([]any)
	p1 := prs[1].(map[string]any)["config"].(map[string]any)
	acc := p1["access"].(map[string]any)
	if s, _ := acc["apiKey"].(string); s != "sk-fake" {
		t.Fatalf("apiKey 应原样保留: %v", acc["apiKey"])
	}
	if _, ok := cfg["schemaVersion"]; !ok {
		t.Fatalf("schemaVersion 应原样保留")
	}
	if _, ok := c["providerOrder"].([]any); !ok {
		t.Fatalf("providerOrder 应原样保留")
	}

	// 备份：存在一份、内容=写前原文、POSIX 0600。
	olds := ctxBackupFiles(t, path)
	if len(olds) != 1 {
		t.Fatalf("备份数=%d 期望 1", len(olds))
	}
	braw, err := os.ReadFile(olds[0])
	if err != nil || string(braw) != string(before) {
		t.Fatalf("备份内容应等于写前原文: err=%v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(olds[0])
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("备份权限=%o 期望 600", perm)
		}
	}
}

// TestCtxWindowPostDualKey：provider_id 命中双键优先（同名模型双 provider
// 各改各的）。
func TestCtxWindowPostDualKey(t *testing.T) {
	home := t.TempDir()
	path := writeCtxFixture(t, home)
	ts := newCtxServer(t, home)

	code, body, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
		map[string]any{"model_id": "GLM-T", "provider_id": "prov-a", "context_window": 200000})
	if code != http.StatusOK || body["action"] != "updated" {
		t.Fatalf("POST status=%d body=%s", code, raw)
	}
	ctxAssertWindow(t, path, "glm-t", "prov-a", 200000) // 双键命中（EqualFold）
	ctxAssertWindow(t, path, "glm-t", "prov-b", 450000) // 同名另一条不动
}

// TestCtxWindowPostAdd：按模型名追加（带/不带 providerId 两形态）。
func TestCtxWindowPostAdd(t *testing.T) {
	home := t.TempDir()
	path := writeCtxFixture(t, home)
	ts := newCtxServer(t, home)

	// 带 providerId。
	code, body, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
		map[string]any{"model_id": "new-m", "provider_id": "prov-b", "context_window": 200000})
	if code != http.StatusOK || body["ok"] != true || body["action"] != "added" {
		t.Fatalf("POST add status=%d body=%s", code, raw)
	}
	assertNoSecret(t, raw, "POST add")
	ru := ctxRuleProps(t, path, "new-m", "prov-b")
	if _, ok := ru["config"].(map[string]any)["enabled"]; !ok {
		t.Fatalf("追加规则应含 enabled: %v", ru)
	}
	ctxAssertWindow(t, path, "new-m", "prov-b", 200000)

	// 不带 providerId：追加规则不带该键。
	code, _, raw = doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
		map[string]any{"model_id": "new-m2", "context_window": 300000})
	if code != http.StatusOK {
		t.Fatalf("POST add2 status=%d body=%s", code, raw)
	}
	ru2 := ctxRuleProps(t, path, "new-m2", "")
	if _, exists := ru2["providerId"]; exists {
		t.Fatalf("未指定 provider 时追加规则不得带 providerId: %v", ru2)
	}
	ctxAssertWindow(t, path, "new-m2", "", 300000)
}

// TestCtxWindowPostRejects：文件不存在/坏 JSON/结构异常三态一律拒写（非 2xx、
// 文件不动、绝不新建）。
func TestCtxWindowPostRejects(t *testing.T) {
	t.Run("文件不存在拒写且不新建", func(t *testing.T) {
		home := t.TempDir()
		ts := newCtxServer(t, home)
		code, _, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
			map[string]any{"model_id": "m", "context_window": 100000})
		if code == http.StatusOK || code < 400 {
			t.Fatalf("文件不存在应拒写: status=%d body=%s", code, raw)
		}
		path := filepath.Join(home, ".zcode", "v2", "provider_config.json")
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("拒写后文件不得存在: err=%v", err)
		}
	})
	t.Run("坏 JSON 拒写且原样保留", func(t *testing.T) {
		home := t.TempDir()
		path := writeCtxFixture(t, home)
		if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := newCtxServer(t, home)
		code, _, _ := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
			map[string]any{"model_id": "m", "context_window": 100000})
		if code == http.StatusOK || code < 400 {
			t.Fatalf("坏 JSON 应拒写: status=%d", code)
		}
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != "{broken" {
			t.Fatalf("坏 JSON 应原样保留: err=%v content=%q", err, raw)
		}
	})
	t.Run("结构异常三形态拒写", func(t *testing.T) {
		for _, doc := range []string{
			`{"schemaVersion": 1}`, // 无 config
			`{"config": {}}`,       // 无 modelConfigRules
			`{"config": {"modelConfigRules": {"providerModelRules": "x"}}}`, // 非数组
		} {
			home := t.TempDir()
			path := writeCtxFixture(t, home)
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			ts := newCtxServer(t, home)
			code, _, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
				map[string]any{"model_id": "m", "context_window": 100000})
			if code == http.StatusOK || code < 400 {
				t.Fatalf("结构异常应拒写: doc=%s status=%d body=%s", doc, code, raw)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != doc {
				t.Fatalf("拒写后文件应原样: err=%v", err)
			}
		}
	})
}

// TestCtxWindowPostValidation：请求体校验（缺 context_window/越界/空模型名）
// 400 且文件不动。
func TestCtxWindowPostValidation(t *testing.T) {
	home := t.TempDir()
	path := writeCtxFixture(t, home)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ts := newCtxServer(t, home)
	cases := []map[string]any{
		{"model_id": "m"},                             // 缺 context_window
		{"model_id": "m", "context_window": 1000},     // 低于下限
		{"model_id": "m", "context_window": 10000001}, // 超上限
		{"model_id": "", "context_window": 100000},    // 空模型名
		{"context_window": 100000},                    // 缺模型名
	}
	for i, c := range cases {
		code, _, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken, c)
		if code != http.StatusBadRequest {
			t.Fatalf("case %d 应 400: status=%d body=%s", i, code, raw)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("校验拒后文件应原样: err=%v", err)
	}
}

// TestCtxWindowBackupRolling：连续 5 次写，滚动保留上限 3 份（删最旧）。
func TestCtxWindowBackupRolling(t *testing.T) {
	home := t.TempDir()
	path := writeCtxFixture(t, home)
	ts := newCtxServer(t, home)
	var lastName string
	for i := 0; i < 5; i++ {
		code, body, raw := doCtxReq(t, "POST", ts.URL+"/api/statusbar/ctxwindow", testToken,
			map[string]any{"model_id": "glm-t", "context_window": 450000 + i*1000})
		if code != http.StatusOK {
			t.Fatalf("写 %d: status=%d body=%s", i, code, raw)
		}
		lastName, _ = body["backup"].(string)
	}
	olds := ctxBackupFiles(t, path)
	if len(olds) != 3 {
		t.Fatalf("滚动后备份数=%d 期望 3: %v", len(olds), olds)
	}
	sort.Strings(olds)
	if last := olds[len(olds)-1]; filepath.Base(last) != lastName {
		t.Fatalf("最新备份应保留: last=%s 期望 %s", last, lastName)
	}
}

// ctxBackupFiles 列出目录内的写前备份（时间戳命名，字典序=时序）。
func ctxBackupFiles(t *testing.T, path string) []string {
	t.Helper()
	olds, err := filepath.Glob(filepath.Join(filepath.Dir(path), filepath.Base(path)+".bak-*"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(olds)
	return olds
}
