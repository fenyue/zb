// legacyruns_test.go：旧版 runs.jsonl 行（Go native 化之前、headless 时代
// 产物）的向后兼容验证——raw JSON 直落盘（非 AppendRun 现结构 marshal），
// 锁「旧文件在盘、新代码读」的真实升级场景。旧行形状：无 task/
// turns/tokens_in/tokens_out/tool_log 字段，session_id/exit/in/out 有值。
// 消费面全覆盖：ListRuns（ops 层）+ /api/ops/reports pills + /api/ops/summary
// 聚合（httpapi 层）均不得炸、不得丢旧语义（无 task 归 integrate）。
package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"zb/internal/ops"
)

func TestLegacyRunsJSONLBackCompat(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)

	// 旧格式报告文件名（M1 前 <date>.html 无任务前缀）+ 同日旧 runs 行：
	// pills 按任务+日期匹配，旧行无 task 归 integrate 后应挂上。
	legacy := `{"date":"2026-09-10","started":"2026-09-10 10:00:02","finished":"2026-09-10 10:05:00",` +
		`"exit":0,"status":"success","session_id":"legacy-sess","in":100,"out":20,"reasoning":5,"total":125}` + "\n" +
		`{"date":"2026-09-11","started":"2026-09-11 10:00:02","status":"blocked","note":"api key not set","in":0,"out":0,"reasoning":0,"total":0}` + "\n"
	if err := os.WriteFile(filepath.Join(dirs.Root, "runs.jsonl"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirs.Reports, "2026-09-10.html"),
		[]byte("<html><title>旧格式报告</title></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ops 层：ListRuns 零值读旧行（turns 扩展缺席不报错、不误判）。
	runs, err := ops.ListRuns(dirs)
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListRuns 应读 2 条旧行: %d err=%v", len(runs), err)
	}
	if runs[0].Turns != 0 || runs[0].TokensIn != 0 || len(runs[0].ToolLog) != 0 {
		t.Fatalf("旧行 turns/tokens/tool_log 应零值: %+v", runs[0])
	}
	if runs[0].SessionID != "legacy-sess" || runs[0].In != 100 || runs[0].Total != 125 {
		t.Fatalf("旧行既有字段应无损: %+v", runs[0])
	}
	if !ops.HasRunOnDate(dirs, ops.TaskIntegrate, "2026-09-10") {
		t.Fatal("旧行无 task 应归 integrate（当日防重语义保持）")
	}

	// httpapi 层：reports pills 挂上旧行（session/tokens 直读旧字段）。
	// 端点返回顶层数组（非对象包一层）。
	resp, err := http.Get(ts.URL + "/api/ops/reports")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("reports 应 200: %d", resp.StatusCode)
	}
	var items []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		t.Fatalf("解析 reports 数组: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("应列 1 份报告: %v", items)
	}
	item := items[0]
	if item["task"] != ops.TaskIntegrate {
		t.Fatalf("旧格式报告文件名应归 integrate: %v", item)
	}
	runsJSON, _ := item["runs"].([]any)
	if len(runsJSON) != 1 {
		t.Fatalf("旧 runs 行应挂为 pill: %v", item)
	}
	pill, _ := runsJSON[0].(map[string]any)
	if pill["session"] != "legacy-sess" || int64(pill["tokens"].(float64)) != 125 {
		t.Fatalf("pill 应含旧行消耗: %v", pill)
	}

	// httpapi 层：summary 聚合只计 success（旧 blocked 行不计入）。
	_, m := getJSON(t, ts.URL+"/api/ops/summary")
	opsPart, _ := m["ops"].(map[string]any)
	cum, _ := opsPart["cumulative"].(map[string]any)
	if cum["runs"].(float64) != 1 || int64(cum["total"].(float64)) != 125 {
		t.Fatalf("summary 应聚合旧 success 行: %v", cum)
	}
	last, _ := opsPart["last"].(map[string]any)
	if last["date"] != "2026-09-10" {
		t.Fatalf("last 应为旧 success 行: %v", last)
	}
}
