package guard

import "testing"

// MCP 围栏写型键按工具读写语义补齐（2027-01-01，REQ-035）：歧义键
// （path/target_dir/write_to/save_location/to_path/dir…）仅在非只读工具上
// 纳入 R-write 判定；已知只读工具与读动词工具跳过避免误伤；写动词优先于
// 读动词；严格键（mcpWriteKeys 原集合）对所有工具照常扫描。
func TestMCPToolSemanticsWriteKeys(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	const outside = `F:\outside\x.txt`
	cases := []struct {
		name     string
		tool     string
		input    map[string]any
		want     Decision
		wantRule string
	}{
		// —— 未知/非只读工具：歧义键按写面判（项目外 → Ask R-write） ——
		{"未知工具 path 项目外", "mcp__plugin_x__tool", map[string]any{"path": outside}, DecisionAsk, "R-write"},
		{"未知工具 target_dir 项目外", "mcp__plugin_x__tool", map[string]any{"target_dir": `F:\outside\d`}, DecisionAsk, "R-write"},
		{"未知工具 write_to 项目外", "mcp__plugin_x__tool", map[string]any{"write_to": outside}, DecisionAsk, "R-write"},
		{"未知工具 save_location 项目外", "mcp__plugin_x__tool", map[string]any{"save_location": outside}, DecisionAsk, "R-write"},
		{"未知工具 to_path 项目外", "mcp__plugin_x__tool", map[string]any{"to_path": outside}, DecisionAsk, "R-write"},
		{"未知工具 dir 项目外", "mcp__plugin_x__tool", map[string]any{"dir": `F:\outside\d`}, DecisionAsk, "R-write"},
		{"未知工具 directory 项目外", "mcp__plugin_x__tool", map[string]any{"directory": `F:\outside\d`}, DecisionAsk, "R-write"},
		{"未知工具 output_file_path 项目外", "mcp__plugin_x__tool", map[string]any{"output_file_path": outside}, DecisionAsk, "R-write"},
		{"未知工具 path 项目内放行", "mcp__plugin_x__tool", map[string]any{"path": cwd + `\a.txt`}, DecisionAllow, ""},
		{"未知工具 to 键项目外", "mcp__x__mystery", map[string]any{"to": outside}, DecisionAsk, "R-write"},
		{"move_file from/to 项目外", "mcp__fs__move_file", map[string]any{"from": cwd + `\a.txt`, "to": outside}, DecisionAsk, "R-write"},
		{"write_file new_path 项目外", "mcp__fs__write_file", map[string]any{"new_path": outside}, DecisionAsk, "R-write"},
		{"write_file destination_dir 项目外", "mcp__fs__write_file", map[string]any{"destination_dir": `F:\outside\d`}, DecisionAsk, "R-write"},

		// —— 写动词工具：歧义键按写面判 ——
		{"write_file path 项目外", "mcp__fs__write_file", map[string]any{"path": outside}, DecisionAsk, "R-write"},
		{"create_file path 项目外", "mcp__files__create_file", map[string]any{"path": outside}, DecisionAsk, "R-write"},
		{"edit_file target_dir 项目外", "mcp__files__edit_file", map[string]any{"target_dir": `F:\outside\d`}, DecisionAsk, "R-write"},
		{"camelCase WriteFile path 项目外", "mcp__fs__WriteFile", map[string]any{"path": outside}, DecisionAsk, "R-write"},
		{"读+写混合动词按写面", "mcp__x__get_and_write", map[string]any{"path": outside}, DecisionAsk, "R-write"},

		// —— 已知只读工具（zb 白名单）：歧义键跳过 ——
		{"zb grep path 项目外", "mcp__zb__grep", map[string]any{"path": outside}, DecisionAllow, ""},
		{"zb glob path 项目外", "mcp__zb__glob", map[string]any{"path": outside}, DecisionAllow, ""},
		{"zb log path 项目外", "mcp__zb__log", map[string]any{"path": outside}, DecisionAllow, ""},
		{"zb wait file-exists path 项目外", "mcp__zb__wait", map[string]any{"type": "file-exists", "path": outside}, DecisionAllow, ""},

		// —— 读动词工具：歧义键跳过 ——
		{"read_file path 项目外", "mcp__files__read_file", map[string]any{"path": outside}, DecisionAllow, ""},
		{"get_file path 项目外", "mcp__x__get_file", map[string]any{"path": outside}, DecisionAllow, ""},
		{"list_directory path 项目外", "mcp__x__list_directory", map[string]any{"path": outside}, DecisionAllow, ""},

		// —— 严格键（mcpWriteKeys 原集合）对读类工具照常扫描 ——
		{"读类工具 output_path 项目外仍 Ask", "mcp__files__read_file", map[string]any{"output_path": outside}, DecisionAsk, "R-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := AnalyzeMCP(tc.tool, tc.input, cwd, root, "", temps, protects, RulesFile{}, false)
			if v.Decision != tc.want {
				t.Fatalf("AnalyzeMCP(%q,%v) decision=%v want %v（rule=%s reason=%q）",
					tc.tool, tc.input, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("AnalyzeMCP(%q) rule=%q want %q", tc.tool, v.Rule, tc.wantRule)
			}
		})
	}
}

