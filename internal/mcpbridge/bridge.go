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
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// 桥接协议的固定数值。改行为必须同时改测试。
const (
	// maxInputLineBytes 是 stdio 单条输入上限：工具参数与搜索结果可达 MB 级，
	// 64MB 留足余量；超限整行丢弃并记日志，绝不截断后当 JSON 解析。
	maxInputLineBytes = 64 << 20
	// drainTimeout 是 stdin EOF 后等待在飞请求收尾的上限：桥接进程绑定 ZCode
	// 会话生命周期，收尾不能无限等。
	drainTimeout = 5 * time.Second
	// notifyTimeout 是上游通知转发的单次 POST 上限（通知不可重发、没有响应可等）。
	notifyTimeout = 10 * time.Second
	// notifyDrainBytes 是通知应答体最多丢弃的字节数（通知的应答体没有协议意义）。
	notifyDrainBytes = 1 << 20

	// codeUpstream 是上游传输层失败时桥接返回的 JSON-RPC 错误码：取服务端自定义
	// 段 -32000..-32099 内与 MCP 常用码（-3260x/-3270x）不冲突的值。
	codeUpstream = -32042
	// codeMethodNotFound 是 JSON-RPC 标准「方法不存在」。
	codeMethodNotFound = -32601
	// codeInvalidRequest 是 JSON-RPC 标准「请求无效」（超长行能提取 id 时回它）。
	codeInvalidRequest = -32600
	// codeInternal 是 JSON-RPC 标准「内部错误」。
	codeInternal = -32603

	// idProbeBytes 是超长行丢弃前保留的头部字节数：够找到 JSON-RPC 的 "id"
	// 字段就回一个错误帧，让请求方不必干等超时。
	idProbeBytes = 4096

	// bridgeProtocolVersion 是桥接对内与对上游声明的 MCP 协议版本。
	bridgeProtocolVersion = "2025-11-25"
	// bridgeVersion 是桥接自身版本标识（serverInfo.version 与上游 clientInfo.version）。
	bridgeVersion = "zb-bridge"

	// refreshInitParamsJSON 是桥接向上游 initialize 的固定 params（全部是编译期常量，
	// 故意不随 ZCode 转发的 params 变化：缓存的是上游真实 initialize 结果）。
	refreshInitParamsJSON = `{"protocolVersion":"` + bridgeProtocolVersion +
		`","capabilities":{},"clientInfo":{"name":"zb-bridge","version":"` + bridgeVersion + `"}}`
)

// Config 是 Run 的运行参数。
type Config struct {
	Name     string   // 服务器名：默认 initialize 应答的 serverInfo.name 与留痕的 server 字段
	Upstream Upstream // 远程 HTTP MCP 上游
	Cache    *Cache   // 可为 nil（不使用缓存；initialize 恒回内置默认）
	Policy   Policy   // 零值时取 DefaultPolicy()
	Log      *Logger  // 可为 nil（用 errw 构造一个只写 stderr 的）
}

// Run 阻塞运行 stdio 消息循环：in 每行一条 JSON-RPC；out 每行一条 JSON-RPC。
// stdin EOF → 取消在飞请求、最多等 5 秒排空、返回 nil。任何情况都不得向 out 写
// 非 JSON 内容（日志一律走 stderr / cfg.Log）；顶层 panic 记 stderr 后返回错误。
func Run(ctx context.Context, in io.Reader, out io.Writer, errw io.Writer, cfg Config) (err error) {
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("zb-bridge 顶层 panic: %v", r)
			if cfg.Log != nil {
				cfg.Log.Error(msg)
			} else if errw != nil {
				writeStderr(errw, singleLine(Scrub(msg, SecretsFrom(cfg.Upstream.URL, cfg.Upstream.Headers)))+"\n")
			}
			err = fmt.Errorf("桥接内部异常: %v", r)
		}
	}()
	return runBridge(ctx, in, out, errw, cfg)
}

