// knowledge_channel_test.go：知识入库通道共用写通道（校验器/kb-<n> 取号/
// 候选挂起/直入/采纳入库）的契约测试：详细度门槛矩阵、取号连续性与
// lesson 编号互不干扰、kind 迁移幂等、采纳全链（entry+changelog+状态翻转）、
// 幂等守卫与事务原子回滚（触发器注入，口径对齐 TestPromoteCandidateAtomic）。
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

// validKnowledgeBody 构造过门槛的正文（>200 rune + 代码围栏 + ## 小节）。
func validKnowledgeBody() string {
	return "# 示例条目二\n\n" + strings.Repeat("适用条件与结论说明。", 30) +
		"\n\n## 示例\n\n```go\nfmt.Println(\"验证输出\")\n```\n"
}

func TestValidateKnowledgeInput(t *testing.T) {
	ok := KnowledgeInput{Title: "标题", Shard: "示例领域", Aliases: "示例,demo",
		Summary: "一句话摘要", Body: validKnowledgeBody()}
	if err := ValidateKnowledgeInput(ok); err != nil {
		t.Fatalf("合格输入应通过: %v", err)
	}
	// 四字段逐项缺失 + 短正文 + 无示例结构，聚合报错含全部缺项。
	bad := KnowledgeInput{Title: "  ", Shard: "", Aliases: "", Summary: "", Body: "短"}
	err := ValidateKnowledgeInput(bad)
	if !errors.Is(err, ErrInput) {
		t.Fatalf("应 ErrInput: %v", err)
	}
	for _, want := range []string{"title", "shard", "aliases", "summary", "body 过短", "缺示例结构"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误文案缺 %q: %v", want, err)
		}
	}
	// 短正文但结构在 → 仍拒（两条件须同时满足）。
	short := ok
	short.Body = "## 小节\n```go\nx\n```\n"
	if err := ValidateKnowledgeInput(short); !errors.Is(err, ErrInput) || !strings.Contains(err.Error(), "body 过短") {
		t.Fatalf("短正文应拒: %v", err)
	}
	// 够长但无围栏无小节 → 拒；只含围栏（无小节）/只含小节（无围栏）均过。
	noStruct := ok
	noStruct.Body = strings.Repeat("纯文字说明。", 30)
	if err := ValidateKnowledgeInput(noStruct); !errors.Is(err, ErrInput) || !strings.Contains(err.Error(), "缺示例结构") {
		t.Fatalf("无结构应拒: %v", err)
	}
	fenceOnly := ok
	fenceOnly.Body = strings.Repeat("纯文字说明。", 34) + "\n```\ncode\n```\n"
	if err := ValidateKnowledgeInput(fenceOnly); err != nil {
		t.Fatalf("仅围栏应过: %v", err)
	}
	sectOnly := ok
	sectOnly.Body = strings.Repeat("纯文字说明。", 34) + "\n## 验证\n文字\n"
	if err := ValidateKnowledgeInput(sectOnly); err != nil {
		t.Fatalf("仅小节应过: %v", err)
	}
}

// TestNextKnowledgeRef：kb-<n> 数值序取号；非数值形态（kb-示例）与 lesson
// 编号不参与；空 knowledge 集→kb-1。
func TestNextKnowledgeRef(t *testing.T) {
	s := newDecisionStore(t) // 含 lesson ref 1/2——不得影响 knowledge 取号
	if ref, err := s.NextKnowledgeRef(); err != nil || ref != "kb-1" {
		t.Fatalf("空集应 kb-1: %s %v", ref, err)
	}
	for _, p := range []Payload{
		{Kind: KindKnowledge, Shard: "d1", Ref: "kb-1", Title: "一", Body: "b1"},
		{Kind: KindKnowledge, Shard: "d1", Ref: "kb-3", Title: "三", Body: "b3"},
		{Kind: KindKnowledge, Shard: "d2", Ref: "kb-示例", Title: "命名式", Body: "b4"},
	} {
		if _, _, err := s.PutEntry(p); err != nil {
			t.Fatalf("灌条目 %s: %v", p.Ref, err)
		}
	}
	if ref, err := s.NextKnowledgeRef(); err != nil || ref != "kb-4" {
		t.Fatalf("应 kb-4（跳过 kb-示例）: %s %v", ref, err)
	}
}

