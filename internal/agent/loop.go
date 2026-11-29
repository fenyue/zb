package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// RunRequest 单次 agent 任务输入：System+Prompt 构成初始对话，
// Tools 供模型 tool_use 调用，Limits 为双硬顶（必填，零值拒跑）。
type RunRequest struct {
	System    string
	Prompt    string
	Tools     []Tool
	Limits    Limits
	MaxTokens int // 单请求 max_tokens（Anthropic 必填）；<=0 用 DefaultMaxTokens
}

// Run 执行一次 agent 任务：system+首条 user message 起循环——响应
// content 含 tool_use 块则执行工具、回灌 tool_result 续循环；无 tool_use
// 块即终态（stop_reason=end_turn 为正常完成，其他 stop_reason 按截断留痕）。
//
// 中断判定次序（每轮响应后）：预算硬顶 → 自然终态 → 轮数硬顶。预算
// 先判（真金白银优先），触顶即 Truncated=true 返回 nil error，不再执行
// 该轮待处理工具（避免无回报的副作用）。error 仅系统失败：Limits 非法、
// API 重试耗尽、响应不可解码、ctx 取消（调用方 fail-closed 记 failed）。
func Run(ctx context.Context, c *Client, req RunRequest) (RunResult, error) {
	if c == nil {
		return RunResult{}, errors.New("agent: nil Client")
	}
	if req.Limits.MaxTurns < 1 {
		return RunResult{}, errors.New("agent: Limits.MaxTurns must be >= 1")
	}
	if req.Limits.BudgetTokens < 1 {
		return RunResult{}, errors.New("agent: Limits.BudgetTokens must be >= 1")
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}

	payload := messagePayload{
		Model:     c.model,
		MaxTokens: maxTokens,
		System:    req.System,
		Tools:     make([]toolPayload, 0, len(req.Tools)),
	}
	toolset := make(map[string]Tool, len(req.Tools))
	for _, t := range req.Tools {
		payload.Tools = append(payload.Tools, toolPayload{Name: t.Name(), InputSchema: t.Schema()})
		toolset[t.Name()] = t
	}
	payload.Messages = []Message{{Role: "user", Content: mustJSON([]Block{{Type: "text", Text: req.Prompt}})}}

	var res RunResult
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		resp, err := c.sendMessage(ctx, payload)
		if err != nil {
			return res, fmt.Errorf("agent: turn %d: %w", res.Turns+1, err)
		}
		res.Turns++
		res.TokensIn += resp.Usage.InputTokens
		res.TokensOut += resp.Usage.OutputTokens
		res.FinalText = textOf(resp.Blocks)

		if res.TokensIn+res.TokensOut > req.Limits.BudgetTokens {
			res.Truncated, res.TruncateReason = true, TruncateBudget
			return res, nil
		}
		uses := toolUsesOf(resp.Blocks)
		if len(uses) == 0 {
			if resp.StopReason != "end_turn" {
				res.Truncated, res.TruncateReason = true, "stop_reason:"+resp.StopReason
			}
			return res, nil
		}
		if res.Turns >= req.Limits.MaxTurns {
			res.Truncated, res.TruncateReason = true, TruncateMaxTurns
			return res, nil
		}

		// 不变量：assistant content 原样全量回传（字节级 RawContent，含
		// thinking 块及其 signature），只在其后追加 tool_result 的 user
		// message——丢弃 thinking 块可能被网关签名校验拒绝（GLM-5.3 多轮
		// 实测约束，2026-09-14）。禁改为重编 Blocks 结构。
		payload.Messages = append(payload.Messages, Message{Role: "assistant", Content: resp.RawContent})

		results := make([]Block, 0, len(uses))
		for _, tu := range uses {
			res.ToolCalls++
			tr := execTool(ctx, toolset, tu)
			res.ToolLog = append(res.ToolLog, ToolCallInfo{Tool: tu.Name, IsError: tr.IsError})
			results = append(results, Block{
				Type:      "tool_result",
				ToolUseID: tu.ID,
				Content:   tr.Content,
				IsError:   tr.IsError,
			})
		}
		// 同轮全部 tool_use 的 tool_result 必须合并进单条 user message 且
		// 与 tool_use 同序（Anthropic 契约：每个 tool_use 都要在下一消息
		// 得到对应 tool_result）。
		payload.Messages = append(payload.Messages, Message{Role: "user", Content: mustJSON(results)})
	}
}

// execTool 按名查工具执行：未知工具→error 结果回模型；panic 恢复为
// error 结果——单工具失败不杀循环，交模型自纠。
func execTool(ctx context.Context, toolset map[string]Tool, tu Block) (res ToolResult) {
	t, ok := toolset[tu.Name]
	if !ok {
		return ToolResult{Content: fmt.Sprintf("unknown tool: %s", tu.Name), IsError: true}
	}
	defer func() {
		if r := recover(); r != nil {
			res = ToolResult{Content: fmt.Sprintf("tool %s panicked: %v", tu.Name, r), IsError: true}
		}
	}()
	return t.Run(ctx, tu.Input)
}

func toolUsesOf(blocks []Block) []Block {
	var uses []Block
	for _, b := range blocks {
		if b.Type == "tool_use" {
			uses = append(uses, b)
		}
	}
	return uses
}

// textOf 拼接全部非空 text 块（thinking 不是产出文本）。
func textOf(blocks []Block) string {
	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// mustJSON 仅序列化 []Block（string/bool/RawMessage 组合不可能失败）；
// json.RawMessage 若持非法 JSON 会在此 panic——其唯一来源是响应解析，
// 解析已保证合法。
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
