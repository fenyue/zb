// guard.go：子代理未决后台 Bash 守卫的纯逻辑（2026-12-22）。
//
// 背景：ZCode 子代理回合结束时后台 Bash 通知可能被 seal 并独立登记，
// 主会话/闲时任务会误判 completed（Win 12-18 dfe8、Mac 4 例实证）。
// Stop hook 在主会话第一次收尾前查库识别「已终止子代理里
// run_in_background:true 且尚无完成通知的 Bash 启动」，有未决即 block
// 一次并给出等待/读取指令。
//
// 本文件只做解析/判定/文案（纯逻辑）；IO/查询/超时/错误 fail-open 在
// query.go。输出上限：最多列 5 条、reason ≤2000 rune 且恒为合法 UTF-8。
package subagentguard

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// maxListed 是 reason 最多列出的未决条目数（超出仍 block，仅折叠展示）。
	maxListed = 5
	// maxReasonRunes 是 reason 的总长上限（rune 计，截断保持 UTF-8 合法）。
	maxReasonRunes = 2000
	// maxSummaryRunes 单条命令/描述摘要上限（计划口径 ~160 字）。
	maxSummaryRunes = 160
	// maxOutputPathRunes 单条输出文件路径展示上限（防极端长路径吃光预算）。
	maxOutputPathRunes = 240
	// maxSessionIDRunes / maxExecIDRunes 单字段展示上限：真实子代理会话
	// id/UUID 完整保留（~60/41 rune），超长脏值截断以保证首条总能落进预算。
	maxSessionIDRunes = 80
	maxExecIDRunes    = 80
	// outputFileMarker 是输出文件提示前缀（真机输出实证）。
	outputFileMarker = "Output is being written to:"
)

// bgLaunchRe 匹配后台 Bash 启动输出的 marker（大小写不敏感、空格/tab
// 灵活、exec id 支持大写十六进制）。
var bgLaunchRe = regexp.MustCompile(`(?i)command[ \t]+running[ \t]+in[ \t]+background[ \t]+with[ \t]+id:[ \t]*(exec_[0-9A-Fa-f-]+)`)

// BackgroundLaunch 是一条已解析的后台 Bash 启动（来自子会话 part）。
type BackgroundLaunch struct {
	SessionID   string
	ExecID      string
	Command     string
	Description string
	OutputFile  string
	LaunchMs    int64
}

// TimedExec 是一条带时间与目标 exec id 的严格通知（message / session_input）。
type TimedExec struct {
	TimeMs int64
	ExecID string
}

// ParseBackgroundLaunches 解析一条 part.data；返回其中所有后台 Bash launch。
// 合法 JSON 但不是「type=tool + run_in_background 布尔 true + 后台启动输出」
// 形态（含字符串 "true"、数字等非布尔值）静默跳过，不报错；真正语法坏
// JSON 返回 error（调用方按 fail-open 整轮放行）。一个 output 可含多个
// marker → 返回多个 launch。
func ParseBackgroundLaunches(sessionID, data string, timeMs int64) ([]BackgroundLaunch, error) {
	if !json.Valid([]byte(data)) {
		var v any
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			return nil, fmt.Errorf("part data 非 JSON: %w", err)
		}
		return nil, fmt.Errorf("part data 非 JSON")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &top); err != nil {
		return nil, nil // 合法 JSON 但顶层非对象：跳过该 part
	}
	if stringField(top["type"]) != "tool" {
		return nil, nil
	}
	state := objectField(top["state"])
	if state == nil {
		return nil, nil
	}
	input := objectField(state["input"])
	if input == nil || !boolTrueField(input["run_in_background"]) {
		return nil, nil
	}
	outText := rawOutputText(state["output"])
	matches := bgLaunchRe.FindAllStringSubmatchIndex(outText, -1)
	if len(matches) == 0 {
		return nil, nil
	}
	artifact := extractArtifactPath(state["metadata"])
	if artifact == "" {
		artifact = extractArtifactPath(top["metadata"])
	}
	command := strings.TrimSpace(stringField(input["command"]))
	description := strings.TrimSpace(stringField(input["description"]))
	seen := make(map[string]bool, len(matches))
	out := make([]BackgroundLaunch, 0, len(matches))
	for i, m := range matches {
		if len(m) < 4 {
			continue
		}
		execID := strings.TrimRight(outText[m[2]:m[3]], "-")
		if len(execID) <= len("exec_") || seen[execID] {
			continue
		}
		seen[execID] = true
		segEnd := len(outText)
		if i+1 < len(matches) {
			segEnd = matches[i+1][0]
		}
		segStart := m[1]
		if segStart > segEnd {
			segStart = segEnd
		}
		outputFile := extractOutputFileFromText(outText[segStart:segEnd])
		if outputFile == "" {
			outputFile = artifact
		}
		out = append(out, BackgroundLaunch{
			SessionID:   sessionID,
			ExecID:      execID,
			Command:     command,
			Description: description,
			OutputFile:  outputFile,
			LaunchMs:    timeMs,
		})
	}
	return out, nil
}

