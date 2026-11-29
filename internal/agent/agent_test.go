// agent 包测试：httptest 假 Anthropic server（零真实环境零真 key——
// 领域致命项 4），覆盖验收矩阵 1：请求形状（model 去前缀/system/tools/
// messages）、tool_use 多轮回灌（thinking 块原样回传不变量）、end_turn
// 终态、双硬顶（max_turns/token 预算）、429/5xx/网络错重试后成功、重试
// 耗尽 fail-closed、4xx 不重试、key 不泄漏（致命项 2）、工具失败/panic/
// 未知工具自愈、Limits 校验与 ctx 取消。
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fakeKey = "fake-key-must-never-leak"

// fakeTool 可编程工具：记录每次 input，可注入固定结果或 panic。
type fakeTool struct {
	name   string
	result ToolResult
	panic  bool
	mu     sync.Mutex
	inputs []string
}

func (f *fakeTool) Name() string { return f.name }
func (f *fakeTool) Schema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"path": map[string]any{"type": "string"},
	}}
}

func (f *fakeTool) Run(_ context.Context, input json.RawMessage) ToolResult {
	f.mu.Lock()
	f.inputs = append(f.inputs, string(input))
	f.mu.Unlock()
	if f.panic {
		panic("boom-from-tool")
	}
	return f.result
}

func (f *fakeTool) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.inputs)
}

// captured 单次请求快照：路径/头/解码后的 payload。
type captured struct {
	path   string
	header http.Header
	body   messagePayload
}

type recorder struct {
	mu   sync.Mutex
	reqs []captured
}

func (r *recorder) add(c captured) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, c)
}

func (r *recorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *recorder) at(i int) captured {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[i]
}

// apiServer 起假 Anthropic 端点：replies 依次出队（出尽即测试错——多发的
// 请求不该发生），全部请求留痕。
func apiServer(t *testing.T, replies []func(w http.ResponseWriter)) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	var n int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		var p messagePayload
		if err := json.Unmarshal(data, &p); err != nil {
			t.Errorf("request body not JSON: %v", err)
		}
		rec.add(captured{path: r.URL.Path, header: r.Header.Clone(), body: p})
		i := n
		n++
		if i >= len(replies) {
			t.Errorf("unexpected request #%d beyond scripted replies", i+1)
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintln(w, `{"error":{"message":"script exhausted"}}`)
			return
		}
		replies[i](w)
	}))
	t.Cleanup(s.Close)
	return s, rec
}

// replyOK 构造 200 响应体（content/stop_reason/usage 完整形状）。
func replyOK(blocks []Block, stop string, u Usage) func(w http.ResponseWriter) {
	body, err := json.Marshal(map[string]any{"content": blocks, "stop_reason": stop, "usage": u})
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter) {
		w.Header().Set("content-type", "application/json")
		w.Write(body)
	}
}

