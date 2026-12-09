package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// Kind 区分上游请求的副作用语义：只有幂等请求允许整次重试。
type Kind int

const (
	// KindControl 是幂等请求（initialize、tools/list 等）：整次尝试受时限约束，可重试。
	KindControl Kind = iota
	// KindCall 是 tools/call：请求一经写出不得重发，避免重复搜索与重复计费。
	KindCall
)

// String 返回日志里的稳定名称。
func (k Kind) String() string {
	switch k {
	case KindControl:
		return "control"
	case KindCall:
		return "call"
	default:
		return fmt.Sprintf("kind(%d)", int(k))
	}
}

// 哨兵错误。调用方一律用 errors.Is 判定；错误文本不含 URL、请求头或应答体。
var (
	// ErrUpstreamAuth：上游返回 401/403，不重试、不缓存。
	ErrUpstreamAuth = errors.New("上游鉴权失败")
	// ErrUpstreamStatus：上游返回其它异常 HTTP 状态；用 errors.As 取 *StatusError 拿状态码。
	ErrUpstreamStatus = errors.New("上游返回异常状态")
	// ErrNoResponse：应答流结束但没有匹配 id 的响应（KindControl 可重试）。
	ErrNoResponse = errors.New("上游应答中没有匹配 id 的响应")
	// ErrCallHardCap：tools/call 超过桥接侧硬保护（不是一次普通尝试超时，
	// 调用方/日志不应把它说成「第 N 次尝试 10s」）。
	ErrCallHardCap = errors.New("tools/call 超过桥接硬保护")
)

// StatusError 携带上游 HTTP 状态码，可通过 errors.Is(err, ErrUpstreamStatus) 判定，
// 通过 errors.As(err, &StatusError{}) 取回 Code。Msg 绝不携带应答体内容。
type StatusError struct {
	Code int
	Msg  string
}

// Error 实现 error。
func (e *StatusError) Error() string {
	msg := e.Msg
	if msg == "" {
		msg = http.StatusText(e.Code)
	}
	return fmt.Sprintf("上游 HTTP %d: %s", e.Code, msg)
}

// Unwrap 让 errors.Is(err, ErrUpstreamStatus) 成立。
func (e *StatusError) Unwrap() error { return ErrUpstreamStatus }

// Upstream 描述一个远程 HTTP MCP 上游。
type Upstream struct {
	URL     string
	Headers map[string]string
	Client  *http.Client // nil 时用包内默认客户端（直连、不读环境变量代理）
}

// AttemptInfo 是单次尝试结束后的观测值，供留痕与测试断言。
type AttemptInfo struct {
	Attempt int           // 从 1 开始
	Limit   time.Duration // 本次尝试使用的时限
	Phase   string        // "connect" | "response" | "status"
	Status  int           // HTTP 状态码，传输层失败为 0
	Err     error
	Elapsed time.Duration
}

const (
	// userAgent：上游在 Cloudflare 之后，历史记录里缺 UA 曾被 403，固定带浏览器式 UA。
	userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	// acceptHeader 同时接受普通 JSON 与 SSE，与今天 ZCode 直连的请求形态一致。
	acceptHeader = "application/json, text/event-stream"
	// jsonContentType 是 JSON-RPC 请求体类型。
	jsonContentType = "application/json"

	phaseConnect  = "connect"
	phaseResponse = "response"
	phaseStatus   = "status"
)

// defaultClient 是 Upstream.Client 为 nil 时的客户端。
// 不设 Client.Timeout（时限全走 ctx）；Proxy 显式为 nil，保持直连、不受环境
// 变量代理影响（与今天 ZCode 直连 exa 的路径一致）。不跟随重定向：MCP 端点
// 不应 3xx，跟随会把请求体（可能含密钥与副作用）发往未知地址，3xx 一律按
// ErrUpstreamStatus 回报。
var defaultClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: true,
	},
}

