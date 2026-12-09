// searchkey.go 实现搜索 Key 配置端点（task/2026-10-17-zb-搜索key配置与子代理回退）：
// GET/POST /api/ops/searchkeys 管理 Exa/Tavily 凭据，并按 Exa 注册态定点
// 增删 scout/architect frontmatter tools 行的 exa 引用（无 key 机器自动
// 回退——tools 引用未注册的 MCP 工具会派发即拒「Required MCP tool is
// not available」，zcode#386 同型）。
//
// key 铁律（同 quota.go）：key 值禁落日志/禁回显，GET 只回指纹（前 4+…+
// 后 4）。config.json 读改写保其余键（复用 cliops install 模式：map 逐键
// 保留+临时文件原子替换）。
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"zb/internal/mcpbridge"
)

// zcodeConfigPath 返回 <home>/.zcode/cli/config.json（与 cliops.ConfigPath
// 同一路径约定；本包禁 import cliops——cliops/doctor.go 反向 import 本包，
// 成环）。
func zcodeConfigPath(home string) string {
	return filepath.Join(home, ".zcode", "cli", "config.json")
}

const (
	// exaServerURL 是 Exa MCP 注册端点。url 的 ?tools= 参数必须一字不差
	// 全写——缺省形态只回 highlights 摘录（Exa 评测轮实证的 highlights-only
	// 坑，task/2026-10-09），错一个字符功能退化。&dynamicHighlights=true
	// 为官方 beta 动态摘录（摘录预算跨结果共享、更贴查询意图；2026-11-09
	// 实测同查询 10 结果 27152→15306 字符约 -44%）：组合形态 tools/list
	// 三工具齐全，advanced 全文通道不受影响（dynamic 只作用于 highlights）。
	exaServerURL = "https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa&dynamicHighlights=true"
	// exaTimeoutMs 是新注册条目的 server 级超时（与本机既有 exa 注册形态一致）。
	exaTimeoutMs = float64(60000)
	// exaToolSearch/exaToolFetch 是子代理 tools 行引用的两个 Exa 工具名
	// （子代理派发硬依赖只有这两项；web_search_advanced_exa 不进 tools 行）。
	exaToolSearch = "mcp__exa__web_search_exa"
	exaToolFetch  = "mcp__exa__web_fetch_exa"
	// exaToolPrefix 是 exa 工具引用的公共前缀（CheckAgentToolsDrift 的
	// 全文子串判据——两个工具名及未来同前缀扩展一并覆盖）。
	exaToolPrefix = "mcp__exa__"
	// webSearchItem 是 tools 行的插入锚点（exa 两项插在 WebSearch 之后，
	// 保持「内置先兜底、Exa 深研」的路由顺序可读性）。
	webSearchItem = "WebSearch"
)

// keyState 是单项凭据的回显形状；未配置 fingerprint=nil（JSON null，
// 契约原文形态）。
type keyState struct {
	Configured  bool    `json:"configured"`
	Fingerprint *string `json:"fingerprint"`
}

// fingerprint 返回 key 前 4+…+后 4 的展示指纹；<12 字符短键返回 nil
// （短键的 4+4 指纹近全量暴露整键，只回 configured 不回指纹——review
// P2-3）。空串同 nil（调用方已挡，防御）。
func fingerprint(key string) *string {
	if len(key) < 12 {
		return nil
	}
	fp := key[:4] + "…" + key[len(key)-4:]
	return &fp
}

// exaKeyFromConfig 从 config map 提取 mcp.servers.exa 的 x-api-key：
// http 形态读 headers["x-api-key"]；桥接形态读 env.ZB_BRIDGE_UPSTREAM.headers
// （桥接后 headers 已移入桥接条目的 env）。逐层类型断言，任一缺失 → ok=false。
func exaKeyFromConfig(cfg map[string]any) (string, bool) {
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		return "", false
	}
	servers, ok := mcp["servers"].(map[string]any)
	if !ok {
		return "", false
	}
	entry, ok := servers["exa"].(map[string]any)
	if !ok {
		return "", false
	}
	if mcpbridge.IsBridged(entry) {
		spec, _, err := mcpbridge.ParseBridged(entry)
		if err != nil {
			return "", false
		}
		key, ok := spec.Headers["x-api-key"]
		return key, ok
	}
	headers, ok := entry["headers"].(map[string]any)
	if !ok {
		return "", false
	}
	key, ok := headers["x-api-key"].(string)
	return key, ok
}