func replyStatus(code int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

// testClient 走正式构造器（顺带覆盖尾斜杠容忍与前缀归一），退避调小提速。
func testClient(base string) *Client {
	c := NewClient(base+"/", fakeKey, "local-glm/GLM-5.3")
	c.retryBackoff = time.Millisecond
	return c
}

// contentBlocks 解码 message content 原始字节为块数组。
func contentBlocks(t *testing.T, m Message) []Block {
	t.Helper()
	var blocks []Block
	if err := json.Unmarshal(m.Content, &blocks); err != nil {
		t.Fatalf("decode message content: %v\nraw: %s", err, m.Content)
	}
	return blocks
}

func TestNormalizeModel(t *testing.T) {
	cases := []struct{ in, want string }{
		{"local-glm/GLM-5.3", "GLM-5.3"},
		{"GLM-5.3", "GLM-5.3"},
		{"provider/sub/Deep", "sub/Deep"}, // 首个 / 后整段
		{"", ""},
	}
	for _, c := range cases {
		if got := normalizeModel(c.in); got != c.want {
			t.Errorf("normalizeModel(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

func TestRunRequestShape(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyOK([]Block{{Type: "text", Text: "done"}}, "end_turn", Usage{InputTokens: 10, OutputTokens: 5}),
	})
	tool := &fakeTool{name: "read_file", result: ToolResult{Content: "ok"}}
	c := testClient(s.URL)
	res, err := Run(context.Background(), c, RunRequest{
		System: "sys-text", Prompt: "do it", Tools: []Tool{tool},
		Limits: Limits{MaxTurns: 5, BudgetTokens: 10000},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FinalText != "done" || res.Turns != 1 || res.Truncated || res.TruncateReason != "" {
		t.Fatalf("RunResult = %+v", res)
	}
	if res.TokensIn != 10 || res.TokensOut != 5 || res.ToolCalls != 0 {
		t.Fatalf("RunResult counters = %+v", res)
	}
	if rec.len() != 1 {
		t.Fatalf("requests = %d want 1", rec.len())
	}
	got := rec.at(0)
	if got.path != "/v1/messages" {
		t.Errorf("path = %q want /v1/messages", got.path)
	}
	if k := got.header.Get("x-api-key"); k != fakeKey {
		t.Errorf("x-api-key = %q", k)
	}
	if v := got.header.Get("anthropic-version"); v != "2023-06-01" {
		t.Errorf("anthropic-version = %q", v)
	}
	if ct := got.header.Get("content-type"); ct != "application/json" {
		t.Errorf("content-type = %q", ct)
	}
	if got.body.Model != "GLM-5.3" {
		t.Errorf("model = %q want GLM-5.3（provider 前缀已去）", got.body.Model)
	}
	if got.body.System != "sys-text" {
		t.Errorf("system = %q", got.body.System)
	}
	if got.body.MaxTokens != DefaultMaxTokens {
		t.Errorf("max_tokens = %d want %d", got.body.MaxTokens, DefaultMaxTokens)
	}
	if len(got.body.Tools) != 1 || got.body.Tools[0].Name != "read_file" {
		t.Fatalf("tools = %+v", got.body.Tools)
	}
	if got.body.Tools[0].InputSchema["type"] != "object" {
		t.Errorf("input_schema = %+v", got.body.Tools[0].InputSchema)
	}
	if len(got.body.Messages) != 1 || got.body.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v", got.body.Messages)
	}
	blocks := contentBlocks(t, got.body.Messages[0])
	if len(blocks) != 1 || blocks[0].Type != "text" || blocks[0].Text != "do it" {
		t.Errorf("首条 user message 块 = %+v", blocks)
	}
	// key 脱敏：String 与终态均不得含 key
	if strings.Contains(c.String(), fakeKey) {
		t.Errorf("Client.String() 泄漏 key: %s", c.String())
	}
}

// TestRunToolLoop 多轮工具循环：双 tool_use 同轮、thinking 块原样回传、
// tool_result 合并单条 user message 且同序。
func TestRunToolLoop(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyOK([]Block{
			{Type: "thinking", Thinking: "pondering", Signature: "sig-9"},
			{Type: "tool_use", ID: "tu_1", Name: "read_file", Input: json.RawMessage(`{"path":"a.txt"}`)},
			{Type: "tool_use", ID: "tu_2", Name: "read_file", Input: json.RawMessage(`{"path":"b.txt"}`)},
		}, "tool_use", Usage{InputTokens: 100, OutputTokens: 30}),
		replyOK([]Block{{Type: "text", Text: "final answer"}}, "end_turn", Usage{InputTokens: 200, OutputTokens: 20}),
	})
	tool := &fakeTool{name: "read_file", result: ToolResult{Content: "file-content"}}
	res, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Tools: []Tool{tool},
		Limits: Limits{MaxTurns: 10, BudgetTokens: 1_000_000},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FinalText != "final answer" || res.Turns != 2 || res.Truncated {
		t.Fatalf("RunResult = %+v", res)
	}
	if res.TokensIn != 300 || res.TokensOut != 50 || res.ToolCalls != 2 {
		t.Fatalf("counters = %+v", res)
	}
	if len(res.ToolLog) != 2 || res.ToolLog[0].Tool != "read_file" || res.ToolLog[0].IsError {
		t.Fatalf("ToolLog = %+v", res.ToolLog)
	}
	if tool.calls() != 2 {
		t.Fatalf("tool calls = %d want 2", tool.calls())
	}
	tool.mu.Lock()
	got0, got1 := tool.inputs[0], tool.inputs[1]
	tool.mu.Unlock()
	if got0 != `{"path":"a.txt"}` || got1 != `{"path":"b.txt"}` {
		t.Errorf("tool inputs = %q,%q", got0, got1)
	}
	if rec.len() != 2 {
		t.Fatalf("requests = %d want 2", rec.len())
	}
	second := rec.at(1).body
	if len(second.Messages) != 3 {
		t.Fatalf("第二请求 messages 数 = %d want 3（user/assistant/tool_result）", len(second.Messages))
	}
	// assistant content 原样回传不变量：原始字节含 signature，解码后含
	// thinking 块（丢弃 thinking 可能被网关签名校验拒绝）。
	asst := second.Messages[1]
	if asst.Role != "assistant" || !bytes.Contains(asst.Content, []byte("sig-9")) {
		t.Errorf("assistant 回传非原样: role=%s content=%s", asst.Role, asst.Content)
	}
	blocks := contentBlocks(t, asst)
	if len(blocks) != 3 || blocks[0].Type != "thinking" || blocks[0].Signature != "sig-9" {
		t.Errorf("assistant 块 = %+v（thinking 必须全量保留）", blocks)
	}
	if blocks[1].Type != "tool_use" || blocks[1].ID != "tu_1" || string(blocks[1].Input) != `{"path":"a.txt"}` {
		t.Errorf("assistant tool_use 块 = %+v", blocks[1])
	}
	// tool_result：单条 user message，双结果同序。
	last := second.Messages[2]
	if last.Role != "user" {
		t.Fatalf("tool_result 消息 role = %s want user", last.Role)
	}
	results := contentBlocks(t, last)
	if len(results) != 2 || results[0].Type != "tool_result" || results[1].Type != "tool_result" {
		t.Fatalf("tool_result 块 = %+v", results)
	}
	if results[0].ToolUseID != "tu_1" || results[1].ToolUseID != "tu_2" {
		t.Errorf("tool_use_id 序 = %q,%q", results[0].ToolUseID, results[1].ToolUseID)
	}
	if results[0].Content != "file-content" || results[0].IsError {
		t.Errorf("tool_result[0] = %+v", results[0])
	}
}

// TestRunToolFailures 工具失败/panic/未知工具都转 error tool_result 回灌，
// 循环继续不报 error（单工具失败不杀循环）。
func TestRunToolFailures(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyOK([]Block{
			{Type: "tool_use", ID: "tu_e", Name: "failing", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "tu_p", Name: "panicky", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "tu_g", Name: "ghost", Input: json.RawMessage(`{}`)},
		}, "tool_use", Usage{InputTokens: 10, OutputTokens: 5}),
		replyOK([]Block{{Type: "text", Text: "recovered"}}, "end_turn", Usage{InputTokens: 10, OutputTokens: 5}),
	})
	res, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p",
		Tools: []Tool{
			&fakeTool{name: "failing", result: ToolResult{Content: "boom tool error", IsError: true}},
			&fakeTool{name: "panicky", panic: true},
		},
		Limits: Limits{MaxTurns: 5, BudgetTokens: 10000},
	})
	if err != nil {
		t.Fatalf("Run: %v（工具失败不得上升为 error）", err)
	}
	if res.FinalText != "recovered" || res.ToolCalls != 3 || res.Turns != 2 {
		t.Fatalf("RunResult = %+v", res)
	}
	results := contentBlocks(t, rec.at(1).body.Messages[2]) // [user, assistant, tool_result]
	byID := map[string]Block{}
	for _, r := range results {
		byID[r.ToolUseID] = r
	}
	if r := byID["tu_e"]; !r.IsError || r.Content != "boom tool error" {
		t.Errorf("error 工具回灌 = %+v", r)
	}
	if r := byID["tu_p"]; !r.IsError || !strings.Contains(r.Content, "panicked") {
		t.Errorf("panic 工具回灌 = %+v", r)
	}
	if r := byID["tu_g"]; !r.IsError || !strings.Contains(r.Content, "unknown tool: ghost") {
		t.Errorf("未知工具回灌 = %+v", r)
	}
}