// RoundTrip 发一条 JSON-RPC 请求。
//
// KindCall：只对连接阶段（到 httptrace.GotConn 为止）设 ConnectTimeouts[i] 时限；
// 仅当请求尚未写出（WroteRequest 未触发）时才重试，已写出后任何失败都不重发。
// KindControl：整次尝试受 min(ControlTimeouts[i], 剩余 ControlBudget) 约束；传输错误、
// 尝试超时、HTTP 429/全部 5xx、应答流中途读断与 ErrNoResponse 可重试。
// 2xx 应答交给 DecodeBody 解码：非最终消息交给 emit，id 匹配的那条作为 final 返回。
// 父 ctx 取消立即返回且不再重试；每次尝试结束调用 onAttempt（可为 nil）。
func (u *Upstream) RoundTrip(ctx context.Context, p Policy, kind Kind, id json.RawMessage, body []byte,
	emit func(json.RawMessage), onAttempt func(AttemptInfo)) (final json.RawMessage, httpStatus int, err error) {
	if u == nil {
		return nil, 0, errors.New("上游未配置")
	}
	if u.URL == "" {
		return nil, 0, errors.New("上游 URL 为空")
	}
	if len(bytes.TrimSpace(id)) == 0 {
		return nil, 0, errors.New("请求 id 不能为空")
	}
	var seq []time.Duration
	switch kind {
	case KindControl:
		seq = p.ControlTimeouts
	case KindCall:
		seq = p.ConnectTimeouts
	default:
		return nil, 0, fmt.Errorf("未知的请求类型 %d", int(kind))
	}
	if len(seq) == 0 {
		return nil, 0, errors.New("重试策略没有可用的尝试时限")
	}
	for i, d := range seq {
		if d <= 0 {
			return nil, 0, fmt.Errorf("重试策略第 %d 次尝试时限非正: %s", i+1, d)
		}
	}
	client := u.Client
	if client == nil {
		client = defaultClient
	}

	// KindCall 整体硬保护：远大于调用方上限，只用于防止调用方放弃后 goroutine 悬空。
	baseCtx := ctx
	if kind == KindCall && p.CallHardCap > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.CallHardCap)
		defer cancel()
	}

	var budgetDeadline time.Time
	if kind == KindControl && p.ControlBudget > 0 {
		budgetDeadline = time.Now().Add(p.ControlBudget)
	}

	var lastErr error
	var lastStatus int
	for i, baseLimit := range seq {
		if cerr := ctx.Err(); cerr != nil {
			return nil, lastStatus, abortError(baseCtx, kind, p, cerr)
		}
		limit := baseLimit
		if !budgetDeadline.IsZero() {
			remaining := time.Until(budgetDeadline)
			if remaining <= 0 {
				break // 预算耗尽：不再发起新尝试
			}
			if limit > remaining {
				limit = remaining
			}
		}
		started := time.Now()
		res := u.doAttempt(ctx, client, kind, id, body, emit, limit)
		elapsed := time.Since(started)
		if onAttempt != nil {
			onAttempt(AttemptInfo{
				Attempt: i + 1,
				Limit:   limit,
				Phase:   res.phase,
				Status:  res.status,
				Err:     res.err,
				Elapsed: elapsed,
			})
		}
		if res.err == nil {
			return res.final, res.status, nil
		}
		lastErr, lastStatus = res.err, res.status
		if cerr := ctx.Err(); cerr != nil {
			return nil, res.status, abortError(baseCtx, kind, p, cerr)
		}
		if !res.retry {
			return nil, res.status, res.err
		}
		// 尝试之间不额外等待：20s 的超时值本身即退避。
	}
	if lastErr == nil {
		lastErr = errors.New("上游请求在总预算内未能发起任何尝试")
	}
	return nil, lastStatus, lastErr
}

// abortError 把上下文中止转成调用方可见的错误：KindCall 时区分「桥接硬保护
// 触发」与「调用方主动取消」，前者必须显式点名（否则看起来像上游 10s 超时）。
func abortError(baseCtx context.Context, kind Kind, p Policy, cerr error) error {
	if kind == KindCall && p.CallHardCap > 0 && errors.Is(cerr, context.DeadlineExceeded) && baseCtx.Err() == nil {
		return fmt.Errorf("%w %s（未重发）: %w", ErrCallHardCap, p.CallHardCap, cerr)
	}
	return fmt.Errorf("上游请求中止: %w", cerr)
}