// ParseTaskNotificationMessage 严格解析 message.data：只有
// inputPresentation（兼容顶层与 metadata 内）为字符串且以
// "task_notification" 开头，且 metadata.originMeta.workId 非空时才返回该
// workId。普通正文 / summary.body / 任意文本里的 exec id 一律不认；坏
// JSON 或字段类型不符返回 false（调用方跳过该行）。
func ParseTaskNotificationMessage(data string) (string, bool) {
	if !json.Valid([]byte(data)) {
		return "", false
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &top); err != nil || top == nil {
		return "", false
	}
	meta := objectField(top["metadata"])
	if meta == nil {
		return "", false
	}
	if !isTaskNotificationPresentation(top["inputPresentation"]) &&
		!isTaskNotificationPresentation(meta["inputPresentation"]) {
		return "", false
	}
	origin := objectField(meta["originMeta"])
	if origin == nil {
		return "", false
	}
	workID, ok := jsonString(origin["workId"])
	if !ok || workID == "" {
		return "", false
	}
	return workID, true
}

// ParseBackgroundNotification 严格解析 session_input.payload（仅调用方
// 已限定 kind='backgroundNotification' AND status='promoted'）：只认
// top-level taskId 与 originMeta.workId 两个字段，忽略 text 等任意文本。
// 坏 JSON/字段类型不符返回空。
func ParseBackgroundNotification(payload string) []string {
	if !json.Valid([]byte(payload)) {
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &top); err != nil || top == nil {
		return nil
	}
	var ids []string
	seen := make(map[string]bool, 2)
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if id, ok := jsonString(top["taskId"]); ok {
		add(id)
	}
	if origin := objectField(top["originMeta"]); origin != nil {
		if id, ok := jsonString(origin["workId"]); ok {
			add(id)
		}
	}
	return ids
}

// rawOutputText 取 state.output 文本：常规为 JSON 字符串；其他形态（对象
// 等）回退为原始 JSON 文本继续按文本扫描，不把它升级为坏 JSON 错误。
func rawOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if s, ok := jsonString(raw); ok {
		return s
	}
	if json.Valid(raw) {
		return string(raw)
	}
	return ""
}

// extractArtifactPath 从 metadata 对象取 serialization.artifactPath。
func extractArtifactPath(raw json.RawMessage) string {
	meta := objectField(raw)
	if meta == nil {
		return ""
	}
	ser := objectField(meta["serialization"])
	if ser == nil {
		return ""
	}
	if p, ok := jsonString(ser["artifactPath"]); ok {
		return strings.TrimSpace(p)
	}
	return ""
}

// objectField 把 JSON 原始值解析为对象；非对象/空/非法返回 nil。
func objectField(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// jsonString 仅当原始值是 JSON 字符串时返回 (值, true)；null/数字/布尔/
// 对象都不算字符串。
func jsonString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	// json.Unmarshal(null, &string) 不报错；显式排除 null 值形态。
	if strings.TrimSpace(string(raw)) == "null" {
		return "", false
	}
	return s, true
}

// stringField 返回值或空串。
func stringField(raw json.RawMessage) string {
	s, _ := jsonString(raw)
	return s
}

// boolTrueField 仅当原始值为布尔 true 时返回 true；字符串 "true"、数字、
// null 等一律 false（不产生 JSON 解析错误）。
func boolTrueField(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false
	}
	return b
}

func isTaskNotificationPresentation(raw json.RawMessage) bool {
	s, ok := jsonString(raw)
	return ok && strings.HasPrefix(s, "task_notification")
}

// extractOutputFileFromText 从真机输出 "Output is being written to: <path>."
// 提取输出文件路径（句号+空格视为句子结束；兼容回引号/反引号包裹）。
func extractOutputFileFromText(text string) string {
	i := strings.Index(text, outputFileMarker)
	if i < 0 {
		return ""
	}
	rest := text[i+len(outputFileMarker):]
	if j := strings.IndexAny(rest, "\r\n"); j >= 0 {
		rest = rest[:j]
	}
	if j := strings.Index(rest, ". "); j >= 0 {
		rest = rest[:j]
	}
	rest = strings.TrimSpace(rest)
	rest = strings.TrimSpace(strings.TrimSuffix(rest, "."))
	rest = strings.Trim(rest, "`\"'")
	return strings.TrimSpace(rest)
}

