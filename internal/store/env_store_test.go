// env_store_test.go：kind=env 数据层往返（PutEntry→ListEntries/SearchMatch/
// SearchLike）、BumpEntryID 对 env 生效（hit_count 命中闭环）、旧 kind CHECK
// 约束库的迁移（migrateEntryKindEnv 整表重建后 env 可写且存量不丢）。
package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestEnvPutQueryRoundtrip(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	op, id, err := s.PutEntry(Payload{
		Kind: KindEnv, Shard: envShardTest, Ref: "env-1",
		Title: "从 Win 连 Mac 的方法", Summary: "ssh user@host",
		Tags: "win", Body: "ssh -p 22 user@host，密钥走 ~/.ssh/config",
	})
	if err != nil || op != OpAdd || id == "" {
		t.Fatalf("PutEntry env: op=%s id=%q err=%v", op, id, err)
	}
	entries, err := s.ListEntries(KindEnv)
	if err != nil || len(entries) != 1 || entries[0].Title != "从 Win 连 Mac 的方法" ||
		entries[0].Tags != "win" {
		t.Fatalf("ListEntries env 往返不符: %+v err=%v", entries, err)
	}
	// FTS 路径（≥3 rune）与 LIKE 路径（<3 rune）双向检索都应命中。
	for _, tc := range []struct {
		name string
		got  func() ([]Entry, error)
	}{
		{"FTS", func() ([]Entry, error) { return s.SearchMatch(KindEnv, FTSPhrase("连 Mac")) }},
		{"LIKE", func() ([]Entry, error) { return s.SearchLike(KindEnv, "%Mac%") }},
	} {
		got, err := tc.got()
		if err != nil || len(got) != 1 || got[0].EntryID != id {
			t.Fatalf("%s 检索 env: %+v err=%v", tc.name, got, err)
		}
	}
	// BumpEntryID 对 env 生效（hit_count 0→1，last_hit 非空）。
	if err := s.BumpEntryID(id, time.Now()); err != nil {
		t.Fatalf("BumpEntryID env: %v", err)
	}
	got, err := s.ListEntries(KindEnv)
	if err != nil || len(got) != 1 || got[0].HitCount != 1 || got[0].LastHit == "" {
		t.Fatalf("bump 后 env 不符: %+v err=%v", got, err)
	}
}

const envShardTest = "env"

// TestMigrateEntryKindEnv 旧 CHECK（缺 'env'）库打开即迁移：env 可写、存量
// lesson 不丢、FTS 重灌后可检索。手工构造 v2 形态旧库（meta 键在→ensureSchema
// 短路，仅 entry.kind CHECK 旧）；content 库同步种正文——Open 尾部
// migrateTagsProject 对 cpp 分片走 PutEntry 回填，缺正文会报双库不一致。
func TestMigrateEntryKindEnv(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileIndex)))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`,
		`INSERT INTO meta(key, value) VALUES ('schema_version', '2')`,
		// 旧版 entryTableCols 逐字（CHECK 缺 'env'）。
		`CREATE TABLE entry(
			id INTEGER PRIMARY KEY,
			entry_id TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL CHECK(kind IN ('lesson','knowledge')),
			shard TEXT NOT NULL,
			ref TEXT NOT NULL,
			title TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '',
			aliases TEXT NOT NULL DEFAULT '',
			date_raw TEXT NOT NULL DEFAULT '',
			date_norm TEXT NOT NULL DEFAULT '',
			hit_count INTEGER NOT NULL DEFAULT 0,
			last_hit TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','candidate','retired')),
			content_hash TEXT NOT NULL,
			tags TEXT NOT NULL DEFAULT '',
			basic INTEGER NOT NULL DEFAULT 0)`,
		`CREATE VIRTUAL TABLE entry_fts USING fts5(
			entry_id UNINDEXED, title, summary, aliases, tokenize='trigram')`,
		// v2 时代 usage_snapshot 表已在（缺其迁移链探测的表会炸后续迁移）。
		`CREATE TABLE IF NOT EXISTS usage_snapshot(
			date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
			tok_in INTEGER, tok_out INTEGER, cache_read INTEGER,
			cache_write INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0,
			phantom INTEGER DEFAULT 0,
			PRIMARY KEY(date, session_id, model))`,
		`INSERT INTO entry(entry_id, kind, shard, ref, title, content_hash)
		 VALUES ('zb_mig_1', 'lesson', 'cpp', '1', '迁移前旧条目', 'abc')`,
		`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases)
		 SELECT id, entry_id, title, summary, aliases FROM entry`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("构造旧库: %v", err)
		}
	}
	// content 库同形种正文（tag 回填走 PutEntry 校验双库一致性）。
	cdb, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileContent)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cdb.Exec(`CREATE TABLE content(
		entry_id TEXT PRIMARY KEY, body TEXT NOT NULL, updated INTEGER NOT NULL)`); err != nil {
		t.Fatalf("构造旧 content 库: %v", err)
	}
	if _, err := cdb.Exec(`INSERT INTO content VALUES ('zb_mig_1', '旧条目正文', 0)`); err != nil {
		t.Fatalf("种旧正文: %v", err)
	}
	cdb.Close()
	db.Close()

	s, err := Open(dir) // 触发 migrateEntryKindEnv 整表重建
	if err != nil {
		t.Fatalf("旧库 Open（迁移）: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	// 存量 lesson 不丢。
	lessons, err := s.ListEntries(KindLesson)
	if err != nil || len(lessons) != 1 || lessons[0].EntryID != "zb_mig_1" {
		t.Fatalf("迁移后存量 lesson 丢失: %+v err=%v", lessons, err)
	}
	// env 可写（旧 CHECK 下此调用必炸 CHECK constraint）。
	if _, _, err := s.PutEntry(Payload{
		Kind: KindEnv, Shard: "env", Ref: "env-1",
		Title: "迁移后新增", Summary: "ok", Body: "body",
	}); err != nil {
		t.Fatalf("迁移后写 env: %v", err)
	}
	// FTS 重灌后新旧条目均可检索。
	got, err := s.SearchMatch(KindLesson, FTSPhrase("迁移前旧条目"))
	if err != nil || len(got) != 1 {
		t.Fatalf("迁移后 FTS 检索旧条目: %+v err=%v", got, err)
	}
	got, err = s.SearchMatch(KindEnv, FTSPhrase("迁移后新增"))
	if err != nil || len(got) != 1 {
		t.Fatalf("迁移后 FTS 检索 env: %+v err=%v", got, err)
	}
}
