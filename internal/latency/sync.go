// Package latency 把 ZCode db 的三张 usage 明细表（turn/model/tool，
// ZCode 侧滚动清理 ~30 天）幂等镜像进 zkb-latency.db 长存：各表
// watermark 增量拉取 + 10 分钟回退窗口覆盖后补行，按源 id（turn 按
// UNIQUE(session_id,turn_id)）INSERT OR REPLACE 天然幂等。单表缺列/
// 表不存在一律 fail-open 跳过记 log——观测数据缺失不致命，ZCode 旧版
// 无 turn_usage 也要能跑。
//
// 增量水位拉不到「迟插入行」：ZCode 用量行在回合完成时才落库，长回合的
// started_at 早于已被其他会话推进的水位（回退窗 10min 不够）→ 永久漏行。
// FullSyncDaily 每日一次全窗重拉补齐（按日去重状态落 <dataDir>/
// zkb-latency.state，重放幂等）。
package latency

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"zb/internal/analyze"
	"zb/internal/store"
)

// backfillWindowMs 是增量拉取的回退窗口：watermark 前推 10 分钟。覆盖
// tool_usage completed_at 后补行（实测 6/38747 且 started_at 不变）；
// 窗口内重写按源 id REPLACE 幂等无害。
const backfillWindowMs = 600000

// Stats 是一次 SyncAll 的三表写入行数（=拉取行数；增量轮下即回退窗内
// 重写数，非库内总量）。
type Stats struct {
	Turns  int64
	Models int64
	Tools  int64
}

// 源表列清单=lat 三表列对应源列（SELECT 显式列禁 *；PRAGMA 探测以此为
// 准）。全部为代码内常量，无注入面。
var (
	turnSrcCols = []string{"session_id", "turn_id", "started_at", "duration_ms",
		"time_to_first_token_ms", "model_request_count", "model_retry_count",
		"tool_call_count", "tool_error_count", "input_tokens", "output_tokens",
		"cache_read_input_tokens", "status", "cancelled_by_user", "error_type"}
	modelSrcCols = []string{"id", "session_id", "turn_id", "agent", "model_id",
		"provider_id", "query_source", "status", "started_at", "duration_ms",
		"time_to_first_token_ms", "retry_count", "input_tokens", "output_tokens",
		"cache_read_input_tokens", "cancelled_by_user", "error_type"}
	toolSrcCols = []string{"id", "session_id", "turn_id", "tool_call_id", "tool_name",
		"status", "started_at", "duration_ms", "time_to_first_output_ms", "exit_code",
		"truncated", "cancelled_by_user", "error_type"}
)

// SyncAll 执行一轮三表同步：逐表列探测（fail-open 跳表）→ watermark
// 增量拉取 → upsert。zcodeDB 经 analyze.RoDSN 只读打开；st 为 nil 时按
// dataDir 打开并在返回前关闭（调用方持句柄时传入以复用连接）。返回
// error 仅限致命路径（库打不开）；单表失败只 log 不炸主链。
func SyncAll(zcodeDB, dataDir string, st *store.LatencyStore) (Stats, error) {
	stats, _, err := syncAll(zcodeDB, dataDir, st, false)
	return stats, err
}

// SyncFull 执行一轮三表全窗重拉：不按水位裁剪，源表现存全部行（即 ZCode
// 滚动保留窗）逐表单事务 INSERT OR REPLACE，重放幂等。用于补齐增量水位
// 永久漏掉的迟插入行（见包注释）。
//
// fail-closed（2026-11-26）：这是显式 CLI 入口（analyze --backfill，装机
// 脚本按退出码判成败），有表查询/写入失败即返回 *incompleteErr 点名未
// 完成的表与原因——半成功不得 exit 0；schema 缺失类（重试无益）不算未
// 完成。返回的 Stats 反映已走完的表（未走完的表计 0）。
func SyncFull(zcodeDB, dataDir string, st *store.LatencyStore) (Stats, error) {
	stats, failed, err := syncAll(zcodeDB, dataDir, st, true)
	if err != nil {
		return stats, err
	}
	if len(failed) > 0 {
		return stats, &incompleteErr{failed: failed}
	}
	return stats, nil
}

