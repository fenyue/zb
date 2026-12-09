package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shortPolicy 是测试用固定策略副本：所有时限压到毫秒级，整个包几秒内跑完。
func shortPolicy() Policy {
	return Policy{
		ConnectTimeouts: []time.Duration{50 * time.Millisecond, 100 * time.Millisecond},
		ControlTimeouts: []time.Duration{50 * time.Millisecond, 100 * time.Millisecond},
		ControlBudget:   500 * time.Millisecond,
		CallHardCap:     2 * time.Second,
		CacheTTL:        time.Hour,
		RefreshAfter:    time.Hour,
	}
}

// syncBuffer 是并发安全的 stderr 收集器（Run 的多个 goroutine 都会写日志）。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write 实现 io.Writer。
func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// String 返回已收集的文本。
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// bridgeHarness 把 Run 接在内存管道上：send 写一行 stdin，next 读一行 stdout。
// pump goroutine 持续排空 stdout——io.Pipe 无缓冲，不排空会把桥接的写阻塞。
type bridgeHarness struct {
	t       *testing.T
	inW     *io.PipeWriter
	runDone chan error
	cancel  context.CancelFunc
	stderr  *syncBuffer

	mu     sync.Mutex
	lines  []json.RawMessage
	bad    []string // 非 JSON 的 stdout 行原文（纯净性断言用）
	closed bool
	notify chan struct{}
}

func newHarness(t *testing.T, cfg Config) *bridgeHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &bridgeHarness{
		t:       t,
		inW:     inW,
		runDone: make(chan error, 1),
		cancel:  cancel,
		stderr:  &syncBuffer{},
		notify:  make(chan struct{}, 1),
	}
	go func() {
		h.runDone <- Run(ctx, inR, outW, h.stderr, cfg)
		outW.Close()
	}()
	go h.pump(outR)
	t.Cleanup(cancel)
	return h
}

// pump 持续读 stdout：合法行入队，非法行单独记录，EOF/关闭后置 closed。
func (h *bridgeHarness) pump(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			h.mu.Lock()
			h.lines = append(h.lines, append(json.RawMessage(nil), trimmed...))
			if !json.Valid(trimmed) {
				h.bad = append(h.bad, string(trimmed))
			}
			h.mu.Unlock()
			select {
			case h.notify <- struct{}{}:
			default:
			}
		}
		if err != nil {
			h.mu.Lock()
			h.closed = true
			h.mu.Unlock()
			select {
			case h.notify <- struct{}{}:
			default:
			}
			return
		}
	}
}

// next 在 d 内取一条 stdout 消息；没有返回 ok=false。
func (h *bridgeHarness) next(d time.Duration) (json.RawMessage, bool) {
	deadline := time.Now().Add(d)
	for {
		h.mu.Lock()
		if len(h.lines) > 0 {
			msg := h.lines[0]
			h.lines = h.lines[1:]
			h.mu.Unlock()
			return msg, true
		}
		closed := h.closed
		h.mu.Unlock()
		if closed {
			return nil, false
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return nil, false
		}
		select {
		case <-h.notify:
		case <-time.After(remain):
		}
	}
}

// mustNext 取一条消息，超时或非 JSON 直接判失败。
func (h *bridgeHarness) mustNext() json.RawMessage {
	h.t.Helper()
	msg, ok := h.next(2 * time.Second)
	if !ok {
		h.t.Fatalf("等待 stdout 超时；stderr:\n%s", h.stderr.String())
	}
	if !json.Valid(msg) {
		h.t.Fatalf("stdout 出现非 JSON 行: %q", msg)
	}
	return msg
}

// expectQuiet 断言 d 内 stdout 没有新消息。
func (h *bridgeHarness) expectQuiet(d time.Duration) {
	h.t.Helper()
	if msg, ok := h.next(d); ok {
		h.t.Fatalf("不应收到消息，实际收到: %s", msg)
	}
}

// badLines 返回所有非 JSON 的 stdout 行。
func (h *bridgeHarness) badLines() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.bad...)
}

func (h *bridgeHarness) send(line string) {
	h.t.Helper()
	if _, err := io.WriteString(h.inW, line+"\n"); err != nil {
		h.t.Fatalf("写 stdin: %v", err)
	}
}

