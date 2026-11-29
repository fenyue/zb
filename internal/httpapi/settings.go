package httpapi

// settings.go 实现 /settings 页「子代理」分区后端（2026-11-29 M1/M2）：
//   - GET/POST /api/settings/subagent：toolConcurrency.maxConcurrency
//     （<home>/.zcode/cli/config.json）与 agentAlwaysBackgroundEnabled
//     （<home>/.zcode/v2/setting.json）读写；
//   - GET/POST /api/settings/subagent-models：<home>/.zcode/agents/*.md
//     frontmatter 的 model/thoughtLevel 成对钉扎（行式改写，零 YAML 依赖）。
//
// 领域致命项（task/2026-11-29-zb设置页统一与子代理配置.md）：
//   - 读改写保留文件其余键；写前备份 .bak-<ts> 保留最近 3 份；原子写
//     （临时文件+rename）；文件不存在禁新建（半截配置会让 ZCode 丢
//     hooks/mcp/provider 注册）→ 409。
//   - 写路径最小特权：只允许写上述三个键/三类文件；请求体未知字段 400
//     （防误写）；agents 仅 <home>/.zcode/agents 直下 *.md，名
//     ^[A-Za-z0-9_-]+$（防路径穿越）。
//   - 测试零真实环境：home 一律经 API.resolveHome()（WithHomeDir 注入假根）。
//   - 所有改动 ZCode 引擎启动时读取 → 响应恒带 restart_required:true。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// settingsMaxConcurrencyDefault 与 zcode.cjs 缺省配置
	// toolConcurrency:{maxConcurrency:10} 同源（Env/Project 层可覆盖）。
	settingsMaxConcurrencyDefault = 10
	// settingsAlwaysBackgroundDefault 与 zcode.cjs
	// agentAlwaysBackgroundEnabled:d.boolean().default(true) 同源。
	settingsAlwaysBackgroundDefault = true
	// settingsAgentNameMaxLen 是 agent 文件名上限（防止异常长名落到
	// Windows MAX_PATH 边界；ZCode 侧的 agent 名远短于此）。
	settingsAgentNameMaxLen = 64
	// settingsCandidatesMax 限制 provider_config.json 提取的候选条数
	// （结构未知的尽力提取，防止异常文件撑爆响应）。
	settingsCandidatesMax = 500
)

// settingsAgentNameRe 是 agent 名白名单：只允许直下 *.md，禁 / \ 与 ..
// （正则本身即拒绝穿越路径）。
var settingsAgentNameRe = regexp.MustCompile(fmt.Sprintf(`^[A-Za-z0-9_-]{1,%d}$`, settingsAgentNameMaxLen))

// settingsThoughtLevelEnumRe 是 bundle 内 agent thoughtLevel 枚举的提取
// 形态（仅匹配枚举声明，不匹配 provider 请求 schema 的 reasoningEffort）。
var settingsThoughtLevelEnumRe = regexp.MustCompile(`thoughtLevels?\s*:\s*d\.enum\(\s*\[([^\]]*)\]\s*\)`)

// settingsSettingJSONPath 返回 <home>/.zcode/v2/setting.json（ZCode v2 用户
// 设置：agentAlwaysBackgroundEnabled/enabledBuiltinAgentCliProviders 等）。
func settingsSettingJSONPath(home string) string {
	return filepath.Join(home, ".zcode", "v2", "setting.json")
}

// settingsAgentsDir 返回 <home>/.zcode/agents（用户级 agent 定义目录）。
func settingsAgentsDir(home string) string {
	return filepath.Join(home, ".zcode", "agents")
}

// settingsAgentPath 拼 agent 文件路径；调用方必须先经 settingsAgentNameRe
// 校验（本函数不做二次防护）。
func settingsAgentPath(home, agent string) string {
	return filepath.Join(settingsAgentsDir(home), agent+".md")
}

