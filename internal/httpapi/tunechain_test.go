// tunechain_test.go：T8 独立验证的跨组件端到端（零真实环境：假根+
// httptest，全程无 key——agent-rule 确定性应用不拉模型）。链路：
//  1. tune 确定性引擎（进程内 RunTuneDeterministic）读 statistics
//     fixture → 规则一命中 → pending/tune-suggest-<today>.json 落盘；
//  2. GET /api/ops/tune-suggest（D2c 页面同一条读路径）回读引擎产物；
//  3. POST 采纳 → agent-rule 确定性应用（快照先行+coder.md 追加+
//     implemented）；
//  4. 重复采纳 → applied-dup 幂等（文件不二次追加）；
//  5. 回流闭环：采纳后的 coder.md 成为引擎判重扫描输入——同输入重跑
//     引擎 → Suggestions=0 + EmptyReason 标注判重跳过（防建议轰炸的
//     跨组件契约，既有单测只覆盖单侧）。
package httpapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ops"
)

func TestOpsTuneEngineToAdoptionChain(t *testing.T) {
	t.Parallel()
	ts, dirs, runner := newOpsServer(t)
	today := todayStr()

	// 阶段 1：引擎读 statistics fixture 产建议。规则一命中形状与 ops 包
	// 单测 fixture 同构：cross-chain-err 15 次 / 总 40 = 37.5% > 30% 且
	// 15 ≥ 10；其余类别计数均低于 15（多类别命中只取最高——单条断言不
	// 依赖该实现细节，直接断言恰好 1 条 agent-rule）。
	doc := ops.ExportDoc{
		Window: ops.ExportWindow{Since: "2026-09-13T21:30:00+08:00", Until: "2026-09-14T21:30:00+08:00"},
		Statistics: &ops.ExportStats{
			GeneratedAt: "2026-09-14T21:30:00+08:00",
			WindowDays:  7,
			Totals:      ops.ExportStatTotals{Requests: 100, In: 1000, Out: 200, CacheRead: 400, Sessions: 12},
			ByModel:     []ops.ExportStatModel{{Model: "GLM-5.3", In: 1000, Out: 200, Sessions: 12, Share: 1}},
			TopErrors: []ops.ExportStatErr{
				{Category: "cross-chain-err", Count: 15},
				{Category: "other-a", Count: 10},
				{Category: "other-b", Count: 15 - 10},
			},
		},
	}
	inputPath := filepath.Join(dirs.WorkDir, "input.json")
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	engineCfg := ops.TuneEngineConfig{
		InputPath:       inputPath,
		SuggestPath:     ops.SuggestPath(dirs, today),
		ReportPath:      filepath.Join(dirs.Reports, "tune-"+today+".html"),
		GlobalAgentsDir: runner.AgentsDir,
		GlobalSkillsDir: runner.SkillsDir,
		Today:           today,
	}
	res, err := ops.RunTuneDeterministic(engineCfg)
	if err != nil {
		t.Fatalf("RunTuneDeterministic: %v", err)
	}
	if res.Suggestions != 1 || res.Applied != 0 || res.EmptyReason != "" {
		t.Fatalf("引擎应产 1 条建议且不应用: %+v", res)
	}
	if _, err := os.Stat(engineCfg.ReportPath); err != nil {
		t.Fatalf("引擎应产 HTML 报告: %v", err)
	}

	// 阶段 2：D2c 页面读路径回读（LoadTuneSuggests 兼容引擎产物=页面可读）。
	code, running, arr := getJSONArray(t, ts.URL+"/api/ops/tune-suggest")
	if code != 200 || running || len(arr) != 1 || arr[0]["date"] != today {
		t.Fatalf("GET 建议列表应恰含引擎产物: code=%d running=%v arr=%v", code, running, arr)
	}
	items, _ := arr[0]["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("引擎产物应 1 条: %v", items)
	}
	item, _ := items[0].(map[string]any)
	id, _ := item["id"].(string)
	if id == "" || item["category"] != ops.SuggestCatAgentRule || item["status"] != ops.SuggestProposed {
		t.Fatalf("建议形状异常（应 agent-rule/proposed）: %v", item)
	}
	suggestion, _ := item["suggestion"].(string)
	if !strings.Contains(suggestion, "【错误集中防护】cross-chain-err") {
		t.Fatalf("建议缺核心句: %q", suggestion)
	}

	// 阶段 3：采纳 → 确定性应用（无 key 也 applied，零模型零 impl 拉起）。
	coderMD := filepath.Join(runner.AgentsDir, "coder.md")
	before, err := os.ReadFile(coderMD)
	if err != nil {
		t.Fatal(err)
	}
	code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": today, "id": id, "status": "accepted"})
	if code != 200 {
		t.Fatalf("采纳应 200: %d %v", code, m)
	}
	if m["triggered"] != "none" || m["queued"] != false {
		t.Fatalf("agent-rule 确定性应用不应触发 impl: %v %v", m["triggered"], m["queued"])
	}
	after, err := os.ReadFile(coderMD)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(after), string(before)) || !strings.Contains(string(after), suggestion) {
		t.Fatalf("coder.md 应原内容保留+追加建议全文:\n%s", after)
	}
	// 快照先行（应用前镜像）。
	snaps, serr := filepath.Glob(filepath.Join(dirs.Backup, "tune-*"))
	if serr != nil || len(snaps) != 1 {
		t.Fatalf("应用前应恰一份快照: %v err=%v", snaps, serr)
	}

	// 阶段 4：重复采纳 → applied-dup 幂等。
	code, m = doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": today, "id": id, "status": "accepted"})
	if code != 200 {
		t.Fatalf("重复采纳应 200: %d %v", code, m)
	}
	// reason 是条目级字段（终态理由在 items[].reason，非顶层）。
	dupItems, _ := m["items"].([]any)
	if len(dupItems) != 1 {
		t.Fatalf("重复采纳回显应 1 条: %v", dupItems)
	}
	dupItem, _ := dupItems[0].(map[string]any)
	if r, _ := dupItem["reason"].(string); !strings.Contains(r, "applied-dup") {
		t.Fatalf("重复采纳应 applied-dup: %v", dupItem["reason"])
	}
	dup, _ := os.ReadFile(coderMD)
	if strings.Count(string(dup), suggestion) != 1 {
		t.Fatalf("重复采纳不得二次追加（出现 %d 次）", strings.Count(string(dup), suggestion))
	}

	// 阶段 5：回流闭环——采纳后的 coder.md 进引擎判重扫描，同输入重跑
	// → 0 建议+判重说明（跨组件契约：应用产物抑制再次建议）。
	res2, err := ops.RunTuneDeterministic(engineCfg)
	if err != nil {
		t.Fatalf("重跑引擎: %v", err)
	}
	if res2.Suggestions != 0 || !strings.Contains(res2.EmptyReason, "判重") {
		t.Fatalf("采纳后重跑应 0 建议+判重说明: %+v", res2)
	}

	// 全程零 impl 拉起（runs.jsonl 无 impl 行）。
	assertNoImplRun(t, dirs)
}