// exaState 读 <home>/.zcode/cli/config.json 判 Exa 配置态（只出指纹）。
func exaState(path string) keyState {
	cfg, existed, err := loadConfigJSON(path)
	if err != nil || !existed {
		return keyState{}
	}
	if key, ok := exaKeyFromConfig(cfg); ok && key != "" {
		return keyState{Configured: true, Fingerprint: fingerprint(key)}
	}
	return keyState{}
}

// tavilyConfigPath 返回 <home>/.tavily/config.json（tvly CLI 的凭据文件）。
func tavilyConfigPath(home string) string {
	return filepath.Join(home, ".tavily", "config.json")
}

// tavilyState 读 ~/.tavily/config.json 判 Tavily 配置态（只出指纹）。
func tavilyState(home string) keyState {
	body, err := os.ReadFile(tavilyConfigPath(home))
	if err != nil {
		return keyState{}
	}
	var v struct {
		APIKey string `json:"api_key"`
	}
	if json.Unmarshal(body, &v) != nil || v.APIKey == "" {
		return keyState{}
	}
	return keyState{Configured: true, Fingerprint: fingerprint(v.APIKey)}
}

// setExaKey 读改写 config.json 的 Exa 注册（保其余键）。key 空=删
// mcp.servers.exa 条目；非空=条目存在更新 headers["x-api-key"] 并把旧
// exa.ai 形态 url 规范化到标准 URL（自托管等用户自定义 url 原样保留），
// 不存在注册完整条目。返回是否发生实际变更（未变更不写盘保 mtime——
// 幂等纪律同 cliops.Uninstall）。
func setExaKey(path, key string) (bool, error) {
	cfg, _, err := loadConfigJSON(path)
	if err != nil {
		return false, err
	}
	mcp, _ := cfg["mcp"].(map[string]any)
	var servers map[string]any
	if mcp != nil {
		servers, _ = mcp["servers"].(map[string]any)
	}
	changed := false
	if key == "" {
		if servers != nil {
			if _, has := servers["exa"]; has {
				delete(servers, "exa")
				changed = true
			}
		}
	} else {
		if mcp == nil {
			mcp = map[string]any{}
			cfg["mcp"] = mcp
		}
		if servers == nil {
			servers = map[string]any{}
			mcp["servers"] = servers
		}
		if old, ok := servers["exa"].(map[string]any); ok {
			if mcpbridge.IsBridged(old) {
				// 桥接形态：URL/Key 在 env.ZB_BRIDGE_UPSTREAM 里，原位改写并
				// 同步 ZB_BRIDGE_ORIGINAL（detach 还原后仍是新 Key）。
				bChanged, berr := setBridgedExaKey(old, key)
				if berr != nil {
					return false, berr
				}
				if bChanged {
					changed = true
				}
			} else {
				// 存量 URL 规范化（fail-open 判据）：旧 exa.ai 形态重存 key 时
				// 升级到标准 URL（含 dynamicHighlights beta）；自托管/变体注册
				//（不含 exa.ai）与空 URL 一律不动，已规范 URL 幂等不置 changed。
				if raw, _ := old["url"].(string); raw != "" && raw != exaServerURL && strings.Contains(raw, "exa.ai") {
					old["url"] = exaServerURL
					changed = true
				}
				headers, _ := old["headers"].(map[string]any)
				if headers == nil {
					headers = map[string]any{}
					old["headers"] = headers
				}
				if prev, _ := headers["x-api-key"].(string); prev != key {
					headers["x-api-key"] = key
					changed = true
				}
			}
		} else {
			// 数字一律 float64：与 json.Unmarshal 读回动态类型一致，
			// 保「写→读→比」幂等（同 cliops hooks.timeoutMs 先例）。
			servers["exa"] = map[string]any{
				"type":      "http",
				"url":       exaServerURL,
				"headers":   map[string]any{"x-api-key": key},
				"timeoutMs": exaTimeoutMs,
			}
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if err := saveConfigJSONAtomic(path, cfg); err != nil {
		return false, err
	}
	return true, nil
}

// exaEntryURL 取 exa 条目的上游 URL：http 形态读 url；桥接形态读
// env.ZB_BRIDGE_UPSTREAM.url（顶层 url 已移入 env）。解析失败返回空串，
// 调用方按「URL 为空」跳过形态检查（与变体注册的 fail-open 语义一致）。
func exaEntryURL(entry map[string]any) string {
	if entry == nil {
		return ""
	}
	if mcpbridge.IsBridged(entry) {
		spec, _, err := mcpbridge.ParseBridged(entry)
		if err != nil {
			return ""
		}
		return spec.URL
	}
	raw, _ := entry["url"].(string)
	return raw
}

// setBridgedExaKey 更新桥接形态条目的上游 URL/Key：两者同时写进
// ZB_BRIDGE_UPSTREAM；Key（以及被规范化的 URL）同步写进 ZB_BRIDGE_ORIGINAL，
// 保证 detach 还原后仍是新值。返回是否发生变更（未变更不写盘）。
// 错误信息只含结构描述，不含 Key/URL 值。
func setBridgedExaKey(entry map[string]any, key string) (bool, error) {
	spec, original, err := mcpbridge.ParseBridged(entry)
	if err != nil {
		return false, fmt.Errorf("读取桥接 exa 条目: %w", err)
	}
	changed := false
	if raw := spec.URL; raw != "" && raw != exaServerURL && strings.Contains(raw, "exa.ai") {
		spec.URL = exaServerURL
		changed = true
	}
	if spec.Headers == nil {
		spec.Headers = map[string]string{}
	}
	if prev := spec.Headers["x-api-key"]; prev != key {
		spec.Headers["x-api-key"] = key
		changed = true
	}
	// ORIGINAL 同步：url 与 headers.x-api-key 任一与 UPSTREAM 不一致都算变更
	// 并写盘（修复历史版本留下的陈旧 ORIGINAL；否则 detach 会还原出旧 Key）。
	if origURL, _ := original["url"].(string); origURL != spec.URL {
		original["url"] = spec.URL
		changed = true
	}
	origHeaders, _ := original["headers"].(map[string]any)
	if origHeaders == nil {
		origHeaders = map[string]any{}
		original["headers"] = origHeaders
	}
	if prev, _ := origHeaders["x-api-key"].(string); prev != key {
		origHeaders["x-api-key"] = key
		changed = true
	}
	if !changed {
		return false, nil
	}
	if err := mcpbridge.RewriteBridged(entry, spec, original); err != nil {
		return false, err
	}
	return true, nil
}

// setTavilyKey 写 ~/.tavily/config.json 的 api_key（读改写保其余键——
// tvly CLI 可能存其他配置项；review P2-1）。key 空=删文件（不存在亦幂等
// 成功）；目录 0700、文件 0600（凭据最小权限，saveConfigJSONAtomic 的
// CreateTemp 天然 0600，目录先行 MkdirAll 后其内部调用成空操作）。
func setTavilyKey(home, key string) error {
	path := tavilyConfigPath(home)
	if key == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除 %s: %w", path, err)
		}
		return nil
	}
	cfg := map[string]any{}
	if existing, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(existing, &cfg); err != nil {
			// 损坏 JSON 不静默覆盖（覆盖=毁掉用户仅存配置），显式报错。
			return fmt.Errorf("%s 非法 JSON: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("读 %s: %w", path, err)
	}
	if prev, _ := cfg["api_key"].(string); prev == key {
		return nil // 同 key 幂等：不写盘（mtime 不变），与 setExaKey 语义对齐
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建 %s: %w", dir, err)
	}
	cfg["api_key"] = key
	if err := saveConfigJSONAtomic(path, cfg); err != nil {
		return err
	}
	return nil
}

// syncAgentTools 定点增删 <home>/.zcode/agents/{scout,architect}.md
// frontmatter tools 行的 exa 两工具引用（供 install 与 API 共用）：
// exaEnabled=true 在 WebSearch 后插入、false 剔除（含逗号/空格清理）。
// 幂等：已是目标态不动文件（mtime 不变）；文件缺失/无 frontmatter/无
// tools 行跳过记日志返回 nil（fail-open——agents 是用户资产，缺形态不
// 阻塞主流程）。仅意外 IO 失败返回 error。
func syncAgentTools(home string, exaEnabled bool) error {
	dir := filepath.Join(home, ".zcode", "agents")
	var errs []error
	for _, name := range []string{"scout.md", "architect.md"} {
		if err := syncAgentFileTools(filepath.Join(dir, name), exaEnabled); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// syncAgentFileTools 同步单个代理文件的 tools 行；目标态/跳过态返回 nil
// （不写盘）。
func syncAgentFileTools(path string, exaEnabled bool) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			log.Printf("httpapi: 子代理 tools 同步跳过（文件缺失）: %s", path)
			return nil
		}
		return fmt.Errorf("读 %s: %w", path, err)
	}
	lines := strings.Split(string(raw), "\n")
	start, end, ok := frontmatterSpan(lines)
	if !ok {
		log.Printf("httpapi: 子代理 tools 同步跳过（无 frontmatter）: %s", path)
		return nil
	}
	for i := start; i < end; i++ {
		cr := strings.HasSuffix(lines[i], "\r") // CRLF 文件保原换行形态
		key, value, isTools := splitToolsLine(strings.TrimRight(lines[i], "\r"))
		if !isTools {
			continue
		}
		// 形态守卫（review P1-1）：只安全处理「`tools:` 后紧跟 `[` 且以
		// `]` 结尾」的内联方括号形态。裸 `tools:` 块列表、行内注释
		//（`tools: [Read] # 备注`）等形态按行重写会损坏 YAML 结构——
		// 跳过该文件记日志（fail-open 不动，用户资产优先）。
		if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
			log.Printf("httpapi: 子代理 tools 同步跳过（非内联方括号形态，拒损坏性重写）: %s", path)
			return nil
		}
		newValue, changed := syncToolsValue(value, exaEnabled)
		if !changed {
			return nil // 幂等：目标态不动文件（mtime 不变）
		}
		lines[i] = key + ": " + newValue
		if cr {
			lines[i] += "\r"
		}
		if err := writeFileAtomic(path, []byte(strings.Join(lines, "\n"))); err != nil {
			return fmt.Errorf("写 %s: %w", path, err)
		}
		return nil
	}
	log.Printf("httpapi: 子代理 tools 同步跳过（frontmatter 无 tools 行）: %s", path)
	return nil
}

