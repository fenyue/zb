package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRT 是注入用的 RoundTripper：测试通过 httptrace.ContextClientTrace 手动
// 触发 GotConn / WroteRequest 来模拟连接与写出阶段，不依赖真实网络与真实时间。
type fakeRT func(*http.Request) (*http.Response, error)

func (f fakeRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func sseResp(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func statusResp(code int) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}
}

func traceOf(t *testing.T, req *http.Request) *httptrace.ClientTrace {
	t.Helper()
	tr := httptrace.ContextClientTrace(req.Context())
	if tr == nil {
		t.Fatal("上游请求上下文没有 httptrace.ClientTrace")
	}
	return tr
}

// TestRetryCallConnectTimeoutThenSuccess 是验收线①的核心用例：KindCall 的
// 连接阶段（未触发 GotConn）首次超时，第二次成功；断言尝试 2 次且时限序列
// 恰为 30ms→60ms。
func TestRetryCallConnectTimeoutThenSuccess(t *testing.T) {
	var calls atomic.Int32
	var infos []AttemptInfo
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n\n"), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{
		ConnectTimeouts: []time.Duration{30 * time.Millisecond, 60 * time.Millisecond},
		CallHardCap:     2 * time.Second,
	}
	final, status, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), nil,
		func(i AttemptInfo) { infos = append(infos, i) })
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if !strings.Contains(string(final), `"ok":true`) {
		t.Errorf("final = %s, want 包含 result", final)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("尝试次数 = %d, want 2", got)
	}
	if len(infos) != 2 {
		t.Fatalf("onAttempt 次数 = %d, want 2", len(infos))
	}
	if infos[0].Attempt != 1 || infos[0].Limit != 30*time.Millisecond || infos[0].Phase != "connect" || infos[0].Err == nil {
		t.Errorf("首次尝试 = %+v, want attempt=1 limit=30ms phase=connect 且 Err 非空", infos[0])
	}
	if infos[1].Attempt != 2 || infos[1].Limit != 60*time.Millisecond || infos[1].Err != nil {
		t.Errorf("第二次尝试 = %+v, want attempt=2 limit=60ms 且 Err 为空", infos[1])
	}
}

// TestRetryCallNotRetriedAfterWrite 证明副作用边界：WroteRequest 已触发后即使
// 请求失败也只尝试 1 次（不重复搜索/计费），且错误文本不含 URL 查询串密钥。
func TestRetryCallNotRetriedAfterWrite(t *testing.T) {
	const secret = "sk-live-supersecret"
	var calls atomic.Int32
	var infos []AttemptInfo
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return nil, errors.New("write failed for " + req.URL.String())
	})
	u := &Upstream{URL: "http://upstream.test/mcp?api_key=" + secret, Client: &http.Client{Transport: fake}}
	p := Policy{
		ConnectTimeouts: []time.Duration{time.Second, time.Second},
		CallHardCap:     2 * time.Second,
	}
	_, _, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), nil,
		func(i AttemptInfo) { infos = append(infos, i) })
	if err == nil {
		t.Fatal("期望失败，实际 nil")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("已写出后尝试次数 = %d, want 1", got)
	}
	if len(infos) != 1 {
		t.Errorf("onAttempt 次数 = %d, want 1", len(infos))
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("错误文本泄漏密钥: %v", err)
	}
}

// TestRetryControlStatusThenSuccess：幂等请求首次 503、第二次成功，断言 2 次。
func TestRetryControlStatusThenSuccess(t *testing.T) {
	var calls atomic.Int32
	var infos []AttemptInfo
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return statusResp(http.StatusServiceUnavailable), nil
		}
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp("data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[]}}\n\n"), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{
		ControlTimeouts: []time.Duration{30 * time.Millisecond, 60 * time.Millisecond},
		ControlBudget:   2 * time.Second,
	}
	final, status, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("2"),
		[]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), nil,
		func(i AttemptInfo) { infos = append(infos, i) })
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if !strings.Contains(string(final), `"tools"`) {
		t.Errorf("final = %s, want tools 列表", final)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("尝试次数 = %d, want 2", got)
	}
	if len(infos) != 2 {
		t.Fatalf("onAttempt 次数 = %d, want 2", len(infos))
	}
	if infos[0].Status != http.StatusServiceUnavailable || infos[0].Phase != "status" {
		t.Errorf("首次尝试 = %+v, want status=503 phase=status", infos[0])
	}
	if infos[0].Limit != 30*time.Millisecond || infos[1].Limit != 60*time.Millisecond {
		t.Errorf("时限序列 = [%s %s], want [30ms 60ms]", infos[0].Limit, infos[1].Limit)
	}
}

