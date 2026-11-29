// Package agent 提供 Anthropic 兼容 Messages API 客户端与工具循环。
// 本包是 impl（采纳即实现）的唯一模型调用通道；integrate/tune 定时任务
// 已确定性化零模型，不经本包（设计终态 C）。
//
// 双硬顶不变量：max_turns（一轮=一次 /v1/messages 请求）与 budget_tokens
// （累计 input+output）任一触顶即中断，RunResult.Truncated=true 附原因，
// 不构成 error——error 只留给系统失败（网络/HTTP/解码/ctx 取消），
// 调用方 fail-closed 置 failed 留痕。
package agent

import (
	"context"
	"encoding/json"
	"strings"
)

// ToolResult 是工具执行结果：Content 原样回给模型，失败也走这里并以
// IsError 标注（映射 tool_result.is_error）引导模型自纠——单工具失败
// 不杀循环（循环契约）。
type ToolResult struct {
	Content string
	IsError bool
}

// Tool 是循环可调用工具的契约（T2 循环与 T3 工具集的钉子，双方按此实现）。
type Tool interface {
	Name() string
	Schema() map[string]any // anthropic tools[].input_schema
	Run(ctx context.Context, input json.RawMessage) ToolResult
}

// Limits 双硬顶（防失控循环与失控计费）。两字段必须 >=1：零值 Limits
// 直接拒跑——硬顶不可被零值静默失效（fail-closed）。
type Limits struct {
	MaxTurns     int   // 最大 API 请求轮数（一轮=一次请求）
	BudgetTokens int64 // 累计 input_tokens+output_tokens 预算，超过即中断
}

// 双硬顶与单请求 max_tokens 的缺省值；ops config 缺省与此对齐（设计终态
// C/D）。DefaultMaxTokens 为网关侧保守值，调用方可经 RunRequest 覆盖。
const (
	DefaultMaxTurns     = 40
	DefaultBudgetTokens = 500000
	DefaultMaxTokens    = 8192
)

// TruncateReason 取值（stop_reason 异常终止为 "stop_reason:"+实际值）。
const (
	TruncateMaxTurns = "max_turns"
	TruncateBudget   = "budget_tokens"
)

// RunResult 是一次 agent 任务的终态。Truncated=true 表示被硬顶或异常
// stop_reason 截断（非 error）；FinalText 为终轮已产出文本（截断时可能
// 为空）。ToolLog 供 runs.jsonl 的 tool 摘要字段（设计终态 C.4）。
type RunResult struct {
	FinalText      string
	Turns          int
	TokensIn       int64
	TokensOut      int64
	ToolCalls      int
	ToolLog        []ToolCallInfo
	Truncated      bool
	TruncateReason string
}

// ToolCallInfo 单次工具调用最小摘要：只记名与成败，不记 input/output
// 全文（runs.jsonl 留痕体积与敏感面控制）。
type ToolCallInfo struct {
	Tool    string
	IsError bool
}

// normalizeModel 把 ZCode 配置语法模型名转直调名：`local-glm/GLM-5.3`
// 的 `local-glm/` 是 provider 前缀，直发网关报 1211 模型不存在
// （2026-09-14 首发实测 400）。取首个 `/` 后整段；无 `/` 原样返回。
func normalizeModel(model string) string {
	if i := strings.Index(model, "/"); i >= 0 {
		return model[i+1:]
	}
	return model
}
