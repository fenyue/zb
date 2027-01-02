package steer

import (
	"strings"
	"testing"
)

// TestSteerDSNBusyTimeout 2027-01-01：steer 读/写连接锁等待上限 400ms
// （原 2000ms 在 PostToolUse 热路径叠加会越过注册超时）。
func TestSteerDSNBusyTimeout(t *testing.T) {
	ro := steerRoDSN("/tmp/x.db")
	if !strings.Contains(ro, "mode=ro") || !strings.Contains(ro, "_pragma=busy_timeout(400)") {
		t.Fatalf("steerRoDSN 应只读且 busy_timeout(400)，得 %s", ro)
	}
	w := steerWriteDSN("/tmp/x.db")
	if strings.Contains(w, "mode=ro") || !strings.Contains(w, "_pragma=busy_timeout(400)") {
		t.Fatalf("steerWriteDSN 应可写且 busy_timeout(400)，得 %s", w)
	}
}