// attemptResult 是一次尝试的完整结果；retry 由 doAttempt 按副作用边界预先判定。
type attemptResult struct {
	final  json.RawMessage
	status int
	err    error
	phase  string
	retry  bool
}

// doAttempt 执行一次上游请求。limit 的含义随 kind 变化：KindCall 为连接阶段时限，
// KindControl 为整次尝试时限（直接挂到上下文上，连接与等响应共同受约束）。
func (u *Upstream) doAttempt(parent context.Context, client *http.Client, kind Kind, id, body []byte,
	emit func(json.RawMessage), limit time.Duration) attemptResult {
	var (
		attCtx context.Context
		cancel context.CancelFunc
	)
	if kind == KindControl {
		attCtx, cancel = context.WithTimeout(parent, limit)
	} else {
		attCtx, cancel = context.WithCancel(parent)
	}
	defer cancel()

	var gotConn atomic.Bool
	var wrote atomic.Bool
	var connectTimedOut atomic.Bool

	// KindCall 的连接阶段计时：从本次尝试开始到 GotConn 为止；GotConn 后必须停表防泄漏。
	var timer *time.Timer
	if kind == KindCall {
		timer = time.AfterFunc(limit, func() {
			if gotConn.Load() {
				return
			}
			connectTimedOut.Store(true)
			cancel()
		})
		defer timer.Stop()
	}
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			gotConn.Store(true)
			if timer != nil {
				timer.Stop()
			}
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			// 只要回调触发过就视为「可能已写出」：宁可少一次重试，也不重复计费。
			wrote.Store(true)
		},
	}
	reqCtx := httptrace.WithClientTrace(attCtx, trace)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u.URL, bytes.NewReader(body))
	if err != nil {
		return attemptResult{
			err:   fmt.Errorf("构造上游请求失败: %w", u.sanitize(err)),
			phase: phaseConnect,
		}
	}
	req.Header.Set("Content-Type", jsonContentType)
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("User-Agent", userAgent)
	for k, v := range u.Headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		// 失败阶段按已发生的网络进度判定：GotConn 之前=connect；之后未写出=
		// write（KindControl 整次时限可能在写出途中到期）；写出后=response。
		phase := phaseConnect
		timeoutMsg := fmt.Sprintf("连接阶段超时（%s）", limit)
		if gotConn.Load() {
			phase = phaseResponse
			if wrote.Load() {
				timeoutMsg = fmt.Sprintf("响应阶段超时（%s）", limit)
			} else {
				timeoutMsg = fmt.Sprintf("请求写出阶段超时（%s）", limit)
			}
		}
		switch {
		case parent.Err() != nil:
			return attemptResult{err: parent.Err(), phase: phase}
		case connectTimedOut.Load():
			return attemptResult{
				err:   fmt.Errorf("连接阶段超时（%s）: %w", limit, context.DeadlineExceeded),
				phase: phaseConnect,
				retry: !wrote.Load(),
			}
		case attCtx.Err() != nil:
			return attemptResult{
				err:   fmt.Errorf("%s: %w", timeoutMsg, attCtx.Err()),
				phase: phase,
				retry: kind == KindControl || !wrote.Load(),
			}
		default:
			return attemptResult{
				err:   fmt.Errorf("上游请求失败: %w", u.sanitize(err)),
				phase: phase,
				retry: kind == KindControl || !wrote.Load(),
			}
		}
	}
	defer resp.Body.Close()

	status := resp.StatusCode
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return attemptResult{
			status: status,
			phase:  phaseStatus,
			err:    fmt.Errorf("%w（HTTP %d，未重试）", ErrUpstreamAuth, status),
		}
	case status == http.StatusTooManyRequests || (status >= 500 && status <= 599):
		return attemptResult{
			status: status,
			phase:  phaseStatus,
			err:    &StatusError{Code: status},
			retry:  kind == KindControl, // KindCall 已写出，状态码可重试也不得重发
		}
	case status < 200 || status >= 300:
		return attemptResult{status: status, phase: phaseStatus, err: &StatusError{Code: status}}
	}

	// 2xx：边读边转发非最终消息；匹配 id 后置 stop，让 SSE 长连接在下一次 Read 时
	// 直接 EOF 返回，不必等上游关流（最终响应之后的内容一律不再转发）。
	stop := &atomic.Bool{}
	var final json.RawMessage
	decodeErr := DecodeBody(resp.Header.Get("Content-Type"), &stoppableReader{r: resp.Body, stop: stop},
		func(msg json.RawMessage) {
			if final != nil {
				return
			}
			var probe struct {
				ID json.RawMessage `json:"id"`
			}
			if uerr := json.Unmarshal(msg, &probe); uerr != nil {
				// 合法 JSON 但不是对象（如数组）：不可能是响应，原样转发。
				if emit != nil {
					emit(msg)
				}
				return
			}
			if len(probe.ID) > 0 && sameID(probe.ID, id) {
				final = append(json.RawMessage(nil), msg...)
				stop.Store(true)
				return
			}
			if emit != nil {
				emit(msg)
			}
		})
	if decodeErr != nil {
		// 拿到 final 后 stop 会让流在中途 EOF；缓冲区里可能残留半个事件，
		// 此时解码错误不得覆盖已到手的结果。
		if final != nil {
			return attemptResult{final: final, status: status, phase: phaseResponse}
		}
		if parent.Err() != nil {
			return attemptResult{status: status, phase: phaseResponse, err: parent.Err()}
		}
		if attCtx.Err() != nil {
			return attemptResult{
				status: status,
				phase:  phaseResponse,
				err:    fmt.Errorf("响应阶段超时（%s）: %w", limit, attCtx.Err()),
				retry:  kind == KindControl,
			}
		}
		return attemptResult{
			status: status,
			phase:  phaseResponse,
			err:    fmt.Errorf("解码上游应答: %w", decodeErr),
			// 2xx 已写出但应答流中断：幂等请求（initialize/tools/list）可整次
			// 重试；KindCall 仍绝不重发（避免重复计费）。
			retry: kind == KindControl,
		}
	}
	if final == nil {
		return attemptResult{
			status: status,
			phase:  phaseResponse,
			err:    fmt.Errorf("%w（HTTP %d）", ErrNoResponse, status),
			retry:  kind == KindControl,
		}
	}
	return attemptResult{final: final, status: status, phase: phaseResponse}
}