// frontmatterSpan 返回 YAML frontmatter 的行区间 [start,end)（不含首尾
// --- 行）；文件不以 --- 开头或未闭合返回 ok=false。TrimSpace 容 CRLF。
func frontmatterSpan(lines []string) (start, end int, ok bool) {
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return 0, 0, false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return 1, i, true
		}
	}
	return 0, 0, false
}

// splitToolsLine 识别 frontmatter 的 tools 行（键名精确 tools），返回键名
// 与值段（`[a, b]` 括号形态或 `a, b` 逗号串）；非 tools 行 ok=false。
func splitToolsLine(line string) (key, value string, ok bool) {
	idx := strings.Index(line, ":")
	if idx <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:idx])
	if key != "tools" {
		return "", "", false
	}
	return key, strings.TrimSpace(line[idx+1:]), true
}

// syncToolsValue 对 tools 值段增删两项 exa 引用，返回 (新值, 是否有变更)。
// 已是目标态返回原值+false（调用方据此跳过写盘，幂等）。rebuild 统一
// ", " 分隔；[] 空表/缺项部分态（只有 search 无 fetch）均收敛到目标态。
func syncToolsValue(value string, exaEnabled bool) (string, bool) {
	bracketed := strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]")
	inner := value
	if bracketed {
		inner = strings.TrimSpace(value[1 : len(value)-1])
	}
	var items []string
	for _, it := range strings.Split(inner, ",") {
		if t := strings.TrimSpace(it); t != "" {
			items = append(items, t)
		}
	}
	isExa := func(s string) bool { return s == exaToolSearch || s == exaToolFetch }
	if exaEnabled {
		present := 0
		for _, it := range items {
			if isExa(it) {
				present++
			}
		}
		if present == 2 {
			return value, false
		}
		out := make([]string, 0, len(items)+2)
		anchored := false
		for _, it := range items {
			if isExa(it) {
				continue // 部分态：存量剔掉随锚点重插，防重复/错位
			}
			out = append(out, it)
			if it == webSearchItem {
				out = append(out, exaToolSearch, exaToolFetch)
				anchored = true
			}
		}
		if !anchored { // 无 WebSearch 项：尾插（保能力优先于位置美学）
			out = append(out, exaToolSearch, exaToolFetch)
		}
		return renderToolsValue(out, bracketed), true
	}
	removed := false
	out := make([]string, 0, len(items))
	for _, it := range items {
		if isExa(it) {
			removed = true
			continue
		}
		out = append(out, it)
	}
	if !removed {
		return value, false
	}
	return renderToolsValue(out, bracketed), true
}