// backupSettingsFile 复用 ctxwindow 的备份实现（读原文 → 0600 备份 →
// 滚动保留 ctxBackupKeep 份）。函数名历史原因叫 provider，行为即本批所需。
func backupSettingsFile(path string) (string, error) {
	return backupProviderConfig(path)
}

// loadSettingsJSON 读 JSON 对象并保留数字字面量（UseNumber），文件不存在
// 返回空 map + existed=false（GET 回缺省值，绝不代建）。
func loadSettingsJSON(path string) (map[string]any, bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	m := map[string]any{}
	if err := dec.Decode(&m); err != nil {
		return nil, true, fmt.Errorf("非法 JSON: %w", err)
	}
	return m, true, nil
}

// decodeSettingsBody 解析 1MB 上限的严格 JSON 请求体：未知字段与类型不符
// 一律 400（写路径最小特权，防前端拼错键名误写）。
func decodeSettingsBody(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "请求体非法（未知字段或类型不符）: " + err.Error()})
		return err
	}
	return nil
}

// settingsItem 是 GET /api/settings/subagent 的单键回显：value 为当前生效值
// （键缺失/类型异常时回 default），configured=false 表示文件里没有该键。
type settingsItem struct {
	Value      any    `json:"value"`
	Default    any    `json:"default"`
	Path       string `json:"path"`
	Configured bool   `json:"configured"`
	Warning    string `json:"warning,omitempty"`
}

type settingsSubagentResp struct {
	MaxConcurrency   settingsItem `json:"max_concurrency"`
	AlwaysBackground settingsItem `json:"always_background"`
	RestartRequired  bool         `json:"restart_required"`
}

// settingsSubagentPostBody 用 RawMessage 区分「缺省 / null / 具体值」三态：
// 缺省=不改，null=删键恢复客户端缺省，值=写入。
type settingsSubagentPostBody struct {
	MaxConcurrency   json.RawMessage `json:"max_concurrency"`
	AlwaysBackground json.RawMessage `json:"always_background"`
}

type settingsSubagentPostResp struct {
	OK              bool              `json:"ok"`
	Backup          string            `json:"backup"` // 最后写入文件的备份名（空=未写）
	Backups         map[string]string `json:"backups"`
	RestartRequired bool              `json:"restart_required"`
}

// settingsMaxConcurrencyFrom 读 toolConcurrency.maxConcurrency：value 为数值，
// present 表示键存在，valid 表示类型合法（json.Number 整数）。
func settingsMaxConcurrencyFrom(cfg map[string]any) (value int, present, valid bool) {
	tc, ok := cfg["toolConcurrency"].(map[string]any)
	if !ok {
		return 0, false, false
	}
	raw, exists := tc["maxConcurrency"]
	if !exists {
		return 0, false, false
	}
	n, ok := raw.(json.Number)
	if !ok {
		return 0, true, false
	}
	v, err := n.Int64()
	if err != nil {
		return 0, true, false
	}
	return int(v), true, true
}

// settingsAlwaysBackgroundFrom 读顶层 agentAlwaysBackgroundEnabled。
func settingsAlwaysBackgroundFrom(cfg map[string]any) (value bool, present, valid bool) {
	raw, exists := cfg["agentAlwaysBackgroundEnabled"]
	if !exists {
		return false, false, false
	}
	b, ok := raw.(bool)
	if !ok {
		return false, true, false
	}
	return b, true, true
}

