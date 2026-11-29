// latency_store.go 实现 zkb-latency.db（耗时明细库）：ZCode db 三张 usage
// 表（turn/model/tool）的镜像长存——ZCode 侧滚动清理 ~30 天，本库按源 id
// 幂等 upsert 追加历史（计划 2026-11-02 耗时明细库 M1）。只增改不删；
// 查询消费在 M2 API。与 zkb-index/content.db 同数据根、同 DSN 风格。
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
)

// LatencyDBFile 是耗时明细库文件名（与 zkb-index/content.db 同数据根）。
const LatencyDBFile = "zkb-latency.db"

// latency 三表名导出常量：MaxStartedAt 白名单与 sync/API 侧单一来源，
// 防字面量漂移；任何 SQL 内表名一律用这些常量，禁外部输入拼接。
const (
	LatTableTurns   = "lat_turn_usage"
	LatTableModels  = "lat_model_usage"
	LatTableTools   = "lat_tool_usage"
	LatTableMonthly = "lat_monthly" // 月度聚合表（ApplyRetention 删除前先聚合，提案 #4）
)

// latencySchema 三表 DDL（IF NOT EXISTS 幂等，OpenLatency 每次执行）。
//
// id 语义分两族：lat_turn_usage.id 是本库自增（源 turn_usage 无 id 列，
// 业务键=UNIQUE(session_id,turn_id)，INSERT OR REPLACE 冲突时整行换新）；
// lat_model_usage/lat_tool_usage.id 沿用源表字符串主键（真实形态如
// usage_model_main_turn_msg_<hex>_0，无时间序语义；REPLACE 按源 id 覆盖，
// 源行基本不可变，tool_usage 偶有后补行靠同步回退窗口重拉同 id 覆盖）。
// 列裁剪对照计划：丢弃 raw_usage_json/provider_metadata_json/
// error_message 长文列，观测聚合字段全保留。
const latencySchema = `
CREATE TABLE IF NOT EXISTS lat_turn_usage (
	id INTEGER PRIMARY KEY,
	session_id TEXT NOT NULL,
	turn_id TEXT NOT NULL,
	started_at INTEGER,
	duration_ms INTEGER,
	time_to_first_token_ms INTEGER,
	model_request_count INTEGER,
	model_retry_count INTEGER,
	tool_call_count INTEGER,
	tool_error_count INTEGER,
	input_tokens INTEGER,
	output_tokens INTEGER,
	cache_read_input_tokens INTEGER,
	status TEXT,
	cancelled_by_user INTEGER,
	error_type TEXT,
	UNIQUE(session_id, turn_id)
);
-- started_at 索引（保留期清理 DELETE WHERE started_at < cutoff 走查索引，
-- 千万行级全表扫不可接受；model/tool 两表既有索引见下方）。
CREATE INDEX IF NOT EXISTS idx_lat_turn_started ON lat_turn_usage(started_at);
CREATE TABLE IF NOT EXISTS lat_model_usage (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	turn_id TEXT,
	agent TEXT,
	model_id TEXT,
	provider_id TEXT,
	query_source TEXT,
	status TEXT,
	started_at INTEGER,
	duration_ms INTEGER,
	time_to_first_token_ms INTEGER,
	retry_count INTEGER,
	input_tokens INTEGER,
	output_tokens INTEGER,
	cache_read_input_tokens INTEGER,
	cancelled_by_user INTEGER,
	error_type TEXT
);
CREATE INDEX IF NOT EXISTS idx_lat_model_sess_turn ON lat_model_usage(session_id, turn_id);
CREATE INDEX IF NOT EXISTS idx_lat_model_started ON lat_model_usage(started_at);
CREATE TABLE IF NOT EXISTS lat_tool_usage (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	turn_id TEXT,
	tool_call_id TEXT,
	tool_name TEXT,
	status TEXT,
	started_at INTEGER,
	duration_ms INTEGER,
	time_to_first_output_ms INTEGER,
	exit_code INTEGER,
	truncated INTEGER,
	cancelled_by_user INTEGER,
	error_type TEXT
);
CREATE INDEX IF NOT EXISTS idx_lat_tool_sess_turn ON lat_tool_usage(session_id, turn_id);
CREATE INDEX IF NOT EXISTS idx_lat_tool_name_started ON lat_tool_usage(tool_name, started_at);
CREATE INDEX IF NOT EXISTS idx_lat_tool_started ON lat_tool_usage(started_at);
-- lat_monthly 月度聚合表（提案 #4）：保留期清理删明细前先把将删行按
-- (scope,k,month) 聚合累加进来——明细滚动保留、聚合长期长存。列语义：
--   turn  : k=''（turn 表无 provider 列），cnt=请求数，s1=Σinput_tokens，s2=Σoutput_tokens
--   model : k=model_id（NULL 归 ''），同 turn 口径
--   tool  : k=tool_name，cnt=次数，s1=Σduration_ms，s2=0（表无错误次数列）
-- month='YYYY-MM'（UTC，started_at 毫秒经 strftime 换算）。
CREATE TABLE IF NOT EXISTS lat_monthly (
	scope TEXT NOT NULL,
	k TEXT NOT NULL,
	month TEXT NOT NULL,
	cnt INTEGER NOT NULL DEFAULT 0,
	s1 INTEGER NOT NULL DEFAULT 0,
	s2 INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(scope, k, month)
);
`