// renderToolsValue 重组 tools 值段（括号形态保括号）。
func renderToolsValue(items []string, bracketed bool) string {
	v := strings.Join(items, ", ")
	if bracketed {
		return "[" + v + "]"
	}
	return v
}

// exaEntryExists 判 config map 是否存在 mcp.servers.exa 条目（只查条目
// 存在性，不深查 headers["x-api-key"]——用户可能以 Authorization 头等
// 变体注册，深查会把合法注册误判为未启用，review P1-2）。
func exaEntryExists(cfg map[string]any) bool {
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		return false
	}
	servers, ok := mcp["servers"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = servers["exa"]
	return ok
}

// SyncAgentToolsForInstall 供 cmdInstall 尾部调用（main 包唯一入口）：
// 读 config.json 现状判 Exa 启用态（mcp.servers.exa 条目存在即启用，
// exaEntryExists），按该状态同步 scout/architect tools 行。返回生效的
// 启用态供 CLI 打印；config 读失败属不确定态——按 enabled=false 照常
// 剔除会把变体注册的 exa 引用误删，改直接返回 (false, err) 由调用方
// WARN 跳过同步（review P1-2，不确定态不动文件）。
func SyncAgentToolsForInstall(home string) (bool, error) {
	cfg, existed, err := loadConfigJSON(zcodeConfigPath(home))
	if err != nil {
		return false, err
	}
	enabled := existed && exaEntryExists(cfg)
	return enabled, syncAgentTools(home, enabled)
}

