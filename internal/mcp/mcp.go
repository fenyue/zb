// Package mcp 实现 zb serve 的 MCP stdio 端：ndjson（每行一个 JSON-RPC 2.0 消息）。
// stdout 只承载协议响应，运行日志一律写调用方注入的 logw（stderr）。
// 读到 stdin EOF 即返回（客户端关闭），由上层组合器关停伴生的 HTTP 端。
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"zb/internal/parser"
	"zb/internal/query"
	"zb/internal/store"
)

// JSON-RPC 2.0 错误码（panic 收敛回 InternalError）。
const (
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603

	// codeServerBusy -32000：服务端自定义拒绝码（JSON-RPC -32000~-32099 为
	// 实现方保留段）。两个场景共用：EOF 收尾丢弃排队请求、执行队列满拒绝
	// 派发，message 区分语义。
	codeServerBusy = -32000

	// defaultProtocolVersion：initialize 请求未带 protocolVersion 时的回退基线。
	defaultProtocolVersion = "2024-11-05"

	// maxPanicStackBytes：panic 日志 stack 摘要截断上限——失控递归的 stack
	// 可达数十 KB，不截断会刷爆 stderr（serve 的日志面）。
	maxPanicStackBytes = 2048
)

// 工具描述为契约原文（2026-12-02 中文扩充版：全中文+典型请求示例+易混工具
// 判别式；schema 每请求固定成本，逐条按字节控长，参数描述 ≤80B 由测试守）。
const (
	descLessons = "只读检索历史教训库(按项目分片,不写入)。遇报错/异常/重试先查这里再动手。返回条目行尾『（处置=不处理）』=已知不处理问题,直接按此处置,勿重复排查。典型请求:『这个报错以前怎么修的』。提交/记录用 lessons_submit。"

	descKnowledge = "检索跨项目已验证方案知识库(只读)。用于方案选型/环境打通/跨平台取舍,回答「有没有已验证方案/该选哪个」前先查。典型请求:『屏幕水印用频域还是平铺』『跨平台编译怎么做』。full=true 返回全文,否则返回摘要。"

	descEnv = "检索跨项目环境事实(只读):主机连接方式、编译套路、密钥位置、本地环境。用于回答「那台机器怎么连」「这个项目怎么编译」「密钥在哪」。典型请求:『连那台 Mac 怎么连』『MSVC 怎么编译』。"

	descRunScript = "运行 python/go 脚本,lang 缺省 python,代码经 JSON 直传零 shell 转义。用于多行脚本、含引号/反斜杠/中文的代码、需要 print 返回值的计算。典型请求:『跑一段多行 python 脚本』『用 python 算一下』。执行现成程序或带 /PID 等参数用 run_exec。返回 ok/exit_code/stdout/stderr/timed_out。"

	descRunExec = "按 argv 原样执行可执行文件(不经 shell/MSYS 改写)。用于参数含空格/引号/反斜杠、Windows 开关(/PID /T)、需要精确 argv 的场景。典型请求:『执行 C:/Program Files/foo bar/app.exe /PID 1234』。跑脚本用 run_script。返回 ok/exit_code/stdout/stderr/timed_out。"

	descNetFetch = "按 URL 抓取 http/https,自动回退直连/镜像。用于下载文件、抓被墙资源、替代 curl。典型请求:『下载 https://raw.githubusercontent.com/... 这个地址被墙』。save_to 落盘二进制;preview 返回头部。返回 ok/via/status_code/bytes/sha256/preview。"

	descWait = "条件等待(替代 sleep 轮询白等):文件出现/含子串/变化、端口、进程、HTTP、命令条件。命令条件用 type=cmd:cmd(平台 shell:Win cmd /c,Unix /bin/sh -c)或 argv(精确执行,优先),退出码 0=成立立即返回,非 0 或无法执行/单次探测超时=继续等,总超时返回最后状态。用于「等某个条件成立」,如等日志出现 BUILD_OK、等端口就绪/断开(反向条件用 cmd)。等日志出现标记后要尾行时,用本工具并给 tail_lines,不要先 wait 再 log。读已有日志用 log。超时返回 ok=false 与当前状态。"

	descLog = "日志切片(只读):缺省尾读最后 tail 行;给 grep 则正则筛选,配 count=true 只计数;next_offset 增量续读。用于读已有日志。典型请求:『看最后 50 行里有多少 ERROR』→ grep=ERROR,count=true;『看下 app.log 最后 50 行』→ tail=50。等条件用 wait。"

	descBatch = "并发执行多条相互独立的命令(argv 直传,不经 shell)。用于同时跑 git status 和 go version 这类互不依赖的命令。jobs 缺省4上限8;逐条返回 exit_code/stdout/stderr;单条失败不中断整批。有依赖顺序的命令用 run_exec。"

	descListTags = "列出受控标签词表(slug/name/kind)。zb 各工具的 tags 参数只能取这些 slug;不确定时先调本工具,勿自拟。"

	// grep/glob 的描述常量在 search.go（与实现同处）。
)

// Server 是无状态 MCP 工具服务（只读库，写路径走 CLI）。
type Server struct {
	store   *store.Store
	version string
	// enabled 为启用的工具集（--tools 白名单）；nil=全量。tools/list 与
	// tools/call 共用同一判定——只过滤 list 不校验 call 等于白名单可被绕过。
	enabled map[string]bool

	// execDispatch 是池 goroutine 的执行入口；nil=生产 dispatch。仅供测试
	// 注入池内 panic（执行类工具无 nil store 之类的天然 panic 源）。
	execDispatch func(rpcRequest) rpcResponse
}

// New 构造 MCP 服务；version 进入 serverInfo 与调用方保持一致。
func New(s *store.Store, version string) *Server {
	return &Server{store: s, version: version}
}

// NewWithTools 构造带工具白名单的 MCP 服务；enabled 为 nil（ParseToolSet
// 的全量形态）时等价 New。
func NewWithTools(s *store.Store, version string, enabled []string) *Server {
	sv := New(s, version)
	if enabled != nil {
		sv.enabled = make(map[string]bool, len(enabled))
		for _, n := range enabled {
			sv.enabled[n] = true
		}
	}
	return sv
}

