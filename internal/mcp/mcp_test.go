package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

func seedStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seed := []store.Payload{
		{Kind: store.KindLesson, Shard: "experiment", Ref: "1", Title: "示例条目一", HitCount: 2,
			Body: "1 | 08-24 | 示例条目一 | 根因`x`\"y\" | 模式🚀 \\| pipe"},
		{Kind: store.KindLesson, Shard: "toolchain", Ref: "2", Title: "MSYS 路径改写与正则语义冲突", HitCount: 1,
			Body: "2 | 08-25 | MSYS 路径改写与正则语义冲突 | 根因 | 模式"},
		{Kind: store.KindKnowledge, Shard: "示例领域", Ref: "kb-示例", Title: "示例条目二",
			Summary: "示例摘要", Aliases: "demo, 示例别名, sample", HitCount: 0,
			Body: "# 示例条目二\n\naliases: demo, 示例别名, sample\n"},
	}
	for i, p := range seed {
		op, _, err := s.PutEntry(p)
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	return s
}

// runFeed 喂 ndjson 输入并断言 Serve 正常退出（EOF 路径），返回响应行与日志。
func runFeed(t *testing.T, s *store.Store, input string) ([]string, string) {
	t.Helper()
	var out, logbuf bytes.Buffer
	if err := New(s, "0.2.0-test").Serve(strings.NewReader(input), &out, &logbuf); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(out.String(), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines, logbuf.String()
}

// decode 解析单条响应为通用 map。
func decode(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("响应行非法 JSON %q: %v", line, err)
	}
	return m
}

func result(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	r, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺 result 对象: %v", m)
	}
	return r
}

func toolText(t *testing.T, m map[string]any) (string, bool) {
	t.Helper()
	r := result(t, m)
	content, ok := r["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("tools/call 响应缺 content: %v", m)
	}
	block, _ := content[0].(map[string]any)
	text, _ := block["text"].(string)
	isErr, _ := r["isError"].(bool)
	return text, isErr
}

func TestHandshakeAndToolsCall(t *testing.T) {
	s := seedStore(t)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"MSYS"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"knowledge_query","arguments":{"query":"示例","full":true}}}`,
	}, "\n") + "\n"
	lines, logs := runFeed(t, s, input)

	// notifications/initialized 无响应：5 条请求只出 4 条响应。
	if len(lines) != 4 {
		t.Fatalf("期望 4 条响应（通知无响应），实得 %d: %v", len(lines), lines)
	}

	// initialize：协议版本回显 + serverInfo。
	init := decode(t, lines[0])
	if init["id"] != float64(1) {
		t.Fatalf("initialize 响应 id 异常: %v", init)
	}
	ires := result(t, init)
	if ires["protocolVersion"] != "2025-06-18" {
		t.Errorf("protocolVersion 未回显客户端版本: %v", ires["protocolVersion"])
	}
	if info, _ := ires["serverInfo"].(map[string]any); info == nil || info["name"] != "zb" || info["version"] != "0.2.0-test" {
		t.Errorf("serverInfo 异常: %v", ires["serverInfo"])
	}
	if caps, _ := ires["capabilities"].(map[string]any); caps == nil || caps["tools"] == nil {
		t.Errorf("capabilities.tools 缺失: %v", ires["capabilities"])
	}

	// tools/list：十三工具（2026-11-18 +env_query；2026-11-28 +grep/glob；
	// 2026-12-01 +wait/log/batch；2026-12-03 +list_tags）+ schema 契约。
	list := result(t, decode(t, lines[1]))
	tools, _ := list["tools"].([]any)
	if len(tools) != 13 {
		t.Fatalf("tools/list 应为 13 工具，实得 %d", len(tools))
	}
	byName := map[string]map[string]any{}
	for _, tl := range tools {
		td, _ := tl.(map[string]any)
		byName[td["name"].(string)] = td
	}
	if _, ok := byName["list_tags"]; !ok {
		t.Errorf("tools/list 缺 list_tags: %v", byName)
	}
	lq := byName["lessons_query"]
	if lq == nil || !strings.Contains(lq["description"].(string), "处置=不处理") {
		t.Errorf("lessons_query 定义异常: %v", lq)
	}
	schema := lq["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if _, ok := props["query"].(map[string]any); !ok || props["query"].(map[string]any)["type"] != "string" {
		t.Errorf("lessons_query query 属性异常: %v", props["query"])
	}
	reqd, _ := schema["required"].([]any)
	if len(reqd) != 1 || reqd[0] != "query" {
		t.Errorf("lessons_query required 异常: %v", schema["required"])
	}
	kq := byName["knowledge_query"]
	kschema := kq["inputSchema"].(map[string]any)
	kprops := kschema["properties"].(map[string]any)
	if kprops["full"].(map[string]any)["type"] != "boolean" {
		t.Errorf("knowledge_query full 属性应为 boolean: %v", kprops["full"])
	}

	// lessons_query 命中：条目行原样（含 根因/正确模式 字段）。
	lt, isErr := toolText(t, decode(t, lines[2]))
	if isErr {
		t.Fatalf("lessons_query 不应 isError: %s", lt)
	}
	if !strings.Contains(lt, "共 1 条命中") || !strings.Contains(lt, "MSYS 路径改写与正则语义冲突") ||
		!strings.Contains(lt, "[1][toolchain]") {
		t.Errorf("lessons_query 命中文本异常:\n%s", lt)
	}
	// T5 渲染契约：行形态 "[1][toolchain] #<handle> 08-25 | …"，无裸数字编号前缀。
	var lessonLine string
	for _, l := range strings.Split(lt, "\n") {
		if strings.HasPrefix(l, "[1][toolchain] ") {
			lessonLine = l
			break
		}
	}
	if !strings.HasPrefix(lessonLine, "[1][toolchain] #") ||
		strings.Contains(lessonLine, "[1][toolchain] 2 | ") {
		t.Errorf("lessons 行应前置 #handle 且剥离数字编号: %q", lessonLine)
	}

	// knowledge_query 命中（中文 2 rune → LIKE）：摘要+别名+全文。
	kt, isErr := toolText(t, decode(t, lines[3]))
	if isErr {
		t.Fatalf("knowledge_query 不应 isError: %s", kt)
	}
	if !strings.Contains(kt, "示例条目二") || !strings.Contains(kt, "别名: demo") ||
		!strings.Contains(kt, "---- 全文 ----") || !strings.Contains(kt, "# 示例条目二") {
		t.Errorf("knowledge_query full 文本异常:\n%s", kt)
	}
	if strings.Contains(logs, "畸形") {
		t.Errorf("正常序列不应出现畸形日志: %s", logs)
	}
}

func TestMalformedLineSkippedAndUnknownMethod(t *testing.T) {
	s := seedStore(t)
	input := strings.Join([]string{
		"not-json{",
		`{"jsonrpc":"2.0","id":7,"method":"bogus/method"}`,
		`{"jsonrpc":"2.0","id":8,"method":"ping"}`,
	}, "\n") + "\n"
	lines, logs := runFeed(t, s, input)
	if len(lines) != 2 {
		t.Fatalf("畸形行跳过后应有 2 条响应，实得 %d: %v", len(lines), lines)
	}
	if !strings.Contains(logs, "畸形") {
		t.Errorf("畸形行应写 stderr 日志:\n%s", logs)
	}
	errResp := decode(t, lines[0])
	rpcErr, _ := errResp["error"].(map[string]any)
	if rpcErr == nil || rpcErr["code"] != float64(CodeMethodNotFound) {
		t.Errorf("未知方法应回 -32601: %v", errResp)
	}
	ping := decode(t, lines[1])
	if _, ok := ping["result"]; !ok {
		t.Errorf("ping 应回 result {}: %v", ping)
	}
}

func TestLastLineWithoutNewline(t *testing.T) {
	s := seedStore(t)
	// 无末尾换行：EOF 残行也必须被处理且正常退出。
	lines, _ := runFeed(t, s, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if len(lines) != 1 {
		t.Fatalf("残行未处理: %v", lines)
	}
}

func TestNoHitSuggestion(t *testing.T) {
	s := seedStore(t)
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"绝不存在的词组"}}}` + "\n"
	lines, _ := runFeed(t, s, input)
	text, isErr := toolText(t, decode(t, lines[0]))
	if isErr {
		t.Fatalf("无命中不是 isError: %s", text)
	}
	if !strings.Contains(text, "无命中") || !strings.Contains(text, "建议") {
		t.Errorf("无命中应带建议:\n%s", text)
	}
}

