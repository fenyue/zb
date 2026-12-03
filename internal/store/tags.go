// tags.go：项目标签体系（受控词表 + entry.tags/basic 双列）。
//
// 设计要点（2026-09-13 立项；同日定案变更：项目类型不落库——探测规则确定性
// =结果一致，项目↔类型绑定要动态，只有条目与类型绑定）：
//   - 标签是受控枚举（tag 表内置种子），禁自由文字——描述差异会破坏按类型检索；
//     general 不是标签，entry.tags 空=通用（恒入选注入）。
//   - 项目标签每次会话实时探测（internal/inject），store 只管词表与条目侧。
//   - 迁移幂等（领域致命项 3）：重复 Open 零写返回——列不重加、回填不重发。
//   - shard→tags 一次性回填走 PutEntry（OpUpdate 自动落 changelog 留痕）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Tag 是 tag 表一行（受控词表）。
type Tag struct {
	Slug    string // 'cpp','golang','webui','zb',... 受控标签 slug
	Name    string // 中文名
	Kind    string // language | domain | tool | platform
	Builtin bool
}

// TagWontfix 是处置类标签「已知不处理」：条目可被标记为偶发/上游/不修，
// 仍可被正常检索命中（tags 不参与查询面过滤）；lessonsText 展示层追加
// 处置语，posttool 失败注入侧优先候选（2026-12-03 已知问题库）。
const TagWontfix = "wontfix"

// builtinTags 是内置受控词表种子（general 不入表——空 tags 即通用）。
// 新增标签须在此追加并同步 indexSchema 后的种子插入（INSERT OR IGNORE 幂等）。
var builtinTags = []Tag{
	{"cpp", "C++ 编程", "language", true},
	{"golang", "Golang 编程", "language", true},
	{"rust", "Rust 编程", "language", true},
	{"python", "Python 编程", "language", true},
	{"webui", "网页界面设计", "domain", true},
	{"zb", "zb 工具链", "tool", true},
	{"toolchain", "构建工具链", "tool", true},
	{"windows", "Windows 平台", "platform", true},
	{"macos", "macOS 平台", "platform", true},
	{TagWontfix, "已知不处理", "disposition", true},
}

// shardTagBackfill 是旧库 shard→tags 的一次性回填映射（仅 entry.tags 为空
// 且命中映射的行；general→不动，空=通用）。zcode 分片映射到 zb 标签。
var shardTagBackfill = map[string]string{
	"cpp": "cpp", "zcode": "zb",
	"toolchain": "toolchain", "windows": "windows",
}

// tagsProjectSchema 是 tag 表 DDL（indexSchema 新库直建共用；旧库经
// migrateTagsProject 幂等补齐——IF NOT EXISTS 幂等）。project 表已随
// 定案变更废弃：迁移体 DROP TABLE IF EXISTS project 清历史死表（真库
// 该表已空、changelog 无 project 事件，删除零兼容负担）。
var tagsProjectSchema = []string{
	`CREATE TABLE IF NOT EXISTS tag(
		slug TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		kind TEXT NOT NULL CHECK(kind IN ('language','domain','tool','platform','disposition')),
		builtin INTEGER NOT NULL DEFAULT 1
	)`,
}

