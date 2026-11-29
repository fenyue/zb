package httpapi

import (
	"testing"

	"zb/internal/store"
)

// 测试统一构造入口（httpapi 测试隔离，架构提案 #6）：New 的缺省兜底
// （quota creds 解析真实 ~/.zcode/v2/config.json）裸调时必然触达真实
// 用户文件，ZCode 改配置 mtime 变化即拖动整包 testcache。本入口强制
// 前置 WithHomeDir 假根——quota 兜底解析落到不存在路径 fail-open 空
// 凭据客户端，测试零真实文件读取；调用方显式 opts（含 WithHomeDir/
// WithQuota/WithZCodeDB）后置应用可覆盖默认。

// newTestAPI 起缺省形态测试 API（version "0.2.0-test"、tokenFile 空=
// 写接口 503）。
func newTestAPI(t *testing.T, s *store.Store, opts ...Option) *API {
	return newTestAPITok(t, s, "", opts...)
}

// newTestAPITok 带写接口 token 文件变体（candidates/knowledge 等写路径
// 测试用；tokenFile 语义与 New 参数一致）。
func newTestAPITok(t *testing.T, s *store.Store, tokenFile string, opts ...Option) *API {
	t.Helper()
	all := append([]Option{WithHomeDir(t.TempDir())}, opts...)
	return New(s, "0.2.0-test", tokenFile, all...)
}