// TestKnowledgePendingApproveChain：审批模式全链——挂起候选（kind/draft
// 材料）→采纳（自动取号入库+状态翻转+changelog）→重复采纳幂等守卫→
// lesson 候选误走 knowledge 采纳显式拒绝。
func TestKnowledgePendingApproveChain(t *testing.T) {
	s := newDecisionStore(t)
	baseEvents, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	in := KnowledgeInput{Title: "示例条目二", Shard: "示例领域",
		Aliases: "示例,demo", Summary: "示例摘要", Body: validKnowledgeBody()}
	id, err := s.InsertKnowledgeCandidate(in, "2026-09-19T10:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	c, ok, err := s.GetCandidate(id)
	if err != nil || !ok {
		t.Fatalf("候选可读: ok=%v err=%v", ok, err)
	}
	if c.Kind != KindKnowledge || c.Status != CandStatusCandidate || c.SourceSession != "manual" {
		t.Fatalf("候选 kind/status/source 不符: %+v", c)
	}
	var d CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		t.Fatal(err)
	}
	if d.Kind != KindKnowledge || d.Title != in.Title || d.Shard != in.Shard ||
		d.Aliases != in.Aliases || d.Summary != in.Summary || d.Body != in.Body {
		t.Fatalf("draft 材料包不符: %+v", d)
	}
	// 挂起零写入 entry。
	if entries, _ := s.ListEntries(KindKnowledge); len(entries) != 0 {
		t.Fatalf("挂起候选不得写 entry: %d", len(entries))
	}

	res, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: id, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ref != "kb-1" || res.Shard != in.Shard || res.Title != in.Title {
		t.Fatalf("采纳结果不符: %+v", res)
	}
	entries, err := s.ListEntries(KindKnowledge)
	if err != nil || len(entries) != 1 || entries[0].Ref != "kb-1" || entries[0].Aliases != in.Aliases {
		t.Fatalf("入库条目不符: %+v err=%v", entries, err)
	}
	events, _ := s.ReadEvents()
	if len(events) != len(baseEvents)+1 {
		t.Fatalf("changelog 应追加 1 条: before=%d after=%d", len(baseEvents), len(events))
	}
	last := events[len(events)-1]
	if last.Op != OpAdd || last.Payload.Kind != KindKnowledge || last.Payload.Ref != "kb-1" {
		t.Fatalf("changelog 尾行不符: %+v", last)
	}
	if c, _, _ = s.GetCandidate(id); c.Status != CandStatusPromoted || c.Note == "" {
		t.Fatalf("采纳后状态+留痕不符: %+v", c)
	}

	// 幂等守卫：重复采纳报 ErrNotCandidateState，零重复入库。
	if _, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: id}); !errors.Is(err, ErrNotCandidateState) {
		t.Fatalf("重复采纳应 ErrNotCandidateState: %v", err)
	}
	if entries, _ = s.ListEntries(KindKnowledge); len(entries) != 1 {
		t.Fatalf("重复采纳不得重复入库: %d", len(entries))
	}
	// 不存在 id。
	if _, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: 999}); !errors.Is(err, ErrCandidateNotFound) {
		t.Fatalf("不存在 id 应 ErrCandidateNotFound: %v", err)
	}
	// lesson 候选误走 knowledge 采纳 → ErrInput。
	lid := seedDecisionCandidate(t, s, "sig-km")
	if _, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: lid}); !errors.Is(err, ErrInput) {
		t.Fatalf("lesson 候选应 ErrInput: %v", err)
	}

	// 可编辑覆盖：summary 覆盖+其余回落 → 入库取覆盖值；编辑后不合格（短
	// 正文）→ 拒且零副作用（状态不动、无新 entry）。
	in2 := KnowledgeInput{Title: "第二条知识", Shard: "任务与计划", Aliases: "计划,plan",
		Summary: "摘要二", Body: validKnowledgeBody()}
	id2, err := s.InsertKnowledgeCandidate(in2, "2026-09-19T11:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	res2, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: id2, Summary: "人审改写后的摘要"})
	if err != nil || res2.Ref != "kb-2" {
		t.Fatalf("覆盖采纳应成功且取号连续: %+v %v", res2, err)
	}
	if entries, _ = s.ListEntries(KindKnowledge); len(entries) != 2 || entries[1].Summary != "人审改写后的摘要" {
		t.Fatalf("覆盖值应落库: %+v", entries)
	}

	id3, err := s.InsertKnowledgeCandidate(in2, "2026-09-19T12:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: id3, Body: "太短"}); !errors.Is(err, ErrInput) {
		t.Fatalf("编辑后短正文应 ErrInput: %v", err)
	}
	if c3, _, _ := s.GetCandidate(id3); c3.Status != CandStatusCandidate {
		t.Fatalf("校验失败后状态应不动: %+v", c3)
	}
	if entries, _ = s.ListEntries(KindKnowledge); len(entries) != 2 {
		t.Fatalf("校验失败不得入库: %d", len(entries))
	}
}

