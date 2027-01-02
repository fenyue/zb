package ledger

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTakeIntakeToRemindTimeoutDoesNotConsume 2027-01-01 tester P2：写锁等待
// 超时返回 ErrLockTimeout 且不得把 reminded 置 1——放弃提醒的回合若消费了
// 提醒，下一回合不再提醒，用户点被静默吞掉。锁释放后应仍能取到该点。
func TestTakeIntakeToRemindTimeoutDoesNotConsume(t *testing.T) {
	st, data, repo := newTestStore(t)
	const prompt = "写锁超时不能吞掉这条用户点"
	if _, _, err := st.RecordIntake("sess-remind-timeout", prompt); err != nil {
		t.Fatalf("RecordIntake: %v", err)
	}
	st.Close()
	lockPath := DBPath(data, repo) + ".lock"
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatalf("写锁文件: %v", err)
	}
	start := time.Now()
	it, err := TakeIntakeToRemindWithTimeout(data, repo, "sess-remind-timeout", 150*time.Millisecond)
	elapsed := time.Since(start)
	_ = os.Remove(lockPath)
	if !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("持锁时 TakeIntakeToRemindWithTimeout 应返回 ErrLockTimeout，得 it=%+v err=%v", it, err)
	}
	if it != nil {
		t.Fatalf("锁超时不得返回用户点: %+v", it)
	}
	if elapsed > time.Second {
		t.Fatalf("锁等待应受 lockTimeout 约束（~150ms），实测 %v", elapsed)
	}
	got, err := TakeIntakeToRemind(data, repo, "sess-remind-timeout")
	if err != nil || got == nil {
		t.Fatalf("锁超时后提醒不得被消费：锁释放后应仍能取到，得 got=%+v err=%v", got, err)
	}
	if got.Prompt != prompt {
		t.Fatalf("取到的用户点不对: %+v", got)
	}
}

// TestTakeIntakeRemindBackupRotateFailureStillReturns tester 2027-01-01 P2-A：
// 事务已提交（reminded=1）但备份轮转失败时仍须返回本次用户点——否则调用方
// 只见错误静默跳过，提醒被消费却没展示，下回合永久不再提醒。
func TestTakeIntakeRemindBackupRotateFailureStillReturns(t *testing.T) {
	st, data, repo := newTestStore(t)
	const prompt = "备份失败也要提醒"
	if _, _, err := st.RecordIntake("sess-bak", prompt); err != nil {
		t.Fatalf("RecordIntake: %v", err)
	}
	st.Close()
	// 把 .bak3 做成非空目录：rotateBackups 删 bak3 失败 → ErrBackupRotateAfterCommit
	bak3 := DBPath(data, repo) + ".bak3"
	if err := os.MkdirAll(bak3, 0o755); err != nil {
		t.Fatalf("造 bak3 目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bak3, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatalf("占位文件: %v", err)
	}
	it, err := TakeIntakeToRemindWithTimeout(data, repo, "sess-bak", time.Second)
	if err != nil || it == nil {
		t.Fatalf("备份轮转失败不应吞提醒: it=%+v err=%v", it, err)
	}
	if it.Prompt != prompt {
		t.Fatalf("取到的用户点不对: %+v", it)
	}
	// 已消费：下一回合不再提醒（备份仍失败也不报错，按无点处理）
	if again, err := TakeIntakeToRemindWithTimeout(data, repo, "sess-bak", time.Second); err != nil || again != nil {
		t.Fatalf("提醒应已消费: again=%+v err=%v", again, err)
	}
}

// TestTakeIntakeRemindTimeoutBounded tester 2027-01-01 P2-B：lockTimeout 必须
// 约束打开期 SQLite busy 等待与 schema 迁移路径（旧实现 OpenExisting 固定
// busy_timeout 2000ms + 自动迁移写锁 4s，可把 150~500ms 预算拖到 2~4.5s）。
func TestTakeIntakeRemindTimeoutBounded(t *testing.T) {
	t.Run("SQLite EXCLUSIVE 锁：busy 等待受 lockTimeout 约束", func(t *testing.T) {
		st, data, repo := newTestStore(t)
		if _, _, err := st.RecordIntake("sess-excl", "排他锁下超时"); err != nil {
			t.Fatalf("RecordIntake: %v", err)
		}
		st.Close()
		hold, err := sql.Open("sqlite", dsnRW(DBPath(data, repo)))
		if err != nil {
			t.Fatalf("hold open: %v", err)
		}
		hold.SetMaxOpenConns(1)
		if _, err := hold.Exec(`BEGIN EXCLUSIVE`); err != nil {
			hold.Close()
			t.Fatalf("BEGIN EXCLUSIVE: %v", err)
		}
		start := time.Now()
		it, err := TakeIntakeToRemindWithTimeout(data, repo, "sess-excl", 150*time.Millisecond)
		elapsed := time.Since(start)
		_, _ = hold.Exec(`ROLLBACK`)
		hold.Close()
		if !errors.Is(err, ErrLockTimeout) || it != nil {
			t.Fatalf("排他锁应返回 ErrLockTimeout: it=%+v err=%v", it, err)
		}
		if elapsed > time.Second {
			t.Fatalf("SQLite busy 等待应受 lockTimeout 约束（~150ms），实测 %v", elapsed)
		}
	})
	t.Run("待迁移旧 schema 不做迁移：锁等待受 lockTimeout 约束", func(t *testing.T) {
		st, data, repo := newTestStore(t)
		if _, _, err := st.RecordIntake("sess-mig", "旧 schema 迁移窗不拖垮"); err != nil {
			t.Fatalf("RecordIntake: %v", err)
		}
		dbPath := DBPath(data, repo)
		// 伪装 v5 库（v5→v6 需迁移建 test_runs/test_results）：旧 OpenExisting
		// 会跑 migrateSchema（writeBatch cliLockTimeout 4s）。
		if _, err := st.db.Exec(`DROP TABLE test_results`); err != nil {
			t.Fatalf("drop test_results: %v", err)
		}
		if _, err := st.db.Exec(`DROP TABLE test_runs`); err != nil {
			t.Fatalf("drop test_runs: %v", err)
		}
		if _, err := st.db.Exec(`UPDATE meta SET value='5' WHERE key='schema_version'`); err != nil {
			t.Fatalf("set schema_version: %v", err)
		}
		st.Close()
		lockPath := dbPath + ".lock"
		if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
			t.Fatalf("写锁文件: %v", err)
		}
		start := time.Now()
		it, err := TakeIntakeToRemindWithTimeout(data, repo, "sess-mig", 150*time.Millisecond)
		elapsed := time.Since(start)
		_ = os.Remove(lockPath)
		if !errors.Is(err, ErrLockTimeout) || it != nil {
			t.Fatalf("持锁旧库应 ErrLockTimeout: it=%+v err=%v", it, err)
		}
		if elapsed > time.Second {
			t.Fatalf("不得因 schema 迁移把 150ms 预算拖长（旧实现 ~4s），实测 %v", elapsed)
		}
	})
}