// request 发一条 JSON-RPC 请求；params 为空表示省略。
func (h *bridgeHarness) request(id, method, params string) {
	h.t.Helper()
	line := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":%q`, id, method)
	if params != "" {
		line += `,"params":` + params
	}
	line += "}"
	h.send(line)
}

// stop 关闭 stdin 并等待 Run 返回。
func (h *bridgeHarness) stop() error {
	h.t.Helper()
	if err := h.inW.Close(); err != nil {
		h.t.Fatalf("关闭 stdin: %v", err)
	}
	select {
	case err := <-h.runDone:
		return err
	case <-time.After(3 * time.Second):
		h.t.Fatalf("Run 未在 3s 内返回；stderr:\n%s", h.stderr.String())
		return nil
	}
}

// stopNil 断言 EOF 后 Run 返回 nil。
func (h *bridgeHarness) stopNil() {
	h.t.Helper()
	if err := h.stop(); err != nil {
		h.t.Fatalf("Run 返回 %v, want nil；stderr:\n%s", err, h.stderr.String())
	}
}

// rpcReply 是测试侧的通用回包形态。
type rpcReply struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Method string `json:"method"`
}

func parseReply(t *testing.T, raw json.RawMessage) rpcReply {
	t.Helper()
	var r rpcReply
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("解析回包 %s: %v", raw, err)
	}
	return r
}

// upstreamReq 是测试侧解析上游请求体的形态。
type upstreamReq struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func decodeUpstreamReq(t *testing.T, r *http.Request) upstreamReq {
	t.Helper()
	var req upstreamReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("解析上游请求体: %v", err)
	}
	return req
}

// replySSE 以 SSE 形态回一条 JSON-RPC 消息。
func replySSE(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	if _, err := io.WriteString(w, "data: "+body+"\n\n"); err != nil {
		t.Errorf("写 SSE 应答: %v", err)
	}
}

func replyResult(t *testing.T, w http.ResponseWriter, id json.RawMessage, result string) {
	t.Helper()
	replySSE(t, w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result))
}

