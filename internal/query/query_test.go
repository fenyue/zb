package query

import (
	"fmt"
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

// TestQueryMultiTokenAND：多词按 AND 命中（不要求词在原文中连续）；
// 含不存在词时 0 命中；全短词多词走 LIKE 种子 + Go 侧过滤。
func TestQueryMultiTokenAND(t *testing.T) {
	s := seedQueryStore(t)
	out := runQuery(t, s, store.KindLesson, "条目 示例", false) // 全短词 → LIKE 种子 + AND 过滤
	if !strings.Contains(out, "共 1 条命中") || !strings.Contains(out, "ref=1") {
		t.Errorf("全短词多词应 AND 命中 ref=1:\n%s", out)
	}
	out = runQuery(t, s, store.KindLesson, "示例条 一", false) // FTS 种子 + 短词过滤
	if !strings.Contains(out, "共 1 条命中") || !strings.Contains(out, "ref=1") {
		t.Errorf("FTS 种子 + 短词过滤应命中 ref=1:\n%s", out)
	}
	out = runQuery(t, s, store.KindLesson, "示例 不存在词", false)
	if !strings.Contains(out, "共 0 条命中") {
		t.Errorf("含不存在词应 0 命中:\n%s", out)
	}
}

// seedHandleStore 用固定 entry_id 覆盖显式/纯 hex 句柄与 kind 隔离
// （随机 entry_id 的 canonical handle 不可预知，断言不便）。
func seedHandleStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seed := []store.Payload{
		{Kind: store.KindLesson, Shard: "general", Ref: "1", EntryID: "zb_h_1_ce1e",
			Title: "句柄命中条目", Body: "1 | 09-10 | 句柄命中条目 | 根因 | 模式"},
		{Kind: store.KindKnowledge, Shard: "kb", Ref: "kb-1", EntryID: "zb_h_2_ab12",
			Title: "知识条目", Body: "# 知识条目\n"},
	}
	for i, p := range seed {
		op, _, err := s.PutEntry(p)
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	return s
}

// TestQueryHandleToken：显式 #handle 与无 # 纯 hex 均精确命中；handle 按
// kind 隔离（lesson 句柄查 knowledge 必须 0 条）。
func TestQueryHandleToken(t *testing.T) {
	s := seedHandleStore(t)
	out := runQuery(t, s, store.KindLesson, "#ce1e", false)
	if !strings.Contains(out, "共 1 条命中") || !strings.Contains(out, "entry_id=zb_h_1_ce1e") {
		t.Errorf("显式 #handle 应精确命中 lesson:\n%s", out)
	}
	out = runQuery(t, s, store.KindLesson, "ce1e", false) // 无 # 纯 hex 同口径
	if !strings.Contains(out, "共 1 条命中") || !strings.Contains(out, "entry_id=zb_h_1_ce1e") {
		t.Errorf("纯 hex handle 应命中:\n%s", out)
	}
	out = runQuery(t, s, store.KindKnowledge, "#ce1e", false)
	if !strings.Contains(out, "共 0 条命中") {
		t.Errorf("lesson 句柄查 knowledge 应 kind 隔离为 0:\n%s", out)
	}
	out = runQuery(t, s, store.KindKnowledge, "#ab12", false)
	if !strings.Contains(out, "共 1 条命中") || !strings.Contains(out, "entry_id=zb_h_2_ab12") {
		t.Errorf("knowledge 自身句柄应命中:\n%s", out)
	}
}

// TestQueryExplicitHandleNotFound：显式 #handle 无匹配必须 fail-closed 报
// 可读错误（不回退普通分词搜索）。
func TestQueryExplicitHandleNotFound(t *testing.T) {
	s := seedHandleStore(t)
	var b strings.Builder
	err := Run(s, store.KindLesson, "#"+strings.Repeat("f", 40), false, 0, &b)
	if err == nil || !strings.Contains(err.Error(), "无匹配") {
		t.Fatalf("显式 #handle 无匹配应报错: err=%v out=%q", err, b.String())
	}
}

// TestSearchTopMultiTokenTruncates：多词 SearchTop 用宽窗口种子取候选 →
// AND 过滤 → 截 limit；精确命中总数由 Search 给出。
func TestSearchTopMultiTokenTruncates(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("zb_top_%d_%04x", i, i)
		op, _, err := s.PutEntry(store.Payload{
			Kind: store.KindLesson, Shard: "general", Ref: fmt.Sprintf("%d", i), EntryID: id,
			Title: "多词种子 截断样本", Body: fmt.Sprintf("%d | 09-10 | 多词种子 截断样本 | r | f", i),
		})
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	all, err := Search(s, store.KindLesson, "多词种子 截断样本")
	if err != nil || len(all) != 5 {
		t.Fatalf("Search 应 5 条: n=%d err=%v", len(all), err)
	}
	top, err := SearchTop(s, store.KindLesson, "多词种子 截断样本", 2)
	if err != nil || len(top) != 2 {
		t.Fatalf("SearchTop limit=2 应 2 条: n=%d err=%v", len(top), err)
	}
	for _, e := range top {
		if e.Kind != store.KindLesson {
			t.Fatalf("SearchTop 混入非 lesson: %+v", e)
		}
	}
}