// runBridge 是 Run 的主体（panic 收敛在 Run 的外层解包）。
func runBridge(ctx context.Context, in io.Reader, out io.Writer, errw io.Writer, cfg Config) error {
	if in == nil || out == nil {
		return errors.New("桥接的 in/out 不能为 nil")
	}
	if cfg.Upstream.URL == "" {
		return errors.New("上游 URL 为空（应先运行 zb bridge adopt <name>）")
	}
	policy := cfg.Policy
	if policyIsZero(policy) {
		policy = DefaultPolicy()
	}
	secrets := SecretsFrom(cfg.Upstream.URL, cfg.Upstream.Headers)
	logger := cfg.Log
	if logger == nil {
		logger = NewLogger(errw, "", cfg.Name, secrets)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel() // 兜底：任何返回路径都取消在飞请求

	b := &bridge{
		cfg:     cfg,
		policy:  policy,
		log:     logger,
		secrets: secrets,
		out:     &frameWriter{w: out},
		runCtx:  runCtx,
		cancel:  cancel,
	}
	logger.Error("桥接启动（server=" + cfg.Name + "）")

	stop := make(chan struct{})
	defer close(stop)
	lines := make(chan inputLine, 16)
	b.safeGoDetached("读循环", func() { b.readLoop(in, lines, stop) })

	for {
		select {
		case <-runCtx.Done():
			b.shutdown()
			return nil
		case ln, ok := <-lines:
			if ok && ln.err == nil {
				b.handleLine(ln.data)
				continue
			}
			b.shutdown()
			if ok && !errors.Is(ln.err, io.EOF) {
				return fmt.Errorf("读 stdin: %w", ln.err)
			}
			return nil
		}
	}
}

// policyIsZero 判定调用方未提供策略（全部字段为零值）。
func policyIsZero(p Policy) bool {
	return len(p.ConnectTimeouts) == 0 && len(p.ControlTimeouts) == 0 &&
		p.ControlBudget == 0 && p.CallHardCap == 0 && p.CacheTTL == 0 && p.RefreshAfter == 0
}

// bridge 聚合一次 Run 的全部可变状态。
type bridge struct {
	cfg     Config
	policy  Policy
	log     *Logger
	secrets []string
	out     *frameWriter
	runCtx  context.Context
	cancel  context.CancelFunc

	wg     sync.WaitGroup // 请求 + 刷新 goroutine（EOF 排空对象）
	nextID atomic.Int64   // 上游 id 分配器

	refreshMu sync.Mutex
	refresh   *refreshCall

	retryMu     sync.Mutex
	retryActive bool
}

// 后台刷新重试参数（包级变量：测试可缩短；生产固定 30s 起步、最多 3 次、翻倍）。
var (
	refreshRetryBase = 30 * time.Second
	refreshRetryMax  = 3
)

// logf 写一条 stderr 诊断（经 Logger 脱敏，绝不进 stdout）。
func (b *bridge) logf(format string, args ...any) {
	b.log.Error(fmt.Sprintf(format, args...))
}

// safeGo 起一个计入排空的 goroutine，panic 只记 stderr。
func (b *bridge) safeGo(name string, fn func()) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				b.logf("%s goroutine panic: %v", name, r)
			}
		}()
		fn()
	}()
}

// safeGoDetached 起一个不参与 EOF 排空的 goroutine（读循环、通知转发这类
// 没有回包义务的工作，不能拖慢会话关闭）。
func (b *bridge) safeGoDetached(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				b.logf("%s goroutine panic: %v", name, r)
			}
		}()
		fn()
	}()
}

// shutdown 取消在飞请求、最多等 drainTimeout 排空、关闭空闲连接。
func (b *bridge) shutdown() {
	b.cancel()
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(drainTimeout):
		b.logf("stdin 结束：在飞请求超过 %s 未完成，放弃等待退出", drainTimeout)
	}
	b.closeIdle()
}

