// tuneengine_test.go：确定性 tune 引擎单测（零真实环境——全部产物落在
// t.TempDir 假根；input.json fixture 用 exporter 结构体 marshal 生成，
// 与 RunExport 产物同构，避免手写 JSON 漂移）。
package ops

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tuneTestCfg 组装假根引擎配置（agents/skills 判重目录为独立子目录，
// 由各用例自行决定是否创建——兼测「目录不存在=不判重」的 fail-open）。
func tuneTestCfg(t *testing.T) TuneEngineConfig {
	t.Helper()
	root := t.TempDir()
	return TuneEngineConfig{
		InputPath:       filepath.Join(root, "ops", "workdir", "input.json"),
		SuggestPath:     filepath.Join(root, "ops", "pending", "tune-suggest-2026-09-14.json"),
		ReportPath:      filepath.Join(root, "ops", "reports", "tune-2026-09-14.html"),
		GlobalAgentsDir: filepath.Join(root, "agents"),
		GlobalSkillsDir: filepath.Join(root, "skills"),
		Today:           "2026-09-14",
	}
}

func tuneWriteInput(t *testing.T, cfg TuneEngineConfig, doc ExportDoc) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(cfg.InputPath), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.InputPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func tuneStatFixture(errs []ExportStatErr) *ExportStats {
	return &ExportStats{
		GeneratedAt: "2026-09-14T21:30:00+08:00",
		WindowDays:  7,
		Totals:      ExportStatTotals{Requests: 100, In: 1000, Out: 200, CacheRead: 400, Sessions: 12},
		ByModel: []ExportStatModel{
			{Model: "GLM-5.3", In: 800, Out: 150, Sessions: 10, Share: 0.8},
			{Model: "GLM-5.3-Flash", In: 200, Out: 50, Sessions: 2, Share: 0.2},
		},
		TopErrors: errs,
	}
}

func tuneCandidates(n int) *[]CandidateRow {
	rows := make([]CandidateRow, n)
	for i := range rows {
		rows[i] = CandidateRow{ID: int64(i + 1), Status: "candidate", Signature: "sig", Count: 1}
	}
	return &rows
}

// tuneLoadItems 走 D2c 页面同一条读路径（LoadTuneSuggests）回读建议，
// 断言引擎产物与现有闭环兼容（页面可读、状态缺省 proposed）。
func tuneLoadItems(t *testing.T, cfg TuneEngineConfig) []TuneSuggestItem {
	t.Helper()
	got, err := LoadTuneSuggests(Dirs{Pending: filepath.Dir(cfg.SuggestPath)})
	if err != nil {
		t.Fatalf("LoadTuneSuggests: %v", err)
	}
	if len(got) != 1 || got[0].Date != cfg.Today {
		t.Fatalf("建议文件形状异常：got %+v", got)
	}
	return got[0].Items
}