// TestLessonsQueryMultiTokenAndHandle：多词 AND（不要求连续）与 #handle
// 精确寻址在 MCP 面可用；lesson 句柄查 knowledge 必须 kind 隔离为无命中。
func TestLessonsQueryMultiTokenAndHandle(t *testing.T) {
	s := seedStore(t)
	m, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	es, err := s.ListShard("experiment")
	if err != nil || len(es) != 1 {
		t.Fatalf("experiment 应 1 条: n=%d err=%v", len(es), err)
	}
	h := m[es[0].EntryID]
	call := func(name, args string) (string, bool) {
		lines, _ := runFeed(t, s, reqLine(1, name, args))
		return toolText(t, decode(t, lines[0]))
	}
	text, isErr := call("lessons_query", `{"query":"示例 一"}`)
	if isErr || !strings.Contains(text, "共 1 条命中") ||
		!strings.Contains(text, "08-24 | 示例条目一") {
		t.Errorf("多词 AND 应命中 lesson #1: isErr=%v\n%s", isErr, text)
	}
	text, isErr = call("lessons_query", `{"query":"#`+h+`"}`)
	if isErr || !strings.Contains(text, "#"+h) || !strings.Contains(text, "08-24") {
		t.Errorf("#handle 应命中 lesson #1: isErr=%v\n%s", isErr, text)
	}
	text, isErr = call("knowledge_query", `{"query":"#`+h+`"}`)
	if isErr || !strings.Contains(text, "无命中") {
		t.Errorf("lesson 句柄查 knowledge 应 kind 隔离为无命中: isErr=%v\n%s", isErr, text)
	}
	text, isErr = call("lessons_query", `{"query":"示例 不存在词"}`)
	if isErr || !strings.Contains(text, "无命中") || !strings.Contains(text, "AND") {
		t.Errorf("多词含不存在词应无命中且提示 AND 语义: isErr=%v\n%s", isErr, text)
	}
}

func TestProfileFilter(t *testing.T) {
	s := seedStore(t)
	// "示例" 命中 lesson#1（shard=experiment）：profile=experiment 保留，profile=cpp 过滤为空。
	keep := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"示例","profile":"experiment"}}}` + "\n"
	lines, _ := runFeed(t, s, keep)
	text, _ := toolText(t, decode(t, lines[0]))
	if !strings.Contains(text, "[1][experiment] #") ||
		!strings.Contains(text, "08-24 | 示例条目一") ||
		strings.Contains(text, "[1][experiment] 1 | ") {
		t.Errorf("profile=experiment 应保留条目（行形态 #handle 去编号）:\n%s", text)
	}
	drop := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"示例","profile":"cpp"}}}` + "\n"
	lines, _ = runFeed(t, s, drop)
	text, _ = toolText(t, decode(t, lines[0]))
	if !strings.Contains(text, "无命中") || !strings.Contains(text, "profile=cpp") {
		t.Errorf("profile=cpp 过滤后应无命中:\n%s", text)
	}
}

func TestMissingQueryIsError(t *testing.T) {
	s := seedStore(t)
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lessons_query","arguments":{"profile":"cpp"}}}` + "\n"
	lines, _ := runFeed(t, s, input)
	text, isErr := toolText(t, decode(t, lines[0]))
	if !isErr || !strings.Contains(text, "query 必填") {
		t.Errorf("缺 query 应 isError=true: isErr=%v text=%s", isErr, text)
	}
}

func TestUnknownTool(t *testing.T) {
	s := seedStore(t)
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope","arguments":{}}}` + "\n"
	lines, _ := runFeed(t, s, input)
	resp := decode(t, lines[0])
	rpcErr, _ := resp["error"].(map[string]any)
	if rpcErr == nil || rpcErr["code"] != float64(CodeInvalidParams) {
		t.Errorf("未知工具应回 -32602: %v", resp)
	}
}

