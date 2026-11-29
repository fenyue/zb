// tuneengine_stale_test.go：lessons 陈旧检测（stale-lesson 建议）单测
// （2026-11-16 架构提案 #3，待审制）。假数据根种真 store（PutEntry 唯一
// 写通道），走 RunTuneDeterministic 全管线后经 LoadTuneSuggests（/review
// 同一读路径）回读 pending 建议文件断言；零真实环境。
package ops

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

// staleSeedLessons 在假数据根开 store 种 n 条 lessons 后关库（引擎运行时
// 另开自己的连接）。ref 用 L-9NNN 段避开真实编号空间；shard 恒取白名单
// 内分片（PutEntry 对 lesson 校验 shard 白名单）。
func staleSeedLessons(t *testing.T, dataDir string, mk func(i int) (shard, title, body string), n int) {
	t.Helper()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dataDir, err)
	}
	for i := 0; i < n; i++ {
		shard, title, body := mk(i)
		p := store.Payload{
			Kind: store.KindLesson, Shard: shard, Ref: fmt.Sprintf("L-9%03d", i+1),
			Title: title, Body: body,
		}
		if _, _, err := st.PutEntry(p); err != nil {
			t.Fatalf("PutEntry #%d: %v", i, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

// staleFindItem 走页面同一路径回读 pending 建议文件，返回唯一的
// stale-lesson 条目（无则 nil；多条即引擎缺陷，直接 Fatal）。
func staleFindItem(t *testing.T, cfg TuneEngineConfig) *TuneSuggestItem {
	t.Helper()
	items := tuneLoadItems(t, cfg)
	var found *TuneSuggestItem
	for i := range items {
		if items[i].Category == SuggestCatStaleLesson {
			if found != nil {
				t.Fatalf("stale-lesson 条目出现多条：%+v", items)
			}
			found = &items[i]
		}
	}
	return found
}

// staleNoRuleInput 是规则一/二全不命中的最小 input（陈旧检测为唯一建议
// 来源，隔离被测规则的计数干扰）。
func staleNoRuleInput(t *testing.T, cfg TuneEngineConfig) {
	t.Helper()
	tuneWriteInput(t, cfg, ExportDoc{Window: ExportWindow{Since: "x", Until: "y"}})
}

func TestTuneStaleLessonDetection(t *testing.T) {
	cfg := tuneTestCfg(t)
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	staleNoRuleInput(t, cfg)
	// 三条假 lesson：1 条正文含「挂链」、1 条正文含「.zcode-permit」、
	// 1 条干净（正文中提「退役功能」字样但不踩关键词，验证子串精确性）。
	staleSeedLessons(t, cfg.DataDir, func(i int) (string, string, string) {
		switch i {
		case 0:
			return "general", "挂链提醒已停用", "普通正文无关键词"
		case 1:
			return "windows", "临时白名单", "往 .zcode-permit 写入路径即可放行"
		default:
			return "cpp", "干净条目", "与退役功能无关"
		}
	}, 3)

	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	if res.Suggestions != 1 || res.EmptyReason != "" {
		t.Fatalf("result 异常：%+v", res)
	}
	it := staleFindItem(t, cfg)
	if it == nil {
		t.Fatal("pending 建议文件缺 stale-lesson 条目")
	}
	if len(it.Hits) != 2 {
		t.Fatalf("Hits=%d，want 2（1 条挂链+1 条 .zcode-permit）", len(it.Hits))
	}
	byKw := map[string]StaleLessonHit{}
	for _, h := range it.Hits {
		byKw[h.Keyword] = h
	}
	h1, ok1 := byKw["挂链"]
	h2, ok2 := byKw[".zcode-permit"]
	if !ok1 || !ok2 || h1.Shard != "general" || h2.Shard != "windows" {
		t.Fatalf("命中明细异常：%+v", it.Hits)
	}
	if h1.EntryID == "" || h2.EntryID == "" {
		t.Errorf("EntryID 未回填：%+v", it.Hits)
	}
	if it.Status != SuggestProposed || it.Level != "低" || it.ID != cfg.Today+"-01" {
		t.Errorf("条目字段异常：%+v", it)
	}
	if !strings.Contains(it.Title, "2 条") || !strings.Contains(it.Evidence, "共 2 条") {
		t.Errorf("Title/Evidence 未注明总数：%q / %q", it.Title, it.Evidence)
	}
	if !strings.Contains(it.Suggestion, "确认已退役可整条删除或改写去引用") {
		t.Errorf("Suggestion 缺处置建议文案：%q", it.Suggestion)
	}
}

func TestTuneStaleLessonCleanNoItem(t *testing.T) {
	cfg := tuneTestCfg(t)
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	staleNoRuleInput(t, cfg)
	staleSeedLessons(t, cfg.DataDir, func(i int) (string, string, string) {
		return "general", fmt.Sprintf("干净条目%d", i), "正文不提任何退役功能"
	}, 3)

	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	if it := staleFindItem(t, cfg); it != nil {
		t.Fatalf("全部干净 lesson 不应产 stale-lesson 条目：%+v", it)
	}
	if res.Suggestions != 0 || res.EmptyReason == "" {
		t.Fatalf("result 异常（应空建议+说明）：%+v", res)
	}
}

func TestTuneStaleLessonTruncatedAt20(t *testing.T) {
	cfg := tuneTestCfg(t)
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	staleNoRuleInput(t, cfg)
	// 25 条全部命中同一关键词（LEDGER.md）→ 明细截断 20 且注明总数 25。
	staleSeedLessons(t, cfg.DataDir, func(i int) (string, string, string) {
		return "zcode", fmt.Sprintf("台账条目%d", i), fmt.Sprintf("历史记录见 LEDGER.md 第 %d 节", i)
	}, 25)

	if _, err := RunTuneDeterministic(cfg); err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	it := staleFindItem(t, cfg)
	if it == nil {
		t.Fatal("pending 建议文件缺 stale-lesson 条目")
	}
	if len(it.Hits) != staleLessonMaxHits {
		t.Fatalf("Hits=%d，want 截断 %d", len(it.Hits), staleLessonMaxHits)
	}
	for _, place := range []string{it.Title, it.Evidence, it.Suggestion} {
		if !strings.Contains(place, "25") {
			t.Errorf("截断时未注明总数 25：%q", place)
		}
	}
	if !strings.Contains(it.Evidence, "截断") {
		t.Errorf("Evidence 未注明截断：%q", it.Evidence)
	}
}
