package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// entrySnapshot 用 JSON 往返造一份独立副本（断言「原条目」不被后续改动污染）。
func entrySnapshot(t *testing.T, entry map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuildBridgedRoundTrip(t *testing.T) {
	entry := map[string]any{
		"type":      "http",
		"url":       "https://mcp.exa.ai/mcp?tools=web_search_exa&secret=query-value",
		"headers":   map[string]any{"x-api-key": "sk-secret-value", "X-Trace": "off"},
		"timeoutMs": float64(45000),
		"enabled":   true,
	}
	before := entrySnapshot(t, entry)
	if IsBridged(entry) {
		t.Fatal("http 条目不应被判为桥接形态")
	}
	exe1 := filepath.Join(t.TempDir(), "zb.exe")
	db1 := filepath.Join(t.TempDir(), "db")
	if err := BuildBridged(entry, exe1, db1, "exa"); err != nil {
		t.Fatalf("BuildBridged: %v", err)
	}
	if !IsBridged(entry) {
		t.Fatalf("BuildBridged 后仍不是桥接形态: %v", entry)
	}
	if entry["type"] != "stdio" {
		t.Fatalf("type=%v", entry["type"])
	}
	if entry["command"] != exe1 {
		t.Fatalf("command=%v", entry["command"])
	}
	args, _ := entry["args"].([]any)
	wantArgs := []any{"bridge", "--data", db1, "--name", "exa"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("args=%v want %v", args, wantArgs)
	}
	if entry["timeoutMs"] != float64(45000) {
		t.Fatalf("timeoutMs 应保留原值: %v", entry["timeoutMs"])
	}
	if entry["enabled"] != true {
		t.Fatalf("非形态键 enabled 被丢: %v", entry)
	}
	if _, has := entry["url"]; has {
		t.Fatal("外层 url 应移入 env，不应保留副本")
	}
	if _, has := entry["headers"]; has {
		t.Fatal("外层 headers 应移入 env，不应保留副本")
	}

	spec, original, err := ParseBridged(entry)
	if err != nil {
		t.Fatalf("ParseBridged: %v", err)
	}
	if spec.URL != before["url"] || spec.Headers["x-api-key"] != "sk-secret-value" || spec.Headers["X-Trace"] != "off" {
		t.Fatalf("spec 往返不一致: %+v", spec)
	}
	if !reflect.DeepEqual(original, before) {
		t.Fatalf("ZB_BRIDGE_ORIGINAL 与原条目不等\nwant: %v\ngot:  %v", before, original)
	}

	// 幂等刷新：换 exe/数据目录只动 command/args，spec/original 逐键不变。
	exe2 := filepath.Join(t.TempDir(), "zb.exe")
	db2 := filepath.Join(t.TempDir(), "db")
	if err := BuildBridged(entry, exe2, db2, "exa"); err != nil {
		t.Fatalf("二次 BuildBridged: %v", err)
	}
	if entry["command"] != exe2 {
		t.Fatalf("command 未刷新: %v", entry["command"])
	}
	args2, _ := entry["args"].([]any)
	wantArgs2 := []any{"bridge", "--data", db2, "--name", "exa"}
	if !reflect.DeepEqual(args2, wantArgs2) {
		t.Fatalf("args 未刷新: %v", args2)
	}
	spec2, original2, err := ParseBridged(entry)
	if err != nil {
		t.Fatalf("二次 ParseBridged: %v", err)
	}
	if !reflect.DeepEqual(spec2, spec) || !reflect.DeepEqual(original2, before) {
		t.Fatal("刷新 exe 路径污染了 spec/original")
	}
}

func TestBuildBridgedRejects(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "zb.exe")
	db := filepath.Join(t.TempDir(), "db")
	if err := BuildBridged(map[string]any{"type": "stdio", "command": "x"}, exe, db, "exa"); err == nil {
		t.Fatal("缺 url 的非桥接条目应拒绝 adopt")
	}
	entry := map[string]any{"url": "https://mcp.exa.ai/mcp", "headers": map[string]any{"x-api-key": float64(1)}}
	if err := BuildBridged(entry, exe, db, "exa"); err == nil {
		t.Fatal("headers 含非字符串值应拒绝")
	}
	if err := BuildBridged(map[string]any{"url": "https://x/mcp"}, "relative/zb", db, "exa"); err == nil {
		t.Fatal("相对 exe 路径应拒绝")
	}
	// 已是桥接形态但 env 坏了：拒绝而不是把坏条目当原始条目覆盖。
	broken := map[string]any{
		"type": "stdio", "command": exe,
		"args": []any{"bridge"}, "env": map[string]any{EnvUpstream: "not-json"},
	}
	if err := BuildBridged(broken, exe, db, "exa"); err == nil {
		t.Fatal("桥接形态 env 非法应拒绝")
	}
}

