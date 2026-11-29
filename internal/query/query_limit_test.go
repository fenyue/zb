// query_limit_test.go：CLI zb query 的 limit 语义（T6 提案 4 收尾）——
// 缺省 20、超上限钳 100、负数回默认、宽命中截断+提示行（对齐 mcp 面形态）。
package query

import (
	"fmt"
	"strings"
	"testing"

	"zb/internal/store"
)

// seedLimitStore 灌 n 条同词可命中的 knowledge 条目（title 均含「limit测试」，
// ≥3 rune 查询走 FTS MATCH 路径）。
func seedLimitStore(t *testing.T, n int) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for i := 1; i <= n; i++ {
		p := store.Payload{
			Kind: store.KindKnowledge, Shard: "示例领域",
			Ref:     fmt.Sprintf("kb-%03d", i),
			Title:   fmt.Sprintf("limit测试条目%03d", i),
			Summary: "limit 断言种子",
			Body:    fmt.Sprintf("# limit测试条目%03d\n\n适用条件与结论。\n", i),
		}
		if op, _, err := s.PutEntry(p); err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	return s
}

func runQueryLimit(t *testing.T, s *store.Store, q string, limit int) string {
	t.Helper()
	var b strings.Builder
	if err := Run(s, store.KindKnowledge, q, false, limit, &b); err != nil {
		t.Fatalf("Run(%q, limit=%d): %v", q, limit, err)
	}
	return b.String()
}

// countEntryRows 数输出条目行（条目行以 "\n[" 起始；首行「共 N 条命中」
// 与缩进的摘要/全文行均不含该形态）。
func countEntryRows(out string) int {
	return strings.Count(out, "\n[")
}

// TestQueryLimitDefaultTruncatesAt20：缺省（limit=0）恰 20 条+超限提示行，
// 首行仍报全量命中数。
func TestQueryLimitDefaultTruncatesAt20(t *testing.T) {
	s := seedLimitStore(t, 25)
	out := runQueryLimit(t, s, "limit测试", 0)
	if !strings.Contains(out, "共 25 条命中") {
		t.Errorf("首行应报全量命中 25:\n%s", out)
	}
	if n := countEntryRows(out); n != DefaultQueryLimit {
		t.Errorf("缺省应恰 %d 条目行，实得 %d:\n%s", DefaultQueryLimit, n, out)
	}
	if !strings.Contains(out, "提示：命中共 25 条，已按相关性取前 20 条") {
		t.Errorf("缺超限提示行:\n%s", out)
	}
}

// TestQueryLimitClampOver100：显式传 >100 钳到 100。
func TestQueryLimitClampOver100(t *testing.T) {
	s := seedLimitStore(t, 110)
	out := runQueryLimit(t, s, "limit测试", 150)
	if n := countEntryRows(out); n != MaxQueryLimit {
		t.Errorf("limit=150 应钳到 %d 条目行，实得 %d", MaxQueryLimit, n)
	}
	if !strings.Contains(out, "提示：命中共 110 条，已按相关性取前 100 条") {
		t.Errorf("缺超限提示行:\n%s", out)
	}
}

// TestQueryLimitNegativeBackToDefault：显式负数按 0 处理（回默认 20），
// 与 mcp clampLimit 语义一致。
func TestQueryLimitNegativeBackToDefault(t *testing.T) {
	s := seedLimitStore(t, 25)
	out := runQueryLimit(t, s, "limit测试", -5)
	if n := countEntryRows(out); n != DefaultQueryLimit {
		t.Errorf("负数应回默认 %d 条目行，实得 %d", DefaultQueryLimit, n)
	}
	if !strings.Contains(out, "已按相关性取前 20 条") {
		t.Errorf("缺超限提示行:\n%s", out)
	}
}

// TestQueryLimitNoTruncateWithin：limit 在命中数之内不截断、无提示行。
func TestQueryLimitNoTruncateWithin(t *testing.T) {
	s := seedLimitStore(t, 25)
	out := runQueryLimit(t, s, "limit测试", MaxQueryLimit)
	if n := countEntryRows(out); n != 25 {
		t.Errorf("limit=100 应 25 条全出，实得 %d", n)
	}
	if strings.Contains(out, "提示：命中共") {
		t.Errorf("未截断不应有提示行:\n%s", out)
	}
}