// closeIdle 关闭空闲连接（进程退出前尽力而为）。
func (b *bridge) closeIdle() {
	client := b.cfg.Upstream.Client
	if client == nil {
		client = defaultClient
	}
	if tr, ok := client.Transport.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

// inputLine 是读循环递交给主循环的一行或终止错误。
type inputLine struct {
	data []byte
	err  error
}

// readLoop 逐行读 stdin；空行跳过、超长行丢弃（能提取 id 则回错误帧）、
// 读错误作为终止项递交。
func (b *bridge) readLoop(in io.Reader, ch chan<- inputLine, stop <-chan struct{}) {
	defer close(ch)
	br := bufio.NewReaderSize(in, 64<<10)
	for {
		line, tooLong, err := readLimitedLine(br)
		if tooLong {
			b.handleOversize(line)
			line = nil
		}
		if len(bytes.TrimSpace(line)) > 0 {
			select {
			case ch <- inputLine{data: line}:
			case <-stop:
				return
			}
		}
		if err != nil {
			select {
			case ch <- inputLine{err: err}:
			case <-stop:
			}
			return
		}
	}
}

// handleOversize 处理超长行：尽力从头部提取请求 id 并回 -32600（否则请求方
// 只能干等到超时）；提取不到才只记 stderr。
func (b *bridge) handleOversize(prefix []byte) {
	b.logf("丢弃超长输入行（>%d 字节）", maxInputLineBytes)
	if id := extractRequestID(prefix, idProbeBytes); len(id) > 0 {
		b.writeError(id, codeInvalidRequest, "请求过大（超过限制），请拆分后重发")
	}
}

// extractRequestID 在一段可能被截断的 JSON 前缀里尽力找 "id" 字段的标量值
// （string/number）。找不到或值不完整返回 nil。
func extractRequestID(prefix []byte, limit int) json.RawMessage {
	if limit > len(prefix) {
		limit = len(prefix)
	}
	hay := prefix[:limit]
	offset := 0
	for {
		idx := bytes.Index(hay[offset:], []byte(`"id"`))
		if idx < 0 {
			return nil
		}
		pos := offset + idx + len(`"id"`)
		rest := bytes.TrimSpace(hay[pos:])
		if len(rest) > 0 && rest[0] == ':' {
			rest = bytes.TrimSpace(rest[1:])
			dec := json.NewDecoder(bytes.NewReader(rest))
			var raw json.RawMessage
			if err := dec.Decode(&raw); err == nil && isScalarID(raw) {
				return append(json.RawMessage(nil), raw...)
			}
		}
		offset = pos
	}
}

// isScalarID 只接受 JSON-RPC 合法的 string/number id。
func isScalarID(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case '"':
		var s string
		return json.Unmarshal(raw, &s) == nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		return json.Unmarshal(raw, &n) == nil
	}
	return false
}

// readLimitedLine 分段读一行：累计超 maxInputLineBytes 即置 tooLong 并丢弃
// 已累计内容（只留前 idProbeBytes 供提取 id），继续消费到行尾（保持流位置
// 对齐），EOF 处的残行同样按是否超限裁决。
func readLimitedLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := br.ReadSlice('\n')
		if !tooLong && len(line)+len(chunk) > maxInputLineBytes {
			// 刚跨过上限：只保留头部 idProbeBytes（可能已累计很多，先截断）。
			if len(line) > idProbeBytes {
				line = line[:idProbeBytes]
			} else if need := idProbeBytes - len(line); need > 0 {
				if need > len(chunk) {
					need = len(chunk)
				}
				line = append(line, chunk[:need]...)
			}
			tooLong = true
		} else if !tooLong {
			line = append(line, chunk...) // ReadSlice 切片下次读失效，必须拷贝
		} else if len(line) < idProbeBytes {
			// 已超限但头部还不满 idProbeBytes：继续补头部（供提取 id）。
			if need := idProbeBytes - len(line); need > 0 {
				if need > len(chunk) {
					need = len(chunk)
				}
				line = append(line, chunk[:need]...)
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue // 行未终止：继续读下一段
		}
		return line, tooLong, rerr
	}
}

