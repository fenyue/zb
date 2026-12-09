package main

import (
	"strings"
	"testing"
)

// TestMCPHitCmdWaitBatch MCP 留痕命令面（2026-12-09 双评审 P2）：wait 的
// cmd/argv 与 batch 的 commands[].exe 此前不进 hits（被拒调用只剩工具名），
// 现在按执行侧大小写不敏感键名取值、exe 去空白、长命令截断。
func TestMCPHitCmdWaitBatch(t *testing.T) {
	cases := []struct {
		name  string
		tool  string
		input map[string]any
		want  string
	}{
		{"wait cmd", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": "rm -rf /e/x",
		}, "wait cmd=rm -rf /e/x"},
		{"wait argv", "mcp__zb__wait", map[string]any{
			"type": "cmd", "argv": []any{"rm", "-rf", "/e/x"},
		}, "wait argv=rm -rf /e/x"},
		{"wait 大写 CMD 键", "mcp__zb__wait", map[string]any{
			"CMD": "del /e/x",
		}, "wait cmd=del /e/x"},
		{"batch commands 逐条 exe", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": " git"},
				map[string]any{"EXE": "rm"},
			},
		}, "batch commands=git,rm"},
		{"batch 无 commands 回退通用键", "mcp__zb__batch", map[string]any{
			"exe": "go",
		}, "batch exe=go"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mcpHitCmd(c.tool, c.input); got != c.want {
				t.Fatalf("mcpHitCmd=%q want %q", got, c.want)
			}
		})
	}
	// 长命令截断：200 rune + "..."。
	got := mcpHitCmd("mcp__zb__wait", map[string]any{"cmd": strings.Repeat("a", 300)})
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("长命令应带截断标记: %q", got)
	}
	if n := len([]rune(got)); n > len([]rune("wait cmd="))+203 {
		t.Fatalf("长命令应截断到 200 rune，实得 %d", n)
	}
}