// frontmatterHasExaTool 判断 agent 文件首个 frontmatter（--- 区间）内是否
// 含 exa 工具引用。判定面=frontmatter 的 tools 声明——zcode#386 的拒发
// 根因是 tools 引用未注册 MCP；正文说明文字提到工具名（如搜索路由文案）
// 不构成引用，扫全文会把正常文案误判为漂移（2026-12-01 目标机 doctor
// FAIL 实证）。按行处理以兼容 CRLF/BOM。
func frontmatterHasExaTool(text string) bool {
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(strings.TrimPrefix(lines[0], "\ufeff")) != "---" {
		return false
	}
	for _, ln := range lines[1:] {
		if strings.TrimSpace(ln) == "---" {
			return false
		}
		if strings.Contains(ln, exaToolPrefix) {
			return true
		}
	}
	return false
}

// CheckAgentToolsDrift 检测 agent 定义 exa 引用与 config exa 条目的漂移
// （doctor 检查面判据，与 SyncAgentToolsForInstall 同源）：读 config 判启用
// 态（exaEntryExists 复用），读 scout.md/architect.md 判是否含 exa 引用
// （frontmatter 区间子串判据 exaToolPrefix，正文不算引用；文件缺失视为无
// 引用——与 sync 的 fail-open 跳过语义一致），两态不一致=drift 且 detail
// 指明失衡方向，一致时 detail 描述当前一致态。config 读失败=不确定态返回
// err（调用方跳过检查，语义同 SyncAgentToolsForInstall 不确定态不动文件）。
func CheckAgentToolsDrift(home string) (drift bool, detail string, err error) {
	cfg, existed, err := loadConfigJSON(zcodeConfigPath(home))
	if err != nil {
		return false, "", err
	}
	enabled := existed && exaEntryExists(cfg)
	dir := filepath.Join(home, ".zcode", "agents")
	referenced := false
	for _, name := range []string{"scout.md", "architect.md"} {
		raw, rerr := os.ReadFile(filepath.Join(dir, name))
		if rerr != nil {
			if os.IsNotExist(rerr) {
				continue
			}
			return false, "", fmt.Errorf("读 %s: %w", filepath.Join(dir, name), rerr)
		}
		if frontmatterHasExaTool(string(raw)) {
			referenced = true
		}
	}
	switch {
	case enabled && !referenced:
		return true, "config 有 exa 条目但 scout/architect 无 exa 引用", nil
	case !enabled && referenced:
		return true, "scout/architect 含 exa 引用但 config 无 exa 条目", nil
	case enabled:
		return false, "scout/architect 含 exa 引用且 config 有 exa 条目", nil
	default:
		return false, "scout/architect 无 exa 引用且 config 无 exa 条目", nil
	}
}

