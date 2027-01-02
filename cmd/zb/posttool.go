// posttool 子命令——PostToolUse 五源合一 hook 进程壳（2026-11-02 合并，
// 2026-12-02 并入双派提醒第四源，2026-12-10 并入敏感面提醒第五源）。
//
// 背景：每次工具调用 ZCode 按注册条目逐条孵化 hook 进程（单进程孵化
// ~125ms 下限）；原 PostToolUse 挂 hint/steer/stale 三条 → 3×125ms/次，
// 合并后单进程顺序执行核心逻辑并聚合输出 → 1×125ms/次；第四源（双派
// 提醒）仅在 tool_name=Agent/Task 且 subagent_type 非空时触发，第五源
// （敏感面提醒）仅在 Bash 且命令为 git commit 时触发，其他工具零 IO 早退。
//
// 输出契约：ZCode 对一次 PostToolUse 只读一份合法 stdout JSON。各源输出
// schema 相同（单行 {"additionalContext":"..."}，静默时不输出），聚合 =
// 各源非空 context 以空行拼接进同一字段后输出单行 JSON；多段 JSON 直接
// 拼接是非法 JSON，绝不这样输出。全空则零输出。
//
// 退出码：hint/stale/dualdispatch 恒 0，steer 在 PostToolUse 事件恒 0（其
// exit 2 只在 UserPromptSubmit 分支）；防御性取最严格者透传。一切内部错误
// fail-open 恒 0（引擎对 PostToolUse hook 非零 exit 会 throw，zcode.cjs 实证）。
//
// stdin 一次读取，各源喂独立副本（hook payload 相同）。旧子命令
// hint/steer/stale 保持原样注册可用（Mac 旧配置兼容），posttool 是纯增量。
//
// PostToolUseFailure（2026-11-26）：ZCode 对工具失败只发 PostToolUseFailure
// 不发 PostToolUse（zcode.cjs 执行器：throw 与 isError 结果两种失败形态都
// 走该分支），install 以同 command/args/timeout/无 matcher 把本进程注册到
// 该事件。posttoolRunWith 按 stdin 的 hook_event_name 分流——失败载荷无
// tool_response，错误文本落成 tool_response 副本后只跑 hint 与 stale 两源
// （各源取舍见该函数注释）。
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"zb/internal/deliveryguard"
	"zb/internal/dualdispatch"
	"zb/internal/guard"
	"zb/internal/ledger"
	"zb/internal/paths"
	"zb/internal/stale"
	"zb/internal/steer"
)

// cmdPostTool 是 posttool 的进程壳（测试走 posttoolRun 注入 IO）。
func cmdPostTool(args []string) int {
	return posttoolRun(args, os.Stdin, os.Stdout)
}

