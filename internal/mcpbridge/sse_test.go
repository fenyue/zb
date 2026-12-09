package mcpbridge

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestDecodeBodySSE 覆盖 SSE 规范里桥接会遇到的形态：多事件、多行 data、
// CRLF、注释、无尾随空行与非法 JSON。
func TestDecodeBodySSE(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    []string
		wantErr bool
	}{
		{name: "single event", body: "data: {\"a\":1}\n\n", want: []string{`{"a":1}`}},
		{name: "multiple events", body: "data: {\"a\":1}\n\ndata: {\"b\":2}\n\n", want: []string{`{"a":1}`, `{"b":2}`}},
		{name: "multiline data", body: "data: {\"a\":\ndata: 1}\n\n", want: []string{"{\"a\":\n1}"}},
		{name: "crlf", body: "data: {\"a\":1}\r\n\r\n", want: []string{`{"a":1}`}},
		{name: "comment and other fields", body: ": keepalive\nevent: message\nid: 7\nretry: 100\ndata: {\"a\":1}\n\n", want: []string{`{"a":1}`}},
		{name: "no trailing blank line", body: "data: {\"a\":1}\n", want: []string{`{"a":1}`}},
		{name: "invalid json", body: "data: not-json\n\n", wantErr: true},
		{name: "empty stream", body: "", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			err := DecodeBody("text/event-stream; charset=utf-8", strings.NewReader(tc.body), func(msg json.RawMessage) {
				got = append(got, string(msg))
			})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际 nil（got=%q）", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("DecodeBody: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("消息数 = %d (%q), want %d (%q)", len(got), got, len(tc.want), tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("第 %d 条 = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestDecodeBodyJSON 覆盖 application/json 整体解析、空体与不支持的类型。
func TestDecodeBodyJSON(t *testing.T) {
	var got []string
	if err := DecodeBody("application/json; charset=utf-8", strings.NewReader("{\n  \"a\": 1\n}"), func(msg json.RawMessage) {
		got = append(got, string(msg))
	}); err != nil {
		t.Fatalf("DecodeBody: %v", err)
	}
	if len(got) != 1 || !strings.Contains(got[0], `"a"`) {
		t.Fatalf("got = %q, want 单条消息", got)
	}

	// 空体（如 202）视为没有消息。
	got = nil
	if err := DecodeBody("application/json", strings.NewReader("  \n"), func(msg json.RawMessage) {
		got = append(got, string(msg))
	}); err != nil {
		t.Fatalf("空体应视为无消息: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("空体 emit = %q, want 0 条", got)
	}

	// 非法 JSON。
	if err := DecodeBody("application/json", strings.NewReader("{bad"), func(json.RawMessage) {}); err == nil {
		t.Fatal("非法 JSON 应报错")
	}

	// 缺失 Content-Type 按 JSON 处理；不支持的类型必须报错而不是猜。
	got = nil
	if err := DecodeBody("", strings.NewReader(`{"ok":true}`), func(msg json.RawMessage) {
		got = append(got, string(msg))
	}); err != nil || len(got) != 1 {
		t.Fatalf("空 Content-Type 应按 JSON 解析: err=%v got=%q", err, got)
	}
	if err := DecodeBody("text/html", strings.NewReader("<html></html>"), func(json.RawMessage) {}); err == nil {
		t.Fatal("text/html 应报错")
	}
}