// CheckExaEntryURL 检查 config 中 exa 条目的 URL 形态（纯本地检查，零联网）：
// 仅当 URL 指向 exa.ai 托管端点却缺 ?tools= 参数时判不健康——该参数决定
// 托管 MCP 暴露的工具集，缺失=只回默认集（web_search_exa 且仅摘要不回全文）。
// 条目不存在/URL 为空或非字符串（自托管等变体注册）一律 ok=true 不误报
// （review P1-2 语义：只查确定性形态，不深猜变体）。exa.ai 形态缺
// dynamicHighlights=true（beta 动态摘录）同样 ok=true 仅回提示 detail
// （缺失非功能损失，禁阻断）。
func CheckExaEntryURL(home string) (ok bool, detail string, err error) {
	cfg, _, err := loadConfigJSON(zcodeConfigPath(home))
	if err != nil {
		return false, "", err
	}
	mcp, _ := cfg["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	entry, exists := servers["exa"]
	if !exists {
		return true, "", nil
	}
	entryMap, _ := entry.(map[string]any)
	rawURL := exaEntryURL(entryMap)
	if rawURL == "" {
		return true, "", nil
	}
	if strings.Contains(rawURL, "exa.ai") && !strings.Contains(rawURL, "?tools=") {
		return false, "exa 条目 URL 缺 ?tools= 全工具集参数，抓取只回摘要不回全文；" +
			"到 /review 页右上齿轮浮窗重存 Exa key 即写入正确 URL（重启 ZCode 生效）", nil
	}
	// beta 动态摘录提示非阻断（ok=true）：缺失不损功能（最坏退回固定预算
	// 摘录），FAIL 语义保留给缺 ?tools= 的功能退化级；doctor PASS 行展示
	// detail 引导重存升级。
	if strings.Contains(rawURL, "exa.ai") && !strings.Contains(rawURL, "dynamicHighlights=true") {
		return true, "exa URL 未启用动态摘录（beta，跨结果共享预算，实测省约 44% 上下文）；" +
			"到 /review 齿轮浮窗重存 Exa key 自动升级", nil
	}
	return true, "", nil
}

// loadConfigJSON 读 config.json 到开放键集合 map；文件不存在返回
// (空 map, false, nil)。与 cliops.loadConfig 同型（跨包不导出，本包自持）。
func loadConfigJSON(path string) (map[string]any, bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读 %s: %w", path, err)
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, false, fmt.Errorf("%s 非法 JSON: %w", path, err)
	}
	return cfg, true, nil
}