// LatencyStore 持有耗时明细库连接。非并发安全设计假设：写路径仅 serve
// 单进程（scheduler 与 API 同进程），多 goroutine 经 database/sql 池化
// 连接串行化。
type LatencyStore struct {
	db *sql.DB
}

// LatencyTurn 是 lat_turn_usage 一行（M2 查询消费）。可空字段用指针
// 表达（nil=源 NULL），写回 nil→NULL，保真不漂移零值语义。
type LatencyTurn struct {
	ID        int64 // 本库自增（源表无 id）
	SessionID string
	TurnID    string

	StartedAt            *int64
	DurationMs           *int64
	TimeToFirstTokenMs   *int64
	ModelRequestCount    *int64
	ModelRetryCount      *int64
	ToolCallCount        *int64
	ToolErrorCount       *int64
	InputTokens          *int64
	OutputTokens         *int64
	CacheReadInputTokens *int64
	Status               *string
	CancelledByUser      *int64
	ErrorType            *string
}

// LatencyModel 是 lat_model_usage 一行（ID=源 model_usage.id，字符串主键）。
type LatencyModel struct {
	ID        string
	SessionID string
	TurnID    *string

	Agent                *string
	ModelID              *string
	ProviderID           *string
	QuerySource          *string
	Status               *string
	StartedAt            *int64
	DurationMs           *int64
	TimeToFirstTokenMs   *int64
	RetryCount           *int64
	InputTokens          *int64
	OutputTokens         *int64
	CacheReadInputTokens *int64
	CancelledByUser      *int64
	ErrorType            *string
}

// LatencyTool 是 lat_tool_usage 一行（ID=源 tool_usage.id，字符串主键）。
type LatencyTool struct {
	ID        string
	SessionID string
	TurnID    *string

	ToolCallID          *string
	ToolName            *string
	Status              *string
	StartedAt           *int64
	DurationMs          *int64
	TimeToFirstOutputMs *int64
	ExitCode            *int64
	Truncated           *int64
	CancelledByUser     *int64
	ErrorType           *string
}

// OpenLatency 打开（或创建）数据根下 zkb-latency.db 并确保 schema 就位。
// DSN 复用主库 dsn()（WAL + busy_timeout 2s）；driver 由本包 blank
// import 注册，外部包 import 本包即得。
func OpenLatency(dataDir string) (*LatencyStore, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s: %w", dataDir, err)
	}
	db, err := sql.Open("sqlite", dsn(filepath.Join(dataDir, LatencyDBFile)))
	if err != nil {
		return nil, err
	}
	tunePool(db)
	if _, err := db.Exec(latencySchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化 %s: %w", LatencyDBFile, err)
	}
	return &LatencyStore{db: db}, nil
}