// initResultProbe 是 initialize 应答 result 的断言形态。
type initResultProbe struct {
	ProtocolVersion string                     `json:"protocolVersion"`
	Capabilities    map[string]json.RawMessage `json:"capabilities"`
	ServerInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"serverInfo"`
}

// TestServerDiscoverStaysLocal：server/discover 本地立即 -32601，上游零请求。
func TestServerDiscoverStaysLocal(t *testing.T) {
	var calls atomic.Int32
	cfg := Config{
		Name: "exa",
		Upstream: Upstream{
			URL: "http://127.0.0.1:1/mcp", // 已关闭端口，仅作占位
			Client: &http.Client{Transport: fakeRT(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("server/discover 不应请求上游")
			})},
		},
		Policy: shortPolicy(),
	}
	h := newHarness(t, cfg)
	h.request("1", "server/discover", `{}`)
	rep := parseReply(t, h.mustNext())
	if rep.Error == nil || rep.Error.Code != codeMethodNotFound {
		t.Fatalf("回包 = %+v, want error.code=%d", rep, codeMethodNotFound)
	}
	if !sameID(rep.ID, json.RawMessage("1")) {
		t.Errorf("回包 id = %s, want 1", rep.ID)
	}
	if got := calls.Load(); got != 0 {
		t.Errorf("上游请求次数 = %d, want 0", got)
	}
	h.stopNil()
}

// TestColdCacheInitializeFailOpenToolsListFailClosed：冷缓存 + 上游不可达时
// initialize 仍本地成功（fail-open），tools/list 无缓存可回则报 codeUpstream。
func TestColdCacheInitializeFailOpenToolsListFailClosed(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	var calls atomic.Int32
	cfg := Config{
		Name:  "exa",
		Cache: cache,
		Upstream: Upstream{
			URL: "http://upstream.invalid/mcp",
			Client: &http.Client{Transport: fakeRT(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("dial tcp: connection refused")
			})},
		},
		Policy: shortPolicy(),
	}
	h := newHarness(t, cfg)

	h.request("1", "initialize", `{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"zcode","version":"1"}}`)
	rep := parseReply(t, h.mustNext())
	if rep.Error != nil {
		t.Fatalf("initialize 应 fail-open，实际错误: %+v", rep.Error)
	}
	var probe initResultProbe
	if err := json.Unmarshal(rep.Result, &probe); err != nil {
		t.Fatalf("解析 initialize result: %v", err)
	}
	if probe.ProtocolVersion != bridgeProtocolVersion {
		t.Errorf("protocolVersion = %q, want %q", probe.ProtocolVersion, bridgeProtocolVersion)
	}
	if _, ok := probe.Capabilities["tools"]; !ok {
		t.Errorf("capabilities 缺 tools: %s", rep.Result)
	}
	if !strings.Contains(string(probe.Capabilities["tools"]), `"listChanged":true`) {
		t.Errorf("默认 capabilities.tools 应含 listChanged=true: %s", rep.Result)
	}
	if probe.ServerInfo.Name != "exa" || probe.ServerInfo.Version != bridgeVersion {
		t.Errorf("serverInfo = %+v, want name=exa version=%s", probe.ServerInfo, bridgeVersion)
	}

	h.request("2", "tools/list", "")
	rep2 := parseReply(t, h.mustNext())
	if rep2.Error == nil || rep2.Error.Code != codeUpstream {
		t.Fatalf("tools/list 回包 = %+v, want error.code=%d", rep2, codeUpstream)
	}
	if !strings.Contains(rep2.Error.Message, "上游不可达") {
		t.Errorf("错误文本 = %q, want 含「上游不可达」", rep2.Error.Message)
	}
	if calls.Load() == 0 {
		t.Error("冷缓存 tools/list 应至少请求一次上游")
	}
	h.stopNil()
}

// TestIntegrationCacheSurvivesOutage：有新鲜缓存且上游不可达时，initialize 与
// tools/list 都从缓存成功回放，且不发 tools/list_changed。
func TestIntegrationCacheSurvivesOutage(t *testing.T) {
	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	initRes := json.RawMessage(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"exa-search-server","version":"3.7.0"}}`)
	toolsRes := json.RawMessage(`{"tools":[{"name":"web_search_exa"},{"name":"web_fetch_exa"}]}`)
	if err := cache.Put(initRes, toolsRes, time.Now()); err != nil {
		t.Fatalf("Put: %v", err)
	}
	var calls atomic.Int32
	cfg := Config{
		Name:  "exa",
		Cache: cache,
		Upstream: Upstream{
			URL: "http://upstream.invalid/mcp",
			Client: &http.Client{Transport: fakeRT(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("dial tcp: connection refused")
			})},
		},
		Policy: shortPolicy(),
	}
	h := newHarness(t, cfg)

	h.request("1", "initialize", `{}`)
	rep := parseReply(t, h.mustNext())
	if rep.Error != nil {
		t.Fatalf("initialize 回放失败: %+v", rep.Error)
	}
	if !sameJSON(rep.Result, initRes) {
		t.Errorf("initialize result = %s, want 缓存原样 %s", rep.Result, initRes)
	}
	h.request("2", "tools/list", "")
	rep2 := parseReply(t, h.mustNext())
	if rep2.Error != nil {
		t.Fatalf("tools/list 回放失败: %+v", rep2.Error)
	}
	if !sameJSON(rep2.Result, toolsRes) {
		t.Errorf("tools/list result = %s, want 缓存原样 %s", rep2.Result, toolsRes)
	}
	h.expectQuiet(150 * time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Errorf("缓存新鲜时不应请求上游，实际 %d 次", got)
	}
	h.stopNil()
}