func TestNotificationsProduceNoResponse(t *testing.T) {
	s := seedStore(t)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`,
		``,
	}, "\n") + "\n"
	lines, logs := runFeed(t, s, input)
	if len(lines) != 0 {
		t.Fatalf("通知不应产生响应: %v", lines)
	}
	if !strings.Contains(logs, "忽略通知: notifications/cancelled") {
		t.Errorf("非 initialized 通知应记日志:\n%s", logs)
	}
}

// TestOversizedLineDroppedKeepServe（O10）：超 4MiB 的行被丢弃+记日志，
// 不断连接、不 OOM，后续合法请求照常处理（残行无换行同样按超限裁决）。
func TestOversizedLineDroppedKeepServe(t *testing.T) {
	s := seedStore(t)
	huge := strings.Repeat("x", 4<<20+1) + "\n"
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	lines, logs := runFeed(t, s, huge+ping)
	if len(lines) != 1 {
		t.Fatalf("超长行丢弃后应仅剩 ping 1 条响应，实得 %d: %v", len(lines), lines)
	}
	if _, ok := decode(t, lines[0])["result"]; !ok {
		t.Errorf("ping 应回 result: %v", lines[0])
	}
	if !strings.Contains(logs, "超长") {
		t.Errorf("超长行应记日志:\n%s", logs)
	}
}

// TestLongLegalLineMultiChunk（O10 边界）：64KB 读缓冲下，>64KB 但 <4MiB
// 的合法 JSON 行（成员间空白填充）走 ReadSlice 多段 ErrBufferFull 累计
// 路径，仍被完整解析处理，不误判超长/畸形。
func TestLongLegalLineMultiChunk(t *testing.T) {
	s := seedStore(t)
	line := `{"jsonrpc":"2.0","id":7,` + strings.Repeat(" ", 200<<10) + `"method":"ping"}` + "\n"
	lines, logs := runFeed(t, s, line)
	if len(lines) != 1 {
		t.Fatalf("超缓冲区合法行应正常响应，实得 %d: %v", len(lines), lines)
	}
	if strings.Contains(logs, "超长") || strings.Contains(logs, "畸形") {
		t.Errorf("合法长行不应记超长/畸形日志:\n%s", logs)
	}
}

// TestPanicRecoveredKeepsServe：单行处理层 panic 收敛（P0：serve 常驻进程
// panic 冒顶=进程死=MCP 断连+HTTP UI 同死）。注入：nil store + lessons_query
// （query.Search→s.index 解引用 nil 必 panic，零生产钩子）。断言：回 -32603
// 合法 JSON-RPC 错误响应（id 回显）、stderr 记 panic 值+stack 摘要、后续行
// 照常处理；Serve 正常返回本身即证明 panic 未冒出测试进程。
func TestPanicRecoveredKeepsServe(t *testing.T) {
	s := New(nil, "test")
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"lessons_query","arguments":{"query":"boom"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"ping"}`,
	}, "\n") + "\n"
	var out, logbuf bytes.Buffer
	if err := s.Serve(strings.NewReader(input), &out, &logbuf); err != nil {
		t.Fatalf("Serve 不应因 handler panic 失败: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(out.String(), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("panic 收敛后应 2 条响应（错误响应+ping），实得 %d: %v", len(lines), lines)
	}
	resp := decode(t, lines[0])
	if resp["id"] != float64(9) {
		t.Errorf("panic 响应应回显原 id=9: %v", resp)
	}
	rpcErr, _ := resp["error"].(map[string]any)
	if rpcErr == nil || rpcErr["code"] != float64(CodeInternalError) || rpcErr["message"] != "internal error (recovered)" {
		t.Errorf("panic 应回 -32603 internal error (recovered): %v", resp)
	}
	if _, ok := decode(t, lines[1])["result"]; !ok {
		t.Errorf("panic 后续行应照常处理（ping→result）: %v", lines[1])
	}
	logs := logbuf.String()
	if !strings.Contains(logs, "panic 已收敛") || !strings.Contains(logs, "method=tools/call") {
		t.Errorf("stderr 应记 panic 日志（含 JSON-RPC 方法名）:\n%.512s", logs)
	}
	if !strings.Contains(logs, "goroutine") {
		t.Errorf("panic 日志应含 stack 摘要（runtime stack 固有 goroutine 头）:\n%.256s", logs)
	}
}

// TestInitializeInstructions：initialize 回协议字段 instructions（动态段含
// 运行时词表与计数）；空库计数为 0，ListTags 失败路径代码内 fail-open。
func TestInitializeInstructions(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	lines, _ := runFeed(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`+"\n")
	if len(lines) != 1 {
		t.Fatalf("响应行数=%d", len(lines))
	}
	ires := result(t, decode(t, lines[0]))
	ins, _ := ires["instructions"].(string)
	for _, want := range []string{
		"使用规则", "wontfix", "list_tags",
		"lessons 0 条 / knowledge 0 条 / env 0 条",
	} {
		if !strings.Contains(ins, want) {
			t.Errorf("instructions 缺 %q:\n%s", want, ins)
		}
	}
}

// TestListTagsTool：全量=内置词表数；kind=disposition 只回 wontfix；
// 未知 kind 返回空集且 ok=true（不报错）。
func TestListTagsTool(t *testing.T) {
	s := seedStore(t)
	all, err := s.ListTags()
	if err != nil {
		t.Fatal(err)
	}
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_tags","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_tags","arguments":{"kind":"disposition"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_tags","arguments":{"kind":"nope"}}}`,
	}, "\n") + "\n"
	lines, _ := runFeed(t, s, input)
	if len(lines) != 3 {
		t.Fatalf("响应行数=%d: %v", len(lines), lines)
	}
	type tagItem struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
		Kind string `json:"kind"`
	}
	type listOut struct {
		OK    bool      `json:"ok"`
		Count int       `json:"count"`
		Tags  []tagItem `json:"tags"`
	}
	decodeOut := func(i int) listOut {
		t.Helper()
		text, isErr := toolText(t, decode(t, lines[i]))
		if isErr {
			t.Fatalf("list_tags 不应 isError: %s", text)
		}
		var out listOut
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("list_tags 输出非法 JSON %q: %v", text, err)
		}
		return out
	}
	if out := decodeOut(0); !out.OK || out.Count != len(all) || len(out.Tags) != len(all) {
		t.Errorf("全量应 count=%d: %+v", len(all), out)
	}
	if out := decodeOut(1); !out.OK || out.Count != 1 || len(out.Tags) != 1 ||
		out.Tags[0].Slug != "wontfix" || out.Tags[0].Kind != "disposition" {
		t.Errorf("disposition 应只回 wontfix: %+v", out)
	}
	if out := decodeOut(2); !out.OK || out.Count != 0 || len(out.Tags) != 0 {
		t.Errorf("未知 kind 应空集 ok=true: %+v", out)
	}
}

