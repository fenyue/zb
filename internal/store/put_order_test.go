// put_order_test.go：写序契约测试（审计 P2 2026-11-24）——PutEntry 在
// appendEvent 失败时 index 必须不可见（commit 最后放行），changelog 权威
// 方向自愈；DSN 百分号转义（P3-5）路径含 % 可开可写。零真实环境。
package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPutEntryChangelogBeforeCommit(t *testing.T) {
	dataDir := t.TempDir()
	s, err := Open(dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	p := Payload{Kind: KindLesson, Shard: "dev", Ref: "L-001", Title: "t", Body: "b"}
	_, _, err = s.PutEntry(p)
	if err != nil {
		t.Fatalf("基线 PutEntry: %v", err)
	}

	// 注入 appendEvent 失败：新语义下事件追加发生在 tx.Commit 之前 →
	// PutEntry 上抛且 index 不可见（旧序 commit 先行则 entry 已可见=漏）。
	old := appendEventFn
	appendEventFn = func(*Store, string, string, Payload) error {
		return errors.New("injected append failure")
	}
	defer func() { appendEventFn = old }()

	p2 := Payload{Kind: KindLesson, Shard: "dev", Ref: "L-002", Title: "t2", Body: "b2"}
	if _, _, err = s.PutEntry(p2); err == nil {
		t.Fatal("appendEvent 注入失败必须上抛")
	}
	idx, err := sql.Open("sqlite", dsn(filepath.Join(dataDir, dbFileIndex)))
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	var n int
	if err := idx.QueryRow(`SELECT COUNT(*) FROM entry WHERE ref=?`, "L-002").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("appendEvent 失败后 index 不得可见该条目（commit 最后放行），得 %d 行", n)
	}

	// 恢复后重写同条目成功，changelog 含事件行（写序断言的正向对照）。
	appendEventFn = old
	_, eid, err := s.PutEntry(p2)
	if err != nil {
		t.Fatalf("恢复后 PutEntry: %v", err)
	}
	raw, err := os.ReadFile(s.logPath)
	if err != nil {
		t.Fatalf("read changelog: %v", err)
	}
	if !strings.Contains(string(raw), eid) {
		t.Fatalf("changelog 应含 %s 事件行", eid)
	}
}

func TestDSNPercentEscape(t *testing.T) {
	got := dsn(filepath.Join(t.TempDir(), "a%b c.db"))
	if !strings.Contains(got, "%25") || strings.Contains(got, "a%b") {
		t.Fatalf("路径中的 %% 必须转义为 %%25（审计 P3-5），got %q", got)
	}
}
