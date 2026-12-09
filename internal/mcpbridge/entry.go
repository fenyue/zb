// entry.go：桥接条目的纯函数与命令入口。
//
// 一个桥接条目是 config.json 里 mcp.servers.<name> 的 stdio 形态：
//
//	{"type":"stdio","command":"<zb.exe>","args":["bridge","--data","<db>","--name","<name>"],
//	 "env":{"ZB_BRIDGE_UPSTREAM":"{\"url\":...,\"headers\":{...}}",
//	        "ZB_BRIDGE_ORIGINAL":"{<adopt 前的整个条目>}"},"timeoutMs":60000}
//
// 本文件只依赖标准库：cliops 与 httpapi 都可 import，避免二者互相依赖。
// 上游 URL 与 headers（含 API key）只存在于 config.json 的 env 字符串里，
// 本文件的错误信息与日志一律不携带其值。
package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// EnvUpstream 是桥接条目的上游规格环境变量名（JSON：UpstreamSpec）。
	EnvUpstream = "ZB_BRIDGE_UPSTREAM"
	// EnvOriginal 是 adopt 前原始条目环境变量名（JSON 对象）。
	EnvOriginal = "ZB_BRIDGE_ORIGINAL"

	// BridgeTimeoutMs 是桥接条目缺省 server 级超时；与既有 exa http 条目一致。
	// 已有 timeoutMs 的条目保留原值（BuildBridged 只在缺键时补）；detach 据此
	// 区分「adopt 注入的缺省值」与「用户桥接期间显式改过的值」。
	BridgeTimeoutMs float64 = 60000
)