// incoming 是入站消息；ID 用 RawMessage 原样保存以支持 number/string id 回显。
type incoming struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// handleLine 解析并分派一行输入。无法解析的行只记 stderr、不回包。
func (b *bridge) handleLine(raw []byte) {
	var msg incoming
	if err := json.Unmarshal(raw, &msg); err != nil {
		b.logf("丢弃无法解析的输入行: %v", err)
		return
	}
	if msg.Method == "" {
		return // ZCode 发来的响应（有 result/error 无 method）：忽略
	}
	if len(msg.ID) == 0 {
		b.handleNotification(msg)
		return
	}
	b.startRequest(msg)
}

// startRequest 为每个请求起一个 goroutine；panic 收敛为该请求的 -32603 回包。
func (b *bridge) startRequest(msg incoming) {
	b.safeGo("请求 "+msg.Method, func() {
		wrote := false
		defer func() {
			if r := recover(); r != nil {
				b.logf("请求 %s 处理 panic: %v", msg.Method, r)
				if !wrote {
					b.writeError(msg.ID, codeInternal, "桥接内部错误")
				}
			}
		}()
		wrote = b.dispatch(msg)
	})
}

// dispatch 按方法分派请求，返回是否已回包（panic 发生时据此决定是否补 -32603）。
func (b *bridge) dispatch(msg incoming) bool {
	switch msg.Method {
	case "server/discover":
		// ZCode 的版本探测：本地立即回 -32601，让它走旧协议握手，绝不碰网络。
		b.writeError(msg.ID, codeMethodNotFound, "Method not found")
	case "ping":
		b.writeResult(msg.ID, json.RawMessage(`{}`))
	case "initialize":
		b.handleInitialize(msg)
	case "tools/list":
		b.handleToolsList(msg)
	case "tools/call":
		b.forward(msg, KindCall)
	default:
		b.forward(msg, KindControl)
	}
	return true
}

// handleInitialize 本地应答 initialize：缓存优先、内置默认兜底；缓存缺失或过旧
// 时后台刷新（fail-open：会话打开不依赖网络）。
func (b *bridge) handleInitialize(msg incoming) {
	initRes, _, initAt, _ := b.cfg.Cache.state()
	if initRes != nil {
		b.writeResult(msg.ID, initRes)
	} else {
		b.writeResult(msg.ID, b.defaultInitializeResult())
	}
	if b.cfg.Cache != nil && (initRes == nil || b.stale(initAt)) {
		b.startRefresh()
	}
}

// defaultInitializeResult 是缓存缺失时本地应答的 initialize 结果：能力集与上游
// 真实应答一致（tools），让 ZCode 在完全离线时也能完成握手并拉到缓存的工具清单。
func (b *bridge) defaultInitializeResult() json.RawMessage {
	type serverInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	type capabilities struct {
		Tools json.RawMessage `json:"tools"`
	}
	type result struct {
		ProtocolVersion string       `json:"protocolVersion"`
		Capabilities    capabilities `json:"capabilities"`
		ServerInfo      serverInfo   `json:"serverInfo"`
	}
	raw, err := json.Marshal(result{
		ProtocolVersion: bridgeProtocolVersion,
		Capabilities:    capabilities{Tools: json.RawMessage(`{"listChanged":true}`)},
		ServerInfo:      serverInfo{Name: b.cfg.Name, Version: bridgeVersion},
	})
	if err != nil {
		// 字段全是简单值，Marshal 不会失败；仍保留最小可用兜底，保证必有应答。
		return json.RawMessage(`{"protocolVersion":"` + bridgeProtocolVersion +
			`","capabilities":{"tools":{}},"serverInfo":{"name":"zb-bridge","version":"` + bridgeVersion + `"}}`)
	}
	return raw
}

// handleToolsList 缓存优先：有缓存（不论多旧）直接回放，过旧同时后台刷新；
// 无缓存才同步刷新（受 ControlBudget 约束），失败回 JSON-RPC 错误。
func (b *bridge) handleToolsList(msg incoming) {
	// 带参数的 tools/list（典型是分页 cursor）不能回缓存：缓存只对应无参
	// 请求，参数语义必须原样交给上游。
	if hasListParams(msg.Params) {
		b.forward(msg, KindControl)
		return
	}
	tools, toolsAt, ok := b.cfg.Cache.ToolsList()
	if ok {
		b.writeResult(msg.ID, tools)
		if b.stale(toolsAt) {
			b.startRefresh()
		}
		return
	}
	call := b.startRefresh()
	result, rpcErr, err := b.awaitRefresh(call)
	switch {
	case rpcErr != nil:
		b.writeRawError(msg.ID, rpcErr)
	case err != nil:
		b.writeError(msg.ID, codeUpstream, err.Error())
	default:
		b.writeResult(msg.ID, result)
	}
}

