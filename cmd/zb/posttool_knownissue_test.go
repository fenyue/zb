// posttool_knownissue_test.go：失败 hook 已知问题注入源（2026-12-03 T2）
// 验收——命中 wontfix 注入、命中普通 lesson 零输出（2026-12-03 收紧：普通
// 教训不自动注入）、无命中静默、同一 payload 第二次去重静默、非失败事件
// 不调用/零输出。全程临时数据根，禁真实 E:\.zcode_data（store 与状态文件
// 都落在 t.TempDir 下）。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

// seedKnownIssueLesson 在临时库放一条 lesson（tags 空=普通，wontfix=已知问题）。
func seedKnownIssueLesson(t *testing.T, dataDir, ref, title, summary, tags string) {
	t.Helper()
	seedKnownIssueLessonBody(t, dataDir, ref, title, summary, tags, "根因", "修复")
}

// seedKnownIssueLessonBody 指定根因/正确模式段（正文特征词命中测试用）。
func seedKnownIssueLessonBody(t *testing.T, dataDir, ref, title, summary, tags, rootCause, fix string) {
	t.Helper()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("打开种子库: %v", err)
	}
	defer s.Close()
	body := strings.Join([]string{ref, "12-03", title, rootCause, fix}, " | ")
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: ref, Title: title,
		Summary: summary, Tags: tags, HitCount: 1, Body: body,
	}); err != nil {
		t.Fatalf("种子 lesson 写入: %v", err)
	}
}

// knownIssuePayloadJSON 构造 PostToolUseFailure 载荷（错误文本走 JSON 转义）。
func knownIssuePayloadJSON(tool, errText string) string {
	return `{"hook_event_name":"PostToolUseFailure","session_id":"sess-known","tool_name":"` + tool +
		`","tool_input":{"command":"go build ./cmd/zb"},"error":` + mustJSON(errText) + `}`
}

// runKnownIssue 直调源并返回 additionalContext（零输出返回空串）。
func runKnownIssue(t *testing.T, args []string, payload string) string {
	t.Helper()
	var out bytes.Buffer
	if code := knownIssueRun(args, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("knownIssueRun 恒 exit 0，得 %d", code)
	}
	trimmed := strings.TrimSpace(out.String())
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "\n") {
		t.Fatalf("stdout 须为单行 JSON，得:\n%s", out.String())
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		t.Fatalf("stdout 非合法 JSON: %v（%q）", err, trimmed)
	}
	if len(m) != 1 {
		t.Fatalf("严格单键 additionalContext，得 %v", m)
	}
	return m["additionalContext"]
}

// TestAppendKnownIssueKeyKeepLatest 去重状态只保留最近 knownIssueStateKeep 个。
func TestAppendKnownIssueKeyKeepLatest(t *testing.T) {
	var st knownIssueState
	total := knownIssueStateKeep + 3
	for i := 0; i < total; i++ {
		st = appendKnownIssueKey(st, fmt.Sprintf("k%03d", i))
	}
	if len(st.Keys) != knownIssueStateKeep {
		t.Fatalf("应保留最近 %d 个 key，得 %d", knownIssueStateKeep, len(st.Keys))
	}
	if st.Keys[0] != "k003" || st.Keys[len(st.Keys)-1] != fmt.Sprintf("k%03d", total-1) {
		t.Fatalf("应淘汰最旧 key 并保留最新，得首 %s 末 %s", st.Keys[0], st.Keys[len(st.Keys)-1])
	}
}

func knownIssueTempData(t *testing.T) string {
	t.Helper()
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	return data
}

// TestExtractQueryTokens 提词：停用词过滤、大小写去重、长度降序、≤5 截断；
// 连续中文按 3 字窗取样（长段中段窗必须进词表）。
func TestExtractQueryTokens(t *testing.T) {
	tokens := extractQueryTokens(`String to replace not found in file. 失败，错误，命令 e.name E.NAME string STRING`)
	want := []string{"replace", "string", "e.name"} // 同长保持生成序（string 先于 e.name）
	if len(tokens) != len(want) {
		t.Fatalf("提词期望 %v，得 %v", want, tokens)
	}
	for i := range want {
		if tokens[i] != want[i] {
			t.Fatalf("提词期望 %v，得 %v", want, tokens)
		}
	}
	many := extractQueryTokens("alpha1 alpha2 alpha3 alpha4 alpha5 alpha6")
	if len(many) != knownIssueTokenLimit {
		t.Fatalf("提词应截断到 %d 个，得 %v", knownIssueTokenLimit, many)
	}
	han := extractQueryTokens("输出出现字节级切分导致逐段解码异常")
	for _, w := range []string{"字节级", "节级切"} {
		found := false
		for _, tok := range han {
			if tok == w {
				found = true
			}
		}
		if !found {
			t.Fatalf("中文长段应生成中段 3 字窗 %q，得 %v", w, han)
		}
	}
	if len(han) > knownIssueTokenLimit {
		t.Fatalf("中文提词应 ≤%d 个，得 %v", knownIssueTokenLimit, han)
	}
}

// TestKnownIssueWontfixInjected 命中 wontfix：注入含 #ref 与「处置=不处理」。
// 同一错误同时命中普通 lesson 时后者也不注入（普通教训一律静默）。
func TestKnownIssueWontfixInjected(t *testing.T) {
	data := knownIssueTempData(t)
	seedKnownIssueLesson(t, data, "1", "String to replace not found in file", "", store.TagWontfix)
	seedKnownIssueLesson(t, data, "2", "String replace 普通教训", "", "")
	ctx := runKnownIssue(t, []string{"--data", data}, knownIssuePayloadJSON("Edit", failureEditErr))
	if !strings.Contains(ctx, "#1") {
		t.Fatalf("应命中 wontfix 条目 #1，得 %q", ctx)
	}
	if !strings.Contains(ctx, "处置=不处理") {
		t.Fatalf("注入应含「处置=不处理」，得 %q", ctx)
	}
	if strings.Contains(ctx, "#2") {
		t.Fatalf("普通 lesson 不应注入，得 %q", ctx)
	}
	if n := len([]rune(ctx)); n > knownIssueContextMax {
		t.Fatalf("注入文案应 ≤%d 字符，得 %d: %q", knownIssueContextMax, n, ctx)
	}
}