// SplitTags 拆逗号分隔标签串（容忍空白；空串返回 nil）。
func SplitTags(tags string) []string {
	var out []string
	for _, t := range strings.Split(tags, ",") {
		if v := strings.TrimSpace(t); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// MatchTags 报告 entryTags 是否对 scopeTags（项目标签集）eligible：
// entry.tags 空=通用恒入选；非空则任一 slug 落在 scope 内即入选。
func MatchTags(entryTags string, scope []string) bool {
	if entryTags == "" {
		return true
	}
	scopeSet := make(map[string]bool, len(scope))
	for _, t := range scope {
		scopeSet[t] = true
	}
	for _, t := range SplitTags(entryTags) {
		if scopeSet[t] {
			return true
		}
	}
	return false
}

// hasTag 查 tag 表判断单个 slug 是否在受控词表内（ValidateTags 与 FilterTags
// 共用同一查询，保证严格校验与放宽过滤同源）。
func (s *Store) hasTag(slug string) (bool, error) {
	var one int
	err := s.index.QueryRow(`SELECT 1 FROM tag WHERE slug=?`, slug).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ValidateTags 受控校验（fail-closed，领域致命项 2）：逗号分隔 slug 逐个
// 查 tag 表，未知 slug 报错拒绝执行，防自由文字回流破坏匹配。空串通过
// （=通用）。
func (s *Store) ValidateTags(tags string) error {
	slugs := SplitTags(tags)
	if len(slugs) == 0 {
		return nil
	}
	for _, slug := range slugs {
		ok, err := s.hasTag(slug)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("未知标签 %q（受控词表外；zb tags 查全表）", slug)
		}
	}
	return nil
}

// FilterTags 按受控词表（tag 表）将逗号分隔标签拆为合法子集与未知子集，
// 沿用 SplitTags 归一化（去空项、TrimSpace、保原序）。与 ValidateTags
// 共用 tag 表查询，供放宽路径丢弃未知标签并提示。
func (s *Store) FilterTags(tags string) (valid, unknown []string, err error) {
	slugs := SplitTags(tags)
	if len(slugs) == 0 {
		return nil, nil, nil
	}
	for _, slug := range slugs {
		ok, err := s.hasTag(slug)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			valid = append(valid, slug)
		} else {
			unknown = append(unknown, slug)
		}
	}
	return valid, unknown, nil
}

// ListTags 列出受控词表全量（按 slug 序）。
func (s *Store) ListTags() ([]Tag, error) {
	rows, err := s.index.Query(`SELECT slug, name, kind, builtin FROM tag ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tag
	for rows.Next() {
		var t Tag
		var builtin int
		if err := rows.Scan(&t.Slug, &t.Name, &t.Kind, &builtin); err != nil {
			return nil, err
		}
		t.Builtin = builtin != 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListEntriesByTags 列举某 kind 的 eligible 条目：entry.tags 空=通用恒入选，
// 非空则与 tags（逗号分隔项目标签集）任一交集即入选。
func (s *Store) ListEntriesByTags(kind, tags string) ([]Entry, error) {
	scope := SplitTags(tags)
	entries, err := s.ListEntries(kind)
	if err != nil {
		return nil, err
	}
	out := entries[:0:0]
	for _, e := range entries {
		if MatchTags(e.Tags, scope) {
			out = append(out, e)
		}
	}
	return out, nil
}

// migrateTagsProject 是 tag/project 体系的幂等迁移入口（Open 尾部挂载，
// 此时 changelog 已打开——回填走 PutEntry 需要 appendEvent）。
//
// 冷路径零写（领域致命项：Open 只读场景不拿写锁）：全就位判定 = tag 表
// DDL 含 disposition + 两表在 + entry 列齐 + 种子在 + 回填完毕，任一探测
// 只读；不满足才执行写迁移（IF NOT EXISTS / OR IGNORE / PRAGMA 缺列才
// ALTER，逐项幂等）。
func (s *Store) migrateTagsProject() error {
	ok, err := s.tagsMigrationDone()
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	// tag.kind CHECK 升级（旧 CHECK 无 disposition）：SQLite 不能改 CHECK，
	// 整表重建+搬数；中断残留 tag_old 同在此收敛（单事务）。
	if err := s.migrateTagKind(); err != nil {
		return err
	}
	for _, ddl := range tagsProjectSchema {
		if _, err := s.index.Exec(ddl); err != nil {
			return fmt.Errorf("建 tag 表: %w", err)
		}
	}
	// 清定案前版本的 project 死表（幂等；真库该表已空、无关联事件）。
	if _, err := s.index.Exec(`DROP TABLE IF EXISTS project`); err != nil {
		return fmt.Errorf("清 project 死表: %w", err)
	}
	for _, t := range builtinTags {
		if _, err := s.index.Exec(
			`INSERT OR IGNORE INTO tag(slug, name, kind, builtin) VALUES (?,?,?,1)`,
			t.Slug, t.Name, t.Kind); err != nil {
			return fmt.Errorf("种子标签 %s: %w", t.Slug, err)
		}
	}
	// entry 加列+回填：entry 表存在的库才做（部分测试库无 entry 表，跳过）。
	hasEntry, err := tableExists(s.index, "entry")
	if err != nil {
		return err
	}
	if hasEntry {
		if err := addEntryColumns(s.index, []struct{ col, ddl string }{
			{"tags", `ALTER TABLE entry ADD COLUMN tags TEXT NOT NULL DEFAULT ''`},
			{"basic", `ALTER TABLE entry ADD COLUMN basic INTEGER NOT NULL DEFAULT 0`},
		}); err != nil {
			return err
		}
		// 回填放最后：列齐了才能 PutEntry 带 tags。
		if _, err := s.backfillShardTags(); err != nil {
			return fmt.Errorf("回填 shard→tags: %w", err)
		}
	}
	return nil
}

// migrateTagKind 把 tag.kind 的 CHECK 升级为含 'disposition'（SQLite 无法
// ALTER 修改 CHECK，只能整表重建）。全程单事务（任一步失败整体回滚，下次
// Open 按残留态重入收敛）：
//   - 新 DDL 就位且无 tag_old 残留 → 零写返回；
//   - 旧 DDL（CHECK 无 disposition）→ 改名腾位 → 建新表 → 搬数 → 删旧表 →
//     种子（INSERT OR IGNORE）；
//   - 崩溃残留（tag_old 在：改名后未建/未搬完）→ 不重复改名，建表后
//     INSERT OR IGNORE 补齐并删 tag_old。
//
// 搬数不过滤 kind：旧表只可能含旧 CHECK 的合法值，新 CHECK 是超集。
func (s *Store) migrateTagKind() error {
	ddl, err := tableSQL(s.index, "tag")
	if err != nil {
		return fmt.Errorf("探测 tag 表 DDL: %w", err)
	}
	hasOld, err := tableExists(s.index, "tag_old")
	if err != nil {
		return err
	}
	upgraded := strings.Contains(ddl, "disposition")
	if upgraded && !hasOld {
		return nil
	}
	tx, err := s.index.Begin()
	if err != nil {
		return fmt.Errorf("tag 表重建事务: %w", err)
	}
	defer tx.Rollback()
	switch {
	case ddl != "" && !hasOld:
		if _, err := tx.Exec(`ALTER TABLE tag RENAME TO tag_old`); err != nil {
			return fmt.Errorf("tag 表腾位改名: %w", err)
		}
		hasOld = true
	case ddl != "" && hasOld && !upgraded:
		// 双表残留（中断+外部干预才可能）：旧 tag 行并入 tag_old 后丢弃，
		// 统一走重建路径，避免旧 CHECK 表原地保留导致下次 Open 再迁。
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO tag_old(slug, name, kind, builtin)
			 SELECT slug, name, kind, builtin FROM tag`); err != nil {
			return fmt.Errorf("并入双表残留 tag 行: %w", err)
		}
		if _, err := tx.Exec(`DROP TABLE tag`); err != nil {
			return fmt.Errorf("丢弃双表残留 tag 表: %w", err)
		}
	}
	for _, ddl := range tagsProjectSchema {
		if _, err := tx.Exec(ddl); err != nil {
			return fmt.Errorf("重建 tag 表: %w", err)
		}
	}
	if hasOld {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO tag(slug, name, kind, builtin)
			 SELECT slug, name, kind, builtin FROM tag_old`); err != nil {
			return fmt.Errorf("搬迁 tag 旧数据: %w", err)
		}
		if _, err := tx.Exec(`DROP TABLE tag_old`); err != nil {
			return fmt.Errorf("清 tag_old 残留: %w", err)
		}
	}
	for _, t := range builtinTags {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO tag(slug, name, kind, builtin) VALUES (?,?,?,1)`,
			t.Slug, t.Name, t.Kind); err != nil {
			return fmt.Errorf("种子标签 %s: %w", t.Slug, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("tag 表重建提交: %w", err)
	}
	return nil
}

// tableExists 只读探测表是否存在。
func tableExists(db *sql.DB, name string) (bool, error) {
	var one int
	err := db.QueryRow(
		`SELECT 1 FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// tableSQL 只读探测表 DDL（表不存在返回空串）。
func tableSQL(db *sql.DB, name string) (string, error) {
	var ddl string
	err := db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return ddl, nil
}

// tagsMigrationDone 只读探测迁移是否全部就位（零写返回的前提）。
func (s *Store) tagsMigrationDone() (bool, error) {
	ddl, err := tableSQL(s.index, "tag")
	if err != nil {
		return false, err
	}
	if ddl == "" {
		return false, nil
	}
	// tag.kind CHECK 必须已含 disposition：缺此判定旧库重建迁移永不执行
	//（migrateTagKind 是唯一入口）。
	if !strings.Contains(ddl, "disposition") {
		return false, nil
	}
	// 重建中断残留（tag_old 在）→ 未就位，迁移体负责搬数并清除。
	if has, err := tableExists(s.index, "tag_old"); err != nil || has {
		return false, err
	}
	var nTag int
	if err := s.index.QueryRow(`SELECT count(*) FROM tag`).Scan(&nTag); err != nil {
		return false, err
	}
	// 定案前版本的 project 死表残留 → 未就位（迁移体负责 DROP 清除）。
	if has, err := tableExists(s.index, "project"); err != nil || has {
		return false, err
	}
	if nTag < len(builtinTags) {
		return false, nil
	}
	// entry 表不存在（部分测试库/极端缺表库）→ entry 侧无事可做：tag/project
	// 与种子已验证就位，视为迁移完成（entry 建表是 ensureSchema 职责）。
	hasEntry, err := tableExists(s.index, "entry")
	if err != nil || !hasEntry {
		return true, err
	}
	has, err := entryColumnsPresent(s.index, "tags", "basic")
	if err != nil || !has {
		return false, err
	}
	// 回填完毕 = meta 一次性锚定标记。数据状态判定（tags 空+shard 命中=未完）
	// 已废弃：用户日后 add 不带 --tags 的显式通用语义会被下次 Open 静默改写
	//（reviewer P1.1）。
	return metaFlagSet(s.index, "tags_backfill_done")
}

// metaFlagSet 只读探测 meta 标记键是否已置位。
func metaFlagSet(db *sql.DB, key string) (bool, error) {
	var one int
	err := db.QueryRow(`SELECT 1 FROM meta WHERE key=?`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// entryColumnsPresent 只读探测 entry 表列是否齐备。
func entryColumnsPresent(db *sql.DB, cols ...string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(entry)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, c := range cols {
		if !existing[c] {
			return false, nil
		}
	}
	return true, nil
}

// addEntryColumns 是缺列才 ALTER 的幂等加列（migrateUsageSnapshot 同款样板）。
func addEntryColumns(db *sql.DB, migrations []struct{ col, ddl string }) error {
	rows, err := db.Query(`PRAGMA table_info(entry)`)
	if err != nil {
		return fmt.Errorf("探测 entry 列: %w", err)
	}
	defer rows.Close()
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("探测 entry 列行: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("探测 entry 列读取: %w", err)
	}
	for _, m := range migrations {
		if existing[m.col] {
			continue
		}
		if _, err := db.Exec(m.ddl); err != nil {
			return fmt.Errorf("加列 %s: %w", m.col, err)
		}
	}
	return nil
}

// backfillShardTags 把旧库 shard 映射的条目回填 tags（仅 entry.tags 为空且
// shard 命中映射；general→不动）。走 PutEntry → OpUpdate 逐条落 changelog
// 留痕。
//
// 一次性锚定（reviewer P1.1）：meta 标记 tags_backfill_done 前置判定——
// 标记在即零工作（用户日后 add 不带 --tags 的显式通用语义不被改写）；
// 标记后置于全部回填成功，且与「无剩余回填行」校验同事务——崩溃中断
// （标记未置）后重跑按 SELECT 条件续传剩余行，语义完整。
func (s *Store) backfillShardTags() (int, error) {
	done, err := metaFlagSet(s.index, "tags_backfill_done")
	if err != nil {
		return 0, err
	}
	if done {
		return 0, nil
	}
	rows, err := s.index.Query(
		`SELECT ` + entryCols + ` FROM entry
		 WHERE tags='' AND shard IN ('cpp','experiment','zcode','toolchain','windows')`)
	if err != nil {
		return 0, err
	}
	var pending []Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	n := 0
	for _, e := range pending {
		tag, ok := shardTagBackfill[e.Shard]
		if !ok {
			continue
		}
		body, okBody, err := s.GetBody(e.EntryID)
		if err != nil {
			return n, err
		}
		if !okBody {
			return n, fmt.Errorf("回填 %s#%s 缺正文（entry_id=%s，双库不一致）", e.Shard, e.Ref, e.EntryID)
		}
		if _, _, err := s.PutEntry(Payload{
			Kind: e.Kind, Shard: e.Shard, Ref: e.Ref, Title: e.Title,
			Summary: e.Summary, Aliases: e.Aliases,
			DateRaw: e.DateRaw, DateNorm: e.DateNorm,
			HitCount: e.HitCount, LastHit: e.LastHit,
			Tags: tag, Basic: e.Basic, Body: body,
		}); err != nil {
			return n, err
		}
		n++
	}

	// 置标记：与完整性校验（无剩余待回填行）同事务，校验不过即不置标记
	//（fail-closed，下次 Open 重入续传）。理论不可达——本函数在 Open 迁移
	// 路径串行执行，与用户写入无并发窗口。
	tx, err := s.index.Begin()
	if err != nil {
		return n, err
	}
	defer tx.Rollback()
	var remain int
	if err := tx.QueryRow(
		`SELECT count(*) FROM entry WHERE tags='' AND shard IN ('cpp','experiment','zcode','toolchain','windows')`).
		Scan(&remain); err != nil {
		return n, err
	}
	if remain != 0 {
		return n, fmt.Errorf("回填后仍有 %d 行待回填（库被并发修改？拒绝置标记，下次 Open 重入）", remain)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES ('tags_backfill_done','1')`); err != nil {
		return n, err
	}
	if err := tx.Commit(); err != nil {
		return n, err
	}
	return n, nil
}
