// analyze_backfill_test.go：analyze --backfill 的耗时明细同步面（2026-11-26）。
// 背景：--backfill 注释写「全量回填」，实际直调 latency.SyncAll——只补水位
// 之后的行，增量水位永久漏掉的迟插入行（见 latency 包注释）补不回来。修正
// 后经包级注入点 latencyBackfillFn 调 latency.SyncFull（全窗重拉）。三层
// 断言：①注入点缺省=SyncFull（函数值不可 ==，比代码指针）；②行为：水位前
// 10min 回退窗外的迟插入行，对照 SyncAll 补不回、--backfill 补回；③不带
// --backfill 零调用且数据目录不产生耗时明细库。全程假 ZCode db + 临时数据
// 根（零真实环境；--zcode-db/--data 均显式传入，不触默认路径）。
package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"zb/internal/latency"
	"zb/internal/store"

	_ "modernc.org/sqlite"
)

// backfillZCodeSchema 是 cmdAnalyze 端到端所需的最小 ZCode db：analyze 侧
// schemaRequired 五表（internal/analyze 测试夹具同款列）∪ latency 侧三表源列
// （turn_usage 整表 + model_usage/tool_usage 的耗时明细列）。
const backfillZCodeSchema = `
CREATE TABLE model_usage (
	id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
	session_id TEXT, turn_id TEXT, agent TEXT, model_id TEXT, provider_id TEXT,
	query_source TEXT, status TEXT, started_at INTEGER, duration_ms INTEGER,
	time_to_first_token_ms INTEGER, retry_count INTEGER, input_tokens INTEGER,
	output_tokens INTEGER, cache_read_input_tokens INTEGER,
	cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
	cancelled_by_user INTEGER, error_type TEXT, error_message TEXT
);
CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT, path TEXT, time_created INTEGER);
CREATE TABLE message (id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
CREATE TABLE part (id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER,
	data TEXT, sequence INTEGER);
CREATE TABLE tool_usage (
	id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT, tool_call_id TEXT,
	tool_name TEXT, status TEXT, started_at INTEGER, duration_ms INTEGER,
	time_to_first_output_ms INTEGER, exit_code INTEGER, truncated INTEGER,
	cancelled_by_user INTEGER, error_type TEXT, error_code TEXT, error_message TEXT
);
CREATE TABLE turn_usage (
	session_id TEXT NOT NULL, turn_id TEXT NOT NULL, started_at INTEGER,
	duration_ms INTEGER, time_to_first_token_ms INTEGER, model_request_count INTEGER,
	model_retry_count INTEGER, tool_call_count INTEGER, tool_error_count INTEGER,
	input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
	status TEXT, cancelled_by_user INTEGER, error_type TEXT,
	PRIMARY KEY (session_id, turn_id)
);
`

// abfBaseMs 取 48 小时前整点（毫秒）：早于「今天 0 点」，--backfill 缺省
// 起点=该行的本地自然日。初始行落在 base 与 base+4h，三表水位=base+4h；
// 迟插入行落 base+1h（早于水位 3h，远在 SyncAll 的 10min 回退窗外）。
func abfBaseMs() int64 {
	t := time.Now().Add(-48 * time.Hour)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, t.Location()).UnixMilli()
}

// openBackfillDB 打开 sqlite 文件句柄（调用方 defer Close；不挂 Cleanup——
// 用完即关，防句柄跨到 cmdAnalyze 的只读打开）。
func openBackfillDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开 %s: %v", path, err)
	}
	return db
}

func backfillExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

// buildBackfillFixture 建假 ZCode db（耗时三表各两行初始数据：base 与
// base+4h）与空数据根，返回 db 路径与数据目录。
func buildBackfillFixture(t *testing.T) (dbPath, data string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "db.sqlite")
	data = filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	db := openBackfillDB(t, dbPath)
	defer db.Close()
	backfillExec(t, db, backfillZCodeSchema)
	base := abfBaseMs()
	for _, off := range []int64{0, 4 * 3600_000} {
		sfx := fmt.Sprint(off)
		insertBackfillModel(t, db, "m-"+sfx, "sess-a", "turn-1", base+off)
		backfillExec(t, db, `INSERT INTO tool_usage
			(id,session_id,turn_id,tool_call_id,tool_name,status,started_at)
			VALUES (?,?,?,?,?,?,?)`,
			"t-"+sfx, "sess-a", "turn-1", "call-"+sfx, "Read", "completed", base+off)
		backfillExec(t, db, `INSERT INTO turn_usage(session_id,turn_id,started_at,duration_ms,status)
			VALUES (?,?,?,?,?)`, "sess-a", "turn-"+sfx, base+off, 100, "completed")
	}
	return dbPath, data
}

