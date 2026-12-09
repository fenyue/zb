package guard

import "testing"

// TestZbExpPayloadBashChannel P1-2：Bash 直调形态 `zb exp run --cmd "..."` 的
// 载荷同样进内联载荷判定（此前 --cmd 当普通 argv 值，写/删面完全不可见）。
func TestZbExpPayloadBashChannel(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		{"项目外删除拒绝", `zb exp run --cmd "rm -rf /e/outside-target"`, DecisionDeny, "R-inline-write"},
		{"项目外写入拒绝", `zb exp run --cmd "echo x > F:\outside\a.txt"`, DecisionDeny, "R-inline-write"},
		{"正常 go test 放行", `zb exp run --cmd "go test ./..."`, DecisionAllow, ""},
		{"项目内相对写放行", `zb exp run --cmd "echo x > tmp/out.log"`, DecisionAllow, ""},
		{"export --out 项目外 ask", `zb exp export --out F:\outside\exp.html`, DecisionAsk, "R-write"},
		{"export --out 项目内放行", `zb exp export --out tmp\exp.html`, DecisionAllow, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q) decision=%v want %v（rule=%s reason=%q）",
					tc.command, v.Decision, tc.want, v.Rule, v.Reason)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
		})
	}
}

// TestInlinePayloadMatrix 语言内联载荷面（2026-11-23 三版）：矩阵里
// python -c / node -e / perl -i 三条漏放收口；读型脚本与项目内写零误报。
func TestInlinePayloadMatrix(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		command  string
		want     Decision
		wantRule string
	}{
		{"python -c 写项目外", `python -c "open('F:/outside/a.txt','w').write('x')"`, DecisionDeny, "R-inline-write"},
		{"python -c 正斜杠写项目外", `python3 -c "open('F:/outside/a.txt','w').write('x')"`, DecisionDeny, "R-inline-write"},
		{"python -c rmtree 项目外", `python -c "import shutil; shutil.rmtree('F:/outside/d')"`, DecisionDeny, "R-inline-write"},
		{"python -c 读项目外放行", `python -c "print(open('F:/outside/a.txt').read())"`, DecisionAllow, ""},
		{"python -c 反斜杠载荷照 deny（R-pyc 既有语义）", `python -c "open('F:\\outside\\a.txt','w').write('x')"`, DecisionDeny, "R-pyc"},
		{"python -c 项目内写放行", `python -c "open('tmp/a.txt','w').write('x')"`, DecisionAllow, ""},
		{"node -e 写项目外", `node -e "require('fs').writeFileSync('F:/outside/a.txt','x')"`, DecisionDeny, "R-inline-write"},
		{"perl -pi 就地改项目外", `perl -pi -e 's/a/b/g' F:\outside\a.txt`, DecisionDeny, "R-inline-write"},
		{"perl -i.bak 就地改项目外", `perl -i.bak -pe 's/a/b/' F:\outside\a.txt`, DecisionDeny, "R-inline-write"},
		{"perl -pi 项目内放行", `perl -pi -e 's/a/b/g' .\a.txt`, DecisionAllow, ""},
		{"php -r 写项目外", `php -r "file_put_contents('F:\\outside\\a.txt','x');"`, DecisionDeny, "R-inline-write"},
		{"ruby -e 写项目外", `ruby -e "File.write('F:\\outside\\a.txt','x')"`, DecisionDeny, "R-inline-write"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Analyze("Bash", tc.command, "", cwd, root, temps, protects, RulesFile{})
			if v.Decision != tc.want {
				t.Fatalf("Analyze(%q) decision=%v want %v（rule=%s）", tc.command, v.Decision, tc.want, v.Rule)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("Analyze(%q) rule=%q want %q", tc.command, v.Rule, tc.wantRule)
			}
		})
	}
}

