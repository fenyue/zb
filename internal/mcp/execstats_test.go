// execstats_test.go：M4 执行统计与错误归因的回归矩阵（2026-11-29）。
// 覆盖：分类表（每类至少一例，含 go 两例与优先级）、hint 非空性、JSONL
// 落盘契约（单行可解析、字段正确、禁字段缺席）、写失败 fail-open、以及
// handleRunScript 正常/异常各一次的 Hint 与统计行断言。
package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

func TestClassifyOutcomeTable(t *testing.T) {
	cases := []struct {
		name string
		lang string
		out  execOutcome
		want string
	}{
		{"timeout", "python", execOutcome{ExitCode: -1, TimedOut: true}, "timeout"},
		// 优先级：timeout 先于 spawn。
		{"timeout-over-spawn", "python", execOutcome{ExitCode: -1, TimedOut: true, SpawnError: "x"}, "timeout"},
		{"spawn", "python", execOutcome{ExitCode: -1, SpawnError: "启动失败: python 不存在"}, "spawn"},
		// 优先级：spawn 先于 exit_code 非零判定。
		{"spawn-over-code", "python", execOutcome{ExitCode: 1, SpawnError: "写脚本失败"}, "spawn"},
		{"none", "python", execOutcome{ExitCode: 0, OK: true}, "none"},
		{"py-syntax", "python", execOutcome{ExitCode: 1,
			Stderr: "  File \"main.py\", line 1\n    x =\n       ^\nSyntaxError: invalid syntax"}, "syntax"},
		{"py-indent", "python", execOutcome{ExitCode: 1,
			Stderr: "IndentationError: unexpected indent"}, "syntax"},
		{"py-import", "python", execOutcome{ExitCode: 1,
			Stderr: "ModuleNotFoundError: No module named 'no_such_mod_x'"}, "import"},
		{"py-import-plain", "python", execOutcome{ExitCode: 1,
			Stderr: "ImportError: cannot import name 'x' from 'y'"}, "import"},
		{"py-data-key", "python", execOutcome{ExitCode: 1,
			Stderr: "Traceback (most recent call last):\nKeyError: 'x'"}, "data"},
		{"py-data-type", "python", execOutcome{ExitCode: 1,
			Stderr: "TypeError: object is not subscriptable"}, "data"},
		{"py-data-json", "python", execOutcome{ExitCode: 1,
			Stderr: "json.decoder.JSONDecodeError: Expecting value"}, "data"},
		{"py-exit", "python", execOutcome{ExitCode: 3, Stderr: "业务校验失败"}, "exit"},
		// go stderr 三例：编译诊断文本归 import/syntax。
		{"go-import", "go", execOutcome{ExitCode: 1,
			Stderr: "main.go:4:2: cannot find package \"github.com/x/y\""}, "import"},
		{"go-syntax-undefined", "go", execOutcome{ExitCode: 1,
			Stderr: "main.go:5:2: undefined: foo"}, "syntax"},
		{"go-syntax-unused", "go", execOutcome{ExitCode: 2,
			Stderr: "main.go:7:2: declared and not used: v"}, "syntax"},
		{"go-exit", "go", execOutcome{ExitCode: 1, Stderr: "panic: boom"}, "exit"},
		// go 编译失败经 SpawnError 承载：须按诊断文本细分，不得一律 spawn。
		{"go-spawn-import", "go", execOutcome{ExitCode: -1,
			SpawnError: "go build 失败: exit status 1\nmain.go:4:2: cannot find package \"github.com/x/y\""}, "import"},
		{"go-spawn-syntax-undefined", "go", execOutcome{ExitCode: -1,
			SpawnError: "go build 失败: exit status 1\nmain.go:5:2: undefined: foo"}, "syntax"},
		{"go-spawn-syntax-unused", "go", execOutcome{ExitCode: -1,
			SpawnError: "go build 失败: exit status 1\nmain.go:7:2: declared and not used: v"}, "syntax"},
		{"unknown-lang-exit", "ruby", execOutcome{ExitCode: 1, Stderr: "boom"}, "exit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyOutcome(c.lang, c.out); got != c.want {
				t.Fatalf("classifyOutcome(%q, %+v)=%q want %q", c.lang, c.out, got, c.want)
			}
		})
	}
}

func TestHintForNonEmpty(t *testing.T) {
	for _, lang := range []string{"python", "go"} {
		for _, class := range []string{"timeout", "spawn", "syntax", "import", "data", "exit"} {
			h := hintFor(class, lang)
			if strings.TrimSpace(h) == "" {
				t.Errorf("hintFor(%q, %q) 为空，应为可执行建议", class, lang)
			}
		}
	}
	if h := hintFor("none", "python"); h != "" {
		t.Errorf("成功（none）不应有 hint，得 %q", h)
	}
	// 未归类 class 也必须有建议（默认 exit 分支）。
	if h := hintFor("mystery", "python"); strings.TrimSpace(h) == "" {
		t.Error("未知 class 应回落 exit 建议而非空串")
	}
}