// ToolNames 返回全部工具名（顺序即工具定义顺序），是 --tools 校验与错误
// 提示的唯一来源。
func ToolNames() []string {
	defs := allToolDefs()
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d["name"].(string))
	}
	return out
}

// ParseToolSet 解析逗号分隔的工具白名单。空串/全空白/"all" 返回 nil 表示
// 全量；容忍各项前后空格与重复项；未知工具名返回错误并列出合法清单
// （fail-closed，不静默忽略）。
func ParseToolSet(spec string) ([]string, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" || trimmed == "all" {
		return nil, nil
	}
	known := ToolNames()
	valid := make(map[string]bool, len(known))
	for _, n := range known {
		valid[n] = true
	}
	allowed := strings.Join(known, ", ")
	var out []string
	seen := make(map[string]bool, len(known))
	for _, raw := range strings.Split(trimmed, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, fmt.Errorf("--tools 含空项（逗号分隔工具名白名单，合法名: %s）", allowed)
		}
		if !valid[name] {
			return nil, fmt.Errorf("--tools 未知工具 %q（合法名: %s）", name, allowed)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// serveWriter 聚合 stdout 写互斥：主循环内联回写与池 goroutine 回写共用
// 同一把锁。MCP 客户端按 id 匹配响应、乱序协议合法，锁只保证一件事——
// ndjson 单行整帧原子写出，stdout 永不出现交错半帧。
type serveWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// writeMsg 序列化（锁外，无共享状态）后整帧写入（含结尾换行一次 Write）。
func (sw *serveWriter) writeMsg(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if _, err := sw.w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("写 stdout（客户端可能已关闭）: %w", err)
	}
	return nil
}

// rpcRequest 是入站消息；ID 用 RawMessage 原样保存以支持 number/string id 回显。
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// tools/call 的 result；isError=false 时省略（MCP 规范：可选布尔，默认 false）。
type callResult struct {
	Content []contentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

// maxLineBytes 是单条 JSON-RPC 消息（一行）的字节上限（O10）：合法请求
// 远小于此（工具描述+检索词级 KB 量级），超限视为异常输入，防御性丢弃
// 防内存膨胀——不断连接、不 OOM，后续行照常处理。
const maxLineBytes = 4 << 20 // 4 MiB

// maxExecConcurrency：执行类工具（run_script/run_exec/net_fetch/wait/log/batch）
// 的池并发上限——慢执行不占满派发通道饿死查询；查询类工具不走池（内联同步，
// 响应时序与历史一致）。
const maxExecConcurrency = 3

// maxExecQueue 执行类请求在飞计数上限（含排队）：每个执行类请求派发 1 个
// goroutine，若无界排队，客户端洪泛会撑爆内存（每个排队请求持完整 rpcRequest）。
// 派发点超限不派发、内联回 codeServerBusy "exec queue full"——拒绝语义对
// 调用方可见（32 = 3 并发 + 29 排队，覆盖正常客户端管道深度）。
const maxExecQueue = 32

// serveState 聚合一次 Serve 运行期的池协调状态（每 Serve 一份，goroutine
// 间经 atomic/锁传递）：wg 池任务计数、sem 并发闸、closing EOF 收尾标志
// （置位后排队任务获 sem 不再执行，杜绝进程退出前 spawn 孤儿子进程）、
// inflight 执行类在飞计数（含排队，派发点据此实施 maxExecQueue 上限）。
type serveState struct {
	wg       sync.WaitGroup
	sem      chan struct{}
	closing  atomic.Bool
	inflight atomic.Int32
}

// execDrainWait：stdin EOF 后等在飞池任务收尾的上限。serve 绑定 ZCode
// 生命周期（stdin EOF 即退）的不变量优先于长任务完整性。
const execDrainWait = 5 * time.Second

// 查询类工具 limit 归一界：缺省（含 ≤0 非法值）回默认值维持历史行为，
// 超上限钳到上限正常执行。
const (
	defaultQueryLimit = 20
	maxQueryLimit     = 100
)

// Serve 逐行读取 r（ndjson JSON-RPC 2.0），把响应逐行写入 w，运行日志写 logw。
// r 读到 EOF 返回 nil；畸形 JSON 行与超 maxLineBytes 的行只记日志跳过，
// 绝不出现在 w 上、不中断循环。EOF 后不再接新请求，closing 置位令已排队
// 任务获 sem 后被丢弃（不再 spawn 新子进程），在飞池任务最多等
// execDrainWait 即退出（drainInFlight）；写失败等其他错误路径同样先置位
// closing 再立即返回不等待。
func (s *Server) Serve(r io.Reader, w io.Writer, logw io.Writer) error {
	logger := log.New(logw, "zb-mcp ", log.LstdFlags)
	br := bufio.NewReaderSize(r, 64<<10)
	sw := &serveWriter{w: w}
	st := &serveState{sem: make(chan struct{}, maxExecConcurrency)}
	for {
		raw, tooLong, rerr := readLimitedLine(br)
		if tooLong {
			logger.Printf("丢弃超长输入行（>%d 字节，内容不缓冲）", maxLineBytes)
		} else if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			if _, err := s.handleLine([]byte(trimmed), sw, st, logger); err != nil {
				return err
			}
		}
		if rerr != nil {
			st.closing.Store(true) // EOF/读错误：停止派发新子进程，排队任务丢弃
			if rerr == io.EOF {
				s.drainInFlight(&st.wg, logger) // 客户端关闭：在飞收尾后优雅退出
				return nil
			}
			return fmt.Errorf("读 stdin: %w", rerr)
		}
	}
}

// drainInFlight EOF 收尾：等在飞池任务完成（上限 execDrainWait）。超时放弃
// 的在飞任务其子进程会孤儿化自然跑完——exec 层看门狗 goroutine 位于池
// goroutine 栈内，serve 进程退出即随之消亡，被放弃子进程不再受 zb 侧
// timeout_ms 约束。孤儿量级=并发上限（maxExecConcurrency=3）、仅会话关闭
// 时刻发生，属可接受取舍；若要硬杀需把 exec ctx 池化传播到 serve 退出
// 路径，超出本批范围。放弃等待是「serve 绑定 ZCode 生命周期（stdin EOF
// 即退）」不变量与「无限等长任务」之间的折衷。
func (s *Server) drainInFlight(wg *sync.WaitGroup, logger *log.Logger) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(execDrainWait):
		logger.Printf("stdin EOF：在飞执行任务超过 %s 未完成，放弃等待退出", execDrainWait)
	}
}