// TestAnalyzeMCPWaitBatchChannel wait/batch 命令通道（2026-12-09）：两个工具
// 的 cmd/argv/exe/args 此前不在写型键集合内、完全绕过围栏。判定须与
// run_exec 同源（含 cmd /c、powershell -Command 内层识别），同时合法命令
// 与 wait 的非命令字段零误判。
func TestAnalyzeMCPWaitBatchChannel(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		tool     string
		input    map[string]any
		want     Decision
		wantRule string
	}{
		{"wait cmd 变量头删除拒绝", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `rm -rf $MYDATA/x`,
		}, DecisionDeny, "R-del"},
		{"wait cmd 内联载荷写项目外拒绝", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `python -c "open('F:/outside/a.txt','w').write('x')"`,
		}, DecisionDeny, "R-inline-write"},
		{"wait cmd cmd /c 内层删除识别", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `cmd /c del F:\outside\a.txt`,
		}, DecisionAsk, "R-del"},
		{"wait cmd powershell 内层删除识别", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `powershell -Command Remove-Item -Recurse -Force F:\outside\d`,
		}, DecisionAsk, "R-del"},
		{"wait argv 项目外写 ask", "mcp__zb__wait", map[string]any{
			"type": "cmd", "argv": []any{"cp", "README.md", `F:\outside\a.txt`},
		}, DecisionAsk, "R-write"},
		{"wait argv 项目外删除 ask", "mcp__zb__wait", map[string]any{
			"type": "cmd", "argv": []any{"rm", "-rf", `F:\outside\d`},
		}, DecisionAsk, "R-del"},
		{"wait cmd 合法 echo 放行", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": "echo ready",
		}, DecisionAllow, ""},
		{"wait cmd 合法 exit 0 放行", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": "exit 0",
		}, DecisionAllow, ""},
		{"wait cmd 项目内相对写放行", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `echo x > tmp/out.log`,
		}, DecisionAllow, ""},
		{"wait cmd 平台壳串项目内 .cmd 放行（对拍 run_exec）", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `cmd /c scripts\deploy-e.cmd`,
		}, DecisionAllow, ""},
		{"wait cmd 大写 CMD 键绕过拒绝", "mcp__zb__wait", map[string]any{
			"TYPE": "cmd", "CMD": `cmd /c del F:\outside\a.txt`,
		}, DecisionAsk, "R-del"},
		{"wait argv 优先于 cmd（argv 违规拒绝）", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": "echo ok", "argv": []any{"rm", "-rf", `F:\outside\d`},
		}, DecisionAsk, "R-del"},
		{"wait argv 合法命令放行", "mcp__zb__wait", map[string]any{
			"type": "cmd", "argv": []any{"echo", "ready"},
		}, DecisionAllow, ""},
		{"wait cmd 字段相对写按 cwd 折算项目内放行", "mcp__zb__wait", map[string]any{
			"type": "cmd", "cmd": `echo x > ..\outside.txt`, "cwd": `F:\proj\sub`,
		}, DecisionAllow, ""},
		{"wait 非 cmd 类型的 path 不误判", "mcp__zb__wait", map[string]any{
			"type": "file-exists", "path": `F:\outside\x.txt`,
		}, DecisionAllow, ""},
		{"batch 内嵌违规命令拒绝", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": "git", "args": []any{"status"}},
				map[string]any{"exe": "rm", "args": []any{"-rf", "$MYDATA/x"}},
			},
		}, DecisionDeny, "R-del"},
		{"batch exe 前导空格 trim 后识别（绕过修复）", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": " cmd", "args": []any{"/c", "del", `F:\outside\a.txt`}},
			},
		}, DecisionAsk, "R-del"},
		{"batch 大写 COMMANDS/EXE/ARGS 键识别", "mcp__zb__batch", map[string]any{
			"COMMANDS": []any{
				map[string]any{"EXE": " cmd", "ARGS": []any{"/c", "del", `F:\outside\a.txt`}},
			},
		}, DecisionAsk, "R-del"},
		{"run_exec 大写 EXE/ARGS 键识别", "mcp__zb__run_exec", map[string]any{
			"EXE": "cmd", "ARGS": []any{"/c", "del", `F:\outside\a.txt`},
		}, DecisionAsk, "R-del"},
		{"run_script 大写 CODE 键识别", "mcp__zb__run_script", map[string]any{
			"LANG": "python", "CODE": `open(r'F:\outside\a.txt','w').write('x')`,
		}, DecisionDeny, "R-inline-write"},
		{"net_fetch 大写 SAVE_TO 键识别", "mcp__zb__net_fetch", map[string]any{
			"URL": "https://x/a.bin", "SAVE_TO": `F:\outside\a.bin`,
		}, DecisionAsk, "R-write"},
		{"batch 首个违规优先", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": "rm", "args": []any{"-rf", `F:\outside\d`}},
				map[string]any{"exe": "cp", "args": []any{"README.md", `F:\outside\a.txt`}},
			},
		}, DecisionAsk, "R-del"},
		{"batch argv 项目外写 ask", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": "cp", "args": []any{"README.md", `F:\outside\a.txt`}},
			},
		}, DecisionAsk, "R-write"},
		{"batch 合法命令放行", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": "go", "args": []any{"version"}},
				map[string]any{"exe": "git", "args": []any{"status"}},
			},
		}, DecisionAllow, ""},
		{"batch 条 cwd 折算项目内放行", "mcp__zb__batch", map[string]any{
			"commands": []any{
				map[string]any{"exe": "cp", "args": []any{"a.txt", `..\outside.txt`}, "cwd": `F:\proj\sub`},
			},
		}, DecisionAllow, ""},
		{"batch commands 格式异常不 panic 放行", "mcp__zb__batch", map[string]any{
			"commands": []any{"not-a-map", 42},
		}, DecisionAllow, ""},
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

