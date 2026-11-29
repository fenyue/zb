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
