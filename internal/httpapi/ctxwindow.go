package httpapi

// 模型上下文上限（2026-11-26 批次 B′）：ZCode 用户级 provider_config.json 的
// config.modelConfigRules.providerModelRules[*].config.properties.contextWindow
// 读写面。GET 列出现有规则+换算自动压缩点；POST 原位更新或按模型名追加。
// 领域致命项：
//   - 文件不存在禁新建（半截 provider_config.json 会让用户自定义 provider
//     从 ZCode 消失）——GET 回 exists:false 空态，POST 一律拒写。
//   - JSON 解析失败/结构形态不符一律拒写，不半写（内存改坏也不落盘）。
//   - 该文件其余部分含真实 apiKey——响应与日志只走白名单字段（手工构造
//     结构体逐字段赋值），整文件 map 永不序列化回响应。
// 压缩点公式与 scripts/zcode-compact-patch.py 同源：
//   W − min(maxOutputTokens??32000, max(21000, ⌊0.08·W⌋)) − 13000
// （W≥400K 时输出预留恒 32000，即 W−45000）。ZCode 端 1s 轮询该文件，
// 写后 ≤10s 自动生效，无需重启。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// contextWindow 合法写入范围（约 48K~10M：下限=公式两项预留仍为正的
	// 安全边界，上限=ZCode 界面输入框量级上限）。
	ctxWindowMin = 48000
	ctxWindowMax = 10_000_000
	// 压缩点公式两常量（脚本同源；maxOutputTokens 未配置时的缺省预留）。
	ctxMaxOutDefault = 32000
	ctxMaxOutFloor   = 21000
	ctxCompactBuffer = 13000
	// 写前备份滚动保留上限（超出删最旧；备份含密钥，恒 0600）。
	ctxBackupKeep = 3
)

// ctxWindowConfigPath 是 ZCode 用户级 provider 配置路径（home 由
// resolveHome 注入，测试假根零真实环境；与 statusbar.go 的只读
// zcodeProviderConfigPath 同落点——那处每请求现解析 os.UserHomeDir，
// 本处走 API 实例注入以便测试隔离）。
func ctxWindowConfigPath(home string) string {
	return filepath.Join(home, ".zcode", "v2", "provider_config.json")
}

// ctxWindowRule 是 GET/POST 响应里的白名单行。逐字段手工赋值是该端点的
// 泄密防线：源文件 map 里有 apiKey/access 等密钥键，任何整 map 直接
// 序列化都可能外泄——只允许这里显式列出的五个字段出口。
type ctxWindowRule struct {
	ModelID         string `json:"model_id"`
	ProviderID      string `json:"provider_id"`
	ContextWindow   *int64 `json:"context_window"`
	MaxOutputTokens *int64 `json:"max_output_tokens"`
	CompactPoint    *int64 `json:"compact_point"`
}

// ctxWindowProvider 是新增规则时 provider 下拉候选（只出口 id/name，
// providerRules[].config.access 等密钥结构不进响应）。
type ctxWindowProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type ctxWindowGetResp struct {
	OK        bool                `json:"ok"`
	Exists    bool                `json:"exists"`
	Rules     []ctxWindowRule     `json:"rules"`
	Providers []ctxWindowProvider `json:"providers"`
}

// ctxWindowPostBody 是 POST 请求体：model_id 必填；provider_id 可选
// （双键匹配优先，追加新规则时写入该键）；context_window 必填。
type ctxWindowPostBody struct {
	ModelID       string `json:"model_id"`
	ProviderID    string `json:"provider_id"`
	ContextWindow *int64 `json:"context_window"`
}

type ctxWindowPostResp struct {
	OK     bool          `json:"ok"`
	Action string        `json:"action"` // updated=原位更新 | added=追加新规则
	Rule   ctxWindowRule `json:"rule"`
	Backup string        `json:"backup"` // 写前备份文件名（空=无）
}

// decodeProviderConfig 解析为通用 map（UseNumber 保数字字面量原样回写，
// 避免浮点往返把 450000 写成 450000.0 或精度漂移）。
func decodeProviderConfig(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	cfg := map[string]any{}
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("非法 JSON: %w", err)
	}
	return cfg, nil
}

// providerModelRulesArr 取 config.modelConfigRules.providerModelRules 数组。
// 任一层缺键或形态不符=结构异常（写路径据此拒写）。
func providerModelRulesArr(cfg map[string]any) ([]any, error) {
	c, ok := cfg["config"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("config 不是对象")
	}
	mcr, ok := c["modelConfigRules"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("config.modelConfigRules 不是对象")
	}
	arr, ok := mcr["providerModelRules"].([]any)
	if !ok {
		return nil, fmt.Errorf("config.modelConfigRules.providerModelRules 不是数组")
	}
	return arr, nil
}

// ruleProps 取 rule.config.properties（不存在返回 nil 不报错——properties
// 是可选键；存在但形态不符由调用方判 nil map 区分）。
func ruleProps(rule map[string]any) map[string]any {
	c, ok := rule["config"].(map[string]any)
	if !ok {
		return nil
	}
	props, ok := c["properties"].(map[string]any)
	if !ok {
		return nil
	}
	return props
}