// insertBackfillModel 插一行 model_usage。analyze 的 loadUsageIn/loadSentinels
// 把 logical_request_id/attempt_index/各 token 列扫进非可空类型（真实库恒有
// 值），夹具必须显式给值——留 NULL 即 Scan 报错。
func insertBackfillModel(t *testing.T, db *sql.DB, id, session, turn string, at int64) {
	t.Helper()
	backfillExec(t, db, `INSERT INTO model_usage
		(id, logical_request_id, attempt_index, session_id, turn_id, model_id, status, started_at,
		 input_tokens, output_tokens, cache_read_input_tokens, cache_creation_input_tokens, reasoning_tokens)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, "lrid-"+id, 0, session, turn, "glm", "completed", at, 10, 5, 1, 0, 0)
}

// insertBackfillLateRows 插迟插入行（三表各一行，started_at=base+1h）。
func insertBackfillLateRows(t *testing.T, dbPath string) {
	t.Helper()
	db := openBackfillDB(t, dbPath)
	defer db.Close()
	at := abfBaseMs() + 3600_000
	insertBackfillModel(t, db, "m-late", "sess-a", "turn-late", at)
	backfillExec(t, db, `INSERT INTO tool_usage
		(id,session_id,turn_id,tool_call_id,tool_name,status,started_at)
		VALUES (?,?,?,?,?,?,?)`,
		"t-late", "sess-a", "turn-late", "call-late", "Read", "completed", at)
	backfillExec(t, db, `INSERT INTO turn_usage(session_id,turn_id,started_at,duration_ms,status)
		VALUES (?,?,?,?,?)`, "sess-a", "turn-late", at, 100, "completed")
}

// seedBackfillWatermark 跑一轮常规增量同步（SyncAll），推进三表水位。
func seedBackfillWatermark(t *testing.T, dbPath, data string) {
	t.Helper()
	st, err := store.OpenLatency(data)
	if err != nil {
		t.Fatalf("OpenLatency(%s): %v", data, err)
	}
	defer st.Close()
	if _, err := latency.SyncAll(dbPath, data, st); err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
}

// expectBackfillLateRows 断言耗时明细库三表里迟插入行各 want 条（每表
// 逐行回显输入/期望/实际；库文件不存在时按 0 计）。
func expectBackfillLateRows(t *testing.T, data string, want int64, stage string) {
	t.Helper()
	got := map[string]int64{
		"lat_turn_usage": 0, "lat_model_usage": 0, "lat_tool_usage": 0,
	}
	// 库文件不存在=从未同步，三表按 0 计（禁 sql.Open 直连缺失库：首条查询
	// 会把库文件建出来）。
	latPath := filepath.Join(data, store.LatencyDBFile)
	if _, err := os.Stat(latPath); err == nil {
		ldb := openBackfillDB(t, latPath)
		defer ldb.Close()
		scan := func(table, q string, args ...any) {
			t.Helper()
			var n int64
			if err := ldb.QueryRow(q, args...).Scan(&n); err != nil {
				t.Fatalf("查 %s: %v", table, err)
			}
			got[table] = n
		}
		scan("lat_turn_usage", `SELECT COUNT(*) FROM lat_turn_usage WHERE session_id=? AND turn_id=?`,
			"sess-a", "turn-late")
		scan("lat_model_usage", `SELECT COUNT(*) FROM lat_model_usage WHERE id=?`, "m-late")
		scan("lat_tool_usage", `SELECT COUNT(*) FROM lat_tool_usage WHERE id=?`, "t-late")
	}
	for _, table := range []string{"lat_turn_usage", "lat_model_usage", "lat_tool_usage"} {
		t.Logf("%s | 表=%s | 期望迟插入行=%d | 实际=%d", stage, table, want, got[table])
		if got[table] != want {
			t.Errorf("%s: %s 迟插入行应 %d 条，得 %d", stage, table, want, got[table])
		}
	}
}

// TestAnalyzeBackfillRecoversLateRows 行为层：水位回退窗外的迟插入行，
// SyncAll（修正前 --backfill 的实际行为）补不回，analyze --backfill 补回。
func TestAnalyzeBackfillRecoversLateRows(t *testing.T) {
	dbPath, data := buildBackfillFixture(t)
	seedBackfillWatermark(t, dbPath, data) // 三表水位=base+4h
	insertBackfillLateRows(t, dbPath)      // 迟插入行 base+1h
	seedBackfillWatermark(t, dbPath, data) // 对照：常规增量两轮后仍缺
	expectBackfillLateRows(t, data, 0, "对照：SyncAll 补不回")

	if err := cmdAnalyze([]string{"--backfill", "--zcode-db", dbPath, "--data", data}); err != nil {
		t.Fatalf("analyze --backfill: %v", err)
	}
	expectBackfillLateRows(t, data, 1, "analyze --backfill 后")
}

// TestAnalyzeBackfillSyncSeam 注入点三层：①缺省=SyncFull；②带 --backfill
// 恰调一次且入参=CLI 解析结果、st 非 nil；③不带 --backfill 零调用、数据
// 目录不产生耗时明细库（现状保持）。
func TestAnalyzeBackfillSyncSeam(t *testing.T) {
	if got, want := reflect.ValueOf(latencyBackfillFn).Pointer(), reflect.ValueOf(latency.SyncFull).Pointer(); got != want {
		t.Fatalf("--backfill 同步注入点缺省应为 latency.SyncFull（代码指针 0x%x），得 0x%x（是否为 SyncAll=%v）",
			want, got, got == reflect.ValueOf(latency.SyncAll).Pointer())
	}
	dbPath, _ := buildBackfillFixture(t)
	orig := latencyBackfillFn
	t.Cleanup(func() { latencyBackfillFn = orig })
	var calls []string
	latencyBackfillFn = func(zcodeDB, dataDir string, st *store.LatencyStore) (latency.Stats, error) {
		if st == nil {
			t.Error("注入点应收到非 nil 的 LatencyStore")
		}
		calls = append(calls, fmt.Sprintf("zcodeDB=%s dataDir=%s st!=nil=%v", zcodeDB, dataDir, st != nil))
		return latency.Stats{Turns: 1, Models: 2, Tools: 3}, nil
	}
	run := func(name string, args ...string) {
		t.Helper()
		before := len(calls)
		if err := cmdAnalyze(args); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s | 输入=%v | 实际新增调用=%d %v", name, args, len(calls)-before, calls[before:])
	}

	// ② 带 --backfill：恰调一次。
	data1 := filepath.Join(t.TempDir(), "db")
	if err := os.MkdirAll(data1, 0o755); err != nil {
		t.Fatal(err)
	}
	run("带 --backfill", "--backfill", "--zcode-db", dbPath, "--data", data1)
	want := fmt.Sprintf("zcodeDB=%s dataDir=%s st!=nil=%v", dbPath, data1, true)
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("带 --backfill 应恰调一次且入参如 CLI 解析，期望 [%s]，得 %v", want, calls)
	}

	// ③ 不带 --backfill：零调用，无耗时明细库。
	data2 := filepath.Join(t.TempDir(), "db")
	if err := os.MkdirAll(data2, 0o755); err != nil {
		t.Fatal(err)
	}
	run("不带 --backfill", "--zcode-db", dbPath, "--data", data2)
	if len(calls) != 1 {
		t.Fatalf("不带 --backfill 不应调 latency 同步，得新增 %d 次: %v", len(calls)-1, calls[1:])
	}
	if _, err := os.Stat(filepath.Join(data2, store.LatencyDBFile)); !os.IsNotExist(err) {
		t.Fatalf("不带 --backfill 不应产生耗时明细库，stat err=%v", err)
	}
}
