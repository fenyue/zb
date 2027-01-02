package ledger

import (
	"errors"
	"os"
	"testing"
	"time"
)

// TestRecordIntakeLockTimeout 2027-01-01：RecordIntake 由 UserPromptSubmit
// hook 调用，写锁窗用 hookLockTimeout（2s）而非 cliLockTimeout（4s）——
// 持锁文件时应在 ~2s 返回 ErrLockTimeout（旧值 4s 会击穿注册超时）。
func TestRecordIntakeLockTimeout(t *testing.T) {
	st, _, _ := newTestStore(t)
	lockPath := st.dbPath + ".lock"
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatalf("写锁文件: %v", err)
	}
	start := time.Now()
	_, _, err := st.RecordIntake("sess-hook-lock", "这是一条会撞上锁窗的用户点")
	elapsed := time.Since(start)
	_ = os.Remove(lockPath)
	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("持锁文件时 RecordIntake 应返回 ErrLockTimeout，得 %v", err)
	}
	if elapsed < 1500*time.Millisecond || elapsed > 3500*time.Millisecond {
		t.Fatalf("RecordIntake 锁等待应约为 hookLockTimeout 2s（旧 cliLockTimeout=4s），实测 %v", elapsed)
	}
}