// Close 关闭底层连接。
func (s *LatencyStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// latWatermarkTables 是 MaxStartedAt 的表名白名单（表名进 SQL 的唯一
// 入口校验，防注入）。
var latWatermarkTables = map[string]bool{
	LatTableTurns:  true,
	LatTableModels: true,
	LatTableTools:  true,
}

// MaxStartedAt 返回指定 latency 表的 watermark（源 started_at 口径，
// 毫秒）。bool=true 表示表空（无 watermark，调用方走全量拉取）。
func (s *LatencyStore) MaxStartedAt(table string) (int64, bool, error) {
	if !latWatermarkTables[table] {
		return 0, true, fmt.Errorf("latency: 非法 watermark 表名 %q", table)
	}
	var v sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(started_at) FROM ` + table).Scan(&v); err != nil {
		return 0, true, fmt.Errorf("latency: 查 %s MAX(started_at): %w", table, err)
	}
	if !v.Valid {
		return 0, true, nil // 表空
	}
	return v.Int64, false, nil
}

// upsertInTx 在单事务内按 stmtSQL 逐行执行（n=len(rows)，args(i) 给第 i
// 行的占位参数）。任一行失败即整体回滚——调用方要么全量要么零写入。
func (s *LatencyStore) upsertInTx(n int, stmtSQL string, args func(i int) []any) error {
	if n == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("latency: 开事务: %w", err)
	}
	stmt, err := tx.Prepare(stmtSQL)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("latency: 预编译: %w", err)
	}
	defer stmt.Close()
	for i := 0; i < n; i++ {
		if _, err := stmt.Exec(args(i)...); err != nil {
			tx.Rollback()
			return fmt.Errorf("latency: upsert 第 %d 行: %w", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("latency: 提交: %w", err)
	}
	return nil
}

const upsertTurnSQL = `INSERT OR REPLACE INTO lat_turn_usage
(session_id, turn_id, started_at, duration_ms, time_to_first_token_ms,
 model_request_count, model_retry_count, tool_call_count, tool_error_count,
 input_tokens, output_tokens, cache_read_input_tokens, status,
 cancelled_by_user, error_type)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

// UpsertTurns 幂等写入轮次行：按 UNIQUE(session_id,turn_id) REPLACE
// （同键两行只留后写者），本库自增 id 由 SQLite 分配。
func (s *LatencyStore) UpsertTurns(rows []LatencyTurn) error {
	return s.upsertInTx(len(rows), upsertTurnSQL, func(i int) []any {
		r := rows[i]
		return []any{r.SessionID, r.TurnID, r.StartedAt, r.DurationMs,
			r.TimeToFirstTokenMs, r.ModelRequestCount, r.ModelRetryCount,
			r.ToolCallCount, r.ToolErrorCount, r.InputTokens, r.OutputTokens,
			r.CacheReadInputTokens, r.Status, r.CancelledByUser, r.ErrorType}
	})
}

const upsertModelSQL = `INSERT OR REPLACE INTO lat_model_usage
(id, session_id, turn_id, agent, model_id, provider_id, query_source, status,
 started_at, duration_ms, time_to_first_token_ms, retry_count,
 input_tokens, output_tokens, cache_read_input_tokens, cancelled_by_user, error_type)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

// UpsertModels 幂等写入请求行：按源 id 主键 REPLACE。
func (s *LatencyStore) UpsertModels(rows []LatencyModel) error {
	return s.upsertInTx(len(rows), upsertModelSQL, func(i int) []any {
		r := rows[i]
		return []any{r.ID, r.SessionID, r.TurnID, r.Agent, r.ModelID,
			r.ProviderID, r.QuerySource, r.Status, r.StartedAt, r.DurationMs,
			r.TimeToFirstTokenMs, r.RetryCount, r.InputTokens, r.OutputTokens,
			r.CacheReadInputTokens, r.CancelledByUser, r.ErrorType}
	})
}

const upsertToolSQL = `INSERT OR REPLACE INTO lat_tool_usage
(id, session_id, turn_id, tool_call_id, tool_name, status,
 started_at, duration_ms, time_to_first_output_ms, exit_code,
 truncated, cancelled_by_user, error_type)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`

// UpsertTools 幂等写入工具行：按源 id 主键 REPLACE。
func (s *LatencyStore) UpsertTools(rows []LatencyTool) error {
	return s.upsertInTx(len(rows), upsertToolSQL, func(i int) []any {
		r := rows[i]
		return []any{r.ID, r.SessionID, r.TurnID, r.ToolCallID, r.ToolName,
			r.Status, r.StartedAt, r.DurationMs, r.TimeToFirstOutputMs,
			r.ExitCode, r.Truncated, r.CancelledByUser, r.ErrorType}
	})
}

// latRetainCheckpointSQL 是保留期删除后的空间回收语句：TRUNCATE 模式把
// WAL 截断归零——DELETE 不缩主库文件，WAL 回收是无真空化路径下的主要
// 空间治理收益。
const latRetainCheckpointSQL = `PRAGMA wal_checkpoint(TRUNCATE)`

// latMonthlyAggSQL 按明细表预构造的月度聚合语句（表名只取本文件导出
// 常量构造，防注入，同 MaxStartedAt 白名单纪律）：把 cutoff 前将删行
// 按 (scope,k,month) 聚合进 lat_monthly，ON CONFLICT 增量累加使「同月
// 分批删」正确合计（先删月中、再删月末，两批各累一次）。GROUP BY 2,3
// = k+month（turn 的 k 恒 ”，退化为按月单组）；SELECT 恒带 WHERE 子句
// ——SQLite upsert 文档要求，否则后随 ON CONFLICT 与 join-ON 有解析
// 歧义。列口径见 latencySchema 内 lat_monthly 注释。
var latMonthlyAggSQL = map[string]string{
	LatTableTurns: `INSERT INTO ` + LatTableMonthly + `(scope,k,month,cnt,s1,s2)
SELECT 'turn', '', strftime('%Y-%m', started_at/1000, 'unixepoch'), COUNT(*),
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
FROM lat_turn_usage WHERE started_at < ? GROUP BY 2, 3
ON CONFLICT(scope,k,month) DO UPDATE SET
  cnt=cnt+excluded.cnt, s1=s1+excluded.s1, s2=s2+excluded.s2`,
	LatTableModels: `INSERT INTO ` + LatTableMonthly + `(scope,k,month,cnt,s1,s2)
SELECT 'model', COALESCE(model_id,''), strftime('%Y-%m', started_at/1000, 'unixepoch'), COUNT(*),
       COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
FROM lat_model_usage WHERE started_at < ? GROUP BY 2, 3
ON CONFLICT(scope,k,month) DO UPDATE SET
  cnt=cnt+excluded.cnt, s1=s1+excluded.s1, s2=s2+excluded.s2`,
	LatTableTools: `INSERT INTO ` + LatTableMonthly + `(scope,k,month,cnt,s1,s2)
SELECT 'tool', COALESCE(tool_name,''), strftime('%Y-%m', started_at/1000, 'unixepoch'), COUNT(*),
       COALESCE(SUM(duration_ms),0), 0
FROM lat_tool_usage WHERE started_at < ? GROUP BY 2, 3
ON CONFLICT(scope,k,month) DO UPDATE SET
  cnt=cnt+excluded.cnt, s1=s1+excluded.s1, s2=s2+excluded.s2`,
}

// ApplyRetention 保留期清理：对三表各自「先把 cutoff 前将删行月度聚合进
// lat_monthly，再删除」（提案 #4），返回删除总行数与聚合命中的月组数。
// cutoffMs 毫秒口径（与 MaxStartedAt watermark 同口径）。started_at 为
// NULL 的行不参与比较（SQL NULL 语义）故永不被本清理删除也不入聚合——
// 量级可忽略且方向保守，属已知盲区。单表内聚合与删除同事务（见
// aggregateAndDelete）：聚合成功删除未落的中断若不同事务会让下轮重跑
// 重复累加（双计）；三表间仍独立提交——保留期删除幂等（中断可下轮续
// 删），且避免首跑大删除量的单长事务阻塞 WAL。deleted>0 时调用
// checkpoint 回收空间（nil=默认 latRetainCheckpointSQL——seam，测试注入
// 计数断言「仅有删除时回收」）；checkpoint 失败只向 stderr 打一行，不
// 阻断返回（fail-open，下轮保留期清理再试）。
func (s *LatencyStore) ApplyRetention(cutoffMs int64, checkpoint func() error) (deleted, aggregated int64, err error) {
	for _, table := range []string{LatTableTurns, LatTableModels, LatTableTools} {
		n, m, derr := s.aggregateAndDelete(table, cutoffMs)
		if derr != nil {
			return deleted, aggregated, derr
		}
		deleted += n
		aggregated += m
	}
	if deleted == 0 {
		return 0, aggregated, nil // 无删除不触发 checkpoint（避免无谓 WAL 往返）
	}
	if checkpoint == nil {
		checkpoint = func() error {
			var busy, walPages, ckPages int64
			if err := s.db.QueryRow(latRetainCheckpointSQL).Scan(&busy, &walPages, &ckPages); err != nil {
				return err
			}
			return nil
		}
	}
	if err := checkpoint(); err != nil {
		fmt.Fprintf(os.Stderr, "latency: %s 失败（不阻断）: %v\n", latRetainCheckpointSQL, err)
	}
	return deleted, aggregated, nil
}

// aggregateAndDelete 单表「先聚合后删除」，两者同事务原子：聚合口径=
// 删除口径（started_at < cutoffMs），任何一侧失败整体回滚——杜绝「聚合
// 已落、删除未落」的下轮重跑双计。aggregated 返回该表命中的月组数
// （INSERT..ON CONFLICT 的 RowsAffected：新插组与累加组各计 1）。
func (s *LatencyStore) aggregateAndDelete(table string, cutoffMs int64) (deleted, aggregated int64, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("latency: 开事务: %w", err)
	}
	defer tx.Rollback() // Commit 后 Rollback 是 no-op（安全兜底）
	res, err := tx.Exec(latMonthlyAggSQL[table], cutoffMs)
	if err != nil {
		return 0, 0, fmt.Errorf("latency: 聚合 %s started_at<%d: %w", table, cutoffMs, err)
	}
	if n, aerr := res.RowsAffected(); aerr == nil {
		aggregated = n // 读失败不致命（聚合本身已成功），按 0 计
	}
	res, err = tx.Exec(`DELETE FROM `+table+` WHERE started_at < ?`, cutoffMs)
	if err != nil {
		return 0, 0, fmt.Errorf("latency: 清理 %s started_at<%d: %w", table, cutoffMs, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("latency: 读 %s 删除行数: %w", table, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("latency: 提交 %s 保留期事务: %w", table, err)
	}
	return n, aggregated, nil
}