// readLimitedLine 分段读一行（ReadSlice 按缓冲区切片返回，天然不整行
// 缓冲）：累计超 maxLineBytes 即置 tooLong 并丢弃已累计内容，继续消费
// 到行尾（保持流位置对齐），EOF 处的残行同样按是否超限裁决。
func readLimitedLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := br.ReadSlice('\n')
		if !tooLong && len(line)+len(chunk) > maxLineBytes {
			tooLong = true
			line = nil // 防内存膨胀：立即丢弃已累计前半段
		}
		if !tooLong {
			line = append(line, chunk...) // ReadSlice 切片下次读失效，必须拷贝
		}
		if rerr == bufio.ErrBufferFull {
			continue // 行未终止：继续读下一段
		}
		return line, tooLong, rerr // rerr==nil（遇 \n）或 io.EOF / 读错误
	}
}

// handleLine 处理单行请求。执行类工具（run_script/run_exec/net_fetch/wait/
// log/batch，慢操作）派发到池 goroutine 异步执行并返回 async=true（响应由池
// 经写锁回写，乱序协议合法）；查询/控制类内联同步处理并回写（返回
// async=false），响应时序与历史一致。整行包 panic 收敛：serve 是常驻进程，
// 任一 handler panic 冒顶=进程死=MCP 断连+HTTP UI 同死；错误响应在 recover
// 之后整体 marshal 写出，stdout 恒为完整 JSON 帧（绝无半行）。行解析前 panic
// 拿不到 id 时
// 回 id:null。池 goroutine 边界超出本函数 defer 保护范围，自带独立 recover。
// 执行类派发受 maxExecQueue 在飞上限约束（超限内联回 exec queue full），
// EOF 后 closing 置位令排队任务获 sem 即丢弃（不 spawn 孤儿子进程）。
func (s *Server) handleLine(line []byte, sw *serveWriter, st *serveState, logger *log.Logger) (async bool, err error) {
	var req rpcRequest // 先于 defer 声明：解析前 panic 时 ID 为空（marshal 成 null）
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			if len(stack) > maxPanicStackBytes {
				stack = stack[:maxPanicStackBytes]
			}
			logger.Printf("请求处理 panic 已收敛（method=%s）: %v\n%s", req.Method, r, stack)
			err = sw.writeMsg(errResult(req.ID, CodeInternalError, "internal error (recovered)"))
		}
	}()
	if err := json.Unmarshal(line, &req); err != nil {
		logger.Printf("跳过畸形 JSON 行: %.120s: %v", string(line), err)
		return false, nil
	}
	if req.Method == "" {
		logger.Printf("跳过无 method 消息: %.120s", string(line))
		return false, nil
	}
	if isNotification(req.ID) {
		if req.Method != "notifications/initialized" {
			logger.Printf("忽略通知: %s", req.Method)
		}
		return false, nil // 通知一律无响应
	}
	if name, bad := s.disabledToolCall(req); bad {
		// 白名单主循环门：禁用工具不进执行池（避免池排队/EOF 丢帧），
		// 立即内联回 isError 帧；handleToolsCall 保留同判定作兜底。
		return false, sw.writeMsg(callTextErr(req.ID, toolDisabledMsg(name)))
	}
	if execToolName(req) != "" {
		// 在飞计数（含排队）超上限：不派发，主循环内联直接回错误帧——
		// Add 在主循环同步段执行，判定无竞态；递减在池任务 defer。
		if st.inflight.Add(1) > maxExecQueue {
			st.inflight.Add(-1)
			logger.Printf("执行队列已满（上限 %d），拒绝请求: %s", maxExecQueue, req.Method)
			return false, sw.writeMsg(errResult(req.ID, codeServerBusy, "exec queue full"))
		}
		st.wg.Add(1)
		go func(req rpcRequest) {
			defer st.wg.Done()
			defer st.inflight.Add(-1)
			st.sem <- struct{}{} // 池满在此排队：主循环不阻塞，查询持续内联
			defer func() { <-st.sem }()
			if st.closing.Load() {
				// EOF 收尾中获 sem：不再 spawn 新子进程（否则子进程随进程
				// 退出孤儿化），排队请求直接回丢弃帧。
				if werr := sw.writeMsg(errResult(req.ID, codeServerBusy, "server shutting down, request dropped")); werr != nil {
					logger.Printf("closing 丢弃帧回写失败: %v", werr)
				}
				return
			}
			defer func() {
				if r := recover(); r != nil {
					stack := debug.Stack()
					if len(stack) > maxPanicStackBytes {
						stack = stack[:maxPanicStackBytes]
					}
					logger.Printf("池内任务 panic 已收敛（method=%s）: %v\n%s", req.Method, r, stack)
					// 写失败仅记日志：EOF 收尾路径上 stdout 已无人读。
					if werr := sw.writeMsg(errResult(req.ID, CodeInternalError, "internal error (recovered)")); werr != nil {
						logger.Printf("池内 panic 错误帧回写失败: %v", werr)
					}
				}
			}()
			exec := s.execDispatch
			if exec == nil {
				exec = s.dispatch
			}
			if werr := sw.writeMsg(exec(req)); werr != nil {
				logger.Printf("池内任务响应回写失败: %v", werr)
			}
		}(req)
		return true, nil
	}
	return false, sw.writeMsg(s.dispatch(req))
}

// toolDisabledMsg 是工具白名单拒绝的模型可见文案（主循环与池内两条路径共用）。
func toolDisabledMsg(name string) string {
	return "错误: tool disabled: " + name + "（本实例 --tools 白名单未启用该工具）"
}

// disabledToolCall 判定 tools/call 是否指向未启用工具。params 非法/非
// tools/call 一律 false，交由常规路径报错（错误时序与历史一致）。
func (s *Server) disabledToolCall(req rpcRequest) (string, bool) {
	if s.enabled == nil || req.Method != "tools/call" {
		return "", false
	}
	var p toolsCallParams
	if json.Unmarshal(req.Params, &p) != nil || p.Name == "" {
		return "", false
	}
	if s.enabled[p.Name] {
		return "", false
	}
	return p.Name, true
}

