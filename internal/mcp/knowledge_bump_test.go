// knowledge_bump_test.go：knowledge_query 命中闭环（架构提案 #2）——
// knowledgeText 对实际返回的条目回写 hit_count/last_hit，注入侧按
// HitCount 排序由此生效；bump 是旁路副作用（fail-open），不改变查询结果。
package mcp

import (
	"testing"

	"zb/internal/query"
	"zb/internal/store"
)

func TestKnowledgeTextBumpsHitCount(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, id, err := s.PutEntry(store.Payload{
		Kind: store.KindKnowledge, Shard: "d1", Ref: "kb-7",
		Title: "量子隧穿编译加速方案", Summary: "摘要", Aliases: "qtca",
		Body: "正文", HitCount: 0,
	}); err != nil || id == "" {
		t.Fatalf("种 knowledge 条目: id=%q err=%v", id, err)
	}

	sv := New(s, "test")
	for i, want := range []int64{1, 2} {
		if _, err := sv.knowledgeText("量子隧穿", false, 20); err != nil {
			t.Fatalf("第 %d 次查询: %v", i+1, err)
		}
		entries, err := query.Search(s, store.KindKnowledge, "量子隧穿")
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("读回应 1 条，得 %d", len(entries))
		}
		if entries[0].HitCount != want {
			t.Fatalf("第 %d 次查询后 HitCount=%d，期望 %d", i+1, entries[0].HitCount, want)
		}
		if entries[0].LastHit == "" {
			t.Fatalf("第 %d 次查询后 LastHit 仍为空", i+1)
		}
	}

	// 空命中不 bump：查询词无匹配时零回写，计数保持不变。
	if _, err := sv.knowledgeText("风马牛不相及词组", false, 20); err != nil {
		t.Fatal(err)
	}
	entries, err := query.Search(s, store.KindKnowledge, "量子隧穿")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].HitCount != 2 {
		t.Fatalf("空命中后应保持 HitCount=2，得 %d 条且首条计数 %d", len(entries), entries[0].HitCount)
	}
}