// readStatsLines 读取统计文件全部非空行。
func readStatsLines(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ExecStatsFilename))
	if err != nil {
		t.Fatalf("读 exec-stats.jsonl: %v", err)
	}
	var lines []string
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(ln) != "" {
			lines = append(lines, ln)
		}
	}
	return lines
}

func TestRecordExecWritesSingleParseableLine(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	s := New(st, "test")
	rec := execRecord{
		TS: "2026-11-29T10:00:00+08:00", Tool: "run_script", Lang: "python",
		OK: false, ExitCode: 1, TimedOut: false, DurationMS: 42, Class: "data",
	}
	s.recordExec(rec)

	lines := readStatsLines(t, st.DataDir())
	if len(lines) != 1 {
		t.Fatalf("应落 1 行，得 %d 行：%v", len(lines), lines)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("统计行非合法 JSON: %q err=%v", lines[0], err)
	}
	for _, banned := range []string{"code", "stdout", "stderr", "cwd"} {
		if _, ok := got[banned]; ok {
			t.Errorf("统计行不得含字段 %q（防密钥入数据根）: %v", banned, got)
		}
	}
	if got["ts"] != rec.TS || got["tool"] != rec.Tool || got["lang"] != rec.Lang || got["class"] != rec.Class {
		t.Errorf("字段不符: %v", got)
	}
	if got["ok"] != false || got["timed_out"] != false {
		t.Errorf("ok/timed_out 应为 false: %v", got)
	}
	if got["exit_code"] != float64(1) || got["duration_ms"] != float64(42) {
		t.Errorf("exit_code/duration_ms 不符: %v", got)
	}

	// 追加第二条：单行契约不互相覆盖。
	s.recordExec(execRecord{TS: "2026-11-29T11:00:00+08:00", Tool: "run_script",
		Lang: "go", OK: true, ExitCode: 0, DurationMS: 7, Class: "none"})
	if lines := readStatsLines(t, st.DataDir()); len(lines) != 2 {
		t.Fatalf("追加后应 2 行，得 %d：%v", len(lines), lines)
	}
}

// TestRecordExecFailOpen：统计路径不可写（同名目录占位，跨平台不依赖权限位）
// 与 nil store 时均不 panic、不影响其他行为。
func TestRecordExecFailOpen(t *testing.T) {
	dir := t.TempDir()
	// 把统计文件名本身建成目录：os.OpenFile 必失败，等价「路径不可写」。
	if err := os.Mkdir(filepath.Join(dir, ExecStatsFilename), 0o755); err != nil {
		t.Fatalf("占位目录: %v", err)
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	New(st, "test").recordExec(execRecord{TS: time.Now().Format(time.RFC3339),
		Tool: "run_script", Lang: "python", Class: "none"})
	New(nil, "test").recordExec(execRecord{Class: "none"})
}

// TestHandleRunScriptHintAndStats：正常/异常各一次，断言响应 Hint 与统计行
// （handleRunScript 签名对外不变，exec_test.go 的既有直调继续成立）。
func TestHandleRunScriptHintAndStats(t *testing.T) {
	pythonOK(t)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	s := New(st, "test")

	good := s.handleRunScript(runScriptArgs{Lang: "python", Code: "print(1)"})
	if !good.OK || good.Hint != "" {
		t.Fatalf("成功执行应 ok=true 且无 hint: %+v", good)
	}
	if body := outcomeJSON(good); strings.Contains(body, `"hint"`) {
		t.Errorf("成功响应不应出现 hint 字段（omitempty）: %s", body)
	}

	bad := s.handleRunScript(runScriptArgs{Lang: "python", Code: "raise KeyError(\"x\")"})
	if bad.OK || bad.ExitCode == 0 {
		t.Fatalf("KeyError 应非零退出: %+v", bad)
	}
	if strings.TrimSpace(bad.Hint) == "" {
		t.Fatalf("失败响应 hint 不得为空: %+v", bad)
	}
	if body := outcomeJSON(bad); !strings.Contains(body, `"hint":"`) {
		t.Errorf("失败响应 JSON 应含 hint: %s", body)
	}

	lines := readStatsLines(t, st.DataDir())
	if len(lines) != 2 {
		t.Fatalf("两次执行应落 2 行，得 %d：%v", len(lines), lines)
	}
	var first, second execRecord
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("第一行解析失败: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("第二行解析失败: %v", err)
	}
	if first.Class != "none" || !first.OK {
		t.Errorf("成功执行应记 class=none/ok=true: %+v", first)
	}
	if second.Class != "data" || second.OK || second.ExitCode != 1 {
		t.Errorf("KeyError 应记 class=data/ok=false/exit_code=1: %+v", second)
	}
	if second.Tool != "run_script" || second.Lang != "python" || second.TS == "" {
		t.Errorf("统计字段不全: %+v", second)
	}
}