// execToolName 返回执行类工具名（慢操作，池化执行），非执行类返回空串。
// params 非法（非对象）视同非执行类内联处理——dispatch 会回 -32602，错误
// 响应时序与历史一致。
func execToolName(req rpcRequest) string {
	if req.Method != "tools/call" {
		return ""
	}
	var p toolsCallParams
	if json.Unmarshal(req.Params, &p) != nil {
		return ""
	}
	switch p.Name {
	case "run_script", "run_exec", "net_fetch", "wait", "log", "batch":
		return p.Name
	}
	return ""
}

// dispatch 按 method 分派；未知请求方法回 -32601。
func (s *Server) dispatch(req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return s.handleInitialize(req)
	case "ping":
		return okResult(req.ID, struct{}{})
	case "tools/list":
		return okResult(req.ID, map[string]any{"tools": toolDefs(s.enabled)})
	case "tools/call":
		return s.handleToolsCall(req)
	default:
		return errResult(req.ID, CodeMethodNotFound, "Method not found: "+req.Method)
	}
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

func (s *Server) handleInitialize(req rpcRequest) rpcResponse {
	ver := defaultProtocolVersion
	if len(req.Params) > 0 {
		var p initializeParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return errResult(req.ID, CodeInvalidParams, "initialize params 解析失败: "+err.Error())
		}
		if p.ProtocolVersion != "" {
			ver = p.ProtocolVersion // 回显客户端版本
		}
	}
	return okResult(req.ID, map[string]any{
		"protocolVersion": ver,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]any{"name": "zb", "version": s.version},
		"instructions":    s.serverInstructions(),
	})
}

// serverInstructions 是 initialize 响应的 MCP instructions（协议字段，客户
// 端可注入模型上下文；ZCode 客户端 2026-12-03 静态分析确认 SDK 只赋值不消
// 费，保留为协议合规与其他 MCP 客户端通道）。动态段 fail-open：词表/计数
// 读取失败只省略该句，initialize 本身永不失败（会话首请求失败=工具面全不可用）。
func (s *Server) serverInstructions() string {
	base := "zb 本地知识库（教训/知识/环境事实）。使用规则：\n" +
		"1) 报错/异常/重试前先 lessons_query 查历史教训；条目行尾「处置=不处理」= 已知不处理问题，直接照做，勿重复排查。\n" +
		"2) 记录已知不处理问题（上游 bug/偶发/不修）：lessons_submit 且 tags 含 wontfix → 直接入库，工具失败时自动注入处置；普通教训不带 wontfix（入待审队列）。\n" +
		"3) tags 只能取受控词表"
	if tags, err := s.store.ListTags(); err == nil && len(tags) > 0 {
		slugs := make([]string, 0, len(tags))
		for _, t := range tags {
			slugs = append(slugs, t.Slug)
		}
		base += "：" + strings.Join(slugs, ",") + "。不确定时先调 list_tags。"
	} else {
		base += "；不确定时先调 list_tags。"
	}
	if counts, err := s.store.CountEntries(); err == nil {
		base += fmt.Sprintf("\n库当前：lessons %d 条 / knowledge %d 条 / env %d 条。",
			sumShardCounts(counts[store.KindLesson]),
			sumShardCounts(counts[store.KindKnowledge]),
			sumShardCounts(counts[store.KindEnv]))
	}
	return base
}

// sumShardCounts 汇总某 kind 全部分片计数（CountEntries 返回 kind→shard→count）。
func sumShardCounts(m map[string]int) int {
	n := 0
	for _, c := range m {
		n += c
	}
	return n
}