// TestApproveKnowledgeAtomic：事务原子性（触发器注入，照抄
// TestPromoteCandidateAtomic）——状态翻转失败时取号与 entry 插入一并回滚，
// 编号不被失败事务跳占。
func TestApproveKnowledgeAtomic(t *testing.T) {
	s := newDecisionStore(t)
	in := KnowledgeInput{Title: "原子性验证", Shard: "示例领域", Aliases: "原子,atomic",
		Summary: "摘要", Body: validKnowledgeBody()}
	id, err := s.InsertKnowledgeCandidate(in, "2026-09-19T10:00:00+08:00")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.index.Exec(`CREATE TRIGGER fail_cand_update BEFORE UPDATE ON candidate
		BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatalf("注失败触发器: %v", err)
	}
	if _, perr := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: id}); perr == nil || !strings.Contains(perr.Error(), "injected") {
		t.Fatalf("状态翻转失败应传导为错误: %v", perr)
	}
	if ref, err := s.NextKnowledgeRef(); err != nil || ref != "kb-1" {
		t.Fatalf("回滚后取号应仍为 kb-1: %s %v", ref, err)
	}
	if entries, _ := s.ListEntries(KindKnowledge); len(entries) != 0 {
		t.Fatalf("回滚后 entry 零残留: %d", len(entries))
	}
	if c, _, err := s.GetCandidate(id); err != nil || c.Status != CandStatusCandidate {
		t.Fatalf("回滚后候选状态应不动: %+v err=%v", c, err)
	}
	if _, err := s.index.Exec(`DROP TRIGGER fail_cand_update`); err != nil {
		t.Fatal(err)
	}
	if res, err := s.ApproveKnowledgeCandidate(KnowledgeApproveInput{ID: id}); err != nil || res.Ref != "kb-1" {
		t.Fatalf("移除注入后采纳应成功且未跳号: %+v %v", res, err)
	}
}

// TestAddKnowledgeDirect：自动模式直入（取号+AddEntry 冲突语义）；校验
// 失败零写入。
func TestAddKnowledgeDirect(t *testing.T) {
	s := newDecisionStore(t)
	bad := KnowledgeInput{Title: "t", Shard: "s", Aliases: "a", Summary: "m", Body: "短"}
	if ref, _, err := s.AddKnowledgeDirect(bad); !errors.Is(err, ErrInput) || ref != "" {
		t.Fatalf("不合格输入应 ErrInput 零写入: %v %q", err, ref)
	}
	in := KnowledgeInput{Title: "直入知识", Shard: "工具链", Aliases: "工具,tool",
		Summary: "直入摘要", Body: validKnowledgeBody()}
	ref, entryID, err := s.AddKnowledgeDirect(in)
	if err != nil || ref != "kb-1" || entryID == "" {
		t.Fatalf("直入不符: ref=%s id=%s err=%v", ref, entryID, err)
	}
	if entries, _ := s.ListEntries(KindKnowledge); len(entries) != 1 || entries[0].Ref != "kb-1" {
		t.Fatalf("直入条目不符: %+v", entries)
	}
}

// TestCandidateKindMigration：旧版库（candidate 无 kind 列）经 Open 幂等补列
// （默认 lesson），重复 Open 不炸；kind 列对旧行的读取兜底。
func TestCandidateKindMigration(t *testing.T) {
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
			draft TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'candidate', created TEXT NOT NULL,
			note TEXT NOT NULL DEFAULT '')`,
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
	if err != nil || !ok || c.Kind != KindLesson {
		t.Fatalf("迁移后旧行 kind=lesson: %+v ok=%v err=%v", c, ok, err)
	}
	// 二次 Open 幂等（列已存在零 ALTER）。
	s.Close()
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("二次 Open 应幂等: %v", err)
	}
	t.Cleanup(func() { s2.Close() })
	if cands, err := s2.ListCandidates(""); err != nil || len(cands) != 1 || cands[0].Kind != KindLesson {
		t.Fatalf("二次 Open 后旧行仍可读: %+v err=%v", cands, err)
	}
}
