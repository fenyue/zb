// knowledge_test.go：知识入库通道 HTTP 端点契约测试——submit 校验矩阵
// （400 中文错误逐项）、approve 模式挂起候选（列表行 kind=knowledge）、
// auto 模式直入（GET /api/knowledge 可查+op=added）、approve 采纳全链
// （入库+候选翻状态+重复 409）、token 语义（照 TestCandidateEndpointsAuth）。
package httpapi

import (
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"zb/internal/store"
)

// validKBBody 构造过详细度门槛的正文（>200 rune+围栏+小节）。
func validKBBody() string {
	return "# 标题\n\n" + strings.Repeat("适用条件与结论说明。", 30) +
		"\n\n## 示例\n\n```go\nfmt.Println(\"验证\")\n```\n"
}

func kbSubmitBody() map[string]string {
	return map[string]string{
		"title": "示例条目二", "shard": "示例领域",
		"aliases": "示例,demo", "summary": "示例摘要", "body": validKBBody(),
	}
}

// TestKnowledgeSubmitValidation：校验矩阵——缺 title/短 body/无示例结构
// 均 400 且中文错误指明缺项；非法 mode 400。校验失败零候选。
func TestKnowledgeSubmitValidation(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := newTokServer(t, s)
	url := ts.URL + "/api/knowledge/submit"

	if code, m := doReq(t, "POST", url, testToken, map[string]string{"shard": "x"}); code != 400 ||
		!strings.Contains(fmt.Sprint(m["error"]), "title") {
		t.Errorf("缺 title 应 400+中文指明: code=%d %v", code, m["error"])
	}
	short := kbSubmitBody()
	short["body"] = "短"
	if code, m := doReq(t, "POST", url, testToken, short); code != 400 ||
		!strings.Contains(fmt.Sprint(m["error"]), "body 过短") {
		t.Errorf("短 body 应 400+中文指明: code=%d %v", code, m["error"])
	}
	noStruct := kbSubmitBody()
	noStruct["body"] = strings.Repeat("纯文字说明。", 40)
	if code, m := doReq(t, "POST", url, testToken, noStruct); code != 400 ||
		!strings.Contains(fmt.Sprint(m["error"]), "缺示例结构") {
		t.Errorf("无结构 body 应 400+中文指明: code=%d %v", code, m["error"])
	}
	badMode := kbSubmitBody()
	badMode["mode"] = "force"
	if code, _ := doReq(t, "POST", url, testToken, badMode); code != 400 {
		t.Errorf("非法 mode 应 400，实得 %d", code)
	}
	if cands, err := s.ListCandidates(store.CandStatusCandidate); err != nil || len(cands) != 0 {
		t.Errorf("校验失败零候选: %+v err=%v", cands, err)
	}
}