// handleSettingsSubagentGet 是 GET /api/settings/subagent：文件缺失或键缺失
// 一律 200 + 缺省值 + configured:false（只读端点不因缺文件失败）。
func (a *API) handleSettingsSubagentGet(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	cfgPath := zcodeConfigPath(home)
	setPath := settingsSettingJSONPath(home)
	resp := settingsSubagentResp{RestartRequired: true}

	resp.MaxConcurrency = settingsItem{
		Value: settingsMaxConcurrencyDefault, Default: settingsMaxConcurrencyDefault, Path: cfgPath}
	cfg, existed, cfgErr := loadSettingsJSON(cfgPath)
	switch {
	case !existed:
		resp.MaxConcurrency.Warning = "配置文件不存在（未配置，回缺省值；POST 不会代建）"
	case cfgErr != nil:
		resp.MaxConcurrency.Warning = cfgErr.Error()
	default:
		if v, present, valid := settingsMaxConcurrencyFrom(cfg); present {
			if valid {
				resp.MaxConcurrency.Value = v
				resp.MaxConcurrency.Configured = true
			} else {
				resp.MaxConcurrency.Warning = "toolConcurrency.maxConcurrency 类型异常（须为正整数），回缺省值"
			}
		}
	}

	resp.AlwaysBackground = settingsItem{
		Value: settingsAlwaysBackgroundDefault, Default: settingsAlwaysBackgroundDefault, Path: setPath}
	set, setExisted, setErr := loadSettingsJSON(setPath)
	switch {
	case !setExisted:
		resp.AlwaysBackground.Warning = "配置文件不存在（未配置，回缺省值；POST 不会代建）"
	case setErr != nil:
		resp.AlwaysBackground.Warning = setErr.Error()
	default:
		if v, present, valid := settingsAlwaysBackgroundFrom(set); present {
			if valid {
				resp.AlwaysBackground.Value = v
				resp.AlwaysBackground.Configured = true
			} else {
				resp.AlwaysBackground.Warning = "agentAlwaysBackgroundEnabled 类型异常（须为布尔），回缺省值"
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseSettingsIntField 解 max_concurrency 三态：present=false 缺省；remove
// 表示 null（删键）；否则 val 已校验 >0。非整数/非正数返回错误（400）。
func parseSettingsIntField(raw json.RawMessage) (present, remove bool, val int, err error) {
	if len(raw) == 0 {
		return false, false, 0, nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return true, true, 0, nil
	}
	var v int
	if derr := json.Unmarshal(raw, &v); derr != nil {
		return true, false, 0, fmt.Errorf("max_concurrency 须为整数: %v", derr)
	}
	if v <= 0 {
		return true, false, 0, errors.New("max_concurrency 须 >0")
	}
	return true, false, v, nil
}

// parseSettingsBoolField 解 always_background 三态（语义同 parseSettingsIntField）。
func parseSettingsBoolField(raw json.RawMessage) (present, remove bool, val bool, err error) {
	if len(raw) == 0 {
		return false, false, false, nil
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return true, true, false, nil
	}
	var v bool
	if derr := json.Unmarshal(raw, &v); derr != nil {
		return true, false, false, fmt.Errorf("always_background 须为布尔: %v", derr)
	}
	return true, false, v, nil
}

// handleSettingsSubagentPost 是 POST /api/settings/subagent：先校验全部输入
// 再读两文件、内存改完再逐个备份+原子写（任一步失败不落半截）。
func (a *API) handleSettingsSubagentPost(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	var body settingsSubagentPostBody
	if err := decodeSettingsBody(w, r, &body); err != nil {
		return
	}
	maxPresent, maxRemove, maxVal, merr := parseSettingsIntField(body.MaxConcurrency)
	if merr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": merr.Error()})
		return
	}
	bgPresent, bgRemove, bgVal, berr := parseSettingsBoolField(body.AlwaysBackground)
	if berr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": berr.Error()})
		return
	}
	if !maxPresent && !bgPresent {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "至少提供 max_concurrency 或 always_background 之一"})
		return
	}

	cfgPath := zcodeConfigPath(home)
	setPath := settingsSettingJSONPath(home)
	var cfg, set map[string]any
	if maxPresent {
		var existed bool
		var lerr error
		cfg, existed, lerr = loadSettingsJSON(cfgPath)
		if !existed {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "config.json 不存在，拒写（不代建——半截配置会让 ZCode 丢 hooks/mcp 注册）: " + cfgPath})
			return
		}
		if lerr != nil {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "config.json " + lerr.Error() + "，拒写"})
			return
		}
	}
	if bgPresent {
		var existed bool
		var lerr error
		set, existed, lerr = loadSettingsJSON(setPath)
		if !existed {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "setting.json 不存在，拒写（不代建）: " + setPath})
			return
		}
		if lerr != nil {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "setting.json " + lerr.Error() + "，拒写"})
			return
		}
	}

	// 内存态修改（全部校验通过后才开始落盘）。
	if maxPresent {
		tc, tcOK := cfg["toolConcurrency"].(map[string]any)
		if _, tcExists := cfg["toolConcurrency"]; tcExists && !tcOK {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error": "config.json 的 toolConcurrency 不是对象，拒写"})
			return
		}
		if maxRemove {
			// 删键：父对象缺失时零改动（不凭空补 toolConcurrency:{}，
			// 空对象会覆盖 ZCode 侧缺省合并语义）。
			if tcOK {
				delete(tc, "maxConcurrency")
			}
		} else {
			if !tcOK {
				tc = map[string]any{}
				cfg["toolConcurrency"] = tc
			}
			tc["maxConcurrency"] = json.Number(strconv.Itoa(maxVal))
		}
	}
	if bgPresent {
		if bgRemove {
			delete(set, "agentAlwaysBackgroundEnabled")
		} else {
			set["agentAlwaysBackgroundEnabled"] = bgVal
		}
	}

	// 备份+原子写：每个文件独立备份，备份失败拒写该文件。
	backups := map[string]string{}
	lastBackup := ""
	if maxPresent {
		bak, berr := backupSettingsFile(cfgPath)
		if berr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "config.json 写前备份失败，拒写: " + berr.Error()})
			return
		}
		if werr := saveConfigJSONAtomic(cfgPath, cfg); werr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写 config.json: " + werr.Error()})
			return
		}
		backups["config"] = bak
		lastBackup = bak
	}
	if bgPresent {
		bak, berr := backupSettingsFile(setPath)
		if berr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "setting.json 写前备份失败，拒写（config.json 可能已写入，见 backups）: " + berr.Error()})
			return
		}
		if werr := saveConfigJSONAtomic(setPath, set); werr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error": "写 setting.json（config.json 可能已写入）: " + werr.Error()})
			return
		}
		backups["setting"] = bak
		lastBackup = bak
	}
	log.Printf("httpapi: settings subagent max_set=%v max=%d max_remove=%v bg_set=%v bg=%v bg_remove=%v backups=%v",
		maxPresent, maxVal, maxRemove, bgPresent, bgVal, bgRemove, backups)
	writeJSON(w, http.StatusOK, settingsSubagentPostResp{
		OK: true, Backup: lastBackup, Backups: backups, RestartRequired: true})
}

