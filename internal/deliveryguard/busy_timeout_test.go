package deliveryguard

import (
	"strings"
	"testing"
)

// TestRoDSNBusyTimeoutLocked 2027-01-01：hook 路径只读查询锁等待上限 400ms
// （原 2000ms 两条查询叠加会越过 Stop 链预算/5s 注册超时）。
func TestRoDSNBusyTimeout(t *testing.T) {
	dsn := roDSN(`C:\tmp\db.sqlite`)
	if !strings.Contains(dsn, "_pragma=busy_timeout(400)") {
		t.Fatalf("roDSN 应使用 busy_timeout(400)，得 %s", dsn)
	}
	if !strings.Contains(dsn, "mode=ro") {
		t.Fatalf("roDSN 应保持只读 mode=ro，得 %s", dsn)
	}
}