// FullSyncDaily 是按日去重的全窗重拉：now 的本地日期与落盘去重状态
// （FullSyncStatePath 文件的 full_sync_day）不同才执行 SyncFull，三表全部
// 走完（schema 缺失类跳过不算未完成）后落状态——进程重启/leader 切换同日
// 不重复，跨天自动再跑。永不返回 error（fail-open 只记日志）；ran=false
// 表示本次未执行：同日已跑、处于失败退避窗（见 fullSyncRetryBackoff），
// 或本次尝试失败/未完成。
func FullSyncDaily(zcodeDB, dataDir string, st *store.LatencyStore, now time.Time) (full Stats, ran bool) {
	today := now.Format("2006-01-02")
	last, err := readFullSyncDay(dataDir)
	if err != nil {
		// 读坏按「未跑过」处理：多跑一次全量（幂等无害）并覆写自愈。
		log.Printf("zb latency: 读全窗重拉去重状态失败（按未跑处理）: %v", err)
	}
	if last == today {
		return Stats{}, false
	}
	if !fullSyncAttemptAllowed(dataDir, now) {
		return Stats{}, false // 失败退避窗内：不重放
	}
	stats, failed, err := syncAll(zcodeDB, dataDir, st, true)
	if err != nil {
		log.Printf("zb latency: 每日全窗重拉失败（fail-open，%v 后重试）: %v", fullSyncRetryBackoff, err)
		return Stats{}, false
	}
	if len(failed) > 0 {
		log.Printf("zb latency: 每日全窗重拉未完成（fail-open，%v 后重试）: %v",
			fullSyncRetryBackoff, &incompleteErr{failed: failed})
		return Stats{}, false
	}
	fullSyncAttemptSucceeded(dataDir)
	if err := writeFullSyncDay(dataDir, today); err != nil {
		// 数据已到位：落状态失败不算失败（调用方的进程内时间门兜住本
		// 进程不重放；下一进程同日多重放一次，幂等无害）。
		log.Printf("zb latency: 写全窗重拉去重状态失败（幂等重放无害）: %v", err)
	}
	return stats, true
}

// FullSyncStateFile 是全窗重拉按日去重状态的落盘文件名：与 zkb-latency.db
// 同目录——它是耗时明细库镜像自身的状态，随库文件同进退。
const FullSyncStateFile = "zkb-latency.state"

// fullSyncState 是去重状态文件内容。FullSyncDay=最近一次成功全窗重拉的
// 本地日期（"2006-01-02"）。
type fullSyncState struct {
	FullSyncDay string `json:"full_sync_day"`
}

// FullSyncStatePath 返回去重状态文件路径。
func FullSyncStatePath(dataDir string) string {
	return filepath.Join(dataDir, FullSyncStateFile)
}

// readFullSyncDay 返回最近一次成功全窗重拉的日期；文件不存在（或未记
// 日期）返回空串。内容非法带错误返回（调用方 fail-open 记日志后照跑）。
func readFullSyncDay(dataDir string) (string, error) {
	b, err := os.ReadFile(FullSyncStatePath(dataDir))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var s fullSyncState
	if err := json.Unmarshal(b, &s); err != nil {
		return "", fmt.Errorf("解析 %s: %w", FullSyncStatePath(dataDir), err)
	}
	if s.FullSyncDay == "" {
		return "", nil
	}
	if _, err := time.Parse("2006-01-02", s.FullSyncDay); err != nil {
		return "", fmt.Errorf("%s 的 full_sync_day %q 非法日期", FullSyncStatePath(dataDir), s.FullSyncDay)
	}
	return s.FullSyncDay, nil
}

// writeFullSyncDay 原子落盘去重状态（同目录临时文件+rename：读端永不见
// 半截内容）。
func writeFullSyncDay(dataDir, day string) error {
	b, err := json.Marshal(fullSyncState{FullSyncDay: day})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, FullSyncStateFile+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后临时名已不存在，Remove 失败无害
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, FullSyncStatePath(dataDir))
}

// tableMissingErr 标记「源表/列不存在」类跳过（ZCode 旧版 schema，重试
// 无益）：全窗重拉的当日去重不因其失败而搁置——当日可记为已跑。
type tableMissingErr struct{ err error }

func (e *tableMissingErr) Error() string { return e.err.Error() }
func (e *tableMissingErr) Unwrap() error { return e.err }

// retryable 报告全窗重拉中某表的失败是否值得下一轮重试：schema 缺失
// 重试无益，其余（查询/写入失败，多为瞬时锁冲突）重试。
func retryable(err error) bool {
	var missing *tableMissingErr
	return !errors.As(err, &missing)
}