// TestIntegrationFirstFailThenSuccess：无缓存时 tools/list 首次 503、第二次
// 200，ZCode 拿到工具清单且上游恰被请求 2 次（initialize 1 次）。
func TestIntegrationFirstFailThenSuccess(t *testing.T) {
	var initCalls, toolsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		switch req.Method {
		case "initialize":
			initCalls.Add(1)
			replyResult(t, w, req.ID, `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`)
		case "tools/list":
			if toolsCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			replyResult(t, w, req.ID, `{"tools":[{"name":"web_search_exa"}]}`)
		default:
			t.Errorf("意外方法 %s", req.Method)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	cfg := Config{Name: "exa", Cache: cache, Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("1", "tools/list", "")
	rep := parseReply(t, h.mustNext())
	if rep.Error != nil {
		t.Fatalf("tools/list 失败: %+v", rep.Error)
	}
	if !strings.Contains(string(rep.Result), "web_search_exa") {
		t.Errorf("result = %s, want 含 web_search_exa", rep.Result)
	}
	if got := toolsCalls.Load(); got != 2 {
		t.Errorf("tools/list 上游请求次数 = %d, want 2", got)
	}
	if got := initCalls.Load(); got != 1 {
		t.Errorf("initialize 上游请求次数 = %d, want 1", got)
	}
	h.stopNil()
}

// TestIntegrationCallNotRetriedAfterWrite：tools/call 已被上游收到后桥接不再
// 重发（短 CallHardCap 收尾），只收到 1 次请求，ZCode 侧收到错误回包。
func TestIntegrationCallNotRetriedAfterWrite(t *testing.T) {
	var calls atomic.Int32
	received := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		once.Do(func() { close(received) })
		// 挂起：收到请求但不回响应。release 兜底让 httptest.Server.Close 不被卡死。
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	policy := shortPolicy()
	policy.CallHardCap = 150 * time.Millisecond
	cfg := Config{Name: "exa", Policy: policy, Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("7", "tools/call", `{"name":"web_search_exa","arguments":{"query":"x"}}`)
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("上游未收到 tools/call")
	}
	rep := parseReply(t, h.mustNext())
	if rep.Error == nil || rep.Error.Code != codeUpstream {
		t.Fatalf("回包 = %+v, want error.code=%d", rep, codeUpstream)
	}
	if !strings.Contains(rep.Error.Message, "硬保护") {
		t.Errorf("错误文本 = %q, want 含「硬保护」（不能冒充普通尝试超时）", rep.Error.Message)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("上游请求次数 = %d, want 1（请求已写出后不得重发）", got)
	}
	h.stopNil()
}

// TestIntegrationProgressBeforeFinal：上游先发 progress 通知再发结果；ZCode
// 按顺序收到通知与结果，结果 id 换回原 id（字符串与数字各测一次）。
func TestIntegrationProgressBeforeFinal(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"string_id", `"abc-req"`},
		{"number_id", `42`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req := decodeUpstreamReq(t, r)
				w.Header().Set("Content-Type", "text/event-stream")
				notif := `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":"t1","progress":1,"total":2}}`
				final := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"ok"}]}}`, req.ID)
				if _, err := io.WriteString(w, "data: "+notif+"\n\ndata: "+final+"\n\n"); err != nil {
					t.Errorf("写 SSE: %v", err)
				}
			}))
			defer srv.Close()

			cfg := Config{Name: "exa", Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
			h := newHarness(t, cfg)
			h.request(tc.id, "tools/call", `{"name":"web_fetch_exa","arguments":{"url":"http://x"}}`)

			first := parseReply(t, h.mustNext())
			if first.Method != "notifications/progress" {
				t.Fatalf("第一条 = %s, want progress 通知", first.Method)
			}
			if len(first.ID) != 0 {
				t.Errorf("通知不应带 id: %s", first.ID)
			}
			second := parseReply(t, h.mustNext())
			if second.Method != "" {
				t.Fatalf("第二条 = %s, want 最终结果", second.Method)
			}
			if !sameID(second.ID, json.RawMessage(tc.id)) {
				t.Errorf("结果 id = %s, want %s", second.ID, tc.id)
			}
			if !strings.Contains(string(second.Result), `"text":"ok"`) {
				t.Errorf("result = %s, want content ok", second.Result)
			}
			h.stopNil()
		})
	}
}

// waitCacheTools 轮询缓存直到条件成立（后台刷新完成后才继续断言）。
func waitCacheTools(t *testing.T, c *Cache, ok func(json.RawMessage) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		tools, _, present := c.ToolsList()
		if present && ok(tools) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待缓存刷新超时（present=%v tools=%s）", present, tools)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestIntegrationToolsListChanged：预置过期缓存，后台刷新拿到不同工具清单 →
// ZCode 收到 notifications/tools/list_changed；清单相同则收不到。
func TestIntegrationToolsListChanged(t *testing.T) {
	const oldInit = `{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"exa-search-server","version":"3.7.0"}}`
	run := func(t *testing.T, upstreamTools string) (*bridgeHarness, *Cache, time.Time) {
		t.Helper()
		cache, err := OpenCache(t.TempDir())
		if err != nil {
			t.Fatalf("OpenCache: %v", err)
		}
		old := time.Now().Add(-2 * time.Hour)
		if err := cache.Put(json.RawMessage(oldInit), json.RawMessage(`{"tools":[{"name":"old_tool"}]}`), old); err != nil {
			t.Fatalf("预置缓存: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := decodeUpstreamReq(t, r)
			switch req.Method {
			case "initialize":
				replyResult(t, w, req.ID, oldInit)
			case "tools/list":
				replyResult(t, w, req.ID, upstreamTools)
			default:
				t.Errorf("意外方法 %s", req.Method)
				w.WriteHeader(http.StatusTeapot)
			}
		}))
		t.Cleanup(srv.Close)
		cfg := Config{Name: "exa", Cache: cache, Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
		h := newHarness(t, cfg)
		h.request("1", "initialize", `{}`)
		rep := parseReply(t, h.mustNext())
		if rep.Error != nil {
			t.Fatalf("initialize 回放失败: %+v", rep.Error)
		}
		return h, cache, old
	}

	t.Run("changed", func(t *testing.T) {
		h, cache, _ := run(t, `{"tools":[{"name":"new_tool"}]}`)
		waitCacheTools(t, cache, func(tools json.RawMessage) bool {
			return strings.Contains(string(tools), "new_tool")
		})
		msg := parseReply(t, h.mustNext())
		if msg.Method != "notifications/tools/list_changed" {
			t.Fatalf("收到 %s, want notifications/tools/list_changed", msg.Method)
		}
		h.stopNil()
	})

	t.Run("unchanged", func(t *testing.T) {
		h, cache, old := run(t, `{"tools":[{"name":"old_tool"}]}`)
		waitCacheTools(t, cache, func(json.RawMessage) bool {
			_, at, ok := cache.ToolsList()
			return ok && at.After(old)
		})
		h.expectQuiet(150 * time.Millisecond)
		h.stopNil()
	})
}

// TestStdoutPurityUnderBadInputAndUpstream：非法输入行、上游非法应答等场景下，
// stdout 的每一行都必须能 json.Unmarshal。
func TestStdoutPurityUnderBadInputAndUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		if req.Method != "prompts/list" {
			t.Errorf("意外方法 %s", req.Method)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, "this is not json"); err != nil {
			t.Errorf("写非法应答: %v", err)
		}
	}))
	defer srv.Close()

	cfg := Config{Name: "exa", Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.send(`这不是 JSON`)
	h.send(``)                                                       // 空行跳过
	h.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`) // 握手收尾通知：忽略
	h.expectQuiet(50 * time.Millisecond)
	h.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	ping := parseReply(t, h.mustNext())
	if ping.Error != nil {
		t.Fatalf("ping 回包 = %+v, want 成功", ping.Error)
	}
	h.request("2", "prompts/list", "")
	rep := parseReply(t, h.mustNext())
	if rep.Error == nil || rep.Error.Code != codeUpstream {
		t.Fatalf("非法上游应答应回 codeUpstream，实际 %+v", rep)
	}
	if bad := h.badLines(); len(bad) > 0 {
		t.Errorf("stdout 出现非 JSON 行: %q", bad)
	}
	h.stopNil()
}

