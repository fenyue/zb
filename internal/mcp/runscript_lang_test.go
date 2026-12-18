// runscript_lang_test.go：run_script lang 入参可选化（M3）回归——schema
// required 只剩 code；执行侧 lang 缺失/空串缺省 python（统计行 lang 同步
// 归一）；lang 有值零变化（go 照走 go）。零真实环境（store/stats 落假根）。
package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"zb/internal/store"
)

func TestRunScriptLangDefault(t *testing.T) {
	// ① schema 契约：run_script required 应恰为 ["code"]（lang 可选）。
	// allToolDefs 返回未过 JSON 的原始字面量，required 是 []string。
	for _, td := range allToolDefs() {
		if td["name"] != "run_script" {
			continue
		}
		schema := td["inputSchema"].(map[string]any)
		reqd, ok := schema["required"].([]string)
		if !ok || len(reqd) != 1 || reqd[0] != "code" {
			t.Errorf("run_script required 应为 [code]，得 %v", schema["required"])
		}
	}

	// ② 归一函数：JSON 缺 lang 键→零值空串→缺省 python；有值原样返回。
	var absent runScriptArgs
	if err := json.Unmarshal([]byte(`{"code":"x"}`), &absent); err != nil {
		t.Fatalf("入参解析: %v", err)
	}
	if got := normScriptLang(absent.Lang); got != "python" {
		t.Errorf("lang 缺失应缺省 python，得 %q", got)
	}
	if got := normScriptLang(""); got != "python" {
		t.Errorf("lang 空串应缺省 python，得 %q", got)
	}
	if got := normScriptLang("go"); got != "go" {
		t.Errorf("lang 有值应原样保留，得 %q", got)
	}

	// ③ 执行侧：lang 缺失 → 按 python 执行（print 语法 go 跑不了，输出即证）。
	pythonOK(t)
	stdir := t.TempDir()
	st, err := store.Open(stdir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	s := New(st, "test")
	out := s.handleRunScript(runScriptArgs{Code: "print('py-default-ok')"})
	if !out.OK || strings.TrimSpace(out.Stdout) != "py-default-ok" {
		t.Fatalf("lang 缺省应按 python 执行: %+v", out)
	}
	// 统计行 lang 应为归一后的生效语言（归一在 recordExec 之前）。
	var rec map[string]any
	if err := json.Unmarshal([]byte(readStatsLines(t, stdir)[0]), &rec); err != nil {
		t.Fatalf("统计行解析: %v", err)
	}
	if rec["lang"] != "python" {
		t.Errorf("统计行 lang 应缺省 python: %v", rec)
	}

	// ④ lang="go" → 仍走 go（python 语法跑不了 go 源码，输出即证）。
	goOK(t)
	gout := s.handleRunScript(runScriptArgs{Lang: "go",
		Code: "package main\n" +
			"import \"fmt\"\n" +
			"func main() { fmt.Println(\"go-still-ok\") }"})
	if !gout.OK || strings.TrimSpace(gout.Stdout) != "go-still-ok" {
		t.Fatalf("lang=go 应仍走 go: %+v", gout)
	}
}
