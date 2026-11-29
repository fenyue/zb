// analyze_store.go 提供 zb analyze（T5）的运行数据写路径：
// usage_snapshot / daily_report / session_cache 三表 upsert（窗口重叠重跑=幂等覆盖）。
// 运行数据不进 changelog（changelog 仅 entry 事件流，见 store.go 头注）。
// T9 起附窗口读路径（/api/usage 数据源）。
package store

import (
	"database/sql"
	"fmt"
)

// UsageRow 是 usage_snapshot 一行（真实口径：幻影请求行已剔除出 token 列，
// Phantom 记该 (date,session,model) 组的幻影请求数）。
type UsageRow struct {
	Date       string // YYYY-MM-DD（模型请求 started_at 的本地时区日期）
	SessionID  string
	AgentKind  string // "main" | "subagent"
	Model      string
	TokIn      int64
	TokOut     int64
	CacheRead  int64
	CacheWrite int64 // cache_creation_input_tokens（v2 新列，旧库迁移行默认 0）
	Reasoning  int64 // reasoning_tokens（v2 新列，旧库迁移行默认 0）
	Phantom    int64
}

// usageSnapshotMigrations 是 usage_snapshot 的增量列迁移表（v2 加
// cache_write/reasoning）。新装库由 indexSchema 建全列；旧库经
// migrateUsageSnapshot 幂等补列，历史行取列默认 0。
var usageSnapshotMigrations = []struct{ col, ddl string }{
	{"cache_write", `ALTER TABLE usage_snapshot ADD COLUMN cache_write INTEGER NOT NULL DEFAULT 0`},
	{"reasoning", `ALTER TABLE usage_snapshot ADD COLUMN reasoning INTEGER NOT NULL DEFAULT 0`},
}

// migrateUsageSnapshot 为旧版 zkb-index.db 补 usage_snapshot 新列。幂等：
// PRAGMA table_info 只读探测，列已存在零写返回；缺列才 ALTER（此时拿写锁合理）。
func migrateUsageSnapshot(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(usage_snapshot)`)
	if err != nil {
		return fmt.Errorf("探测 usage_snapshot 列: %w", err)
	}
	defer rows.Close()
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("探测 usage_snapshot 列行: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("探测 usage_snapshot 列读取: %w", err)
	}
	for _, m := range usageSnapshotMigrations {
		if existing[m.col] {
			continue
		}
		if _, err := db.Exec(m.ddl); err != nil {
			return fmt.Errorf("加列 %s: %w", m.col, err)
		}
	}
	return nil
}

// UpsertUsageSnapshots 批量幂等写 usage_snapshot（主键 date,session_id,model）。
func (s *Store) UpsertUsageSnapshots(rows []UsageRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.index.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // noop：Commit 后回滚是空操作
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO usage_snapshot
			(date, session_id, agent_kind, model, tok_in, tok_out, cache_read,
			 cache_write, reasoning, phantom)
			VALUES (?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(date, session_id, model) DO UPDATE SET
			agent_kind=excluded.agent_kind, tok_in=excluded.tok_in,
			tok_out=excluded.tok_out, cache_read=excluded.cache_read,
			cache_write=excluded.cache_write, reasoning=excluded.reasoning,
			phantom=excluded.phantom`,
			r.Date, r.SessionID, r.AgentKind, r.Model,
			r.TokIn, r.TokOut, r.CacheRead, r.CacheWrite, r.Reasoning, r.Phantom); err != nil {
			return fmt.Errorf("写 usage_snapshot %s/%s/%s: %w", r.Date, r.SessionID, r.Model, err)
		}
	}
	return tx.Commit()
}

// UpsertDailyReport 幂等写一行日报（date 主键，summary_json 全量覆盖）。
func (s *Store) UpsertDailyReport(date, summaryJSON string) error {
	if _, err := s.index.Exec(
		`INSERT INTO daily_report(date, summary_json) VALUES (?,?)
		 ON CONFLICT(date) DO UPDATE SET summary_json=excluded.summary_json`,
		date, summaryJSON); err != nil {
		return fmt.Errorf("写 daily_report %s: %w", date, err)
	}
	return nil
}

// SessionHealthRow 是 session_cache 一行（一次分析窗口的会话体检结果）。
type SessionHealthRow struct {
	SessionID     string
	Date          string // 窗口内最后活动日
	Tokens        int64  // 真实口径（剔幻影）input+output 总量
	AnomaliesJSON string
}

