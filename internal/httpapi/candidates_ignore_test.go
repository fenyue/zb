// candidates_ignore_test.go：T3 签名级持久忽略白名单的 HTTP 闭环——
// 忽略→同签名行从待审列表消失→名单可见→unignore→回审；终态守卫；
// token 校验；GET 名单免鉴权。
package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"zb/internal/store"
)

// newIgnoredTestServer 构造带 token 的被测服务（seedStore+createTokenFile
// 既有件组合，本文件专用便捷入口）。
func newIgnoredTestServer(t *testing.T, s *store.Store) *httptest.Server {
	t.Helper()
	return httptest.NewServer(newTestAPITok(t, s, createTokenFile(t, testToken)).Handler())
}

// candRowCount 与 candSigs：待审行数（同签名多行分别计）与签名集合
// （成员断言用；同签名行折叠为一键——行数与集合大小不可混用）。
func candRowCount(t *testing.T, m map[string]any) int {
	t.Helper()
	rows, _ := m["candidates"].([]any)
	return len(rows)
}
func candSigs(t *testing.T, m map[string]any) map[string]bool {
	t.Helper()
	rows, _ := m["candidates"].([]any)
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		if row, ok := r.(map[string]any); ok {
			out[row["signature"].(string)] = true
		}
	}
	return out
}

// TestCandidateIgnoreWhitelist：核心闭环——ignore 按签名隐藏全部同签名行
// （读侧过滤，行状态不动）→ ignored 名单字段齐 → unignore 回审 → 幂等。
func TestCandidateIgnoreWhitelist(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	id1 := seedCandidate(t, s, "sig-ignore-me", []string{"sess_a"})
	id2 := seedCandidate(t, s, "sig-ignore-me", []string{"sess_b"}) // 同签名第二行
	seedCandidate(t, s, "sig-other", []string{"sess_c"})
	ts := newIgnoredTestServer(t, s)
	defer ts.Close()

	// 前置：三行待审可见（同签名两行+另一行）。
	_, m := doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	if n := candRowCount(t, m); n != 3 {
		t.Fatalf("前置应 3 行待审，实得 %d: %v", n, m)
	}

	// 忽略 id1 → 同签名两行都消失，第三行不受影响（knowledge 过滤路径
	// 由 kind 守卫另行覆盖，此处 lesson 全量生效）。
	code, m := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/ignore", ts.URL, id1), testToken, nil)
	if code != 200 || m["ignored"] != true {
		t.Fatalf("ignore 应 200 ignored=true: code=%d %v", code, m)
	}
	_, m = doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	sigs := candSigs(t, m)
	if candRowCount(t, m) != 1 || len(sigs) != 1 || !sigs["sig-other"] {
		t.Fatalf("忽略后应仅剩 sig-other 一行: rows=%d %v", candRowCount(t, m), sigs)
	}

	// 忽略名单：字段齐（created/note/待审数/id 锚点=同签名最小 id）。
	_, m = doReq(t, "GET", ts.URL+"/api/candidates/ignored", "", nil)
	igList, _ := m["ignored"].([]any)
	if len(igList) != 1 {
		t.Fatalf("忽略名单应 1 条: %v", m)
	}
	ig := igList[0].(map[string]any)
	minID := id1
	if id2 < minID {
		minID = id2
	}
	if ig["signature"] != "sig-ignore-me" || ig["created"] == "" || ig["note"] == "" ||
		ig["candidates"] != float64(2) || ig["id"] != float64(minID) {
		t.Fatalf("名单行字段异常: %v", ig)
	}

	// unignore → 两行回审（读侧过滤解除，零写路径）。
	code, m = doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/unignore", ts.URL, id1), testToken, nil)
	if code != 200 || m["ignored"] != false {
		t.Fatalf("unignore 应 200 ignored=false: code=%d %v", code, m)
	}
	_, m = doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	if n := candRowCount(t, m); n != 3 {
		t.Fatalf("取消忽略后应回审 3 行，实得 %d: %v", n, m)
	}

	// 名单空 + 再 unignore（不在表）幂等 200。
	_, m = doReq(t, "GET", ts.URL+"/api/candidates/ignored", "", nil)
	if igList, _ := m["ignored"].([]any); len(igList) != 0 {
		t.Fatalf("名单应空: %v", m)
	}
	if code, _ := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/unignore", ts.URL, id2), testToken, nil); code != 200 {
		t.Errorf("unignore 不在表应幂等 200，实得 %d", code)
	}

	// /api/stats 待审徽标与列表同源：忽略后徽标同步收敛。
	if code, _ := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/ignore", ts.URL, id1), testToken, nil); code != 200 {
		t.Fatalf("再次 ignore 应 200，实得 %d", code)
	}
	_, m = doReq(t, "GET", ts.URL+"/api/stats", "", nil)
	if m["candidates"] != float64(1) {
		t.Fatalf("stats 待审数应与过滤后列表一致=1: %v", m)
	}
}

