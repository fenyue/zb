// roots_test.go：会话根锚定单测（S1 测试矩阵 12：无效 session 三态/
// 文件缺失/读写失败 fail-open + 首见追加、二见回锚、最后匹配行语义）。
package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readRootLines 读锚定文件全部行并解码（坏行直接 Fatal——本 helper 只
// 服务「文件应合法」的断言面）。
func readRootLines(t *testing.T, path string) []rootRecord {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("锚定文件不可读：%v", err)
	}
	var recs []rootRecord
	for _, line := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec rootRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			t.Fatalf("锚定行非法 JSON：%q", line)
		}
		recs = append(recs, rec)
	}
	return recs
}

// TestAnchorSessionRootInvalidSession：无效 session 三态（TrimSpace 后空/
// 含 "${"/含 "}"）→ 原样返回 dir 且不落锚定文件（领域致命项 6：禁信任
// 上游展开成功）。
func TestAnchorSessionRootInvalidSession(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	for _, sid := range []string{"", "   ", "\t", "${CLAUDE_SESSION_ID}", "pre${X}post", "has}brace"} {
		p := filepath.Join(t.TempDir(), "guard-roots.jsonl")
		if got := AnchorSessionRoot(p, sid, dir, now); got != dir {
			t.Fatalf("无效 session %q 应原样返回 dir，得 %q", sid, got)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("无效 session %q 禁写锚定文件", sid)
		}
	}
}

// TestAnchorSessionRootFirstSeenAndReanchor：文件缺失（首见）→ append
// 一行后返回 dir；二见（含漂移 dir 与带空白 session）→ 返回锚定 root
// 不加行；另一 session 首见独立追加。
func TestAnchorSessionRootFirstSeenAndReanchor(t *testing.T) {
	now := time.Now()
	base := t.TempDir()
	p := filepath.Join(base, "guard-roots.jsonl")
	rootA := filepath.Join(base, "projA")

	if got := AnchorSessionRoot(p, "s1", rootA, now); got != rootA {
		t.Fatalf("首见应返回 dir 本身，得 %q", got)
	}
	recs := readRootLines(t, p)
	if len(recs) != 1 || recs[0].Session != "s1" || recs[0].Root != rootA {
		t.Fatalf("首见锚定行不符：%+v", recs)
	}
	if _, err := time.Parse(time.RFC3339, recs[0].Ts); err != nil {
		t.Fatalf("ts 非 RFC3339：%q", recs[0].Ts)
	}

	// 二见：dir 漂移到子目录 + session 带尾随空白（TrimSpace 容忍）。
	drifted := filepath.Join(rootA, "材料")
	if got := AnchorSessionRoot(p, "s1 ", drifted, now); got != rootA {
		t.Fatalf("二见漂移应返回锚定 root，得 %q", got)
	}
	if recs := readRootLines(t, p); len(recs) != 1 {
		t.Fatalf("二见禁追加行（应恒 1 行），得 %d", len(recs))
	}

	rootB := filepath.Join(base, "projB")
	if got := AnchorSessionRoot(p, "s2", rootB, now); got != rootB {
		t.Fatalf("s2 首见应返回 dir 本身，得 %q", got)
	}
	if recs := readRootLines(t, p); len(recs) != 2 || recs[1].Session != "s2" {
		t.Fatalf("s2 应独立追加第二行：%+v", recs)
	}
}

// TestAnchorSessionRootLastMatchWins：并发首见可产生同 session 多行——
// 读取取最后一条匹配行；坏 JSON 行与异 session 行不干扰。
func TestAnchorSessionRootLastMatchWins(t *testing.T) {
	base := t.TempDir()
	p := filepath.Join(base, "guard-roots.jsonl")
	content := `{"ts":"2026-09-01T00:00:00Z","session":"s1","root":"F:/old"}` + "\n" +
		`not-json` + "\n" +
		`{"ts":"2026-09-02T00:00:00Z","session":"s2","root":"F:/other"}` + "\n" +
		`{"ts":"2026-09-03T00:00:00Z","session":"s1","root":"F:/new"}` + "\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := AnchorSessionRoot(p, "s1", "F:/drift", time.Now()); got != "F:/new" {
		t.Fatalf("应取最后一条匹配行 F:/new，得 %q", got)
	}
	if got := AnchorSessionRoot(p, "s2", "F:/drift", time.Now()); got != "F:/other" {
		t.Fatalf("s2 锚应 F:/other，得 %q", got)
	}
	// 未锚 session（坏行非本 session）→ append 后返回 dir。
	if got := AnchorSessionRoot(p, "s3", "F:/third", time.Now()); got != "F:/third" {
		t.Fatalf("s3 无锚应返回 dir，得 %q", got)
	}
}

// TestAnchorSessionRootFailOpen：读写失败（路径是目录：ReadFile 与
// OpenFile 均败）静默返回 dir；dir 空 → 原样返回不落文件。
func TestAnchorSessionRootFailOpen(t *testing.T) {
	now := time.Now()
	dirAsPath := t.TempDir()
	dir := filepath.Join(dirAsPath, "proj")
	if got := AnchorSessionRoot(dirAsPath, "s1", dir, now); got != dir {
		t.Fatalf("读写失败应原样返回 dir，得 %q", got)
	}
	p := filepath.Join(dirAsPath, "guard-roots.jsonl")
	if got := AnchorSessionRoot(p, "s1", "   ", now); got != "   " {
		t.Fatalf("空 dir 应原样返回，得 %q", got)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("空 dir 禁写锚定文件")
	}
}
