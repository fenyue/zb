// lessons_submit_test.go：lessons_submit 工具的端到端契约（ndjson 全链路，
// 零真实环境复用 seedStore/runFeed 基建）——tools/list 暴露、入队成功/
// pending 撞车/incoming 已入库/校验失败四态的 JSON 形状与落库效果。
package mcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// callSubmit 喂一条 lessons_submit tools/call，返回 (content[0].text, isError)。
func callSubmit(t *testing.T, s *store.Store, args string) (string, bool) {
	t.Helper()
	req := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"lessons_submit","arguments":` + args + `}}` + "\n"
	lines, _ := runFeed(t, s, req)
	if len(lines) != 1 {
		t.Fatalf("应 1 条响应，得 %d", len(lines))
	}
	return toolText(t, decode(t, lines[0]))
}

// callSubmitJSON 喂一条并断言 isError=false 且 text 为合法 JSON 对象。
func callSubmitJSON(t *testing.T, s *store.Store, args string) map[string]any {
	t.Helper()
	text, isErr := callSubmit(t, s, args)
	if isErr {
		t.Fatalf("应返回 JSON 结果而非 isError: %s", text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("text 非法 JSON %q: %v", text, err)
	}
	return out
}

func TestLessonsSubmitListedAndEnqueue(t *testing.T) {
	s := seedStore(t)
	// tools/list 暴露本工具。
	lines, _ := runFeed(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	if !strings.Contains(lines[0], `"lessons_submit"`) {
		t.Fatalf("tools/list 缺 lessons_submit: %s", lines[0])
	}
	// 成功入队：{ok:true,candidate_id>0}，候选 kind=lesson 待审态、note 带来源。
	out := callSubmitJSON(t, s,
		`{"shard":"zcode","summary":"未读先写必失败","root_cause":"Edit 前未 Read","fix":"先 Read 再 Edit"}`)
	if out["ok"] != true {
		t.Fatalf("入队应 ok:true: %v", out)
	}
	id, _ := out["candidate_id"].(float64)
	if id < 1 {
		t.Fatalf("candidate_id 应>0: %v", out)
	}
	c, ok, err := s.GetCandidate(int64(id))
	if err != nil || !ok {
		t.Fatalf("候选应落库: ok=%v err=%v", ok, err)
	}
	if c.Kind != store.KindLesson || c.Status != store.CandStatusCandidate {
		t.Fatalf("候选 kind/status 不符: %+v", c)
	}
	if !strings.Contains(c.Note, "mcp") {
		t.Fatalf("note 应含来源 mcp: %q", c.Note)
	}
	// 提交材料随 draft 持久化（人审预填数据源）。
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		t.Fatalf("draft 非法 JSON: %v", err)
	}
	if d.Summary != "未读先写必失败" || d.RootCause != "Edit 前未 Read" || d.Fix != "先 Read 再 Edit" {
		t.Fatalf("提交材料应完整持久化: %+v", d)
	}
	// 同 summary 重提：pending 撞车拒，带回同一 candidate id。
	out = callSubmitJSON(t, s,
		`{"shard":"zcode","summary":"未读先写必失败","root_cause":"r","fix":"f"}`)
	if out["ok"] != false || out["duplicate"] != "pending" {
		t.Fatalf("重提应 pending 拒: %v", out)
	}
	if int64(out["candidate_id"].(float64)) != c.ID {
		t.Fatalf("pending 应带回既有 id: out=%v want=%d", out, c.ID)
	}
	// promote 后同签名：incoming 拒，带回 ref=promoted candidate id。
	if _, err := s.PromoteCandidate(store.PromoteInput{ID: c.ID, Shard: "zcode",
		Summary: "未读先写必失败", RootCause: "r", Fix: "f", Date: "2026-10-18",
		Now: time.Now()}); err != nil {
		t.Fatalf("promote: %v", err)
	}
	out = callSubmitJSON(t, s,
		`{"shard":"zcode","summary":"未读先写必失败","root_cause":"r","fix":"f"}`)
	if out["ok"] != false || out["duplicate"] != "incoming" {
		t.Fatalf("promote 后应 incoming 拒: %v", out)
	}
	if int64(out["ref"].(float64)) != c.ID {
		t.Fatalf("incoming 应带回 ref: out=%v want=%d", out, c.ID)
	}
	// 必填缺失：{ok:false,error} JSON（isError=false，契约=结构化三态）。
	out = callSubmitJSON(t, s, `{"shard":"zcode"}`)
	if out["ok"] != false || out["error"] == "" {
		t.Fatalf("缺必填应 ok:false+error: %v", out)
	}
	// 非法 shard：同款 JSON 拒。
	out = callSubmitJSON(t, s, `{"shard":"nope","summary":"s","root_cause":"r","fix":"f"}`)
	if out["ok"] != false || !strings.Contains(out["error"].(string), "白名单") {
		t.Fatalf("非法 shard 应拒: %v", out)
	}
	// arguments 畸形：协议层 isError 文本。
	text, isErr := callSubmit(t, s, `{"tags":"不是数组"}`)
	if !isErr || !strings.Contains(text, "解析失败") {
		t.Fatalf("畸形 arguments 应 isError: isErr=%v text=%s", isErr, text)
	}
}

func TestLessonsSubmitTagFilterJSON(t *testing.T) {
	s := seedStore(t)
	// schema 中 tags 参数说明应暴露 wontfix 直入库语义且保持精简（≤80B）。
	lines, _ := runFeed(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	var listResp struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]struct {
						Description string `json:"description"`
					} `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &listResp); err != nil {
		t.Fatalf("解析 tools/list 失败: %v", err)
	}
	tagsDesc := ""
	for _, tl := range listResp.Result.Tools {
		if tl.Name == "lessons_submit" {
			tagsDesc = tl.InputSchema.Properties["tags"].Description
			break
		}
	}
	if !strings.Contains(tagsDesc, "wontfix") {
		t.Fatalf("lessons_submit.tags 描述应含 wontfix 直入库语义，得 %q", tagsDesc)
	}
	if len(tagsDesc) > 80 {
		t.Fatalf("lessons_submit.tags 描述 %dB 超 80B: %q", len(tagsDesc), tagsDesc)
	}

	// 1) 混有未知标签：ok=true + dropped_tags + warning，合法标签仍生效。
	out := callSubmitJSON(t, s,
		`{"shard":"windows","summary":"混有未知标签","root_cause":"r","fix":"f","tags":["windows","go","zcode"]}`)
	if out["ok"] != true {
		t.Fatalf("混有未知标签应 ok:true: %v", out)
	}
	dropped, _ := out["dropped_tags"].([]any)
	if len(dropped) != 2 || dropped[0] != "go" || dropped[1] != "zcode" {
		t.Fatalf("dropped_tags 不符: %v", out["dropped_tags"])
	}
	wantWarn := "已忽略词表外标签: go, zcode"
	warning, _ := out["warning"].(string)
	if !strings.Contains(warning, wantWarn) || !strings.Contains(warning, "合法词表") ||
		!strings.Contains(warning, "wontfix") {
		t.Fatalf("warning=%q 应含 %q + 合法词表(wontfix)", warning, wantWarn)
	}
	c, ok, err := s.GetCandidate(int64(out["candidate_id"].(float64)))
	if err != nil || !ok {
		t.Fatalf("候选应落库: ok=%v err=%v", ok, err)
	}
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		t.Fatalf("draft 非法 JSON: %v", err)
	}
	if d.Summary != "仅 Windows: 混有未知标签" {
		t.Fatalf("合法 windows 标签应触发前缀: %q", d.Summary)
	}

	// 2) 全部未知：ok=true + dropped_tags + warning，不触发平台前缀。
	out = callSubmitJSON(t, s,
		`{"shard":"general","summary":"全部未知标签","root_cause":"r","fix":"f","tags":["go","zcode"]}`)
	if out["ok"] != true {
		t.Fatalf("全部未知应 ok:true: %v", out)
	}
	dropped, _ = out["dropped_tags"].([]any)
	if len(dropped) != 2 || dropped[0] != "go" || dropped[1] != "zcode" {
		t.Fatalf("全部未知 dropped_tags 不符: %v", out["dropped_tags"])
	}
	warning, _ = out["warning"].(string)
	if !strings.Contains(warning, wantWarn) || !strings.Contains(warning, "合法词表") ||
		!strings.Contains(warning, "wontfix") {
		t.Fatalf("全部未知 warning=%q 应含 %q + 合法词表(wontfix)", warning, wantWarn)
	}

	// 3) 全合法标签：输出与旧形态逐字节一致，不新增任何字段。
	rawText, isErr := callSubmit(t, s,
		`{"shard":"general","summary":"全合法标签","root_cause":"r","fix":"f","tags":["cpp","golang"]}`)
	if isErr {
		t.Fatalf("全合法不应 isError: %s", rawText)
	}
	var validOut map[string]any
	if err := json.Unmarshal([]byte(rawText), &validOut); err != nil {
		t.Fatalf("非法 JSON %q: %v", rawText, err)
	}
	id := int64(validOut["candidate_id"].(float64))
	wantBytes, err := json.Marshal(map[string]any{"ok": true, "candidate_id": id})
	if err != nil {
		t.Fatal(err)
	}
	if rawText != string(wantBytes) {
		t.Fatalf("全合法输出应与旧形态逐字节一致:\n got=%s\nwant=%s", rawText, wantBytes)
	}
}