// UpstreamSpec 是 env.ZB_BRIDGE_UPSTREAM 的 JSON 形态。
type UpstreamSpec struct {
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

// IsBridged 按「形态」判定桥接条目：args 中出现 "bridge"，且 env 里至少
// 有 ZB_BRIDGE_UPSTREAM / ZB_BRIDGE_ORIGINAL 之一。不依赖 command 的 exe
// 文件名（改名/跨平台产物名变化后仍须全链路识别）。
func IsBridged(entry map[string]any) bool {
	if entry == nil {
		return false
	}
	env, ok := entry["env"].(map[string]any)
	if !ok {
		return false
	}
	_, hasUpstream := env[EnvUpstream]
	_, hasOriginal := env[EnvOriginal]
	if !hasUpstream && !hasOriginal {
		return false
	}
	args, ok := entry["args"].([]any)
	if !ok {
		return false
	}
	for _, a := range args {
		if s, ok := a.(string); ok && s == "bridge" {
			return true
		}
	}
	return false
}

// ParseOriginal 只依赖 env.ZB_BRIDGE_ORIGINAL 反序列化 adopt 前的原始条目。
// 与 ParseBridged 分离：上游规格（ZB_BRIDGE_UPSTREAM）被删/改坏时，detach
// 仍能凭 ORIGINAL 还原。错误文本只含键名与 JSON 语法错误（不含任何值）。
func ParseOriginal(entry map[string]any) (map[string]any, error) {
	if !IsBridged(entry) {
		return nil, errors.New("条目不是桥接形态（env/args 不匹配）")
	}
	env, ok := entry["env"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("桥接条目缺少 env 对象")
	}
	origRaw, ok := env[EnvOriginal].(string)
	if !ok || strings.TrimSpace(origRaw) == "" {
		return nil, fmt.Errorf("桥接条目缺少 %s", EnvOriginal)
	}
	original := map[string]any{}
	if err := json.Unmarshal([]byte(origRaw), &original); err != nil {
		return nil, fmt.Errorf("%s 不是合法 JSON: %w", EnvOriginal, err)
	}
	if original == nil {
		return nil, fmt.Errorf("%s 不是 JSON 对象", EnvOriginal)
	}
	return original, nil
}

// ParseBridged 反序列化桥接条目的 env 两个键（上游规格 + 原始条目）。
// 错误文本只含键名与 JSON 语法错误（不含任何密钥/URL 值）。
func ParseBridged(entry map[string]any) (spec UpstreamSpec, original map[string]any, err error) {
	if !IsBridged(entry) {
		return UpstreamSpec{}, nil, errors.New("条目不是桥接形态（env/args 不匹配）")
	}
	env, ok := entry["env"].(map[string]any)
	if !ok {
		return UpstreamSpec{}, nil, fmt.Errorf("桥接条目缺少 env 对象")
	}
	upRaw, ok := env[EnvUpstream].(string)
	if !ok || strings.TrimSpace(upRaw) == "" {
		return UpstreamSpec{}, nil, fmt.Errorf("桥接条目缺少 %s", EnvUpstream)
	}
	if err := json.Unmarshal([]byte(upRaw), &spec); err != nil {
		return UpstreamSpec{}, nil, fmt.Errorf("%s 不是合法 JSON: %w", EnvUpstream, err)
	}
	if strings.TrimSpace(spec.URL) == "" {
		return UpstreamSpec{}, nil, fmt.Errorf("%s 缺少 url", EnvUpstream)
	}
	original, err = ParseOriginal(entry)
	if err != nil {
		return UpstreamSpec{}, nil, err
	}
	return spec, original, nil
}

// BuildBridged 把 entry 原地改成桥接形态，写回 entry（调用方负责落盘）。
// 非桥接条目必须带 url（http 形态）；原条目整份深拷贝进 EnvOriginal。
// 已是桥接条目时复用其 env 里的 spec/original，只刷新 command/args/env
// （幂等：同一入参重复调用结果逐键相等）。
func BuildBridged(entry map[string]any, exePath, dbDir, name string) error {
	if entry == nil {
		return errors.New("桥接条目为空")
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("桥接服务器名不能为空")
	}
	if !filepath.IsAbs(exePath) {
		return fmt.Errorf("exe 路径必须绝对：%s", exePath)
	}
	var spec UpstreamSpec
	var original map[string]any
	if IsBridged(entry) {
		parsed, orig, err := ParseBridged(entry)
		if err != nil {
			return err
		}
		spec, original = parsed, orig
	} else {
		// adopt 只接受 http 形态：stdio 条目（command 非空）与 sse 等其它
		// type 一律拒绝，避免把不可桥接的条目改坏。
		if v, has := entry["command"]; has {
			if s, ok := v.(string); !ok || s != "" {
				return fmt.Errorf("条目带 command（非 http 形态），拒绝 adopt")
			}
		}
		if v, has := entry["type"]; has {
			s, ok := v.(string)
			if !ok || (s != "" && s != "http" && s != "streamable-http") {
				return fmt.Errorf("条目 type=%v 不是 http 形态（仅支持 http/streamable-http），拒绝 adopt", v)
			}
		}
		rawURL, _ := entry["url"].(string)
		if strings.TrimSpace(rawURL) == "" {
			return errors.New("条目不是桥接形态且缺少 url（仅支持 http 上游）")
		}
		parsed, uerr := url.Parse(rawURL)
		if uerr != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return errors.New("条目 url 的 scheme 仅支持 http/https，拒绝 adopt")
		}
		headers, err := headerStrings(entry["headers"])
		if err != nil {
			return err
		}
		spec = UpstreamSpec{URL: rawURL, Headers: headers}
		original, err = deepCopyEntry(entry)
		if err != nil {
			return err
		}
	}
	// 形态键收敛：http 形态的 url/headers 移入 spec，外层不再保留副本
	//（密钥只留 env 一处）；timeoutMs 等非形态键原样保留。
	delete(entry, "url")
	delete(entry, "headers")
	entry["type"] = "stdio"
	entry["command"] = exePath
	entry["args"] = []any{"bridge", "--data", dbDir, "--name", name}
	if _, ok := entry["timeoutMs"]; !ok {
		entry["timeoutMs"] = BridgeTimeoutMs
	}
	if err := RewriteBridged(entry, spec, original); err != nil {
		return err
	}
	// 写盘前自证（两路评审共同要求）：构造结果必须可被本包自己的识别/解析
	// 函数接受，否则宁可不落盘也不能写出一份桥接进程读不懂的配置。
	if !IsBridged(entry) {
		return errors.New("内部断言失败：构造结果不是桥接形态，拒绝写盘")
	}
	if _, _, err := ParseBridged(entry); err != nil {
		return fmt.Errorf("内部断言失败：构造结果不可解析（%v），拒绝写盘", err)
	}
	return nil
}