// watermark 返回增量拉取的水位；full=true 恒走全量（empty=true，不查
// 镜像表水位——全窗重拉不依赖也不改动水位语义）。
func watermark(st *store.LatencyStore, table string, full bool) (int64, bool, error) {
	if full {
		return 0, true, nil
	}
	return st.MaxStartedAt(table)
}

// syncAll 是三表同步的共用实现：full=false 按 watermark 增量拉取（回退
// 窗覆盖后补行）；full=true 全窗重拉（不带 WHERE）。failed=全窗模式下
// 未走完且值得重试的表（增量模式恒空——单表失败只 log 的既有语义不变；
// schema 缺失类重试无益不入列），调用方据此决定报错与是否记「当日已
// 跑」。error 仅限致命路径（库打不开）。
func syncAll(zcodeDB, dataDir string, st *store.LatencyStore, full bool) (Stats, []tableErr, error) {
	if st == nil {
		var err error
		st, err = store.OpenLatency(dataDir)
		if err != nil {
			return Stats{}, nil, fmt.Errorf("latency: 打开耗时明细库 %s: %w", dataDir, err)
		}
		defer st.Close()
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(zcodeDB))
	if err != nil {
		return Stats{}, nil, fmt.Errorf("latency: 打开 ZCode db %s: %w", zcodeDB, err)
	}
	defer db.Close()

	var stats Stats
	var failed []tableErr
	note := func(table string, err error) {
		if full && retryable(err) {
			failed = append(failed, tableErr{table: table, err: err})
		}
	}
	if n, err := syncTurns(db, st, full); err != nil {
		log.Printf("zb latency: turn_usage 跳过（fail-open）: %v", err)
		note("turn_usage", err)
	} else {
		stats.Turns = n
	}
	if n, err := syncModels(db, st, full); err != nil {
		log.Printf("zb latency: model_usage 跳过（fail-open）: %v", err)
		note("model_usage", err)
	} else {
		stats.Models = n
	}
	if n, err := syncTools(db, st, full); err != nil {
		log.Printf("zb latency: tool_usage 跳过（fail-open）: %v", err)
		note("tool_usage", err)
	} else {
		stats.Tools = n
	}
	return stats, failed, nil
}

// tableErr 是单表同步失败的记录（源表名+原因），全窗重拉未完成时逐表回报。
type tableErr struct {
	table string
	err   error
}

// incompleteErr 标记「全窗重拉有表未走完且值得重试」（tableMissingErr 的
// 另一端）：SyncFull 据此 fail-closed。Error() 保持单行（CLI 原样打印）。
type incompleteErr struct{ failed []tableErr }

func (e *incompleteErr) Error() string {
	parts := make([]string, 0, len(e.failed))
	for _, f := range e.failed {
		parts = append(parts, fmt.Sprintf("%s（%v）", f.table, f.err))
	}
	return fmt.Sprintf("全窗重拉未完成（已走完的表已入库，重跑幂等）: %s", strings.Join(parts, "、"))
}

// Unwrap 透出各表底层错误，供 errors.Is/As 判定。
func (e *incompleteErr) Unwrap() error {
	errs := make([]error, 0, len(e.failed))
	for _, f := range e.failed {
		errs = append(errs, f.err)
	}
	return errors.Join(errs...)
}

// fullSyncRetryBackoff 是全窗重拉未完成后的进程内退避窗。未完成不落去重
// 状态，若不退避，调度器每个有新请求的增量 tick（5 分钟）都会重放一次
// 全量（本机三表约 12.4 万行）。同一进程内距上一次未完成的尝试不足本
// 时长不再重放；成功即清除，恢复按日节流。显式入口 SyncFull 不受其约束。
const fullSyncRetryBackoff = time.Hour