// TestUsageErrorExamples：参数面错误（必填缺失/畸形 arguments）必须带
// 「正确调用示例」与 tool 名，AI 可照抄重试。
func TestUsageErrorExamples(t *testing.T) {
	s := seedStore(t)
	cases := []struct{ tool, args string }{
		{"lessons_query", `{}`},
		{"knowledge_query", `{"query":123}`},
		{"run_script", `{"lang":"python","code":123}`},
		{"lessons_submit", `{"shard":"general","summary":123}`},
	}
	pw, out, errCh := pipeServe(t, s)
	for i, c := range cases {
		if _, err := io.WriteString(pw, reqLine(i+1, c.tool, c.args)); err != nil {
			t.Fatalf("写请求 %s: %v", c.tool, err)
		}
	}
	// 先收齐全部响应再关 stdin：一次喂完立即 EOF 时，排队中的执行类请求会
	// 在 closing 置位后回 dropped 帧（生产客户端不会请求未回就关管道），
	// CI 慢机池排队变长必现（2026-12-04 run 47285586930）。
	byID := map[float64]map[string]any{}
	for len(byID) < len(cases) {
		select {
		case line := <-out.ch:
			if strings.TrimSpace(line) == "" {
				continue
			}
			m := decode(t, line)
			if id, ok := m["id"].(float64); ok {
				byID[id] = m
			}
		case err := <-errCh:
			t.Fatalf("Serve 提前退出: %v（已收 %d/%d）", err, len(byID), len(cases))
		case <-time.After(10 * time.Second):
			t.Fatalf("等待响应超时（已收 %d/%d）", len(byID), len(cases))
		}
	}
	_ = pw.Close()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("关 stdin 后 Serve 未退出（EOF 收尾卡死）")
	}
	for i, c := range cases {
		m := byID[float64(i+1)]
		if m == nil {
			t.Fatalf("%s 无响应", c.tool)
		}
		text, isErr := toolText(t, m)
		if !isErr || !strings.Contains(text, "正确调用示例") || !strings.Contains(text, "tool: "+c.tool) {
			t.Errorf("%s 参数错误缺行动化示例: isErr=%v text=%s", c.tool, isErr, text)
		}
	}
}

// ---- 混合并发池（改造 1）与查询 limit（改造 2）----

// lineChanWriter 把 stdout 完整行推入 channel：Serve 的内联与池 goroutine
// 写全部经 serveWriter 互斥串行化（Write 只在锁内被调），测试主 goroutine
// 按 id 逐行收取；EOF 放弃等待后的孤儿 goroutine 迟写仅入 channel（有容量
// 不阻塞），不触碰共享内存，与后续测试无 data race。
type lineChanWriter struct {
	ch  chan string
	buf []byte
}

func newLineChanWriter(n int) *lineChanWriter {
	return &lineChanWriter{ch: make(chan string, n)}
}

