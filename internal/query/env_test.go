// env_test.go：Search/Run 的 kind=env 白名单与输出形态（标题/摘要/tags/full）。
package query

import (
	"bytes"
	"strings"
	"testing"

	"zb/internal/store"
)

func TestSearchAndRunEnv(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindEnv, Shard: "env", Ref: "env-1",
		Title: "远程通道示例", Summary: "agent 端口 <port>",
		Tags: "win", Body: "agent server 监听 <port>",
	}); err != nil {
		t.Fatal(err)
	}
	// Search 白名单放行 env。
	got, err := Search(s, store.KindEnv, "agent")
	if err != nil || len(got) != 1 || got[0].Ref != "env-1" {
		t.Fatalf("Search env: %+v err=%v", got, err)
	}
	// Run：env 输出含标题/摘要/tags，--full 附全文。
	var b bytes.Buffer
	if err := Run(s, store.KindEnv, "agent", true, 0, &b); err != nil {
		t.Fatalf("Run env: %v", err)
	}
	out := b.String()
	for _, want := range []string{"远程通道示例", "agent 端口 <port>", "tags: win", "agent server 监听 <port>"} {
		if !strings.Contains(out, want) {
			t.Fatalf("Run env 输出缺 %q:\n%s", want, out)
		}
	}
}