// TestRunMaxTurns 轮数硬顶：一轮=一次 API 请求，第 MaxTurns 轮仍有
// tool_use 即截断（非 error），恰好发 MaxTurns 个请求；截断轮的待处理
// 工具不再执行（结果永无机会回灌模型，白付副作用——与预算截断同语义）。
func TestRunMaxTurns(t *testing.T) {
	toolReply := func(w http.ResponseWriter) {
		replyOK([]Block{{Type: "tool_use", ID: "tu", Name: "read_file", Input: json.RawMessage(`{}`)}},
			"tool_use", Usage{InputTokens: 5, OutputTokens: 5})(w)
	}
	s, rec := apiServer(t, []func(w http.ResponseWriter){toolReply, toolReply, toolReply, toolReply, toolReply})
	tool := &fakeTool{name: "read_file", result: ToolResult{Content: "x"}}
	res, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Tools: []Tool{tool},
		Limits: Limits{MaxTurns: 3, BudgetTokens: 1_000_000},
	})
	if err != nil {
		t.Fatalf("Run: %v（截断非 error）", err)
	}
	if !res.Truncated || res.TruncateReason != TruncateMaxTurns {
		t.Fatalf("Truncated=%v reason=%q", res.Truncated, res.TruncateReason)
	}
	if res.Turns != 3 || res.ToolCalls != 2 || rec.len() != 3 {
		t.Fatalf("Turns=%d ToolCalls=%d requests=%d want 3/2/3（截断轮工具不执行）",
			res.Turns, res.ToolCalls, rec.len())
	}
}