// hasListParams 判定 tools/list 是否带分页 cursor：缓存只对应无 cursor 的
// 请求。MCP 客户端（ZCode/TS SDK）无参时也发 `"params":{}`（可带 _meta），
// 不能把空对象当成有参，否则缓存永远被绕过、每次都同步打上游。
func hasListParams(params json.RawMessage) bool {
	var p struct {
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return len(bytes.TrimSpace(params)) > 0
	}
	return p.Cursor != ""
}

// stale 判断缓存时间是否已超过 RefreshAfter（RefreshAfter<=0 或时间缺失视为过期）。
func (b *bridge) stale(at time.Time) bool {
	if b.policy.RefreshAfter <= 0 || at.IsZero() {
		return true
	}
	return time.Since(at) > b.policy.RefreshAfter
}

// refreshCall 是一次刷新（initialize + tools/list）的共享状态。done 关闭前字段由
// 刷新 goroutine 独占写入，等待方在 <-done 之后读取（channel 提供 happens-before）。
type refreshCall struct {
	done    chan struct{}
	tools   json.RawMessage
	err     error
	rpcErr  json.RawMessage
	attempt int
	limit   time.Duration
}

// startRefresh 启动（或加入）唯一一次刷新（singleflight：同一时刻只打一轮上游）。
func (b *bridge) startRefresh() *refreshCall {
	b.refreshMu.Lock()
	defer b.refreshMu.Unlock()
	if b.refresh != nil {
		return b.refresh
	}
	call := &refreshCall{done: make(chan struct{})}
	b.refresh = call
	b.safeGo("刷新", func() { b.runRefresh(call) })
	return call
}

