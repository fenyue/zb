// promote_test.go：candidate 终态决策共用写通道（PromoteCandidate/
// RejectCandidate——HTTP promote 与 CLI candidate 同源）的契约测试：
// 编号递增、changelog 追加、决策留痕落库、幂等守卫（非 candidate 状态
// 一律拒绝处理）、校验失败零写入、事务内失败的原子回滚。断言口径对齐
// httpapi TestPromoteFullChain。
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newDecisionStore 建带两条 lesson（ref 1/2）的库——promote 取号应得 3。
func newDecisionStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, p := range []Payload{
		{Kind: KindLesson, Shard: "experiment", Ref: "1", Title: "基线一", HitCount: 1,
			Body: "1 | 09-01 | 基线一 | r | f"},
		{Kind: KindLesson, Shard: "toolchain", Ref: "2", Title: "基线二", HitCount: 1,
			Body: "2 | 09-02 | 基线二 | r | f"},
	} {
		if _, _, err := s.PutEntry(p); err != nil {
			t.Fatalf("灌基线条目: %v", err)
		}
	}
	return s
}

// seedDecisionCandidate 插一条待审候选，返回 id。
func seedDecisionCandidate(t *testing.T, s *Store, sig string) int64 {
	t.Helper()
	d, err := json.Marshal(CandidateDraft{
		Representative: "File has not been read yet",
		Sessions:       []string{"sess_a", "sess_b"},
		Count:          3,
		FirstSeen:      "2026-09-08",
		LastSeen:       "2026-09-10",
		SuggestedShard: "zcode",
		WindowCounts:   map[string]int{"2026-09-08~2026-09-09": 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.InsertCandidate(Candidate{
		SourceSession: "sess_a", Signature: sig, Draft: string(d), Created: "2026-09-08"})
	if err != nil {
		t.Fatalf("插候选: %v", err)
	}
	return id
}

func TestPromoteCandidateChain(t *testing.T) {
	s := newDecisionStore(t)
	id := seedDecisionCandidate(t, s, "sig-promote")
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.Local)

	res, err := s.PromoteCandidate(PromoteInput{
		ID: id, Shard: "zcode", Summary: "未读先写必失败",
		RootCause: "Edit 前未 Read | 会话无缓存", Fix: "先 Read 再 Write",
		Date: "2026-09-10", Tags: "wontfix",
		Note: "证据：sess_a+not-read-yet", Now: now,
	})
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if res.Ref != "3" || res.Shard != "zcode" || res.Title != "未读先写必失败" ||
		res.DateRaw != "2026-09-10" || res.EntryID == "" {
		t.Fatalf("promote 结果不符: %+v", res)
	}
	// 条目行：字段内竖线转义（" | " 分割恒 5 字段）。
	wantBody := "3 | 2026-09-10 | 未读先写必失败 | Edit 前未 Read \\| 会话无缓存 | 先 Read 再 Write"
	if res.Body != wantBody {
		t.Fatalf("body=\n got: %s\nwant: %s", res.Body, wantBody)
	}
	entries, err := s.ListShard("zcode")
	if err != nil || len(entries) != 1 {
		t.Fatalf("zcode 分片应 1 条: %v %v", entries, err)
	}
	if entries[0].Ref != "3" || entries[0].DateNorm != "2026-09-10" || entries[0].HitCount != 1 {
		t.Fatalf("条目元数据不符: %+v", entries[0])
	}
	if entries[0].Tags != "wontfix" {
		t.Fatalf("条目标签应透传 wontfix: %+v", entries[0])
	}
	if body, ok, err := s.GetBody(res.EntryID); err != nil || !ok || body != wantBody {
		t.Fatalf("content 正文不符: ok=%v err=%v", ok, err)
	}
	// FTS 命中新条目。
	hits, err := s.SearchLike(KindLesson, "%"+EscapeLike("未读先写")+"%")
	if err != nil || len(hits) != 1 || hits[0].Ref != "3" {
		t.Fatalf("FTS 命中失败: %+v err=%v", hits, err)
	}
	// changelog 尾行=add（lesson #3）。
	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	last := events[len(events)-1]
	if last.Op != OpAdd || last.Payload.Ref != "3" || last.Payload.Kind != KindLesson {
		t.Fatalf("changelog 尾行不符: %+v", last)
	}
	if last.Payload.Tags != "wontfix" {
		t.Fatalf("changelog 应携带标签 wontfix: %+v", last.Payload)
	}
	// 状态翻转+留痕；下一次取号递增。
	c, _, err := s.GetCandidate(id)
	if err != nil || c.Status != CandStatusPromoted || c.Note != "证据：sess_a+not-read-yet" {
		t.Fatalf("candidate 终态不符: %+v err=%v", c, err)
	}
	if ref, err := s.NextLessonRef(); err != nil || ref != "4" {
		t.Fatalf("编号应递增到 4: %s %v", ref, err)
	}
}

// TestPromoteCandidateAtomic：单事务语义——事务内 candidate 状态翻转失败
// 时，同事务的取号与 entry 插入必须一并回滚（防"lesson 已入库而 candidate
// 仍 candidate"中间态：重试同 id 会再取新 ref 造成重复条目）。注入方式：
// BEFORE UPDATE ON candidate 触发器 RAISE(ABORT)（前置 GetCandidate 只读
// 不受影响，精准命中事务内状态翻转步）；移除后重试应成功且编号不被失败
// 事务跳占。局限：content 库与 changelog 本就在提交后写（与 AddEntry 同款
// 顺序），该窗口不在本用例覆盖范围。
func TestPromoteCandidateAtomic(t *testing.T) {
	s := newDecisionStore(t)
	id := seedDecisionCandidate(t, s, "sig-atomic")
	now := time.Date(2026, 9, 11, 11, 0, 0, 0, time.Local)
	baseEvents, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.index.Exec(`CREATE TRIGGER fail_cand_update BEFORE UPDATE ON candidate
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatalf("注失败触发器: %v", err)
	}
	if _, perr := s.PromoteCandidate(PromoteInput{
		ID: id, Shard: "zcode", Summary: "原子性", RootCause: "r", Fix: "f", Now: now,
	}); perr == nil || !strings.Contains(perr.Error(), "injected") {
		t.Fatalf("状态翻转失败应传导为错误: %v", perr)
	}
	// entry 表无残留：取号仍是 3（失败事务未插条目、未占用编号）。
	if ref, err := s.NextLessonRef(); err != nil || ref != "3" {
		t.Fatalf("回滚后取号应仍为 3: %s %v", ref, err)
	}
	if events, _ := s.ReadEvents(); len(events) != len(baseEvents) {
		t.Fatalf("回滚后 changelog 应零追加: before=%d after=%d", len(baseEvents), len(events))
	}
	if c, _, err := s.GetCandidate(id); err != nil || c.Status != CandStatusCandidate {
		t.Fatalf("回滚后 candidate 状态应不动: %+v err=%v", c, err)
	}

	// 移除注入后重试成功：entry#3 / candidate=promoted / changelog 尾行 add
	// 三者一致，编号未被失败事务跳占。
	if _, err := s.index.Exec(`DROP TRIGGER fail_cand_update`); err != nil {
		t.Fatalf("移除触发器: %v", err)
	}
	res, err := s.PromoteCandidate(PromoteInput{
		ID: id, Shard: "zcode", Summary: "原子性", RootCause: "r", Fix: "f",
		Note: "重试成功", Now: now,
	})
	if err != nil {
		t.Fatalf("移除注入后 promote 应成功: %v", err)
	}
	if res.Ref != "3" {
		t.Fatalf("重试取号应为 3（失败事务未跳号）: %s", res.Ref)
	}
	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if last := events[len(events)-1]; last.Op != OpAdd || last.Payload.Ref != "3" {
		t.Fatalf("changelog 尾行应为 add #3: %+v", last)
	}
	if c, _, err := s.GetCandidate(id); err != nil || c.Status != CandStatusPromoted || c.Note != "重试成功" {
		t.Fatalf("重试后 candidate 应 promoted+留痕: %+v err=%v", c, err)
	}
}

// TestSetCandidateStatusNoteTxGuard：事务内状态翻转守卫（评审修复 5）——
// WHERE 附 status='candidate'，行已被并发决策翻转（非 candidate）时
// RowsAffected=0 → ErrNotCandidateState 冲突错误，事务整体回滚；正常
// candidate 行照常翻转。同时实证 modernc.org/sqlite 的 RowsAffected 语义
// （代码库首个消费点）。
func TestSetCandidateStatusNoteTxGuard(t *testing.T) {
	s := newDecisionStore(t)
	id := seedDecisionCandidate(t, s, "sig-txguard")

	// 正常路径：candidate → 翻转成功+留痕落库。
	tx, err := s.index.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := setCandidateStatusNoteTx(tx, id, CandStatusPromoted, "首个决策"); err != nil {
		tx.Rollback()
		t.Fatalf("candidate 行翻转应成功: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if c, _, err := s.GetCandidate(id); err != nil || c.Status != CandStatusPromoted || c.Note != "首个决策" {
		t.Fatalf("翻转终态不符: %+v err=%v", c, err)
	}

	// 守卫路径：行已非 candidate，UPDATE 匹配零行 → 冲突哨兵错误。
	tx2, err := s.index.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback()
	err = setCandidateStatusNoteTx(tx2, id, CandStatusPromoted, "后到决策")
	if !errors.Is(err, ErrNotCandidateState) {
		t.Fatalf("并发后到者应报 ErrNotCandidateState: %v", err)
	}
	if !strings.Contains(err.Error(), "并发决策") {
		t.Fatalf("冲突错误应指明并发语义: %v", err)
	}
}

// TestPromoteCandidateGuards：幂等守卫与校验失败零写入。
func TestPromoteCandidateGuards(t *testing.T) {
	s := newDecisionStore(t)
	now := time.Date(2026, 9, 11, 10, 0, 0, 0, time.Local)
	base, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}

	// id 不存在。
	if _, err := s.PromoteCandidate(PromoteInput{ID: 999, Now: now}); !errors.Is(err, ErrCandidateNotFound) {
		t.Fatalf("不存在 id 应 ErrCandidateNotFound: %v", err)
	}
	// 非 candidate 状态（dismissed）再 promote：幂等守卫。
	id := seedDecisionCandidate(t, s, "sig-guard")
	if err := s.SetCandidateStatus(id, CandStatusDismissed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PromoteCandidate(PromoteInput{ID: id, Now: now}); !errors.Is(err, ErrNotCandidateState) {
		t.Fatalf("dismissed 再 promote 应 ErrNotCandidateState: %v", err)
	}
	// kind 守卫（评审修复 4）：knowledge 候选走 lesson promote → ErrInput。
	if _, err := s.InsertKnowledgeCandidate(KnowledgeInput{
		Title: "t", Shard: "域", Aliases: "a,b", Summary: "s",
		Body: strings.Repeat("字", 220) + "\n```go\nx\n```\n",
	}, "2026-09-19T00:00:00Z"); err != nil {
		t.Fatalf("插 knowledge 候选: %v", err)
	}
	kc, kok, err := s.GetCandidateBySignature("knowledge:域:t")
	if err != nil || !kok {
		t.Fatalf("查 knowledge 候选: ok=%v err=%v", kok, err)
	}
	if _, err := s.PromoteCandidate(PromoteInput{
		ID: kc.ID, Shard: "zcode", Summary: "s", RootCause: "r", Fix: "f", Now: now,
	}); !errors.Is(err, ErrInput) {
		t.Fatalf("knowledge 候选走 promote 应 ErrInput: %v", err)
	}

	// 校验失败矩阵（shard/必填/换行/日期）→ ErrInput，库零写入。
	id2 := seedDecisionCandidate(t, s, "sig-valid")
	valid := PromoteInput{ID: id2, Shard: "zcode", Summary: "s", RootCause: "r", Fix: "f", Now: now}
	bad := []PromoteInput{
		{ID: id2, Shard: "nope", Summary: "s", RootCause: "r", Fix: "f", Now: now},
		{ID: id2, Shard: "zcode", Summary: "", RootCause: "r", Fix: "f", Now: now},
		{ID: id2, Shard: "zcode", Summary: "a\nb", RootCause: "r", Fix: "f", Now: now},
		{ID: id2, Shard: "zcode", Summary: "s", RootCause: "r", Fix: "f", Date: "99-99", Now: now},
		{ID: id2, Shard: "zcode", Summary: "s", RootCause: "r", Fix: "f", Tags: "自由文字", Now: now},
	}
	for i, in := range bad {
		if _, err := s.PromoteCandidate(in); !errors.Is(err, ErrInput) {
			t.Fatalf("校验用例 %d 应 ErrInput: %v", i, err)
		}
	}
	// 非受控标签须 fail-closed 且错误文案指明「未知标签」，candidate 不动。
	if _, err := s.PromoteCandidate(PromoteInput{ID: id2, Shard: "zcode", Summary: "s",
		RootCause: "r", Fix: "f", Tags: "自由文字", Now: now}); !errors.Is(err, ErrInput) ||
		!strings.Contains(err.Error(), "未知标签") {
		t.Fatalf("未知标签应 ErrInput 且含「未知标签」: %v", err)
	}
	if events, _ := s.ReadEvents(); len(events) != len(base) {
		t.Fatalf("校验失败 changelog 应零追加: before=%d after=%d", len(base), len(events))
	}
	if c, _, err := s.GetCandidate(id2); err != nil || c.Status != CandStatusCandidate {
		t.Fatalf("校验失败状态不动: %+v err=%v", c, err)
	}

	// 日期缺省=Now 当天。
	res, err := s.PromoteCandidate(valid)
	if err != nil {
		t.Fatalf("合法输入应成功: %v", err)
	}
	if res.DateRaw != "2026-09-11" {
		t.Fatalf("缺省日期应为 Now 当天: %s", res.DateRaw)
	}
}

func TestRejectCandidate(t *testing.T) {
	s := newDecisionStore(t)
	id := seedDecisionCandidate(t, s, "sig-reject")

	if err := s.RejectCandidate(id, "误聚类：sess_a 与既有教训 #2 重复"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	c, _, err := s.GetCandidate(id)
	if err != nil || c.Status != CandStatusRejected || c.Note != "误聚类：sess_a 与既有教训 #2 重复" {
		t.Fatalf("reject 终态不符: %+v err=%v", c, err)
	}
	// 幂等守卫：重复拒绝报错（防后到决策覆盖留痕）。
	if err := s.RejectCandidate(id, "再来一次"); !errors.Is(err, ErrNotCandidateState) {
		t.Fatalf("重复 reject 应 ErrNotCandidateState: %v", err)
	}
	if c, _, _ := s.GetCandidate(id); c.Note != "误聚类：sess_a 与既有教训 #2 重复" {
		t.Fatalf("重复 reject 不得覆盖留痕: %q", c.Note)
	}
	// 理由必填+禁换行。
	id2 := seedDecisionCandidate(t, s, "sig-reject2")
	if err := s.RejectCandidate(id2, "  "); !errors.Is(err, ErrInput) {
		t.Fatalf("空 reason 应 ErrInput: %v", err)
	}
	if err := s.RejectCandidate(id2, "第一行\n第二行"); !errors.Is(err, ErrInput) {
		t.Fatalf("换行 reason 应 ErrInput: %v", err)
	}
	// 不存在 id。
	if err := s.RejectCandidate(999, "x"); !errors.Is(err, ErrCandidateNotFound) {
		t.Fatalf("不存在 id 应 ErrCandidateNotFound: %v", err)
	}
}

// TestCandidateNoteMigration：旧版 zkb-index.db（candidate 无 note 列）
// 经 Open 幂等补列，历史行 note 取默认空串。
func TestCandidateNoteMigration(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileIndex)))
	if err != nil {
		t.Fatal(err)
	}
	old := []string{
		`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`,
		`INSERT INTO meta(key, value) VALUES ('schema_version', '1')`,
		`CREATE TABLE usage_snapshot(
			date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
			tok_in INTEGER, tok_out INTEGER, cache_read INTEGER,
			cache_write INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0,
			phantom INTEGER DEFAULT 0, PRIMARY KEY(date, session_id, model))`,
		`CREATE TABLE candidate(
			id INTEGER PRIMARY KEY, source_session TEXT, signature TEXT NOT NULL,
			draft TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'candidate', created TEXT NOT NULL)`,
		`INSERT INTO candidate(source_session, signature, draft, status, created)
			VALUES('sess_old', 'sig-old', '{}', 'candidate', '2026-09-01')`,
	}
	for _, q := range old {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建旧库: %v", err)
		}
	}
	db.Close()

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open 旧库应迁移成功: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	c, ok, err := s.GetCandidate(1)
	if err != nil || !ok || c.Note != "" || c.Signature != "sig-old" {
		t.Fatalf("迁移后旧行可读（note 默认空）: %+v ok=%v err=%v", c, ok, err)
	}
	if err := s.SetCandidateStatusNote(1, CandStatusRejected, "旧数据补审"); err != nil {
		t.Fatalf("迁移后可写留痕: %v", err)
	}
	if c, _, _ := s.GetCandidate(1); c.Status != CandStatusRejected || c.Note != "旧数据补审" {
		t.Fatalf("留痕写入不符: %+v", c)
	}
	// 二次 Open 幂等（列已存在零 ALTER，不报错）。
	s.Close()
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("二次 Open 应幂等: %v", err)
	}
	t.Cleanup(func() { s2.Close() })
	if c, _ := s2.ListCandidates(CandStatusRejected); len(c) != 1 || c[0].Note != "旧数据补审" {
		t.Fatalf("二次 Open 后留痕仍在: %+v", c)
	}
}

// TestEscapePipesRoundtrip 防御性断言（竖线转义单源）。
func TestEscapePipesRoundtrip(t *testing.T) {
	if got := EscapePipes("a|b||c"); got != `a\|b\|\|c` {
		t.Fatalf("EscapePipes=%q", got)
	}
	if strings.Contains(EscapePipes(""), "|") {
		t.Fatal("空串不得引入竖线")
	}
}
