// latency_store_test.go：保留期清理（ApplyRetention）测试——三表
// 366/364 天边界行、checkpoint 仅在有删除时调用（seam 计数断言）、
// started_at 谓词走索引走查（EXPLAIN QUERY PLAN）。零真实环境
// （t.TempDir 假根，固定基准时间不依赖墙钟）。
package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestLatencyDB(t *testing.T) (*LatencyStore, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", dsn(filepath.Join(t.TempDir(), LatencyDBFile)))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(latencySchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return &LatencyStore{db: db}, db
}

// TestApplyRetention 三表边界矩阵 + checkpoint seam：cutoff=now-365d，
// 366 天前行删 / 364 天前行留；有删除恰调 checkpoint 1 次；重跑零删除
// 且 checkpoint 不再被调。
func TestApplyRetention(t *testing.T) {
	st, db := newTestLatencyDB(t)

	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	cutoff := now.AddDate(0, 0, -365).UnixMilli()
	old := now.AddDate(0, 0, -366).UnixMilli()
	fresh := now.AddDate(0, 0, -364).UnixMilli()

	st.UpsertTurns([]LatencyTurn{
		{SessionID: "s-old", TurnID: "t-old", StartedAt: &old},
		{SessionID: "s-new", TurnID: "t-new", StartedAt: &fresh},
	})
	st.UpsertModels([]LatencyModel{
		{ID: "m-old", SessionID: "s-old", StartedAt: &old},
		{ID: "m-new", SessionID: "s-new", StartedAt: &fresh},
	})
	st.UpsertTools([]LatencyTool{
		{ID: "tool-old", SessionID: "s-old", StartedAt: &old},
		{ID: "tool-new", SessionID: "s-new", StartedAt: &fresh},
	})

	countWhere := func(q string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatalf("count %q: %v", q, err)
		}
		return n
	}

	ckCalls := 0
	deleted, _, err := st.ApplyRetention(cutoff, func() error { ckCalls++; return nil })
	if err != nil {
		t.Fatalf("ApplyRetention: %v", err)
	}
	if deleted != 3 {
		t.Errorf("应删 3 行（三表各 1 旧行），得 %d", deleted)
	}
	if ckCalls != 1 {
		t.Errorf("有删除应恰调 checkpoint 1 次，得 %d", ckCalls)
	}
	for table := range latWatermarkTables {
		if n := countWhere(`SELECT COUNT(*) FROM `+table+` WHERE started_at < ?`, cutoff); n != 0 {
			t.Errorf("%s 旧行应清零，剩 %d", table, n)
		}
		if n := countWhere(`SELECT COUNT(*) FROM `+table+` WHERE started_at >= ?`, cutoff); n != 1 {
			t.Errorf("%s 应剩 1 新行（364 天前行留），得 %d", table, n)
		}
	}

	// 重跑（无旧行）：零删除、checkpoint 不被调。
	deleted, _, err = st.ApplyRetention(cutoff, func() error { ckCalls++; return nil })
	if err != nil {
		t.Fatalf("重跑 ApplyRetention: %v", err)
	}
	if deleted != 0 || ckCalls != 1 {
		t.Errorf("重跑应零删除（得 %d）且 checkpoint 不再调用（累计应仍 1，得 %d）", deleted, ckCalls)
	}
}

// TestApplyRetentionUsesIndex：三表 DELETE 的 started_at 谓词必须走索引
// （治理硬约束：无索引的 DELETE 全表扫在千万行级不可接受）。
func TestApplyRetentionUsesIndex(t *testing.T) {
	_, db := newTestLatencyDB(t)
	for _, table := range []string{LatTableTurns, LatTableModels, LatTableTools} {
		rows, err := db.Query(`EXPLAIN QUERY PLAN DELETE FROM `+table+` WHERE started_at < ?`, 1)
		if err != nil {
			t.Fatalf("%s EQP: %v", table, err)
		}
		var detail string
		for rows.Next() {
			var id, parent, notused int64
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("%s scan EQP: %v", table, err)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s rows: %v", table, err)
		}
		rows.Close()
		if !strings.Contains(detail, "USING INDEX") {
			t.Errorf("%s 的 started_at 谓词应走索引，EQP=%q", table, detail)
		}
	}
}