// allToolDefs 返回全部工具定义（inputSchema 为 JSON Schema）；对外暴露
// 一律经 toolDefs 过滤壳，避免漏检白名单。
func allToolDefs() []map[string]any {
	return []map[string]any{
		// 只读三工具标注 MCP hints（消费该字段的客户端可据此自动放行）；
		// 执行类三工具刻意不标 destructiveHint——将来被客户端消费会变成
		// 每次执行弹审批，反噬 run_script 等高频通道（2026-11-20 拍板）。
		{
			"name":        "lessons_query",
			"description": descLessons,
			"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":   map[string]any{"type": "string", "description": "检索词"},
					"profile": map[string]any{"type": "string", "description": "分片,如 cpp"},
					"limit":   map[string]any{"type": "integer", "description": "上限20/100"},
				},
				"required": []string{"query"},
			},
		},
		{
			"name":        "knowledge_query",
			"description": descKnowledge,
			"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索词"},
					"full":  map[string]any{"type": "boolean", "description": "true=返回全文"},
					"limit": map[string]any{"type": "integer", "description": "上限20/100"},
				},
				"required": []string{"query"},
			},
		},
		{
			"name":        "env_query",
			"description": descEnv,
			"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "检索词"},
					"limit": map[string]any{"type": "integer", "description": "上限20/100"},
				},
				"required": []string{"query"},
			},
		},
		{
			"name":        "run_script",
			"description": descRunScript,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"lang":       map[string]any{"type": "string", "enum": []string{"python", "go"}, "description": "缺省python;python=通用;go=计算(缓存)"},
					"code":       map[string]any{"type": "string", "description": "源码(JSON 直传)"},
					"args":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "argv 原样"},
					"cwd":        map[string]any{"type": "string", "description": "绝对路径(拒相对)"},
					"timeout_ms": map[string]any{"type": "integer", "description": "ms,60000/600000"},
				},
				"required": []string{"code"},
			},
		},
		{
			"name":        "run_exec",
			"description": descRunExec,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"exe":        map[string]any{"type": "string", "description": "PATH 名或绝对路径"},
					"args":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "argv 原样(/PID /T 不变形)"},
					"cwd":        map[string]any{"type": "string", "description": "绝对路径(拒相对)"},
					"timeout_ms": map[string]any{"type": "integer", "description": "ms,60000/600000"},
				},
				"required": []string{"exe"},
			},
		},
		{
			"name":        "net_fetch",
			"description": descNetFetch,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":           map[string]any{"type": "string", "description": "http/https 绝对地址"},
					"timeout_ms":    map[string]any{"type": "integer", "description": "每段ms,10000"},
					"save_to":       map[string]any{"type": "string", "description": "落盘绝对路径"},
					"preview_bytes": map[string]any{"type": "integer", "description": "预览4096"},
					"max_bytes":     map[string]any{"type": "integer", "description": "上限32MiB"},
				},
				"required": []string{"url"},
			},
		},
		{
			"name":        "wait",
			"description": descWait,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"type":       map[string]any{"type": "string", "description": "类型(必填):file-exists|file-contains|file-changed|port|process|http|cmd"},
					"path":       map[string]any{"type": "string", "description": "file-* 的文件路径"},
					"pattern":    map[string]any{"type": "string", "description": "子串(忽略大小写)"},
					"address":    map[string]any{"type": "string", "description": "host:port"},
					"pid":        map[string]any{"type": "integer", "description": "进程 PID"},
					"url":        map[string]any{"type": "string", "description": "HTTP URL"},
					"cmd":        map[string]any{"type": "string", "description": "type=cmd:平台 shell 命令串,单次探测≤5s,轮询≥500ms"},
					"argv":       map[string]any{"type": "array", "description": "type=cmd:精确 argv,优先于 cmd", "items": map[string]any{"type": "string"}},
					"cwd":        map[string]any{"type": "string", "description": "type=cmd:cwd(绝对路径)"},
					"timeout_ms": map[string]any{"type": "integer", "description": "ms,120000/590000"},
					"poll_ms":    map[string]any{"type": "integer", "description": "ms,200/5000"},
					"tail_lines": map[string]any{"type": "integer", "description": "命中取尾行数"},
				},
				"required": []string{"type"},
			},
		},
		{
			"name":        "log",
			"description": descLog,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"file":      map[string]any{"type": "string", "description": "日志文件路径(必填)"},
					"tail":      map[string]any{"type": "integer", "description": "尾读50/500"},
					"grep":      map[string]any{"type": "string", "description": "正则筛选行,如 ERROR"},
					"context":   map[string]any{"type": "integer", "description": "上下文,0"},
					"count":     map[string]any{"type": "boolean", "description": "true=只计数(问多少行)"},
					"offset":    map[string]any{"type": "integer", "description": "起始字节偏移"},
					"max_bytes": map[string]any{"type": "integer", "description": "4MiB/32MiB"},
				},
				"required": []string{"file"},
			},
		},
		{
			"name":        "batch",
			"description": descBatch,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"commands": map[string]any{
						"type":        "array",
						"description": "命令数组",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"exe":        map[string]any{"type": "string", "description": "程序名或绝对路径"},
								"args":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "argv 原样"},
								"cwd":        map[string]any{"type": "string", "description": "绝对路径(缺省进程 cwd)"},
								"timeout_ms": map[string]any{"type": "integer", "description": "ms,60000/600000"},
							},
							"required": []string{"exe"},
						},
					},
					"jobs":      map[string]any{"type": "integer", "description": "并发4/8"},
					"max_bytes": map[string]any{"type": "integer", "description": "每条64KiB"},
				},
				"required": []string{"commands"},
			},
		},
		{
			"name":        "lessons_submit",
			"description": descLessonsSubmit,
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"shard":      map[string]any{"type": "string", "description": "分片:general/cpp/windows/toolchain/zcode/experiment"},
					"summary":    map[string]any{"type": "string", "description": "摘要(单行)"},
					"root_cause": map[string]any{"type": "string", "description": "根因(单行)"},
					"fix":        map[string]any{"type": "string", "description": "正确模式(单行)"},
					"tags":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "受控 slug;wontfix=已知不处理,直入库"},
					"date":       map[string]any{"type": "string", "description": "YYYY-MM-DD,缺省今天"},
				},
				"required": []string{"shard", "summary", "root_cause", "fix"},
			},
		},
		{
			"name":        "grep",
			"description": descGrep,
			"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern":     map[string]any{"type": "string", "description": "正则(ripgrep 语法)"},
					"path":        map[string]any{"type": "string", "description": "搜索路径(缺省为服务进程 cwd)"},
					"glob":        map[string]any{"type": "string", "description": "rg -g 白名单"},
					"mode":        map[string]any{"type": "string", "description": "content|files|count"},
					"ignore_case": map[string]any{"type": "boolean", "description": "true=忽略大小写"},
					"max_results": map[string]any{"type": "integer", "description": "上限100/1000"},
				},
				"required": []string{"pattern"},
			},
		},
		{
			"name":        "glob",
			"description": descGlob,
			"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern":     map[string]any{"type": "string", "description": "glob,如 **/*.go"},
					"path":        map[string]any{"type": "string", "description": "查找目录(缺省 .)"},
					"max_results": map[string]any{"type": "integer", "description": "上限200/2000"},
				},
				"required": []string{"pattern"},
			},
		},
		{
			"name":        "list_tags",
			"description": descListTags,
			"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind": map[string]any{"type": "string", "description": "过滤:language|domain|tool|platform|disposition(缺省全部)"},
				},
				"required": []string{},
			},
		},
	}
}

// toolDefs 按启用集过滤工具定义；enabled 为 nil 时返回全量。
func toolDefs(enabled map[string]bool) []map[string]any {
	all := allToolDefs()
	if enabled == nil {
		return all
	}
	out := make([]map[string]any, 0, len(enabled))
	for _, d := range all {
		if enabled[d["name"].(string)] {
			out = append(out, d)
		}
	}
	return out
}

type toolsCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) handleToolsCall(req rpcRequest) rpcResponse {
	var p toolsCallParams
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		return errResult(req.ID, CodeInvalidParams, "tools/call params 需 {name, arguments}")
	}
	// 白名单双门之一（另一门在 tools/list 过滤）：只过滤列表不校验调用
	// 等于白名单可被直接 call 绕过。
	if s.enabled != nil && !s.enabled[p.Name] {
		return callTextErr(req.ID, toolDisabledMsg(p.Name))
	}
	switch p.Name {
	case "lessons_query":
		var args struct {
			Query   string `json:"query"`
			Profile string `json:"profile"`
			Limit   int    `json:"limit"`
		}
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "lessons_query", "arguments 解析失败: "+err.Error(), `{"query":"失败","limit":5}`)
		}
		if args.Query == "" {
			return callUsageErr(req.ID, "lessons_query", "query 必填（lessons_query 入参：query:string, profile?:string, limit?:int）", `{"query":"失败","limit":5}`)
		}
		text, err := s.lessonsText(args.Query, args.Profile, clampLimit(args.Limit))
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		return callText(req.ID, text)
	case "knowledge_query":
		var args struct {
			Query string `json:"query"`
			Full  bool   `json:"full"`
			Limit int    `json:"limit"`
		}
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "knowledge_query", "arguments 解析失败: "+err.Error(), `{"query":"水印","full":true}`)
		}
		if args.Query == "" {
			return callUsageErr(req.ID, "knowledge_query", "query 必填（knowledge_query 入参：query:string, full?:boolean, limit?:int）", `{"query":"水印","full":true}`)
		}
		text, err := s.knowledgeText(args.Query, args.Full, clampLimit(args.Limit))
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		return callText(req.ID, text)
	case "env_query":
		var args struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "env_query", "arguments 解析失败: "+err.Error(), `{"query":"Mac"}`)
		}
		if args.Query == "" {
			return callUsageErr(req.ID, "env_query", "query 必填（env_query 入参：query:string, limit?:int）", `{"query":"Mac"}`)
		}
		text, err := s.envText(args.Query, clampLimit(args.Limit))
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		return callText(req.ID, text)
	case "run_script":
		var args runScriptArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "run_script", "arguments 解析失败（args 数组元素须全为 string）: "+err.Error(), `{"lang":"python","code":"print(1)"}`)
		}
		return callText(req.ID, outcomeJSON(s.handleRunScript(args)))
	case "run_exec":
		var args runExecArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "run_exec", "arguments 解析失败（args 数组元素须全为 string）: "+err.Error(), `{"exe":"go","args":["version"]}`)
		}
		return callText(req.ID, outcomeJSON(s.handleRunExec(args)))
	case "net_fetch":
		var args netFetchArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "net_fetch", "arguments 解析失败: "+err.Error(), `{"url":"https://example.com","preview_bytes":2048}`)
		}
		b, err := json.Marshal(s.handleNetFetch(args))
		if err != nil {
			return callTextErr(req.ID, "错误: 序列化失败: "+err.Error())
		}
		return callText(req.ID, string(b))
	case "wait":
		var args waitArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "wait", "arguments 解析失败: "+err.Error(), `{"type":"file-exists","path":"C:/x/app.log","timeout_ms":120000}`)
		}
		b, err := json.Marshal(s.handleWait(args))
		if err != nil {
			return callTextErr(req.ID, "错误: 序列化失败: "+err.Error())
		}
		return callText(req.ID, string(b))
	case "log":
		var args logArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "log", "arguments 解析失败: "+err.Error(), `{"file":"C:/x/app.log","tail":50,"grep":"ERROR"}`)
		}
		if strings.TrimSpace(args.File) == "" {
			return callUsageErr(req.ID, "log", "file 必填（log 入参：file, tail?, grep?, context?, count?, offset?, max_bytes?）", `{"file":"C:/x/app.log","tail":50,"grep":"ERROR"}`)
		}
		out, err := s.handleLog(args)
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		b, err := json.Marshal(out)
		if err != nil {
			return callTextErr(req.ID, "错误: 序列化失败: "+err.Error())
		}
		return callText(req.ID, string(b))
	case "batch":
		var args batchArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "batch", "arguments 解析失败（args 数组元素须全为 string）: "+err.Error(), `{"commands":[{"exe":"git","args":["status"]}]}`)
		}
		if len(args.Commands) == 0 {
			return callUsageErr(req.ID, "batch", "commands 必填（非空数组）", `{"commands":[{"exe":"git","args":["status"]}]}`)
		}
		out, err := s.handleBatch(args)
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		b, err := json.Marshal(out)
		if err != nil {
			return callTextErr(req.ID, "错误: 序列化失败: "+err.Error())
		}
		return callText(req.ID, string(b))
	case "lessons_submit":
		var args lessonsSubmitArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "lessons_submit", "arguments 解析失败: "+err.Error(), `{"shard":"general","summary":"摘要","root_cause":"根因","fix":"修法","tags":["wontfix"]}`)
		}
		return callText(req.ID, s.handleLessonsSubmit(args))
	case "list_tags":
		var args struct {
			Kind string `json:"kind"`
		}
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "list_tags", "arguments 解析失败: "+err.Error(), `{"kind":"disposition"}`)
		}
		tags, err := s.store.ListTags()
		if err != nil {
			return callUsageErr(req.ID, "list_tags", err.Error(), `{"kind":"disposition"}`)
		}
		list := make([]map[string]string, 0, len(tags))
		for _, t := range tags {
			// kind 非空时过滤；未知 kind 返回空集而非报错，便于调用方容错。
			if args.Kind != "" && t.Kind != args.Kind {
				continue
			}
			list = append(list, map[string]string{"slug": t.Slug, "name": t.Name, "kind": t.Kind})
		}
		b, err := json.Marshal(map[string]any{"ok": true, "count": len(list), "tags": list})
		if err != nil {
			return callUsageErr(req.ID, "list_tags", "序列化失败: "+err.Error(), `{"kind":"disposition"}`)
		}
		return callText(req.ID, string(b))
	case "grep":
		var args grepArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "grep", "arguments 解析失败: "+err.Error(), `{"pattern":"TODO","path":"src/"}`)
		}
		if strings.TrimSpace(args.Pattern) == "" {
			return callUsageErr(req.ID, "grep", "pattern 必填（grep 入参：pattern:string, path?:string, glob?:string, mode?:content|files|count, ignore_case?:bool, max_results?:int）", `{"pattern":"TODO","path":"src/"}`)
		}
		text, err := s.handleGrep(args)
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		return callText(req.ID, text)
	case "glob":
		var args globArgs
		if err := unmarshalArgs(p.Arguments, &args); err != nil {
			return callUsageErr(req.ID, "glob", "arguments 解析失败: "+err.Error(), `{"pattern":"**/*.go"}`)
		}
		if strings.TrimSpace(args.Pattern) == "" {
			return callUsageErr(req.ID, "glob", "pattern 必填（glob 入参：pattern:string, path?:string, max_results?:int）", `{"pattern":"**/*.go"}`)
		}
		text, err := s.handleGlob(args)
		if err != nil {
			return callTextErr(req.ID, "错误: "+err.Error())
		}
		return callText(req.ID, text)
	default:
		return errResult(req.ID, CodeInvalidParams, "Unknown tool: "+p.Name)
	}
}