// TestRunBudget 预算硬顶：累计 input+output 跨轮累计，超过即截断且不再
// 执行该轮待处理工具（避免无回报副作用）。
func TestRunBudget(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyOK([]Block{{Type: "tool_use", ID: "tu_1", Name: "read_file", Input: json.RawMessage(`{}`)}},
			"tool_use", Usage{InputTokens: 500, OutputTokens: 400}), // 900<=1000 放行
		replyOK([]Block{{Type: "tool_use", ID: "tu_2", Name: "read_file", Input: json.RawMessage(`{}`)}},
			"tool_use", Usage{InputTokens: 600, OutputTokens: 500}), // 累计 2000>1000 截断
	})
	tool := &fakeTool{name: "read_file", result: ToolResult{Content: "x"}}
	res, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Tools: []Tool{tool},
		Limits: Limits{MaxTurns: 10, BudgetTokens: 1000},
	})
	if err != nil {
		t.Fatalf("Run: %v（截断非 error）", err)
	}
	if !res.Truncated || res.TruncateReason != TruncateBudget {
		t.Fatalf("Truncated=%v reason=%q", res.Truncated, res.TruncateReason)
	}
	if res.TokensIn != 1100 || res.TokensOut != 900 {
		t.Fatalf("tokens = in %d out %d want 1100/900", res.TokensIn, res.TokensOut)
	}
	if res.Turns != 2 || res.ToolCalls != 1 {
		t.Fatalf("Turns=%d ToolCalls=%d want 2/1（触顶轮工具不再执行）", res.Turns, res.ToolCalls)
	}
	if rec.len() != 2 {
		t.Fatalf("requests = %d want 2", rec.len())
	}
}

// TestRunStopReasonNotEndTurn 无 tool_use 但 stop_reason 非 end_turn
// （如 max_tokens 输出截断）：按截断留痕，文本保留。
func TestRunStopReasonNotEndTurn(t *testing.T) {
	s, _ := apiServer(t, []func(w http.ResponseWriter){
		replyOK([]Block{{Type: "text", Text: "partial"}}, "max_tokens", Usage{InputTokens: 5, OutputTokens: 5}),
	})
	res, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Truncated || res.TruncateReason != "stop_reason:max_tokens" || res.FinalText != "partial" {
		t.Fatalf("RunResult = %+v", res)
	}
}

