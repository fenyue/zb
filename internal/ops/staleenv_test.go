// staleenv_test.go：tuneStaleEnvHit——env 条目命中已退役主机名/IP 关键词
// 聚成 stale-env 建议（待审制）；无命中/空清单零建议；fail-open。
package ops

import (
	"strings"
	"testing"

	"zb/internal/store"
)

func TestTuneStaleEnvHit(t *testing.T) {
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindEnv, Shard: "env", Ref: "env-1",
		Title: "旧 VM 连接", Summary: "ssh old-vm.local", Body: "IP 10.0.0.99 已弃用",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindEnv, Shard: "env", Ref: "env-2",
		Title: "现役 Mac", Summary: "健康条目", Body: "无退役词",
	}); err != nil {
		t.Fatal(err)
	}

	// 空清单：零建议（功能就位不空转）。
	if _, ok := tuneStaleEnvHit(dataDir); ok {
		t.Fatal("空清单应零建议")
	}

	// 临时注入退役关键词（defer 还原，防污染同包其他测试）。
	staleEnvKeywords = append(staleEnvKeywords, "old-vm.local")
	defer func() { staleEnvKeywords = staleEnvKeywords[:len(staleEnvKeywords)-1] }()

	item, ok := tuneStaleEnvHit(dataDir)
	if !ok {
		t.Fatal("命中退役词应产出建议")
	}
	if item.Category != SuggestCatStaleEnv {
		t.Fatalf("类别应 stale-env: %s", item.Category)
	}
	if !strings.Contains(item.Evidence, "旧 VM 连接") {
		t.Fatalf("证据应含命中条目: %s", item.Evidence)
	}
	if strings.Contains(item.Evidence, "现役 Mac") {
		t.Fatalf("健康条目不得命中: %s", item.Evidence)
	}
	if len(item.Hits) != 1 || item.Hits[0].Keyword != "old-vm.local" {
		t.Fatalf("命中明细不符: %+v", item.Hits)
	}
}

// TestTuneStaleEnvHitFailOpen：数据目录不存在（开库失败）按无命中处理。
func TestTuneStaleEnvHitFailOpen(t *testing.T) {
	staleEnvKeywords = append(staleEnvKeywords, "any-word")
	defer func() { staleEnvKeywords = staleEnvKeywords[:len(staleEnvKeywords)-1] }()
	if _, ok := tuneStaleEnvHit(t.TempDir() + "/no-such-dir"); ok {
		t.Fatal("开库失败应 fail-open 零建议")
	}
}
