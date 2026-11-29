// env_query_test.go：env_query 命中闭环——envText 返回标题+摘要+tags+全文
// 指针，查询后对实际返回条目回写 hit_count/last_hit（fail-open 旁路，同
// knowledgeText 口径）；无命中零回写。
package mcp

import (
	"strings"
	"testing"

	"zb/internal/query"
	"zb/internal/store"
)

func TestEnvTextBumpsHitCount(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, id, err := s.PutEntry(store.Payload{
		Kind: store.KindEnv, Shard: "env", Ref: "env-1",
		Title: "Mac 编译命令套路", Summary: "cmake 三平台", Tags: "mac",
		Body: "cmake -B build && cmake --build build",
	}); err != nil || id == "" {
		t.Fatalf("种 env 条目: id=%q err=%v", id, err)
	}

	sv := New(s, "test")
	for i, want := range []int64{1, 2} {
		text, err := sv.envText("编译命令", 20)
		if err != nil {
			t.Fatalf("第 %d 次查询: %v", i+1, err)
		}
		for _, want := range []string{"Mac 编译命令套路", "（mac）", "zb query --kind env"} {
			if !strings.Contains(text, want) {
				t.Fatalf("第 %d 次输出缺 %q:\n%s", i+1, want, text)
			}
		}
		entries, err := query.Search(s, store.KindEnv, "编译命令")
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

	// 空命中不 bump：计数保持不变。
	if _, err := sv.envText("风马牛不相及词组", 20); err != nil {
		t.Fatal(err)
	}
	entries, err := query.Search(s, store.KindEnv, "编译命令")
	if err != nil || len(entries) != 1 || entries[0].HitCount != 2 {
		t.Fatalf("空命中后应保持 HitCount=2: %+v err=%v", entries, err)
	}
}
