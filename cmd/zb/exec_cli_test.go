// exec_cli_test.go：M5 `zb exec stats` 端到端测试（2026-11-29）。
// 覆盖：全量聚合计数、--since 窗口过滤、坏行跳过计数、文件缺失 exit 0、
// 非法 --since exit 2。数据全在 t.TempDir，不碰真实数据根。
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"zb/internal/mcp"
)

// runExecCLI 调用 cmdExec 并捕获 stdout/stderr（样板同 template/progress CLI 测试）。
func runExecCLI(t *testing.T, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			rc = cmdExec(args)
		})
	})
	return rc, stdout, stderr
}

// writeExecStats 生成测试用 exec-stats.jsonl：recs 走真实 JSON 序列化（契约
// 对齐 mcp.ExecRecord），extra 为原样坏行。
func writeExecStats(t *testing.T, dir string, recs []mcp.ExecRecord, extra ...string) {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		bs, err := json.Marshal(r)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		b.Write(bs)
		b.WriteByte('\n')
	}
	for _, e := range extra {
		b.WriteString(e)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, mcp.ExecStatsFilename), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("写测试统计: %v", err)
	}
}

// countLine 在一行「key 空白 count」形态里取计数（tabwriter 无关，空格折叠）。
func countLine(out, key string) (int, bool) {
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Fields(ln)
		if len(f) == 2 && f[0] == key {
			n, err := strconv.Atoi(f[1])
			if err != nil {
				return 0, false
			}
			return n, true
		}
	}
	return 0, false
}

// fixtureRecs 6 条记录跨 3 个 class 与 2 种 lang（时间跨度覆盖 7d 窗口两侧）。
func fixtureRecs(now time.Time) []mcp.ExecRecord {
	rec := func(age time.Duration, lang, class string, ok bool) mcp.ExecRecord {
		return mcp.ExecRecord{TS: now.Add(-age).Format(time.RFC3339), Tool: "run_script",
			Lang: lang, OK: ok, Class: class}
	}
	return []mcp.ExecRecord{
		rec(1*time.Hour, "python", "data", false),
		rec(2*time.Hour, "python", "data", false),
		rec(3*time.Hour, "python", "import", false),
		rec(4*time.Hour, "python", "none", true),
		rec(10*24*time.Hour, "go", "none", true),
		rec(11*24*time.Hour, "python", "exit", false),
	}
}

func TestExecStatsCLIAggregateAll(t *testing.T) {
	dir := t.TempDir()
	writeExecStats(t, dir, fixtureRecs(time.Now()), `{"ts":"broken`)

	rc, out, errOut := runExecCLI(t, "stats", "--data", dir)
	if rc != 0 {
		t.Fatalf("rc=%d stderr=%q", rc, errOut)
	}
	for _, want := range []string{"总数: 6", "坏行跳过: 1", "按 class", "按 lang", "失败率: 66.7%"} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺 %q：\n%s", want, out)
		}
	}
	for key, want := range map[string]int{"data": 2, "import": 1, "none": 2, "exit": 1} {
		got, ok := countLine(out, key)
		if !ok || got != want {
			t.Errorf("class %q 计数=%d(存在=%v) want %d\n%s", key, got, ok, want, out)
		}
	}
	if got, ok := countLine(out, "python"); !ok || got != 5 {
		t.Errorf("lang python 计数=%d(存在=%v) want 5\n%s", got, ok, out)
	}
	if got, ok := countLine(out, "go"); !ok || got != 1 {
		t.Errorf("lang go 计数=%d(存在=%v) want 1\n%s", got, ok, out)
	}
}

func TestExecStatsCLISinceWindow(t *testing.T) {
	dir := t.TempDir()
	writeExecStats(t, dir, fixtureRecs(time.Now()), `{"ts":"broken`)

	rc, out, errOut := runExecCLI(t, "stats", "--since", "7d", "--data", dir)
	if rc != 0 {
		t.Fatalf("rc=%d stderr=%q", rc, errOut)
	}
	if !strings.Contains(out, "总数: 4") {
		t.Fatalf("7d 窗口应只含 4 条：\n%s", out)
	}
	for key, want := range map[string]int{"data": 2, "import": 1, "none": 1} {
		if got, ok := countLine(out, key); !ok || got != want {
			t.Errorf("7d 窗口 class %q=%d(存在=%v) want %d\n%s", key, got, ok, want, out)
		}
	}
	if _, ok := countLine(out, "exit"); ok {
		t.Errorf("11 天前的 exit 记录不应进 7d 窗口：\n%s", out)
	}
	// 过滤不改变坏行计数（坏行与窗口无关，始终显式报告）。
	if !strings.Contains(out, "坏行跳过: 1") {
		t.Errorf("坏行计数丢失：\n%s", out)
	}
}

func TestExecStatsCLIEmptyAndInvalid(t *testing.T) {
	// 文件缺失：exit 0 + 暂无执行统计。
	rc, out, errOut := runExecCLI(t, "stats", "--data", t.TempDir())
	if rc != 0 || !strings.Contains(out, "暂无执行统计") {
		t.Fatalf("缺文件应 exit 0 且提示暂无统计：rc=%d out=%q stderr=%q", rc, out, errOut)
	}

	// 空文件：同样归入暂无统计（total=0）。
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, mcp.ExecStatsFilename), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, _ = runExecCLI(t, "stats", "--data", dir)
	if rc != 0 || !strings.Contains(out, "暂无执行统计") {
		t.Fatalf("空文件应 exit 0 且提示暂无统计：rc=%d out=%q", rc, out)
	}

	// 非法 --since：exit 2。
	rc, _, errOut = runExecCLI(t, "stats", "--since", "7x", "--data", dir)
	if rc != 2 || !strings.Contains(errOut, "--since") {
		t.Fatalf("非法 --since 应 exit 2 且提示：rc=%d stderr=%q", rc, errOut)
	}

	// 未知子命令：exit 2。
	if rc, _, _ := runExecCLI(t, "nope"); rc != 2 {
		t.Fatalf("未知子命令应 exit 2，得 %d", rc)
	}
}