// RewriteBridged 只改桥接条目的 env 两个键（command/args/timeoutMs 等不动），
// 供设置页改 Key 时同步 ZB_BRIDGE_UPSTREAM 与 ZB_BRIDGE_ORIGINAL。
func RewriteBridged(entry map[string]any, spec UpstreamSpec, original map[string]any) error {
	if entry == nil {
		return errors.New("桥接条目为空")
	}
	if strings.TrimSpace(spec.URL) == "" {
		return fmt.Errorf("%s 缺少 url", EnvUpstream)
	}
	if original == nil {
		return fmt.Errorf("%s 不能为空", EnvOriginal)
	}
	upJSON, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("序列化 %s: %w", EnvUpstream, err)
	}
	origJSON, err := json.Marshal(original)
	if err != nil {
		return fmt.Errorf("序列化 %s: %w", EnvOriginal, err)
	}
	env, _ := entry["env"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	env[EnvUpstream] = string(upJSON)
	env[EnvOriginal] = string(origJSON)
	entry["env"] = env
	return nil
}

// WarmCache 预热桥接缓存：对上游跑一次 initialize + tools/list（KindControl，
// 按 p 重试），两者都成功才原子写入 <dataRoot>/bridge/<name>/cache.json。
// 任一步失败返回错误且不写缓存（调用方按 fail-open 只告警）。
func WarmCache(ctx context.Context, dataRoot, name string, spec UpstreamSpec, p Policy) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("服务器名不能为空")
	}
	if strings.TrimSpace(spec.URL) == "" {
		return fmt.Errorf("%s 缺少 url", EnvUpstream)
	}
	cache, err := OpenCache(filepath.Join(dataRoot, "bridge", name))
	if err != nil {
		return err
	}
	u := &Upstream{URL: spec.URL, Headers: spec.Headers}
	initBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":` + refreshInitParamsJSON + `}`)
	finalInit, _, err := u.RoundTrip(ctx, p, KindControl, json.RawMessage("1"), initBody, nil, nil)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	initResult, rpcErr, err := splitResponse(finalInit)
	if err != nil {
		return fmt.Errorf("initialize 应答: %w", err)
	}
	if rpcErr != nil {
		return errors.New("initialize 被上游拒绝")
	}
	toolsBody := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	finalTools, _, err := u.RoundTrip(ctx, p, KindControl, json.RawMessage("2"), toolsBody, nil, nil)
	if err != nil {
		return fmt.Errorf("tools/list: %w", err)
	}
	toolsResult, rpcErr, err := splitResponse(finalTools)
	if err != nil {
		return fmt.Errorf("tools/list 应答: %w", err)
	}
	if rpcErr != nil {
		return errors.New("tools/list 被上游拒绝")
	}
	return cache.Put(initResult, toolsResult, time.Now())
}

// ParseBridgeArgs 从桥接条目的 args 解析 --data 与 --name（支持 "--key v"
// 与 "--key=v" 两种写法；单/双横线均可）。ok 表示两值都非空。
// doctor 等消费方据此定位条目实际使用的数据目录，避免用 CLI 的 --data 猜。
func ParseBridgeArgs(args []any) (dataDir, name string, ok bool) {
	strs := make([]string, 0, len(args))
	for _, a := range args {
		if s, has := a.(string); has {
			strs = append(strs, s)
		}
	}
	takeValue := func(i int) (string, int, bool) {
		s := strs[i]
		key, val, hasVal := strings.Cut(s, "=")
		switch key {
		case "--data", "-data":
			if hasVal {
				return val, i, true
			}
			if i+1 < len(strs) {
				return strs[i+1], i + 1, true
			}
		case "--name", "-name":
			if hasVal {
				return val, i, true
			}
			if i+1 < len(strs) {
				return strs[i+1], i + 1, true
			}
		}
		return "", i, false
	}
	for i := 0; i < len(strs); i++ {
		key, _, _ := strings.Cut(strs[i], "=")
		switch key {
		case "--data", "-data":
			if v, next, has := takeValue(i); has {
				dataDir, i = v, next
			}
		case "--name", "-name":
			if v, next, has := takeValue(i); has {
				name, i = v, next
			}
		}
	}
	return dataDir, name, strings.TrimSpace(dataDir) != "" && strings.TrimSpace(name) != ""
}

