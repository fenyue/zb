// 工具白名单（--tools）与只读注解测试：list/call 双门过滤、默认全量不变、
// ParseToolSet 边界（空/去重/未知/大小写敏感）、注解只标查询三工具+grep/glob/list_tags 共六个。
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
	if len(names) != 13 {
		t.Fatalf("合法工具名应为 13 个，实得 %d: %v", len(names), names)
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
	if got := len(toolsOf(t, lines[0])); got != 13 {
		t.Fatalf("nil 白名单应全量 13 工具，实得 %d", got)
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
	readOnly := map[string]bool{"lessons_query": true, "knowledge_query": true, "env_query": true, "grep": true, "glob": true, "list_tags": true}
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

// TestNewToolSchemaCompact：2026-12-01 新增三工具 schema 精简约束。单位用
// UTF-8 字节而非 rune：描述已改英文为主+中文触发词（英文 rune 计数不适用），
// 220 字节≈60 中文字/200 英文字符，80 字节≈25 中文字/60 英文字符（枚举值
// 列表是合理特例）。schema 每请求固定成本，超限=全员恒税。commands 数组的
// item 参数同样受约束。
func TestNewToolSchemaCompact(t *testing.T) {
	byName := map[string]map[string]any{}
	for _, d := range allToolDefs() {
		byName[d["name"].(string)] = d
	}
	var checkProps func(tool string, props map[string]any)
	checkProps = func(tool string, props map[string]any) {
		for name, raw := range props {
			p, _ := raw.(map[string]any)
			if p == nil {
				t.Fatalf("%s.%s 参数定义异常: %v", tool, name, raw)
			}
			desc, _ := p["description"].(string)
			if n := len(desc); n > 80 {
				t.Fatalf("%s.%s description %d bytes 超 80: %q", tool, name, n, desc)
			}
			if items, ok := p["items"].(map[string]any); ok {
				if sub, ok := items["properties"].(map[string]any); ok {
					checkProps(tool+"[]", sub)
				}
			}
		}
	}
	for _, name := range []string{"wait", "log", "batch"} {
		d := byName[name]
		if d == nil {
			t.Fatalf("缺工具定义: %s", name)
		}
		// 2026-12-02 扩充版：工具描述含典型请求示例，上限 220→600 bytes；
		// 参数描述仍守 80 bytes（上面的 checkProps）。
		if n := len(d["description"].(string)); n > 600 {
			t.Fatalf("%s description %d bytes 超 600", name, n)
		}
		schema, _ := d["inputSchema"].(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		checkProps(name, props)
	}
}
