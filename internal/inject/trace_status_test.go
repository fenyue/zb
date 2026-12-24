package inject

// 追踪状态注入段测试（task/2026-12-24-追踪自动化触发.md）：库缺失返回空；
// 有库时输出待处理用户点/覆盖率/回归门状态。

import (
	"strings"
	"testing"

	"zb/internal/ledger"
)

func TestTraceStatusTail(t *testing.T) {
	data := t.TempDir()
	root := t.TempDir()
	if got := TraceStatusTail(data, root); got != "" {
		t.Fatalf("无台账库应返回空: %q", got)
	}
	st, err := ledger.Open(data, root)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	rid, _ := st.AddReq("需求一", "", "", "", "")
	if _, err := st.AddTest(rid, "用例一", "auto", "true", "rc=0"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordIntake("s", "把用户新点自动登记"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetTraceGate("fp", "pass", "abcdef1234567890", 1, 0); err != nil {
		t.Fatal(err)
	}
	st.Close()

	out := TraceStatusTail(data, root)
	for _, want := range []string{"待处理用户点: 1", "需求 1", "用例 1", "通过 @abcdef1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("状态段缺 %q:\n%s", want, out)
		}
	}
}
