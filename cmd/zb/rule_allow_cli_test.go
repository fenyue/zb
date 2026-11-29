// rule_allow_cli_test.go：zb rule allow 三子命令（add 判重/remove 不存在
// 报错/list）+ guardRun 白名单放行留痕（action=allow 新值）与 deny 组不受
// 白名单影响的端到端断言（IO 壳直调，假根隔离）。
package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/guard"
)

func TestRuleAllowCLI(t *testing.T) {
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "data"))
	root := filepath.Dir(data)

	// add：目录/文件两种粒度，原样保存。
	if err := cmdRule([]string{"allow", "add", `E:\.zcode_tool\`, "--data", data}); err != nil {
		t.Fatalf("add 目录条目: %v", err)
	}
	if err := cmdRule([]string{"allow", "add", "D:/logs/app.log", "--data", data}); err != nil {
		t.Fatalf("add 文件条目: %v", err)
	}
	rf, err := guard.LoadRules(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(rf.AllowPaths) != 2 || rf.AllowPaths[0] != `E:\.zcode_tool\` || rf.AllowPaths[1] != "D:/logs/app.log" {
		t.Fatalf("add 后 allow_paths 不符：%v", rf.AllowPaths)
	}

	// 判重：normalize 等价形态（大小写/斜杠变体）→ 报错退出非 0。
	if err := cmdRule([]string{"allow", "add", "e:/.zcode_tool/", "--data", data}); err == nil {
		t.Fatal("normalize 等价条目重复 add 应报错")
	}
	// 文件与目录身份不同：E:\.zcode_tool（文件精确）可与目录条目并存。
	if err := cmdRule([]string{"allow", "add", `E:\.zcode_tool`, "--data", data}); err != nil {
		t.Fatalf("文件身份条目应可与目录条目并存: %v", err)
	}

	// list 冒烟（输出走 stdout，不截获内容只验证零错误）。
	if err := cmdRule([]string{"allow", "list", "--data", data}); err != nil {
		t.Fatalf("list: %v", err)
	}

	// remove：normalize 等价形态定位删除。
	if err := cmdRule([]string{"allow", "remove", "E:/.ZCODE_TOOL/", "--data", data}); err != nil {
		t.Fatalf("remove 目录条目: %v", err)
	}
	rf, err = guard.LoadRules(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(rf.AllowPaths) != 2 || rf.AllowPaths[0] != "D:/logs/app.log" {
		t.Fatalf("remove 后应剩文件与文件身份两条：%v", rf.AllowPaths)
	}
	// remove 不存在 → 报错。
	if err := cmdRule([]string{"allow", "remove", `X:\nope\`, "--data", data}); err == nil {
		t.Fatal("remove 不存在条目应报错")
	}
	// 规则文件未创建时 remove → 报错（零写副作用）。
	data2 := filepath.ToSlash(filepath.Join(t.TempDir(), "data2"))
	if err := cmdRule([]string{"allow", "remove", `E:\x\`, "--data", data2}); err == nil {
		t.Fatal("规则文件未创建时 remove 应报错")
	}
	// 用法错误矩阵。
	for _, bad := range [][]string{{"allow"}, {"allow", "bogus"}, {"allow", "add"}, {"allow", "remove"}} {
		if err := cmdRule(bad); err == nil {
			t.Fatalf("用法错误应报错：%v", bad)
		}
	}
}

// TestGuardRunAllowPathHit 白名单放行端到端：Write/Bash 全量豁免 → exit 0
// 空 stdout + hits 记 action=allow 行；deny 组（taskkill）不被白名单豁免。
func TestGuardRunAllowPathHit(t *testing.T) {
	proj, data := guardTestEnv(t)
	root := filepath.Dir(data)
	if err := guard.SaveRules(root, guard.RulesFile{Version: 1, AllowPaths: []string{"E:/wtool/"}}); err != nil {
		t.Fatal(err)
	}

	// Write 面白名单目录 → 静默放行 + allow 留痕。
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"E:/wtool/zb.exe"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || errBuf.Len() != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("白名单写应 allow JSON（三策免审批），得 code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-write" || rec["action"] != "allow" || rec["project"] != proj {
		t.Fatalf("allow 留痕字段不符：%v", rec)
	}
	if paths, _ := rec["paths"].([]any); len(paths) != 1 || paths[0] != "E:/wtool/zb.exe" {
		t.Fatalf("allow 留痕 paths 不符：%v", rec["paths"])
	}

	// Bash 面 R-del 白名单 → 同样 allow 留痕。
	var out2, err2 bytes.Buffer
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf /e/wtool/old.lock"},"cwd":"`+proj+`"}`),
		&out2, &err2, guard.AnalyzeSession,
	)
	if code != 0 || err2.Len() != 0 || !strings.Contains(out2.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("白名单删除应 allow JSON（三策免审批），得 code=%d out=%q err=%q", code, out2.String(), err2.String())
	}
	rec = hitLine(t, data, 2)
	if rec["rule"] != "R-del" || rec["action"] != "allow" {
		t.Fatalf("R-del allow 留痕不符：%v", rec)
	}

	// deny 组不受白名单影响：白名单段+taskkill 段 → deny。
	var out3, err3 bytes.Buffer
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf /e/wtool/x && taskkill //IM node.exe"},"cwd":"`+proj+`"}`),
		&out3, &err3, guard.AnalyzeSession,
	)
	if code != 2 {
		t.Fatalf("deny 组应 exit 2，得 %d", code)
	}
	rec = hitLine(t, data, 3)
	if rec["rule"] != "R-taskkill" || rec["action"] != "deny" {
		t.Fatalf("deny 留痕不符：%v", rec)
	}
}