// TestRetryControlAuthNotRetried：401 只尝试 1 次且命中 ErrUpstreamAuth。
func TestRetryControlAuthNotRetried(t *testing.T) {
	var calls atomic.Int32
	var infos []AttemptInfo
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		return statusResp(http.StatusUnauthorized), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{
		ControlTimeouts: []time.Duration{time.Second, time.Second},
		ControlBudget:   2 * time.Second,
	}
	_, status, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("3"),
		[]byte(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`), nil,
		func(i AttemptInfo) { infos = append(infos, i) })
	if !errors.Is(err, ErrUpstreamAuth) {
		t.Fatalf("err = %v, want ErrUpstreamAuth", err)
	}
	if status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", status)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("尝试次数 = %d, want 1", got)
	}
	if len(infos) != 1 {
		t.Errorf("onAttempt 次数 = %d, want 1", len(infos))
	}
}

// TestRetryControlResponseTimeout：已建连但等响应超时（响应阶段），幂等请求重试。
func TestRetryControlResponseTimeout(t *testing.T) {
	var calls atomic.Int32
	var infos []AttemptInfo
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			traceOf(t, req).GotConn(httptrace.GotConnInfo{})
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp("data: {\"jsonrpc\":\"2.0\",\"id\":4,\"result\":{\"ok\":true}}\n\n"), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{
		ControlTimeouts: []time.Duration{30 * time.Millisecond, time.Second},
		ControlBudget:   2 * time.Second,
	}
	_, _, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("4"),
		[]byte(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`), nil,
		func(i AttemptInfo) { infos = append(infos, i) })
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("尝试次数 = %d, want 2", got)
	}
	if len(infos) != 2 {
		t.Fatalf("onAttempt 次数 = %d, want 2", len(infos))
	}
	if infos[0].Phase != "response" || infos[0].Err == nil {
		t.Errorf("首次尝试 = %+v, want phase=response 且 Err 非空", infos[0])
	}
}

// TestRoundTripForwardsNotificationBeforeFinal：流里先 notification 再最终响应；
// notification 交给 emit，最终响应按 id 返回且不重复 emit。
func TestRoundTripForwardsNotificationBeforeFinal(t *testing.T) {
	body := "event: message\n" +
		"data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"seq\":1}}\n\n" +
		"event: message\n" +
		"data: {\"jsonrpc\":\"2.0\",\"id\":\"abc\",\"result\":{\"content\":[]}}\n\n"
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp(body), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ConnectTimeouts: []time.Duration{time.Second}, CallHardCap: 2 * time.Second}
	var emitted []string
	final, _, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage(`"abc"`),
		[]byte(`{"jsonrpc":"2.0","id":"abc","method":"tools/call"}`),
		func(msg json.RawMessage) { emitted = append(emitted, string(msg)) }, nil)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if len(emitted) != 1 || !strings.Contains(emitted[0], "notifications/progress") {
		t.Fatalf("emit = %q, want 恰好一条 progress notification", emitted)
	}
	var probe struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(final, &probe); err != nil {
		t.Fatalf("解析 final: %v", err)
	}
	if !sameID(probe.ID, json.RawMessage(`"abc"`)) {
		t.Errorf("final id = %s, want \"abc\"", probe.ID)
	}
	if strings.Contains(string(final), "notifications/progress") {
		t.Errorf("final 混入了 notification: %s", final)
	}
}

// TestRoundTripIgnoresTrailingPartialEvent：拿到最终响应后主动停流，缓冲区里
// 残留的半个事件不得把成功覆盖成解码错误。
func TestRoundTripIgnoresTrailingPartialEvent(t *testing.T) {
	body := "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n\ndata: {\"partial"
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp(body), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ConnectTimeouts: []time.Duration{time.Second}, CallHardCap: 2 * time.Second}
	final, _, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), nil, nil)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if !strings.Contains(string(final), `"ok":true`) {
		t.Errorf("final = %s, want 已拿到最终响应", final)
	}
}

// TestRoundTripNoMatchingResponse：流结束但没有匹配 id 时返回 ErrNoResponse。
func TestRoundTripNoMatchingResponse(t *testing.T) {
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ConnectTimeouts: []time.Duration{time.Second}, CallHardCap: 2 * time.Second}
	_, _, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), nil, nil)
	if !errors.Is(err, ErrNoResponse) {
		t.Fatalf("err = %v, want ErrNoResponse", err)
	}
}