// toolFailed 报告 hook 载荷是否为工具失败事件（hook_event_name=
// PostToolUseFailure）。缺省/其它事件/畸形 JSON 一律 false=成功路径。
func toolFailed(raw []byte) bool {
	var p struct {
		Event string `json:"hook_event_name"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	return p.Event == "PostToolUseFailure"
}

// failureHintPayload 失败载荷→hint 匹配面副本：PostToolUseFailure 载荷没有
// tool_response，把错误文本落成 tool_response 字符串字段（其余键字节原样
// 保留），hint 源零改动即可在失败面命中响应面规则。取材序：error（字符串
// =error.message）→ error_details.message → error_details 整体 JSON；全空或
// 任何解析异常都原样返回（fail-open；此时命令面 tool_input.command 规则
// 仍可命中）。
func failureHintPayload(raw []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return raw
	}
	text := ""
	if v, ok := fields["error"]; ok {
		_ = json.Unmarshal(v, &text) // 非字符串形态（对象/null）：text 保持空
	}
	if strings.TrimSpace(text) == "" {
		if v, ok := fields["error_details"]; ok {
			var d struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(v, &d); err == nil {
				text = d.Message
			}
			if strings.TrimSpace(text) == "" && string(v) != "null" {
				text = string(v)
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		return raw
	}
	resp, err := json.Marshal(text)
	if err != nil {
		return raw
	}
	fields["tool_response"] = resp
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// posttoolSrcs posttool 各源与两处留痕的调用面：生产=真实实现
// （prodPosttoolSrcs）；测试注入记录器断言成功/失败两类载荷下的分发
// ——「失败分支跳过某源」若只靠零副作用间接推断，跳过与被调但静默无从
// 区分。
type posttoolSrcs struct {
	host       func(raw []byte, dataRoot string, warn io.Writer)
	ledger     func(raw []byte, dataDir string, warn io.Writer, now time.Time)
	steer      func(stdin io.Reader, stdout io.Writer) int
	hint       func(args []string, stdin io.Reader, stdout io.Writer) int
	knownIssue func(args []string, stdin io.Reader, stdout io.Writer) int
	delivery   func(stdin io.Reader, stdout io.Writer, dbPath, statePath string, now time.Time) int
	stale      func(args []string, stdin io.Reader, stdout io.Writer) int
	dual       func(raw []byte, stdout io.Writer, dataDir string) int
	sensitive  func(raw []byte, stdout io.Writer, dataRoot string) int
}

// prodPosttoolSrcs 生产调用面（steer 无参：读 ZCode db 默认路径，与原
// PostToolUse 挂点同参）。
func prodPosttoolSrcs() posttoolSrcs {
	return posttoolSrcs{
		host:   recordHostSessionEvent,
		ledger: recordLedgerCommit,
		steer: func(stdin io.Reader, stdout io.Writer) int {
			return steer.Run(nil, stdin, stdout)
		},
		hint:     hintRun,
		delivery: deliveryHintRun,
		stale:    stale.Run,
		dual:     dualDispatchRun,
		// 敏感面提醒（2026-12-10）：仅 Bash 且命令含 git 执行词时进入
		// （判定放宽到任意 git 子命令，靠窗口内提交+sha 去重决定是否提醒；
		// 其余工具零 IO 早退）。
		sensitive: sensitiveSurfaceRun,
		// 已知问题注入源：仅失败分支在 hint 之后调用（成功路径零调用）。
		knownIssue: knownIssueRun,
	}
}

func posttoolRun(args []string, stdin io.Reader, stdout io.Writer) (code int) {
	return posttoolRunWith(prodPosttoolSrcs(), args, stdin, stdout)
}

// posttoolRunWith 与进程壳分离的 IO 核（测试注入 IO 与调用面）。
//
// 事件分流（2026-11-26，install 以同 command/args/timeout/无 matcher 把本
// 进程注册到 PostToolUseFailure）：ZCode 对工具失败只发 PostToolUseFailure
// 不发 PostToolUse（zcode.cjs 执行器 throw 与 isError 结果两种失败形态都走
// 该分支），载荷无 tool_response，错误文本在 error（字符串）与
// error_details（{message,type}）（zcode.cjs createCompatibleHookStdin）。
// 失败载荷下各源的取舍（逐个读源码核验）：
//   - steer：源内按事件分流，非 PostToolUse 直接 exit 0 零副作用 → 不调；
//   - hint：错误文本落成 tool_response 副本（failureHintPayload）后照常
//     匹配——响应面规则在失败面生效的唯一入口；
//   - knownIssue：失败分支 hint 之后调用——用错误特征检索 lessons（wontfix
//     优先）并注入结论/处置，未命中静默；成功路径不调用；
//   - delivery hint：跳过——交付提醒与工具成败无关，失败边沿注入会白耗
//     30min 节流窗（提醒打到错误处理时刻，真正的交付时刻反而静默）；
//   - stale：照常——漂移轨只读 session_id，与工具成败正交，
//     失败边沿同样是工具调用观察点（B3 同错漂移恰以失败为素材）；
//   - dualdispatch：跳过——失败边沿不提醒补派且不耗轮询预算（成功路径下
//     亦仅 Agent/Task 且 subagent_type 非空时进入，其他工具零 IO 早退）；
//   - 宿主会话事件/台账 commit·deploy 两处留痕：跳过——失败的
//     RenameSession/部署不是事实；recordLedgerCommit 的 deploy 门靠
//     response 的 FAIL/ERROR 文本，失败载荷无 response 会把失败部署误记
//     成已部署。
//
// 成功路径（含无 hook_event_name 的旧形态载荷）调用顺序与行为零变化。
func posttoolRunWith(srcs posttoolSrcs, args []string, stdin io.Reader, stdout io.Writer) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open：posttool 自身故障不影响会话
		}
	}()
	fs := flag.NewFlagSet("posttool", flag.ContinueOnError)
	// flag 错误信息丢弃：stdout 只承载注入 JSON，stderr 无契约作用（hint 同款）。
	fs.SetOutput(io.Discard)
	data := fs.String("data", "", "db 目录（分发给 hint 与 stale，同参口径；空=两源自默认）")
	if err := fs.Parse(args); err != nil {
		return 0
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return 0
	}
	failed := toolFailed(raw)
	// 宿主会话事件留痕（2026-11-16）：CreateSession/RenameSession 追加到数据
	// 根 host-subsessions.jsonl（宿主子会话围栏待遇判定面+audit-sessions 核查
	// 数据源）。全程 fail-open：失败仅 stderr 一行，不影响 posttool 聚合输出
	// 与退出码。dataRoot 换算与 guardRun 不同源（2026-11-16 审计 P2-1 如实
	// 更正）：posttool 此处 --data 缺省走 paths.DataRoot()，guardRun 的
	// --data 缺省是空串不解析（各自内部另有缺省口径，勿混写）。
	hostRoot := ""
	if *data != "" {
		hostRoot = filepath.Dir(*data)
	} else {
		hostRoot = paths.DataRoot()
	}
	if !failed {
		srcs.host(raw, hostRoot, os.Stderr)
	}
	// 台账第四源（2026-11-16 REQ-001 db 化）：git commit/deploy 自动入
	// events 表。ledgerRoot 与 hostRoot 同一 --data 口径——*data 指向
	// store 的 db 目录（缺省 paths.DBDir()），台账库在其下 ledger/ 子目录。
	// 全程 fail-open（stderr 一行，不影响聚合输出与退出码）。
	ledgerData := *data
	if ledgerData == "" {
		ledgerData = paths.DBDir()
	}
	if !failed {
		srcs.ledger(raw, ledgerData, os.Stderr, time.Now())
	}
	// 顺序执行五源（steer 排水 → hint 匹配 → stale 闲时轨 → dualdispatch
	// 双派提醒 → 敏感面提醒），stdout 各自缓冲收集后聚合。各源内部行为零
	// 变化：hint 留痕、steer 水位与 T7 标记、stale 去重状态、dualdispatch
	// 状态照旧落盘，只是 stdout 收进缓冲由本进程统一出口。
	var outs []string
	strictest := 0
	feed := func(srcRaw []byte, run func(stdin io.Reader, stdout io.Writer) int) {
		var buf bytes.Buffer
		if c := run(bytes.NewReader(srcRaw), &buf); c != 0 && strictest == 0 {
			strictest = c
		}
		outs = append(outs, buf.String())
	}
	if !failed {
		feed(raw, srcs.steer)
	}
	var hintArgs []string
	staleArgs := []string{"--event", "posttool"}
	// delivery hint 状态文件路径：--data 指示的数据根（hint 同款 Dir 换算
	// ——guard-rules/留痕同级），--data 空=缺省数据根解析。保测试假根隔离，
	// 防未来 payload 带 session_id 时静默写真实数据根（P2-3）。
	var deliveryState string
	if *data != "" {
		hintArgs = []string{"--data", *data}
		staleArgs = append([]string{"--data", *data}, staleArgs...)
		deliveryState = filepath.Join(filepath.Dir(*data), "hint-state.json")
	}
	hintRaw := raw
	if failed {
		hintRaw = failureHintPayload(raw)
	}
	feed(hintRaw, func(stdin io.Reader, stdout io.Writer) int {
		return srcs.hint(hintArgs, stdin, stdout)
	})
	// 已知问题注入（2026-12-03）：失败边沿用错误特征检索 lessons（wontfix
	// 优先），命中注入结论+处置、未命中静默；仅失败分支调用，成功路径零
	// 行为变化（领域致命项 3）。args 与 hint 同 --data 口径。
	if failed && srcs.knownIssue != nil {
		feed(raw, func(stdin io.Reader, stdout io.Writer) int {
			return srcs.knownIssue(hintArgs, stdin, stdout)
		})
	}
	// delivery hint（2026-11-08 方案 2）：门 A 命中+30min 硬窗节流 → 恰时
	// 提醒「最终回复必须完整含命令本体」。db/状态走缺省解析（ZCode 客户端
	// 库+数据根 hint-state.json），零新 flag——install 条目不变，部署即生效。
	if !failed {
		feed(raw, func(stdin io.Reader, stdout io.Writer) int {
			return srcs.delivery(stdin, stdout, "", deliveryState, time.Now())
		})
	}
	feed(raw, func(stdin io.Reader, stdout io.Writer) int {
		return srcs.stale(staleArgs, stdin, stdout)
	})
	// 双派提醒（2026-12-02 并入第四源）：仅 Agent/Task 且 subagent_type 非空时
	// 进入检查，其他工具零 IO 早退；轮询总上限 2500ms，保障整体 <3.5s。
	if !failed && srcs.dual != nil && isDualDispatchCandidate(raw) {
		var buf bytes.Buffer
		if c := srcs.dual(raw, &buf, *data); c != 0 && strictest == 0 {
			strictest = c
		}
		outs = append(outs, buf.String())
	}
	// 敏感面提醒（2026-12-10 第五源）：仅 Bash 且命令含 git 执行词时进入
	// （其余工具/命令零 IO 早退）；清单缺失时源内直接返回、不起 git 进程。
	if !failed && srcs.sensitive != nil && isSensitiveSurfaceCandidate(raw) {
		var buf bytes.Buffer
		if c := srcs.sensitive(raw, &buf, hostRoot); c != 0 && strictest == 0 {
			strictest = c
		}
		outs = append(outs, buf.String())
	}
	if ctx := mergeContexts(outs); ctx != "" {
		js, merr := json.Marshal(struct {
			AdditionalContext string `json:"additionalContext"`
		}{ctx})
		if merr != nil {
			return 0
		}
		fmt.Fprintln(stdout, string(js))
	}
	return strictest
}

// extractContext 从单源 stdout 提取 additionalContext 值；空输出/非法
// JSON/空值一律 ""（单源故障不拖垮聚合——fail-open）。
func extractContext(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	var m struct {
		AdditionalContext string `json:"additionalContext"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return ""
	}
	return m.AdditionalContext
}