func TestTuneEngineErrConcentrationRule(t *testing.T) {
	cfg := tuneTestCfg(t)
	// 占比 15/40=37.5%>30% 且计数 15≥10 → 命中；类别含 <&> 验证报告转义。
	doc := ExportDoc{
		Window:     ExportWindow{Since: "2026-09-13T21:30:00+08:00", Until: "2026-09-14T21:30:00+08:00"},
		Statistics: tuneStatFixture([]ExportStatErr{{Category: "parse<&>err", Count: 15}, {Category: "other-a", Count: 10}, {Category: "other-b", Count: 15}}),
	}
	tuneWriteInput(t, cfg, doc)

	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	if res.Suggestions != 1 || res.Applied != 0 || res.EmptyReason != "" || res.ReportPath != cfg.ReportPath {
		t.Fatalf("result 异常：+%v", res)
	}

	items := tuneLoadItems(t, cfg)
	if len(items) != 1 {
		t.Fatalf("建议条数=%d，want 1", len(items))
	}
	it := items[0]
	if it.ID != "2026-09-14-01" {
		t.Errorf("ID=%s，want 2026-09-14-01（promptTune 惯例 <today>-NN）", it.ID)
	}
	if it.Category != SuggestCatAgentRule || it.Status != SuggestProposed || it.TS == "" {
		t.Errorf("建议字段异常：+%v", it)
	}
	if !strings.Contains(it.Evidence, "parse<&>err 类错误 15 次") || !strings.Contains(it.Evidence, "37.5%") {
		t.Errorf("Evidence 未引用数字与来源节：%s", it.Evidence)
	}
	if !strings.Contains(it.Suggestion, "【错误集中防护】parse<&>err") {
		t.Errorf("Suggestion 缺核心句：%s", it.Suggestion)
	}

	rpt, err := os.ReadFile(cfg.ReportPath)
	if err != nil {
		t.Fatalf("读报告: %v", err)
	}
	html := string(rpt)
	for _, want := range []string{
		"tune 调优报告 · 2026-09-14", "统计摘要", "错误聚合（top_errors）", "agent-rule",
		"parse&lt;&amp;&gt;err", "requests=100", "GLM-5.3",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("报告缺关键内容 %q", want)
		}
	}
	if strings.Contains(html, "parse<&>err") {
		t.Error("报告存在未转义的动态文本（html.EscapeString 失效）")
	}
	if strings.Contains(html, `http://`) || strings.Contains(html, `https://`) {
		t.Error("报告含外链（自包含契约：禁外部资源）")
	}

	// 2026-09-20 阈值 OR 组合边界表（纯函数直调，不走文件管线）：
	// count≥10 是硬下限，占比>30% 与 count≥80 两路任一达即命中
	// （取证原型=163 条 28% 曾被纯 AND 漏报）。
	for _, tc := range []struct {
		name  string
		count int
		total int
		hit   bool
	}{
		{"163条28%命中（大量旁路）", 163, 582, true},
		{"15条37.5%命中（小量高占比）", 15, 40, true},
		{"79条28%不命中（量与占比两路均未达）", 79, 280, false},
		{"9条45%不命中（count<10 硬下限）", 9, 20, false},
		// tester 补边界（2026-09-20）：80 恰等 tuneErrAbsCount 必须命中
		// （实现须为 >=，> 会漏掉恰达阈值的边界）；79 高占比走占比路对照。
		{"80条20%命中（count 恰达绝对阈值，含等号）", 80, 400, true},
		{"81条10%命中（超阈值低占比）", 81, 810, true},
		{"79条31.6%命中（占比路>30%）", 79, 250, true},
	} {
		// filler 拆成 <10 的小块（恒低于 count 硬下限不触发规则），
		// 使命中与否完全由 target 行决定。
		counts := []ExportStatErr{{Category: "target", Count: tc.count}}
		for rest := tc.total - tc.count; rest > 0; {
			n := rest
			if n > 9 {
				n = 9
			}
			counts = append(counts, ExportStatErr{Category: fmt.Sprintf("filler%d", len(counts)), Count: n})
			rest -= n
		}
		doc := &ExportDoc{Statistics: tuneStatFixture(counts)}
		if _, hit := tuneRuleErrConcentration(doc); hit != tc.hit {
			t.Errorf("%s: hit=%v want %v", tc.name, hit, tc.hit)
		}
	}
}

func TestTuneEngineCandidateBacklogRule(t *testing.T) {
	cfg := tuneTestCfg(t)
	// 错误计数 5<10 → 规则一不命中；候选 10+省略 15=25>20 → 规则二命中。
	doc := ExportDoc{
		Window:            ExportWindow{Since: "2026-09-13T21:30:00+08:00", Until: "2026-09-14T21:30:00+08:00"},
		Statistics:        tuneStatFixture([]ExportStatErr{{Category: "net", Count: 5}}),
		Candidates:        tuneCandidates(10),
		CandidatesOmitted: 15,
	}
	tuneWriteInput(t, cfg, doc)

	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	if res.Suggestions != 1 || res.EmptyReason != "" {
		t.Fatalf("result 异常：+%v", res)
	}
	items := tuneLoadItems(t, cfg)
	if len(items) != 1 || items[0].Category != SuggestCatSourceIdea {
		t.Fatalf("建议异常：+%v", items)
	}
	if !strings.Contains(items[0].Evidence, "总计 25") {
		t.Errorf("Evidence 未引用积压总数：%s", items[0].Evidence)
	}
}

