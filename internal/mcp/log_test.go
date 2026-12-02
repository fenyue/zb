// log 工具测试：尾读（小文件精确行数/大文件反向块读）、grep 增量 offset、
// 上下文、count、截断、参数校验、JSON-RPC 分派。全部走 t.TempDir() 假根。
package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLogTailBasic(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "line-%03d\n", i)
	}
	p := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := waitServer().handleLog(logArgs{File: p, Tail: 5})
	if err != nil {
		t.Fatal(err)
	}
	if out.Size != int64(b.Len()) || out.TotalLines != 100 {
		t.Fatalf("size/total_lines 异常: size=%d total=%d", out.Size, out.TotalLines)
	}
	if len(out.Tail) != 5 || out.Tail[0] != "line-096" || out.Tail[4] != "line-100" {
		t.Fatalf("tail 内容异常: %v", out.Tail)
	}
	if out.NextOffset != int64(b.Len()) || out.Truncated {
		t.Fatalf("next_offset/truncated 异常: %d/%v", out.NextOffset, out.Truncated)
	}
}

func TestLogTailNoTrailingNewline(t *testing.T) {
	p := writeLog(t, "a\n", "b\r\n", "c")
	out, err := waitServer().handleLog(logArgs{File: p, Tail: 2})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalLines != 3 || len(out.Tail) != 2 || out.Tail[0] != "b" || out.Tail[1] != "c" {
		t.Fatalf("无尾换行/CRLF 处理异常: %+v", out)
	}
}

func TestLogTailLargeFile(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&b, "line-%05d\n", i)
	}
	p := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := waitServer().handleLog(logArgs{File: p, Tail: 10, MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalLines != -1 {
		t.Fatalf("超预算尾读 total_lines 应为 -1，实得 %d", out.TotalLines)
	}
	if len(out.Tail) != 10 || out.Tail[9] != "line-05000" {
		t.Fatalf("大文件尾读异常: %v", out.Tail)
	}
	if out.Truncated || out.NextOffset != int64(b.Len()) {
		t.Fatalf("tail 完整时不应标截断: %v/%d", out.Truncated, out.NextOffset)
	}
	// 预算不足凑齐请求行数：如实标 truncated。
	out, err = waitServer().handleLog(logArgs{File: p, Tail: 10, MaxBytes: 20})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || len(out.Tail) >= 10 {
		t.Fatalf("预算不足应标截断: %+v", out)
	}
}

func TestLogGrepIncremental(t *testing.T) {
	p := writeLog(t, "alpha\n", "ERR one\n", "gamma\n")
	first, err := waitServer().handleLog(logArgs{File: p, Grep: "ERR"})
	if err != nil {
		t.Fatal(err)
	}
	if first.MatchedCount != 1 || len(first.Matches) != 1 || first.Matches[0].LineNo != 2 || first.Matches[0].Text != "ERR one" {
		t.Fatalf("首次 grep 异常: %+v", first)
	}
	if first.NextOffset != first.Size {
		t.Fatalf("next_offset 应对齐文件尾: %d != %d", first.NextOffset, first.Size)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("delta\nERR two\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := waitServer().handleLog(logArgs{File: p, Grep: "ERR", Offset: first.NextOffset})
	if err != nil {
		t.Fatal(err)
	}
	if second.MatchedCount != 1 || len(second.Matches) != 1 || second.Matches[0].LineNo != 5 || second.Matches[0].Text != "ERR two" {
		t.Fatalf("增量 grep 异常: %+v", second)
	}
}

func TestLogGrepContext(t *testing.T) {
	p := writeLog(t, "l1\n", "l2\n", "ERR here\n", "l4\n", "l5\n")
	out, err := waitServer().handleLog(logArgs{File: p, Grep: "ERR", Context: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Matches) != 1 {
		t.Fatalf("匹配数异常: %+v", out)
	}
	m := out.Matches[0]
	if len(m.Before) != 1 || m.Before[0] != "l2" || len(m.After) != 1 || m.After[0] != "l4" {
		t.Fatalf("上下文异常: before=%v after=%v", m.Before, m.After)
	}
}

func TestLogCount(t *testing.T) {
	p := writeLog(t, "ERR a\n", "ok\n", "ERR b\n", "ERR c\n")
	out, err := waitServer().handleLog(logArgs{File: p, Grep: "ERR", Count: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.MatchedCount != 3 || len(out.Matches) != 0 {
		t.Fatalf("count 模式异常: matched=%d matches=%v", out.MatchedCount, out.Matches)
	}

	out, err = waitServer().handleLog(logArgs{File: p, Count: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.MatchedCount != 4 || out.TotalLines != 4 || len(out.Tail) != 0 {
		t.Fatalf("count 行数模式异常: %+v", out)
	}
}

func TestLogScanTruncated(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 5000; i++ {
		fmt.Fprintf(&b, "line-%05d\n", i)
	}
	p := filepath.Join(t.TempDir(), "big.log")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := waitServer().handleLog(logArgs{File: p, Grep: "line", MaxBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || out.NextOffset >= out.Size || out.MatchedCount == 0 {
		t.Fatalf("扫描预算截断异常: %+v", out)
	}
	// next_offset 之后续扫应能接上（不丢行）。
	next, err := waitServer().handleLog(logArgs{File: p, Grep: "line", Offset: out.NextOffset, MaxBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	if next.Matches[0].LineNo <= out.Matches[len(out.Matches)-1].LineNo {
		t.Fatalf("续扫行号未递增: prev_last=%d next_first=%d",
			out.Matches[len(out.Matches)-1].LineNo, next.Matches[0].LineNo)
	}
}

func TestLogValidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		args logArgs
		want string
	}{
		{logArgs{}, "file 必填"},
		{logArgs{File: filepath.Join(dir, "nope.log")}, "打开日志文件失败"},
		{logArgs{File: p, Grep: "("}, "正则编译失败"},
		{logArgs{File: dir}, "不是普通文件"},
	}
	for _, c := range cases {
		if _, err := waitServer().handleLog(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%+v 期望错误含 %q，实得 %v", c.args, c.want, err)
		}
	}
}

func TestLogDispatch(t *testing.T) {
	p := writeLog(t, "one\n", "two\n", "three\n")
	text, isErr := callPooledTool(t, "log", `{"file":`+jsonStr(p)+`,"tail":2}`)
	if isErr {
		t.Fatalf("log 不应走 isError: %s", text)
	}
	var out logOutcome
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("log 返回非 JSON: %v (%s)", err, text)
	}
	if out.File != p || out.TotalLines != 3 || len(out.Tail) != 2 || out.Tail[1] != "three" {
		t.Fatalf("log 返回字段异常: %+v", out)
	}
}
