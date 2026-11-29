package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	apiVersion  = "2023-06-01" // anthropic-version 头（Messages API 稳定版）
	maxAttempts = 4            // 1 次首发 + <=3 次重试（契约上限）
	maxBody     = 32 << 20     // 单响应体 32MB 上限（1M token 文本约数 MB，防失控读入）
)

// Client 是 Anthropic 兼容 Messages API 非流式客户端（POST {baseURL}/
// v1/messages）。无会话状态、可复用；apiKey 只存内存，永不出现在
// String()/错误文本中（领域致命项 2：零凭据泄漏——http 错误文本只含
// URL/超时信息，不含请求头，无泄漏面）。
type Client struct {
	baseURL      string
	apiKey       string
	model        string // 已 normalizeModel 的直调名
	hc           *http.Client
	retryBackoff time.Duration // 指数退避基数（1s→2s→4s）；测试调小提速
}

// NewClient：baseURL 形如 https://open.bigmodel.cn/api/anthropic（尾 /
// 容忍），model 接受 ZCode 语法（自动去 provider 前缀）。
func NewClient(baseURL, apiKey, model string) *Client {
	return &Client{
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		apiKey:       apiKey,
		model:        normalizeModel(model),
		hc:           &http.Client{Timeout: 120 * time.Second},
		retryBackoff: time.Second,
	}
}

// String 脱敏打印：key 只暴露设置状态，禁入任何输出（致命项 2）。
func (c *Client) String() string {
	key := "unset"
	if c.apiKey != "" {
		key = "set"
	}
	return fmt.Sprintf("agent.Client{base:%q, model:%q, key:%s}", c.baseURL, c.model, key)
}

// Block 是 content 块并集：thinking/text/tool_use 来自响应解析，
// tool_result 由循环构造。解析忽略未知字段（网关前向兼容）；assistant
// 回传走 RawContent 原样字节而非重编本结构（thinking 不变量见 loop.go）。
type Block struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// thinking 块（GLM-5.3 实测响应含）
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	// tool_use 块
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// tool_result 块（循环构造，置于 user message 的 content 数组——
	// Anthropic 官方契约：tool_use_id/is_error/content 三字段）
	ToolUseID string `json:"tool_use_id,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// Message 是 messages[] 元素。Content 存原始 JSON 字节：assistant 回传
// 必须原样全量，统一走字节避免结构体重编丢字段。
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// Usage 计量。input_tokens 已含 cache_read（项目会话口径不变量），预算
// 按 input+output 累计不重复计费。
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

type toolPayload struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type messagePayload struct {
	Model     string        `json:"model"`
	MaxTokens int           `json:"max_tokens"`
	System    string        `json:"system,omitempty"`
	Tools     []toolPayload `json:"tools,omitempty"`
	Messages  []Message     `json:"messages"`
}

// apiResponse 单次成功响应：Blocks 供循环判定，RawContent 供 assistant
// 回传原样字节。
type apiResponse struct {
	Blocks     []Block
	RawContent json.RawMessage
	StopReason string
	Usage      Usage
}

// sendMessage 发一轮非流式请求。200 但响应形状不可解码视为协议故障，
// 不重试直接失败（重试救不了确定性错误，fail-closed）。
func (c *Client) sendMessage(ctx context.Context, p messagePayload) (apiResponse, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return apiResponse{}, fmt.Errorf("agent: marshal request: %w", err)
	}
	data, err := c.post(ctx, body)
	if err != nil {
		return apiResponse{}, err
	}
	var wire struct {
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      Usage           `json:"usage"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return apiResponse{}, fmt.Errorf("agent: decode response: %w", err)
	}
	var blocks []Block
	if len(wire.Content) > 0 {
		if err := json.Unmarshal(wire.Content, &blocks); err != nil {
			return apiResponse{}, fmt.Errorf("agent: decode content blocks: %w", err)
		}
	}
	return apiResponse{Blocks: blocks, RawContent: wire.Content, StopReason: wire.StopReason, Usage: wire.Usage}, nil
}

// post 带限次重试的端点调用：仅 429/5xx/网络错可重试（指数退避
// retryBackoff*(1,2,4)），其余 4xx 直接失败（参数/鉴权错误重试无意义）。
// ctx 取消立即中止，不吃退避也不重试。
func (c *Client) post(ctx context.Context, body []byte) ([]byte, error) {
	url := c.baseURL + "/v1/messages"
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(c.retryBackoff << (attempt - 1)):
			}
		}
		data, retry, err := c.once(ctx, url, body)
		if err == nil {
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retry {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("agent: POST %s failed after %d attempts: %w", url, maxAttempts, lastErr)
}

func (c *Client) once(ctx context.Context, url string, body []byte) (data []byte, retryable bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("anthropic-version", apiVersion)
	req.Header.Set("content-type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, true, err // 网络错/超时：可重试
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, true, err // 读体中断视同网络错：可重试
	}
	if resp.StatusCode == http.StatusOK {
		return data, false, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, true, fmt.Errorf("agent: http %d: %.200s", resp.StatusCode, data)
	}
	return nil, false, fmt.Errorf("agent: http %d: %s", resp.StatusCode, apiErrorMessage(data))
}

// apiErrorMessage 提取 Anthropic 错误体 {"error":{"message":...}}；
// 提不出给截断原文，空体给占位（错误文本必须可归因）。
func apiErrorMessage(data []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	if len(data) == 0 {
		return "(empty body)"
	}
	return fmt.Sprintf("%.200s", data)
}

// Complete 发单轮无工具请求：system+user 文本 → assistant 文本（不经
// agent 循环）。供结构化评审类调用（ops candidate 审核）复用本 client
// 的重试/超时/脱敏面；maxTokens<=0 回落 DefaultMaxTokens。返回值为全部
// text 块拼接（thinking/tool_use 非文本输出，textOf 已按类型过滤）。
func (c *Client) Complete(ctx context.Context, system, user string, maxTokens int) (string, error) {
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	resp, err := c.sendMessage(ctx, messagePayload{
		Model: c.model, MaxTokens: maxTokens, System: system,
		Messages: []Message{{Role: "user", Content: mustJSON([]Block{{Type: "text", Text: user}})}},
	})
	if err != nil {
		return "", err
	}
	return textOf(resp.Blocks), nil
}