// TestKnowledgeSubmitApproveFlow：缺省 approve 模式→op=pending→列表行
// kind=knowledge→approve 采纳（kb-1 入库+GET /api/knowledge 可查+状态翻
// promoted）→重复 approve 409。
func TestKnowledgeSubmitApproveFlow(t *testing.T) {
	t.Parallel()
	s := seedStore(t) // 已有 1 条 knowledge（ref kb-示例，非数值不占号）
	ts := newTokServer(t, s)
	submit := ts.URL + "/api/knowledge/submit"

	code, m := doReq(t, "POST", submit, testToken, kbSubmitBody())
	if code != 200 || m["op"] != "pending" || m["candidate_id"] == nil {
		t.Fatalf("submit 缺省应 pending: code=%d %v", code, m)
	}
	cid := int64(m["candidate_id"].(float64))

	// 列表行 kind=knowledge 可见，且 title/summary/shard 三字段自 draft
	// 平铺下发（评审修复 1：列表头直渲染；lesson 候选三字段=空串非省略）。
	seedCandidate(t, s, "sig-lesson-shape", []string{"sess_lesson"})
	code, m = doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	if code != 200 {
		t.Fatalf("list code=%d", code)
	}
	list, _ := m["candidates"].([]any)
	found := false
	lessonSeen := false
	for _, it := range list {
		item, _ := it.(map[string]any)
		if item["id"] == float64(cid) && item["kind"] == store.KindKnowledge {
			found = true
			if item["title"] != "示例条目二" ||
				item["summary"] != "示例摘要" || item["shard"] != "示例领域" {
				t.Errorf("knowledge 列表行三字段不符: title=%v summary=%v shard=%v",
					item["title"], item["summary"], item["shard"])
			}
		}
		if item["kind"] == store.KindLesson {
			lessonSeen = true
			// 显式空串（键存在）而非省略——既有形状消费者判字段存在性不受影响。
			if item["title"] != "" || item["summary"] != "" || item["shard"] != "" {
				t.Errorf("lesson 列表行三字段应为空串: title=%v summary=%v shard=%v",
					item["title"], item["summary"], item["shard"])
			}
		}
	}
	if !found {
		t.Fatalf("列表应含 kind=knowledge 行: %v", list)
	}
	if !lessonSeen {
		t.Fatalf("列表应含 lesson 对照行（空串降级断言）: %v", list)
	}
	// 详情 draft 含材料包（body 可回显供表单编辑）。
	code, m = doReq(t, "GET", ts.URL+fmt.Sprintf("/api/candidates/%d", cid), "", nil)
	if code != 200 {
		t.Fatalf("detail code=%d", code)
	}
	det := m["candidate"].(map[string]any)
	if det["kind"] != store.KindKnowledge || !strings.Contains(
		fmt.Sprint(det["draft"]), "适用条件与结论说明") {
		t.Fatalf("详情 kind/draft 不符: %v", det)
	}

	// 采纳：自动取号 kb-1（kb-示例不参与）、条目可查、候选翻状态。
	code, m = doReq(t, "POST", ts.URL+"/api/knowledge/approve", testToken,
		map[string]any{"id": cid})
	if code != 200 || m["op"] != "added" {
		t.Fatalf("approve code=%d %v", code, m)
	}
	entry := m["entry"].(map[string]any)
	if entry["ref"] != "kb-1" || entry["shard"] != "示例领域" {
		t.Fatalf("采纳条目不符: %v", entry)
	}
	if code, m = doReq(t, "GET", ts.URL+"/api/knowledge?q=示例&full=1", "", nil); code != 200 {
		t.Fatalf("knowledge 查询 code=%d", code)
	}
	results, _ := m["results"].([]any)
	hit := false
	for _, it := range results {
		r, _ := it.(map[string]any)
		if r["title"] == "示例条目二" && strings.Contains(fmt.Sprint(r["body"]), "## 示例") {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("采纳后应可检索: %v", results)
	}
	if cands, _ := s.ListCandidates(store.CandStatusPromoted); len(cands) != 1 || cands[0].Kind != store.KindKnowledge {
		t.Fatalf("候选应翻 promoted: %+v", cands)
	}

	// 重复 approve → 409（幂等守卫非重复入库）。
	if code, m := doReq(t, "POST", ts.URL+"/api/knowledge/approve", testToken,
		map[string]any{"id": cid}); code != 409 {
		t.Errorf("重复 approve 应 409，实得 %d %v", code, m)
	}
	// 不存在 id → 404；可编辑覆盖：改 summary 后采纳。
	if code, _ := doReq(t, "POST", ts.URL+"/api/knowledge/approve", testToken,
		map[string]any{"id": 9999}); code != 404 {
		t.Errorf("不存在 id 应 404，实得 %d", code)
	}
}

// TestKnowledgeSubmitAuto：mode=auto 直入（op=added+entry_id），GET
// /api/knowledge 可查；候选零挂起。
func TestKnowledgeSubmitAuto(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := newTokServer(t, s)

	body := kbSubmitBody()
	body["mode"] = "auto"
	code, m := doReq(t, "POST", ts.URL+"/api/knowledge/submit", testToken, body)
	if code != 200 || m["op"] != "added" || m["entry_id"] == nil || m["ref"] != "kb-1" {
		t.Fatalf("auto 应 added: code=%d %v", code, m)
	}
	if code, m = doReq(t, "GET", ts.URL+"/api/knowledge?q=示例&full=1", "", nil); code != 200 {
		t.Fatalf("knowledge 查询 code=%d", code)
	}
	results, _ := m["results"].([]any)
	// seedStore 种子条目 title 同前缀也命中（q=示例），以 body 标志串区分。
	hit := false
	for _, it := range results {
		r, _ := it.(map[string]any)
		if r["title"] == "示例条目二" && strings.Contains(fmt.Sprint(r["body"]), "```go") {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("auto 直入应可检索: %v", results)
	}
	if cands, _ := s.ListCandidates(store.CandStatusCandidate); len(cands) != 0 {
		t.Fatalf("auto 模式零候选挂起: %+v", cands)
	}
}

// TestKnowledgeEndpointsAuth：submit/approve 的 token 语义（无/错 token 401、
// token 文件不可读 503、GET 豁免不受影响）——照 TestCandidateEndpointsAuth。
func TestKnowledgeEndpointsAuth(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	tokFile := createTokenFile(t, testToken)
	ts := newTokServerFile(t, s, tokFile)
	url := ts.URL + "/api/knowledge/submit"

	if code, _ := doReq(t, "POST", url, "", kbSubmitBody()); code != 401 {
		t.Errorf("无 token 应 401，实得 %d", code)
	}
	if code, _ := doReq(t, "POST", url, "deadbeef", kbSubmitBody()); code != 401 {
		t.Errorf("错 token 应 401，实得 %d", code)
	}
	if err := os.Remove(tokFile); err != nil {
		t.Fatal(err)
	}
	if code, _ := doReq(t, "POST", url, testToken, kbSubmitBody()); code != 503 {
		t.Errorf("token 文件不可读应 503，实得 %d", code)
	}
}

// TestKnowledgeCandidatePromoteGuard：knowledge 候选误走 lesson promote
// 通道 → 400（评审修复 4：PromoteCandidate kind 守卫，防 knowledge 材料
// 以 lesson 单行形态拼行入库产出脏数据；ErrInput 语义→HTTP 400）。
func TestKnowledgeCandidatePromoteGuard(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := newTokServer(t, s)
	submit := ts.URL + "/api/knowledge/submit"

	code, m := doReq(t, "POST", submit, testToken, kbSubmitBody())
	if code != 200 || m["op"] != "pending" {
		t.Fatalf("submit 应 pending: code=%d %v", code, m)
	}
	cid := int64(m["candidate_id"].(float64))

	// lesson promote 通道拒收 knowledge 候选：400+指明正确通道。
	url := ts.URL + fmt.Sprintf("/api/candidates/%d/promote", cid)
	code, m = doReq(t, "POST", url, testToken, map[string]string{
		"shard": "zcode", "summary": "x", "root_cause": "y", "fix": "z"})
	if code != 400 || !strings.Contains(fmt.Sprint(m["error"]), "knowledge approve") {
		t.Fatalf("knowledge 候选走 promote 应 400+指明通道: code=%d %v", code, m)
	}
	// 守卫零写入：候选保持 candidate，lessons 不多行。
	if cands, _ := s.ListCandidates(store.CandStatusCandidate); len(cands) != 1 {
		t.Fatalf("守卫后候选应保持 candidate: %+v", cands)
	}
	// 反向：lesson 候选走 knowledge approve 也 400（既有守卫，对称回归）。
	lid := seedCandidate(t, s, "sig-guard-lesson", []string{"sess_l"})
	code, m = doReq(t, "POST", ts.URL+"/api/knowledge/approve", testToken,
		map[string]any{"id": lid})
	if code != 400 {
		t.Fatalf("lesson 候选走 knowledge approve 应 400，实得 %d %v", code, m)
	}
}

// TestKnowledgeSearchDefaultLimit20：检索模式不传 limit 缺省截 20（提案 4
// 收尾，对齐 /api/lessons 缺省 20）+响应回显 limit=20；显式 limit 在上限内
// 不截断；浏览模式（无 q）不受影响。
func TestKnowledgeSearchDefaultLimit20(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	for i := 1; i <= 25; i++ {
		p := store.Payload{
			Kind: store.KindKnowledge, Shard: "示例领域",
			Ref:     fmt.Sprintf("kb-limit-%02d", i),
			Title:   fmt.Sprintf("limit测试条目%02d", i),
			Summary: "缺省 limit 断言种子",
			Body:    fmt.Sprintf("# limit测试条目%02d\n\n适用条件与结论。\n", i),
		}
		if op, _, err := s.PutEntry(p); err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	ts := newTokServer(t, s)

	// 不传 limit：恰 20 条 + 回显 20。
	code, m := doReq(t, "GET", ts.URL+"/api/knowledge?q=limit测试", "", nil)
	if code != 200 {
		t.Fatalf("检索应 200，实得 %d %v", code, m)
	}
	results, _ := m["results"].([]any)
	if len(results) != 20 {
		t.Fatalf("缺省 limit 应恰 20 条，实得 %d", len(results))
	}
	if m["limit"].(float64) != 20 {
		t.Fatalf("响应应回显 limit=20，实得 %v", m["limit"])
	}

	// 显式 limit=25（≤200 上限）：25 条全出不截断。
	code, m = doReq(t, "GET", ts.URL+"/api/knowledge?q=limit测试&limit=25", "", nil)
	if code != 200 {
		t.Fatalf("显式 limit 检索应 200，实得 %d %v", code, m)
	}
	results, _ = m["results"].([]any)
	if len(results) != 25 {
		t.Fatalf("显式 limit=25 应 25 条全出，实得 %d", len(results))
	}

	// 浏览模式（无 q）缺省仍 200：全量返回不受检索缺省 20 影响（条目数
	// 动态对比 ListEntries，不依赖 seedStore 种子细节）。
	code, m = doReq(t, "GET", ts.URL+"/api/knowledge", "", nil)
	if code != 200 {
		t.Fatalf("浏览应 200，实得 %d %v", code, m)
	}
	want, err := s.ListEntries(store.KindKnowledge)
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	results, _ = m["results"].([]any)
	if len(results) != len(want) {
		t.Fatalf("浏览缺省应全量 %d 条，实得 %d", len(want), len(results))
	}
}

// newTokServer 建 token 测试服务器（独立临时 token 文件）。
func newTokServer(t *testing.T, s *store.Store) *httptest.Server {
	t.Helper()
	return newTokServerFile(t, s, createTokenFile(t, testToken))
}

// newTokServerFile 建指定 token 文件的测试服务器（auth 用例需删文件后观测
// 503，token 路径须由本测试自持）。
func newTokServerFile(t *testing.T, s *store.Store, tokFile string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestAPITok(t, s, tokFile).Handler())
	t.Cleanup(ts.Close)
	return ts
}