// TestCandidateIgnoreGuards：终态守卫（promoted/rejected→409、dismissed 允许
// 升级为永久忽略）与 token 校验（POST 缺 token→401；GET 名单免鉴权）。
func TestCandidateIgnoreGuards(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	promotedID := seedCandidate(t, s, "sig-p", []string{"sess_a"})
	rejectedID := seedCandidate(t, s, "sig-r", []string{"sess_b"})
	dismissedID := seedCandidate(t, s, "sig-d", []string{"sess_c"})
	for id, st := range map[int64]string{
		promotedID: store.CandStatusPromoted, rejectedID: store.CandStatusRejected,
		dismissedID: store.CandStatusDismissed,
	} {
		if err := s.SetCandidateStatus(id, st); err != nil {
			t.Fatal(err)
		}
	}
	ts := newIgnoredTestServer(t, s)
	defer ts.Close()

	for name, id := range map[string]int64{"promoted": promotedID, "rejected": rejectedID} {
		if code, m := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/ignore", ts.URL, id), testToken, nil); code != 409 {
			t.Errorf("%s 应 409，实得 %d: %v", name, code, m)
		}
	}
	// dismissed 允许：升级为永久忽略。
	if code, _ := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/ignore", ts.URL, dismissedID), testToken, nil); code != 200 {
		t.Errorf("dismissed 忽略应 200，实得 %d", code)
	}
	// 缺 token 的 POST → 401（withWriteToken 全局包裹自动生效）。
	if code, _ := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/ignore", ts.URL, dismissedID), "", nil); code != 401 {
		t.Errorf("无 token 应 401，实得 %d", code)
	}
	// knowledge 候选禁入忽略表：名单统计口径只覆盖错误教训签名，
	// 混入 knowledge: 前缀会使「当前待审 N 条」语义错乱（API 直调守卫）。
	kdj, err := json.Marshal(store.CandidateDraft{
		Representative: "know", Sessions: []string{"sess_k"}, Count: 1,
		FirstSeen: "2026-09-20", LastSeen: "2026-09-20", SuggestedShard: "general",
	})
	if err != nil {
		t.Fatal(err)
	}
	kID, err := s.InsertCandidate(store.Candidate{
		SourceSession: "sess_k", Signature: "knowledge:sig-k", Draft: string(kdj),
		Created: "2026-09-20T00:00:00Z", Kind: store.KindKnowledge})
	if err != nil {
		t.Fatal(err)
	}
	if code, m := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/ignore", ts.URL, kID), testToken, nil); code != 409 {
		t.Errorf("knowledge 忽略应 409，实得 %d: %v", code, m)
	}
	// GET 名单免 token（只读端点）。
	if code, m := doReq(t, "GET", ts.URL+"/api/candidates/ignored", "", nil); code != 200 || m["ignored"] == nil {
		t.Errorf("GET ignored 免鉴权应 200: code=%d %v", code, m)
	}
}
