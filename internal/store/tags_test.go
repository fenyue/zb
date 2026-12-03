// tags_test.go：标签体系专项——种子/受控校验/迁移幂等（列不重加、回填
// 不重发、锚定不改写）/noop 判定含 tags/ListEntriesByTags 三态。
package store

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTagSeedsAndList(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	tags, err := s.ListTags()
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != len(builtinTags) {
		t.Fatalf("种子应 %d 条，得 %d", len(builtinTags), len(tags))
	}
	bySlug := map[string]Tag{}
	for _, tg := range tags {
		bySlug[tg.Slug] = tg
	}
	for _, want := range []struct{ slug, kind string }{
		{"cpp", "language"}, {"golang", "language"}, {"rust", "language"}, {"python", "language"},
		{"webui", "domain"},
		{"zb", "tool"}, {"toolchain", "tool"},
		{"windows", "platform"}, {"macos", "platform"},
		{TagWontfix, "disposition"},
	} {
		got, ok := bySlug[want.slug]
		if !ok || got.Kind != want.kind || got.Name == "" || !got.Builtin {
			t.Errorf("种子 %s 不符: %+v（在表=%v）", want.slug, got, ok)
		}
	}
	if _, ok := bySlug["general"]; ok {
		t.Error("general 不是标签（空 tags 即通用），不得入表")
	}
}

func TestValidateTags(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	if err := s.ValidateTags(""); err != nil {
		t.Errorf("空串（=通用）应通过: %v", err)
	}
	if err := s.ValidateTags("cpp,golang"); err != nil {
		t.Errorf("合法组合应通过: %v", err)
	}
	if err := s.ValidateTags("cpp, 自由文字"); err == nil || !strings.Contains(err.Error(), "未知标签") {
		t.Errorf("未知 slug 应 fail-closed 报未知标签，得 %v", err)
	}
	if err := s.ValidateTags("zzz"); err == nil || !strings.Contains(err.Error(), "未知标签") {
		t.Errorf("未知 slug 应 fail-closed 报未知标签，得 %v", err)
	}
}

func TestFilterTags(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	eq := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}
	cases := []struct {
		name        string
		in          string
		wantValid   []string
		wantUnknown []string
	}{
		{"空串", "", nil, nil},
		{"纯空白与空项", " ,  , ", nil, nil},
		{"全合法含空白", " cpp , golang , windows ", []string{"cpp", "golang", "windows"}, nil},
		{"重复合法沿用 SplitTags", "cpp,cpp", []string{"cpp", "cpp"}, nil},
		{"混有未知", "windows, go, cpp, zcode", []string{"windows", "cpp"}, []string{"go", "zcode"}},
		{"全未知含大小写不符", "go, Windows, 自由文字", nil, []string{"go", "Windows", "自由文字"}},
	}
	for _, tc := range cases {
		valid, unknown, err := s.FilterTags(tc.in)
		if err != nil {
			t.Fatalf("%s: FilterTags(%q) 报错: %v", tc.name, tc.in, err)
		}
		if !eq(valid, tc.wantValid) || !eq(unknown, tc.wantUnknown) {
			t.Errorf("%s: FilterTags(%q)=(%v, %v)，期望 (%v, %v)",
				tc.name, tc.in, valid, unknown, tc.wantValid, tc.wantUnknown)
		}
	}
}

// TestPutEntryNoopIncludesTags：noop 等价判定覆盖 tags/basic——标签变化即
// update（留痕），全同则零写入。
func TestPutEntryNoopIncludesTags(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	p := Payload{Kind: KindLesson, Shard: "cpp", Ref: "1", Title: "t", Body: "b", Tags: "cpp"}
	if op, _, err := s.PutEntry(p); err != nil || op != OpAdd {
		t.Fatalf("add: op=%s err=%v", op, err)
	}
	if op, _, err := s.PutEntry(p); err != nil || op != "noop" {
		t.Fatalf("全同重放应 noop: op=%s err=%v", op, err)
	}
	p.Tags = "cpp,experiment"
	if op, _, err := s.PutEntry(p); err != nil || op != OpUpdate {
		t.Fatalf("tags 变化应 update: op=%s err=%v", op, err)
	}
	p.Tags, p.Basic = "cpp,experiment", true
	if op, _, err := s.PutEntry(p); err != nil || op != OpUpdate {
		t.Fatalf("basic 变化应 update: op=%s err=%v", op, err)
	}
	e, err := s.ListShard("cpp")
	if err != nil || len(e) != 1 || e[0].Tags != "cpp,experiment" || !e[0].Basic {
		t.Fatalf("落库不符: %+v err=%v", e, err)
	}
	// bump 保留标签不变量。
	if _, err := s.BumpLesson("cpp", "1", time.Now()); err != nil {
		t.Fatal(err)
	}
	e, _ = s.ListShard("cpp")
	if e[0].Tags != "cpp,experiment" || !e[0].Basic || e[0].HitCount != 1 {
		t.Fatalf("bump 后标签被抹: %+v", e[0])
	}
}

