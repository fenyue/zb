// candidates_undismiss_test.go：行级 dismissed 恢复待审（undismiss）HTTP 闭环
// ——dismiss→待审消失/dismissed 列表可见→undismiss 回审；终态守卫
// （promoted/rejected→409）；candidate 态幂等 200；changelog 零追加
// （candidate 状态翻转不属 entry 同步事件范围，防污染双机同步权威源）。
package httpapi

import (
	"fmt"
	"testing"

	"zb/internal/store"
)

func TestCandidateUndismiss(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	dID := seedCandidate(t, s, "sig-undis", []string{"sess_a"})
	pID := seedCandidate(t, s, "sig-undis-p", []string{"sess_b"})
	rID := seedCandidate(t, s, "sig-undis-r", []string{"sess_c"})
	for id, st := range map[int64]string{
		pID: store.CandStatusPromoted, rID: store.CandStatusRejected,
	} {
		if err := s.SetCandidateStatus(id, st); err != nil {
			t.Fatal(err)
		}
	}
	ts := newIgnoredTestServer(t, s)
	defer ts.Close()

	// dismiss → 待审列表消失、dismissed 列表可见（前端「已忽略候选」段数据源）。
	if code, m := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/dismiss", ts.URL, dID), testToken, nil); code != 200 || m["status"] != "dismissed" {
		t.Fatalf("dismiss: code=%d %v", code, m)
	}
	_, m := doReq(t, "GET", ts.URL+"/api/candidates?status=dismissed", "", nil)
	if rows, _ := m["candidates"].([]any); len(rows) != 1 {
		t.Fatalf("dismissed 列表应 1 行: %v", m)
	}
	_, m = doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	if n := candRowCount(t, m); n != 0 {
		t.Fatalf("dismiss 后待审应空: %v", m)
	}

	eventsBefore, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}

	// 终态守卫：promoted/rejected → 409（analyze 重跑不回退终态的不变量）。
	for name, id := range map[string]int64{"promoted": pID, "rejected": rID} {
		if code, mm := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/undismiss", ts.URL, id), testToken, nil); code != 409 {
			t.Errorf("%s undismiss 应 409，实得 %d: %v", name, code, mm)
		}
	}
	// 缺 token → 401（withWriteToken 全局包裹对新增 POST 自动生效）。
	if code, _ := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/undismiss", ts.URL, dID), "", nil); code != 401 {
		t.Errorf("无 token 应 401，实得 %d", code)
	}

	// 正常恢复：200 status=candidate，待审回现、dismissed 列表清空。
	code, m := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/undismiss", ts.URL, dID), testToken, nil)
	if code != 200 || m["status"] != "candidate" {
		t.Fatalf("undismiss: code=%d %v", code, m)
	}
	_, m = doReq(t, "GET", ts.URL+"/api/candidates?status=candidate", "", nil)
	if n := candRowCount(t, m); n != 1 {
		t.Fatalf("恢复后待审应 1 行: %v", m)
	}
	_, m = doReq(t, "GET", ts.URL+"/api/candidates?status=dismissed", "", nil)
	if rows, _ := m["candidates"].([]any); len(rows) != 0 {
		t.Fatalf("恢复后 dismissed 列表应空: %v", m)
	}
	// candidate 态重复恢复：幂等 200（对齐 dismiss 对 dismissed 的幂等分支）。
	if code, _ := doReq(t, "POST", fmt.Sprintf("%s/api/candidates/%d/undismiss", ts.URL, dID), testToken, nil); code != 200 {
		t.Errorf("candidate 态 undismiss 应幂等 200，实得 %d", code)
	}
	// changelog 零追加：状态翻转不写 entry 同步事件（changelog 是双机同步
	// 唯一权威源，candidate 状态机变化不跨机），防污染断言锁死该边界。
	if eventsAfter, err := s.ReadEvents(); err != nil {
		t.Fatal(err)
	} else if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("undismiss 不得追加 changelog: before=%d after=%d", len(eventsBefore), len(eventsAfter))
	}
}