// MCP 通用面 R-secret 密钥内容防护（2027-01-01，REQ-035）：非只读工具内容型
// 键（content/new_string/code… 递归）含真密钥 → Deny R-secret；secret/ 目录
// 豁免；无路径不豁免；只读工具/run_script/builtinDisabled 不因 R-secret 拒。
func TestMCPSecretFace(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	// 密钥样本运行时拼接（不落字面量）；含数字以通过 FindSecretHits 占位符甄别。
	sk := "sk-" + "abc123def456ghi789jkl012"
	ghp := "ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5"
	rfOff := RulesFile{BuiltinOverrides: map[string]BuiltinOverride{"R-secret": {Enabled: false}}}
	cases := []struct {
		name     string
		tool     string
		input    map[string]any
		rf       RulesFile
		want     Decision
		wantRule string
	}{
		{"write_file 项目内 content 密钥", "mcp__fs__write_file", map[string]any{
			"path": cwd + `\a.go`, "content": sk,
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"write_file ghp 密钥", "mcp__fs__write_file", map[string]any{
			"path": cwd + `\b.go`, "content": ghp,
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"write_file secret/ 目录豁免", "mcp__fs__write_file", map[string]any{
			"path": root + "/secret/k.go", "content": sk,
		}, RulesFile{}, DecisionAllow, ""},
		{"未知工具无 path content 密钥不豁免", "mcp__plugin_x__tool", map[string]any{
			"content": sk,
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"嵌套 edits[].new_string 密钥", "mcp__files__edit_file", map[string]any{
			"path":  cwd + `\c.go`,
			"edits": []any{map[string]any{"new_string": "key := \"" + sk + "\""}},
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"读类工具 content 密钥不因 R-secret 拒", "mcp__files__read_file", map[string]any{
			"path": `F:\outside\x.go`, "content": sk,
		}, RulesFile{}, DecisionAllow, ""},
		{"run_script code 含密钥不走 R-secret", "mcp__zb__run_script", map[string]any{
			"lang": "python", "code": `key = "` + sk + `"`,
		}, RulesFile{}, DecisionAllow, ""},
		{"write_file value 键密钥", "mcp__fs__write_file", map[string]any{
			"path": cwd + `\e.go`, "value": sk,
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"write_file new_value 键密钥", "mcp__fs__write_file", map[string]any{
			"path": cwd + `\f.go`, "new_value": sk,
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"未知工具 secret 键无路径密钥", "mcp__x__store", map[string]any{
			"secret": sk,
		}, RulesFile{}, DecisionDeny, "R-secret"},
		{"builtinDisabled R-secret 关闭后不拦", "mcp__fs__write_file", map[string]any{
			"path": cwd + `\d.go`, "content": sk,
		}, rfOff, DecisionAllow, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := AnalyzeMCP(tc.tool, tc.input, cwd, root, "", temps, protects, tc.rf, false)
			if v.Decision != tc.want {
				t.Fatalf("AnalyzeMCP(%q,%v) decision=%v want %v（rule=%s reason=%q）",
					tc.tool, tc.input, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("AnalyzeMCP(%q) rule=%q want %q", tc.tool, v.Rule, tc.wantRule)
			}
			if tc.wantRule != "R-secret" && v.Rule == "R-secret" {
				t.Fatalf("AnalyzeMCP(%q) 不应返回 R-secret（decision=%v reason=%q）", tc.tool, v.Decision, v.Reason)
			}
		})
	}
}