// TestKnownIssuePlainLessonSilent 命中普通 lesson：零输出（不自动注入普通教训）。
func TestKnownIssuePlainLessonSilent(t *testing.T) {
	data := knownIssueTempData(t)
	seedKnownIssueLesson(t, data, "7", "SQL no such column: e.name", "", "")
	ctx := runKnownIssue(t, []string{"--data", data}, knownIssuePayloadJSON("Bash", "sql: no such column: e.name"))
	if ctx != "" {
		t.Fatalf("普通 lesson 命中应零输出，得 %q", ctx)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(data), knownIssueStateFile)); !os.IsNotExist(err) {
		t.Fatalf("零输出不应写去重状态（stat err=%v）", err)
	}
}

// TestKnownIssueHanBodyMatch 连续中文错误文本：3 字窗命中根因段
// （general#622 样式）；长段中段窗（字节级/节级切）必须参与命中计数。
func TestKnownIssueHanBodyMatch(t *testing.T) {
	data := knownIssueTempData(t)
	seedKnownIssueLessonBody(t, data, "622",
		"流式中文偶发 3 个连续 U+FFFD = 一个 3 字节汉字被字节级切分逐段解码（社区同款 bug 的精确签名）",
		"", store.TagWontfix,
		"某层对 UTF-8 字节流按 chunk 独立解码（TextDecoder 无 stream:true 或 from_utf8_lossy），字节级切分导致逐段解码异常",
		"客户端流式解码必须 TextDecoder(stream:true)")
	ctx := runKnownIssue(t, []string{"--data", data}, knownIssuePayloadJSON("Bash", "输出出现字节级切分导致逐段解码异常"))
	if !strings.Contains(ctx, "#622") || !strings.Contains(ctx, "处置=不处理") {
		t.Fatalf("中文长段应命中 #622 并注入处置，得 %q", ctx)
	}
}

// TestKnownIssueBodyOnlyMatch 特征词只在正文（Title/Summary/Aliases 不含）：
// 必须发现并注入（entry_fts 不索引正文，验证 wontfix 枚举补正文面候选）。
func TestKnownIssueBodyOnlyMatch(t *testing.T) {
	data := knownIssueTempData(t)
	seedKnownIssueLessonBody(t, data, "777",
		"流式中文解码偶发替换符", "", store.TagWontfix,
		"客户端 TextDecoder 未开 stream:true，多字节汉字被字节级切分后逐段解码异常",
		"改用 TextDecoder(stream:true) 或 from_utf8_lossy 整段解码")
	ctx := runKnownIssue(t, []string{"--data", data}, knownIssuePayloadJSON("Bash", "TextDecoder 报错 invalid utf-8"))
	if !strings.Contains(ctx, "#777") || !strings.Contains(ctx, "处置=不处理") {
		t.Fatalf("正文特征词 TextDecoder 应命中 #777，得 %q", ctx)
	}
}

// TestKnownIssueNoHitSilent 无命中：零输出。
func TestKnownIssueNoHitSilent(t *testing.T) {
	data := knownIssueTempData(t)
	if ctx := runKnownIssue(t, []string{"--data", data}, knownIssuePayloadJSON("Bash", "kubernetes admission webhook denied the request")); ctx != "" {
		t.Fatalf("无命中应零输出，得 %q", ctx)
	}
}

// TestKnownIssueDedup 同一 payload（同 session+tool+error）第二次零输出；
// 状态文件落 --data 的父目录（数据根口径）。
func TestKnownIssueDedup(t *testing.T) {
	data := knownIssueTempData(t)
	seedKnownIssueLesson(t, data, "1", "String to replace not found in file", "", store.TagWontfix)
	payload := knownIssuePayloadJSON("Edit", failureEditErr)
	if ctx := runKnownIssue(t, []string{"--data", data}, payload); ctx == "" {
		t.Fatal("首次应注入")
	}
	statePath := filepath.Join(filepath.Dir(data), knownIssueStateFile)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("去重状态应落数据根 %s: %v", statePath, err)
	}
	var st knownIssueState
	if err := json.Unmarshal(raw, &st); err != nil || len(st.Keys) != 1 {
		t.Fatalf("状态文件形态不符: %q err=%v", raw, err)
	}
	if ctx := runKnownIssue(t, []string{"--data", data}, payload); ctx != "" {
		t.Fatalf("同 payload 第二次应零输出（去重），得 %q", ctx)
	}
}

// TestKnownIssueNonFailureEvent 成功事件：源内事件门零输出且不写状态文件。
func TestKnownIssueNonFailureEvent(t *testing.T) {
	data := knownIssueTempData(t)
	seedKnownIssueLesson(t, data, "1", "String to replace not found in file", "", store.TagWontfix)
	payload := `{"hook_event_name":"PostToolUse","session_id":"sess-known","tool_name":"Edit","tool_input":{"command":"go build"},"tool_response":"ok"}`
	if ctx := runKnownIssue(t, []string{"--data", data}, payload); ctx != "" {
		t.Fatalf("非失败事件应零输出，得 %q", ctx)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(data), knownIssueStateFile)); !os.IsNotExist(err) {
		t.Fatalf("非失败事件不应写状态文件（stat err=%v）", err)
	}
}