// IsResolved 判断一条后台启动是否已有严格通知：message 通知须严格晚于
// 启动时间（>），session_input backgroundNotification 须不早于启动时间
// （>=），且通知携带的 exec id 与 launch 精确相等。
func IsResolved(launch BackgroundLaunch, messageNotices, inputNotices []TimedExec) bool {
	if launch.ExecID == "" {
		return true
	}
	for _, n := range messageNotices {
		if n.TimeMs > launch.LaunchMs && n.ExecID == launch.ExecID {
			return true
		}
	}
	for _, n := range inputNotices {
		if n.TimeMs >= launch.LaunchMs && n.ExecID == launch.ExecID {
			return true
		}
	}
	return false
}

// DedupeLaunches 按 (SessionID, ExecID) 去重，保留最早启动时间的一条
// （同一后台命令可能有多条 part 更新 / 重复 marker）。
func DedupeLaunches(items []BackgroundLaunch) []BackgroundLaunch {
	if len(items) == 0 {
		return nil
	}
	byKey := make(map[string]int, len(items))
	out := make([]BackgroundLaunch, 0, len(items))
	for _, it := range items {
		key := it.SessionID + "\x00" + it.ExecID
		if idx, ok := byKey[key]; ok {
			if it.LaunchMs < out[idx].LaunchMs {
				out[idx] = it
			}
			continue
		}
		byKey[key] = len(out)
		out = append(out, it)
	}
	return out
}

// SortUnresolved 稳定排序：启动时间升序 → 会话 id → exec id（保证多条
// 未决的输出顺序确定）。
func SortUnresolved(items []BackgroundLaunch) []BackgroundLaunch {
	out := append([]BackgroundLaunch(nil), items...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LaunchMs != out[j].LaunchMs {
			return out[i].LaunchMs < out[j].LaunchMs
		}
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		return out[i].ExecID < out[j].ExecID
	})
	return out
}

// FormatReason 拼装 Stop 拦截 reason：恒含「子代理」「Stop 拦截/不要
// 结束回合」、每条未决的子代理会话 id / exec id / 命令或描述摘要 /
// 输出文件路径（可用时），以及明确的 mcp__zb__wait / Read 动作指令。
// 最多列 maxListed 条，总长 ≤maxReasonRunes rune，UTF-8 安全截断。
func FormatReason(items []BackgroundLaunch) string {
	if len(items) == 0 {
		return ""
	}
	items = SortUnresolved(DedupeLaunches(items))
	var b strings.Builder
	b.WriteString("Stop 拦截：子代理还有未决后台 Bash 命令，请先不要结束回合。")
	b.WriteString("\n")
	b.WriteString("请先用 mcp__zb__wait 等该命令结束/输出出现完成标记或 Read 输出文件，把结果纳入本轮结论并处理后才能收尾；若确认无需等待需说明依据。")
	listed := 0
	for _, it := range items {
		if listed >= maxListed {
			break
		}
		line := formatUnresolvedLine(listed+1, it)
		if utf8.RuneCountInString(b.String())+1+utf8.RuneCountInString(line) > maxReasonRunes {
			break
		}
		b.WriteString("\n")
		b.WriteString(line)
		listed++
	}
	if hidden := len(items) - listed; hidden > 0 {
		note := fmt.Sprintf("\n（共 %d 条未决，已列 %d 条）", len(items), listed)
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(note) <= maxReasonRunes {
			b.WriteString(note)
		}
	}
	return truncateRunes(b.String(), maxReasonRunes)
}

// formatUnresolvedLine 单条未决描述行（各字段独立限长，保证首条总能
// 完整放进 2000 rune；真实 UUID/session id 低于上限不被截断）。
func formatUnresolvedLine(n int, it BackgroundLaunch) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d. 子代理 %s 未决后台命令 %s", n,
		truncateRunes(it.SessionID, maxSessionIDRunes),
		truncateRunes(it.ExecID, maxExecIDRunes))
	if it.Command != "" {
		sb.WriteString("；命令：")
		sb.WriteString(truncateRunes(it.Command, maxSummaryRunes))
	} else if it.Description != "" {
		sb.WriteString("；描述：")
		sb.WriteString(truncateRunes(it.Description, maxSummaryRunes))
	}
	if it.OutputFile != "" {
		sb.WriteString("；输出文件：")
		sb.WriteString(truncateRunes(it.OutputFile, maxOutputPathRunes))
	}
	return sb.String()
}

// truncateRunes 按 rune 安全截断（[]rune 同时把非法 UTF-8 归一为合法
// 字符，输出恒为合法 UTF-8；截断时以 … 收尾）。
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return string(rs)
	}
	if max == 1 {
		return string(rs[:1])
	}
	return string(rs[:max-1]) + "…"
}