func TestListEntriesByTags(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	mk := func(shard, ref, tags string) {
		t.Helper()
		if _, _, err := s.PutEntry(Payload{Kind: KindLesson, Shard: shard, Ref: ref,
			Title: "t" + ref, Body: "b" + ref, Tags: tags}); err != nil {
			t.Fatal(err)
		}
	}
	mk("general", "1", "")              // 通用
	mk("cpp", "2", "cpp")               // 命中
	mk("experiment", "3", "experiment") // 不命中
	mk("misc", "4", "cpp,toolchain")    // 多标签命中

	got, err := s.ListEntriesByTags(KindLesson, "cpp")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]bool{}
	for _, e := range got {
		refs[e.Ref] = true
	}
	if !refs["1"] || !refs["2"] || !refs["4"] || refs["3"] {
		t.Fatalf("cpp 作用域 eligible 不符: %+v（通用/命中入选，experiment 排除）", got)
	}
	// 空作用域（通用项目）：仅空 tags 条目入选。
	got, err = s.ListEntriesByTags(KindLesson, "")
	if err != nil || len(got) != 1 || got[0].Ref != "1" {
		t.Fatalf("空作用域应只剩通用条目: %+v err=%v", got, err)
	}
}

// TestTagsMigrationIdempotent：真旧 schema 库（entry 无 tags/basic 列）经
// Open 迁移——列补齐、shard 回填逐条留痕；二次 Open 列不重加、changelog
// 零追加（幂等，领域致命项 3）。
func TestTagsMigrationIdempotent(t *testing.T) {
	dir := t.TempDir()
	idx, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileIndex)))
	if err != nil {
		t.Fatal(err)
	}
	oldDDL := []string{
		`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`,
		`INSERT INTO meta(key, value) VALUES ('schema_version', '1')`,
		// v1 就有的伴随表（migrateUsageSnapshot/candidate 前置依赖；真旧库恒在）。
		`CREATE TABLE usage_snapshot(
			date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
			tok_in INTEGER, tok_out INTEGER, cache_read INTEGER, phantom INTEGER DEFAULT 0,
			PRIMARY KEY(date, session_id, model))`,
		`CREATE TABLE candidate(
			id INTEGER PRIMARY KEY, source_session TEXT, signature TEXT NOT NULL,
			draft TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'candidate', created TEXT NOT NULL)`,
		`CREATE TABLE entry(
			id INTEGER PRIMARY KEY, entry_id TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL CHECK(kind IN ('lesson','knowledge')),
			shard TEXT NOT NULL, ref TEXT NOT NULL, title TEXT NOT NULL,
			summary TEXT NOT NULL DEFAULT '', aliases TEXT NOT NULL DEFAULT '',
			date_raw TEXT NOT NULL DEFAULT '', date_norm TEXT NOT NULL DEFAULT '',
			hit_count INTEGER NOT NULL DEFAULT 0, last_hit TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','candidate','retired')),
			content_hash TEXT NOT NULL, UNIQUE(kind, shard, ref))`,
		`CREATE VIRTUAL TABLE entry_fts USING fts5(
			entry_id UNINDEXED, title, summary, aliases, tokenize='trigram')`,
	}
	// 2 条命中映射分片（cpp/zcode）+1 条 general（不动）。
	oldRows := []struct{ shard, ref, title string }{
		{"cpp", "7", "旧cpp"}, {"zcode", "16", "旧zcode"}, {"general", "27", "旧通用"},
	}
	for _, q := range oldDDL {
		if _, err := idx.Exec(q); err != nil {
			t.Fatalf("建旧库: %v", err)
		}
	}
	for i, r := range oldRows {
		eid := "zb_old_" + r.shard
		if _, err := idx.Exec(
			`INSERT INTO entry(entry_id, kind, shard, ref, title, content_hash) VALUES (?,?,?,?,?,?)`,
			eid, KindLesson, r.shard, r.ref, r.title, "h"+r.ref); err != nil {
			t.Fatal(err)
		}
		if _, err := idx.Exec(
			`INSERT INTO entry_fts(rowid, entry_id, title) VALUES (?,?,?)`, i+1, eid, r.title); err != nil {
			t.Fatal(err)
		}
	}
	idx.Close()
	// content 库 + changelog 旧行（add 事件）：回填走 PutEntry 需要正文在位。
	cont, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileContent)))
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range contentSchema {
		if _, err := cont.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range oldRows {
		if _, err := cont.Exec(
			`INSERT INTO content(entry_id, body, updated) VALUES (?,?,0)`,
			"zb_old_"+r.shard, "body-"+r.shard); err != nil {
			t.Fatal(err)
		}
	}
	cont.Close()
	var logLines []string
	for _, r := range oldRows {
		ev := Event{TS: "2026-09-01T00:00:00Z", Op: OpAdd, EntryID: "zb_old_" + r.shard,
			Payload: Payload{Kind: KindLesson, Shard: r.shard, Ref: r.ref,
				Title: r.title, ContentHash: "h" + r.ref, Body: "body-" + r.shard}}
		line, _ := json.Marshal(ev)
		logLines = append(logLines, string(line))
	}
	if err := os.WriteFile(filepath.Join(dir, logFile), []byte(strings.Join(logLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 第一次 Open：迁移 + 回填 2 条（cpp→cpp、zcode→zb），各产 1 条 update 事件。
	s1, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(旧库迁移): %v", err)
	}
	entries, err := s1.ListEntries(KindLesson)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch e.Shard {
		case "cpp":
			if e.Tags != "cpp" {
				t.Errorf("cpp 回填不符: %+v", e)
			}
		case "zcode":
			if e.Tags != "zb" {
				t.Errorf("zcode→zb 回填不符: %+v", e)
			}
		case "general":
			if e.Tags != "" {
				t.Errorf("general 不动（空=通用）: %+v", e)
			}
		}
	}
	evs, err := s1.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 5 { // 3 add + 2 回填 update
		t.Fatalf("迁移后事件应 5（3 add+2 回填），得 %d", len(evs))
	}
	// entry 列齐（PRAGMA 幂等探测面）。
	ok, err := entryColumnsPresent(s1.index, "tags", "basic")
	if err != nil || !ok {
		t.Fatalf("列探测: ok=%v err=%v", ok, err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// 第二次 Open：幂等——changelog 零追加、列不重加（无报错即证）。
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("二次 Open: %v", err)
	}
	defer s2.Close()
	evs2, err := s2.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs2) != 5 {
		t.Fatalf("二次 Open 幂等失败：事件 %d ≠ 5", len(evs2))
	}
}

// TestBackfillAnchorProtectsExplicitGeneric：回填一次性锚定后，add 不带
// --tags 的显式通用语义不被下次 Open 静默改写（reviewer P1.1 回归守卫——
// 旧数据状态判定会把这类行误判为「未回填完」而改写）。
func TestBackfillAnchorProtectsExplicitGeneric(t *testing.T) {
	dir := t.TempDir()
	s1, err := Open(dir) // Open#1：迁移（回填 0 行）+ 置锚定标记
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s1.PutEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "9",
		Title: "t", Body: "b"}); err != nil { // 显式通用：不带 tags
		t.Fatal(err)
	}
	evBefore, err := s1.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(dir) // Open#2：标记在 → 零回填零改写
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	entries, err := s2.ListShard("cpp")
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries: %+v err=%v", entries, err)
	}
	if entries[0].Tags != "" {
		t.Fatalf("显式通用语义被改写为 %q（锚定失效）", entries[0].Tags)
	}
	evAfter, err := s2.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evAfter) != len(evBefore) {
		t.Fatalf("Open#2 应零事件：before=%d after=%d", len(evBefore), len(evAfter))
	}
}

