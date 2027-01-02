package stale

import (
	"strings"
	"testing"
)

// TestDriftRoDSNBusyTimeout 2027-01-01：drift 只读查询锁等待上限 400ms
// （原 2000ms 与 posttool 其余源叠加会越过注册超时）。
func TestDriftRoDSNBusyTimeout(t *testing.T) {
	dsn := driftRoDSN("/tmp/x.db")
	if !strings.Contains(dsn, "_pragma=busy_timeout(400)") {
		t.Fatalf("driftRoDSN 应使用 busy_timeout(400)，得 %s", dsn)
	}
	if !strings.Contains(dsn, "mode=ro") {
		t.Fatalf("driftRoDSN 应保持只读 mode=ro，得 %s", dsn)
	}
}