// UpsertSessionHealth 批量幂等写 session_cache（session_id 主键）。
func (s *Store) UpsertSessionHealth(rows []SessionHealthRow) error {
	if len(rows) == 0 {
		return nil
	}
	tx, err := s.index.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO session_cache
			(session_id, date, tokens, anomalies_json) VALUES (?,?,?,?)
			ON CONFLICT(session_id) DO UPDATE SET
			date=excluded.date, tokens=excluded.tokens,
			anomalies_json=excluded.anomalies_json`,
			r.SessionID, r.Date, r.Tokens, r.AnomaliesJSON); err != nil {
			return fmt.Errorf("写 session_cache %s: %w", r.SessionID, err)
		}
	}
	return tx.Commit()
}

// ReadUsageSnapshots 读回全部 usage_snapshot 行（analyze 幂等/断言用，读路径）。
func (s *Store) ReadUsageSnapshots() ([]UsageRow, error) {
	rows, err := s.index.Query(`SELECT date, session_id, agent_kind, model,
		tok_in, tok_out, cache_read, cache_write, reasoning, phantom FROM usage_snapshot
		ORDER BY date, session_id, model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Date, &r.SessionID, &r.AgentKind, &r.Model,
			&r.TokIn, &r.TokOut, &r.CacheRead, &r.CacheWrite, &r.Reasoning, &r.Phantom); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestUsageDate 返回 usage_snapshot 最大日期（/api/usage 窗口右端点；
// 无任何行返回 ok=false）。max() 空表返回 NULL，用 NullString 承接。
func (s *Store) LatestUsageDate() (string, bool, error) {
	var d sql.NullString
	if err := s.index.QueryRow(`SELECT max(date) FROM usage_snapshot`).Scan(&d); err != nil {
		return "", false, err
	}
	if !d.Valid || d.String == "" {
		return "", false, nil
	}
	return d.String, true, nil
}

// ReadUsageSnapshotsRange 读日期窗口内 usage_snapshot 行（YYYY-MM-DD 字典序
// =时间序，BETWEEN 语义用 >=/<= 显式表达；date,session_id,model 升序与
// ReadUsageSnapshots 同序，agent_kind 首见即定与 /api/report 口径一致）。
func (s *Store) ReadUsageSnapshotsRange(start, end string) ([]UsageRow, error) {
	rows, err := s.index.Query(`SELECT date, session_id, agent_kind, model,
		tok_in, tok_out, cache_read, cache_write, reasoning, phantom FROM usage_snapshot
		WHERE date>=? AND date<=? ORDER BY date, session_id, model`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Date, &r.SessionID, &r.AgentKind, &r.Model,
			&r.TokIn, &r.TokOut, &r.CacheRead, &r.CacheWrite, &r.Reasoning, &r.Phantom); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DayModelRow 是日×模型聚合行（/api/usage days[].models 数据源——按日
// 堆叠柱的真实分段矩阵，替代前端窗口占比推算）。
type DayModelRow struct {
	Date      string
	Model     string
	TokIn     int64
	TokOut    int64
	CacheRead int64
}

// ReadDayModelMatrix 读日期窗口内 usage_snapshot 的日×模型聚合矩阵
// （同日按输入降序；tok_in 已含 cache_read——口径与 UsageRow 一致）。
// DSN/参数化与 ReadUsageSnapshotsRange 同款。
func (s *Store) ReadDayModelMatrix(start, end string) ([]DayModelRow, error) {
	rows, err := s.index.Query(`SELECT date, model, SUM(tok_in), SUM(tok_out), SUM(cache_read)
		FROM usage_snapshot WHERE date>=? AND date<=?
		GROUP BY date, model ORDER BY date, SUM(tok_in) DESC, model`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DayModelRow
	for rows.Next() {
		var r DayModelRow
		if err := rows.Scan(&r.Date, &r.Model, &r.TokIn, &r.TokOut, &r.CacheRead); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReadSessionHealthRange 读日期窗口内 session_cache 行（date=窗口内最后
// 活动日），tokens 降序（/api/usage top 会话直接截前 N）。
func (s *Store) ReadSessionHealthRange(start, end string) ([]SessionHealthRow, error) {
	rows, err := s.index.Query(
		`SELECT session_id, date, tokens, anomalies_json FROM session_cache
		WHERE date>=? AND date<=? ORDER BY tokens DESC, session_id`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionHealthRow
	for rows.Next() {
		var r SessionHealthRow
		if err := rows.Scan(&r.SessionID, &r.Date, &r.Tokens, &r.AnomaliesJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DailyReportRow 是窗口读回的日报行（/api/usage 从 summary_json 提取
// top5 会话标题——session_cache 表无 title 列，标题只存在于日报快照）。
type DailyReportRow struct {
	Date        string
	SummaryJSON string
}

// ReadDailyReportsRange 读日期窗口内 daily_report 行（日期升序）。
func (s *Store) ReadDailyReportsRange(start, end string) ([]DailyReportRow, error) {
	rows, err := s.index.Query(
		`SELECT date, summary_json FROM daily_report WHERE date>=? AND date<=? ORDER BY date`,
		start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyReportRow
	for rows.Next() {
		var r DailyReportRow
		if err := rows.Scan(&r.Date, &r.SummaryJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