// saveConfigJSONAtomic 原子写：同目录临时文件写全量 → fsync → rename 覆盖
// （与 cliops.saveConfigAtomic 同型；2 空格缩进+SetEscapeHTML(false)）。
func saveConfigJSONAtomic(path string, cfg map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建配置目录: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 成功后空操作；失败路径兜底清理
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		f.Close()
		return fmt.Errorf("序列化配置: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("fsync 临时文件: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("原子替换 %s: %w", path, err)
	}
	return nil
}

// writeFileAtomic 同目录临时文件+rename 替换（agents 文件用；保原文件
// 权限位——CreateTemp 是 0600，rename 会丢原 0644）。
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if info, serr := os.Stat(path); serr == nil {
		_ = f.Chmod(info.Mode().Perm())
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("写临时文件: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("原子替换 %s: %w", path, err)
	}
	return nil
}

// handleSearchKeysGet 是 GET /api/ops/searchkeys：两项凭据回显（契约
// {"exa":{...},"tavily":{...}}）——只回指纹，key 值永不出口。
func (a *API) handleSearchKeysGet(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]keyState{
		"exa":    exaState(zcodeConfigPath(home)),
		"tavily": tavilyState(home),
	})
}

// searchKeysPostBody 是 POST 请求体：指针三态——nil=该项不动；空串=清除
// 该项；非空=设置。
type searchKeysPostBody struct {
	ExaKey    *string `json:"exa_key"`
	TavilyKey *string `json:"tavily_key"`
}

// handleSearchKeysPost 是 POST /api/ops/searchkeys：设置/清除 Exa 与
// Tavily 凭据（外层 withWriteToken 已校验 X-ZB-Token）。exa 有实际变更
// 才 restart_required=true；变更成功后随启用态同步子代理 tools 行
// （fail-open：同步失败仅记日志——key 已落盘是主结果，install/UI 保存
// 可重试同步）。
func (a *API) handleSearchKeysPost(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	var body searchKeysPostBody
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}
	// 部分失败语义（review P2-2）：单项写失败不丢另一项的已完成结果——
	// 记录错误继续执行，最终 200 + ok=false + error + 双项状态回显
	//（前端据 ok=false 展示错误、据状态刷新指纹；连回显读取失败也保
	// ok=false 的 error 字段，不伪成功）。
	restart := false
	var firstErr string
	if body.ExaKey != nil {
		key := strings.TrimSpace(*body.ExaKey)
		changed, err := setExaKey(zcodeConfigPath(home), key)
		if err != nil {
			firstErr = "写 Exa 配置: " + err.Error()
		} else if changed {
			restart = true
			if serr := syncAgentTools(home, key != ""); serr != nil {
				log.Printf("httpapi: 子代理 tools 同步失败（key 已保存，install/重存可重试）: %v", serr)
			}
		}
	}
	if body.TavilyKey != nil {
		if err := setTavilyKey(home, strings.TrimSpace(*body.TavilyKey)); err != nil && firstErr == "" {
			firstErr = "写 Tavily 配置: " + err.Error()
		}
	}
	if firstErr != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               false,
			"error":            firstErr,
			"exa":              exaState(zcodeConfigPath(home)),
			"tavily":           tavilyState(home),
			"restart_required": restart,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"exa":              exaState(zcodeConfigPath(home)),
		"tavily":           tavilyState(home),
		"restart_required": restart,
	})
}

// resolveHome 解析请求作用域用户主目录：WithHomeDir 注入（测试假根，零
// 真实环境纪律）优先；否则每请求现解析 os.UserHomeDir（路径无关不变量）。
func (a *API) resolveHome() (string, error) {
	if a.homeDir != "" {
		return a.homeDir, nil
	}
	return os.UserHomeDir()
}

// WithHomeDir 覆盖用户主目录解析（搜索 key 端点写 <home>/.zcode 与
// <home>/.tavily，测试注入假根防触真实环境；生产不传）。
func WithHomeDir(dir string) Option {
	return func(a *API) { a.homeDir = dir }
}