// fullSyncAttempts 记各数据根最近一次全窗重拉尝试的时刻（调用方时钟
// now；决定尝试时即登记，兼作并发重入闸）。只有未完成/失败的尝试会
// 留下记录——成功即清除，故留在表里即「处于退避窗」。进程内状态，
// 重启即空（重启后至多多重放一次，幂等无害）。
var fullSyncAttempts = struct {
	sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

// fullSyncAttemptAllowed 报告 dataDir 此刻能否发起全窗重拉，并登记本次
// 尝试时刻。时钟回拨（now 早于登记时刻）不因负差值被长期封堵：按窗外
// 放行，本次若再失败会以新时刻重新登记。
func fullSyncAttemptAllowed(dataDir string, now time.Time) bool {
	fullSyncAttempts.Lock()
	defer fullSyncAttempts.Unlock()
	if last, ok := fullSyncAttempts.last[dataDir]; ok && !now.Before(last) && now.Sub(last) < fullSyncRetryBackoff {
		return false
	}
	fullSyncAttempts.last[dataDir] = now
	return true
}

// fullSyncAttemptSucceeded 清除 dataDir 的退避登记（成功后恢复按日节流）。
func fullSyncAttemptSucceeded(dataDir string) {
	fullSyncAttempts.Lock()
	defer fullSyncAttempts.Unlock()
	delete(fullSyncAttempts.last, dataDir)
}

// requireColumns 用 PRAGMA table_info 探测源表列集（表名/列名全为代码
// 内常量）：表不存在或缺任一所需列→返回错误，调用方 log 跳表（fail-open，
// 兼容 ZCode 旧版 schema 漂移）。
func requireColumns(db *sql.DB, table string, need []string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return fmt.Errorf("探测 %s 列: %w", table, err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("读 %s 列信息: %w", table, err)
		}
		have[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历 %s 列信息: %w", table, err)
	}
	for _, c := range need {
		if !have[strings.ToLower(c)] {
			// 仅「表/列不存在」标记为 tableMissingErr（重试无益）；探测查询
			// 本身失败（如源库打不开）是普通错误=可重试，全窗重拉不记已跑。
			return &tableMissingErr{err: fmt.Errorf("源表 %s 缺列 %s（表不存在或 ZCode 旧版 schema）", table, c)}
		}
	}
	return nil
}

// fetchQuery 拼 watermark 增量查询（表空=无 WHERE 全量；增量=回退窗口）。
// 表名/列名为代码内常量；窗口值参数化传值（对齐 latency_query.go sinceArgs）。
func fetchQuery(table string, cols []string, wm int64, empty bool) (string, []any) {
	q := "SELECT " + strings.Join(cols, ", ") + " FROM " + table
	if empty {
		return q, nil
	}
	return q + " WHERE started_at > ?", []any{wm - backfillWindowMs}
}

func syncTurns(db *sql.DB, st *store.LatencyStore, full bool) (int64, error) {
	if err := requireColumns(db, "turn_usage", turnSrcCols); err != nil {
		return 0, err
	}
	wm, empty, err := watermark(st, store.LatTableTurns, full)
	if err != nil {
		return 0, err
	}
	q, args := fetchQuery("turn_usage", turnSrcCols, wm, empty)
	rows, err := db.Query(q, args...)
	if err != nil {
		return 0, fmt.Errorf("查询 turn_usage: %w", err)
	}
	defer rows.Close()
	out := make([]store.LatencyTurn, 0, 256)
	for rows.Next() {
		var r store.LatencyTurn
		var (
			started, dur, ttft, mreq, mretry, tcall, terr sql.NullInt64
			in, outTok, cache, cancel                     sql.NullInt64
			status, etype                                 sql.NullString
		)
		// session_id/turn_id 源表 NOT NULL，直接扫 string。
		if err := rows.Scan(&r.SessionID, &r.TurnID, &started, &dur, &ttft, &mreq,
			&mretry, &tcall, &terr, &in, &outTok, &cache, &status, &cancel,
			&etype); err != nil {
			return 0, fmt.Errorf("扫描 turn_usage 行: %w", err)
		}
		r.StartedAt, r.DurationMs, r.TimeToFirstTokenMs = nullI64(started), nullI64(dur), nullI64(ttft)
		r.ModelRequestCount, r.ModelRetryCount = nullI64(mreq), nullI64(mretry)
		r.ToolCallCount, r.ToolErrorCount = nullI64(tcall), nullI64(terr)
		r.InputTokens, r.OutputTokens, r.CacheReadInputTokens = nullI64(in), nullI64(outTok), nullI64(cache)
		r.Status, r.CancelledByUser, r.ErrorType = nullStr(status), nullI64(cancel), nullStr(etype)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("遍历 turn_usage: %w", err)
	}
	if err := st.UpsertTurns(out); err != nil {
		return 0, err
	}
	return int64(len(out)), nil
}

func syncModels(db *sql.DB, st *store.LatencyStore, full bool) (int64, error) {
	if err := requireColumns(db, "model_usage", modelSrcCols); err != nil {
		return 0, err
	}
	wm, empty, err := watermark(st, store.LatTableModels, full)
	if err != nil {
		return 0, err
	}
	q, args := fetchQuery("model_usage", modelSrcCols, wm, empty)
	rows, err := db.Query(q, args...)
	if err != nil {
		return 0, fmt.Errorf("查询 model_usage: %w", err)
	}
	defer rows.Close()
	out := make([]store.LatencyModel, 0, 256)
	for rows.Next() {
		var r store.LatencyModel
		var (
			idNS                               sql.NullString
			turnID, agent, modelID, providerID sql.NullString
			querySource, status, etype         sql.NullString
			started, dur, ttft, retry          sql.NullInt64
			in, outTok, cache, cancel          sql.NullInt64
		)
		if err := rows.Scan(&idNS, &r.SessionID, &turnID, &agent, &modelID,
			&providerID, &querySource, &status, &started, &dur, &ttft, &retry,
			&in, &outTok, &cache, &cancel, &etype); err != nil {
			return 0, fmt.Errorf("扫描 model_usage 行: %w", err)
		}
		if !idNS.Valid {
			// NULL id 行（TEXT 主键无 NOT NULL 约束可存 NULL）单行跳过继续，
			// 禁拖垮整表同步（行级 fail-open）。
			log.Printf("zb latency: model_usage 行 id 为 NULL，跳过该行")
			continue
		}
		r.ID = idNS.String
		r.TurnID, r.Agent, r.ModelID, r.ProviderID = nullStr(turnID), nullStr(agent), nullStr(modelID), nullStr(providerID)
		r.QuerySource, r.Status = nullStr(querySource), nullStr(status)
		r.StartedAt, r.DurationMs, r.TimeToFirstTokenMs, r.RetryCount = nullI64(started), nullI64(dur), nullI64(ttft), nullI64(retry)
		r.InputTokens, r.OutputTokens, r.CacheReadInputTokens = nullI64(in), nullI64(outTok), nullI64(cache)
		r.CancelledByUser, r.ErrorType = nullI64(cancel), nullStr(etype)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("遍历 model_usage: %w", err)
	}
	if err := st.UpsertModels(out); err != nil {
		return 0, err
	}
	return int64(len(out)), nil
}

func syncTools(db *sql.DB, st *store.LatencyStore, full bool) (int64, error) {
	if err := requireColumns(db, "tool_usage", toolSrcCols); err != nil {
		return 0, err
	}
	wm, empty, err := watermark(st, store.LatTableTools, full)
	if err != nil {
		return 0, err
	}
	q, args := fetchQuery("tool_usage", toolSrcCols, wm, empty)
	rows, err := db.Query(q, args...)
	if err != nil {
		return 0, fmt.Errorf("查询 tool_usage: %w", err)
	}
	defer rows.Close()
	out := make([]store.LatencyTool, 0, 256)
	for rows.Next() {
		var r store.LatencyTool
		var (
			idNS                                    sql.NullString
			turnID, callID, toolName, status, etype sql.NullString
			started, dur, ttfo, exit, trunc, cancel sql.NullInt64
		)
		if err := rows.Scan(&idNS, &r.SessionID, &turnID, &callID, &toolName,
			&status, &started, &dur, &ttfo, &exit, &trunc, &cancel,
			&etype); err != nil {
			return 0, fmt.Errorf("扫描 tool_usage 行: %w", err)
		}
		if !idNS.Valid {
			// NULL id 行单行跳过继续，禁拖垮整表同步（同 model_usage 口径）。
			log.Printf("zb latency: tool_usage 行 id 为 NULL，跳过该行")
			continue
		}
		r.ID = idNS.String
		r.TurnID, r.ToolCallID, r.ToolName, r.Status = nullStr(turnID), nullStr(callID), nullStr(toolName), nullStr(status)
		r.StartedAt, r.DurationMs, r.TimeToFirstOutputMs = nullI64(started), nullI64(dur), nullI64(ttfo)
		r.ExitCode, r.Truncated, r.CancelledByUser = nullI64(exit), nullI64(trunc), nullI64(cancel)
		r.ErrorType = nullStr(etype)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("遍历 tool_usage: %w", err)
	}
	if err := st.UpsertTools(out); err != nil {
		return 0, err
	}
	return int64(len(out)), nil
}

// nullI64/nullStr 把 NULL 安全扫描的中转值转成指针字段（NULL=nil）。
func nullI64(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	x := v.Int64
	return &x
}

func nullStr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	x := v.String
	return &x
}