// unmarshalArgs 容忍 arguments 缺失（零值结构体），非对象/类型不符报错。
func unmarshalArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return err
	}
	return nil
}

// clampLimit 归一查询 limit：≤0（缺省/非法负值）回默认，超上限钳到上限。
func clampLimit(n int) int {
	if n <= 0 {
		return defaultQueryLimit
	}
	if n > maxQueryLimit {
		return maxQueryLimit
	}
	return n
}

// filterShard 按 profile 分片过滤条目（shardSet 空串=不过滤，原样返回）。
func filterShard(entries []store.Entry, profile string) []store.Entry {
	filter := shardSet(profile)
	if len(filter) == 0 {
		return entries
	}
	kept := make([]store.Entry, 0, len(entries))
	for _, e := range entries {
		if filter[e.Shard] {
			kept = append(kept, e)
		}
	}
	return kept
}

// searchTop 宽命中（过滤后 >limit）的相关性截断检索，统一委托
// query.SearchTop：单/多 token 的分流、种子与 AND 过滤口径只在 query 包
// 一处维护（历史 mcp 层重复分流的同构契约已收敛，避免两处语义漂移）。
func (s *Server) searchTop(kind, q string, limit int) ([]store.Entry, error) {
	return query.SearchTop(s.store, kind, q, limit)
}

// lessonsText 生成 lessons_query 文本：条目行形如 "#ce1e 08-23 | 摘要 | 根因 | 正确模式"
// （展示层剥离数字编号、前置短句柄，库内 body 不变——T5）。
// profile 非空时按逗号分隔分片过滤。命中数 ≤limit 走完全原路径（输出与
// 历史逐字节一致）；仅过滤后仍超 limit 时按相关性截断并在末尾追加提示行。
// 带 profile 的宽命中在全库窗口（maxQueryLimit）内截相关性再过滤——直接
// 取 top-limit 会把窗口外的分片条目吞成「无命中」（2026-11-11 修复）。
func (s *Server) lessonsText(q, profile string, limit int) (string, error) {
	entries, err := query.Search(s.store, store.KindLesson, q)
	if err != nil {
		return "", err
	}
	// 一次取全表句柄映射；失败 fail-open——退化为原 body 直出，查询不因新功能失败。
	handles, herr := s.store.HandleMap()
	if herr != nil {
		handles = nil
	}
	entries = filterShard(entries, profile)
	total := len(entries)
	truncated := false
	// 宽命中且带 profile：在全库宽窗口（maxQueryLimit）内截相关性再过滤——
	// 若在 top-limit 内截断后过滤，分片条目不在窗口内会被整体吞掉（profile
	// 明明有 total>limit 条命中却输出「无命中」）。窗口口径：过滤后数量
	// ==maxQueryLimit 时可能还有更多，报「≥」，否则报窗口内确切数。
	var filtered int
	switch {
	case total > limit && profile != "":
		if entries, err = s.searchTop(store.KindLesson, q, maxQueryLimit); err != nil {
			return "", err
		}
		entries = filterShard(entries, profile)
		filtered = len(entries)
		if filtered > limit {
			entries = entries[:limit]
		}
		truncated = true
	case total > limit:
		// 宽命中无 profile：相关性重取前 limit（FTS bm25 / LIKE id 序），
		// 输出与历史一致。
		if entries, err = s.searchTop(store.KindLesson, q, limit); err != nil {
			return "", err
		}
		truncated = true
	}
	var b strings.Builder
	// nScope：带 profile 的宽命中路径数量口径（见上方窗口注释）。
	nScope := ""
	if truncated && profile != "" {
		nScope = fmt.Sprintf("%d", filtered)
		if filtered == maxQueryLimit {
			nScope = "≥" + nScope
		}
	}
	if len(entries) == 0 {
		if truncated { // 宽+profile 且窗口内过滤后 0 条：有命中但全在窗口外，如实说明不吞
			fmt.Fprintf(&b, "该 profile 过滤后 0 条（lessons, q=%q, profile=%s）：该 profile 全库共 %d 条命中，均排在相关性窗口（前 %d）之外，本次未返回条目。\n建议：收窄查询词或调整 limit 重试。", q, profile, total, maxQueryLimit)
			return b.String(), nil
		}
		suffix := ""
		if profile != "" {
			suffix = fmt.Sprintf("（profile=%s 过滤后 0 条）", profile)
		}
		fmt.Fprintf(&b, "无命中（lessons, q=%q）%s。\n建议：换关键词重试（错误码/库名/中文短语）或试英文术语；多词按 AND 命中，可减少词或换关键词。", q, suffix)
		return b.String(), nil
	}
	if profile != "" {
		if truncated {
			fmt.Fprintf(&b, "该 profile 过滤后 %s 条命中（lessons, q=%q, profile=%s）\n", nScope, q, profile)
		} else {
			fmt.Fprintf(&b, "共 %d 条命中（lessons, q=%q, profile=%s）\n", total, q, profile)
		}
	} else {
		fmt.Fprintf(&b, "共 %d 条命中（lessons, q=%q）\n", total, q)
	}
	for i, e := range entries {
		line := e.Title // 正文缺失时退化为标题，不静默丢条目
		if body, ok, err := s.store.GetBody(e.EntryID); err != nil {
			return "", err
		} else if ok {
			line = strings.TrimRight(body, "\r\n")
			if handles != nil {
				line = parser.DisplayLessonBody(handles[e.EntryID], line)
			}
		}
		line += tagSuffix(e.Tags)
		fmt.Fprintf(&b, "[%d][%s] %s\n", i+1, e.Shard, line)
	}
	if truncated {
		if profile != "" {
			fmt.Fprintf(&b, "提示：该 profile 过滤后命中 %s 条，已按相关性取前 %d 条；收窄查询词或传 limit 参数查看更多。\n", nScope, len(entries))
		} else {
			fmt.Fprintf(&b, "提示：命中共 %d 条，已按相关性取前 %d 条；收窄查询词或传 limit 参数查看更多。\n", total, len(entries))
		}
	}
	return b.String(), nil
}