func TestBuildBridgedRejectsNonHTTPShape(t *testing.T) {
	exe := filepath.Join(t.TempDir(), "zb.exe")
	db := filepath.Join(t.TempDir(), "db")
	cases := []struct {
		name  string
		entry map[string]any
	}{
		{"sse type", map[string]any{"type": "sse", "url": "https://x/mcp"}},
		{"带 url 的 stdio", map[string]any{"type": "stdio", "command": "x", "url": "https://x/mcp"}},
		{"非 http scheme", map[string]any{"type": "http", "url": "ftp://x/mcp"}},
	}
	for _, c := range cases {
		if err := BuildBridged(c.entry, exe, db, "exa"); err == nil {
			t.Fatalf("%s: 应拒绝 adopt", c.name)
		}
	}
}

func TestParseOriginalIndependentOfUpstream(t *testing.T) {
	entry := map[string]any{"type": "http", "url": "https://mcp.exa.ai/mcp", "headers": map[string]any{"x-api-key": "k"}}
	exe := filepath.Join(t.TempDir(), "zb.exe")
	db := filepath.Join(t.TempDir(), "db")
	if err := BuildBridged(entry, exe, db, "exa"); err != nil {
		t.Fatal(err)
	}
	delete(entry["env"].(map[string]any), EnvUpstream) // 模拟用户删坏 UPSTREAM
	original, err := ParseOriginal(entry)
	if err != nil {
		t.Fatalf("只缺 UPSTREAM 时 ParseOriginal 应成功: %v", err)
	}
	spec, _, perr := ParseBridged(entry)
	if perr == nil {
		t.Fatalf("ParseBridged 应因缺 UPSTREAM 失败: %+v", spec)
	}
	if _, has := original["url"]; !has {
		t.Fatalf("ORIGINAL 还原内容不完整: %v", original)
	}
}

func TestParseBridgeArgs(t *testing.T) {
	cases := []struct {
		args    []any
		dataDir string
		name    string
		ok      bool
	}{
		{[]any{"bridge", "--data", `C:\data\db`, "--name", "exa"}, `C:\data\db`, "exa", true},
		{[]any{"bridge", "--data=C:/data/db", "--name=exa"}, "C:/data/db", "exa", true},
		{[]any{"bridge", "-data", "D:/db", "-name", "exa"}, "D:/db", "exa", true},
		{[]any{"bridge", "--name", "exa"}, "", "exa", false},
	}
	for _, c := range cases {
		dataDir, name, ok := ParseBridgeArgs(c.args)
		if dataDir != c.dataDir || name != c.name || ok != c.ok {
			t.Fatalf("ParseBridgeArgs(%v) = (%q,%q,%v), want (%q,%q,%v)", c.args, dataDir, name, ok, c.dataDir, c.name, c.ok)
		}
	}
}

func TestIsBridgedClassification(t *testing.T) {
	envUp := map[string]any{EnvUpstream: `{"url":"https://x/mcp"}`}
	envOrig := map[string]any{EnvOriginal: `{"type":"http"}`}
	cases := []struct {
		name  string
		entry map[string]any
		want  bool
	}{
		{"nil", nil, false},
		{"http", map[string]any{"type": "http", "url": "https://x/mcp"}, false},
		{"其他 exe 无 env", map[string]any{"command": "C:/other/tool.exe", "args": []any{"bridge"}}, false},
		{"本 exe 无 bridge", map[string]any{"command": "C:/tools/zb.exe", "args": []any{"serve"}, "env": envUp}, false},
		{"本 exe 桥接", map[string]any{"command": "C:/tools/zb.exe", "args": []any{"bridge", "--name", "exa"}, "env": envUp}, true},
		{"linux 产物名", map[string]any{"command": "C:/tools/zb-linux-amd64", "args": []any{"bridge"}, "env": envUp}, true},
		{"改名 exe", map[string]any{"command": "C:/tools/renamed-tool", "args": []any{"bridge"}, "env": envOrig}, true},
		{"只有 ORIGINAL", map[string]any{"command": "C:/tools/zb.exe", "args": []any{"bridge"}, "env": envOrig}, true},
	}
	for _, c := range cases {
		if got := IsBridged(c.entry); got != c.want {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestRunFromEnvEmptyUpstream(t *testing.T) {
	t.Setenv(EnvUpstream, "")
	var out, errw bytes.Buffer
	code := RunFromEnv(context.Background(), strings.NewReader(""), &out, &errw, t.TempDir(), "exa")
	if code == 0 {
		t.Fatal("未配置上游应非零退出")
	}
	if out.Len() != 0 {
		t.Fatalf("stdout 必须为空（只允许 JSON-RPC 帧）: %q", out.String())
	}
	if !strings.Contains(errw.String(), "adopt") {
		t.Fatalf("stderr 应提示先 adopt: %q", errw.String())
	}
}

func TestSpecFromEnvRejectsBadJSONWithoutLeak(t *testing.T) {
	_, err := SpecFromEnv(func(string) string { return `{"url":"https://x/?key=sk-secret"` })
	if err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	if strings.Contains(err.Error(), "sk-secret") {
		t.Fatalf("错误信息泄漏了密钥值: %v", err)
	}
}
