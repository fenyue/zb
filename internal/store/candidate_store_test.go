package store

import (
	"encoding/json"
	"testing"
	"time"
)

// TestNextLessonRef 复刻 lessons.py next_id_all：全库 ref 首数字最大值+1
// （复合编号 "19/20" 取首数字 19；knowledge ref 不参与）。
func TestNextLessonRef(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 空库 → 1。
	if got, want := mustRef(t, s), "1"; got != want {
		t.Fatalf("空库 ref=%q want %q", got, want)
	}
	seed := []Payload{
		{Kind: KindLesson, Shard: "experiment", Ref: "5", Title: "a", Body: "5 | 08-24 | a | r | f"},
		{Kind: KindLesson, Shard: "toolchain", Ref: "19/20", Title: "b", Body: "19/20 | 08-24 | b | r | f"},
		{Kind: KindLesson, Shard: "general", Ref: "169", Title: "c", Body: "169 | 09-07 | c | r | f"},
		{Kind: KindKnowledge, Shard: "域", Ref: "kb-9999", Title: "k", Body: "正文"},
	}
	for _, p := range seed {
		if op, _, err := s.PutEntry(p); err != nil || op != OpAdd {
			t.Fatalf("PutEntry %s: op=%s err=%v", p.Ref, op, err)
		}
	}
	if got, want := mustRef(t, s), "170"; got != want {
		t.Fatalf("max(5,19,169)+1=%q want %q（knowledge ref 不参与）", got, want)
	}
}

func mustRef(t *testing.T, s *Store) string {
	t.Helper()
	ref, err := s.NextLessonRef()
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// TestCandidateDraftLessonJSONShape：lesson 候选 draft 的 JSON 形态字节级
// 固化（评审修复轮 P2）。knowledge 通道扩的六字段全 omitempty——lesson
// 候选（无 knowledge 字段）序列化必须与既有形态逐字节一致：analyze upsert
// 以 draft 原文做幂等比对，未来有人删掉任一 omitempty（或新增非 omitempty
// 字段）会静默改变序列化输出，同签名候选被误判为 draft 变化触发无谓 upsert。
func TestCandidateDraftLessonJSONShape(t *testing.T) {
	d := CandidateDraft{
		Representative: "err A", Sessions: []string{"s1"}, Count: 3,
		FirstSeen: "2026-09-09", LastSeen: "2026-09-09", SuggestedShard: "zcode",
		WindowCounts: map[string]int{"2026-09-09~2026-09-09": 3},
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	// 键序=结构体字段序（encoding/json 确定）；kind/title/shard/aliases/
	// summary/body 六键 omitempty 全省略——出现在输出里即形态漂移。
	const want = `{"representative":"err A","sessions":["s1"],"count":3,` +
		`"first_seen":"2026-09-09","last_seen":"2026-09-09","suggested_shard":"zcode",` +
		`"window_counts":{"2026-09-09~2026-09-09":3}}`
	if string(b) != want {
		t.Fatalf("lesson draft JSON 形态漂移（analyze upsert 幂等比对依赖逐字节稳定）:\n got=%s\nwant=%s", b, want)
	}
}

// TestCandidateCRUD：插入→按签名点查→更新 draft（状态不动）→状态翻转→
// 按状态列举；promoted 的 candidate 更新 draft 后状态保持 promoted。
func TestCandidateCRUD(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	draft := CandidateDraft{
		Representative: "err A", Sessions: []string{"s1"}, Count: 3,
		FirstSeen: "2026-09-09", LastSeen: "2026-09-09", SuggestedShard: "zcode",
		WindowCounts: map[string]int{"2026-09-09~2026-09-09": 3},
	}
	dj, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.InsertCandidate(Candidate{
		SourceSession: "s1", Signature: "sig-a", Draft: string(dj),
		Created: time.Now().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}

	got, ok, err := s.GetCandidateBySignature("sig-a")
	if err != nil || !ok {
		t.Fatalf("按签名点查: ok=%v err=%v", ok, err)
	}
	if got.ID != id || got.Status != CandStatusCandidate {
		t.Errorf("插入后=%+v", got)
	}

	// 更新 draft：状态/created 不动。
	draft2 := draft
	draft2.Count = 6
	draft2.WindowCounts["2026-09-10~2026-09-10"] = 3
	dj2, _ := json.Marshal(draft2)
	if err := s.UpdateCandidateDraft(id, "s1", string(dj2)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCandidateStatus(id, CandStatusPromoted); err != nil {
		t.Fatal(err)
	}
	got, ok, err = s.GetCandidate(id)
	if err != nil || !ok {
		t.Fatalf("按 id 点查: ok=%v err=%v", ok, err)
	}
	if got.Status != CandStatusPromoted {
		t.Errorf("状态=%q want promoted", got.Status)
	}
	var d CandidateDraft
	if err := json.Unmarshal([]byte(got.Draft), &d); err != nil {
		t.Fatal(err)
	}
	if d.Count != 6 || len(d.WindowCounts) != 2 {
		t.Errorf("更新后 draft=%+v", d)
	}

	// 列举过滤。
	s.InsertCandidate(Candidate{SourceSession: "s2", Signature: "sig-b", Draft: "{}",
		Created: time.Now().Format(time.RFC3339)})
	for status, want := range map[string]int{"": 2, CandStatusCandidate: 1, CandStatusPromoted: 1} {
		cands, err := s.ListCandidates(status)
		if err != nil {
			t.Fatal(err)
		}
		if len(cands) != want {
			t.Errorf("ListCandidates(%q)=%d want %d", status, len(cands), want)
		}
	}

	// 缺失点查 ok=false。
	if _, ok, err := s.GetCandidateBySignature("nope"); err != nil || ok {
		t.Errorf("缺失签名应 ok=false: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.GetCandidate(999); err != nil || ok {
		t.Errorf("缺失 id 应 ok=false: ok=%v err=%v", ok, err)
	}
}
