// remove_test.go：zb remove（OpDelete 事件）的数据层测试。
// 状态链矩阵锁死 delete 语义（最大隐性坑：delete 的 payload 是被删条目快照
// 而非库应达状态，sameState 误匹配会把未删的行判成已最新而跳过删除）。
package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mkRemovePayload 构造带 tags 的 lesson payload（事件流形态与 syncFixture 一致）。
func mkRemovePayload(ref, body string, hit int64) Payload {
	return Payload{Kind: KindLesson, Shard: "cpp", Ref: ref, Tags: "cpp",
		Title: "t-" + ref, Summary: "s-" + ref, Aliases: "a-" + ref,
		DateRaw: "09-20", DateNorm: "2026-09-20", HitCount: hit, Body: body}
}

// removeFixture 建 2 条 lesson（cpp/1 带 update 事件、cpp/2 单 add），返回
// 库句柄与 entry_id 映射。cpp/1 的事件链=add(v1)→update(v2)，供 delete 矩阵
// 覆盖「链中含 update」的形态。
func removeFixture(t *testing.T) (*Store, map[string]string) {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, _, err := s.PutEntry(mkRemovePayload("1", "body-1-v1", 1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(mkRemovePayload("1", "body-1-v2", 5)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(mkRemovePayload("2", "body-2-v1", 1)); err != nil {
		t.Fatal(err)
	}
	eids := map[string]string{}
	for _, e := range mustListAll(t, s) {
		eids[e.Shard+"/"+e.Ref] = e.EntryID
	}
	return s, eids
}

// appendDeleteEvent 手工追加 delete 事件（payload=该 entry 的末态快照，
// 与 RemoveEntry 产生的形态一致；red 阶段 RemoveEntry 尚不存在）。
func appendDeleteEvent(t *testing.T, s *Store, entryID string) {
	t.Helper()
	var last Event
	for _, ev := range mustEvents(t, s) {
		if ev.EntryID == entryID {
			last = ev
		}
	}
	if last.EntryID == "" {
		t.Fatalf("changelog 中无 %s 事件", entryID)
	}
	line, err := json.Marshal(Event{TS: "2026-09-20T12:00:00Z", Op: OpDelete,
		EntryID: entryID, Payload: last.Payload})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(s.dataDir, logFile), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// entryRowGone 断言 entry 行与 content 正文均已不在（FTS 行随 entry 删除）。
func entryRowGone(t *testing.T, s *Store, entryID string) {
	t.Helper()
	var n int
	if err := s.index.QueryRow(`SELECT count(*) FROM entry WHERE entry_id=?`, entryID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("entry 行应已删（entry_id=%s）", entryID)
	}
	var cn int
	if err := s.content.QueryRow(`SELECT count(*) FROM content WHERE entry_id=?`, entryID).Scan(&cn); err != nil {
		t.Fatal(err)
	}
	if cn != 0 {
		t.Fatalf("content 正文应已删（entry_id=%s）", entryID)
	}
}

// TestSyncApplyDeleteMatrix 三态矩阵（测试先行锁死语义）：
//  1. 末事件 delete+库无行 → 一致（skip 零应用零冲突）；
//  2. 末事件 delete+库有行（内容命中 delete 前状态链）→ 应用删除（行/正文
//     消失）——sameState 若把 delete 快照当库应达状态会误 skip，此态即红；
//  3. 末事件 delete+库有行但链外修改 → diverged 冲突零写入。
func TestSyncApplyDeleteMatrix(t *testing.T) {
	t.Run("库无行=一致跳过", func(t *testing.T) {
		s, eids := removeFixture(t)
		appendDeleteEvent(t, s, eids["cpp/1"])
		// 模拟 delete 已应用：三表行已删（此处手工 SQL，等价 applyDelete 效果）。
		if _, err := s.index.Exec(`DELETE FROM entry WHERE entry_id=?`, eids["cpp/1"]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.index.Exec(`DELETE FROM entry_fts WHERE entry_id=?`, eids["cpp/1"]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.content.Exec(`DELETE FROM content WHERE entry_id=?`, eids["cpp/1"]); err != nil {
			t.Fatal(err)
		}
		rep, err := s.SyncApply(mustEvents(t, s))
		if err != nil {
			t.Fatalf("库无行+末事件 delete 应一致: %v", err)
		}
		if rep.Applied != 0 || len(rep.Conflicts) != 0 {
			t.Fatalf("期望零应用零冲突，得 applied=%d conflicts=%d", rep.Applied, len(rep.Conflicts))
		}
		if got := len(mustListAll(t, s)); got != 1 {
			t.Fatalf("剩余条目应 1 条（cpp/2），得 %d", got)
		}
	})
	t.Run("库有行=应用删除", func(t *testing.T) {
		s, eids := removeFixture(t)
		appendDeleteEvent(t, s, eids["cpp/1"])
		// 前置：行仍在（崩溃窗口/pull 未应用形态）。
		if got := len(mustListAll(t, s)); got != 2 {
			t.Fatalf("前置应 2 条，得 %d", got)
		}
		rep, err := s.SyncApply(mustEvents(t, s))
		if err != nil {
			t.Fatalf("库有行+末事件 delete 应重放删除: %v", err)
		}
		if len(rep.Conflicts) != 0 {
			t.Fatalf("不应冲突: %+v", rep.Conflicts)
		}
		if rep.Applied != 1 {
			t.Fatalf("应仅应用 delete 1 条，得 %d", rep.Applied)
		}
		entryRowGone(t, s, eids["cpp/1"])
		if got := len(mustListAll(t, s)); got != 1 {
			t.Fatalf("删后应剩 1 条（cpp/2），得 %d", got)
		}
		// 幂等：重跑零应用。
		rep2, err := s.SyncApply(mustEvents(t, s))
		if err != nil {
			t.Fatal(err)
		}
		if rep2.Applied != 0 {
			t.Fatalf("幂等重跑期望 0 应用，得 %d", rep2.Applied)
		}
	})
	t.Run("链外修改=diverged", func(t *testing.T) {
		s, eids := removeFixture(t)
		appendDeleteEvent(t, s, eids["cpp/1"])
		// 链外修改：title 改成状态链上从未有过的值。
		if _, err := s.index.Exec(`UPDATE entry SET title='手工篡改' WHERE entry_id=?`, eids["cpp/1"]); err != nil {
			t.Fatal(err)
		}
		rep, err := s.SyncApply(mustEvents(t, s))
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Conflicts) != 1 || rep.Conflicts[0].Reason != "diverged" {
			t.Fatalf("期望 1 条 diverged 冲突，得 %+v", rep.Conflicts)
		}
		// fail-closed 零写入：篡改行原样保留。
		var title string
		if err := s.index.QueryRow(`SELECT title FROM entry WHERE entry_id=?`, eids["cpp/1"]).Scan(&title); err != nil {
			t.Fatal(err)
		}
		if title != "手工篡改" {
			t.Fatalf("冲突应零写入，title=%q", title)
		}
	})
}

// TestRemoveEntrySnapshotAndProjection 验证写路径全链：
// 三表投影删除+FTS 清零+changelog 末事件=全量快照（含 Body 全文）+重复删=报错。
func TestRemoveEntrySnapshotAndProjection(t *testing.T) {
	s, eids := removeFixture(t)
	victim := mustFindByEID(t, s, eids["cpp/1"])
	removed, err := s.RemoveEntry(victim.ID)
	if err != nil {
		t.Fatalf("RemoveEntry: %v", err)
	}
	if removed.EntryID != victim.EntryID {
		t.Fatalf("返回被删 Entry 不符: %+v", removed)
	}
	entryRowGone(t, s, victim.EntryID)
	if got := len(mustListAll(t, s)); got != 1 {
		t.Fatalf("删后应剩 1 条，得 %d", got)
	}
	// FTS 清零：按已删标题检索零命中（MATCH 与 LIKE 双路径）。
	if hits, err := s.SearchMatch(KindLesson, FTSPhrase("t-1")); err != nil || len(hits) != 0 {
		t.Fatalf("FTS MATCH 应零命中: hits=%d err=%v", len(hits), err)
	}
	if hits, err := s.SearchLike(KindLesson, "%t-1%"); err != nil || len(hits) != 0 {
		t.Fatalf("LIKE 应零命中: hits=%d err=%v", len(hits), err)
	}
	// 快照完整性：changelog 末事件 op=delete，payload 含全字段与 Body 全文。
	evs := mustEvents(t, s)
	last := evs[len(evs)-1]
	if last.Op != OpDelete || last.EntryID != victim.EntryID {
		t.Fatalf("末事件应为 delete %s，得 %s %s", victim.EntryID, last.Op, last.EntryID)
	}
	if last.Payload.Body != "body-1-v2" { // 末态正文（update 后）
		t.Fatalf("快照 Body 不符: got %q", last.Payload.Body)
	}
	if last.Payload.Title != "t-1" || last.Payload.Shard != "cpp" ||
		last.Payload.Ref != "1" || last.Payload.HitCount != 5 ||
		last.Payload.Tags != "cpp" || last.Payload.Kind != KindLesson {
		t.Fatalf("快照字段不全: %+v", last.Payload)
	}
	// 再删同 id：报不存在。
	if _, err := s.RemoveEntry(victim.ID); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("重复删除应报不存在，得 %v", err)
	}
}

// TestRemoveRebuildReplay 删除后 rebuild 全量重放：已删条目不复活（重放 delete
// 幂等删投影），幸存条目保留；重建幂等重跑结果一致。
func TestRemoveRebuildReplay(t *testing.T) {
	s, eids := removeFixture(t)
	if _, err := s.RemoveEntry(mustFindByEID(t, s, eids["cpp/1"]).ID); err != nil {
		t.Fatal(err)
	}
	dir := s.dataDir
	s.Close()

	fresh := t.TempDir()
	raw, err := os.ReadFile(filepath.Join(dir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fresh, logFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildFromChangelog(fresh, ""); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	s2, err := Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	list := mustListAll(t, s2)
	if len(list) != 1 || list[0].EntryID != eids["cpp/2"] {
		t.Fatalf("rebuild 后应只剩 cpp/2（%s），得 %d 条", eids["cpp/2"], len(list))
	}
	entryRowGone(t, s2, eids["cpp/1"])
	// 幂等重跑：对同一 fresh 目录再次全量重建，结果一致。rebuild 会 rename
	// 库文件留档，Windows 下持有连接=文件锁，先关再重建。
	s2.Close()
	if _, err := BuildFromChangelog(fresh, ""); err != nil {
		t.Fatalf("rebuild 幂等重跑: %v", err)
	}
	s3, err := Open(fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if got := len(mustListAll(t, s3)); got != 1 {
		t.Fatalf("重跑后仍应 1 条，得 %d", got)
	}
}

func mustFindByEID(t *testing.T, s *Store, entryID string) Entry {
	t.Helper()
	for _, e := range mustListAll(t, s) {
		if e.EntryID == entryID {
			return e
		}
	}
	t.Fatalf("库中无 entry_id=%s", entryID)
	return Entry{}
}