// TestLessonsSubmitWontfixPromoted：tags 含 wontfix 的端到端闭环——提交即
// 入库并回传 promoted/entry_ref，lessons_query 能命中且展示处置语，重提走
// incoming 查重。
func TestLessonsSubmitWontfixPromoted(t *testing.T) {
	s := seedStore(t)
	args := `{"shard":"general","summary":"上游流式偶发三连乱码",` +
		`"root_cause":"上游增量解码","fix":"遇时重试该轮","tags":["wontfix"]}`
	out := callSubmitJSON(t, s, args)
	if out["ok"] != true || out["promoted"] != true {
		t.Fatalf("wontfix 应直入库: %v", out)
	}
	ref, _ := out["entry_ref"].(string)
	if !strings.HasPrefix(ref, "general#") {
		t.Fatalf("entry_ref 应以 general# 开头: %v", out)
	}
	req := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"乱码"}}}` + "\n"
	lines, _ := runFeed(t, s, req)
	if len(lines) != 1 {
		t.Fatalf("应 1 条响应，得 %d", len(lines))
	}
	text, isErr := toolText(t, decode(t, lines[0]))
	if isErr || !strings.Contains(text, "（处置=不处理）") {
		t.Fatalf("lessons_query 应展示处置语: isErr=%v text=%s", isErr, text)
	}
	again := callSubmitJSON(t, s, args)
	if again["duplicate"] != "incoming" {
		t.Fatalf("重提应 incoming: %v", again)
	}
}