// settingsAgentModel 是 agent 列表行（name=文件名去 .md，即 ZCode 侧 agent id）。
type settingsAgentModel struct {
	Name         string `json:"name"`
	Model        string `json:"model"`
	ThoughtLevel string `json:"thought_level"`
	// HasPair 表示 model/thoughtLevel 两键「同时存在或同时缺失」——只有一个
	// 时 ZCode 的 lie() 仍取 model，但钉扎意图不完整，前端据此标黄。
	HasPair bool `json:"has_pair"`
}

type settingsModelCandidate struct {
	ID       string `json:"id"` // provider/model 原样可写入 frontmatter model:
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type settingsModelsResp struct {
	Agents              []settingsAgentModel     `json:"agents"`
	Candidates          []settingsModelCandidate `json:"candidates"`
	ThoughtLevels       []string                 `json:"thought_levels"`
	ThoughtLevelsSource string                   `json:"thought_levels_source"`
}

type settingsModelPostBody struct {
	Agent        string `json:"agent"`
	Model        string `json:"model"`
	ThoughtLevel string `json:"thought_level"`
}

// settingsSplitKeepEnds 按行切分且保留每行行尾（\r\n / \n / 末行无尾），
// 保证改写后未触碰行逐字节不变（CRLF 文件恒 CRLF）。
func settingsSplitKeepEnds(s string) []string {
	var out []string
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

// settingsTrimEOL 去掉行尾（保留内容原样）。
func settingsTrimEOL(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}

// settingsLineEOL 返回行尾（空=末行无行尾）。
func settingsLineEOL(line string) string {
	if strings.HasSuffix(line, "\r\n") {
		return "\r\n"
	}
	if strings.HasSuffix(line, "\n") {
		return "\n"
	}
	return ""
}

// settingsIsFenceLine 判 --- 围栏行（容忍 BOM/首尾空白，与 ZCode
// splitMarkdownFrontmatter 的 trim 判据一致）。
func settingsIsFenceLine(line string) bool {
	body := strings.TrimSpace(strings.TrimPrefix(settingsTrimEOL(line), "\uFEFF"))
	return body == "---"
}

// settingsFrontmatterRange 返回首个 --- 区间的内容行区间 [start,end)：
// lines[0] 是开启围栏，lines[end] 是闭合围栏。start=1。
func settingsFrontmatterRange(lines []string) (start, end int, ok bool) {
	if len(lines) == 0 || !settingsIsFenceLine(lines[0]) {
		return 0, 0, false
	}
	for j := 1; j < len(lines); j++ {
		if settingsIsFenceLine(lines[j]) {
			return 1, j, true
		}
	}
	return 0, 0, false
}

// settingsFMLineKey 返回零缩进 frontmatter 键名（仅 model/thoughtLevel），
// 其余行（含缩进嵌套行）返回空串——保证只动目标键、其余行不解释不重排。
func settingsFMLineKey(line string) string {
	body := settingsTrimEOL(line)
	if strings.HasPrefix(body, " ") || strings.HasPrefix(body, "\t") {
		return ""
	}
	idx := strings.IndexByte(body, ':')
	if idx <= 0 {
		return ""
	}
	switch strings.TrimSpace(body[:idx]) {
	case "model":
		return "model"
	case "thoughtLevel":
		return "thoughtLevel"
	}
	return ""
}

// settingsFMLineValue 取行内值（去首尾空白、去行内注释、去成对引号）。
func settingsFMLineValue(line string) string {
	body := settingsTrimEOL(line)
	idx := strings.IndexByte(body, ':')
	if idx < 0 {
		return ""
	}
	v := strings.TrimSpace(body[idx+1:])
	// 行内注释：模型/level 值禁含空白与 #，故「空白+#」即注释起点。
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	} else if i := strings.Index(v, "\t#"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		v = v[1 : len(v)-1]
	}
	return v
}

// settingsReplaceLine 原位替换目标值行：保留原行尾与行内注释，键名统一为
// 规范拼写（零缩进键才命中，故无缩进需保留）。
func settingsReplaceLine(line, key, value string) string {
	body := settingsTrimEOL(line)
	eol := settingsLineEOL(line)
	comment := ""
	idx := strings.IndexByte(body, ':')
	if idx >= 0 {
		rest := body[idx+1:]
		if i := strings.Index(rest, " #"); i >= 0 {
			comment = rest[i:]
		} else if i := strings.Index(rest, "\t#"); i >= 0 {
			comment = rest[i:]
		}
	}
	return key + ": " + value + comment + eol
}

// errSettingsNoFrontmatter 表示文件没有首个 --- 区间（拒写，不代建结构）。
var errSettingsNoFrontmatter = errors.New("agent frontmatter 缺失或未闭合")

// settingsRewriteAgentFrontmatter 行式改写首个 frontmatter 区间：
//   - clear=true：删除 model/thoughtLevel 两键全部出现行；
//   - clear=false：两键成对写入（已有原位替换、缺哪行补哪行、重复行丢弃），
//     其余行（含注释/键序/行尾）逐字节保留。
func settingsRewriteAgentFrontmatter(raw []byte, model, thoughtLevel string, clear bool) ([]byte, error) {
	lines := settingsSplitKeepEnds(string(raw))
	start, end, ok := settingsFrontmatterRange(lines)
	if !ok {
		return nil, errSettingsNoFrontmatter
	}
	origHasModel, origHasTL := false, false
	for i := start; i < end; i++ {
		switch settingsFMLineKey(lines[i]) {
		case "model":
			origHasModel = true
		case "thoughtLevel":
			origHasTL = true
		}
	}
	// 插入行行尾：优先既有目标行，其次闭合围栏，最后 LF。
	eol := settingsLineEOL(lines[end])
	for i := start; i < end && eol == ""; i++ {
		if settingsFMLineKey(lines[i]) != "" {
			eol = settingsLineEOL(lines[i])
		}
	}
	if eol == "" {
		eol = "\n"
	}
	modelLine := "model: " + model + eol
	tlLine := "thoughtLevel: " + thoughtLevel + eol

	out := make([]string, 0, len(lines)+2)
	seenModel, seenTL := false, false
	for i, line := range lines {
		if i == end {
			// 闭合围栏：两键都不存在时在它之前补成对两行。
			if !clear && !seenModel && !seenTL {
				out = append(out, modelLine, tlLine)
				seenModel, seenTL = true, true
			}
			out = append(out, line)
			continue
		}
		if i < start || i > end {
			out = append(out, line)
			continue
		}
		switch settingsFMLineKey(line) {
		case "model":
			if clear || seenModel {
				continue // 清除态删行；重复行丢弃
			}
			seenModel = true
			out = append(out, settingsReplaceLine(line, "model", model))
			if !origHasTL {
				out = append(out, tlLine)
				seenTL = true
			}
		case "thoughtLevel":
			if clear || seenTL {
				continue
			}
			if !origHasModel && !seenModel {
				out = append(out, modelLine)
				seenModel = true
			}
			seenTL = true
			out = append(out, settingsReplaceLine(line, "thoughtLevel", thoughtLevel))
		default:
			out = append(out, line)
		}
	}
	return []byte(strings.Join(out, "")), nil
}

// settingsParseAgentModel 提取 agent 文件的 model/thoughtLevel 现值与存在性。
func settingsParseAgentModel(raw []byte) (model, thoughtLevel string, hasModel, hasTL bool) {
	lines := settingsSplitKeepEnds(string(raw))
	start, end, ok := settingsFrontmatterRange(lines)
	if !ok {
		return "", "", false, false
	}
	for i := start; i < end; i++ {
		switch settingsFMLineKey(lines[i]) {
		case "model":
			if !hasModel {
				model = settingsFMLineValue(lines[i])
				hasModel = true
			}
		case "thoughtLevel":
			if !hasTL {
				thoughtLevel = settingsFMLineValue(lines[i])
				hasTL = true
			}
		}
	}
	return model, thoughtLevel, hasModel, hasTL
}

// settingsListAgents 列 <home>/.zcode/agents 直下合法 *.md（按名排序）。
// 目录缺失/单文件读失败不报错（GET 尽力而为，异常只落日志）。
func settingsListAgents(home string) []settingsAgentModel {
	out := []settingsAgentModel{}
	dir := settingsAgentsDir(home)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("httpapi: 读 agent 目录 %s: %v", dir, err)
		}
		return out
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name, cut := strings.CutSuffix(e.Name(), ".md")
		if !cut || !settingsAgentNameRe.MatchString(name) {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			log.Printf("httpapi: 读 agent 文件 %s: %v", e.Name(), rerr)
			continue
		}
		model, tl, hasModel, hasTL := settingsParseAgentModel(raw)
		out = append(out, settingsAgentModel{
			Name: name, Model: model, ThoughtLevel: tl, HasPair: hasModel == hasTL})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// settingsAddCandidate 去重追加候选（最多 settingsCandidatesMax 条）。
func settingsAddCandidate(out *[]settingsModelCandidate, seen map[string]bool, provider, model string) {
	if len(*out) >= settingsCandidatesMax {
		return
	}
	id := provider + "/" + model
	if seen[id] {
		return
	}
	seen[id] = true
	*out = append(*out, settingsModelCandidate{ID: id, Provider: provider, Model: model})
}

// settingsModelCandidates 尽力从 <home>/.zcode/v2/provider_config.json 提取
// providerId/modelId 候选（结构未知：递归收集带 providerId 的对象里
// modelId 键与 modelOrder/personalModelIds 数组，读不到/解析失败回空数组）。
func settingsModelCandidates(home string) []settingsModelCandidate {
	out := []settingsModelCandidate{}
	raw, err := os.ReadFile(filepath.Join(home, ".zcode", "v2", "provider_config.json"))
	if err != nil {
		return out
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if derr := dec.Decode(&doc); derr != nil {
		return out
	}
	seen := map[string]bool{}
	var walk func(v any, provider string)
	walk = func(v any, provider string) {
		switch t := v.(type) {
		case map[string]any:
			p := provider
			if s, ok := t["providerId"].(string); ok && strings.TrimSpace(s) != "" {
				p = strings.TrimSpace(s)
			}
			if s, ok := t["modelId"].(string); ok && strings.TrimSpace(s) != "" && p != "" {
				settingsAddCandidate(&out, seen, p, strings.TrimSpace(s))
			}
			for key, val := range t {
				if key == "modelOrder" || key == "personalModelIds" {
					if arr, ok := val.([]any); ok {
						for _, el := range arr {
							if s, ok := el.(string); ok && strings.TrimSpace(s) != "" && p != "" {
								settingsAddCandidate(&out, seen, p, strings.TrimSpace(s))
							}
						}
					}
				}
				walk(val, p)
			}
		case []any:
			for _, el := range t {
				walk(el, provider)
			}
		}
	}
	walk(doc, "")
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// settingsZCodeBundleCandidates 返回 zcode.cjs 探测路径（ZB_ZCODE_BUNDLE
// 覆盖：测试/非标准安装；否则 Windows Program Files 与 macOS 应用包）。
func settingsZCodeBundleCandidates() []string {
	if p := os.Getenv("ZB_ZCODE_BUNDLE"); p != "" {
		return []string{p}
	}
	var out []string
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		out = append(out, filepath.Join(pf, "ZCode", "resources", "glm", "zcode.cjs"))
	}
	out = append(out,
		filepath.Join(`C:\Program Files`, "ZCode", "resources", "glm", "zcode.cjs"),
		"/Applications/ZCode.app/Contents/Resources/glm/zcode.cjs",
	)
	return out
}

// settingsThoughtLevels 尽力从 ZCode bundle 提取 agent thoughtLevel 枚举。
// 2026-11-29 核验（zcode.cjs 15.8MB 构建）：agent frontmatter 的 thoughtLevel
// 由 lie() 解析为任意非空字符串（无枚举校验），bundle 内静态 enum 只存在于
// provider 请求 schema 的 reasoningEffort/effort——与 agent 配置不同域，禁硬套。
// 故当前版本恒返回空列表 + source=unverified，POST 走「接受任意非空字符串」
// 降级（注释标明未核验）；未来构建若补 thoughtLevel 枚举则自动生效。
func settingsThoughtLevels() ([]string, string) {
	quoteRe := regexp.MustCompile(`"([^"]+)"`)
	for _, p := range settingsZCodeBundleCandidates() {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		m := settingsThoughtLevelEnumRe.FindSubmatch(raw)
		if m == nil {
			continue
		}
		levels := []string{}
		for _, q := range quoteRe.FindAllSubmatch(m[1], -1) {
			levels = append(levels, string(q[1]))
		}
		if len(levels) > 0 {
			return levels, "zcode.cjs"
		}
	}
	return []string{}, "unverified"
}

// settingsValidateModelString 校验 model 值可安全写入单行 frontmatter：
// 须含 /（ZCode _E 解析 provider/model）、禁空白与 #（防行内注释/换行注入）。
func settingsValidateModelString(model string) error {
	if len(model) > 200 {
		return errors.New("model 须 ≤200 字符")
	}
	if !strings.Contains(model, "/") {
		return errors.New("model 须为 provider/model 形态（含 /）")
	}
	if strings.ContainsAny(model, " \t\r\n#") {
		return errors.New("model 禁含空白或 #")
	}
	return nil
}

// settingsValidateThoughtLevel 校验 thoughtLevel 值（单行、无空白/#）。
func settingsValidateThoughtLevel(level string) error {
	if len(level) > 64 {
		return errors.New("thought_level 须 ≤64 字符")
	}
	if strings.ContainsAny(level, " \t\r\n#") {
		return errors.New("thought_level 禁含空白或 #")
	}
	return nil
}

// handleSettingsModelsGet 是 GET /api/settings/subagent-models。
func (a *API) handleSettingsModelsGet(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	levels, source := settingsThoughtLevels()
	writeJSON(w, http.StatusOK, settingsModelsResp{
		Agents:              settingsListAgents(home),
		Candidates:          settingsModelCandidates(home),
		ThoughtLevels:       levels,
		ThoughtLevelsSource: source,
	})
}

// handleSettingsModelsPost 是 POST /api/settings/subagent-models：model 空=
// 清除两键；非空必须同时给 thought_level（白名单非空时还须命中），成对写入。
func (a *API) handleSettingsModelsPost(w http.ResponseWriter, r *http.Request) {
	home, err := a.resolveHome()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析用户主目录: " + err.Error()})
		return
	}
	var body settingsModelPostBody
	if err := decodeSettingsBody(w, r, &body); err != nil {
		return
	}
	agent := strings.TrimSpace(body.Agent)
	if !settingsAgentNameRe.MatchString(agent) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "agent 名非法（仅允许直下 *.md 且名匹配 ^[A-Za-z0-9_-]+$，禁路径分隔符/..）"})
		return
	}
	model := strings.TrimSpace(body.Model)
	level := strings.TrimSpace(body.ThoughtLevel)
	if model != "" {
		if verr := settingsValidateModelString(model); verr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": verr.Error()})
			return
		}
		if level == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "model 与 thought_level 必须成对给出"})
			return
		}
		if verr := settingsValidateThoughtLevel(level); verr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": verr.Error()})
			return
		}
		if levels, _ := settingsThoughtLevels(); len(levels) > 0 && !slices.Contains(levels, level) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("thought_level 不在白名单 %v 内", levels)})
			return
		}
	} else {
		level = "" // 清除态不带 thought_level
	}

	path := settingsAgentPath(home, agent)
	info, serr := os.Lstat(path)
	if os.IsNotExist(serr) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "agent 不存在: " + agent})
		return
	}
	if serr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "查 agent 文件: " + serr.Error()})
		return
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "agent 文件不是普通文件（拒写符号链接/目录）"})
		return
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读 agent 文件: " + rerr.Error()})
		return
	}
	out, wperr := settingsRewriteAgentFrontmatter(raw, model, level, model == "")
	if errors.Is(wperr, errSettingsNoFrontmatter) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "agent 文件 frontmatter 缺失或未闭合，拒写（不代建结构）"})
		return
	}
	if wperr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "改写 frontmatter: " + wperr.Error()})
		return
	}
	bak, berr := backupSettingsFile(path)
	if berr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "agent 文件写前备份失败，拒写: " + berr.Error()})
		return
	}
	if werr := writeFileAtomic(path, out); werr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写 agent 文件: " + werr.Error()})
		return
	}
	log.Printf("httpapi: settings subagent-models agent=%s model=%q level=%q backup=%s", agent, model, level, bak)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"agent":            agent,
		"model":            model,
		"thought_level":    level,
		"backup":           bak,
		"restart_required": true,
	})
}
