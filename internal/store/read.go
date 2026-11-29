// store 读路径：FTS trigram 检索、LIKE 兜底、分片列举、正文点查、计数。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const entryCols = `id, entry_id, kind, shard, ref, title, summary, aliases,
	date_raw, date_norm, hit_count, last_hit, status, content_hash, tags, basic`

func scanEntry(scanner interface{ Scan(...any) error }) (Entry, error) {
	var e Entry
	err := scanner.Scan(&e.ID, &e.EntryID, &e.Kind, &e.Shard, &e.Ref, &e.Title,
		&e.Summary, &e.Aliases, &e.DateRaw, &e.DateNorm, &e.HitCount,
		&e.LastHit, &e.Status, &e.ContentHash, &e.Tags, &e.Basic)
	return e, err
}

// SearchMatch 走 FTS trigram MATCH（查询词 ≥3 rune 时用）。
// matchExpr 由调用方构造（query 包负责双引号转义成 FTS5 短语）。
func (s *Store) SearchMatch(kind, matchExpr string) ([]Entry, error) {
	rows, err := s.index.Query(
		`SELECT `+entryCols+` FROM entry WHERE id IN (
			SELECT rowid FROM entry_fts WHERE entry_fts MATCH ?
		) AND kind=? ORDER BY id`,
		matchExpr, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// SearchLike 走 LIKE 兜底（查询词 <3 rune 时用；trigram token 需 ≥3 字符）。
// pattern 由调用方构造（含 % 通配与 ESCAPE '\' 转义）。
func (s *Store) SearchLike(kind, pattern string) ([]Entry, error) {
	rows, err := s.index.Query(
		`SELECT `+entryCols+` FROM entry
		 WHERE kind=? AND (title LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\'
		 OR aliases LIKE ? ESCAPE '\') ORDER BY id`,
		kind, pattern, pattern, pattern)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// SearchMatchTop 返回 FTS 命中按相关性（FTS5 rank=bm25，值小=更相关；次级
// rowid 保证同分确定性）的前 limit 条。仅供宽命中截断路径（调用方已知命中
// 数 > limit，mcp 层 searchTop）；≤limit 的常规检索走 SearchMatch（id 序）——
// 排序变化只发生在确有截断的宽查询上，窄查询行为逐字节不变。列清单与
// entryCols 同列序（join 需表前缀消 entry_fts 同名 entry_id 列的二义）。
func (s *Store) SearchMatchTop(kind, matchExpr string, limit int) ([]Entry, error) {
	rows, err := s.index.Query(
		`SELECT e.id, e.entry_id, e.kind, e.shard, e.ref, e.title, e.summary, e.aliases,
			e.date_raw, e.date_norm, e.hit_count, e.last_hit, e.status, e.content_hash, e.tags, e.basic
		 FROM entry_fts JOIN entry e ON e.id = entry_fts.rowid
		 WHERE entry_fts MATCH ? AND e.kind=?
		 ORDER BY rank, entry_fts.rowid LIMIT ?`,
		matchExpr, kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// SearchLikeTop 返回 LIKE 命中按 id 序（<3 rune 短词无 FTS bm25 可用，维持
// 既有排序）的前 limit 条。仅供宽命中截断路径，语义同 SearchMatchTop。
func (s *Store) SearchLikeTop(kind, pattern string, limit int) ([]Entry, error) {
	rows, err := s.index.Query(
		`SELECT `+entryCols+` FROM entry
		 WHERE kind=? AND (title LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\'
		 OR aliases LIKE ? ESCAPE '\') ORDER BY id LIMIT ?`,
		kind, pattern, pattern, pattern, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

func collectEntries(rows *sql.Rows) ([]Entry, error) {
	var out []Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListShard 列举一个 lessons 分片的全条目（kind=lesson，按入库序=文件行序）。
func (s *Store) ListShard(shard string) ([]Entry, error) {
	rows, err := s.index.Query(
		`SELECT `+entryCols+` FROM entry WHERE kind=? AND shard=? ORDER BY id`,
		KindLesson, shard)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// ListEntries 列举某 kind 全部条目（按 id 序）；kind 为空串=不分 kind 全量。
func (s *Store) ListEntries(kind string) ([]Entry, error) {
	query := `SELECT ` + entryCols + ` FROM entry`
	args := []any{}
	if kind != "" {
		query += ` WHERE kind=?`
		args = append(args, kind)
	}
	query += ` ORDER BY id`
	rows, err := s.index.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectEntries(rows)
}

// GetBody 从 content 库点查正文。
func (s *Store) GetBody(entryID string) (string, bool, error) {
	var body string
	err := s.content.QueryRow(`SELECT body FROM content WHERE entry_id=?`, entryID).Scan(&body)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return body, true, nil
}

// GetEntryByID 按数字 id 点查 entry 行（zb remove 构造删除快照与打印清单用）。
// 行不存在返回错误（fail-closed：调用方据此报「不存在」而非静默跳过）。
func (s *Store) GetEntryByID(id int64) (Entry, error) {
	e, err := scanEntry(s.index.QueryRow(`SELECT `+entryCols+` FROM entry WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, fmt.Errorf("条目 id=%d 不存在", id)
	}
	if err != nil {
		return Entry{}, err
	}
	return e, nil
}

// CountEntries 返回各 (kind, shard) 条目数。
func (s *Store) CountEntries() (map[string]map[string]int, error) {
	rows, err := s.index.Query(`SELECT kind, shard, count(*) FROM entry GROUP BY kind, shard`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]int)
	for rows.Next() {
		var kind, shard string
		var n int
		if err := rows.Scan(&kind, &shard, &n); err != nil {
			return nil, err
		}
		if out[kind] == nil {
			out[kind] = make(map[string]int)
		}
		out[kind][shard] = n
	}
	return out, rows.Err()
}

// ContentCount 返回 content 库行数（entry↔content 对账用）。
func (s *Store) ContentCount() (int, error) {
	var n int
	if err := s.content.QueryRow(`SELECT count(*) FROM content`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// EscapeLike 转义 LIKE 通配符（%, _, \），配合 ESCAPE '\' 使用。
func EscapeLike(q string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
}

// FTSPhrase 把任意查询词构造成 FTS5 短语（内部双引号按 FTS5 规则翻倍）。
func FTSPhrase(q string) string {
	return `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
}

// EntryIDsMissingBody 返回 index 库存在但 content 库缺正文的 entry_id（对账用）。
// index 与 content 是两个库文件，SQL 无法跨库 join，Go 侧做集合差。
func (s *Store) EntryIDsMissingBody() ([]string, error) {
	irows, err := s.index.Query(`SELECT entry_id FROM entry`)
	if err != nil {
		return nil, err
	}
	defer irows.Close()
	var ids []string
	for irows.Next() {
		var id string
		if err := irows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := irows.Err(); err != nil {
		return nil, err
	}

	crows, err := s.content.Query(`SELECT entry_id FROM content`)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	have := make(map[string]bool, len(ids))
	for crows.Next() {
		var id string
		if err := crows.Scan(&id); err != nil {
			return nil, err
		}
		have[id] = true
	}
	if err := crows.Err(); err != nil {
		return nil, err
	}

	var missing []string
	for _, id := range ids {
		if !have[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}