func (w *lineChanWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.ch <- string(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

// respID 提取响应行的 id（number id 解码为 float64）。
func respID(t *testing.T, line string) float64 {
	t.Helper()
	id, ok := decode(t, line)["id"].(float64)
	if !ok {
		t.Fatalf("响应行缺数字 id: %.120s", line)
	}
	return id
}

// pipeServe 起 pipe 驱动的 Serve goroutine，返回写入端、响应行 channel 与
// 退出 error channel（零真实环境：日志同走 channel，孤儿 goroutine 不碰
// bytes.Buffer）。
func pipeServe(t *testing.T, s *store.Store) (*io.PipeWriter, *lineChanWriter, <-chan error) {
	t.Helper()
	pr, pw := io.Pipe()
	out, logw := newLineChanWriter(32), newLineChanWriter(32)
	errCh := make(chan error, 1)
	go func() { errCh <- New(s, "test").Serve(pr, out, logw) }()
	return pw, out, errCh
}

// reqLine 构造一条 tools/call 请求行（%q 生成 JSON 字符串字面量，ASCII
// 内容下与 JSON 转义规则一致）。
func reqLine(id int, name, args string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`+"\n",
		id, name, args)
}

// TestPoolQueryNotBlocked：执行类工具入池后不再阻塞主循环——先发 2s 长脚本
// 再发查询，断言查询响应先于脚本响应到达（读两行按 id 区分）。
// pythonOK 前置（2026-11-11）：python 缺失机器上 run_script 秒败，脚本响应
// 抢在查询之前到达，时序断言 flake——同文件另两池测试均有此前置。
func TestPoolQueryNotBlocked(t *testing.T) {
	pythonOK(t)
	s := seedStore(t)
	pw, out, errCh := pipeServe(t, s)
	if _, err := pw.Write([]byte(reqLine(1, "run_script", `{"lang":"python","code":"import time; time.sleep(2)"}`))); err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Write([]byte(reqLine(2, "lessons_query", `{"query":"MSYS"}`))); err != nil {
		t.Fatal(err)
	}
	first, second := <-out.ch, <-out.ch
	if got := respID(t, first); got != 2 {
		t.Fatalf("查询响应应先于脚本响应到达（首行 id=2），实得 id=%v: %.120s", got, first)
	}
	if got := respID(t, second); got != 1 {
		t.Fatalf("第二行应为脚本响应（id=1），实得 id=%v", got)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// TestPoolConcurrencyCap：并发派 5 个长脚本，同时执行峰值恰为 3（上限既
// 生效也确实打满）。脚本启动/结束各写一个 ns 时间戳标记文件，测试侧对
// (start,+1)/(end,-1) 事件排序扫描峰值——不 sleep 真等，总耗时秒级。
func TestPoolConcurrencyCap(t *testing.T) {
	pythonOK(t)
	s := seedStore(t)
	mark := t.TempDir()
	pw, out, errCh := pipeServe(t, s)
	code := "import os, sys, time, pathlib\n" +
		"d = pathlib.Path(sys.argv[1])\n" +
		// 文件名附 pid：Windows 时钟 tick 粗（~ms），并发启动的 time_ns 会撞名覆盖
		`(d / ("s-%d-%d" % (time.time_ns(), os.getpid()))).write_text("x")` + "\n" +
		"time.sleep(0.8)\n" +
		`(d / ("e-%d-%d" % (time.time_ns(), os.getpid()))).write_text("x")` + "\n"
	args := fmt.Sprintf(`{"lang":"python","code":%q,"args":[%q],"timeout_ms":15000}`,
		code, filepath.ToSlash(mark))
	for i := 1; i <= 5; i++ {
		if _, err := pw.Write([]byte(reqLine(i, "run_script", args))); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		text, isErr := toolText(t, decode(t, <-out.ch))
		if isErr {
			t.Fatalf("脚本 %d 不应 isError: %s", i+1, text)
		}
		var o execOutcome
		if err := json.Unmarshal([]byte(text), &o); err != nil {
			t.Fatalf("脚本 %d 响应非 JSON: %v: %s", i+1, err, text)
		}
		if !o.OK {
			t.Fatalf("脚本 %d 执行失败: %+v", i+1, o)
		}
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}

	ents, err := os.ReadDir(mark)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 10 {
		t.Fatalf("标记文件应 10 个（5 start+5 end），实得 %d", len(ents))
	}
	var evs []struct {
		ts    int64
		delta int
	}
	for _, e := range ents {
		name := e.Name()
		if len(name) < 3 || (name[0] != 's' && name[0] != 'e') {
			t.Fatalf("标记文件名非法: %q", name)
		}
		// "s-<ns>-<pid>"：ns 段在首个 '-' 前（pid 段只为去重，不参与排序）。
		base := name[2:]
		if i := strings.IndexByte(base, '-'); i >= 0 {
			base = base[:i]
		}
		ts, err := strconv.ParseInt(base, 10, 64)
		if err != nil {
			t.Fatalf("标记时间戳非法 %q: %v", name, err)
		}
		d := -1
		if name[0] == 's' {
			d = 1
		}
		evs = append(evs, struct {
			ts    int64
			delta int
		}{ts, d})
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].ts < evs[j].ts })
	peak, cur := 0, 0
	for _, e := range evs {
		cur += e.delta
		if cur > peak {
			peak = cur
		}
	}
	if peak != 3 {
		t.Fatalf("同时执行峰值应恰为 3（池上限生效且打满），实得 %d", peak)
	}
}

// TestPoolPanicRecovered：池 goroutine panic 收敛——池边界超出 handleLine
// 的 defer 保护范围，池内必须自带 recover 回 -32603。注入：execDispatch
// 换成必 panic 实现（执行类工具无 nil store 之类天然 panic 源）。断言：
// -32603 帧（id 回显）、进程不崩（后续 ping 照常）。乱序合法：错误帧与
// ping 响应按 id 取，不按位置。
func TestPoolPanicRecovered(t *testing.T) {
	s := seedStore(t)
	srv := New(s, "test")
	srv.execDispatch = func(rpcRequest) rpcResponse { panic("boom-in-pool") }
	// 2026-11-11 closing 语义：EOF 置位后未获 sem 的池任务被 dropped（防孤儿），
	// 改 pipe 模式逐请求收响应再关 stdin——喂完即关会让 panic 任务被丢弃而非
	// 收敛出 -32603。logbuf 读放 Serve 返回后（wg 已收完，无并发写者）。
	pr, pw := io.Pipe()
	outw, logbuf := newLineChanWriter(32), new(bytes.Buffer)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(pr, outw, logbuf) }()
	if _, err := pw.Write([]byte(reqLine(11, "run_script", `{"lang":"python","code":"pass"}`))); err != nil {
		t.Fatal(err)
	}
	panicLine := <-outw.ch
	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","id":12,"method":"ping"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	pingLine := <-outw.ch
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve 不应因池内 panic 失败: %v", err)
	}
	lines := []string{panicLine, pingLine}
	logs := logbuf.String()
	if len(lines) != 2 {
		t.Fatalf("panic 收敛后应 2 条响应，实得 %d: %v", len(lines), lines)
	}
	byID := map[float64]string{}
	for _, l := range lines {
		byID[respID(t, l)] = l
	}
	if len(byID) != 2 {
		t.Fatalf("响应 id 应去重后恰 2 个: %v", lines)
	}
	resp := decode(t, byID[11])
	if rpcErr, _ := resp["error"].(map[string]any); rpcErr == nil || rpcErr["code"] != float64(CodeInternalError) {
		t.Errorf("池内 panic 应回 -32603: %v", resp)
	}
	if _, ok := decode(t, byID[12])["result"]; !ok {
		t.Errorf("panic 后续请求应照常处理（ping→result）: %v", byID[12])
	}
	if !strings.Contains(logs, "池内任务 panic 已收敛") {
		t.Errorf("stderr 应记池内 panic 日志:\n%.512s", logs)
	}
}

// TestEOFDrainBounded：stdin 关闭后有在飞长任务（脚本 sleep 8s，超 drain
// 上限）时，Serve 须在 execDrainWait 内返回——serve 绑定 ZCode 生命周期
// 不变量不被无限等待破坏；被放弃任务的子进程孤儿化自然跑完（2026-11-11
// 如实化：无 zb 侧超时约束，量级=并发上限 3，属可接受取舍，见 drainInFlight）。
func TestEOFDrainBounded(t *testing.T) {
	pythonOK(t)
	s := seedStore(t)
	pw, _, errCh := pipeServe(t, s)
	if _, err := pw.Write([]byte(reqLine(1, "run_script",
		`{"lang":"python","code":"import time; time.sleep(8)","timeout_ms":20000}`))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond) // 确保请求已入池（wg 已计数）
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 7*time.Second {
		t.Fatalf("EOF 后 Serve 应在 drain 上限内返回，实耗 %s", elapsed)
	}
}

// seedWideStore 造 25 条同构 lessons（title 等长且均含关键词，body 不入
// FTS 索引）：bm25 同分 → ORDER BY rank, rowid 退化为入库序，截断结果可
// 精确断言（前 N 条=A01..A0N）。
func seedWideStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for i := 1; i <= 25; i++ {
		p := store.Payload{
			Kind: store.KindLesson, Shard: "toolchain", Ref: strconv.Itoa(i),
			Title: fmt.Sprintf("MSYS 冲突 A%02d", i),
			Body:  fmt.Sprintf("%d | 08-25 | MSYS 冲突 A%02d | 根因 | 模式", i, i),
		}
		if op, _, err := s.PutEntry(p); err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	return s
}

// countEntryLines 统计输出中的条目行数（"[N][shard]" 形态，头部/提示行
// 不以 "[" 开头不计入）。
func countEntryLines(t *testing.T, text string) int {
	t.Helper()
	n := 0
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "[") {
			n++
		}
	}
	return n
}

// TestClampLimit：缺省/负值回默认 20，超上限钳到 100，界内原样。
func TestClampLimit(t *testing.T) {
	cases := []struct {
		in, want int
	}{{0, 20}, {-3, 20}, {1, 1}, {20, 20}, {99, 99}, {100, 100}, {101, 100}, {500, 100}}
	for _, c := range cases {
		if got := clampLimit(c.in); got != c.want {
			t.Errorf("clampLimit(%d)=%d, want %d", c.in, got, c.want)
		}
	}
}

// TestQueryLimitNarrowByteIdentical：窄查询（命中 ≤limit）带/不带 limit 输出
// 逐字节一致——向后兼容硬约束（存量调用方不带参数行为不变）。
func TestQueryLimitNarrowByteIdentical(t *testing.T) {
	s := seedStore(t)
	lesson := func(args string) string {
		lines, _ := runFeed(t, s, reqLine(1, "lessons_query", args))
		text, isErr := toolText(t, decode(t, lines[0]))
		if isErr {
			t.Fatalf("不应 isError: %s", text)
		}
		return text
	}
	if a, b := lesson(`{"query":"示例"}`), lesson(`{"query":"示例","limit":20}`); a != b {
		t.Fatalf("lessons 窄查询带/不带 limit 输出应逐字节一致:\n--- 不带 ---\n%s\n--- limit=20 ---\n%s", a, b)
	}
	if c, d := lesson(`{"query":"示例","profile":"experiment"}`), lesson(`{"query":"示例","profile":"experiment","limit":20}`); c != d {
		t.Fatalf("profile 窄查询带/不带 limit 输出应逐字节一致:\n%s\n---\n%s", c, d)
	}
	knowledge := func(args string) string {
		lines, _ := runFeed(t, s, reqLine(1, "knowledge_query", args))
		text, isErr := toolText(t, decode(t, lines[0]))
		if isErr {
			t.Fatalf("不应 isError: %s", text)
		}
		return text
	}
	if a, b := knowledge(`{"query":"示例"}`), knowledge(`{"query":"示例","limit":20}`); a != b {
		t.Fatalf("knowledge 窄查询带/不带 limit 输出应逐字节一致:\n%s\n---\n%s", a, b)
	}
}

// TestQueryLimitWideTruncates：宽查询（25 命中）默认恰 20 条+提示行；
// FTS limit=5 → 5 条；LIKE 路径（2 rune，无 bm25）维持 id 序取前 5；
// limit=500 钳到 100（25≤100 全量无提示行）。25 条同分下 rank 退化为
// rowid 序，前 20 条即 A01..A20——同时验证 FTS join SQL 排序路径真实生效。
func TestQueryLimitWideTruncates(t *testing.T) {
	s := seedWideStore(t)
	call := func(args string) string {
		lines, _ := runFeed(t, s, reqLine(1, "lessons_query", args))
		text, isErr := toolText(t, decode(t, lines[0]))
		if isErr {
			t.Fatalf("不应 isError: %s", text)
		}
		return text
	}
	def := call(`{"query":"MSYS"}`)
	if n := countEntryLines(t, def); n != 20 {
		t.Fatalf("默认 limit 应恰 20 条，实得 %d:\n%s", n, def)
	}
	if !strings.Contains(def, "共 25 条命中") || !strings.Contains(def, "已按相关性取前 20 条") {
		t.Errorf("宽查询应带命中总数与提示行:\n%s", def)
	}
	if strings.Contains(def, "A21") {
		t.Errorf("截断后不应出现第 21 条:\n%s", def)
	}
	for i := 1; i <= 20; i++ {
		if !strings.Contains(def, fmt.Sprintf("A%02d", i)) {
			t.Errorf("同分 rank 应退化 rowid 序，缺 A%02d:\n%s", i, def)
		}
	}

	five := call(`{"query":"MSYS","limit":5}`)
	if n := countEntryLines(t, five); n != 5 {
		t.Fatalf("FTS limit=5 应恰 5 条，实得 %d:\n%s", n, five)
	}
	if !strings.Contains(five, "已按相关性取前 5 条") {
		t.Errorf("limit=5 应带提示行:\n%s", five)
	}

	like := call(`{"query":"MS","limit":5}`)
	if n := countEntryLines(t, like); n != 5 {
		t.Fatalf("LIKE 路径 limit=5 应恰 5 条，实得 %d:\n%s", n, like)
	}
	if !strings.Contains(like, "共 25 条命中") || !strings.Contains(like, "已按相关性取前 5 条") {
		t.Errorf("LIKE 宽查询应带提示行:\n%s", like)
	}

	clamped := call(`{"query":"MSYS","limit":500}`)
	if n := countEntryLines(t, clamped); n != 25 {
		t.Fatalf("limit=500 应钳 100 全量 25 条，实得 %d", n)
	}
	if strings.Contains(clamped, "提示：") {
		t.Errorf("25≤100 不应截断:\n%s", clamped)
	}
}

// seedShardWideStore 造同词命中 lessons：nGeneral 条 shard=general（ref 前缀
// A）+ nToolchain 条 shard=toolchain（ref 前缀 B）。2 rune 词走 LIKE 路径时
// SearchLikeTop 按 id 序取窗口——入库序 general 全部先于 toolchain，窗口
// 归属完全确定（FTS bm25 同分依赖等长 title，此处长度不齐故窗口场景不用）。
func seedShardWideStore(t *testing.T, nGeneral, nToolchain int) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	add := func(shard, ref string) {
		p := store.Payload{
			Kind: store.KindLesson, Shard: shard, Ref: ref,
			Title: "MSYS 冲突 " + ref,
			Body:  ref + " | 08-25 | MSYS 冲突 | 根因 | 模式",
		}
		if op, _, err := s.PutEntry(p); err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %s/%s: op=%s err=%v", shard, ref, op, err)
		}
	}
	for i := 1; i <= nGeneral; i++ {
		add("general", fmt.Sprintf("A%02d", i))
	}
	for i := 1; i <= nToolchain; i++ {
		add("toolchain", fmt.Sprintf("B%02d", i))
	}
	return s
}

// TestProfileWideHitNotSwallowed：profile+宽命中不吞结果（2026-11-11 修复）。
// 修复前：total>limit 时在全库 top-limit 内截断后再过滤，分片条目不在窗口
// 内即整体吞成「无命中」——profile=toolchain&limit=1 下 top-1 是 general，
// 该 profile 明明 2 条命中却输出无命中。fixture：general 25+toolchain 2。
func TestProfileWideHitNotSwallowed(t *testing.T) {
	s := seedShardWideStore(t, 25, 2)
	call := func(args string) string {
		lines, _ := runFeed(t, s, reqLine(1, "lessons_query", args))
		text, isErr := toolText(t, decode(t, lines[0]))
		if isErr {
			t.Fatalf("不应 isError: %s", text)
		}
		return text
	}
	// 宽+profile 路径：全库窗口（100）内截断再过滤 → 2 条 toolchain 取前 1，
	// 头部/提示行报窗口口径（过滤后 2 条）。
	tc := call(`{"query":"MSYS","profile":"toolchain","limit":1}`)
	if n := countEntryLines(t, tc); n != 1 {
		t.Fatalf("toolchain&limit=1 应输出 1 条，实得 %d:\n%s", n, tc)
	}
	if !strings.Contains(tc, "B01") || strings.Contains(tc, "A0") {
		t.Errorf("应输出 toolchain 条目（B 前缀）而非 general:\n%s", tc)
	}
	if !strings.Contains(tc, "该 profile 过滤后 2 条命中") || !strings.Contains(tc, "取前 1 条") {
		t.Errorf("应带窗口口径头部与提示行:\n%s", tc)
	}
	if strings.Contains(tc, "无命中") {
		t.Errorf("宽+profile 过滤后非空，不得报无命中:\n%s", tc)
	}
	// 窄路径回归：profile=toolchain 默认 limit（total=2≤20）原样 2 条无提示。
	tcNarrow := call(`{"query":"MSYS","profile":"toolchain"}`)
	if n := countEntryLines(t, tcNarrow); n != 2 {
		t.Fatalf("toolchain 窄路径应 2 条，实得 %d:\n%s", n, tcNarrow)
	}
	if strings.Contains(tcNarrow, "提示：") {
		t.Errorf("窄路径不应有截断提示:\n%s", tcNarrow)
	}
	// profile=general 默认 limit：25>20 → 20 条 general+如实提示。
	gen := call(`{"query":"MSYS","profile":"general"}`)
	if n := countEntryLines(t, gen); n != 20 {
		t.Fatalf("general 默认 limit 应 20 条，实得 %d:\n%s", n, gen)
	}
	if strings.Contains(gen, "B0") {
		t.Errorf("general profile 不应含 toolchain 条目:\n%s", gen)
	}
	if !strings.Contains(gen, "该 profile 过滤后 25 条命中") || !strings.Contains(gen, "取前 20 条") {
		t.Errorf("应带窗口口径头部与提示行:\n%s", gen)
	}
}

// TestProfileWideWindowExhausted：宽+profile 且分片条目全部排在相关性窗口
// （前 maxQueryLimit=100）之外时，输出如实说明而非「无命中」（禁吞）。
// LIKE 路径（2 rune 词）id 序=入库序：general 100 条先入库，toolchain 2 条
// 必在窗口外——窗口归属完全确定。
func TestProfileWideWindowExhausted(t *testing.T) {
	s := seedShardWideStore(t, 100, 2)
	lines, _ := runFeed(t, s, reqLine(1, "lessons_query", `{"query":"MS","profile":"toolchain","limit":1}`))
	text, isErr := toolText(t, decode(t, lines[0]))
	if isErr {
		t.Fatalf("不应 isError: %s", text)
	}
	if n := countEntryLines(t, text); n != 0 {
		t.Fatalf("窗口外应 0 条目，实得 %d:\n%s", n, text)
	}
	if !strings.Contains(text, "该 profile 过滤后 0 条") || !strings.Contains(text, "全库共 2 条命中") {
		t.Errorf("应如实说明窗口吞尽而非报无命中:\n%s", text)
	}
	if strings.Contains(text, "无命中") {
		t.Errorf("不得报「无命中」（有命中但被窗口截断）:\n%s", text)
	}
}

// TestPoolClosingDropsQueued：EOF 置位 closing 后，排队任务获 sem 不再
// spawn 子进程（2026-11-11 修复：修复前会在进程退出前孤儿化新子进程），
// 直接回 dropped 错误帧（code -32000）。先发 3 个慢脚本占满池（各写标记
// 文件），第 4 个排队后立即 EOF——断言 id=4 dropped、id=1..3 正常、标记
// 文件恰 3 个（无排队任务的 spawn 产物）。
func TestPoolClosingDropsQueued(t *testing.T) {
	pythonOK(t)
	s := seedStore(t)
	mark := t.TempDir()
	pw, out, errCh := pipeServe(t, s)
	code := "import sys, pathlib, time\n" +
		`(pathlib.Path(sys.argv[1]) / ("mark-" + sys.argv[2])).write_text("x")` + "\n" +
		"time.sleep(1.2)\n"
	mk := func(i int) string {
		return fmt.Sprintf(`{"lang":"python","code":%q,"args":[%q,%q],"timeout_ms":10000}`,
			code, filepath.ToSlash(mark), strconv.Itoa(i))
	}
	for i := 1; i <= 3; i++ {
		if _, err := pw.Write([]byte(reqLine(i, "run_script", mk(i)))); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond) // 任务 1-3 已获 sem（池满），4 将在 sem 上排队
	if _, err := pw.Write([]byte(reqLine(4, "run_script", mk(4)))); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil { // EOF：closing 置位
		t.Fatal(err)
	}
	byID := map[int]string{}
	for i := 0; i < 4; i++ {
		line := <-out.ch
		byID[int(respID(t, line))] = line
	}
	drop, ok := byID[4]
	if !ok {
		t.Fatalf("缺 id=4 响应: %v", byID)
	}
	rpcErr, _ := decode(t, drop)["error"].(map[string]any)
	if rpcErr == nil || rpcErr["code"] != float64(codeServerBusy) || rpcErr["message"] != "server shutting down, request dropped" {
		t.Errorf("id=4 应回 dropped 错误帧（code -32000）: %v", rpcErr)
	}
	for i := 1; i <= 3; i++ {
		text, isErr := toolText(t, decode(t, byID[i]))
		if isErr {
			t.Errorf("脚本 %d 不应 isError: %s", i, text)
		}
		var o execOutcome
		if err := json.Unmarshal([]byte(text), &o); err != nil || !o.OK {
			t.Errorf("脚本 %d 应正常执行: err=%v outcome=%+v", i, err, o)
		}
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	ents, err := os.ReadDir(mark)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 3 {
		t.Fatalf("标记文件应恰 3 个（排队任务不得 spawn），实得 %d", len(ents))
	}
	for _, e := range ents {
		if e.Name() == "mark-4" {
			t.Errorf("mark-4 不应存在：closing 后排队任务不 spawn 子进程")
		}
	}
}

// TestExecQueueFull：在飞执行类请求（含排队）达 maxExecQueue=32 后，第 33 个
// 不派发，主循环内联回 exec queue full（code -32000）。判定无竞态：inflight.Add
// 在主循环同步段执行，前 32 个派发完成才处理第 33 行；慢脚本（python 启动
// +0.2s sleep）保证窗口内无递减——33 行管道写入耗时（<100ms）远短于首个
// 任务完成时间（>500ms）。
func TestExecQueueFull(t *testing.T) {
	pythonOK(t)
	s := seedStore(t)
	pw, out, errCh := pipeServe(t, s)
	args := `{"lang":"python","code":"import time; time.sleep(0.2)","timeout_ms":10000}`
	for i := 1; i <= 33; i++ {
		if _, err := pw.Write([]byte(reqLine(i, "run_script", args))); err != nil {
			t.Fatal(err)
		}
	}
	// 2026-11-11 closing 语义：EOF 置位后未获 sem 的池任务被 dropped——先收
	// 满全部响应再关 stdin，喂完即关会让在飞任务全部 dropped 而非测出上限。
	var fullIDs, doneIDs []int
	for i := 0; i < 33; i++ {
		line := <-out.ch
		id := int(respID(t, line))
		if rpcErr, _ := decode(t, line)["error"].(map[string]any); rpcErr != nil {
			if rpcErr["code"] == float64(codeServerBusy) && rpcErr["message"] == "exec queue full" {
				fullIDs = append(fullIDs, id)
				continue
			}
			t.Fatalf("id=%d 意外错误帧: %v", id, rpcErr)
		}
		doneIDs = append(doneIDs, id)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if len(fullIDs) != 1 || fullIDs[0] != 33 {
		t.Fatalf("应恰 id=33 收 queue full，实得 %v（正常完成 %d 个）", fullIDs, len(doneIDs))
	}
	if len(doneIDs) != 32 {
		t.Fatalf("其余 32 个应正常完成，实得 %d", len(doneIDs))
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// TestLessonsTextTagsSuffix：条目行尾标签展示（2026-12-03 T1）——tags 非空
// 追加「 ｜tags: slug清单」；含 wontfix 追加「（处置=不处理）」；无 tags
// 条目行尾无标签段（历史输出逐字节兼容）。
func TestLessonsTextTagsSuffix(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seed := []store.Payload{
		{Kind: store.KindLesson, Shard: "cpp", Ref: "1", Title: "MSYS 已知问题",
			Body: "1 | 08-28 | MSYS 已知问题 | 上游缺陷 | 忽略重试", Tags: store.TagWontfix},
		{Kind: store.KindLesson, Shard: "toolchain", Ref: "2", Title: "MSYS 普通问题",
			Body: "2 | 08-28 | MSYS 普通问题 | 根因 | 模式", Tags: "cpp,toolchain"},
		{Kind: store.KindLesson, Shard: "general", Ref: "3", Title: "MSYS 无标签条目",
			Body: "3 | 08-28 | MSYS 无标签条目 | 根因 | 模式"},
	}
	for i, p := range seed {
		if op, _, err := s.PutEntry(p); err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	lines, _ := runFeed(t, s, reqLine(1, "lessons_query", `{"query":"MSYS","limit":10}`))
	text, isErr := toolText(t, decode(t, lines[0]))
	if isErr {
		t.Fatalf("不应 isError: %s", text)
	}
	var wontfixLine, normalLine, plainLine string
	for _, l := range strings.Split(text, "\n") {
		switch {
		case strings.Contains(l, "MSYS 已知问题"):
			wontfixLine = l
		case strings.Contains(l, "MSYS 普通问题"):
			normalLine = l
		case strings.Contains(l, "MSYS 无标签条目"):
			plainLine = l
		}
	}
	if !strings.Contains(wontfixLine, " ｜tags: wontfix（处置=不处理）") {
		t.Errorf("wontfix 条目行缺标签+处置语: %q\n全文:\n%s", wontfixLine, text)
	}
	if !strings.Contains(normalLine, " ｜tags: cpp,toolchain") || strings.Contains(normalLine, "处置=") {
		t.Errorf("普通标签条目行不符（应带标签、无处置语）: %q", normalLine)
	}
	if plainLine == "" || strings.Contains(plainLine, "｜tags:") {
		t.Errorf("无标签条目不应有标签段: %q", plainLine)
	}
}