func TestTuneEngineNoRuleHitIsEmptyNotError(t *testing.T) {
	cfg := tuneTestCfg(t)
	// 计数 4<10 → 规则一不命中（占比虽 57.1%>30% 但两条件须同时满足）；
	// 候选 8≤20 → 规则二不命中。空建议必须是结果不是错误（致命项 3）。
	doc := ExportDoc{
		Window:     ExportWindow{Since: "2026-09-13T21:30:00+08:00", Until: "2026-09-14T21:30:00+08:00"},
		Statistics: tuneStatFixture([]ExportStatErr{{Category: "a", Count: 3}, {Category: "b", Count: 4}}),
		Candidates: tuneCandidates(8),
	}
	tuneWriteInput(t, cfg, doc)

	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("规则不命中不应报错：%v", err)
	}
	if res.Suggestions != 0 || res.EmptyReason == "" {
		t.Fatalf("result 异常：+%v", res)
	}
	if !strings.Contains(res.EmptyReason, "规则未命中（系统状态正常，无需生成调优建议）") || !strings.Contains(res.EmptyReason, "未超阈值 20") {
		t.Errorf("EmptyReason 缺实际值/阈值说明：%s", res.EmptyReason)
	}
	if !strings.Contains(res.EmptyReason, "或计数≥80") {
		t.Errorf("EmptyReason 缺新阈值文案（大量旁路 计数≥80）：%s", res.EmptyReason)
	}

	// 建议文件仍产出（items=[]，同 headless 契约），报告含空建议说明。
	items := tuneLoadItems(t, cfg)
	if len(items) != 0 {
		t.Fatalf("空建议 items 应为 0 条，got %d", len(items))
	}
	rpt, err := os.ReadFile(cfg.ReportPath)
	if err != nil {
		t.Fatalf("读报告: %v", err)
	}
	if !strings.Contains(string(rpt), "规则未命中（系统状态正常，无需生成调优建议）：") {
		t.Error("报告缺空建议说明")
	}
	if !strings.Contains(string(rpt), "或计数≥80") {
		t.Error("报告 meta 缺新阈值文案（大量旁路 计数≥80）")
	}
}

func TestTuneEngineDedupSkipsExistingRule(t *testing.T) {
	cfg := tuneTestCfg(t)
	// tune 节优先于 statistics 节：statistics 放可命中的 other 类（若取错
	// 节会产出 1 条建议），tune 节放 net-timeout（会命中但核心句已存在）。
	doc := ExportDoc{
		Window:     ExportWindow{Since: "2026-09-13T21:30:00+08:00", Until: "2026-09-14T21:30:00+08:00"},
		Statistics: tuneStatFixture([]ExportStatErr{{Category: "other", Count: 50}}),
		Tune:       &TuneSection{TopErrors: []ExportStatErr{{Category: "net-timeout", Count: 40}}},
	}
	tuneWriteInput(t, cfg, doc)
	// 核心句落在 skills 嵌套布局（<name>/SKILL.md）验证递归扫描；agents
	// 目录不创建，兼测「目录不存在=不判重」fail-open。
	skillDir := filepath.Join(cfg.GlobalSkillsDir, "coder")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	core := "【错误集中防护】net-timeout 类错误高频复发时，先核对工具调用前置条件"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("……\n"+core+"\n……"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	if res.Suggestions != 0 {
		t.Fatalf("判重应跳过建议，got Suggestions=%d", res.Suggestions)
	}
	if !strings.Contains(res.EmptyReason, "判重") {
		t.Errorf("EmptyReason 应说明判重跳过：%s", res.EmptyReason)
	}
	if items := tuneLoadItems(t, cfg); len(items) != 0 {
		t.Fatalf("判重后 items 应为 0 条，got %d", len(items))
	}
}

func TestTuneEngineFailClosedOnBadInput(t *testing.T) {
	cfg := tuneTestCfg(t)
	// input 缺失 → error，且不产出任何半成品（建议/报告均不落盘）。
	if _, err := RunTuneDeterministic(cfg); err == nil {
		t.Fatal("input 缺失应报错（fail-closed）")
	}
	if _, err := os.Stat(cfg.SuggestPath); !os.IsNotExist(err) {
		t.Error("fail-closed：不应落建议文件")
	}
	if _, err := os.Stat(cfg.ReportPath); !os.IsNotExist(err) {
		t.Error("fail-closed：不应落报告文件")
	}
	// 坏 JSON → error。
	tuneWriteInput(t, cfg, ExportDoc{})
	if err := os.WriteFile(cfg.InputPath, []byte("{bad json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunTuneDeterministic(cfg); err == nil {
		t.Fatal("坏 JSON 应报错（fail-closed）")
	}
}

// TestTuneEngineZeroDoc 空文档（statistics/tune/candidates 全缺席）不炸：
// 空建议+缺席说明（对应真实数据源故障 fail-open 的导出产物）。
func TestTuneEngineZeroDoc(t *testing.T) {
	cfg := tuneTestCfg(t)
	tuneWriteInput(t, cfg, ExportDoc{Window: ExportWindow{Since: "s", Until: "u"}})
	res, err := RunTuneDeterministic(cfg)
	if err != nil {
		t.Fatalf("空文档不应报错：%v", err)
	}
	if res.Suggestions != 0 || res.EmptyReason == "" {
		t.Fatalf("result 异常：+%v", res)
	}
	rpt, err := os.ReadFile(cfg.ReportPath)
	if err != nil {
		t.Fatalf("读报告: %v", err)
	}
	if !strings.Contains(string(rpt), "statistics 节缺席") {
		t.Error("报告应说明 statistics 节缺席")
	}
}
