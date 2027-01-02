package audit

// audit_degrade_test.go：2027-01-01 补齐 12-18 记档遗留④——part.data 缺
// type 字段时后台标记不再失明、未知无 type 行计入 skipped_rows；缺表降级
// 三分支（model_usage 缺→CheckErrors 记录并继续；part/session 缺→报错）。

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// auditBaseSchema 建四表（真实 schema 收窄版）。
func auditBaseSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, s := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT,
			time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT,
			started_at INTEGER, completed_at INTEGER, status TEXT,
			error_type TEXT, error_message TEXT)`,
	} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("建表失败: %v\n%s", err, s)
		}
	}
}

// TestAuditMissingTypeBgMarker 缺 type 字段的 bg Bash / TaskOutput part 仍
// 判 C2；缺 type 且无 tool 的未知行计入 skipped_rows（不再静默无信号）。
func TestAuditMissingTypeBgMarker(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	auditBaseSchema(t, db)
	now := time.Date(2027, 1, 1, 15, 0, 0, 0, time.Local)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	ins := func(id, sess, data string, off time.Duration, seq int) {
		t.Helper()
		ts := i64(at(off))
		if _, err := db.Exec(`INSERT INTO part VALUES (?, 'm1', ?, ?, ?, ?, ?)`, id, sess, ts, ts, data, seq); err != nil {
			t.Fatalf("插 part %s: %v", id, err)
		}
	}
	// 无 type 的 bg Bash（旧 bgMarker 因 Type!="tool" 失明）
	ins("p1", "sess-bg-notype", `{"tool":"Bash","state":{"input":{"command":"go test","run_in_background":true}}}`, -2*time.Hour, 1)
	// 无 type 的 TaskOutput
	ins("p2", "sess-task-notype", `{"tool":"TaskOutput","state":{"input":{}}}`, -2*time.Hour, 1)
	// 无 type 无 tool 的未知形态行：计入 skipped_rows，不判卡死
	ins("p3", "sess-unknown", `{"foo":"bar"}`, -2*time.Hour, 1)
	// 正常 text 行（有 type）：不计 skipped
	ins("p4", "sess-unknown", `{"type":"text","text":"ok"}`, -2*time.Hour+time.Minute, 2)

	rep, err := Run(db, Options{Now: now, Days: 7, StaleHours: 1})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	kinds := map[string]string{}
	for _, s := range rep.StaleSessions {
		kinds[s.SessionID] = s.Kind
	}
	if kinds["sess-bg-notype"] != "C2" {
		t.Fatalf("缺 type 的 bg Bash 应判 C2，得 %v", rep.StaleSessions)
	}
	if kinds["sess-task-notype"] != "C2" {
		t.Fatalf("缺 type 的 TaskOutput 应判 C2，得 %v", rep.StaleSessions)
	}
	if _, ok := kinds["sess-unknown"]; ok {
		t.Fatalf("未知无 type 行不应判卡死: %v", rep.StaleSessions)
	}
	if rep.SkippedRows != 1 {
		t.Fatalf("skipped_rows 应为 1（未知无 type 行），得 %d", rep.SkippedRows)
	}
}

// TestAuditMissingTableDegrade 缺表降级三分支：model_usage 缺→CheckErrors
// 记录且 C1 照常；part 缺/session 缺→返回明确错误（不 panic）。
func TestAuditMissingTableDegrade(t *testing.T) {
	now := time.Date(2027, 1, 1, 15, 0, 0, 0, time.Local)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }

	t.Run("model_usage缺表→降级记录并继续", func(t *testing.T) {
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "db.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		auditBaseSchema(t, db)
		if _, err := db.Exec(`DROP TABLE model_usage`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO session VALUES ('sess-c1', '卡死', 1, 2)`); err != nil {
			t.Fatal(err)
		}
		ts := i64(at(-2 * time.Hour))
		if _, err := db.Exec(`INSERT INTO part VALUES ('p1','m1','sess-c1',?,?,'{"type":"step-start"}',1)`, ts, ts); err != nil {
			t.Fatal(err)
		}
		rep, err := Run(db, Options{Now: now, Days: 7, StaleHours: 1})
		if err != nil {
			t.Fatalf("model_usage 缺表应降级不报错: %v", err)
		}
		if len(rep.CheckErrors) == 0 || !strings.Contains(rep.CheckErrors[0], "model_usage") {
			t.Fatalf("CheckErrors 应记录 model_usage 缺表: %v", rep.CheckErrors)
		}
		if len(rep.StaleSessions) != 1 || rep.StaleSessions[0].Kind != "C1" {
			t.Fatalf("C1 应照常检出: %+v", rep.StaleSessions)
		}
		if len(rep.ErrorSignatures) != 0 {
			t.Fatalf("缺表时错误签名应为空: %+v", rep.ErrorSignatures)
		}
	})

	t.Run("part缺表→明确报错", func(t *testing.T) {
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "db.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		auditBaseSchema(t, db)
		if _, err := db.Exec(`DROP TABLE part`); err != nil {
			t.Fatal(err)
		}
		_, err = Run(db, Options{Now: now, Days: 7, StaleHours: 1})
		if err == nil || !strings.Contains(err.Error(), "缺 part/session 表") {
			t.Fatalf("part 缺表应返回明确错误，得 %v", err)
		}
	})

	t.Run("session缺表→明确报错", func(t *testing.T) {
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "db.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		auditBaseSchema(t, db)
		if _, err := db.Exec(`DROP TABLE session`); err != nil {
			t.Fatal(err)
		}
		_, err = Run(db, Options{Now: now, Days: 7, StaleHours: 1})
		if err == nil || !strings.Contains(err.Error(), "缺 part/session 表") {
			t.Fatalf("session 缺表应返回明确错误，得 %v", err)
		}
	})
}