// scheduleRefreshRetry 在刷新失败后安排后台重试：首次间隔 refreshRetryBase，
// 之后每次翻倍，最多 refreshRetryMax 次。进程退出（runCtx 取消）立即停止。
// 成功即返回；runRefresh 成功时已按缓存差异决定是否发 tools/list_changed。
func (b *bridge) scheduleRefreshRetry() {
	if refreshRetryBase <= 0 || refreshRetryMax <= 0 {
		return
	}
	b.retryMu.Lock()
	if b.retryActive {
		b.retryMu.Unlock()
		return
	}
	b.retryActive = true
	b.retryMu.Unlock()
	// 计入 b.wg 的 goroutine：shutdown 的 Wait 覆盖它，且它存活期间计数恒 >0，
	// 其内部 startRefresh 的 Add 不会与 Wait 竞争零值边界。
	b.safeGo("刷新重试", func() {
		defer func() {
			b.retryMu.Lock()
			b.retryActive = false
			b.retryMu.Unlock()
		}()
		delay := refreshRetryBase
		for attempt := 1; attempt <= refreshRetryMax; attempt++ {
			timer := time.NewTimer(delay)
			select {
			case <-b.runCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if b.runCtx.Err() != nil {
				return // 定时器与取消同时就绪时不发起新刷新（防 shutdown 后 Add）
			}
			delay *= 2
			call := b.startRefresh()
			select {
			case <-b.runCtx.Done():
				return
			case <-call.done:
			}
			if call.err == nil && call.rpcErr == nil {
				return
			}
			b.logf("后台刷新第 %d 次重试失败，%s 后%s", attempt, delay,
				map[bool]string{true: "继续重试", false: "停止"}[attempt < refreshRetryMax])
		}
	})
}

// runRefresh 向上游取 initialize + tools/list，都成功才落缓存；工具清单与旧缓存
// 不同则通知 ZCode 重新拉取。失败只记日志（后台刷新没有直接调用方可回包）。
func (b *bridge) runRefresh(call *refreshCall) {
	completed := false
	defer func() {
		if !completed && call.err == nil && call.rpcErr == nil {
			call.err = errors.New("刷新未完成")
		}
		failed := call.err != nil || call.rpcErr != nil
		b.refreshMu.Lock()
		if b.refresh == call {
			b.refresh = nil
		}
		b.refreshMu.Unlock()
		close(call.done)
		if failed {
			b.scheduleRefreshRetry()
		}
	}()
	ctx := b.runCtx
	if b.policy.ControlBudget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(b.runCtx, b.policy.ControlBudget)
		defer cancel()
	}
	observe := func(info AttemptInfo) {
		call.attempt = info.Attempt
		call.limit = info.Limit
	}
	initRes, rpcErr, err := b.refreshStage(ctx, "initialize", json.RawMessage(refreshInitParamsJSON), observe)
	if err != nil {
		call.err = err
		b.log.Error("刷新 initialize 失败: " + b.failureMessage(call.attempt, call.limit, err))
		return
	}
	if rpcErr != nil {
		call.err = errors.New("上游 initialize 返回错误")
		call.rpcErr = rpcErr
		b.log.Error("刷新 initialize 被上游拒绝")
		return
	}
	toolsRes, rpcErr, err := b.refreshStage(ctx, "tools/list", nil, observe)
	if err != nil {
		call.err = err
		b.log.Error("刷新 tools/list 失败: " + b.failureMessage(call.attempt, call.limit, err))
		return
	}
	if rpcErr != nil {
		call.err = errors.New("上游 tools/list 返回错误")
		call.rpcErr = rpcErr
		b.log.Error("刷新 tools/list 被上游拒绝")
		return
	}
	changed := false
	if b.cfg.Cache != nil {
		oldTools, _, hadOld := b.cfg.Cache.ToolsList()
		changed = hadOld && !sameJSON(oldTools, toolsRes)
		if err := b.cfg.Cache.Put(initRes, toolsRes, time.Now()); err != nil {
			// 缓存写失败只降级为「每次都同步取」，不影响本次应答。
			b.logf("写缓存失败（不影响本次应答）: %v", err)
		}
	}
	call.tools = toolsRes
	completed = true
	if changed {
		b.notifyToolsChanged()
	}
}

// refreshStage 执行刷新的一步（initialize 或 tools/list），返回 result 或上游
// JSON-RPC error 对象。
func (b *bridge) refreshStage(ctx context.Context, method string, params json.RawMessage,
	observe func(AttemptInfo)) (result, rpcErr json.RawMessage, err error) {
	final, _, err := b.roundTrip(ctx, KindControl, method, params, nil, observe)
	if err != nil {
		return nil, nil, err
	}
	result, rpcErr, err = splitResponse(final)
	if err != nil {
		return nil, nil, err
	}
	return result, rpcErr, nil
}

// awaitRefresh 等待刷新完成；ControlBudget 约束等待上限，超时按上游不可达回报。
func (b *bridge) awaitRefresh(call *refreshCall) (result, rpcErr json.RawMessage, err error) {
	waitCtx := b.runCtx
	if b.policy.ControlBudget > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(b.runCtx, b.policy.ControlBudget)
		defer cancel()
	}
	select {
	case <-call.done:
		if call.rpcErr != nil {
			return nil, call.rpcErr, nil
		}
		if call.err != nil {
			// 用脱敏后的文本重建错误：原始 error 的 Error() 可能含 URL 明文。
			return nil, nil, errors.New(b.failureMessage(call.attempt, call.limit, call.err))
		}
		return call.tools, nil, nil
	case <-waitCtx.Done():
		if cerr := b.runCtx.Err(); cerr != nil {
			return nil, nil, fmt.Errorf("上游不可达: 桥接已停止（%v）", cerr)
		}
		return nil, nil, fmt.Errorf("上游不可达: 等待上游刷新超时（%s）", b.policy.ControlBudget)
	}
}