// mergeContexts 聚合多源 context：非空值以空行拼接（stale 内部双轨同款
// 分隔），全空返回 ""（调用方不输出）。
func mergeContexts(outs []string) string {
	parts := make([]string, 0, len(outs))
	for _, o := range outs {
		if c := extractContext(o); c != "" {
			parts = append(parts, c)
		}
	}
	return strings.Join(parts, "\n\n")
}

// parseDualDispatchInput 纯内存解析双派提醒输入：仅 tool_name 为 Agent 或
// Task、tool_input.subagent_type 非空且携带 session_id/sessionId 时返回
// ok=true；其他一切工具零 IO 早退。
func parseDualDispatchInput(raw []byte) (sessionID, agent string, ok bool) {
	var p struct {
		SessionID      string `json:"session_id"`
		SessionIDCamel string `json:"sessionId"`
		ToolName       string `json:"tool_name"`
		ToolInput      struct {
			SubagentType   string `json:"subagent_type"`
			SubagentTypeCC string `json:"subagentType"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", "", false
	}
	if p.ToolName != "Agent" && p.ToolName != "Task" {
		return "", "", false
	}
	agent = firstNonEmpty(p.ToolInput.SubagentType, p.ToolInput.SubagentTypeCC)
	if agent == "" {
		return "", "", false
	}
	sessionID = strings.TrimSpace(p.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(p.SessionIDCamel)
	}
	if sessionID == "" {
		return "", "", false
	}
	return sessionID, agent, true
}

func isDualDispatchCandidate(raw []byte) bool {
	_, _, ok := parseDualDispatchInput(raw)
	return ok
}

// dualDispatchRun PostToolUse 第四源（双派提醒）：复用 defaultZCodeDB() 与
// <home>/.zcode/agents，按 --data 口径隔离状态文件；全程 fail-open 恒 exit 0。
func dualDispatchRun(raw []byte, stdout io.Writer, dataDir string) (code int) {
	defer func() {
		if recover() != nil {
			code = 0
		}
	}()
	sessionID, agent, ok := parseDualDispatchInput(raw)
	if !ok {
		return 0
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return 0
	}
	dbPath, err := defaultZCodeDB()
	if err != nil {
		return 0
	}
	// 开关门控：配置缺失/损坏=三源全关（零读写），仅对已开启源提醒。
	pairs := dualdispatch.LoadPairConfig(dataDir)
	msg := dualdispatch.Check(sessionID, agent, dualdispatch.Options{
		AgentsDir: filepath.Join(home, ".zcode", "agents"),
		StatePath: dualdispatch.StatePath(dataDir),
		ZCodeDB:   dbPath,
		Pairs:     &pairs,
	})
	if msg == "" {
		return 0
	}
	js, err := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{msg})
	if err != nil {
		return 0
	}
	fmt.Fprintln(stdout, string(js))
	return 0
}

// deliveryHintWindow 是 delivery hint 注入节流硬窗（领域致命项 5：30min）。
const deliveryHintWindow = 30 * time.Minute

// deliveryHintContext 是门 A 命中时的恰时提醒（单行；含「折叠」供验收断言）。
const deliveryHintContext = "提醒：用户在等命令或验证步骤。中间段输出会被客户端折叠，最终回复必须完整包含命令本体与关键参数（禁『见上一条』）。"

// deliveryHintState 是 hint-state.json 的形态（落数据根，与 guard-rules/
// 留痕同级；lastDeliveryHintAt 为 Unix 毫秒）。
type deliveryHintState struct {
	LastDeliveryHintAt int64 `json:"lastDeliveryHintAt"`
}

// defaultHintStatePath 状态文件缺省位置=数据根（steer defaultStatePath
// 同款 paths.DataRoot() 口径）。
func defaultHintStatePath() string {
	return filepath.Join(paths.DataRoot(), "hint-state.json")
}

// loadDeliveryHintState 读状态：文件缺失/损坏=零值=可注入（fail-open，
// hint 多注入一次无害）。
func loadDeliveryHintState(path string) deliveryHintState {
	raw, err := os.ReadFile(path)
	if err != nil {
		return deliveryHintState{}
	}
	var st deliveryHintState
	if err := json.Unmarshal(raw, &st); err != nil {
		return deliveryHintState{}
	}
	return st
}

// saveDeliveryHintState 写状态：失败 stderr 留痕不阻断注入（fail-open，
// 多注入一次无害——领域致命项 5）。log 默认走 stderr：stdout 是注入通道，
// 禁混入任何诊断输出。
func saveDeliveryHintState(path string, st deliveryHintState) {
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	if werr := os.WriteFile(path, raw, 0o644); werr != nil {
		log.Printf("delivery hint 状态写失败（不阻断注入）: %v", werr)
	}
}

// deliveryHintRun 是 PostToolUse 恰时 hint（2026-11-08 方案 2）：本回合
// 用户消息命中请求词表（门 A）且距上次注入 >30min → additionalContext
// 提醒。流程=stdin 解析 session_id（steer 同款双形态键）→ 节流窗检查
// （窗内零输出且不触 db）→ 门 A 取数判定 → 命中才写状态+注入。一切异常
// /未命中/无 session 键零输出 fail-open。dbPath/statePath 空取缺省（测试
// 注入假路径，禁碰真库）；hint 注入自身只落 part synthetic、不落
// session_input → 门 A 数据源不受污染（领域致命项 3）。
func deliveryHintRun(stdin io.Reader, stdout io.Writer, dbPath, statePath string, now time.Time) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open：sqlite 转译层 panic 也兜成静默
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return 0
	}
	var payload struct {
		SessionID      string `json:"session_id"`
		SessionIDCamel string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0
	}
	sessionID := payload.SessionID
	if sessionID == "" {
		sessionID = payload.SessionIDCamel
	}
	if strings.TrimSpace(sessionID) == "" {
		return 0 // 无会话键=零副作用（posttool 既有隔离口径）
	}
	if statePath == "" {
		statePath = defaultHintStatePath()
	}
	if now.Sub(time.UnixMilli(loadDeliveryHintState(statePath).LastDeliveryHintAt)) < deliveryHintWindow {
		return 0 // 同 30min 窗内：零输出（零值时间戳=远古→可注入）
	}
	if dbPath == "" {
		dbPath = deliveryguard.DefaultDBPath()
	}
	if !deliveryguard.MatchUserTurn(dbPath, sessionID) {
		return 0 // 门 A 未中/取数失败：零输出且不写状态（下次工具间隙再判）
	}
	saveDeliveryHintState(statePath, deliveryHintState{LastDeliveryHintAt: now.UnixMilli()})
	js, merr := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{deliveryHintContext})
	if merr != nil {
		return 0
	}
	fmt.Fprintln(stdout, string(js))
	return 0
}

// ---- 宿主会话事件留痕（2026-11-16，宿主子会话围栏待遇）----

// hostSessionIDRe create 事件 sessionId 正则兜底：tool_response 为字符串包裹
// 等 JSON 解析不可达形态时从原文提取（hex 段限长 64）。命中后仍须过
// createSessionID 的全串锚定+prompt 回显双重收紧（2026-11-16 审计 P1-2）。
var hostSessionIDRe = regexp.MustCompile(`sess_[0-9a-fA-F-]{8,64}`)

// hostSessionIDExactRe 兜底候选全串锚定校验（防御未来提取逻辑改动引入部分
// 匹配误用；字符集/限长与 hostSessionIDRe 一致）。
var hostSessionIDExactRe = regexp.MustCompile(`^sess_[0-9a-fA-F-]{8,64}$`)

// recordHostSessionEvent CreateSession/RenameSession 事件留痕：tool_name 命中
// 即解析 sid/extra 追加 host-subsessions.jsonl。全程 fail-open——解析失败/
// 未命中静默返回（create 无 sid 的行无判定价值，不写不报），写失败仅 warn
// 一行；任何 panic 兜底不影响 posttool 聚合输出。
//
// sid 取值：create=tool_response.sessionId（JSON 解析，Go 键匹配大小写宽容；
// 失败再正则兜底）；rename=tool_input.sessionId（被改名会话，聚合键必须是
// 目标会话而非发起编排的 payload.session_id），缺省回退 payload session_id。
func recordHostSessionEvent(raw []byte, dataRoot string, warn io.Writer) {
	defer func() {
		if recover() != nil && warn != nil {
			fmt.Fprintln(warn, "zb posttool: host-subsessions 留痕异常（fail-open）")
		}
	}()
	var p struct {
		ToolName  string `json:"tool_name"`
		SessionID string `json:"session_id"`
		ToolInput struct {
			Prompt    string `json:"prompt"`
			Title     string `json:"title"`
			SessionID string `json:"sessionId"`
		} `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	var event, sid, extra string
	switch p.ToolName {
	case "CreateSession":
		event = "create"
		sid = createSessionID(p.ToolResponse, p.ToolInput.Prompt)
		if sid == "" {
			return
		}
		extra = firstLineRunes(p.ToolInput.Prompt, 80)
	case "RenameSession":
		event = "rename"
		sid = p.ToolInput.SessionID
		if sid == "" {
			sid = p.SessionID
		}
		extra = strings.TrimSpace(p.ToolInput.Title)
		if sid == "" {
			return
		}
	default:
		return
	}
	if err := guard.AppendHostEvent(dataRoot, event, sid, extra); err != nil && warn != nil {
		fmt.Fprintln(warn, "zb posttool: host-subsessions 追加失败（fail-open）: "+err.Error())
	}
}

// createSessionID 从 tool_response 定位 sessionId：先 JSON 解析
// （{"sessionId":...}；Go json 键匹配大小写宽容，sessionId/SessionID 同中），
// 失败再正则原文兜底。兜底三重收紧（2026-11-16 审计 P1-2：恶意 prompt 内嵌
// sess_<主会话id> 被 tool_response 原文回显即污染注册表→主会话被误判宿主
// 子会话）：①提取串过全串锚定校验（限长上限）；②候选是 prompt 子串=回显
// 污染特征，弃用；③任一不满足返回空串=不记录该 create 事件（宁漏记不误记）。
func createSessionID(resp json.RawMessage, prompt string) string {
	if len(resp) == 0 {
		return ""
	}
	var r struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(resp, &r); err == nil && r.SessionID != "" {
		return r.SessionID
	}
	cand := hostSessionIDRe.FindString(string(resp))
	if !hostSessionIDExactRe.MatchString(cand) {
		return ""
	}
	if prompt != "" && strings.Contains(prompt, cand) {
		return ""
	}
	return cand
}

// firstLineRunes 取首行并截 n rune（create extra 契约：prompt 首行截 80）。
func firstLineRunes(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// ---- 台账第四源（2026-11-16 REQ-001 db 化，裁决 6/7）----

// ledgerGitBudget 本源所有 git 调用共享的单一总预算（2026-12-10 hook
// 总预算任务）：hook 注册上限 5000ms，敏感面源另有 1.2s；2.5s + 1.2s +
// 其余源与进程开销 ≈ 4.0s < 5000ms。git 变慢时主动放弃后续调用而不是
// 被 ZCode 杀掉——被杀=本批次所有注入与台账全部丢失。
// 变量而非常量：多笔批量入库语义类测试可临时放宽（不依赖机器速度），
// 生产恒为 2500ms。
var ledgerGitBudget = 2500 * time.Millisecond

const (
	// ledgerMaxCommits 时效窗内最多回填的提交笔数：每笔一次 git diff-tree，
	// 批量提交/rebase 时笔数无上限会让正常路径也累积到秒级；超出只取最新
	// 20 笔（更早的漏记，fail-open，可人工补记）。
	ledgerMaxCommits = 20
	// ledgerMinCallBudget 单次 diff-tree 的最低预算门槛：剩余不足 100ms 时
	// 起了也必被截断成空 files 事件，直接跳过并留痕（R1 D2），不写退化记录。
	ledgerMinCallBudget = 100 * time.Millisecond
	// ledgerLockMax 单笔入库写锁等待上限（与 internal/ledger 的
	// hookLockTimeout 同值）：实际取 min(本值, 剩余预算)，锁等待计入总预算
	// （R1 D3——固定空等 2s/笔会击穿 5000ms 注册上限）。
	ledgerLockMax = 2 * time.Second
	// deployEffectWindow 效果判定时效窗：当前 exe 修改时间早于 now-6h 说明
	// 不是刚部署的，跳过开库/查 git（避免每次工具调用都做效果判定）。
	deployEffectWindow = 6 * time.Hour
	// deployMtimeSkew exe 修改时间允许比 now 晚多少仍算窗内（见 recordDeployByExe）。
	deployMtimeSkew = 2 * time.Second
)

// deployedRevision 当前运行 exe 构建提交来源（包级变量便于测试注入替身）。
var deployedRevision = ledger.DeployedBuildRevision

// recordLedgerCommit git commit/deploy 自动入台账 events 表：
// ①commit 判定：tool_name=Bash 且命令过 token 判定（切段跳全局选项后首
// 动词=commit，禁裸子串）；
// ②deploy 效果判定优先：当前运行 exe 嵌入的构建提交属于 cwd 仓库、exe
// 6h 内修改过且尚未记录 deploy:<rev> → deploy:<rev>（via=exe，不受
// tool_name 限制）；兜底是词级命令判定（Bash command 或 run_exec 的
// exe+args，response 无 FAIL/ERROR）→ deploy:<HEAD>（via=cmd）；
// ③权威值重执行 `git -C <cwd> log -1`（禁解析 -m 文本，避 #249a 形态）；
// ④commit 300s 时效窗（|now-commit_ct|>300s 判非本次产物丢弃）；
// ⑤项目台账库存在才写（未建库静默=零副作用），dedup 由库侧 UNIQUE 收敛。
// 全程 fail-open：判定不中静默，失败 stderr 一行，panic recover。
func recordLedgerCommit(raw []byte, dataDir string, warn io.Writer, now time.Time) {
	defer func() {
		if recover() != nil && warn != nil {
			fmt.Fprintln(warn, "zb posttool: ledger commit 留痕异常（fail-open）")
		}
	}()
	var p struct {
		ToolName  string `json:"tool_name"`
		SessionID string `json:"session_id"`
		Cwd       string `json:"cwd"`
		ToolInput struct {
			Command string          `json:"command"`
			Exe     string          `json:"exe"`
			Args    json.RawMessage `json:"args"`
		} `json:"tool_input"`
		ToolResponse json.RawMessage `json:"tool_response"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	if strings.TrimSpace(p.Cwd) == "" {
		return
	}
	isCommit := p.ToolName == "Bash" && ledger.IsGitCommitCommand(p.ToolInput.Command)
	// 命令判定输入：Bash 的 command，或 run_exec 的 exe+args 拼成命令行
	// 走同一套词级判定（commit 判定仍只看 Bash）。
	cmd := ""
	if p.ToolName == "Bash" {
		cmd = p.ToolInput.Command
	} else if strings.TrimSpace(p.ToolInput.Exe) != "" {
		cmd = strings.TrimSpace(p.ToolInput.Exe + " " + strings.Join(parseToolArgs(p.ToolInput.Args), " "))
	}
	isDeploy := !isCommit && cmd != "" && ledger.IsDeployCommand(cmd) &&
		!ledger.ResponseSignalsFailure(p.ToolResponse)
	// 预算从进入 git 取数面开始计时：commit 的 log/diff-tree 与 deploy 的
	// 效果/命令判定共用同一截止时间；每次调用前取 min(5s, 剩余)，剩余 ≤0
	// 即放弃后续 git 调用（fail-open，stderr 一行）。
	deadline := time.Now().Add(ledgerGitBudget)
	gitTimeout := func(max time.Duration) time.Duration {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0
		}
		return min(rem, max)
	}
	// budgetExhausted 统一预算耗尽出口：git 报错时区分「超预算被中止」与
	// 普通失败（后者保留原 stderr 文案口径），返回是否已按预算放弃。
	budgetExhausted := func(err error) bool {
		if time.Until(deadline) > 0 {
			return false
		}
		msg := "zb posttool: ledger git 预算耗尽，放弃剩余 git 调用（fail-open）"
		if err != nil {
			msg += ": " + err.Error()
		}
		warnOne(warn, msg)
		return true
	}
	if isCommit {
		// 链式多 commit 回填：一次 Bash 连打多笔 git commit 时只记 HEAD -1
		// 会漏中间笔（历史实证：夜批多提交缺口根因）。--since 窗口内逐笔
		// 入库，逐笔复核时效窗（裁决 6 双保险），dedup 由库侧 UNIQUE 收敛。
		cs, cerr := ledger.GitRecentCommits(p.Cwd, now.Add(-ledger.FreshWindow), gitTimeout(5*time.Second))
		if cerr != nil {
			if !budgetExhausted(cerr) {
				warnOne(warn, "zb posttool: ledger git log 失败（fail-open）: "+cerr.Error())
			}
			return
		}
		// 先按 300s 时效窗过滤、再按新→旧截断（R1 D1）：顺序反了会让未来/
		// 窗外时间戳占满 20 个名额，把窗内提交整体挤出上限导致零入库。
		fresh := make([]ledger.CommitInfo, 0, len(cs))
		for _, c := range cs {
			if d := now.Sub(time.Unix(c.Unix, 0)); d > ledger.FreshWindow || d < -ledger.FreshWindow {
				continue // 时效窗外=非本次工具调用的产物，丢弃（裁决 6）
			}
			fresh = append(fresh, c)
		}
		if len(fresh) == 0 {
			return
		}
		// 过滤后按 GitRecentCommits 原序（新→旧，同秒提交靠 git 父链定序，
		// 不能按 Unix 重排）截断，只回填最新 ledgerMaxCommits 笔。
		if len(fresh) > ledgerMaxCommits {
			warnOne(warn, fmt.Sprintf("zb posttool: ledger 时效窗内 %d 笔提交超过上限 %d，截断只回填最新 %d 笔（fail-open）",
				len(fresh), ledgerMaxCommits, ledgerMaxCommits))
			fresh = fresh[:ledgerMaxCommits]
		}
		for _, c := range fresh {
			// 剩余预算少于单次 diff-tree 最低门槛时直接跳过（R1 D2）：强行
			// 调用只会被截断成空 files 事件，留痕但不写退化记录。
			rem := time.Until(deadline)
			if rem <= ledgerMinCallBudget {
				warnOne(warn, fmt.Sprintf("zb posttool: ledger diff-tree 预算不足（剩余 %v），跳过 sha=%s（fail-open）", rem, c.SHA))
				continue
			}
			files := ledger.GitCommitFiles(p.Cwd, c.SHA, gitTimeout(5*time.Second))
			if len(files) == 0 && time.Until(deadline) <= 0 {
				warnOne(warn, fmt.Sprintf("zb posttool: ledger diff-tree 预算耗尽，跳过 sha=%s（fail-open）", c.SHA))
				continue
			}
			// 写锁等待同样计入总预算（R1 D3）：剩余不足时提前放弃，不再按
			// hookLockTimeout 固定空等 2s/笔击穿注册上限。
			rem = time.Until(deadline)
			if rem <= 0 {
				warnOne(warn, fmt.Sprintf("zb posttool: ledger 预算耗尽，跳过入库 sha=%s（fail-open）", c.SHA))
				continue
			}
			if err := ledger.RecordHookEventWithTimeout(dataDir, p.Cwd, c.SHA, c.Unix, c.Subject, p.SessionID,
				files, false, min(ledgerLockMax, rem)); err != nil {
				warnOne(warn, "zb posttool: ledger 入库放弃（fail-open）: "+err.Error())
			}
		}
		return
	}
	// ①效果判定优先（不受 tool_name 限制）：当前 exe 刚部署且构建提交属于
	// cwd 仓库 → 记 deploy:<rev>（via=exe）。命中即返回，不再走命令判定。
	if recordDeployByExe(dataDir, p.Cwd, p.SessionID, warn, now, deadline, gitTimeout, budgetExhausted) {
		return
	}
	// ②命令判定兜底（两步都没命中时直接返回：不开库、不调 git）。
	if !isDeploy {
		return
	}
	timeout := gitTimeout(5 * time.Second)
	if timeout <= 0 {
		budgetExhausted(nil)
		return
	}
	sha, _, _, err := ledger.GitHead(p.Cwd, timeout)
	if err != nil {
		if !budgetExhausted(err) {
			warnOne(warn, "zb posttool: ledger git log 失败（fail-open）: "+err.Error())
		}
		return
	}
	// deploy 事件只记 sha（无 files 参数，R1 D4）：不再额外起一次 diff-tree
	// 白耗共享预算。
	rem := time.Until(deadline)
	if rem <= 0 {
		warnOne(warn, "zb posttool: ledger 预算耗尽，跳过 deploy 入库（fail-open）")
		return
	}
	if err := ledger.RecordDeployEventWithTimeout(dataDir, p.Cwd, sha, p.SessionID, "cmd", false, min(ledgerLockMax, rem)); err != nil {
		warnOne(warn, "zb posttool: ledger 入库放弃（fail-open）: "+err.Error())
	}
}

// recordDeployByExe 效果判定：当前运行 exe 的构建提交属于 cwd 仓库、exe
// 修改时间在 deployEffectWindow 内且尚未记录 deploy:<rev> → 记一条 deploy
// 事件（via=exe，modified=构建时是否含未提交改动）。返回 true 表示已记录
// （调用方不再走命令判定）；false 表示未命中/放弃。
func recordDeployByExe(dataDir, cwd, sessionID string, warn io.Writer, now time.Time,
	deadline time.Time, gitTimeout func(time.Duration) time.Duration, budgetExhausted func(error) bool) bool {
	rev, modified, ok := deployedRevision()
	if !ok {
		return false
	}
	exePath, err := os.Executable()
	if err != nil {
		return false
	}
	fi, err := os.Stat(exePath)
	if err != nil {
		return false
	}
	// 时效窗取半开区间 [−容差, 6h)：恰好 6h 不算「刚部署」；exe 修改时间明显
	// 在 now 之后（时钟回拨/拷来的文件带未来时间戳）同样不算——负时差若放行，
	// 此后长达那段「未来」时长都会被当成刚部署。容差吸收 FAT 系 2 秒时间戳
	// 粒度（便携包放 U 盘时，拷完立刻启动，修改时间可能被进位到未来 2 秒内）。
	age := now.Sub(fi.ModTime())
	if age < -deployMtimeSkew || age >= deployEffectWindow {
		return false
	}
	if time.Until(deadline) <= 0 {
		return false
	}
	exists, err := ledger.HasHookEvent(dataDir, cwd, "deploy:"+rev)
	if err != nil || exists {
		return false
	}
	timeout := gitTimeout(5 * time.Second)
	if timeout <= 0 {
		budgetExhausted(nil)
		return false
	}
	sha, _, _, err := ledger.GitCommitInfo(cwd, rev, timeout)
	if err != nil {
		// rev 不属于当前仓库=当前项目不是该 exe 的源码仓库：静默放弃；
		// 仅预算耗尽时留痕。
		budgetExhausted(err)
		return false
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		warnOne(warn, "zb posttool: ledger 预算耗尽，跳过 deploy 入库（fail-open）")
		return false
	}
	if err := ledger.RecordDeployEventWithTimeout(dataDir, cwd, sha, sessionID, "exe", modified, min(ledgerLockMax, rem)); err != nil {
		warnOne(warn, "zb posttool: ledger 入库放弃（fail-open）: "+err.Error())
	}
	return true
}

// parseToolArgs 解析 tool_input.args（run_exec 的字符串数组）；形态不符返回
// nil（fail-open：该工具不走命令判定）。
func parseToolArgs(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var args []string
	if json.Unmarshal(raw, &args) != nil {
		return nil
	}
	return args
}

// warnOne stderr 一行（warn 为 nil 时静默——测试注入空 writer 口径）。
func warnOne(warn io.Writer, msg string) {
	if warn != nil {
		fmt.Fprintln(warn, msg)
	}
}
