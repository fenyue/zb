// bump_test.go：BumpLesson 旧形态歧义 fail-closed 与 BumpEntryID 按身份精确
// bump（T4，领域致命项 2：禁 QueryRow 任取首行）。
package store

import (
	"strings"
	"testing"
	"time"
)

func TestBumpByHandleAndLegacyAmbiguity(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	idA, err := s.AddEntry(Payload{
		Kind: KindLesson, Shard: "cpp", Ref: "147", Title: "甲",
		DateRaw: "08-23", DateNorm: "2026-08-23", HitCount: 1,
		Body: "147 | 08-23 | 甲 | r | f",
	})
	if err != nil {
		t.Fatal(err)
	}
	idB, err := s.AddEntry(Payload{
		Kind: KindLesson, Shard: "cpp", Ref: "147", Title: "乙",
		DateRaw: "08-23", DateNorm: "2026-08-23", HitCount: 1,
		Body: "147 | 08-23 | 乙 | r | f",
	})
	if err != nil {
		t.Fatal(err)
	}
	today := time.Date(2026, 11, 2, 10, 0, 0, 0, time.Local)
	todayStr := today.Format("2006-01-02")

	// 旧形态 (shard,ref) 命中两条：fail-closed，列候选 handle+entry_id 并引导
	// 改用 zb bump <handle>；零写入零新事件。
	before, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	handles, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.BumpLesson("cpp", "147", today)
	if err == nil {
		t.Fatal("同 (shard,ref) 两条的 BumpLesson 应 fail-closed")
	}
	for _, want := range []string{"命中 2 条", handles[idA], handles[idB], idA, idB, "zb bump <handle>"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("歧义错误应含 %q，得 %v", want, err)
		}
	}
	after, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("歧义拒绝应零新事件: before=%d after=%d", len(before), len(after))
	}

	get := func(id string) Entry {
		t.Helper()
		e, err := s.ResolveHandle(id)
		if err != nil {
			t.Fatalf("resolve %s: %v", id, err)
		}
		return e
	}
	if got := get(idA); got.HitCount != 1 || got.LastHit != "" {
		t.Fatalf("拒绝路径不得改 A: %+v", got)
	}
	if got := get(idB); got.HitCount != 1 || got.LastHit != "" {
		t.Fatalf("拒绝路径不得改 B: %+v", got)
	}

	// handle 精确 bump：只动目标条，另一条同 ref 条目保持原值。
	if err := s.BumpEntryID(idA, today); err != nil {
		t.Fatalf("BumpEntryID: %v", err)
	}
	if got := get(idA); got.HitCount != 2 || got.LastHit != todayStr {
		t.Fatalf("A 应 hit=2 last_hit=%s: %+v", todayStr, got)
	}
	if got := get(idB); got.HitCount != 1 || got.LastHit != "" {
		t.Fatalf("B 不得被 bump: %+v", got)
	}
	if err := s.BumpEntryID(idA, today); err != nil {
		t.Fatalf("二次 BumpEntryID: %v", err)
	}
	if got := get(idA); got.HitCount != 3 {
		t.Fatalf("二次 bump 后 hit 应 3，得 %d", got.HitCount)
	}

	// 单条 ref 的旧形态照常可用。
	idC, err := s.AddEntry(Payload{
		Kind: KindLesson, Shard: "general", Ref: "200", Title: "丙",
		DateRaw: "09-01", DateNorm: "2026-09-01", HitCount: 1,
		Body: "200 | 09-01 | 丙 | r | f",
	})
	if err != nil {
		t.Fatal(err)
	}
	if newHit, err := s.BumpLesson("general", "200", today); err != nil || newHit != 2 {
		t.Fatalf("唯一 ref 的旧形态应可用: hit=%d err=%v", newHit, err)
	}
	if got := get(idC); got.HitCount != 2 || got.LastHit != todayStr {
		t.Fatalf("丙应被 bump: %+v", got)
	}

	// 身份通道边界：knowledge 自命中闭环（架构提案 #2）放开后同样可 bump；
	// 非存在 entry_id 仍 fail-closed。
	kbID, err := s.AddEntry(Payload{Kind: KindKnowledge, Shard: "experiment", Ref: "topic-x",
		Title: "kb", Body: "kb 正文"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BumpEntryID(kbID, today); err != nil {
		t.Fatalf("knowledge bump 应成功（命中闭环）: %v", err)
	}
	if got := get(kbID); got.HitCount != 1 || got.LastHit != todayStr {
		t.Fatalf("kb 应被 bump: %+v", got)
	}
	if err := s.BumpEntryID("zb_nope_1_ce1e", today); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("不存在 entry_id 应报错，得 %v", err)
	}

	// changelog：add×3 + knowledge add + A 两次 update + 丙一次 update + kb 一次 update。
	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != len(before)+6 {
		t.Fatalf("事件数 before=%d after=%d（期望 +6）", len(before), len(events))
	}
}
