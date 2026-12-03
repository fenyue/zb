// posttool_knownissue.go：PostToolUseFailure 已知问题注入源（2026-12-03）。
//
// 目标：工具失败时用错误特征自动检索 tag=wontfix 的「已知不处理」条目，
// 命中则注入结论与处置，未命中静默——让模型不主动查也能拿到已有结论，
// 减少重复排查（计划 T2）。普通 lesson 不注入（2026-12-03 验收收紧：
// 真实库泛词 FTS 噪音高，普通教训由模型主动 lessons_query 承担）。
//
// 边界（领域致命项 2/3）：仅读本地 db 与状态文件，无网络；一切异常
// fail-open（panic recover、退出码恒 0）；stdout 只允许一行聚合 JSON
// （由 posttool 出口统一产出，本文件直接产同 schema 的单行 JSON，posttool
// 会再聚合）；成功路径由 posttool 分流保证根本不调用本源。
//
// 去重：session|tool|error[:200] 的 sha1 落 <数据根>/knownissue-state.json
// （保留最近 50 个），同一失败上下文只注入一次；读写失败不阻断注入
// （多注入一次无害，宁可重复也不漏报）。
package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"zb/internal/paths"
	"zb/internal/query"
	"zb/internal/store"
)

const (
	// 失败载荷读取上限：hook stdin 远小于此，限读防超大载荷拖慢 hook。
	knownIssueStdinLimit = 64 * 1024
	// 错误文本参与检索/去重的上限（去重 key 再取前 200 字节）。
	knownIssueErrorLimit = 2 * 1024
	// 单次检索提词上限与每条 token 的检索条数。
	knownIssueTokenLimit = 5
	knownIssueSearchTop  = 5
	// 去重状态保留的最近 key 数。
	knownIssueStateKeep = 50
	knownIssueStateFile = "knownissue-state.json"
	// 注入文案总长上限（领域致命项 5：短且可行动）。
	knownIssueContextMax = 200
)

