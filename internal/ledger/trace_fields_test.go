package ledger

// 台账接口增量字段（2026-12-25 REQ-019）：用例判定标准/最近轮次与功能点
// 交付物/来源。假根零真实环境（newTestStore + t.TempDir）。

import (
	"testing"
)

func findTest(t *testing.T, tests []TraceTestView, id string) TraceTestView {
	t.Helper()
	for _, tc := range tests {
		if tc.ID == id {
			return tc
		}
	}
	t.Fatalf("找不到用例 %s: %+v", id, tests)
	return TraceTestView{}
}

// 用例 cmd/expect/last_round：最近轮次取含历史推算轮次的统一编号，未执行=0。
func TestTraceTestFieldsAndLastRound(t *testing.T) {
	st, _, _ := newTestStore(t)
	reqID, err := st.AddReq("需求甲", "用户", "doing", "交付物甲", "详情")
	if err != nil {
		t.Fatal(err)
	}
	tc1, err := st.AddTest(reqID, "用例一", TestKindAuto, "true", `rc=0 | contains "31"`)
	if err != nil {
		t.Fatal(err)
	}
	tc2, err := st.AddTest(reqID, "用例二", TestKindAuto, "false", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	tc3, err := st.AddTest(reqID, "用例三", TestKindManual, "", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	// 历史推算轮次（无 run_id 的 test_run 事件）→ 第 1 轮
	insertEventRaw(t, st, "2020-01-01T00:00:00.000000000Z", "test_run", tc1, tc1, "legacy:tc1",
		`{"status":"pass","rc":0,"commit":"legacyc1","output":""}`)
	// 新轮次：第 2 轮跑 TC-001，第 3 轮只跑 TC-002
	if err := st.RecordTestRun(&TestRun{
		Commit: "aaa1111", Scope: RunScopeFull, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tc1, Status: TestStatusPass, RC: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTestRun(&TestRun{
		Commit: "bbb2222", Scope: RunScopeFull, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tc2, Status: TestStatusPass, RC: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 3 {
		t.Fatalf("runs=%d 期望 3（1 历史推算 + 2 新轮次）", len(page.Runs))
	}
	v1 := findTest(t, page.Tests, tc1)
	if v1.Cmd != "true" || v1.Expect != `rc=0 | contains "31"` {
		t.Fatalf("TC-001 cmd/expect 不对: %+v", v1)
	}
	if v1.LastRound != 2 {
		t.Fatalf("TC-001 last_round=%d 期望 2", v1.LastRound)
	}
	v2 := findTest(t, page.Tests, tc2)
	if v2.LastRound != 3 {
		t.Fatalf("TC-002 last_round=%d 期望 3", v2.LastRound)
	}
	v3 := findTest(t, page.Tests, tc3)
	if v3.LastRound != 0 {
		t.Fatalf("TC-003 从未执行 last_round=%d 期望 0", v3.LastRound)
	}
}

// 功能点 deliverable/source：REQ 取自登记值，BUG 无此两列 → 空串；接口一/二一致。
func TestTraceReqDeliverableSource(t *testing.T) {
	st, _, _ := newTestStore(t)
	reqID, err := st.AddReq("需求甲", "用户", "doing", "交付物甲", "详情")
	if err != nil {
		t.Fatal(err)
	}
	bugID, err := st.AddBug("缺陷甲", "P2", "测试", "todo", "")
	if err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	reqRow := findRow(t, page.Reqs, reqID)
	if reqRow.Deliverable != "交付物甲" || reqRow.Source != "用户" {
		t.Fatalf("REQ deliverable/source 不对: %+v", reqRow)
	}
	bugRow := findRow(t, page.Bugs, bugID)
	if bugRow.Deliverable != "" || bugRow.Source != "" {
		t.Fatalf("BUG deliverable/source 应为空串: %+v", bugRow)
	}
	detail, err := ReadTraceReqDetail(st.Path(), reqID)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if detail.Req == nil || detail.Req.Deliverable != "交付物甲" || detail.Req.Source != "用户" {
		t.Fatalf("详情 REQ deliverable/source 不对: %+v", detail.Req)
	}
	bugDetail, err := ReadTraceReqDetail(st.Path(), bugID)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail bug: %v", err)
	}
	if bugDetail.Req == nil || bugDetail.Req.Deliverable != "" || bugDetail.Req.Source != "" {
		t.Fatalf("详情 BUG deliverable/source 应为空串: %+v", bugDetail.Req)
	}
}
