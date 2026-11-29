package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestUsageSnapshotMigration：旧版 zkb-index.db（usage_snapshot 无
// cache_write/reasoning 列）经 store.Open 幂等迁移——历史行取默认 0，
// 二次 Open 不报错，新写入路径携带新列值（含对旧行的 conflict 覆盖）。
func TestUsageSnapshotMigration(t *testing.T) {
	dataDir := t.TempDir()
	idx, err := sql.Open("sqlite", filepath.Join(dataDir, dbFileIndex))
	if err != nil {
		t.Fatal(err)
	}
	// 旧 schema：meta 带 schema_version（使 ensureSchema 探测命中跳过建表），
	// usage_snapshot 为 v1 形态（无 cache_write/reasoning）。
	for _, q := range []string{
		`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`,
		`INSERT INTO meta(key, value) VALUES ('schema_version', '1')`,
		`CREATE TABLE usage_snapshot(
			date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
			tok_in INTEGER, tok_out INTEGER, cache_read INTEGER, phantom INTEGER DEFAULT 0,
			PRIMARY KEY(date, session_id, model))`,
		`INSERT INTO usage_snapshot(date, session_id, agent_kind, model,
			tok_in, tok_out, cache_read, phantom)
			VALUES ('2026-09-08', 'sess_old', 'main', 'GLM-5.3', 100, 10, 50, 0)`,
	} {
		if _, err := idx.Exec(q); err != nil {
			t.Fatalf("建旧库 %q: %v", q, err)
		}
	}
	idx.Close()

	s, err := Open(dataDir)
	if err != nil {
		t.Fatalf("Open(迁移): %v", err)
	}
	rows, err := s.ReadUsageSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CacheWrite != 0 || rows[0].Reasoning != 0 {
		t.Fatalf("迁移后旧行=%+v want cache_write/reasoning=0", rows)
	}

	// 幂等：二次 Open（列已存在，零写路径）+ 新列写入/覆盖。
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dataDir)
	if err != nil {
		t.Fatalf("Open(二次，幂等): %v", err)
	}
	defer s2.Close()
	if err := s2.UpsertUsageSnapshots([]UsageRow{
		{Date: "2026-09-08", SessionID: "sess_old", AgentKind: "main", Model: "GLM-5.3",
			TokIn: 200, TokOut: 20, CacheRead: 80, CacheWrite: 7, Reasoning: 9, Phantom: 1},
		{Date: "2026-09-09", SessionID: "sess_new", AgentKind: "subagent", Model: "GLM-5.3",
			TokIn: 1, TokOut: 2, CacheRead: 3, CacheWrite: 4, Reasoning: 5},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = s2.ReadUsageSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]UsageRow{
		"2026-09-08|sess_old|GLM-5.3": {Date: "2026-09-08", SessionID: "sess_old",
			AgentKind: "main", Model: "GLM-5.3", TokIn: 200, TokOut: 20, CacheRead: 80,
			CacheWrite: 7, Reasoning: 9, Phantom: 1},
		"2026-09-09|sess_new|GLM-5.3": {Date: "2026-09-09", SessionID: "sess_new",
			AgentKind: "subagent", Model: "GLM-5.3", TokIn: 1, TokOut: 2, CacheRead: 3,
			CacheWrite: 4, Reasoning: 5},
	}
	if len(rows) != len(want) {
		t.Fatalf("迁移后行数=%d want %d: %+v", len(rows), len(want), rows)
	}
	for _, r := range rows {
		k := r.Date + "|" + r.SessionID + "|" + r.Model
		if w, ok := want[k]; !ok || r != w {
			t.Errorf("snapshot %s=%+v want %+v", k, r, w)
		}
	}
}

// TestReadDayModelMatrix（P5）：日×模型聚合矩阵——窗口过滤、同日多会话
// 同模型合并、同日按 in 降序、跨日升序；窗口外行排除。
func TestReadDayModelMatrix(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertUsageSnapshots([]UsageRow{
		// 09-08：glm 两会话合并 100+50=150 > claude 120。
		{Date: "2026-09-08", SessionID: "s1", AgentKind: "main", Model: "glm", TokIn: 100, TokOut: 10, CacheRead: 60},
		{Date: "2026-09-08", SessionID: "s2", AgentKind: "subagent", Model: "glm", TokIn: 50, TokOut: 5, CacheRead: 20},
		{Date: "2026-09-08", SessionID: "s3", AgentKind: "main", Model: "claude", TokIn: 120, TokOut: 30, CacheRead: 90},
		// 09-09：单模型。
		{Date: "2026-09-09", SessionID: "s1", AgentKind: "main", Model: "glm", TokIn: 7, TokOut: 1},
		// 窗口外。
		{Date: "2026-09-07", SessionID: "s9", AgentKind: "main", Model: "glm", TokIn: 999},
		{Date: "2026-09-10", SessionID: "s9", AgentKind: "main", Model: "glm", TokIn: 888},
	}); err != nil {
		t.Fatalf("灌 usage_snapshot: %v", err)
	}
	got, err := s.ReadDayModelMatrix("2026-09-08", "2026-09-09")
	if err != nil {
		t.Fatal(err)
	}
	want := []DayModelRow{
		{Date: "2026-09-08", Model: "glm", TokIn: 150, TokOut: 15, CacheRead: 80},
		{Date: "2026-09-08", Model: "claude", TokIn: 120, TokOut: 30, CacheRead: 90},
		{Date: "2026-09-09", Model: "glm", TokIn: 7, TokOut: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("矩阵行数=%d want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("矩阵[%d]=%+v want %+v", i, got[i], w)
		}
	}
}