// TestTagKindDispositionRebuild：旧 tag 表 CHECK 无 disposition 的库 Open 即
// 整表重建迁移——wontfix(disposition) 种子可写入、旧内置行与自定义行原样
// 保留、二次 Open 幂等（tag_old 无残留、行数与事件不漂移）。手工构造 v2
// 形态旧库（meta schema_version 键在 → ensureSchema 短路，仅 tag DDL 旧）。
func TestTagKindDispositionRebuild(t *testing.T) {
	dir := t.TempDir()
	idx, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileIndex)))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`,
		`INSERT INTO meta(key, value) VALUES ('schema_version', '2')`,
		// 伴随表取新形态（列齐 → 各增量迁移零写返回）。
		`CREATE TABLE usage_snapshot(
			date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
			tok_in INTEGER, tok_out INTEGER, cache_read INTEGER,
			cache_write INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0,
			phantom INTEGER DEFAULT 0,
			PRIMARY KEY(date, session_id, model))`,
		`CREATE TABLE candidate(
			id INTEGER PRIMARY KEY, source_session TEXT, signature TEXT NOT NULL,
			draft TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'candidate', created TEXT NOT NULL,
			note TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'lesson')`,
		`CREATE TABLE entry(` + entryTableCols + `)`,
		`CREATE VIRTUAL TABLE entry_fts USING fts5(
			entry_id UNINDEXED, title, summary, aliases, tokenize='trigram')`,
		// 旧 tag DDL 逐字（CHECK 无 disposition）。
		`CREATE TABLE tag(
			slug TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			kind TEXT NOT NULL CHECK(kind IN ('language','domain','tool','platform')),
			builtin INTEGER NOT NULL DEFAULT 1)`,
	} {
		if _, err := idx.Exec(stmt); err != nil {
			t.Fatalf("构造旧库: %v", err)
		}
	}
	// 旧库「其余全就位」形态：11 条旧内置种子+1 条自定义（nTag 达
	// len(builtinTags)）+ 回填锚定已置——若 tagsMigrationDone 缺「DDL 含
	// disposition」判定即误判完成、跳过重建（本测试的判别点：wontfix 缺失）。
	for _, tg := range builtinTags {
		if tg.Slug == TagWontfix {
			continue
		}
		if _, err := idx.Exec(
			`INSERT INTO tag(slug, name, kind, builtin) VALUES (?,?,?,1)`,
			tg.Slug, tg.Name, tg.Kind); err != nil {
			t.Fatalf("种旧内置标签 %s: %v", tg.Slug, err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO tag(slug, name, kind, builtin) VALUES ('mycustom','自定义标签','domain',0)`,
		`INSERT INTO meta(key, value) VALUES ('tags_backfill_done','1')`,
	} {
		if _, err := idx.Exec(stmt); err != nil {
			t.Fatalf("构造旧库尾部: %v", err)
		}
	}
	idx.Close()

	s1, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(旧 tag DDL 迁移): %v", err)
	}
	tags, err := s1.ListTags()
	if err != nil {
		t.Fatalf("ListTags: %v", err)
	}
	bySlug := map[string]Tag{}
	for _, tg := range tags {
		bySlug[tg.Slug] = tg
	}
	if len(tags) != len(builtinTags)+1 { // 内置种子 + 1 条自定义
		t.Fatalf("迁移后应 %d 条（内置 %d+自定义 1），得 %d: %+v",
			len(builtinTags)+1, len(builtinTags), len(tags), tags)
	}
	if wf, ok := bySlug[TagWontfix]; !ok || wf.Kind != "disposition" || !wf.Builtin || wf.Name == "" {
		t.Fatalf("wontfix 种子不符: %+v（在表=%v）", wf, ok)
	}
	if cpp, ok := bySlug["cpp"]; !ok || cpp.Name != "C++ 编程" || cpp.Kind != "language" || !cpp.Builtin {
		t.Fatalf("旧内置行丢失/变形: %+v（在表=%v）", cpp, ok)
	}
	if custom, ok := bySlug["mycustom"]; !ok || custom.Name != "自定义标签" || custom.Kind != "domain" || custom.Builtin {
		t.Fatalf("自定义行丢失/变形（builtin 标志须保留 0）: %+v（在表=%v）", custom, ok)
	}
	// 新 CHECK 生效：disposition 类可插入；wontfix 条目可正常入库。
	if _, err := s1.index.Exec(
		`INSERT INTO tag(slug, name, kind, builtin) VALUES ('mywontfix','自定义处置','disposition',0)`); err != nil {
		t.Fatalf("disposition 类标签应可插入（新 CHECK）: %v", err)
	}
	if op, _, err := s1.PutEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "9",
		Title: "已知问题", Body: "b", Tags: TagWontfix}); err != nil || op != OpAdd {
		t.Fatalf("wontfix 条目入库: op=%s err=%v", op, err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// 二次 Open：幂等——行数不变（自定义 2 条）、tag_old 无残留、事件不追加。
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("二次 Open: %v", err)
	}
	defer s2.Close()
	tags2, err := s2.ListTags()
	if err != nil {
		t.Fatal(err)
	}
	if len(tags2) != len(builtinTags)+2 {
		t.Fatalf("二次 Open 行数漂移: %d（期望 %d）: %+v", len(tags2), len(builtinTags)+2, tags2)
	}
	if has, err := tableExists(s2.index, "tag_old"); err != nil || has {
		t.Fatalf("tag_old 残留: has=%v err=%v", has, err)
	}
	evs, err := s2.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 { // 仅 s1 的 1 条 add；迁移/种子/二次 Open 零事件
		t.Fatalf("事件应恒 1（迁移零 changelog），得 %d", len(evs))
	}
}