// TestRoundTripParentCancelNoRetry：父 ctx 取消立即返回，不再重试。
func TestRoundTripParentCancelNoRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	var once sync.Once
	var calls atomic.Int32
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		once.Do(func() { close(started) })
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	go func() {
		<-started
		cancel()
	}()
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ConnectTimeouts: []time.Duration{time.Second, time.Second}, CallHardCap: 2 * time.Second}
	_, _, err := u.RoundTrip(ctx, p, KindCall, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`), nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("尝试次数 = %d, want 1（父 ctx 取消不得重试）", got)
	}
}

// TestStatusErrorCarriesCode：非重试类 5xx 可通过 errors.As 取回状态码。
func TestStatusErrorCarriesCode(t *testing.T) {
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		return statusResp(http.StatusInternalServerError), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ControlTimeouts: []time.Duration{time.Second}, ControlBudget: time.Second}
	_, status, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("5"),
		[]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`), nil, nil)
	if !errors.Is(err, ErrUpstreamStatus) {
		t.Fatalf("err = %v, want ErrUpstreamStatus", err)
	}
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusInternalServerError {
		t.Fatalf("err = %v, want *StatusError{Code:500}", err)
	}
	if status != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", status)
	}
}

// errBody 在返回一段前缀后制造读中断（模拟 SSE 流中途断开）。
type errBody struct {
	first []byte
	err   error
}

func (b *errBody) Read(p []byte) (int, error) {
	if len(b.first) > 0 {
		n := copy(p, b.first)
		b.first = b.first[n:]
		return n, nil
	}
	return 0, b.err
}

func (b *errBody) Close() error { return nil }

// TestRetryControl5xxThenSuccess：除 502/503/504 外的 5xx（500）也重试。
func TestRetryControl5xxThenSuccess(t *testing.T) {
	var calls atomic.Int32
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return statusResp(http.StatusInternalServerError), nil
		}
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp("data: {\"jsonrpc\":\"2.0\",\"id\":5,\"result\":{\"ok\":true}}\n\n"), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ControlTimeouts: []time.Duration{30 * time.Millisecond, 60 * time.Millisecond}, ControlBudget: time.Second}
	if _, _, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("5"),
		[]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`), nil, nil); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("尝试次数 = %d, want 2（500 应重试）", got)
	}
}

// TestRetryCall503NotRetried：KindCall 收到 503 也不重发（避免重复计费）。
func TestRetryCall503NotRetried(t *testing.T) {
	var calls atomic.Int32
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return statusResp(http.StatusServiceUnavailable), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ConnectTimeouts: []time.Duration{time.Second, time.Second}, CallHardCap: 2 * time.Second}
	_, _, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage("6"),
		[]byte(`{"jsonrpc":"2.0","id":6,"method":"tools/call"}`), nil, nil)
	if err == nil {
		t.Fatal("503 应返回错误")
	}
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want StatusError 503", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("KindCall 503 尝试次数 = %d, want 1（绝不重发）", got)
	}
}

// TestRetryControlReadInterrupted：2xx 应答流中途读断，幂等请求整次重试。
func TestRetryControlReadInterrupted(t *testing.T) {
	var calls atomic.Int32
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &errBody{
					first: []byte("data: {\"jsonrpc\":\"2.0\",\"id\":7,\"res"),
					err:   errors.New("connection reset by peer"),
				},
			}, nil
		}
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		return sseResp("data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"ok\":true}}\n\n"), nil
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ControlTimeouts: []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}, ControlBudget: time.Second}
	final, _, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("7"),
		[]byte(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`), nil, nil)
	if err != nil {
		t.Fatalf("读中断后应重试成功: %v", err)
	}
	if !strings.Contains(string(final), `"ok":true`) {
		t.Fatalf("final = %s", final)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("尝试次数 = %d, want 2（读中断应重试）", got)
	}
}

