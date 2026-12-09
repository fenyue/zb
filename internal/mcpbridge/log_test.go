package mcpbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSecretsFromAndScrub：URL 查询值与 header 值都必须被替换，空值不得参与替换。
func TestSecretsFromAndScrub(t *testing.T) {
	const (
		urlSecret = "url-secret-123"
		hdrSecret = "hdr-secret-456"
	)
	upURL := "https://mcp.example/mcp?api_key=" + urlSecret + "&tools=web_search"
	headers := map[string]string{
		"x-api-key": hdrSecret,
		"X-Empty":   "",
	}
	secrets := SecretsFrom(upURL, headers)
	if !containsString(secrets, urlSecret) {
		t.Errorf("SecretsFrom 未包含 URL 查询值 %q: %q", urlSecret, secrets)
	}
	if !containsString(secrets, hdrSecret) {
		t.Errorf("SecretsFrom 未包含 header 值 %q: %q", hdrSecret, secrets)
	}
	if containsString(secrets, "") {
		t.Errorf("SecretsFrom 收集了空值: %q", secrets)
	}

	in := "POST " + upURL + " x-api-key: " + hdrSecret + " failed"
	out := Scrub(in, secrets)
	for _, leak := range []string{urlSecret, hdrSecret} {
		if strings.Contains(out, leak) {
			t.Errorf("Scrub 后仍含明文 %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, redacted) {
		t.Errorf("Scrub 结果 = %q, want 含 %s", out, redacted)
	}

	// 不在 secrets 里的 URL 查询值也要按 k=v 形态兜底替换。
	got := Scrub("see https://x.example/mcp?token=zzz-999&x=1", nil)
	if strings.Contains(got, "zzz-999") {
		t.Errorf("查询值未兜底脱敏: %s", got)
	}
	if !strings.Contains(got, "token="+redacted) {
		t.Errorf("查询值形态 = %s, want token=<redacted>", got)
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// TestLoggerAttemptJSONL：JSONL 行可反序列化、字段齐全、全文无 secret。
func TestLoggerAttemptJSONL(t *testing.T) {
	file := filepath.Join(t.TempDir(), "bridge", "retry.jsonl")
	var stderr bytes.Buffer
	l := NewLogger(&stderr, file, "exa", []string{"hdr-secret-456"})
	l.Attempt("tools/call", KindCall, AttemptInfo{
		Attempt: 1,
		Limit:   10 * time.Second,
		Phase:   "connect",
		Status:  0,
		Elapsed: 1500 * time.Millisecond,
		Err:     errors.New("dial failed: x-api-key=hdr-secret-456"),
	})

	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("读留痕文件: %v", err)
	}
	line := strings.TrimSpace(string(b))
	var rec map[string]any
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("JSONL 行不可反序列化: %v (%q)", err, line)
	}
	want := map[string]any{
		"server": "exa", "method": "tools/call", "kind": "call",
		"attempt": float64(1), "limit_ms": float64(10000), "elapsed_ms": float64(1500),
		"phase": "connect", "status": float64(0),
	}
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("字段 %s = %v, want %v", k, rec[k], v)
		}
	}
	if ts, ok := rec["ts"].(string); !ok || ts == "" {
		t.Errorf("ts = %v, want 非空字符串", rec["ts"])
	}
	if strings.Contains(line, "hdr-secret-456") {
		t.Errorf("JSONL 泄漏 secret: %s", line)
	}
	if strings.Contains(stderr.String(), "hdr-secret-456") {
		t.Errorf("stderr 泄漏 secret: %s", stderr.String())
	}
	if strings.Count(strings.TrimSuffix(stderr.String(), "\n"), "\n") != 0 {
		t.Errorf("stderr 不是单行: %q", stderr.String())
	}
}

// TestLoggerStderrOnly：file 为空时只写 stderr。
func TestLoggerStderrOnly(t *testing.T) {
	var stderr bytes.Buffer
	l := NewLogger(&stderr, "", "exa", nil)
	l.Attempt("tools/list", KindControl, AttemptInfo{Attempt: 1, Limit: time.Second, Phase: "response", Status: 200})
	l.Error("boom")
	if !strings.Contains(stderr.String(), "tools/list") || !strings.Contains(stderr.String(), "boom") {
		t.Errorf("stderr = %q, want 含工具名与错误文本", stderr.String())
	}
	if got := strings.Count(stderr.String(), "\n"); got != 2 {
		t.Errorf("stderr 行数 = %d, want 2: %q", got, stderr.String())
	}
}

// TestLoggerFileFailureDegraded：留痕文件不可写时只在 stderr 提示一次，不 panic、
// 不影响调用方。
func TestLoggerFileFailureDegraded(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("准备阻塞文件: %v", err)
	}
	var stderr bytes.Buffer
	l := NewLogger(&stderr, filepath.Join(blocker, "retry.jsonl"), "exa", nil)
	info := AttemptInfo{Attempt: 1, Limit: time.Second, Phase: "connect", Err: errors.New("dial failed")}
	l.Attempt("tools/list", KindControl, info)
	l.Attempt("tools/list", KindControl, info)
	if got := strings.Count(stderr.String(), "留痕文件写入失败"); got != 1 {
		t.Errorf("失败提示次数 = %d, want 1: %q", got, stderr.String())
	}
}

// TestLoggerSuccessNotPersisted：成功尝试只写 stderr，不创建/追加 JSONL；
// 失败尝试仍落盘（重试留痕只留失败）。
func TestLoggerSuccessNotPersisted(t *testing.T) {
	file := filepath.Join(t.TempDir(), "bridge", "retry.jsonl")
	var stderr bytes.Buffer
	l := NewLogger(&stderr, file, "exa", nil)
	l.Attempt("tools/call", KindCall, AttemptInfo{Attempt: 1, Limit: time.Second, Phase: "response", Status: 200})
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("成功尝试不应创建 JSONL: err=%v", err)
	}
	if !strings.Contains(stderr.String(), "tools/call") {
		t.Fatalf("成功尝试 stderr 仍应留一行: %q", stderr.String())
	}
	l.Attempt("tools/call", KindCall, AttemptInfo{Attempt: 1, Limit: time.Second, Phase: "connect", Err: errors.New("dial failed")})
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("失败尝试应写 JSONL: %v", err)
	}
	if got := strings.Count(strings.TrimSpace(string(b)), "\n"); got != 0 {
		t.Fatalf("JSONL 应只有失败那一行: %q", string(b))
	}
	if !strings.Contains(string(b), `"phase":"connect"`) {
		t.Fatalf("JSONL 内容不对: %s", string(b))
	}
}

// TestSecretsFromURLUserinfo：URL userinfo（user:pass@host）也纳入脱敏。
func TestSecretsFromURLUserinfo(t *testing.T) {
	const (
		user = "bridge-user"
		pass = "bridge-pass-789"
	)
	upURL := "https://" + user + ":" + pass + "@mcp.example/mcp"
	secrets := SecretsFrom(upURL, nil)
	if !containsString(secrets, user) || !containsString(secrets, pass) {
		t.Fatalf("SecretsFrom 未包含 userinfo: %q", secrets)
	}
	out := Scrub("dial https://"+user+":"+pass+"@mcp.example/mcp failed", secrets)
	if strings.Contains(out, user) || strings.Contains(out, pass) {
		t.Fatalf("userinfo 未脱敏: %s", out)
	}
}
