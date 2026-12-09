// Package mcpbridge 实现 zb 对远程 HTTP MCP 上游的 stdio 桥接。
//
// 本包只做协议搬运与固定重试：重试策略是编译期常量（无配置面），
// 上游推送的 notification 原样转发，最终响应按 JSON-RPC id 配对。
package mcpbridge

import "time"

// 固定策略数值。改行为必须改代码并同步改测试，避免运行期配置漂移。
const (
	// connectFirstTimeout 是连接阶段（TCP 建连 + TLS 握手完成）首次尝试时限。
	connectFirstTimeout = 10 * time.Second
	// connectRetryTimeout 是连接阶段第二次尝试时限；超时值本身即退避。
	connectRetryTimeout = 20 * time.Second

	// controlFirstTimeout 是幂等请求（整次尝试：连接 + 等响应）首次时限。
	controlFirstTimeout = 10 * time.Second
	// controlRetryTimeout 是幂等请求第二次尝试时限。
	controlRetryTimeout = 20 * time.Second
	// controlTotalBudget 是幂等请求的总预算（含全部尝试），防止重试叠加拖垮调用方。
	controlTotalBudget = 50 * time.Second

	// callHardCap 是 tools/call 的桥接侧硬保护：只为防 ZCode 放弃后 goroutine
	// 泄漏，必须远大于 ZCode 侧 60s 上限，不得成为更短的等待上限。
	callHardCap = 110 * time.Second

	// cacheTTL 是缓存新鲜期（T2 使用，此处仅定义）。
	cacheTTL = 24 * time.Hour
	// refreshAfter 是「早于此间隔不做后台刷新」的阈值（T2 使用）。
	refreshAfter = time.Hour
)

// Policy 是桥接的固定重试策略（代码常量，无配置面；测试用短时长副本）。
type Policy struct {
	ConnectTimeouts []time.Duration // 连接阶段逐次尝试时限：10s, 20s
	ControlTimeouts []time.Duration // 幂等请求整次尝试时限：10s, 20s
	ControlBudget   time.Duration   // 幂等请求总预算（含多次尝试）：50s
	CallHardCap     time.Duration   // tools/call 桥接侧硬保护：110s
	CacheTTL        time.Duration   // 缓存新鲜期：24h（T2 用）
	RefreshAfter    time.Duration   // 早于此间隔不做后台刷新：1h（T2 用）
}

// DefaultPolicy 返回生产策略。切片每次新建，调用方修改返回值不会污染其它调用。
func DefaultPolicy() Policy {
	return Policy{
		ConnectTimeouts: []time.Duration{connectFirstTimeout, connectRetryTimeout},
		ControlTimeouts: []time.Duration{controlFirstTimeout, controlRetryTimeout},
		ControlBudget:   controlTotalBudget,
		CallHardCap:     callHardCap,
		CacheTTL:        cacheTTL,
		RefreshAfter:    refreshAfter,
	}
}