// TestRetryControlNeverConnectedPhase：整次超时发生在建连前，phase/文案必须
// 是 connect（不能报「响应阶段超时」）。
func TestRetryControlNeverConnectedPhase(t *testing.T) {
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ControlTimeouts: []time.Duration{30 * time.Millisecond}, ControlBudget: 200 * time.Millisecond}
	var infos []AttemptInfo
	_, _, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("8"),
		[]byte(`{"jsonrpc":"2.0","id":8,"method":"tools/list"}`), nil, func(i AttemptInfo) { infos = append(infos, i) })
	if err == nil {
		t.Fatal("期望超时错误")
	}
	if len(infos) != 1 || infos[0].Phase != "connect" {
		t.Fatalf("infos = %+v, want attempt=1 phase=connect", infos)
	}
	if !strings.Contains(infos[0].Err.Error(), "连接阶段超时") {
		t.Fatalf("错误文案 = %v, want 连接阶段超时", infos[0].Err)
	}
}

// TestCallHardCapMessage：tools/call 硬保护触发时单独提示，不冒充 10s 尝试超时。
func TestCallHardCapMessage(t *testing.T) {
	var calls atomic.Int32
	fake := fakeRT(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		tr := traceOf(t, req)
		tr.GotConn(httptrace.GotConnInfo{})
		tr.WroteRequest(httptrace.WroteRequestInfo{})
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	u := &Upstream{URL: "http://upstream.test/mcp", Client: &http.Client{Transport: fake}}
	p := Policy{ConnectTimeouts: []time.Duration{time.Second, time.Second}, CallHardCap: 40 * time.Millisecond}
	_, _, err := u.RoundTrip(context.Background(), p, KindCall, json.RawMessage("9"),
		[]byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call"}`), nil, nil)
	if err == nil {
		t.Fatal("期望硬保护错误")
	}
	if !errors.Is(err, ErrCallHardCap) {
		t.Fatalf("err = %v, want ErrCallHardCap", err)
	}
	if !strings.Contains(err.Error(), "硬保护") {
		t.Fatalf("错误文案 = %v, want 含「硬保护」", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("尝试次数 = %d, want 1", got)
	}
}

// TestSameID：按 JSON 语义比较 id（忽略空白，number 与 string 不同）。
func TestSameID(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{`1`, ` 1 `, true},
		{`"a b"`, `"a b"`, true},
		{`1`, `"1"`, false},
		{`{"k":1}`, `{ "k" : 1 }`, true},
		{`bad`, `bad`, false},
	}
	for _, tc := range cases {
		if got := sameID(json.RawMessage(tc.a), json.RawMessage(tc.b)); got != tc.want {
			t.Errorf("sameID(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestRoundTripRealTransport：走真实 httptest 服务器与真实 http.Transport，
// 验证 httptrace 接线在非注入路径上同样成立（正常成功路径）。
func TestRoundTripRealTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		if got := r.Header.Get("Accept"); got != acceptHeader {
			t.Errorf("Accept = %q, want %q", got, acceptHeader)
		}
		if got := r.Header.Get("User-Agent"); got == "" {
			t.Error("缺少 User-Agent")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[]}}\n\n"); err != nil {
			t.Errorf("写响应: %v", err)
		}
	}))
	defer srv.Close()

	u := &Upstream{
		URL:    srv.URL + "/mcp?token=real-secret",
		Client: &http.Client{Transport: &http.Transport{Proxy: nil}},
	}
	var infos []AttemptInfo
	final, status, err := u.RoundTrip(context.Background(), DefaultPolicy(), KindControl, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil,
		func(i AttemptInfo) { infos = append(infos, i) })
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if !strings.Contains(string(final), `"tools"`) {
		t.Errorf("final = %s, want tools", final)
	}
	if len(infos) != 1 || infos[0].Phase != "response" || infos[0].Err != nil {
		t.Fatalf("onAttempt = %+v, want 1 次且 phase=response", infos)
	}
}

// TestDefaultClientDoesNotFollowRedirects 锁定默认客户端不跟随重定向：3xx 一律
// 按 ErrUpstreamStatus 返回且只打一次上游，不把请求体转发到未知地址。
func TestDefaultClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()

	u := &Upstream{URL: srv.URL + "/mcp"} // Client 为 nil → 包内默认客户端
	p := Policy{ControlTimeouts: []time.Duration{time.Second}, ControlBudget: time.Second}
	_, status, err := u.RoundTrip(context.Background(), p, KindControl, json.RawMessage("1"),
		[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil, nil)
	if !errors.Is(err, ErrUpstreamStatus) {
		t.Fatalf("err = %v, want ErrUpstreamStatus", err)
	}
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusFound {
		t.Fatalf("err = %v, want *StatusError{Code:302}", err)
	}
	if status != http.StatusFound {
		t.Errorf("status = %d, want 302", status)
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("上游请求次数 = %d, want 1（默认客户端不得跟随重定向）", got)
	}
}