// tagSuffix 生成 lessons 条目行尾的标签展示：「 ｜tags: <slug清单>」仅当
// tags 非空；含处置标签 wontfix 再追加「（处置=不处理）」。不改行首/字段
// 顺序，无标签条目输出与历史逐字节一致（下行兼容）。
func tagSuffix(tags string) string {
	slugs := store.SplitTags(tags)
	if len(slugs) == 0 {
		return ""
	}
	suffix := " ｜tags: " + strings.Join(slugs, ",")
	for _, t := range slugs {
		if t == store.TagWontfix {
			return suffix + "（处置=不处理）"
		}
	}
	return suffix
}

// knowledgeText 生成 knowledge_query 文本：标题+摘要+别名，full=true 附全文。
// 截断策略与 lessonsText 相同：命中 ≤limit 走原路径，超限按相关性截断+提示行。
func (s *Server) knowledgeText(q string, full bool, limit int) (string, error) {
	entries, err := query.Search(s.store, store.KindKnowledge, q)
	if err != nil {
		return "", err
	}
	total := len(entries)
	truncated := false
	if total > limit {
		if entries, err = s.searchTop(store.KindKnowledge, q, limit); err != nil {
			return "", err
		}
		truncated = true
	}
	var b strings.Builder
	if len(entries) == 0 {
		fmt.Fprintf(&b, "无命中（knowledge, q=%q）。\n建议：换关键词重试（方案名/工具名/中文短语）或试英文术语；多词按 AND 命中，可减少词或换关键词。", q)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "共 %d 条命中（knowledge, q=%q）\n", total, q)
	for i, e := range entries {
		fmt.Fprintf(&b, "[%d][%s] %s\n", i+1, e.Shard, e.Title)
		if e.Summary != "" {
			fmt.Fprintf(&b, "  摘要: %s\n", e.Summary)
		}
		if e.Aliases != "" {
			fmt.Fprintf(&b, "  别名: %s\n", e.Aliases)
		}
		if full {
			if body, ok, err := s.store.GetBody(e.EntryID); err != nil {
				return "", err
			} else if ok {
				fmt.Fprintf(&b, "  ---- 全文 ----\n%s\n", strings.TrimRight(body, "\n"))
			}
		}
	}
	if truncated {
		fmt.Fprintf(&b, "提示：命中共 %d 条，已按相关性取前 %d 条；收窄查询词或传 limit 参数查看更多。\n", total, len(entries))
	}
	// 命中闭环：对实际返回的每条 knowledge 回写 hit_count（注入侧按
	// HitCount 排序，不 bump 则恒 0 排序失效）。today 口径与 CLI zb bump
	// 一致（time.Now）；fail-open——计数回写是旁路副作用，单个失败忽略，
	// 绝不影响查询结果，下一次命中会再尝试。
	now := time.Now()
	for _, e := range entries {
		if err := s.store.BumpEntryID(e.EntryID, now); err != nil {
			continue
		}
	}
	return b.String(), nil
}

// envText 生成 env_query 文本：标题（tags）+摘要+全文指针，行形态与
// knowledgeText 同构（无 full 参数——env 条目少而短，全文走 zb query 取，
// 控制注入面 token）。截断策略与 knowledgeText 相同；查询后对实际返回的
// 每条回写 hit_count（同 knowledge 命中闭环，fail-open）。
func (s *Server) envText(q string, limit int) (string, error) {
	entries, err := query.Search(s.store, store.KindEnv, q)
	if err != nil {
		return "", err
	}
	total := len(entries)
	truncated := false
	if total > limit {
		if entries, err = s.searchTop(store.KindEnv, q, limit); err != nil {
			return "", err
		}
		truncated = true
	}
	var b strings.Builder
	if len(entries) == 0 {
		fmt.Fprintf(&b, "无命中（env, q=%q）。\n建议：换关键词重试（主机名/平台/工具名/中文短语）；多词按 AND 命中，可减少词或换关键词。", q)
		return b.String(), nil
	}
	fmt.Fprintf(&b, "共 %d 条命中（env, q=%q）\n", total, q)
	for i, e := range entries {
		tags := e.Tags
		if tags == "" {
			tags = "any"
		}
		fmt.Fprintf(&b, "[%d] %s（%s）→ %s\n", i+1, e.Title, tags, e.Summary)
		fmt.Fprintf(&b, "  全文: zb query --kind env --q %q --full\n", e.Title)
	}
	if truncated {
		fmt.Fprintf(&b, "提示：命中共 %d 条，已按相关性取前 %d 条；收窄查询词或传 limit 参数查看更多。\n", total, len(entries))
	}
	// 命中闭环：同 knowledgeText 口径（BumpEntryID 白名单已含 env；
	// fail-open——计数回写是旁路副作用，绝不影响查询结果）。
	now := time.Now()
	for _, e := range entries {
		if err := s.store.BumpEntryID(e.EntryID, now); err != nil {
			continue
		}
	}
	return b.String(), nil
}

// shardSet 解析逗号分隔的 profile（容空白），空串返回 nil（不过滤）。
func shardSet(profile string) map[string]bool {
	var out map[string]bool
	for _, part := range strings.Split(profile, ",") {
		if p := strings.TrimSpace(part); p != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[p] = true
		}
	}
	return out
}

func isNotification(id json.RawMessage) bool {
	return len(id) == 0 || string(id) == "null"
}

func okResult(id json.RawMessage, result any) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
}

func errResult(id json.RawMessage, code int, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

// callText 把工具文本包成 tools/call result；isError 标记入参错误/执行异常。
func callText(id json.RawMessage, text string) rpcResponse {
	return okResult(id, callResult{Content: []contentBlock{{Type: "text", Text: text}}})
}

func callTextErr(id json.RawMessage, text string) rpcResponse {
	return okResult(id, callResult{Content: []contentBlock{{Type: "text", Text: text}}, IsError: true})
}

// callUsageErr 构造参数面错误：detail + 正确调用示例（AI 可直接照抄重试，
// 如参数解析失败/必填缺失）。
func callUsageErr(id json.RawMessage, tool, detail, example string) rpcResponse {
	return callTextErr(id, fmt.Sprintf("错误: %s；正确调用示例: %s（tool: %s）", detail, example, tool))
}