// forward 把请求原样转发上游：每条上游通知按流顺序转给 ZCode，最终响应换回
// ZCode 的原 id 后回复。
func (b *bridge) forward(msg incoming, kind Kind) {
	var last AttemptInfo
	final, _, err := b.roundTrip(b.runCtx, kind, msg.Method, msg.Params,
		func(n json.RawMessage) {
			if werr := b.out.writeRaw(n); werr != nil {
				b.logf("转发上游通知失败: %v", werr)
			}
		},
		func(info AttemptInfo) { last = info })
	if err != nil {
		b.writeError(msg.ID, codeUpstream, b.failureMessage(last.Attempt, last.Limit, err))
		return
	}
	result, rpcErr, perr := splitResponse(final)
	switch {
	case perr != nil:
		b.writeError(msg.ID, codeInternal, "上游响应无法解析: "+Scrub(perr.Error(), b.secrets))
	case rpcErr != nil:
		b.writeRawError(msg.ID, rpcErr)
	default:
		b.writeResult(msg.ID, result)
	}
}

// outboundRequest 是发给上游的请求；id 恒为桥接内部自增号。
type outboundRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// outboundNotification 是发给上游的通知（没有 id）。
type outboundNotification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// roundTrip 分配内部 id、构造请求体并调用上游状态机；每次尝试经 Log.Attempt 留痕。
func (b *bridge) roundTrip(ctx context.Context, kind Kind, method string, params json.RawMessage,
	emit func(json.RawMessage), observe func(AttemptInfo)) (json.RawMessage, int, error) {
	internal := b.nextID.Add(1)
	body, err := json.Marshal(outboundRequest{JSONRPC: "2.0", ID: internal, Method: method, Params: params})
	if err != nil {
		return nil, 0, fmt.Errorf("序列化上游请求: %w", err)
	}
	idRaw := json.RawMessage(strconv.FormatInt(internal, 10))
	return b.cfg.Upstream.RoundTrip(ctx, b.policy, kind, idRaw, body, emit, func(info AttemptInfo) {
		b.log.Attempt(method, kind, info)
		if observe != nil {
			observe(info)
		}
	})
}

// splitResponse 把上游最终消息拆成 result 或 error 对象（二者恰有其一）。
func splitResponse(final json.RawMessage) (result, rpcErr json.RawMessage, err error) {
	var probe struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if uerr := json.Unmarshal(final, &probe); uerr != nil {
		return nil, nil, fmt.Errorf("上游响应不是 JSON 对象: %w", uerr)
	}
	hasResult := len(probe.Result) > 0 && string(probe.Result) != "null"
	hasErr := len(probe.Error) > 0 && string(probe.Error) != "null"
	switch {
	case hasErr:
		return nil, probe.Error, nil
	case hasResult:
		return probe.Result, nil, nil
	default:
		return nil, nil, errors.New("上游响应缺少 result / error")
	}
}

// sameJSON 按紧凑形态比较两段 JSON 是否语义相同（空白差异不算变化）。
func sameJSON(a, b json.RawMessage) bool {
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

// handleNotification 处理无 id 的通知：notifications/initialized 忽略（上游无状态、
// 无需握手），其余尽力转发上游，不等待响应、不回包。
func (b *bridge) handleNotification(msg incoming) {
	if msg.Method == "notifications/initialized" {
		return
	}
	body, err := json.Marshal(outboundNotification{JSONRPC: "2.0", Method: msg.Method, Params: msg.Params})
	if err != nil {
		b.logf("序列化通知 %s 失败: %v", msg.Method, err)
		return
	}
	method := msg.Method
	// 通知不参与 EOF 排空：没有调用方在等它，卡住也不能拖慢会话关闭。
	b.safeGoDetached("通知 "+method, func() { b.postNotification(method, body) })
}

// postNotification 向上游转发一条通知。通知没有 id、没有响应可等，重试语义不适用
// （RoundTrip 的请求-响应配对也套不上），因此单次 POST、失败只记日志。
func (b *bridge) postNotification(method string, body []byte) {
	ctx := b.runCtx
	if notifyTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(b.runCtx, notifyTimeout)
		defer cancel()
	}
	client := b.cfg.Upstream.Client
	if client == nil {
		client = defaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.cfg.Upstream.URL, bytes.NewReader(body))
	if err != nil {
		b.logf("构造通知请求 %s 失败: %v", method, err)
		return
	}
	req.Header.Set("Content-Type", jsonContentType)
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("User-Agent", userAgent)
	for k, v := range b.cfg.Upstream.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		b.logf("转发通知 %s 失败: %v", method, err)
		return
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			b.logf("关闭通知应答体失败: %v", cerr)
		}
	}()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, notifyDrainBytes)); err != nil {
		b.logf("丢弃通知应答体失败: %v", err)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b.logf("转发通知 %s 上游返回 HTTP %d", method, resp.StatusCode)
	}
}