// ruleIntProp 读 properties 里某正整数键（json.Number 才认；<=0/解析失败
// 视为未配置——contextWindow<=0 未配置与 statusbar.go contextWindowFor 同
// 语义，maxOutputTokens 未配置回落公式缺省 32000）。
func ruleIntProp(props map[string]any, key string) (int64, bool) {
	if props == nil {
		return 0, false
	}
	n, ok := props[key].(json.Number)
	if !ok {
		return 0, false
	}
	v, err := n.Int64()
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// ctxCompactPoint 换算 ZCode 自动压缩点：W − min(maxOut, max(21000,
// ⌊0.08·W⌋)) − 13000。⌊0.08·W⌋ 用整数算术（=⌊2W/25⌋，其真分数步长 1/25
// 远大于双精度舍入误差，与脚本/前端的浮点 floor 恒等），零浮点消歧。
func ctxCompactPoint(w, maxOut int64) int64 {
	lo := w * 8 / 100
	if lo < ctxMaxOutFloor {
		lo = ctxMaxOutFloor
	}
	if maxOut > lo {
		maxOut = lo
	}
	return w - maxOut - ctxCompactBuffer
}

// ctxRuleView 由源 rule map 构造白名单响应行（唯一出口通道；contextWindow
// 未配置时三数值字段全 null）。
func ctxRuleView(rule map[string]any) ctxWindowRule {
	v := ctxWindowRule{}
	v.ModelID, _ = rule["modelId"].(string)
	v.ProviderID, _ = rule["providerId"].(string)
	if w, ok := ruleIntProp(ruleProps(rule), "contextWindow"); ok {
		v.ContextWindow = &w
		mo, mok := ruleIntProp(ruleProps(rule), "maxOutputTokens")
		if !mok {
			mo = ctxMaxOutDefault
		}
		cp := ctxCompactPoint(w, mo)
		v.CompactPoint = &cp
	}
	if mo, ok := ruleIntProp(ruleProps(rule), "maxOutputTokens"); ok {
		v.MaxOutputTokens = &mo
	}
	return v
}

// handleCtxWindowGet 是 GET /api/statusbar/ctxwindow：列出现有模型规则与
// 换算压缩点。文件不存在→200 + exists:false + 空列表，绝不新建文件。
func (a *API) handleCtxWindowGet(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	resp := ctxWindowGetResp{OK: true, Exists: true,
		Rules: []ctxWindowRule{}, Providers: []ctxWindowProvider{}}
	raw, err := os.ReadFile(ctxWindowConfigPath(home))
	if os.IsNotExist(err) {
		resp.Exists = false
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读 provider_config.json: " + err.Error()})
		return
	}
	cfg, derr := decodeProviderConfig(raw)
	if derr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "provider_config.json " + derr.Error()})
		return
	}
	arr, aerr := providerModelRulesArr(cfg)
	if aerr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "provider_config.json 结构异常: " + aerr.Error()})
		return
	}
	for _, el := range arr {
		ru, ok := el.(map[string]any)
		if !ok {
			continue
		}
		resp.Rules = append(resp.Rules, ctxRuleView(ru))
	}
	// provider 下拉候选：只取 providerId/providerName 白名单字段。
	if c, ok := cfg["config"].(map[string]any); ok {
		if pcr, ok := c["providerConfigRules"].(map[string]any); ok {
			if prs, ok := pcr["providerRules"].([]any); ok {
				for _, el := range prs {
					p, ok := el.(map[string]any)
					if !ok {
						continue
					}
					id, _ := p["providerId"].(string)
					if id == "" {
						continue
					}
					name, _ := p["providerName"].(string)
					if name == "" {
						name = id
					}
					resp.Providers = append(resp.Providers, ctxWindowProvider{ID: id, Name: name})
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// backupProviderConfig 写前备份：0600 权限 + 时间戳文件名 + 滚动保留
// ctxBackupKeep 份（超出删最旧；文件名时间戳字典序=时序）。返回备份
// 文件名。备份失败由调用方拒写（宁可拒绝也不写无备份的密钥文件）。
func backupProviderConfig(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	// 定宽纳秒小数：同秒多次写名字必不重复且字典序恒为时序（秒级格式在同
	// 秒滚动删除后会被同名复活，破坏字典序=时序不变量）。
	ts := time.Now().Format("20060102-150405.000000000")
	dst := filepath.Join(dir, base+".bak-"+ts)
	for i := 1; i <= 100; i++ {
		if _, err := os.Lstat(dst); os.IsNotExist(err) {
			break
		}
		dst = filepath.Join(dir, fmt.Sprintf("%s.bak-%s-%d", base, ts, i))
	}
	// 0600：源文件含 apiKey，备份同权级（CreateTemp 式显式收紧，POSIX 生效；
	// Windows 由 ACL 管辖，权限位为语义声明）。
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return "", err
	}
	olds, err := filepath.Glob(filepath.Join(dir, base+".bak-*"))
	if err != nil {
		return filepath.Base(dst), nil // 滚动清理失败不阻断主写路径
	}
	sort.Strings(olds)
	for len(olds) > ctxBackupKeep {
		_ = os.Remove(olds[0])
		olds = olds[1:]
	}
	return filepath.Base(dst), nil
}

// handleCtxWindowPost 是 POST /api/statusbar/ctxwindow：原位更新已存在
// 规则的 contextWindow，或按模型名追加新规则（外层 withWriteToken 已校验
// X-ZB-Token）。匹配键与 statusbar.go contextWindowFor 同序：modelId+
// providerId 双键（EqualFold）优先，modelId 单键兜底；无匹配→追加。
func (a *API) handleCtxWindowPost(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	var body ctxWindowPostBody
	if err := decodeJSONBody(w, r, &body); err != nil {
		return
	}
	modelID := strings.TrimSpace(body.ModelID)
	providerID := strings.TrimSpace(body.ProviderID)
	if modelID == "" || len(modelID) > 200 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model_id 须为非空模型名（≤200 字符）"})
		return
	}
	if len(providerID) > 200 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provider_id 须 ≤200 字符"})
		return
	}
	if body.ContextWindow == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "context_window 必填"})
		return
	}
	wv := *body.ContextWindow
	if wv < ctxWindowMin || wv > ctxWindowMax {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("context_window 须为 %d~%d 的整数", ctxWindowMin, ctxWindowMax)})
		return
	}

	path := ctxWindowConfigPath(home)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// 致命项：文件不存在禁新建（半截 provider_config.json 会让用户
		// 自定义 provider 从 ZCode 消失）。
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "provider_config.json 不存在，拒写（不代建——半截文件会让 ZCode 自定义 provider 消失）"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读 provider_config.json: " + err.Error()})
		return
	}
	cfg, derr := decodeProviderConfig(raw)
	if derr != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "provider_config.json " + derr.Error() + "，拒写"})
		return
	}
	arr, aerr := providerModelRulesArr(cfg)
	if aerr != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "provider_config.json 结构异常（" + aerr.Error() + "），拒写"})
		return
	}

	idx, fallback := -1, -1
	for i, el := range arr {
		ru, ok := el.(map[string]any)
		if !ok {
			continue
		}
		mid, _ := ru["modelId"].(string)
		if !strings.EqualFold(mid, modelID) {
			continue
		}
		pid, _ := ru["providerId"].(string)
		if providerID != "" && strings.EqualFold(pid, providerID) {
			idx = i // 双键命中=最准，立即定局
			break
		}
		if fallback < 0 {
			fallback = i
		}
	}
	if idx < 0 {
		idx = fallback
	}

	num := json.Number(strconv.FormatInt(wv, 10))
	var target map[string]any
	action := "updated"
	if idx >= 0 {
		ru, ok := arr[idx].(map[string]any)
		if !ok {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "目标规则形态异常（非对象），拒写"})
			return
		}
		cm, ok := ru["config"].(map[string]any)
		if !ok {
			if _, exists := ru["config"]; exists {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "目标规则 config 不是对象，拒写"})
				return
			}
			cm = map[string]any{}
			ru["config"] = cm
		}
		props, ok := cm["properties"].(map[string]any)
		if !ok {
			if _, exists := cm["properties"]; exists {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "目标规则 config.properties 不是对象，拒写"})
				return
			}
			props = map[string]any{}
			cm["properties"] = props
		}
		props["contextWindow"] = num
		target = ru
	} else {
		// 追加新规则：enabled 显式置 true（无既有使能态可继承；缺省形态
		// 与真机文件 glm 系规则的 config{enabled,properties} 同构）。
		action = "added"
		target = map[string]any{
			"modelId": modelID,
			"config": map[string]any{
				"enabled":    true,
				"properties": map[string]any{"contextWindow": num},
			},
		}
		if providerID != "" {
			target["providerId"] = providerID
		}
		mcr := cfg["config"].(map[string]any)["modelConfigRules"].(map[string]any)
		mcr["providerModelRules"] = append(arr, target)
	}

	// 写前备份（文件含密钥）：备份失败拒写不半写。
	bakName, berr := backupProviderConfig(path)
	if berr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写前备份失败，拒写: " + berr.Error()})
		return
	}
	// 原子写（同目录临时文件+rename；saveConfigJSONAtomic 的 CreateTemp
	// 出厂 0600，含密钥文件保持最小权限）。
	if err := saveConfigJSONAtomic(path, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写 provider_config.json: " + err.Error()})
		return
	}
	// 日志只落白名单字段，不回显请求体。
	log.Printf("httpapi: ctxwindow %s model=%q provider=%q w=%d backup=%s",
		action, modelID, providerID, wv, bakName)
	writeJSON(w, http.StatusOK, ctxWindowPostResp{
		OK: true, Action: action, Backup: bakName, Rule: ctxRuleView(target)})
}
