package httpapi

// 子代理设置端点测试（2026-11-29 M1/M2）。全部走 WithHomeDir 假根 + 临时
// 目录夹具，零真实 ~/.zcode 读写（AGENTS 不变量 6）；zcode.cjs 探测一律由
// ZB_ZCODE_BUNDLE 指向临时夹具，不读真实 Program Files（可复现）。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const settingsCLIConfigFixture = `{
  "hooks": {
    "enabled": false,
    "events": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo hi"}]}]}
  },
  "mcp": {
    "servers": {
      "exa": {"type": "http", "url": "https://example.invalid/mcp", "headers": {"x-api-key": "sk-fake"}}
    }
  },
  "plugins": {"dirs": ["/opt/plug"], "enabled": true, "enabledPlugins": {"a@b": true}},
  "toolConcurrency": {"maxConcurrency": 10, "otherKey": "keep-me"},
  "other": 42
}
`

const settingsV2SettingFixture = `{
  "agentAlwaysBackgroundEnabled": true,
  "enabledBuiltinAgentCliProviders": ["claude", "codex"],
  "ui": {"theme": "dark"}
}
`

// settingsWriteFixture 写假根夹具文件（自动建父目录）。
func settingsWriteFixture(t *testing.T, home, rel, content string) string {
	t.Helper()
	path := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settingsWriteAgent 写 agents 目录下 agent 文件并返回路径。
func settingsWriteAgent(t *testing.T, home, name, content string) string {
	t.Helper()
	return settingsWriteFixture(t, home, ".zcode/agents/"+name+".md", content)
}

// settingsServer 起带假根与写 token 的最小测试服务。
func settingsServer(t *testing.T, home string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestAPITok(t, seedStore(t),
		createTokenFile(t, testToken), WithHomeDir(home)).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// settingsBundle 写临时 zcode.cjs 夹具并设 ZB_ZCODE_BUNDLE（content 空=
// 指向不存在路径，模拟提取不到枚举的降级态）。
func settingsBundle(t *testing.T, content string) {
	t.Helper()
	if content == "" {
		t.Setenv("ZB_ZCODE_BUNDLE", filepath.Join(t.TempDir(), "absent.cjs"))
		return
	}
	path := filepath.Join(t.TempDir(), "zcode.cjs")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZB_ZCODE_BUNDLE", path)
}

// settingsDecode 解析 JSON 字节为通用 map（数字统一 float64，便于 DeepEqual）。
func settingsDecode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("解析 JSON: %v\n%s", err, raw)
	}
	return m
}

// settingsReadMap 读文件并解析为通用 map。
func settingsReadMap(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return settingsDecode(t, raw)
}

// settingsGetItem 取 GET 响应里的单键对象。
func settingsGetItem(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	item, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("响应缺 %q 对象: %v", key, m)
	}
	return item
}

// settingsGlobBackups 返回某文件的备份清单。
func settingsGlobBackups(t *testing.T, path string) []string {
	t.Helper()
	backs, err := filepath.Glob(path + ".bak-*")
	if err != nil {
		t.Fatal(err)
	}
	return backs
}

// TestSettingsSubagentGetDefaults 覆盖：无配置文件时 GET 回缺省值 + configured:false。
func TestSettingsSubagentGetDefaults(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	ts := settingsServer(t, home)

	code, m, raw := doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	mc := settingsGetItem(t, m, "max_concurrency")
	if mc["value"] != float64(settingsMaxConcurrencyDefault) || mc["default"] != float64(settingsMaxConcurrencyDefault) {
		t.Fatalf("max_concurrency 缺省值异常: %v", mc)
	}
	if mc["configured"] != false {
		t.Fatalf("max_concurrency 缺键应 configured:false: %v", mc)
	}
	if !strings.HasSuffix(mc["path"].(string), filepath.Join(".zcode", "cli", "config.json")) {
		t.Fatalf("max_concurrency path 异常: %v", mc["path"])
	}
	bg := settingsGetItem(t, m, "always_background")
	if bg["value"] != true || bg["default"] != true || bg["configured"] != false {
		t.Fatalf("always_background 缺省值异常: %v", bg)
	}
	if m["restart_required"] != true {
		t.Fatalf("restart_required 应为 true: %v", m)
	}
}

// TestSettingsSubagentWritePreservesKeys 覆盖验收 4/6：写入后 hooks/mcp/
// plugins 与 enabledBuiltinAgentCliProviders 逐键保留，GET 回读生效值。
func TestSettingsSubagentWritePreservesKeys(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	cfgPath := settingsWriteFixture(t, home, ".zcode/cli/config.json", settingsCLIConfigFixture)
	setPath := settingsWriteFixture(t, home, ".zcode/v2/setting.json", settingsV2SettingFixture)
	origCfg := settingsReadMap(t, cfgPath)
	origSet := settingsReadMap(t, setPath)
	ts := settingsServer(t, home)

	code, m, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent", testToken,
		map[string]any{"max_concurrency": 3})
	if code != http.StatusOK {
		t.Fatalf("POST max_concurrency 状态=%d 体=%s", code, raw)
	}
	if m["ok"] != true || m["restart_required"] != true {
		t.Fatalf("POST 响应异常: %v", m)
	}
	if bak, _ := m["backup"].(string); bak == "" {
		t.Fatalf("POST 响应缺 backup: %v", m)
	}
	if backs := settingsGlobBackups(t, cfgPath); len(backs) != 1 {
		t.Fatalf("config.json 备份数=%d 期望 1: %v", len(backs), backs)
	}

	gotCfg := settingsReadMap(t, cfgPath)
	for _, key := range []string{"hooks", "mcp", "plugins", "other"} {
		if !reflect.DeepEqual(gotCfg[key], origCfg[key]) {
			t.Fatalf("config.json 键 %q 未保留:\norig=%v\ngot =%v", key, origCfg[key], gotCfg[key])
		}
	}
	tc, ok := gotCfg["toolConcurrency"].(map[string]any)
	if !ok {
		t.Fatalf("toolConcurrency 形态丢失: %v", gotCfg["toolConcurrency"])
	}
	if tc["maxConcurrency"] != float64(3) {
		t.Fatalf("maxConcurrency=%v 期望 3", tc["maxConcurrency"])
	}
	if tc["otherKey"] != "keep-me" {
		t.Fatalf("toolConcurrency 其余键未保留: %v", tc)
	}

	// GET 回读。
	code, m, raw = doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	mc := settingsGetItem(t, m, "max_concurrency")
	if mc["value"] != float64(3) || mc["configured"] != true {
		t.Fatalf("GET 回读 max_concurrency 异常: %v", mc)
	}

	// always_background 写入。
	code, _, raw = doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent", testToken,
		map[string]any{"always_background": false})
	if code != http.StatusOK {
		t.Fatalf("POST always_background 状态=%d 体=%s", code, raw)
	}
	gotSet := settingsReadMap(t, setPath)
	if gotSet["agentAlwaysBackgroundEnabled"] != false {
		t.Fatalf("agentAlwaysBackgroundEnabled=%v 期望 false", gotSet["agentAlwaysBackgroundEnabled"])
	}
	for _, key := range []string{"enabledBuiltinAgentCliProviders", "ui"} {
		if !reflect.DeepEqual(gotSet[key], origSet[key]) {
			t.Fatalf("setting.json 键 %q 未保留:\norig=%v\ngot =%v", key, origSet[key], gotSet[key])
		}
	}
	code, m, raw = doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	bg := settingsGetItem(t, m, "always_background")
	if bg["value"] != false || bg["configured"] != true {
		t.Fatalf("GET 回读 always_background 异常: %v", bg)
	}
}

// TestSettingsSubagentNullDeletes 覆盖验收 5：null=删键，其余键保留。
func TestSettingsSubagentNullDeletes(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	cfgPath := settingsWriteFixture(t, home, ".zcode/cli/config.json",
		`{"hooks": {"enabled": true}, "toolConcurrency": {"maxConcurrency": 7, "otherKey": "k"}}`)
	setPath := settingsWriteFixture(t, home, ".zcode/v2/setting.json",
		`{"agentAlwaysBackgroundEnabled": false, "enabledBuiltinAgentCliProviders": ["claude"]}`)
	ts := settingsServer(t, home)

	code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent", testToken,
		map[string]any{"max_concurrency": nil})
	if code != http.StatusOK {
		t.Fatalf("POST null max_concurrency 状态=%d 体=%s", code, raw)
	}
	cfg := settingsReadMap(t, cfgPath)
	tc, ok := cfg["toolConcurrency"].(map[string]any)
	if !ok {
		t.Fatalf("toolConcurrency 被误删: %v", cfg)
	}
	if _, exists := tc["maxConcurrency"]; exists {
		t.Fatalf("maxConcurrency 未删除: %v", tc)
	}
	if tc["otherKey"] != "k" || !reflect.DeepEqual(cfg["hooks"], map[string]any{"enabled": true}) {
		t.Fatalf("删键后其余键未保留: %v", cfg)
	}

	code, _, raw = doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent", testToken,
		map[string]any{"always_background": nil})
	if code != http.StatusOK {
		t.Fatalf("POST null always_background 状态=%d 体=%s", code, raw)
	}
	set := settingsReadMap(t, setPath)
	if _, exists := set["agentAlwaysBackgroundEnabled"]; exists {
		t.Fatalf("agentAlwaysBackgroundEnabled 未删除: %v", set)
	}
	if !reflect.DeepEqual(set["enabledBuiltinAgentCliProviders"], []any{"claude"}) {
		t.Fatalf("enabledBuiltinAgentCliProviders 未保留: %v", set)
	}

	code, m, raw := doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	if settingsGetItem(t, m, "max_concurrency")["configured"] != false ||
		settingsGetItem(t, m, "always_background")["configured"] != false {
		t.Fatalf("删键后 GET 应 configured:false: %v", m)
	}

	// 父对象缺失时删键=零改动：不得凭空补出 toolConcurrency:{}（空对象
	// 会覆盖 ZCode 侧缺省合并语义）。
	home2 := t.TempDir()
	cfg2Path := settingsWriteFixture(t, home2, ".zcode/cli/config.json", `{"hooks": {"enabled": true}}`)
	ts2 := settingsServer(t, home2)
	code, _, raw = doCtxReq(t, http.MethodPost, ts2.URL+"/api/settings/subagent", testToken,
		map[string]any{"max_concurrency": nil})
	if code != http.StatusOK {
		t.Fatalf("父对象缺失删键状态=%d 体=%s", code, raw)
	}
	if _, exists := settingsReadMap(t, cfg2Path)["toolConcurrency"]; exists {
		t.Fatalf("父对象缺失时不应补出 toolConcurrency: %v", settingsReadMap(t, cfg2Path))
	}
}

// TestSettingsSubagentBackupKeep3 覆盖：备份滚动保留上限 3 份。
func TestSettingsSubagentBackupKeep3(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	cfgPath := settingsWriteFixture(t, home, ".zcode/cli/config.json",
		`{"toolConcurrency": {"maxConcurrency": 10}}`)
	ts := settingsServer(t, home)

	for i := 1; i <= 5; i++ {
		code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent", testToken,
			map[string]any{"max_concurrency": i})
		if code != http.StatusOK {
			t.Fatalf("第 %d 次 POST 状态=%d 体=%s", i, code, raw)
		}
	}
	if backs := settingsGlobBackups(t, cfgPath); len(backs) != ctxBackupKeep {
		t.Fatalf("备份数=%d 期望 %d: %v", len(backs), ctxBackupKeep, backs)
	}
}

// TestSettingsSubagentInvalid 覆盖：非法值与未知字段 400、文件缺失 409 且不代建。
func TestSettingsSubagentInvalid(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	cfgPath := settingsWriteFixture(t, home, ".zcode/cli/config.json", settingsCLIConfigFixture)
	origRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	ts := settingsServer(t, home)

	bad := []map[string]any{
		{"max_concurrency": 0},
		{"max_concurrency": -1},
		{"max_concurrency": "3"},
		{"max_concurrency": 1.5},
		{"always_background": "yes"},
		{"foo": 1},
		{},
	}
	for _, body := range bad {
		code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent", testToken, body)
		if code != http.StatusBadRequest {
			t.Fatalf("body=%v 状态=%d 期望 400 体=%s", body, code, raw)
		}
	}
	afterRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(origRaw, afterRaw) {
		t.Fatalf("非法请求改动了 config.json")
	}
	if backs := settingsGlobBackups(t, cfgPath); len(backs) != 0 {
		t.Fatalf("非法请求产生了备份: %v", backs)
	}

	// 文件缺失：409 且不代建（另外造干净假根）。
	emptyHome := t.TempDir()
	ts2 := settingsServer(t, emptyHome)
	code, _, raw := doCtxReq(t, http.MethodPost, ts2.URL+"/api/settings/subagent", testToken,
		map[string]any{"max_concurrency": 3})
	if code != http.StatusConflict {
		t.Fatalf("缺文件状态=%d 期望 409 体=%s", code, raw)
	}
	if _, err := os.Stat(filepath.Join(emptyHome, ".zcode", "cli", "config.json")); !os.IsNotExist(err) {
		t.Fatalf("缺文件时不应代建（stat err=%v）", err)
	}
	code, _, raw = doCtxReq(t, http.MethodPost, ts2.URL+"/api/settings/subagent", testToken,
		map[string]any{"always_background": true})
	if code != http.StatusConflict {
		t.Fatalf("setting.json 缺失状态=%d 期望 409 体=%s", code, raw)
	}
}

// TestSettingsModelsGet 覆盖：agent 列表/成对态/候选提取/枚举降级。
func TestSettingsModelsGet(t *testing.T) {
	settingsBundle(t, "const x=1;") // 无 enum → 降级 unverified
	home := t.TempDir()
	settingsWriteAgent(t, home, "coder", "---\r\nname: coder\r\nmodel: p1/m1\r\nthoughtLevel: high\r\ndescription: x\r\n---\r\nbody\n")
	settingsWriteAgent(t, home, "one-sided", "---\nname: one-sided\nmodel: p1/m2\ndescription: y\n---\n")
	settingsWriteAgent(t, home, "plain", "---\nname: plain\ndescription: z\n---\n")
	settingsWriteAgent(t, home, "bad name", "---\nname: bad\n---\n") // 名含空格 → 跳过
	settingsWriteFixture(t, home, ".zcode/agents/nested/inner.md", "---\nname: inner\n---\n")
	settingsWriteFixture(t, home, ".zcode/v2/provider_config.json", `{
	  "config": {
	    "providerConfigRules": {"providerRules": [
	      {"providerId": "p1", "config": {"personalModelIds": ["m1", "m2"], "modelOrder": ["m2"]}}
	    ]},
	    "modelConfigRules": {"providerModelRules": [
	      {"modelId": "m3", "providerId": "p2", "config": {"properties": {"contextWindow": 100000}}}
	    ]}
	  }
	}`)
	ts := settingsServer(t, home)

	code, m, raw := doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent-models", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	agents, ok := m["agents"].([]any)
	if !ok || len(agents) != 3 {
		t.Fatalf("agents 数量=%v 期望 3: %v", m["agents"], m["agents"])
	}
	byName := map[string]map[string]any{}
	for _, el := range agents {
		a := el.(map[string]any)
		byName[a["name"].(string)] = a
	}
	if byName["coder"]["model"] != "p1/m1" || byName["coder"]["thought_level"] != "high" || byName["coder"]["has_pair"] != true {
		t.Fatalf("coder 行异常: %v", byName["coder"])
	}
	if byName["one-sided"]["has_pair"] != false {
		t.Fatalf("one-sided 应 has_pair:false: %v", byName["one-sided"])
	}
	if byName["plain"]["has_pair"] != true {
		t.Fatalf("plain 双缺应 has_pair:true: %v", byName["plain"])
	}
	if names := []string{agents[0].(map[string]any)["name"].(string), agents[1].(map[string]any)["name"].(string), agents[2].(map[string]any)["name"].(string)}; !reflect.DeepEqual(names, []string{"coder", "one-sided", "plain"}) {
		t.Fatalf("agents 未按名排序: %v", names)
	}

	cands, ok := m["candidates"].([]any)
	if !ok || len(cands) == 0 {
		t.Fatalf("candidates 为空: %v", m["candidates"])
	}
	gotIDs := map[string]bool{}
	for _, el := range cands {
		c := el.(map[string]any)
		gotIDs[c["id"].(string)] = true
		if c["provider"].(string)+"/"+c["model"].(string) != c["id"].(string) {
			t.Fatalf("candidate id 形态异常: %v", c)
		}
	}
	for _, want := range []string{"p1/m1", "p1/m2", "p2/m3"} {
		if !gotIDs[want] {
			t.Fatalf("candidates 缺 %q: %v", want, gotIDs)
		}
	}
	if levels, _ := m["thought_levels"].([]any); len(levels) != 0 {
		t.Fatalf("枚举缺失时应返回 []: %v", m["thought_levels"])
	}
	if m["thought_levels_source"] != "unverified" {
		t.Fatalf("source=%v 期望 unverified", m["thought_levels_source"])
	}
}

// TestSettingsModelsTolerantGet 覆盖：agents 目录缺失、provider_config.json
// 损坏时 GET 仍 200 且三数组均为 []（空数组非 null，前端零分支处理）。
func TestSettingsModelsTolerantGet(t *testing.T) {
	settingsBundle(t, "")
	home := t.TempDir()
	settingsWriteFixture(t, home, ".zcode/v2/provider_config.json", `{ broken json`)
	ts := settingsServer(t, home)
	code, m, raw := doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent-models", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	for _, key := range []string{"agents", "candidates", "thought_levels"} {
		arr, ok := m[key].([]any)
		if !ok || len(arr) != 0 {
			t.Fatalf("%s 应为空数组，实际 %v", key, m[key])
		}
	}
	if m["thought_levels_source"] != "unverified" {
		t.Fatalf("source=%v 期望 unverified", m["thought_levels_source"])
	}
}

// TestSettingsModelsExtractThoughtLevels 覆盖：bundle 内有枚举时提取生效。
func TestSettingsModelsExtractThoughtLevels(t *testing.T) {
	settingsBundle(t, `var X=d.object({thoughtLevel:d.enum(["minimal","low","high"]).optional()});`)
	home := t.TempDir()
	ts := settingsServer(t, home)
	code, m, raw := doCtxReq(t, http.MethodGet, ts.URL+"/api/settings/subagent-models", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 状态=%d 体=%s", code, raw)
	}
	levels, _ := m["thought_levels"].([]any)
	want := []any{"minimal", "low", "high"}
	if !reflect.DeepEqual(levels, want) {
		t.Fatalf("thought_levels=%v 期望 %v", levels, want)
	}
	if m["thought_levels_source"] != "zcode.cjs" {
		t.Fatalf("source=%v 期望 zcode.cjs", m["thought_levels_source"])
	}
}

// TestSettingsModelsPairWriteCRLF 覆盖验收 7：成对写入、CRLF 保持、其余行
// 逐字节不变、重复写入原位替换不产生重复键。
func TestSettingsModelsPairWriteCRLF(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	orig := "---\r\nname: coder\r\ndescription: test agent\r\ntools: Read, Write\r\n---\r\nbody line\n"
	path := settingsWriteAgent(t, home, "coder", orig)
	ts := settingsServer(t, home)

	code, m, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken,
		map[string]any{"agent": "coder", "model": "new-provider-2/deepseek-v4.1-flash", "thought_level": "high"})
	if code != http.StatusOK {
		t.Fatalf("POST 状态=%d 体=%s", code, raw)
	}
	if m["ok"] != true || m["restart_required"] != true {
		t.Fatalf("POST 响应异常: %v", m)
	}
	want := "---\r\nname: coder\r\ndescription: test agent\r\ntools: Read, Write\r\n" +
		"model: new-provider-2/deepseek-v4.1-flash\r\nthoughtLevel: high\r\n---\r\nbody line\n"
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("成对写入结果不符:\nwant=%q\n got=%q", want, string(got))
	}
	if backs := settingsGlobBackups(t, path); len(backs) != 1 {
		t.Fatalf("agent 备份数=%d 期望 1: %v", len(backs), backs)
	}

	// 重复写入：原位替换，不新增键行。
	code, _, raw = doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken,
		map[string]any{"agent": "coder", "model": "p2/m2", "thought_level": "low"})
	if code != http.StatusOK {
		t.Fatalf("第二次 POST 状态=%d 体=%s", code, raw)
	}
	want2 := strings.Replace(want, "model: new-provider-2/deepseek-v4.1-flash", "model: p2/m2", 1)
	want2 = strings.Replace(want2, "thoughtLevel: high", "thoughtLevel: low", 1)
	got, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want2 {
		t.Fatalf("原位替换结果不符:\nwant=%q\n got=%q", want2, string(got))
	}
	if strings.Count(string(got), "model:") != 1 || strings.Count(string(got), "thoughtLevel:") != 1 {
		t.Fatalf("出现重复键行:\n%s", got)
	}
}

// TestSettingsModelsReplacePreservesOrder 覆盖：已有两键原位替换、其余行
// 逐字节不变（键序不变）。
func TestSettingsModelsReplacePreservesOrder(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	orig := "---\nname: x\nmodel: old/p\ndescription: d\nthoughtLevel: low\ntools: Read\n---\nbody"
	path := settingsWriteAgent(t, home, "x", orig)
	ts := settingsServer(t, home)

	code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken,
		map[string]any{"agent": "x", "model": "new/p", "thought_level": "medium"})
	if code != http.StatusOK {
		t.Fatalf("POST 状态=%d 体=%s", code, raw)
	}
	want := "---\nname: x\nmodel: new/p\ndescription: d\nthoughtLevel: medium\ntools: Read\n---\nbody"
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("原位替换结果不符:\nwant=%q\n got=%q", want, string(got))
	}
}

// TestSettingsModelsClear 覆盖验收 7 后半：空 model 删两行且其余行逐字节不变。
func TestSettingsModelsClear(t *testing.T) {
	settingsBundle(t, "const x=1;")
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"empty", map[string]any{"agent": "coder", "model": ""}},
		{"null", map[string]any{"agent": "coder", "model": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			orig := "---\r\nname: coder\r\nmodel: p/m\r\nthoughtLevel: high\r\ntools: Read\r\n---\r\nbody\r\n"
			path := settingsWriteAgent(t, home, "coder", orig)
			ts := settingsServer(t, home)
			code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken, tc.body)
			if code != http.StatusOK {
				t.Fatalf("POST 状态=%d 体=%s", code, raw)
			}
			want := "---\r\nname: coder\r\ntools: Read\r\n---\r\nbody\r\n"
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Fatalf("清除结果不符:\nwant=%q\n got=%q", want, string(got))
			}
		})
	}
}

// TestSettingsModelsValidation 覆盖：成对/斜杠/白名单/未知 agent/穿越/未知字段/无 frontmatter。
func TestSettingsModelsValidation(t *testing.T) {
	settingsBundle(t, "const x=1;")
	home := t.TempDir()
	settingsWriteAgent(t, home, "coder", "---\nname: coder\n---\nbody")
	settingsWriteFixture(t, home, ".zcode/agents/nofm.md", "no frontmatter here\n")
	ts := settingsServer(t, home)

	bad := []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"agent": "coder", "model": "p/m"}, http.StatusBadRequest},                             // 缺 thought_level
		{map[string]any{"agent": "coder", "model": "nomodel", "thought_level": "low"}, http.StatusBadRequest}, // 缺 /
		{map[string]any{"agent": "coder", "model": "p/m x", "thought_level": "low"}, http.StatusBadRequest},   // 含空白
		{map[string]any{"agent": "coder", "model": "p/m", "thought_level": "l ow"}, http.StatusBadRequest},    // level 含空白
		{map[string]any{"agent": "coder", "model": "p/m", "thought_level": "low", "extra": 1}, http.StatusBadRequest},
		{map[string]any{"agent": "nope", "model": "", "thought_level": ""}, http.StatusNotFound},   // 未知 agent
		{map[string]any{"agent": "../x", "model": "", "thought_level": ""}, http.StatusBadRequest}, // 穿越
		{map[string]any{"agent": "a/b", "model": "", "thought_level": ""}, http.StatusBadRequest},
		{map[string]any{"agent": "..", "model": "", "thought_level": ""}, http.StatusBadRequest},
		{map[string]any{"agent": "", "model": "", "thought_level": ""}, http.StatusBadRequest},
		{map[string]any{"agent": "nofm", "model": "", "thought_level": ""}, http.StatusConflict}, // 无 frontmatter
	}
	for _, c := range bad {
		code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken, c.body)
		if code != c.want {
			t.Fatalf("body=%v 状态=%d 期望 %d 体=%s", c.body, code, c.want, raw)
		}
	}
	// 原文件未被改动（全部拒绝路径零写入）。
	raw, err := os.ReadFile(filepath.Join(home, ".zcode", "agents", "coder.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "---\nname: coder\n---\nbody" {
		t.Fatalf("拒绝路径写坏了 agent 文件: %q", raw)
	}
}

// TestSettingsModelsWhitelist 覆盖：白名单非空时校验、为空时接受任意非空值。
func TestSettingsModelsWhitelist(t *testing.T) {
	home := t.TempDir()
	settingsWriteAgent(t, home, "coder", "---\nname: coder\n---\nbody")
	ts := settingsServer(t, home)

	settingsBundle(t, `X=d.object({thoughtLevel:d.enum(["low","high"]).optional()})`)
	code, _, raw := doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken,
		map[string]any{"agent": "coder", "model": "p/m", "thought_level": "extreme"})
	if code != http.StatusBadRequest {
		t.Fatalf("白名单外值状态=%d 期望 400 体=%s", code, raw)
	}
	code, _, raw = doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken,
		map[string]any{"agent": "coder", "model": "p/m", "thought_level": "high"})
	if code != http.StatusOK {
		t.Fatalf("白名单内值状态=%d 期望 200 体=%s", code, raw)
	}

	settingsBundle(t, "") // 提取不到 → 接受任意非空字符串（降级）
	code, _, raw = doCtxReq(t, http.MethodPost, ts.URL+"/api/settings/subagent-models", testToken,
		map[string]any{"agent": "coder", "model": "p/m2", "thought_level": "mystery"})
	if code != http.StatusOK {
		t.Fatalf("降级态任意值状态=%d 期望 200 体=%s", code, raw)
	}
}
