// 工具白名单（--tools）与只读注解测试：list/call 双门过滤、默认全量不变、
// ParseToolSet 边界（空/去重/未知/大小写敏感）、注解只标查询三工具+grep/glob 共五个。
package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func runFeedWith(t *testing.T, sv *Server, input string) []string {
	t.Helper()
	var out, logbuf bytes.Buffer
	if err := sv.Serve(strings.NewReader(input), &out, &logbuf); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(out.String(), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func toolsOf(t *testing.T, line string) []map[string]any {
	t.Helper()
	var resp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("解析 tools/list 响应失败: %v (%s)", err, line)
	}
	return resp.Result.Tools
}

func toolNamesOf(tools []map[string]any) []string {
	out := make([]string, 0, len(tools))
	for _, tl := range tools {
		out = append(out, tl["name"].(string))
	}
	return out
}

func TestParseToolSet(t *testing.T) {
	cases := []struct {
		spec    string
		want    []string
		wantErr string // 非空=期望报错且信息含该子串
	}{
		{spec: "", want: nil},
		{spec: "   ", want: nil},
		{spec: "all", want: nil},
		{spec: "lessons_query", want: []string{"lessons_query"}},
		{spec: "grep,glob", want: []string{"grep", "glob"}},
		{spec: " lessons_query , run_script ,lessons_query", want: []string{"lessons_query", "run_script"}},
		{spec: "bogus", wantErr: "bogus"},
		{spec: "Lessons_Query", wantErr: "Lessons_Query"},
		{spec: "ALL", wantErr: "ALL"},
		{spec: "lessons_query,,run_script", wantErr: "空项"},
	}
	for _, c := range cases {
		got, err := ParseToolSet(c.spec)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("ParseToolSet(%q) err=%v，期望含 %q", c.spec, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseToolSet(%q) 意外报错: %v", c.spec, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("ParseToolSet(%q)=%v，期望 %v", c.spec, got, c.want)
		}
		for i := range c.want {
			if got[i] != c.want[i] {
				t.Fatalf("ParseToolSet(%q)=%v，期望 %v", c.spec, got, c.want)
			}
		}
	}
}

func TestParseToolSetErrorListsAllNames(t *testing.T) {
	_, err := ParseToolSet("bogus")
	if err == nil {
		t.Fatal("期望报错")
	}
	names := ToolNames()
	if len(names) != 9 {
		t.Fatalf("合法工具名应为 9 个，实得 %d: %v", len(names), names)
	}
	for _, n := range names {
		if !strings.Contains(err.Error(), n) {
			t.Fatalf("错误信息未列合法名 %s: %v", n, err)
		}
	}
}

func TestToolsListWhitelist(t *testing.T) {
	s := seedStore(t)
	lines := runFeedWith(t, NewWithTools(s, "t", []string{"lessons_query", "run_script"}),
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	if len(lines) != 1 {
		t.Fatalf("响应行数=%d", len(lines))
	}
	names := toolNamesOf(toolsOf(t, lines[0]))
	if len(names) != 2 || names[0] != "lessons_query" || names[1] != "run_script" {
		t.Fatalf("白名单 tools/list=%v，期望 [lessons_query run_script]", names)
	}
}

func TestToolsListDefaultAll(t *testing.T) {
	s := seedStore(t)
	lines := runFeedWith(t, NewWithTools(s, "t", nil), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	if got := len(toolsOf(t, lines[0])); got != 9 {
		t.Fatalf("nil 白名单应全量 9 工具，实得 %d", got)
	}
}

func TestToolsCallDisabled(t *testing.T) {
	s := seedStore(t)
	sv := NewWithTools(s, "t", []string{"lessons_query"})
	lines := runFeedWith(t, sv, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_exec","arguments":{"exe":"echo"}}}`+"\n")
	if len(lines) != 1 {
		t.Fatalf("响应行数=%d", len(lines))
	}
	if !strings.Contains(lines[0], "tool disabled: run_exec") || !strings.Contains(lines[0], `"isError":true`) {
		t.Fatalf("未启用工具应返回 isError+tool disabled: %s", lines[0])
	}
	// 同一实例的已启用工具不受影响。
	lines = runFeedWith(t, sv, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"示例"}}}`+"\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "示例条目一") {
		t.Fatalf("启用工具调用异常: %v", lines)
	}
}

func TestReadOnlyAnnotations(t *testing.T) {
	s := seedStore(t)
	lines := runFeedWith(t, New(s, "t"), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	readOnly := map[string]bool{"lessons_query": true, "knowledge_query": true, "env_query": true, "grep": true, "glob": true}
	for _, tl := range toolsOf(t, lines[0]) {
		name := tl["name"].(string)
		ann, has := tl["annotations"].(map[string]any)
		if readOnly[name] {
			if !has || ann["readOnlyHint"] != true || ann["idempotentHint"] != true {
				t.Fatalf("%s 应有 readOnlyHint+idempotentHint 注解: %v", name, tl["annotations"])
			}
			continue
		}
		// 执行类/写入类刻意不标（destructiveHint 被客户端消费会变每调用弹审批）。
		if has {
			t.Fatalf("%s 不应有 annotations: %v", name, ann)
		}
	}
}