// TestClientRetrySuccess 429/500 后 200：指数退避重试后成功。
func TestClientRetrySuccess(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyStatus(http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`),
		replyStatus(http.StatusInternalServerError, `{"error":{"message":"upstream"}}`),
		replyOK([]Block{{Type: "text", Text: "ok"}}, "end_turn", Usage{InputTokens: 1, OutputTokens: 1}),
	})
	res, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.FinalText != "ok" || rec.len() != 3 {
		t.Fatalf("res=%+v requests=%d want 3", res, rec.len())
	}
}

// TestClientRetryExhausted 持续 5xx：1+3 次后 fail-closed 报 error。
func TestClientRetryExhausted(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyStatus(500, "e1"), replyStatus(500, "e2"), replyStatus(500, "e3"),
		replyStatus(500, "e4"), replyStatus(500, "e5"), replyStatus(500, "e6"),
	})
	_, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if err == nil || !strings.Contains(err.Error(), "after 4 attempts") {
		t.Fatalf("err = %v want 重试耗尽", err)
	}
	if rec.len() != 4 {
		t.Fatalf("requests = %d want 4（首发+3 重试）", rec.len())
	}
}

// TestClient400NoRetry 4xx 不重试：单发即败，错误文本含网关 message
// 且不含 key。
func TestClient400NoRetry(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		replyStatus(http.StatusBadRequest, `{"type":"error","error":{"type":"invalid_request_error","message":"model not found"}}`),
	})
	_, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if err == nil {
		t.Fatal("400 必须报 error")
	}
	if !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "model not found") {
		t.Errorf("err = %v 应含状态码与网关 message", err)
	}
	if strings.Contains(err.Error(), fakeKey) {
		t.Errorf("error 泄漏 key: %v", err)
	}
	if rec.len() != 1 {
		t.Fatalf("requests = %d want 1（4xx 不重试）", rec.len())
	}
}

// TestClientBadJSON 200 但响应非 JSON：协议故障不重试，直接失败。
func TestClientBadJSON(t *testing.T) {
	s, rec := apiServer(t, []func(w http.ResponseWriter){
		func(w http.ResponseWriter) { io.WriteString(w, "<html>not json</html>") },
	})
	_, err := Run(context.Background(), testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("err = %v want decode 失败", err)
	}
	if rec.len() != 1 {
		t.Fatalf("requests = %d want 1", rec.len())
	}
}

// TestClientNetworkRetry 网络错（连接即断）也走满重试后失败。
func TestClientNetworkRetry(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()
	var dials int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&dials, 1)
			conn.Close() // 每次连接立即断开→网络错
		}
	}()
	_, err = Run(context.Background(), testClient("http://"+l.Addr().String()), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if err == nil {
		t.Fatal("网络错必须报 error")
	}
	if n := atomic.LoadInt32(&dials); n != 4 {
		t.Fatalf("dials = %d want 4（网络错重试到耗尽）", n)
	}
}

// TestRunContextCancel ctx 超时：立即中止不吃退避不重试。
func TestRunContextCancel(t *testing.T) {
	s, _ := apiServer(t, []func(w http.ResponseWriter){
		func(w http.ResponseWriter) { time.Sleep(200 * time.Millisecond) },
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := Run(ctx, testClient(s.URL), RunRequest{
		System: "s", Prompt: "p", Limits: Limits{MaxTurns: 3, BudgetTokens: 10000},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v want DeadlineExceeded", err)
	}
}

// TestRunInvalidLimits 零值 Limits 拒跑（硬顶不可被零值静默失效）。
func TestRunInvalidLimits(t *testing.T) {
	s, _ := apiServer(t, nil)
	if _, err := Run(context.Background(), testClient(s.URL), RunRequest{
		Limits: Limits{BudgetTokens: 100}, Prompt: "p",
	}); err == nil || !strings.Contains(err.Error(), "MaxTurns") {
		t.Fatalf("MaxTurns=0 应拒跑，err=%v", err)
	}
	if _, err := Run(context.Background(), testClient(s.URL), RunRequest{
		Limits: Limits{MaxTurns: 1}, Prompt: "p",
	}); err == nil || !strings.Contains(err.Error(), "BudgetTokens") {
		t.Fatalf("BudgetTokens=0 应拒跑，err=%v", err)
	}
	if _, err := Run(context.Background(), nil, RunRequest{
		Limits: Limits{MaxTurns: 1, BudgetTokens: 100}, Prompt: "p",
	}); err == nil {
		t.Fatal("nil Client 应拒跑")
	}
}

// TestClientStringRedactsKey String 脱敏（key 状态化，值禁出现）。
func TestClientStringRedactsKey(t *testing.T) {
	c := NewClient("https://example.invalid", "real-secret-key", "GLM-5.3")
	s := c.String()
	if strings.Contains(s, "real-secret-key") {
		t.Errorf("String 泄漏 key: %s", s)
	}
	if !strings.Contains(s, "GLM-5.3") || !strings.Contains(s, "example.invalid") {
		t.Errorf("String 应保留诊断信息: %s", s)
	}
}