// SpecFromEnv 从环境变量读取上游规格；空值=未 adopt，fail-closed。
// getenv 可注入（测试），生产传 os.Getenv。
func SpecFromEnv(getenv func(string) string) (UpstreamSpec, error) {
	raw := strings.TrimSpace(getenv(EnvUpstream))
	if raw == "" {
		return UpstreamSpec{}, fmt.Errorf("未配置上游（先运行 zb bridge adopt <name>）")
	}
	var spec UpstreamSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return UpstreamSpec{}, fmt.Errorf("环境变量 %s 不是合法 JSON: %w", EnvUpstream, err)
	}
	if strings.TrimSpace(spec.URL) == "" {
		return UpstreamSpec{}, fmt.Errorf("环境变量 %s 缺少 url", EnvUpstream)
	}
	return spec, nil
}

// RunFromEnv 是 `zb bridge`（无子命令）的命令入口：按 --data/--name 的解析
// 结果启动 stdio 桥接。环境里没有上游信息 → stderr 一行明确错误、非零退出；
// stdout 只由 Run 写 JSON-RPC 帧（本函数不向 out 写任何东西）。
// 返回进程退出码：0=正常 EOF 退出，1=运行期错误，2=启动配置错误。
func RunFromEnv(ctx context.Context, in io.Reader, out, errw io.Writer, dataDir, name string) int {
	if strings.TrimSpace(name) == "" {
		fmt.Fprintln(errw, "zb bridge: --name 必填（如 exa）")
		return 2
	}
	if !filepath.IsAbs(dataDir) {
		fmt.Fprintf(errw, "zb bridge: --data 必须是绝对路径（得到 %s）\n", dataDir)
		return 2
	}
	spec, err := SpecFromEnv(os.Getenv)
	if err != nil {
		fmt.Fprintf(errw, "zb bridge: %s\n", singleLine(err.Error()))
		return 2
	}
	secrets := SecretsFrom(spec.URL, spec.Headers)
	dataRoot := filepath.Dir(dataDir)
	logger := NewLogger(errw, filepath.Join(dataRoot, "bridge", "retry.jsonl"), name, secrets)
	cache, cerr := OpenCache(filepath.Join(dataRoot, "bridge", name))
	if cerr != nil {
		// 缓存不可用不阻断桥接（fail-open）：本次全程走上游。
		logger.Error("缓存目录不可用，本次不使用缓存: " + cerr.Error())
		cache = nil
	}
	cfg := Config{
		Name:     name,
		Upstream: Upstream{URL: spec.URL, Headers: spec.Headers},
		Cache:    cache,
		Policy:   DefaultPolicy(),
		Log:      logger,
	}
	if rerr := Run(ctx, in, out, errw, cfg); rerr != nil {
		logger.Error("桥接退出: " + rerr.Error())
		return 1
	}
	return 0
}

// headerStrings 把 JSON 反序列化后的 headers 对象转成 map[string]string。
// 非字符串值拒绝（上游请求头只支持字符串；错误只带键名不带值）。
func headerStrings(v any) (map[string]string, error) {
	if v == nil {
		return nil, nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("条目的 headers 不是 JSON 对象")
	}
	out := make(map[string]string, len(obj))
	for k, raw := range obj {
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("条目的 headers[%q] 不是字符串", k)
		}
		out[k] = s
	}
	return out, nil
}

// deepCopyEntry 用 JSON 往返深拷贝条目（嵌套 map/slice 全部分离），
// 避免 EnvOriginal 与后续原地修改共享引用。
func deepCopyEntry(entry map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("序列化原始条目: %w", err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("反序列化原始条目: %w", err)
	}
	if out == nil {
		return nil, errors.New("原始条目不是 JSON 对象")
	}
	return out, nil
}