var (
	// ASCII 标识符：首字符字母/下划线，后续 ≥2 位（总长 ≥3，避开 in/of 等）。
	knownIssueASCIIRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.:/-]{2,}`)
	// 连续汉字段（按非汉字字符分段；段内再生成 3 字检索窗）。
	knownIssueHanRunRe = regexp.MustCompile(`\p{Han}+`)
	// 单段汉字窗口探测（add 内判断是否为中文 token，决定最短长度）。
	knownIssueHanRe = regexp.MustCompile(`\p{Han}{2,8}`)
)

// knownIssueStopwords 是检索无区分度的通用词（小写比较；中文按原文）。
// 只滤明确无信息量的词——过度过滤会漏掉「no such column」这类有效词。
var knownIssueStopwords = map[string]bool{
	// 英文
	"error": true, "errors": true, "failed": true, "failure": true, "fail": true,
	"exit": true, "code": true, "command": true, "not": true, "found": true,
	"file": true, "line": true, "true": true, "false": true, "nil": true,
	"null": true, "undefined": true, "cannot": true, "can't": true, "could": true,
	"the": true, "this": true, "that": true, "with": true, "from": true,
	"for": true, "and": true, "are": true, "was": true, "were": true,
	"into": true, "out": true, "via": true, "per": true, "has": true,
	"have": true, "had": true, "does": true, "did": true, "done": true,
	"get": true, "got": true, "bad": true, "invalid": true,
	// 中文
	"失败": true, "错误": true, "命令": true, "退出": true, "文件": true,
	"不存在": true, "无法": true, "没有": true, "一个": true, "这个": true,
	"那个": true, "已经": true, "出现": true, "返回": true, "执行": true,
	"发生": true, "异常": true, "问题": true, "原因": true,
}

// knownIssuePayload 是 PostToolUseFailure 载荷的取材面。ToolInput 用
// RawMessage 宽松解析（非 Bash 形态/畸形时命令面为空，不拖垮错误面）。
type knownIssuePayload struct {
	Event          string          `json:"hook_event_name"`
	ToolName       string          `json:"tool_name"`
	SessionID      string          `json:"session_id"`
	SessionIDCamel string          `json:"sessionId"`
	Error          json.RawMessage `json:"error"`
	ErrorDetails   json.RawMessage `json:"error_details"`
	ToolInput      json.RawMessage `json:"tool_input"`
}

// knownIssueState 是去重状态文件形态：keys 按注入时间从旧到新。
type knownIssueState struct {
	Keys []string `json:"keys"`
}

// parseKnownIssuePayload 解析失败事件载荷：仅 hook_event_name=
// PostToolUseFailure 返回 true；其余事件/畸形 JSON 一律 false（调用方零输出）。
func parseKnownIssuePayload(raw []byte) (knownIssuePayload, bool) {
	var p knownIssuePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, false
	}
	if p.Event != "PostToolUseFailure" {
		return p, false
	}
	if p.SessionID == "" {
		p.SessionID = p.SessionIDCamel
	}
	return p, true
}

// knownIssueErrorText 按 failureHintPayload 同口径取错误文本：error（字符串）
// → error_details.message → error_details 整体 JSON；截 2KB 防超长。
func knownIssueErrorText(p knownIssuePayload) string {
	var text string
	if len(p.Error) > 0 {
		var s string
		if err := json.Unmarshal(p.Error, &s); err == nil {
			text = s
		}
	}
	if strings.TrimSpace(text) == "" && len(p.ErrorDetails) > 0 && string(p.ErrorDetails) != "null" {
		var d struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(p.ErrorDetails, &d); err == nil {
			text = d.Message
		}
		if strings.TrimSpace(text) == "" {
			text = string(p.ErrorDetails)
		}
	}
	text = strings.TrimSpace(text)
	if len(text) > knownIssueErrorLimit {
		// 按字节截后修掉半个 rune（检索/哈希均不受影响，仅防非法 UTF-8 展示）。
		text = strings.ToValidUTF8(text[:knownIssueErrorLimit], "")
	}
	return text
}

// knownIssueCommand 取 tool_input.command（非 Bash 形态/畸形=空串）。
func knownIssueCommand(p knownIssuePayload) string {
	if len(p.ToolInput) == 0 {
		return ""
	}
	var ti struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(p.ToolInput, &ti); err != nil {
		return ""
	}
	return ti.Command
}

// extractQueryTokens 从错误文本提检索词：ASCII 标识符小写 + 中文分词窗，
// 去停用词、去重后按长度降序取 ≤5 个（同长保持生成序，保证确定性且不把
// 中段语义窗挤出词表）。
func extractQueryTokens(text string) []string {
	seen := make(map[string]bool)
	tokens := make([]string, 0, knownIssueTokenLimit*2)
	add := func(tok string) {
		// 句读收尾（如 "file." 的尾点）属边界而非标识符的一部分：先剥再
		// 过停用词，否则 "file." 绕过 file 过滤变成低价值检索词。
		tok = strings.TrimRight(strings.TrimSpace(tok), ".:/-")
		if tok == "" {
			return
		}
		// 剥尾点后 ASCII 短于 3 rune 不再是原 regex 的标识符（如 "go."→"go"）。
		if utf8.RuneCountInString(tok) < 3 && !knownIssueHanRe.MatchString(tok) {
			return
		}
		key := strings.ToLower(tok)
		if knownIssueStopwords[key] || seen[key] {
			return
		}
		seen[key] = true
		tokens = append(tokens, key)
	}
	for _, m := range knownIssueASCIIRe.FindAllString(text, -1) {
		add(strings.ToLower(m))
	}
	for _, seg := range knownIssueHanRunRe.FindAllString(text, -1) {
		for _, tok := range knownIssueHanSegmentTokens(seg) {
			add(tok)
		}
	}
	sort.SliceStable(tokens, func(i, j int) bool {
		return utf8.RuneCountInString(tokens[i]) > utf8.RuneCountInString(tokens[j])
	})
	if len(tokens) > knownIssueTokenLimit {
		tokens = tokens[:knownIssueTokenLimit]
	}
	return tokens
}

// knownIssueHanSegmentTokens 把一段连续汉字切成检索词：
//   - 段长 <2：无检索意义；
//   - 2~8：整段 + 所有 3 字窗，取首 2 + 尾 2（≤4，去重）；
//   - >8：按 8 字分块（步长 6，重叠 2 字保证跨块 3 字窗不漏），每块 3 字窗
//     取首 2 + 尾 2——若只取整段首尾窗，中段语义特征词（「字节级切分」）
//     永远进不了词表（general#622 实测漏报）。
func knownIssueHanSegmentTokens(seg string) []string {
	runes := []rune(seg)
	if len(runes) < 2 {
		return nil
	}
	if len(runes) <= 8 {
		cand := make([]string, 0, len(runes))
		cand = append(cand, seg)
		for i := 0; i+3 <= len(runes); i++ {
			cand = append(cand, string(runes[i:i+3]))
		}
		return knownIssuePickEdges(cand, 4)
	}
	var out []string
	for start := 0; start < len(runes); start += 6 {
		end := start + 8
		if end > len(runes) {
			end = len(runes)
		}
		chunk := runes[start:end]
		if len(chunk) < 3 {
			continue
		}
		cand := make([]string, 0, len(chunk)-2)
		for i := 0; i+3 <= len(chunk); i++ {
			cand = append(cand, string(chunk[i:i+3]))
		}
		out = append(out, knownIssuePickEdges(cand, 4)...)
	}
	return out
}

// knownIssuePickEdges 取候选窗首 2 + 尾 2（≤max，去重）：中文长错误文本
// 的语义特征常落在中段，全量滑窗会挤爆全局 ≤5 词表，首尾取样兼顾中段
// 覆盖与词表上限。
func knownIssuePickEdges(cand []string, max int) []string {
	if len(cand) <= max {
		return knownIssueDedupeStrings(cand)
	}
	picked := make([]string, 0, max)
	picked = append(picked, cand[:2]...)
	picked = append(picked, cand[len(cand)-2:]...)
	return knownIssueDedupeStrings(picked)
}

// knownIssueDedupeStrings 保序去重（空串丢弃）。
func knownIssueDedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// knownIssueHit 是候选条目及其匹配统计（用于优先级排序）。
type knownIssueHit struct {
	entry    store.Entry
	matched  int
	maxToken int
}

// pickKnownIssue 检索并挑选最优候选：
//   - 候选两路：每 token 走 query.SearchTop（索引面快速命中）+ wontfix 条目
//     全量枚举（entry_fts 只索引 title/summary/aliases，正文特征词如
//     TextDecoder 单靠 FTS 永远发现不了），按 entry_id 合并；
//   - 命中判定：Title+Summary+Aliases+**正文** 小写包含 token（正文含根因/
//     正确模式，真实错误特征词多落在这里）；
//   - 资格：命中 token 数 ≥2，或单个命中 token 长度 ≥6；
//   - 只保留 tags 含 wontfix 的条目：普通 lesson 一律不注入（只记录不处理
//     的问题才是 hook 自动注入的适用面）；
//   - 优先级：命中 token 数多者 → 最长命中 token 长者 → entry_id 字典序。
func pickKnownIssue(s *store.Store, tokens []string) (store.Entry, bool) {
	candidates := make(map[string]store.Entry)
	for _, tok := range tokens {
		entries, err := query.SearchTop(s, store.KindLesson, tok, knownIssueSearchTop)
		if err != nil {
			continue // 单 token 检索失败不拖垮整源（fail-open）
		}
		for _, e := range entries {
			candidates[e.EntryID] = e
		}
	}
	// 正文不在 entry_fts 索引：wontfix 条目（通常极少）全量枚举补正文面候选。
	lessons, err := s.ListEntries(store.KindLesson)
	if err != nil && len(candidates) == 0 {
		return store.Entry{}, false
	}
	for _, e := range lessons {
		if knownIssueHasWontfixTag(e) {
			candidates[e.EntryID] = e
		}
	}
	eligible := make([]*knownIssueHit, 0, len(candidates))
	for _, e := range candidates {
		if !knownIssueHasWontfixTag(e) {
			continue
		}
		body, ok, err := s.GetBody(e.EntryID)
		if err != nil || !ok {
			body = "" // 正文读失败仍按索引面匹配（fail-open，不拖垮整源）
		}
		h := &knownIssueHit{entry: e}
		hay := strings.ToLower(e.Title + "\n" + e.Summary + "\n" + e.Aliases + "\n" + body)
		for _, tok := range tokens {
			if !strings.Contains(hay, strings.ToLower(tok)) {
				continue
			}
			h.matched++
			if l := utf8.RuneCountInString(tok); l > h.maxToken {
				h.maxToken = l
			}
		}
		if h.matched == 0 || (h.matched < 2 && h.maxToken < 6) {
			continue
		}
		eligible = append(eligible, h)
	}
	if len(eligible) == 0 {
		return store.Entry{}, false
	}
	sort.SliceStable(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.matched != b.matched {
			return a.matched > b.matched
		}
		if a.maxToken != b.maxToken {
			return a.maxToken > b.maxToken
		}
		return a.entry.EntryID < b.entry.EntryID
	})
	return eligible[0].entry, true
}

// knownIssueHasWontfixTag 报告条目是否带 wontfix 处置标签（唯一注入准入）。
func knownIssueHasWontfixTag(e store.Entry) bool {
	for _, tag := range store.SplitTags(e.Tags) {
		if tag == store.TagWontfix {
			return true
		}
	}
	return false
}

// knownIssueWontfixContext 构造 wontfix 命中注入文案：≤200 rune，含 #ref、
// 标题与处置语；summary 非空时追加（截 120 字），标题截 60 字。
func knownIssueWontfixContext(e store.Entry) string {
	const prefix = "【zb 已知问题(处置=不处理)】"
	const suffix = "。遇同类按此处置，无需重复排查。"
	body := "#" + e.Ref
	if title := truncRunes(strings.TrimSpace(e.Title), 60); title != "" {
		body += " " + title
	}
	if summary := truncRunes(strings.TrimSpace(e.Summary), 120); summary != "" {
		body += "：" + summary
	}
	// 预留 1 rune 给 truncRunes 的省略号，保证总长不超上限。
	budget := knownIssueContextMax - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix) - 1
	return prefix + truncRunes(body, budget) + suffix
}

// knownIssueKey 生成去重键：sha1(session|tool|error 前 200 字节)。
func knownIssueKey(session, tool, errText string) string {
	prefix := errText
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	sum := sha1.Sum([]byte(session + "|" + tool + "|" + prefix))
	return hex.EncodeToString(sum[:])
}

// loadKnownIssueState 读去重状态：文件缺失/损坏=空状态（fail-open，多注入
// 一次无害）。
func loadKnownIssueState(path string) knownIssueState {
	raw, err := os.ReadFile(path)
	if err != nil {
		return knownIssueState{}
	}
	var st knownIssueState
	if err := json.Unmarshal(raw, &st); err != nil {
		return knownIssueState{}
	}
	return st
}

// saveKnownIssueState 原子写去重状态：同目录临时文件 + rename；任何失败
// 静默（不阻断注入，stdout 是注入通道禁混诊断输出）。
func saveKnownIssueState(path string, st knownIssueState) {
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".knownissue-state-*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
	}
}

// appendKnownIssueKey 追加 key 并保留最近 knownIssueStateKeep 个（从旧到新）。
func appendKnownIssueKey(st knownIssueState, key string) knownIssueState {
	keys := append(st.Keys, key)
	if len(keys) > knownIssueStateKeep {
		keys = keys[len(keys)-knownIssueStateKeep:]
	}
	return knownIssueState{Keys: keys}
}

// knownIssueHasKey 报告 key 是否已在最近注入集合中。
func knownIssueHasKey(st knownIssueState, key string) bool {
	for _, k := range st.Keys {
		if k == key {
			return true
		}
	}
	return false
}

// knownIssueRun 是已知问题注入源（posttool failed 分支第五源）。流程=
// 事件门（非 PostToolUseFailure 零 IO 早退）→ 解析错误特征 → 提词 →
// 去重门（已注入同 key 则零输出且不打开库）→ 检索 → 命中则写状态并输出
// 单行 {"additionalContext":...}；无命中/任何异常零输出，退出码恒 0。
func knownIssueRun(args []string, stdin io.Reader, stdout io.Writer) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open：sqlite/正则转译层 panic 也兜成静默
		}
	}()
	fs := flag.NewFlagSet("posttool-knownissue", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	data := fs.String("data", "", "db 目录（空=缺省数据根；状态文件落其父目录）")
	if err := fs.Parse(args); err != nil {
		return 0
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, knownIssueStdinLimit))
	if err != nil {
		return 0
	}
	payload, ok := parseKnownIssuePayload(raw)
	if !ok {
		return 0
	}
	errText := knownIssueErrorText(payload)
	if errText == "" {
		return 0 // 无错误特征=无检索面（命令面单独出现不构成失败特征）
	}
	// 提词以错误文本为主：命令面（go build 等）常是长 ASCII 泛词，混入后
	// 会按长度排序挤掉错误文本的中文语义窗（general#622 实测），仅在错误
	// 文本提不出任何词时用命令面兜底。
	tokens := extractQueryTokens(errText)
	if len(tokens) == 0 {
		tokens = extractQueryTokens(knownIssueCommand(payload))
	}
	if len(tokens) == 0 {
		return 0
	}
	dbDir := *data
	if dbDir == "" {
		dbDir = paths.DBDir()
	}
	dataRoot := paths.DataRoot()
	if *data != "" {
		dataRoot = filepath.Dir(*data)
	}
	statePath := filepath.Join(dataRoot, knownIssueStateFile)
	key := knownIssueKey(payload.SessionID, payload.ToolName, errText)
	state := loadKnownIssueState(statePath)
	if knownIssueHasKey(state, key) {
		return 0 // 同 session+tool+error 已注入：零输出（领域致命项 2）
	}
	s, err := store.Open(dbDir)
	if err != nil {
		return 0
	}
	defer s.Close()
	hit, found := pickKnownIssue(s, tokens)
	if !found {
		return 0
	}
	saveKnownIssueState(statePath, appendKnownIssueKey(state, key))
	ctx := knownIssueWontfixContext(hit)
	js, err := json.Marshal(struct {
		AdditionalContext string `json:"additionalContext"`
	}{ctx})
	if err != nil {
		return 0
	}
	fmt.Fprintln(stdout, string(js))
	return 0
}
