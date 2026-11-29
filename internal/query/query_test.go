package query

import (
	"strings"
	"testing"

	"zb/internal/store"
)

func seedQueryStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seed := []store.Payload{
		{Kind: store.KindLesson, Shard: "experiment", Ref: "1", Title: "示例条目一", HitCount: 2,
			Body: "1 | 08-24 | 示例条目一 | 根因`x`\"y\" | 模式🚀 \\| pipe"},
		{Kind: store.KindLesson, Shard: "toolchain", Ref: "2", Title: "MSYS 路径改写与正则语义冲突", HitCount: 1,
			Body: "2 | 08-25 | MSYS 路径改写与正则语义冲突 | 根因 | 模式"},
		{Kind: store.KindLesson, Shard: "general", Ref: "3", Title: "普通条目", HitCount: 0,
			Body: "3 | 08-26 | 普通条目 | 根因 | 模式"},
		{Kind: store.KindKnowledge, Shard: "示例领域", Ref: "kb-示例", Title: "示例条目二",
			Summary: "示例摘要", Aliases: "demo, 示例别名, sample", HitCount: 0,
			Body: "# 示例条目二\n\naliases: demo, 示例别名, sample\n"},
	}
	for i, p := range seed {
		op, _, err := s.PutEntry(p)
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	return s
}

func runQuery(t *testing.T, s *store.Store, kind, q string, full bool) string {
	t.Helper()
	var b strings.Builder
	if err := Run(s, kind, q, full, 0, &b); err != nil {
		t.Fatalf("Run(%s,%q): %v", kind, q, err)
	}
	return b.String()
}

func TestQueryChinese2RuneLike(t *testing.T) {
	s := seedQueryStore(t)
	out := runQuery(t, s, store.KindLesson, "示例", false) // 2 rune → LIKE 路径
	if !strings.Contains(out, "ref=1") || strings.Contains(out, "ref=3") {
		t.Errorf("2 字中文 LIKE 命中异常:\n%s", out)
	}
	if !strings.Contains(out, "根因`x`\"y\"") || !strings.Contains(out, "模式🚀 \\| pipe") {
		t.Errorf("lesson 根因/正确模式展开异常（特殊符号）:\n%s", out)
	}
}

func TestQueryChinese3RuneMatch(t *testing.T) {
	s := seedQueryStore(t)
	out := runQuery(t, s, store.KindLesson, "示例条目", false) // 4 rune → FTS trigram MATCH
	if !strings.Contains(out, "共 1 条命中") || !strings.Contains(out, "ref=1") {
		t.Errorf("trigram MATCH 命中异常:\n%s", out)
	}
}

func TestQueryEnglish(t *testing.T) {
	s := seedQueryStore(t)
	out := runQuery(t, s, store.KindLesson, "MSYS", false) // 4 字符 → MATCH
	if !strings.Contains(out, "ref=2") {
		t.Errorf("英文 MATCH 命中异常:\n%s", out)
	}
	// 英文 2 字符 → LIKE 路径（aliases 命中 knowledge）。
	out = runQuery(t, s, store.KindKnowledge, "sam", false)
	if !strings.Contains(out, "kb-示例") {
		t.Errorf("knowledge 别名 LIKE 命中异常:\n%s", out)
	}
}

func TestQueryKindFilter(t *testing.T) {
	s := seedQueryStore(t)
	// "示例" 同时存在于 lesson#1 与 knowledge kb-示例；kind 过滤必须隔离。
	out := runQuery(t, s, store.KindKnowledge, "示例", false)
	if !strings.Contains(out, "kb-示例") || strings.Contains(out, "ref=1") {
		t.Errorf("kind 过滤失效:\n%s", out)
	}
	if !strings.Contains(out, "摘要: 示例摘要") {
		t.Errorf("knowledge summary 展示异常:\n%s", out)
	}
}

func TestQueryEmptyResult(t *testing.T) {
	s := seedQueryStore(t)
	out := runQuery(t, s, store.KindLesson, "绝不存在的词组", false)
	if !strings.Contains(out, "共 0 条命中") {
		t.Errorf("空结果输出异常:\n%s", out)
	}
}

func TestQueryKnowledgeFull(t *testing.T) {
	s := seedQueryStore(t)
	out := runQuery(t, s, store.KindKnowledge, "demo", true)
	if !strings.Contains(out, "---- 全文 ----") || !strings.Contains(out, "# 示例条目二") {
		t.Errorf("--full 全文输出异常:\n%s", out)
	}
}

// TestQueryOutputContainsHandle：输出行带 handle=（entry_id 最短唯一后缀），
// 且该 handle 可被 store.ResolveHandle 解析回同一条目（展示与寻址同口径）。
func TestQueryOutputContainsHandle(t *testing.T) {
	s := seedQueryStore(t)
	m, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	es, err := s.ListShard("experiment")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 {
		t.Fatalf("experiment 应 1 条，得 %d", len(es))
	}
	e := es[0]
	out := runQuery(t, s, store.KindLesson, "示例", false)
	if !strings.Contains(out, "handle="+m[e.EntryID]) || !strings.Contains(out, "entry_id="+e.EntryID) {
		t.Fatalf("输出应含 handle=%s 与 entry_id=%s:\n%s", m[e.EntryID], e.EntryID, out)
	}
	if got, err := s.ResolveHandle(m[e.EntryID]); err != nil || got.EntryID != e.EntryID {
		t.Fatalf("handle 应解析回同条: %+v %v", got, err)
	}
}