// TestAnalyzeMCPChannel MCP 执行通道（2026-11-23 三版）：run_exec/run_script/
// net_fetch/通用 output 键四路收口；项目内与纯读工具零误报。
func TestAnalyzeMCPChannel(t *testing.T) {
	root, cwd, temps, protects := guardEnv(t)
	cases := []struct {
		name     string
		tool     string
		input    map[string]any
		want     Decision
		wantRule string
	}{
		{"run_exec powershell Remove-Item 项目外", "mcp__zb__run_exec", map[string]any{
			"exe": "powershell", "args": []any{"-Command", "Remove-Item -Recurse -Force F:\\outside\\d"}, "cwd": cwd,
		}, DecisionAsk, "R-del"},
		{"run_exec cmd rd 项目外", "mcp__zb__run_exec", map[string]any{
			"exe": "cmd", "args": []any{"/c", "rd /s /q F:\\outside\\d"}, "cwd": cwd,
		}, DecisionAsk, "R-del"},
		{"run_exec cmd del 项目外", "mcp__zb__run_exec", map[string]any{
			"exe": "cmd", "args": []any{"/c", "del F:\\outside\\a.txt"}, "cwd": cwd,
		}, DecisionAsk, "R-del"},
		{"run_exec powershell Set-Content 项目外", "mcp__zb__run_exec", map[string]any{
			"exe": "powershell", "args": []any{"-Command", "Set-Content -Path F:\\outside\\a.txt -Value x"}, "cwd": cwd,
		}, DecisionAsk, "R-write"},
		{"run_exec 项目内命令放行", "mcp__zb__run_exec", map[string]any{
			"exe": "git", "args": []any{"status"}, "cwd": cwd,
		}, DecisionAllow, ""},
		{"run_exec cmd 项目内脚本反斜杠路径不误拦", "mcp__zb__run_exec", map[string]any{
			"exe": "cmd", "args": []any{"/c", `scripts\deploy-e.cmd`}, "cwd": cwd,
		}, DecisionAllow, ""},
		{"run_exec cp 到项目外", "mcp__zb__run_exec", map[string]any{
			"exe": "cp", "args": []any{"README.md", "F:\\outside\\a.txt"}, "cwd": cwd,
		}, DecisionAsk, "R-write"},
		// zb exp 载荷面（2026-11-28 P1-2）：--cmd 的 shell 载荷按内联载荷判定。
		{"run_exec zb exp run --cmd 项目外删除", "mcp__zb__run_exec", map[string]any{
			"exe": "zb", "args": []any{"exp", "run", "--cmd", "rm -rf /e/outside-target"}, "cwd": cwd,
		}, DecisionDeny, "R-inline-write"},
		{"run_exec zb.exe exp run --cmd= 项目外删除", "mcp__zb__run_exec", map[string]any{
			"exe": "zb.exe", "args": []any{"exp", "run", "--cmd=rm -rf /e/outside-target"}, "cwd": cwd,
		}, DecisionDeny, "R-inline-write"},
		{"run_exec zb exp run --cmd 项目内 go test 放行", "mcp__zb__run_exec", map[string]any{
			"exe": "zb", "args": []any{"exp", "run", "--cmd", "go test ./..."}, "cwd": cwd,
		}, DecisionAllow, ""},
		{"run_exec zb exp export --out 项目外", "mcp__zb__run_exec", map[string]any{
			"exe": "zb", "args": []any{"exp", "export", "--out", "F:\\outside\\exp.html"}, "cwd": cwd,
		}, DecisionAsk, "R-write"},
		{"run_script python 写项目外", "mcp__zb__run_script", map[string]any{
			"lang": "python", "code": "open(r'F:\\outside\\a.txt','w').write('x')",
		}, DecisionDeny, "R-inline-write"},
		{"run_script python rmtree 项目外", "mcp__zb__run_script", map[string]any{
			"lang": "python", "code": "import shutil; shutil.rmtree(r'F:\\outside\\d')",
		}, DecisionDeny, "R-inline-write"},
		{"run_script 纯计算放行", "mcp__zb__run_script", map[string]any{
			"lang": "python", "code": "print(6*7)",
		}, DecisionAllow, ""},
		{"net_fetch save_to 项目外", "mcp__zb__net_fetch", map[string]any{
			"url": "https://x/a.bin", "save_to": "F:\\outside\\a.bin",
		}, DecisionAsk, "R-write"},
		{"net_fetch 无 save_to 放行", "mcp__zb__net_fetch", map[string]any{
			"url": "https://x/a",
		}, DecisionAllow, ""},
		{"通用 output_path 项目外", "mcp__plugin_video-agent-kit_video-edit__video_basic_operation", map[string]any{
			"operation": "trim", "input_path": cwd + `\a.mp4`, "output_path": "F:\\outside\\a.mp4",
		}, DecisionAsk, "R-write"},
		{"通用 output_path 项目内放行", "mcp__plugin_video-agent-kit_video-edit__video_basic_operation", map[string]any{
			"operation": "trim", "input_path": cwd + `\a.mp4`, "output_path": cwd + `\tmp\out.mp4`,
		}, DecisionAllow, ""},
		{"通用 枚举值 output 不误判", "mcp__plugin_x__tool", map[string]any{
			"output": "json",
		}, DecisionAllow, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := AnalyzeMCP(tc.tool, tc.input, cwd, root, "", temps, protects, RulesFile{}, false)
			if v.Decision != tc.want {
				t.Fatalf("AnalyzeMCP(%q,%v) decision=%v want %v（rule=%s）", tc.tool, tc.input, v.Decision, tc.want, v.Rule)
			}
			if tc.wantRule != "" && v.Rule != tc.wantRule {
				t.Fatalf("AnalyzeMCP(%q) rule=%q want %q", tc.tool, v.Rule, tc.wantRule)
			}
		})
	}
}