// TestEOFStopsInflightCall：有在飞 tools/call 时关闭 stdin，Run 在限定时间内返回 nil。
func TestEOFStopsInflightCall(t *testing.T) {
	received := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(received) })
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	cfg := Config{Name: "exa", Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("1", "tools/call", `{"name":"web_search_exa","arguments":{"query":"slow"}}`)
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("上游未收到 tools/call")
	}
	start := time.Now()
	if err := h.stop(); err != nil {
		t.Fatalf("Run 返回 %v, want nil；stderr:\n%s", err, h.stderr.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("EOF 收尾耗时 %s, want < 3s", elapsed)
	}
}

// TestUpstreamRPCErrorPassedThrough：上游 JSON-RPC error 原样透传，只换回原 id。
func TestUpstreamRPCErrorPassedThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		replySSE(t, w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32001,"message":"prompt missing","data":{"k":1}}}`, req.ID))
	}))
	defer srv.Close()

	cfg := Config{Name: "exa", Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request(`"zz"`, "prompts/list", "")
	raw := h.mustNext()
	rep := parseReply(t, raw)
	if rep.Error == nil || rep.Error.Code != -32001 || rep.Error.Message != "prompt missing" {
		t.Fatalf("回包 = %+v, want 原样透传 error{-32001}", rep)
	}
	if !sameID(rep.ID, json.RawMessage(`"zz"`)) {
		t.Errorf("回包 id = %s, want \"zz\"", rep.ID)
	}
	// error 对象正文（含 data 扩展字段）必须逐字节保留。
	if !strings.Contains(string(raw), `"data":{"k":1}`) {
		t.Errorf("error 对象未原样透传: %s", raw)
	}
	h.stopNil()
}

// TestRequestPanicYieldsInternalError：请求处理中 panic 收敛为该请求的 -32603，
// 桥接进程继续服务后续请求。
func TestRequestPanicYieldsInternalError(t *testing.T) {
	cfg := Config{
		Name: "exa",
		Upstream: Upstream{
			URL: "http://upstream.invalid/mcp",
			Client: &http.Client{Transport: fakeRT(func(*http.Request) (*http.Response, error) {
				panic("transport boom")
			})},
		},
		Policy: shortPolicy(),
	}
	h := newHarness(t, cfg)
	h.request("1", "prompts/list", "")
	rep := parseReply(t, h.mustNext())
	if rep.Error == nil || rep.Error.Code != codeInternal {
		t.Fatalf("panic 后回包 = %+v, want error.code=%d", rep, codeInternal)
	}
	h.request("2", "ping", "")
	ping := parseReply(t, h.mustNext())
	if ping.Error != nil {
		t.Fatalf("panic 后桥接应继续服务，ping 回包 = %+v", ping.Error)
	}
	h.stopNil()
}

// TestIntegrationConcurrentCallIDPairing：多个 tools/call 并发在飞、上游乱序
// 应答时，桥接必须按 id 把结果配回对应请求（不能串包）。
func TestIntegrationConcurrentCallIDPairing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		marker := strings.Trim(string(req.Params), `"`)
		if strings.Contains(marker, "slow") {
			time.Sleep(120 * time.Millisecond)
		}
		replyResult(t, w, req.ID, fmt.Sprintf(`{"echo":%q}`, marker))
	}))
	defer srv.Close()

	cfg := Config{Name: "exa", Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request(`"slow-id"`, "tools/call", `{"name":"web_fetch_exa","arguments":{"url":"slow"}}`)
	h.request(`"fast-id"`, "tools/call", `{"name":"web_fetch_exa","arguments":{"url":"fast"}}`)

	got := map[string]string{}
	for i := 0; i < 2; i++ {
		rep := parseReply(t, h.mustNext())
		if rep.Error != nil {
			t.Fatalf("回包错误: %+v", rep.Error)
		}
		got[string(rep.ID)] = string(rep.Result)
	}
	if !strings.Contains(got[`"fast-id"`], "fast") {
		t.Errorf("fast-id 结果串包: %v", got)
	}
	if !strings.Contains(got[`"slow-id"`], "slow") {
		t.Errorf("slow-id 结果串包: %v", got)
	}
	h.stopNil()
}