// frameWriter 串行化 stdout：每个请求 goroutine 与后台刷新都可能回包，必须整帧
// 一次 Write，stdout 才永远是「一行一条完整 JSON-RPC」。
type frameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// writeRaw 压缩为单行后整帧写出。
func (fw *frameWriter) writeRaw(msg []byte) error {
	var buf bytes.Buffer
	buf.Grow(len(msg) + 1)
	if err := json.Compact(&buf, msg); err != nil {
		return fmt.Errorf("压缩输出 JSON: %w", err)
	}
	buf.WriteByte('\n')
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if _, err := fw.w.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("写 stdout: %w", err)
	}
	return nil
}

// 回包结构体：字段名与 JSON-RPC 2.0 一致，id 原样回显（number/string 形态不变）。
type resultResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type errorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   rpcErrorBody    `json:"error"`
}

// rawErrorResponse 用于原样透传上游的 JSON-RPC error 对象。
type rawErrorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   json.RawMessage `json:"error"`
}

type methodNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
}

// writeResult 回成功结果。
func (b *bridge) writeResult(id json.RawMessage, result json.RawMessage) {
	b.writeJSON(resultResponse{JSONRPC: "2.0", ID: id, Result: result})
}

// writeError 回桥接自造错误（传输失败 codeUpstream / 内部异常 codeInternal 等）。
func (b *bridge) writeError(id json.RawMessage, code int, message string) {
	b.writeJSON(errorResponse{JSONRPC: "2.0", ID: id, Error: rpcErrorBody{Code: code, Message: message}})
}

// writeRawError 原样透传上游的 error 对象（只换回 id）。
func (b *bridge) writeRawError(id json.RawMessage, rpcErr json.RawMessage) {
	b.writeJSON(rawErrorResponse{JSONRPC: "2.0", ID: id, Error: rpcErr})
}

// notifyToolsChanged 告知 ZCode 工具清单已变（它据此重新 tools/list）。
func (b *bridge) notifyToolsChanged() {
	b.writeJSON(methodNotification{JSONRPC: "2.0", Method: "notifications/tools/list_changed"})
}

// writeJSON 序列化后经写锁整帧落 stdout；失败只记日志（stdout 关闭时无可挽回）。
func (b *bridge) writeJSON(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		b.logf("序列化输出失败: %v", err)
		return
	}
	if werr := b.out.writeRaw(raw); werr != nil {
		b.logf("写 stdout 失败: %v", werr)
	}
}

// failureMessage 生成「上游不可达（第 N 次尝试，<时限>）: 原因」，原因经脱敏；
// attempt 为 0 表示尚未取得任何尝试观测（如等待刷新时被取消）。
func (b *bridge) failureMessage(attempt int, limit time.Duration, err error) string {
	reason := "未知错误"
	if err != nil {
		reason = Scrub(err.Error(), b.secrets)
	}
	if errors.Is(err, ErrCallHardCap) {
		// 硬保护不是普通尝试超时：不带「第 N 次尝试 / 时限」前缀。
		return reason
	}
	if attempt > 0 && limit > 0 {
		return fmt.Sprintf("上游不可达（第 %d 次尝试，%s）: %s", attempt, limit, reason)
	}
	return "上游不可达: " + reason
}