// sanitize 把错误文本里可能存在的 URL/头值明文替换为 <redacted>。
// 返回新 error 而不是包装原 error：原 error 的 Error() 带完整 URL，包装后一旦被
// 调用方打印就泄漏，脱敏必须在错误文本成型时完成（fail-closed）。
func (u *Upstream) sanitize(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(Scrub(err.Error(), SecretsFrom(u.URL, u.Headers)))
}

// sameID 按 JSON 语义比较两个 id（忽略空白；number 与 string 视为不同）。
func sameID(a, b json.RawMessage) bool {
	ca, err := compactRaw(a)
	if err != nil {
		return false
	}
	cb, err := compactRaw(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// compactRaw 去掉 JSON 中无意义的空白。
func compactRaw(raw json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, fmt.Errorf("压缩 JSON: %w", err)
	}
	return buf.Bytes(), nil
}

// stoppableReader 在 stop 置位后的下一次 Read 直接返回 io.EOF，
// 用于拿到最终响应后立即结束 SSE 解析，不依赖上游主动关流。
type stoppableReader struct {
	r    io.Reader
	stop *atomic.Bool
}

// Read 实现 io.Reader。
func (s *stoppableReader) Read(p []byte) (int, error) {
	if s.stop.Load() {
		return 0, io.EOF
	}
	return s.r.Read(p)
}