// TestIntegrationConcurrentToolsListSingleflight：冷缓存下两个 tools/list 并发
// 只打一轮上游（initialize/tools/list 各 1 次），两边都拿到同一清单。
func TestIntegrationConcurrentToolsListSingleflight(t *testing.T) {
	var initCalls, toolsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		switch req.Method {
		case "initialize":
			initCalls.Add(1)
			time.Sleep(20 * time.Millisecond) // 拉大并发窗口（须小于 ControlTimeouts[0]，否则正常重试会多算一次）
			replyResult(t, w, req.ID, `{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"fake","version":"1"}}`)
		case "tools/list":
			toolsCalls.Add(1)
			replyResult(t, w, req.ID, `{"tools":[{"name":"web_search_exa"}]}`)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Name: "exa", Cache: cache, Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("1", "tools/list", "")
	h.request("2", "tools/list", "")
	for i := 0; i < 2; i++ {
		rep := parseReply(t, h.mustNext())
		if rep.Error != nil {
			t.Fatalf("tools/list 回包错误: %+v", rep.Error)
		}
		if !strings.Contains(string(rep.Result), "web_search_exa") {
			t.Errorf("result = %s", rep.Result)
		}
	}
	if got := initCalls.Load(); got != 1 {
		t.Errorf("initialize 上游请求 = %d, want 1（singleflight）", got)
	}
	if got := toolsCalls.Load(); got != 1 {
		t.Errorf("tools/list 上游请求 = %d, want 1（singleflight）", got)
	}
	h.stopNil()
}

// TestIntegrationToolsListCursorBypassesCache：带 params（分页 cursor）的
// tools/list 不走缓存，原样打到上游并回上游结果。
func TestIntegrationToolsListCursorBypassesCache(t *testing.T) {
	var sawCursor atomic.Bool
	var toolsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		if req.Method != "tools/list" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		toolsCalls.Add(1)
		if strings.Contains(string(req.Params), "page2") {
			sawCursor.Store(true)
		}
		replyResult(t, w, req.ID, `{"tools":[{"name":"paged_exa"}],"nextCursor":"page3"}`)
	}))
	defer srv.Close()

	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Put(json.RawMessage(`{"protocolVersion":"x"}`),
		json.RawMessage(`{"tools":[{"name":"cached_exa"}]}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Name: "exa", Cache: cache, Policy: shortPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("9", "tools/list", `{"cursor":"page2"}`)
	rep := parseReply(t, h.mustNext())
	if rep.Error != nil {
		t.Fatalf("tools/list 回包错误: %+v", rep.Error)
	}
	if !strings.Contains(string(rep.Result), "paged_exa") {
		t.Fatalf("result = %s, want 上游分页结果（不得回缓存 cached_exa）", rep.Result)
	}
	if got := toolsCalls.Load(); got != 1 {
		t.Errorf("带参 tools/list 上游请求 = %d, want 1", got)
	}
	if !sawCursor.Load() {
		t.Error("上游未收到 cursor 参数")
	}
	h.stopNil()
}

// TestIntegrationToolsListEmptyParamsUsesCache：`"params":{}`（ZCode/TS SDK 的
// 无参形态，可带 _meta）必须回放缓存，不得绕过缓存同步打上游。
func TestIntegrationToolsListEmptyParamsUsesCache(t *testing.T) {
	var toolsCalls atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		if req.Method != "tools/list" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		toolsCalls.Add(1)
		<-release // 卡住上游：回包若来自上游就不可能在它返回前到达
		replyResult(t, w, req.ID, `{"tools":[{"name":"upstream_exa"}]}`)
	}))
	defer srv.Close()
	defer close(release)

	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Put(json.RawMessage(`{"protocolVersion":"x"}`),
		json.RawMessage(`{"tools":[{"name":"cached_exa"}]}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Name: "exa", Cache: cache, Policy: DefaultPolicy(), Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	for _, params := range []string{`{}`, `{"_meta":{"progressToken":1}}`, `null`} {
		h.request("9", "tools/list", params)
		rep := parseReply(t, h.mustNext())
		if rep.Error != nil {
			t.Fatalf("params=%s 回包错误: %+v", params, rep.Error)
		}
		if !strings.Contains(string(rep.Result), "cached_exa") {
			t.Errorf("params=%s result = %s, want 缓存 cached_exa", params, rep.Result)
		}
	}
	if got := toolsCalls.Load(); got != 0 {
		t.Errorf("缓存新鲜时无参 tools/list 不应打上游，实际 %d 次（后台刷新也不该发生：缓存未过 RefreshAfter）", got)
	}
	h.stopNil()
}

// TestIntegrationOversizeLineReturnsInvalidRequest：超过 64MB 的输入行若能
// 从头部提取 id，必须回 -32600 错误帧（否则请求方只能干等超时）。
func TestIntegrationOversizeLineReturnsInvalidRequest(t *testing.T) {
	cfg := Config{
		Name: "exa",
		Upstream: Upstream{
			URL: "http://upstream.invalid/mcp",
			Client: &http.Client{Transport: fakeRT(func(*http.Request) (*http.Response, error) {
				t.Error("超长行不应打上游")
				return nil, errors.New("unexpected")
			})},
		},
		Policy: shortPolicy(),
	}
	h := newHarness(t, cfg)
	huge := `{"jsonrpc":"2.0","id":77,"method":"tools/call","params":{"blob":"` +
		strings.Repeat("a", maxInputLineBytes+16) + `"}}`
	h.send(huge)
	rep := parseReply(t, h.mustNext())
	if rep.Error == nil || rep.Error.Code != codeInvalidRequest {
		t.Fatalf("回包 = %+v, want error.code=%d", rep, codeInvalidRequest)
	}
	if !sameID(rep.ID, json.RawMessage("77")) {
		t.Errorf("回包 id = %s, want 77", rep.ID)
	}
	h.stopNil()
}

// TestIntegrationRefreshRetrySucceedsAndNotifies：刷新失败后后台按短间隔重试，
// 成功且工具清单与缓存不同 → 发 notifications/tools/list_changed。
func TestIntegrationRefreshRetrySucceedsAndNotifies(t *testing.T) {
	oldBase, oldMax := refreshRetryBase, refreshRetryMax
	refreshRetryBase, refreshRetryMax = 20*time.Millisecond, 3
	defer func() { refreshRetryBase, refreshRetryMax = oldBase, oldMax }()

	var initCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeUpstreamReq(t, r)
		switch req.Method {
		case "initialize":
			// 第一轮刷新的两次尝试都失败 → 触发后台重试；重试轮成功。
			if initCalls.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			replyResult(t, w, req.ID, `{"protocolVersion":"2025-11-25","capabilities":{},"serverInfo":{"name":"fake","version":"1"}}`)
		case "tools/list":
			replyResult(t, w, req.ID, `{"tools":[{"name":"new_tool_exa"}]}`)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Put(json.RawMessage(`{"protocolVersion":"old"}`),
		json.RawMessage(`{"tools":[{"name":"old_tool_exa"}]}`), time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	policy := shortPolicy()
	policy.RefreshAfter = time.Millisecond // 缓存视为过期 → 后台刷新
	cfg := Config{Name: "exa", Cache: cache, Policy: policy, Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("1", "tools/list", "")
	rep := parseReply(t, h.mustNext())
	if rep.Error != nil || !strings.Contains(string(rep.Result), "old_tool_exa") {
		t.Fatalf("首次应回缓存旧清单: %+v %s", rep.Error, rep.Result)
	}

	// 等后台重试成功后的 list_changed 通知。
	deadline := time.Now().Add(3 * time.Second)
	sawNotify := false
	for time.Now().Before(deadline) {
		msg, ok := h.next(200 * time.Millisecond)
		if !ok {
			continue
		}
		parsed := parseReply(t, msg)
		if parsed.Method == "notifications/tools/list_changed" {
			sawNotify = true
			break
		}
	}
	if !sawNotify {
		t.Fatalf("未收到 notifications/tools/list_changed；stderr:\n%s", h.stderr.String())
	}
	h.request("2", "tools/list", "")
	rep2 := parseReply(t, h.mustNext())
	if !strings.Contains(string(rep2.Result), "new_tool_exa") {
		t.Fatalf("重试成功后 tools/list 应回新清单: %s", rep2.Result)
	}
	h.stopNil()
}

// TestIntegrationRefreshRetryStopsOnShutdown：进程退出（stdin EOF）后后台重试
// 必须停止，不再产生新的上游请求。
func TestIntegrationRefreshRetryStopsOnShutdown(t *testing.T) {
	oldBase, oldMax := refreshRetryBase, refreshRetryMax
	refreshRetryBase, refreshRetryMax = 20*time.Millisecond, 10
	defer func() { refreshRetryBase, refreshRetryMax = oldBase, oldMax }()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cache, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Put(json.RawMessage(`{"protocolVersion":"old"}`),
		json.RawMessage(`{"tools":[]}`), time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	policy := shortPolicy()
	policy.RefreshAfter = time.Millisecond
	cfg := Config{Name: "exa", Cache: cache, Policy: policy, Upstream: Upstream{URL: srv.URL + "/mcp"}}
	h := newHarness(t, cfg)
	h.request("1", "tools/list", "")
	_ = parseReply(t, h.mustNext())    // 缓存回包
	time.Sleep(120 * time.Millisecond) // 至少发生一轮后台重试
	h.stopNil()
	afterStop := calls.Load()
	time.Sleep(120 * time.Millisecond)
	if got := calls.Load(); got != afterStop {
		t.Fatalf("退出后仍有上游请求：stop 时 %d，120ms 后 %d（goroutine 泄漏）", afterStop, got)
	}
}
