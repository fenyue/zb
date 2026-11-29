// env_inject_test.go：env 注入块——平台过滤（win 上下文不含仅 tag=mac 条目、
// 含 tag=any）、排序契约（hit desc/id asc）、独立预算 1500B 截断、BuildInjection
// 端到端块形态。
package inject

import (
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

func seedEnv(t *testing.T, s *store.Store, title, tags, summary string) string {
	t.Helper()
	_, id, err := s.PutEntry(store.Payload{
		Kind: store.KindEnv, Shard: "env", Ref: "env-" + title,
		Title: title, Summary: summary, Tags: tags, Body: "body of " + title,
	})
	if err != nil || id == "" {
		t.Fatalf("种 env %s: err=%v", title, err)
	}
	return id
}

// TestEnvEligiblePlatformFilter：win 上下文不含仅 tag=mac 条目，含 tag=any
// 与空 tags（通用恒入选）；排序 hit desc、id asc。
func TestEnvEligiblePlatformFilter(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seedEnv(t, s, "仅Mac条目", "mac", "s1")
	anyID := seedEnv(t, s, "Any条目", "any", "s2")
	emptyID := seedEnv(t, s, "空tags条目", "", "s3")
	winID := seedEnv(t, s, "Win条目", "win,any", "s4")

	picked := envEligibleEntries(mustList(t, s), []string{"win", "any"})
	if len(picked) != 3 {
		t.Fatalf("win 上下文应取 3 条（不含仅 mac），得 %d: %+v", len(picked), picked)
	}
	for _, e := range picked {
		if e.Title == "仅Mac条目" {
			t.Fatalf("win 上下文不得含仅 tag=mac 条目: %+v", picked)
		}
	}
	// hit_count 全 0：按 id asc——种入序=Any/空tags/Win。
	if picked[0].EntryID != anyID || picked[1].EntryID != emptyID || picked[2].EntryID != winID {
		t.Fatalf("id asc 排序不符: %+v", picked)
	}

	// hit_count desc：bump「Win条目」两次后应排第一。
	if err := s.BumpEntryID(winID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.BumpEntryID(winID, time.Now()); err != nil {
		t.Fatal(err)
	}
	picked = envEligibleEntries(mustList(t, s), []string{"win", "any"})
	if len(picked) != 3 || picked[0].EntryID != winID {
		t.Fatalf("hit desc 排序不符: %+v", picked)
	}

	// mac 上下文对称检查：含仅 Mac，不含仅 Win。
	picked = envEligibleEntries(mustList(t, s), []string{"mac", "any"})
	for _, e := range picked {
		if e.Title == "Win条目" && !strings.Contains(e.Tags, "any") {
			t.Fatalf("mac 上下文含仅 tag=win 条目: %+v", picked)
		}
	}
}

func mustList(t *testing.T, s *store.Store) []store.Entry {
	t.Helper()
	entries, err := s.ListEntries(store.KindEnv)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// TestBuildInjectionEnvBlock：env 块出现在 knowledge 块之后，独立标题
// 「环境速查（env）」，行形态「标题（tags）→ 摘要」。
func TestBuildInjectionEnvBlock(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seedEnv(t, s, "远程通道示例", "win", "agent 端口 <port>")

	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("预算充裕不应截断")
	}
	if !strings.Contains(text, "## 环境速查（env·1 条）") {
		t.Fatalf("缺 env 块标题:\n%s", text)
	}
	if !strings.Contains(text, "- [env] 远程通道示例（win）→ agent 端口 <port>") {
		t.Fatalf("缺 env 行:\n%s", text)
	}
	// 段序：env 标题行先于条目行（Index 小者为先出）。
	if strings.Index(text, "## 环境速查") > strings.Index(text, "- [env]") {
		t.Fatalf("env 标题应先于条目行:\n%s", text)
	}
}

// TestBuildInjectionEnvBudget：多条超长 env 条目超 1500B 预算——断言块内
// 截断（行数受限）且 truncated=true。
func TestBuildInjectionEnvBudget(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	long := strings.Repeat("长摘要内容每条超预算", 60) // 1200 rune，注入行截 80 rune ≈ 260B
	// 8 条 × ~270B ≈ 2160B > 1500B：注入行有 80 rune 摘要截断，靠条数顶破预算。
	for i := 0; i < 8; i++ {
		seedEnv(t, s, "条目"+string(rune('A'+i)), "win", long)
	}
	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Fatal("env 超预算应置 truncated")
	}
	lines := strings.Count(text, "- [env]")
	if lines >= 8 || lines == 0 {
		t.Fatalf("env 行应被预算截断（0<行数<8），得 %d", lines)
	}
	// 块内字节上限：头行+条目行 ≤ envBlockBudget（1500）。
	start := strings.Index(text, "## 环境速查")
	end := strings.Index(text[start:], "\n\n") // 块尾（空行分隔/截断提示前）
	block := text[start:]
	if end > 0 {
		block = text[start : start+end]
	}
	if len(block) > envBlockBudget {
		t.Fatalf("env 块 %dB 超 1500B 预算", len(block))
	}
}
