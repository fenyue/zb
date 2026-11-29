// bump_knowledge_test.go：BumpEntryID 放开 knowledge（命中闭环，架构
// 提案 #2）的守卫测试——lesson/knowledge 均可按身份 bump；其余 kind 仍
// fail-closed 拒绝（PutEntry 无 kind 白名单，可直接种异类身份验证）。
package store

import (
	"strings"
	"testing"
	"time"
)

func TestBumpEntryIDKnowledgeAndOtherKind(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	today := time.Date(2026, 11, 16, 10, 0, 0, 0, time.Local)

	// knowledge 允许：计数 +1、last_hit 落当日。
	kid, err := s.AddEntry(Payload{
		Kind: KindKnowledge, Shard: "d1", Ref: "kb-3",
		Title: "跨平台构建缓存方案", Body: "正文",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BumpEntryID(kid, today); err != nil {
		t.Fatalf("knowledge 应允许 bump: %v", err)
	}
	ke, err := s.ResolveHandle(kid)
	if err != nil {
		t.Fatal(err)
	}
	if ke.HitCount != 1 || ke.LastHit != today.Format("2006-01-02") {
		t.Fatalf("knowledge bump 后 HitCount=%d LastHit=%q，期望 1/%s",
			ke.HitCount, ke.LastHit, today.Format("2006-01-02"))
	}

	// 其余 kind 仍拒绝：schema CHECK(kind IN ('lesson','knowledge')) 使常规
	// 写入不可能产生异类，这里临时 ignore_check_constraints 强制种入，专测
	// BumpEntryID 读出即拒的防御分支（拒绝路径不触发 UPDATE，无 CHECK 副作用）。
	if _, err := s.index.Exec(`PRAGMA ignore_check_constraints=ON`); err != nil {
		t.Fatal(err)
	}
	xid, err := s.AddEntry(Payload{
		Kind: "zzz", Shard: "d1", Ref: "x-1", Title: "异类条目", Body: "正文",
	})
	if _, err2 := s.index.Exec(`PRAGMA ignore_check_constraints=OFF`); err2 != nil {
		t.Fatal(err2)
	}
	if err != nil {
		t.Fatal(err)
	}
	err = s.BumpEntryID(xid, today)
	if err == nil {
		t.Fatal("非 lesson/knowledge 条目应拒绝 bump")
	}
	if !strings.Contains(err.Error(), "bump 只支持 lesson/knowledge") {
		t.Fatalf("错误文案应指明仅支持 lesson/knowledge: %v", err)
	}
}
