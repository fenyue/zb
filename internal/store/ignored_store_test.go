// ignored_store_test.go：T3 忽略白名单 store 层闭环——四方法基础契约
// （幂等加/删、集合、列表序、空签名拒绝）与旧库迁移（ensureSchema 短路路径
// 下 ignored_signature 幂等补表）。
package store

import "testing"

func TestIgnoredSignatureCRUD(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if set, err := s.IgnoredSignatureSet(); err != nil || len(set) != 0 {
		t.Fatalf("新库忽略集应空: %v %v", set, err)
	}
	if err := s.AddIgnoredSignature("sig-a", "候选 #1"); err != nil {
		t.Fatal(err)
	}
	// 幂等：签名已在保持原行（created/note 首写定档）。
	if err := s.AddIgnoredSignature("sig-a", "第二次写入应被忽略"); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListIgnoredSignatures()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Signature != "sig-a" || list[0].Note != "候选 #1" || list[0].Created == "" {
		t.Fatalf("幂等后应保持首写行: %+v", list)
	}
	set, err := s.IgnoredSignatureSet()
	if err != nil || !set["sig-a"] {
		t.Fatalf("忽略集应含 sig-a: %v %v", set, err)
	}
	// 删除幂等：行不在时零报错。
	for i := 0; i < 2; i++ {
		if err := s.RemoveIgnoredSignature("sig-a"); err != nil {
			t.Fatalf("第 %d 次删除: %v", i+1, err)
		}
	}
	if set, err := s.IgnoredSignatureSet(); err != nil || len(set) != 0 {
		t.Fatalf("删除后忽略集应空: %v %v", set, err)
	}
	// 空签名拒绝（fail-closed）。
	if err := s.AddIgnoredSignature("", "x"); err == nil {
		t.Error("空签名应报错")
	}
}

// TestIgnoredSignatureListOrder：列表创建时间倒序、同刻签名序稳定
// （map 迭代序不可依赖，排序确定性契约）。
func TestIgnoredSignatureListOrder(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// 直接写表构造同刻行（AddIgnoredSignature 用 time.Now 同秒内可能同刻，
	// 但构造同刻最可靠的是显式插入）。
	for _, sig := range []string{"sig-b", "sig-a", "sig-c"} {
		if _, err := s.index.Exec(
			`INSERT INTO ignored_signature(signature, created, note) VALUES (?,?,'')`,
			sig, "2026-09-20T10:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddIgnoredSignature("sig-new", "候选 #9"); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListIgnoredSignatures()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 4 {
		t.Fatalf("应 4 条: %+v", list)
	}
	if list[0].Signature != "sig-new" { // time.Now 恒晚于固定时刻 → 首位
		t.Errorf("最新创建应排首: %+v", list[0])
	}
	for i := 1; i < 4; i++ {
		want := []string{"sig-a", "sig-b", "sig-c"}[i-1]
		if list[i].Signature != want {
			t.Errorf("同刻应按签名升序稳定: 位置 %d 得 %s 想 %s", i, list[i].Signature, want)
		}
	}
}

// TestIgnoredSignatureMigrateOldDB：旧库（schema_version 键在 → ensureSchema
// 短路、无 ignored_signature 表）经 Open 幂等补表且可写；再 Open 探测即过。
func TestIgnoredSignatureMigrateOldDB(t *testing.T) {
	dir := t.TempDir()
	s1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.index.Exec(`DROP TABLE ignored_signature`); err != nil {
		s1.Close()
		t.Fatalf("构造旧库形态（删表）: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	// 旧库形态就绪：meta.schema_version 仍在 → ensureSchema 探测命中短路，
	// ignored_signature 只能靠 Open 尾部迁移补回。
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("旧库 Open 应迁移成功: %v", err)
	}
	defer s2.Close()
	if err := s2.AddIgnoredSignature("sig-old", "旧库迁移"); err != nil {
		t.Fatalf("迁移后表不可写: %v", err)
	}
	set, err := s2.IgnoredSignatureSet()
	if err != nil {
		t.Fatal(err)
	}
	if !set["sig-old"] {
		t.Fatalf("迁移后写入应可读: %v", set)
	}
	// 二次 Open：表已在，迁移探测即过（幂等零写路径）。
	s3, err := Open(dir)
	if err != nil {
		t.Fatalf("二次 Open 应幂等: %v", err)
	}
	defer s3.Close()
	if err := s3.AddIgnoredSignature("sig-old-2", "二次开库"); err != nil {
		t.Fatal(err)
	}
	list, err := s3.ListIgnoredSignatures()
	if err != nil || len(list) != 2 {
		t.Fatalf("二次开库后应 2 条: %v %v", list, err)
	}
}

// TestCandidateStatsBySignature：按签名聚合——待审数按 status=candidate 计，
// 代表行取全状态行 MIN(id)（全 dismissed 签名仍有锚点）。
func TestCandidateStatsBySignature(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id1, err := s.InsertCandidate(Candidate{Signature: "sig-x", Draft: "{}", Created: "t"})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := s.InsertCandidate(Candidate{Signature: "sig-x", Draft: "{}", Created: "t"})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := s.InsertCandidate(Candidate{Signature: "sig-y", Draft: "{}", Created: "t"})
	if err != nil {
		t.Fatal(err)
	}
	// sig-x 两行全部 dismissed（升级忽略场景）：待审 0 但锚点仍在。
	for _, id := range []int64{id1, id2} {
		if err := s.SetCandidateStatus(id, CandStatusDismissed); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := s.CandidateStatsBySignature()
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 2 {
		t.Fatalf("应两签名: %+v", stats)
	}
	if st := stats["sig-x"]; st.Pending != 0 || st.AnyRowID != id1 {
		t.Errorf("sig-x 应 Pending=0 AnyRowID=%d: %+v", id1, st)
	}
	if st := stats["sig-y"]; st.Pending != 1 || st.AnyRowID != id3 {
		t.Errorf("sig-y 应 Pending=1 AnyRowID=%d: %+v", id3, st)
	}
}
