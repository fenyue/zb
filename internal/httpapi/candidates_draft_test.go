package httpapi

// candidates_draft_test.go：POST /api/candidates/{id}/draft 矩阵（v14 F2）：
// 无 key 400 中文提示；未带 token 401（withWriteToken 路径）；假 Anthropic
// server 全链 200（围栏剥除+三字段解析）；模型输出不可解析 502 截断原文；
// knowledge 候选 400。零真实环境（fake server，AGENTS 测试纪律）。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"zb/internal/ops"
	"zb/internal/store"
)

// draftFakeSrv 是可编程假 Messages API server：每次请求回 respText。
type draftFakeSrv struct {
	mu       sync.Mutex
	n        int
	respText string // 单 text 块内容（外包 content/stop_reason/usage 壳）
}

func (f *draftFakeSrv) start(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.n++
		text := f.respText
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// text 需 JSON 转义嵌壳。
		fmt.Fprintf(w, `{"content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":80,"output_tokens":25}}`, text)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (f *draftFakeSrv) setResp(s string) {
	f.mu.Lock()
	f.respText = s
	f.mu.Unlock()
}

// draftServer 起带 ops+candidate 的测试服务并灌入候选，返回
// （server, ops.Dirs）。baseURL/model 为空时不写 config（走缺省）。
func draftServer(t *testing.T, fakeBaseURL string) (*httptest.Server, ops.Dirs, int64) {
	t.Helper()
	root := t.TempDir()
	dirs := ops.NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	if fakeBaseURL != "" {
		cfg := ops.DefaultConfig()
		cfg.BaseURL = fakeBaseURL
		cfg.Model = "GLM-5.3"
		if err := ops.SaveConfig(dirs, cfg); err != nil {
			t.Fatal(err)
		}
	}
	s := seedStore(t)
	id := seedCandidate(t, s, "sig-draft", []string{"s1", "s2"})
	runner := ops.NewRunner(dirs, "")
	ts := httptest.NewServer(newTestAPITok(t, s,
		createTokenFile(t, testToken), WithOps(dirs, runner)).Handler())
	t.Cleanup(ts.Close)
	return ts, dirs, id
}

// TestDraftNoKey：无 key → 400 + 中文可操作提示（指路齿轮浮窗）。
func TestDraftNoKey(t *testing.T) {
	t.Parallel()
	ts, _, id := draftServer(t, "")
	code, m := doReq(t, http.MethodPost,
		fmt.Sprintf("%s/api/candidates/%d/draft", ts.URL, id), testToken, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("无 key code=%d 期望 400: %v", code, m)
	}
	msg, _ := m["error"].(string)
	if !strings.Contains(msg, "齿轮浮窗") || !strings.Contains(msg, "API 密钥") {
		t.Errorf("无 key 提示应指路齿轮浮窗: %q", msg)
	}
}

// TestDraftNoToken：未带 token → 401（withWriteToken 先行拦截）。
func TestDraftNoToken(t *testing.T) {
	t.Parallel()
	ts, _, id := draftServer(t, "")
	code, m := doReq(t, http.MethodPost,
		fmt.Sprintf("%s/api/candidates/%d/draft", ts.URL, id), "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("未带 token code=%d 期望 401: %v", code, m)
	}
}

// TestDraftFullChain：有 key + fake Anthropic（围栏 JSON 响应）→ 200 三字段。
func TestDraftFullChain(t *testing.T) {
	t.Parallel()
	fake := &draftFakeSrv{}
	fakeTS := fake.start(t)
	fake.setResp("```json\n{\"summary\":\"摘要\",\"root_cause\":\"根因\",\"fix\":\"模式\"}\n```")
	ts, dirs, id := draftServer(t, fakeTS.URL)
	if err := ops.SaveSecret(dirs, ops.Secret{APIKey: "sk-draft-test"}); err != nil {
		t.Fatal(err)
	}
	code, m := doReq(t, http.MethodPost,
		fmt.Sprintf("%s/api/candidates/%d/draft", ts.URL, id), testToken, nil)
	if code != http.StatusOK {
		t.Fatalf("draft code=%d 期望 200: %v", code, m)
	}
	if m["summary"] != "摘要" || m["root_cause"] != "根因" || m["fix"] != "模式" {
		t.Errorf("三字段解析异常: %v", m)
	}
	fake.mu.Lock()
	n := fake.n
	fake.mu.Unlock()
	if n != 1 {
		t.Errorf("fake server 请求数=%d 期望 1（单轮）", n)
	}
}

// TestDraftUnparsable：模型输出非 JSON → 502 且 error 含截断原文。
func TestDraftUnparsable(t *testing.T) {
	t.Parallel()
	fake := &draftFakeSrv{}
	fakeTS := fake.start(t)
	fake.setResp("这不是 JSON，只是普通文本输出。")
	ts, dirs, id := draftServer(t, fakeTS.URL)
	if err := ops.SaveSecret(dirs, ops.Secret{APIKey: "sk-draft-test"}); err != nil {
		t.Fatal(err)
	}
	code, m := doReq(t, http.MethodPost,
		fmt.Sprintf("%s/api/candidates/%d/draft", ts.URL, id), testToken, nil)
	if code != http.StatusBadGateway {
		t.Fatalf("code=%d 期望 502: %v", code, m)
	}
	msg, _ := m["error"].(string)
	if !strings.Contains(msg, "普通文本输出") {
		t.Errorf("502 应带截断原文: %q", msg)
	}
}

// TestDraftKnowledgeKind：knowledge 候选 → 400（已有入库材料）。
func TestDraftKnowledgeKind(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dirs := ops.NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	st := seedStore(t)
	dj, err := json.Marshal(store.CandidateDraft{
		Kind: "knowledge", Title: "t", Shard: "s", Summary: "sum", Body: "b",
		Representative: "r", Count: 1, FirstSeen: "2026-09-20", LastSeen: "2026-09-20",
	})
	if err != nil {
		t.Fatal(err)
	}
	kid, err := st.InsertCandidate(store.Candidate{
		SourceSession: "s1", Signature: "sig-k", Draft: string(dj), Created: "2026-09-20T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	runner := ops.NewRunner(dirs, "")
	kts := httptest.NewServer(newTestAPITok(t, st,
		createTokenFile(t, testToken), WithOps(dirs, runner)).Handler())
	t.Cleanup(kts.Close)
	code, m := doReq(t, http.MethodPost,
		fmt.Sprintf("%s/api/candidates/%d/draft", kts.URL, kid), testToken, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("knowledge code=%d 期望 400: %v", code, m)
	}
	msg, _ := m["error"].(string)
	if !strings.Contains(msg, "knowledge") {
		t.Errorf("提示应说明 knowledge 候选不适用: %q", msg)
	}
}

// TestDraftMessyOutput：解析容错矩阵钉现状契约（tester 补）——围栏后尾杂文
// 容错 200（LastIndex 剥壳连带尾文）；前导杂文/缺字段/空白字段 502 且
// error 含可归因子串，绝不静默产出残缺 200。注：前导杂文使围栏剥除不
// 生效（stripJSONFence 仅识别 ``` 前缀）属已知边界；若产品决定容错前导
// 杂文需改实现（如提取首尾大括号段），预期随之更新。
func TestDraftMessyOutput(t *testing.T) {
	t.Parallel()
	fake := &draftFakeSrv{}
	fakeTS := fake.start(t)
	ts, dirs, id := draftServer(t, fakeTS.URL)
	if err := ops.SaveSecret(dirs, ops.Secret{APIKey: "sk-draft-test"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, resp, wantSub string
		wantCode            int
	}{
		// 前导杂文：TrimSpace 后无 ``` 前缀 → 原样入 Unmarshal → 502
		//（已知边界：仅识别围栏前缀，前导自然语言不容错）。
		{"前导杂文+围栏",
			"好的，以下是起草结果：\n```json\n{\"summary\":\"s\",\"root_cause\":\"r\",\"fix\":\"f\"}\n```",
			"以下是起草结果", http.StatusBadGateway},
		// 尾杂文：LastIndex("```") 剥闭合围栏时连同其后杂文一并剥除 →
		// 容错成功 200（钉正确行为防回归，tester 实测纠偏）。
		{"围栏+尾杂文",
			"```json\n{\"summary\":\"s\",\"root_cause\":\"r\",\"fix\":\"f\"}\n```\n以上供参考，请酌情修改。",
			"", http.StatusOK},
		// 缺字段/空白字段：Unmarshal 成功但三字段校验拦截 → 502（draft.go:150-155）。
		{"缺 fix 字段", `{"summary":"s","root_cause":"r"}`, "三字段非空", http.StatusBadGateway},
		{"fix 空白串", `{"summary":"s","root_cause":"r","fix":"   "}`, "三字段非空", http.StatusBadGateway},
	}
	for _, c := range cases {
		fake.setResp(c.resp)
		code, m := doReq(t, http.MethodPost,
			fmt.Sprintf("%s/api/candidates/%d/draft", ts.URL, id), testToken, nil)
		if code != c.wantCode {
			t.Errorf("%s: code=%d 期望 %d: %v", c.name, code, c.wantCode, m)
			continue
		}
		if c.wantCode == http.StatusOK {
			if m["summary"] != "s" || m["root_cause"] != "r" || m["fix"] != "f" {
				t.Errorf("%s: 200 三字段解析异常: %v", c.name, m)
			}
			continue
		}
		msg, _ := m["error"].(string)
		if !strings.Contains(msg, c.wantSub) {
			t.Errorf("%s: 502 error 应含 %q: %q", c.name, c.wantSub, msg)
		}
	}
}

// TestStripJSONFence：围栏剥除容错（正反例）。
func TestStripJSONFence(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		// 标准 ```json 围栏（模型最常见输出）。
		{"```json\n{\"a\":1}\n```", `{"a":1}`},
		// 裸 ``` 围栏。
		{"```\n{\"a\":1}\n```", `{"a":1}`},
		// 无围栏原样（trim 空白）。
		{"  {\"a\":1}  ", `{"a":1}`},
		// 单行围栏。
		{"```json{\"a\":1}```", `{"a":1}`},
		// 围栏头带任意语言标注。
		{"```JSON\n{\"a\":2}\n```", `{"a":2}`},
		// 内容含反引号（尾围栏取 LastIndex 语义下仍正确剥壳）。
		{"```json\n{\"code\":\"x`y\"}\n```", "{\"code\":\"x`y\"}"},
		// 前导杂文反例（tester 补）：无 ``` 前缀原样返回——不从中间挖
		// JSON 部分解析（部分解析会让杂文形态静默产出残缺结果）。
		{"前文 {\"a\":1}", "前文 {\"a\":1}"},
	}
	for i, c := range cases {
		if got := stripJSONFence(c.in); got != c.want {
			t.Errorf("case %d: stripJSONFence(%q)=%q 期望 %q", i, c.in, got, c.want)
		}
	}
}