// TestApplyRetentionMonthlyAgg（提案 #4）：删除前月度聚合进 lat_monthly——
// ①聚合值/口径正确（turn=model 按 tokens、tool 按 duration_ms、s2=0）；
// ②同 cutoff 重跑幂等（聚合不重复累加）；③同月分批删（cutoff1 月中、
// cutoff2 月末）聚合增量累加正确；④cutoff 后新行不删不入聚合。
func TestApplyRetentionMonthlyAgg(t *testing.T) {
	st, db := newTestLatencyDB(t)
	it := func(v int64) *int64 { return &v }
	sp := func(s string) *string { return &s }
	mk := func(y, m, d int) int64 {
		return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC).UnixMilli()
	}

	// turn：3 行同月（5/20/25 日，两批删）+1 行新（不入聚合）。
	if err := st.UpsertTurns([]LatencyTurn{
		{SessionID: "s1", TurnID: "t1", StartedAt: it(mk(2026, 3, 5)), InputTokens: it(10), OutputTokens: it(20)},
		{SessionID: "s1", TurnID: "t2", StartedAt: it(mk(2026, 3, 20)), InputTokens: it(1), OutputTokens: it(2)},
		{SessionID: "s1", TurnID: "t3", StartedAt: it(mk(2026, 3, 25)), InputTokens: it(100), OutputTokens: it(200)},
	}); err != nil {
		t.Fatalf("UpsertTurns: %v", err)
	}
	fresh := mk(2026, 11, 1)
	if err := st.UpsertTurns([]LatencyTurn{
		{SessionID: "s2", TurnID: "t4", StartedAt: &fresh, InputTokens: it(999), OutputTokens: it(999)},
	}); err != nil {
		t.Fatalf("UpsertTurns fresh: %v", err)
	}
	// model：2 行同月同 model_id（NULL model_id 另 1 行验 k 归 ''）。
	if err := st.UpsertModels([]LatencyModel{
		{ID: "m1", SessionID: "s1", ModelID: sp("glm-4.7"), StartedAt: it(mk(2026, 3, 5)), InputTokens: it(10), OutputTokens: it(20)},
		{ID: "m2", SessionID: "s1", ModelID: sp("glm-4.7"), StartedAt: it(mk(2026, 3, 25)), InputTokens: it(100), OutputTokens: it(200)},
		{ID: "m3", SessionID: "s1", StartedAt: it(mk(2026, 3, 20))}, // model_id NULL
	}); err != nil {
		t.Fatalf("UpsertModels: %v", err)
	}
	// tool：2 行同月同 tool_name。
	if err := st.UpsertTools([]LatencyTool{
		{ID: "w1", SessionID: "s1", ToolName: sp("Bash"), StartedAt: it(mk(2026, 3, 5)), DurationMs: it(50)},
		{ID: "w2", SessionID: "s1", ToolName: sp("Bash"), StartedAt: it(mk(2026, 3, 25)), DurationMs: it(7)},
	}); err != nil {
		t.Fatalf("UpsertTools: %v", err)
	}

	monthly := func(scope, k, month string) (cnt, s1, s2 int64) {
		t.Helper()
		if err := db.QueryRow(`SELECT cnt,s1,s2 FROM lat_monthly WHERE scope=? AND k=? AND month=?`,
			scope, k, month).Scan(&cnt, &s1, &s2); err != nil {
			t.Fatalf("查 lat_monthly(%s,%s,%s): %v", scope, k, month, err)
		}
		return
	}

	// 第一批：cutoff1=2026-03-11（删各表 5 日行；m3=20 日留待第二批）。
	c1 := mk(2026, 3, 11)
	deleted, aggregated, err := st.ApplyRetention(c1, func() error { return nil })
	if err != nil {
		t.Fatalf("ApplyRetention c1: %v", err)
	}
	if deleted != 3 || aggregated != 3 {
		t.Fatalf("第一批应删 3 行 / 聚合 3 月组，得 %d/%d", deleted, aggregated)
	}
	if cnt, s1, s2 := monthly("turn", "", "2026-03"); cnt != 1 || s1 != 10 || s2 != 20 {
		t.Errorf("turn 第一批聚合 (cnt,s1,s2) 应 (1,10,20)，得 (%d,%d,%d)", cnt, s1, s2)
	}
	if cnt, s1, s2 := monthly("model", "glm-4.7", "2026-03"); cnt != 1 || s1 != 10 || s2 != 20 {
		t.Errorf("model 第一批聚合应 (1,10,20)，得 (%d,%d,%d)", cnt, s1, s2)
	}
	if cnt, s1, s2 := monthly("tool", "Bash", "2026-03"); cnt != 1 || s1 != 50 || s2 != 0 {
		t.Errorf("tool 第一批聚合应 (1,50,0)，得 (%d,%d,%d)", cnt, s1, s2)
	}

	// 幂等重跑同 cutoff：零删除，聚合值不变（不重复累加）。
	if deleted, aggregated, err = st.ApplyRetention(c1, func() error { return nil }); err != nil {
		t.Fatalf("重跑 c1: %v", err)
	}
	if deleted != 0 || aggregated != 0 {
		t.Fatalf("重跑应 0/0，得 %d/%d", deleted, aggregated)
	}
	if cnt, _, _ := monthly("turn", "", "2026-03"); cnt != 1 {
		t.Fatalf("重跑后 turn cnt 应仍 1（幂等），得 %d", cnt)
	}

	// 第二批：cutoff2=2026-03-31（删 20/25 日行）——同月增量累加。
	c2 := mk(2026, 3, 31)
	if deleted, _, err = st.ApplyRetention(c2, func() error { return nil }); err != nil {
		t.Fatalf("ApplyRetention c2: %v", err)
	}
	if deleted != 5 { // turn t2/t3 + model m2/m3 + tool w2
		t.Fatalf("第二批应删 5 行，得 %d", deleted)
	}
	if cnt, s1, s2 := monthly("turn", "", "2026-03"); cnt != 3 || s1 != 111 || s2 != 222 {
		t.Errorf("turn 两批合计应 (3,111,222)，得 (%d,%d,%d)", cnt, s1, s2)
	}
	if cnt, s1, s2 := monthly("model", "glm-4.7", "2026-03"); cnt != 2 || s1 != 110 || s2 != 220 {
		t.Errorf("model 两批合计应 (2,110,220)，得 (%d,%d,%d)", cnt, s1, s2)
	}
	if cnt, s1, s2 := monthly("model", "", "2026-03"); cnt != 1 {
		t.Errorf("model_id NULL 行应归 k=''（cnt=1），得 (%d,%d,%d)", cnt, s1, s2)
	}
	if cnt, s1, s2 := monthly("tool", "Bash", "2026-03"); cnt != 2 || s1 != 57 || s2 != 0 {
		t.Errorf("tool 两批合计应 (2,57,0)，得 (%d,%d,%d)", cnt, s1, s2)
	}

	// cutoff 后新行保留、不入聚合（无 2026-11 组）。
	var n int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM lat_turn_usage`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("新行应保留 1 行（err=%v n=%d）", err, n)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM lat_monthly WHERE month='2026-11'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("新行不应入聚合（err=%v n=%d）", err, n)
	}
}
