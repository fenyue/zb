package latency

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// 测试零真实环境（项目不变量 6）：fixture=临时目录自建 ZCode db（三表
// +列+行，mode=rwc）与临时数据根，全程不触任何真实路径。

// baseMs 是 fixture 时间基准（2026-11-01 00:00 UTC，毫秒）。各表行
// started_at 拉开到 4h，末行=watermark；增量回退窗 10min → 二跑仅重写
// 末窗内行（精确计数见各测试）。
const baseMs = int64(1761955200000)

// fixture 源 id 采用真实 ZCode db 字符串主键形态（实证样例
// usage_model_main_turn_msg_<hex>_<n> / usage_tool_<hex>_<n>，非数值）。
var (
	mid1 = "usage_model_main_turn_msg_3f2a91b0_0"
	mid2 = "usage_model_main_turn_msg_3f2a91b0_1"
	mid3 = "usage_model_main_turn_msg_3f2a91b0_2"
	mid4 = "usage_model_main_turn_msg_5e11c2d4_0"
	mid5 = "usage_model_main_turn_msg_5e11c2d4_1"
	mid6 = "usage_model_main_turn_msg_5e11c2d4_2"
	tid1 = "usage_tool_9a01bb_0"
	tid2 = "usage_tool_9a01bb_1"
	tid3 = "usage_tool_9a01bb_2"
	tid4 = "usage_tool_9a01bb_3"
	tid5 = "usage_tool_9a01bb_4"
)

const fixtureSchema = `
CREATE TABLE turn_usage (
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
	PRIMARY KEY (session_id, turn_id)
);
CREATE TABLE model_usage (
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
CREATE TABLE tool_usage (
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
`

func openRW(t *testing.T, path string) *sql.DB {
	t.Helper()
	p := strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(filepath.ToSlash(path))
	db, err := sql.Open("sqlite", "file:"+p+"?mode=rwc") // driver 由 store 包 blank import 注册
	if err != nil {
		t.Fatalf("打开 %s: %v", path, err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func openLat(t *testing.T, dataDir string) *store.LatencyStore {
	t.Helper()
	st, err := store.OpenLatency(dataDir)
	if err != nil {
		t.Fatalf("OpenLatency(%s): %v", dataDir, err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func queryInt(t *testing.T, db *sql.DB, q string, args ...any) int64 {
	t.Helper()
	var v int64
	if err := db.QueryRow(q, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", q, err)
	}
	return v
}

func expectInt(t *testing.T, db *sql.DB, want int64, q string, args ...any) {
	t.Helper()
	if got := queryInt(t, db, q, args...); got != want {
		t.Fatalf("%s: got %d want %d", q, got, want)
	}
}

func expectStats(t *testing.T, got, want Stats) {
	t.Helper()
	if got != want {
		t.Fatalf("Stats 不符: got %+v want %+v", got, want)
	}
}

// buildFixture 建全量 fixture：ZCode db 三表 + 4/6/5 行 + 空数据根。
// 返回 ZCode db 路径、数据根与两侧已开连接（t.Cleanup 关闭）。
func buildFixture(t *testing.T) (zcodePath, dataDir string, zdb *sql.DB, ldb *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	zcodePath = filepath.Join(dir, "db.sqlite")
	dataDir = filepath.Join(dir, "data")
	zdb = openRW(t, zcodePath)
	mustExec(t, zdb, fixtureSchema)

	// turn_usage 4 行（无 id，PK=(session_id,turn_id)）
	mustExec(t, zdb, `INSERT INTO turn_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"sess-a", "t1", baseMs+3600_000, 100, 10, 2, 0, 1, 0, 100, 50, 10, "completed", 0, nil)
	mustExec(t, zdb, `INSERT INTO turn_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"sess-a", "t2", baseMs+7200_000, 200, 20, 3, 1, 2, 1, 200, 100, 20, "completed", 0, nil)
	mustExec(t, zdb, `INSERT INTO turn_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"sess-a", "t3", baseMs+14400_000, 300, 30, 1, 0, 0, 0, 150, 75, 15, "error", 0, "timeout")
	mustExec(t, zdb, `INSERT INTO turn_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"sess-b", "t9", baseMs+10800_000, nil, nil, 1, 0, 1, 0, 90, 45, 9, "completed", 0, nil)

	// model_usage 6 行（字符串主键 mid1..6；mid6=watermark）
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid1, "sess-a", "t1", "main", "glm-4.6", "zhipu", "api", "completed", baseMs, 80, 8, 0, 80, 40, 8, 0, nil)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid2, "sess-a", "t1", "main", "glm-4.6", "zhipu", "api", "completed", baseMs+600_000, 90, 9, 1, 80, 40, 8, 0, nil)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid3, "sess-a", "t2", "main", "glm-4.6", "zhipu", "api", "completed", baseMs+7200_000, 120, 12, 0, 200, 100, 20, 0, nil)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid4, "sess-a", "t3", "sub", "glm-4.6", "zhipu", "api", "completed", baseMs+14100_000, 110, 11, 0, 150, 75, 15, 0, nil)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid5, "sess-b", "t9", "main", "glm-4.6", "zhipu", "api", "completed", baseMs+10800_000, 95, 9, 0, 90, 45, 9, 0, nil)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mid6, "sess-a", "t3", "main", "glm-4.5-air", "zhipu", "api", "error", baseMs+14400_000, 130, 13, 2, 150, 0, 15, 0, "rate_limit")

	// tool_usage 5 行（字符串主键 tid1..5；tid5=watermark）
	mustExec(t, zdb, `INSERT INTO tool_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tid1, "sess-a", "t1", "call-1", "Read", "completed", baseMs, 5, 1, 0, 0, 0, nil)
	mustExec(t, zdb, `INSERT INTO tool_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tid2, "sess-a", "t1", "call-2", "Bash", "completed", baseMs+600_000, 40, nil, 0, 0, 0, nil)
	mustExec(t, zdb, `INSERT INTO tool_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tid3, "sess-a", "t2", "call-3", "Edit", "completed", baseMs+7200_000, 12, 2, 0, 0, 0, nil)
	mustExec(t, zdb, `INSERT INTO tool_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tid4, "sess-a", "t3", "call-4", "Bash", "error", baseMs+14100_000, 3000, nil, 1, 0, 0, "command_failed")
	mustExec(t, zdb, `INSERT INTO tool_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tid5, "sess-a", "t3", "call-5", "Grep", "completed", baseMs+14400_000, 8, 1, 0, 0, 0, nil)

	ldb = openRW(t, filepath.Join(dataDir, store.LatencyDBFile))
	return zcodePath, dataDir, zdb, ldb
}

// TestSyncAllFullAndIdempotent 全量同步行数与字段对拍 + 二跑幂等：
// 计数=回退窗内行数（turn 1 / model 2 / tool 2），库内行数不变。
func TestSyncAllFullAndIdempotent(t *testing.T) {
	zcodePath, dataDir, _, ldb := buildFixture(t)
	st := openLat(t, dataDir)

	stats, err := SyncAll(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("首次 SyncAll: %v", err)
	}
	expectStats(t, stats, Stats{Turns: 4, Models: 6, Tools: 5})

	// 字段对拍（SQL 断言，禁肉眼）
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_turn_usage
		WHERE session_id='sess-a' AND turn_id='t3' AND duration_ms=300
		AND status='error' AND error_type='timeout'`)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_turn_usage
		WHERE session_id='sess-b' AND turn_id='t9' AND duration_ms IS NULL
		AND time_to_first_token_ms IS NULL`)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_model_usage
		WHERE id=? AND session_id='sess-a' AND turn_id='t3' AND agent='sub'
		AND model_id='glm-4.6' AND duration_ms=110 AND started_at=?`, mid4, baseMs+14100_000)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_model_usage
		WHERE id=? AND model_id='glm-4.5-air' AND error_type='rate_limit' AND retry_count=2`, mid6)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_tool_usage
		WHERE id=? AND tool_name='Bash' AND exit_code=1 AND status='error'
		AND error_type='command_failed' AND time_to_first_output_ms IS NULL`, tid4)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_tool_usage
		WHERE id=? AND tool_call_id='call-2' AND time_to_first_output_ms IS NULL`, tid2)

	// 幂等：二跑只重写回退窗内行（wm=base+14400_000，窗=base+13800_000）
	stats2, err := SyncAll(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("二次 SyncAll: %v", err)
	}
	expectStats(t, stats2, Stats{Turns: 1, Models: 2, Tools: 2})
	expectInt(t, ldb, 4, `SELECT COUNT(*) FROM lat_turn_usage`)
	expectInt(t, ldb, 6, `SELECT COUNT(*) FROM lat_model_usage`)
	expectInt(t, ldb, 5, `SELECT COUNT(*) FROM lat_tool_usage`)
}

// TestSyncAllBackfill 后补行覆盖：窗内源行同 id 改值重同步 → lat 库更新。
func TestSyncAllBackfill(t *testing.T) {
	zcodePath, dataDir, zdb, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	if _, err := SyncAll(zcodePath, dataDir, st); err != nil {
		t.Fatalf("首次 SyncAll: %v", err)
	}
	expectInt(t, ldb, 110, `SELECT duration_ms FROM lat_model_usage WHERE id=?`, mid4)

	// 同 id 后补：改窗内行（mid4，started_at 不变——实测后补行行为）
	mustExec(t, zdb, `UPDATE model_usage SET duration_ms=999 WHERE id=?`, mid4)
	if _, err := SyncAll(zcodePath, dataDir, st); err != nil {
		t.Fatalf("重同步: %v", err)
	}
	expectInt(t, ldb, 999, `SELECT duration_ms FROM lat_model_usage WHERE id=?`, mid4)
	expectInt(t, ldb, 6, `SELECT COUNT(*) FROM lat_model_usage`)
}

// TestSyncAllMissingTurnTable 缺列降级：turn_usage 整表不存在 → 不报错、
// 该表计数 0、另两表照常。
func TestSyncAllMissingTurnTable(t *testing.T) {
	zcodePath, dataDir, zdb, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	mustExec(t, zdb, `DROP TABLE turn_usage`)

	stats, err := SyncAll(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("缺表 SyncAll 应 fail-open: %v", err)
	}
	expectStats(t, stats, Stats{Turns: 0, Models: 6, Tools: 5})
	expectInt(t, ldb, 0, `SELECT COUNT(*) FROM lat_turn_usage`)
	expectInt(t, ldb, 6, `SELECT COUNT(*) FROM lat_model_usage`)
	expectInt(t, ldb, 5, `SELECT COUNT(*) FROM lat_tool_usage`)
}

// TestSyncAllMissingColumn 单列缺失同样降级（ZCode schema 漂移兜底）。
func TestSyncAllMissingColumn(t *testing.T) {
	zcodePath, dataDir, zdb, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	mustExec(t, zdb, `ALTER TABLE model_usage DROP COLUMN provider_id`)

	stats, err := SyncAll(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("缺列 SyncAll 应 fail-open: %v", err)
	}
	expectStats(t, stats, Stats{Turns: 4, Models: 0, Tools: 5})
	expectInt(t, ldb, 0, `SELECT COUNT(*) FROM lat_model_usage`)
}

// TestUpsertTurnsReplace turn 的 REPLACE 语义：同 (session_id,turn_id)
// 两行只留后写者（lat 自增 id 换新、行数=1）。
func TestUpsertTurnsReplace(t *testing.T) {
	_, dataDir, _, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	d := int64(100)
	d2 := int64(200)
	if err := st.UpsertTurns([]store.LatencyTurn{
		{SessionID: "s1", TurnID: "r1", DurationMs: &d, StartedAt: &d2},
		{SessionID: "s1", TurnID: "r1", DurationMs: &d2},
	}); err != nil {
		t.Fatalf("UpsertTurns: %v", err)
	}
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_turn_usage WHERE session_id='s1' AND turn_id='r1'`)
	expectInt(t, ldb, 200, `SELECT duration_ms FROM lat_turn_usage WHERE session_id='s1' AND turn_id='r1'`)
}

// TestUpsertModelsReplace model/tool 按源 id 覆盖：同 id（字符串主键）
// 重写值生效、行数不变。
func TestUpsertModelsReplace(t *testing.T) {
	_, dataDir, _, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	d := int64(50)
	if err := st.UpsertModels([]store.LatencyModel{{ID: "usage_model_main_turn_msg_ut42_0", SessionID: "s", DurationMs: &d}}); err != nil {
		t.Fatalf("UpsertModels: %v", err)
	}
	d2 := int64(77)
	if err := st.UpsertModels([]store.LatencyModel{{ID: "usage_model_main_turn_msg_ut42_0", SessionID: "s", DurationMs: &d2}}); err != nil {
		t.Fatalf("UpsertModels 重写: %v", err)
	}
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_model_usage WHERE id=?`, "usage_model_main_turn_msg_ut42_0")
	expectInt(t, ldb, 77, `SELECT duration_ms FROM lat_model_usage WHERE id=?`, "usage_model_main_turn_msg_ut42_0")

	if err := st.UpsertTools([]store.LatencyTool{{ID: "usage_tool_ut7_0", SessionID: "s", ToolName: strPtr("Bash"), ExitCode: &d}}); err != nil {
		t.Fatalf("UpsertTools: %v", err)
	}
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_tool_usage WHERE id=?`, "usage_tool_ut7_0")
	expectInt(t, ldb, 50, `SELECT exit_code FROM lat_tool_usage WHERE id=?`, "usage_tool_ut7_0")
}

// TestMaxStartedAt watermark 语义：空表 (0,false,nil)；有值后返回；非法
// 表名报错（白名单防注入）。
func TestMaxStartedAt(t *testing.T) {
	_, dataDir, _, ldb := buildFixture(t)
	st := openLat(t, dataDir)

	if v, empty, err := st.MaxStartedAt(store.LatTableModels); err != nil || !empty || v != 0 {
		t.Fatalf("空表 watermark: v=%d empty=%v err=%v", v, empty, err)
	}
	mustExec(t, ldb, `INSERT INTO lat_model_usage (id, session_id, started_at) VALUES ('usage_model_main_turn_msg_3f2a91b0_0', 's', ?)`, baseMs)
	v, empty, err := st.MaxStartedAt(store.LatTableModels)
	if err != nil || empty || v != baseMs {
		t.Fatalf("有值 watermark: v=%d empty=%v err=%v", v, empty, err)
	}
	if _, _, err := st.MaxStartedAt("lat_model_usage; DROP TABLE lat_turn_usage"); err == nil {
		t.Fatal("非法表名应报错（白名单）")
	}
}

func strPtr(s string) *string { return &s }

// TestSyncAllNullIdSkipsRow NULL id 行单行跳过、该表其余行正常同步
// （行级 fail-open，禁整表丢弃）：model_usage 混入 id=NULL 极端行
// （TEXT 主键无 NOT NULL 约束可存 NULL；NULL 扫 string 必错）+ 一行
// 合法行 → NULL 行被跳过，合法行照常入 lat_model_usage，turn/tool 不受影响。
func TestSyncAllNullIdSkipsRow(t *testing.T) {
	zcodePath, dataDir, zdb, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (NULL,'sess-a','t1','main',
		'glm-4.6','zhipu','api','completed',?,60,6,0,60,30,6,0,NULL)`, baseMs)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES ('mx','sess-a','t1','main',
		'glm-4.6','zhipu','api','completed',?,60,6,0,60,30,6,0,NULL)`, baseMs)

	stats, err := SyncAll(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("NULL id 行应单行跳过不炸主链: %v", err)
	}
	// fixture 既有 6 行合法 model 行 + 本次新增 1 行 = 7 行全部正常同步，
	// 仅 NULL id 行被跳过（旧实现此处整表归 0）。
	expectStats(t, stats, Stats{Turns: 4, Models: 7, Tools: 5})
	expectInt(t, ldb, 7, `SELECT COUNT(*) FROM lat_model_usage`)
	expectInt(t, ldb, 4, `SELECT COUNT(*) FROM lat_turn_usage`)
	expectInt(t, ldb, 5, `SELECT COUNT(*) FROM lat_tool_usage`)
}

// ---- 每日全窗重拉（迟插入行补齐）----

// insertLateRows 往源库三表各插一条「迟插入行」：started_at 远早于当前
// 水位（fixture 水位=baseMs+14400_000，回退窗 10min）——模拟长回合在完成
// 时才落库、水位已被其他会话推进。
func insertLateRows(t *testing.T, zdb *sql.DB) {
	t.Helper()
	mustExec(t, zdb, `INSERT INTO turn_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"sess-late", "t-late", baseMs+1800_000, 456, 12, 1, 0, 0, 0, 70, 35, 7, "completed", 0, nil)
	mustExec(t, zdb, `INSERT INTO model_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"late-model", "sess-late", "t-late", "main", "glm-4.6", "zhipu", "api", "completed",
		baseMs+1800_000, 77, 7, 0, 70, 35, 7, 0, nil)
	mustExec(t, zdb, `INSERT INTO tool_usage VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"late-tool", "sess-late", "t-late", "call-late", "Read", "completed",
		baseMs+1800_000, 9, 1, 0, 0, 0, nil)
}

// dumpLat 导出 lat 三表全部业务列（按键序）做内容级幂等对拍；turn 表排除
// 自增 id（REPLACE 换新行 id 必变，非业务列）。
func dumpLat(t *testing.T, db *sql.DB) string {
	t.Helper()
	var sb strings.Builder
	for _, q := range []string{
		`SELECT session_id,turn_id,started_at,duration_ms,time_to_first_token_ms,
			model_request_count,model_retry_count,tool_call_count,tool_error_count,
			input_tokens,output_tokens,cache_read_input_tokens,status,cancelled_by_user,error_type
			FROM lat_turn_usage ORDER BY session_id,turn_id`,
		`SELECT * FROM lat_model_usage ORDER BY id`,
		`SELECT * FROM lat_tool_usage ORDER BY id`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatalf("columns: %v", err)
		}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("scan: %v", err)
			}
			fmt.Fprintf(&sb, "%v\n", vals)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		rows.Close()
	}
	return sb.String()
}

// TestFullSyncDailyRecoversLateRows：增量漏掉迟插入行（回退窗外）→ 跨天
// 全窗重拉补回、行数与源一致；同日不重复全量；重放幂等（内容逐行不变）。
func TestFullSyncDailyRecoversLateRows(t *testing.T) {
	zcodePath, dataDir, zdb, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	day1 := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	day2 := day1.AddDate(0, 0, 1)

	// 首跑：增量（镜像空=全量）+ 当日全窗重拉，去重状态落盘。
	if _, err := SyncAll(zcodePath, dataDir, st); err != nil {
		t.Fatalf("首次 SyncAll: %v", err)
	}
	full, ran := FullSyncDaily(zcodePath, dataDir, st, day1)
	if !ran || full != (Stats{Turns: 4, Models: 6, Tools: 5}) {
		t.Fatalf("首日应执行全窗重拉且为全量: ran=%v full=%+v", ran, full)
	}
	if day, err := readFullSyncDay(dataDir); err != nil || day != "2026-11-26" {
		t.Fatalf("去重状态应落盘为 2026-11-26: day=%q err=%v", day, err)
	}

	// 迟插入行：水位早被推进，增量（含 10min 回退窗）拉不到。
	insertLateRows(t, zdb)
	if _, err := SyncAll(zcodePath, dataDir, st); err != nil {
		t.Fatalf("增量 SyncAll: %v", err)
	}
	if _, ran := FullSyncDaily(zcodePath, dataDir, st, day1); ran {
		t.Fatal("同一天不应重复全量")
	}
	// 复现漏行：镜像仍缺三表的迟插入行（4/6/5，源为 5/7/6）。
	expectInt(t, ldb, 4, `SELECT COUNT(*) FROM lat_turn_usage`)
	expectInt(t, ldb, 6, `SELECT COUNT(*) FROM lat_model_usage`)
	expectInt(t, ldb, 5, `SELECT COUNT(*) FROM lat_tool_usage`)

	// 跨天：全窗重拉补回，行数与源一致，字段保真。
	full, ran = FullSyncDaily(zcodePath, dataDir, st, day2)
	if !ran || full != (Stats{Turns: 5, Models: 7, Tools: 6}) {
		t.Fatalf("跨天应执行全窗重拉并补回迟插入行: ran=%v full=%+v", ran, full)
	}
	expectInt(t, ldb, 5, `SELECT COUNT(*) FROM lat_turn_usage`)
	expectInt(t, ldb, 7, `SELECT COUNT(*) FROM lat_model_usage`)
	expectInt(t, ldb, 6, `SELECT COUNT(*) FROM lat_tool_usage`)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_turn_usage
		WHERE session_id='sess-late' AND turn_id='t-late' AND duration_ms=456 AND started_at=?`, baseMs+1800_000)
	expectInt(t, ldb, 77, `SELECT duration_ms FROM lat_model_usage WHERE id='late-model'`)
	expectInt(t, ldb, 1, `SELECT COUNT(*) FROM lat_tool_usage
		WHERE id='late-tool' AND tool_name='Read' AND time_to_first_output_ms=1`)

	// 重放幂等：再跑一次全窗重拉，行数与内容逐行不变。
	before := dumpLat(t, ldb)
	full, ran = FullSyncDaily(zcodePath, dataDir, st, day2.AddDate(0, 0, 1))
	if !ran || full != (Stats{Turns: 5, Models: 7, Tools: 6}) {
		t.Fatalf("再跨天应再次全窗重拉: ran=%v full=%+v", ran, full)
	}
	if after := dumpLat(t, ldb); after != before {
		t.Fatal("全窗重拉重放应幂等（内容逐行不变）")
	}
}

// TestFullSyncDailyStateAcrossHandles：去重状态落盘而非进程内——新句柄
// （模拟进程重启/leader 切换）同日不重跑；状态内容非法按未跑处理（照跑
// 一次）并覆写自愈。
func TestFullSyncDailyStateAcrossHandles(t *testing.T) {
	zcodePath, dataDir, _, _ := buildFixture(t)
	day := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	// st=nil：FullSyncDaily 自开自关（与调度器懒打开缓存不同的另一条路径）。
	if _, ran := FullSyncDaily(zcodePath, dataDir, nil, day); !ran {
		t.Fatal("首次应执行全窗重拉")
	}
	st := openLat(t, dataDir) // 新句柄=新进程视角
	if _, ran := FullSyncDaily(zcodePath, dataDir, st, day); ran {
		t.Fatal("同日新句柄（进程重启）不应重复全量")
	}
	if err := writeFullSyncDay(dataDir, "2026-13-45"); err != nil {
		t.Fatalf("写非法日期状态: %v", err)
	}
	if _, ran := FullSyncDaily(zcodePath, dataDir, st, day); !ran {
		t.Fatal("状态内容非法应按未跑处理（照跑一次）")
	}
	if got, err := readFullSyncDay(dataDir); err != nil || got != "2026-11-26" {
		t.Fatalf("非法状态应被覆写自愈: day=%q err=%v", got, err)
	}
}

// TestFullSyncDailyIncompleteRetries：全窗重拉中有表未走完（触发器模拟
// 瞬时写入失败）→ 不记「当日已跑」；5 分钟增量主链不受牵连；进程内退避
// ——未完成后 1 小时内即使故障已消除也不重放，窗外重试完成并落状态。
func TestFullSyncDailyIncompleteRetries(t *testing.T) {
	zcodePath, dataDir, _, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	day := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	mustExec(t, ldb, `CREATE TRIGGER reject_turn BEFORE INSERT ON lat_turn_usage
		BEGIN SELECT RAISE(ABORT, 'simulated lock'); END`)
	if _, ran := FullSyncDaily(zcodePath, dataDir, st, day); ran {
		t.Fatal("有表未走完不应记为当日已跑")
	}
	if d, err := readFullSyncDay(dataDir); err != nil || d != "" {
		t.Fatalf("未完成不应落去重状态: day=%q err=%v", d, err)
	}
	// 增量主链照常（与全窗重拉的失败互不影响）：model/tool 已被刚才的
	// 全窗重拉写满，增量只重写回退窗内行（2/2）；turn 仍被触发器拒写
	// （fail-open 计 0）。
	stats, err := SyncAll(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("SyncAll: %v", err)
	}
	expectStats(t, stats, Stats{Turns: 0, Models: 2, Tools: 2})
	mustExec(t, ldb, `DROP TRIGGER reject_turn`)
	// 退避窗内（距未完成的尝试 30 分钟）：故障已消除也不重放。
	if _, ran := FullSyncDaily(zcodePath, dataDir, st, day.Add(30*time.Minute)); ran {
		t.Fatal("未完成后 1 小时内不应重放全窗重拉")
	}
	full, ran := FullSyncDaily(zcodePath, dataDir, st, day.Add(2*time.Hour))
	if !ran || full != (Stats{Turns: 4, Models: 6, Tools: 5}) {
		t.Fatalf("退避窗过后应重试并完成: ran=%v full=%+v", ran, full)
	}
	if d, err := readFullSyncDay(dataDir); err != nil || d != "2026-11-26" {
		t.Fatalf("完成后应落去重状态: day=%q err=%v", d, err)
	}
}

// TestSyncFullIncompleteReturnsError：显式入口 fail-closed——单表可重试失败
// 时 SyncFull 返回 error 并点名未完成的表与原因，Stats 反映已走完的表；
// 故障消除后重跑成功（重放幂等）。
func TestSyncFullIncompleteReturnsError(t *testing.T) {
	zcodePath, dataDir, _, ldb := buildFixture(t)
	st := openLat(t, dataDir)
	mustExec(t, ldb, `CREATE TRIGGER reject_model BEFORE INSERT ON lat_model_usage
		BEGIN SELECT RAISE(ABORT, 'simulated lock'); END`)
	stats, err := SyncFull(zcodePath, dataDir, st)
	if err == nil {
		t.Fatal("有表未走完时 SyncFull 应返回 error（显式 CLI 入口 fail-closed）")
	}
	ie, ok := err.(*incompleteErr)
	if !ok || len(ie.failed) != 1 || ie.failed[0].table != "model_usage" {
		t.Fatalf("error 应点名未完成的表 model_usage，得 %v（%T）", err, err)
	}
	for _, want := range []string{"model_usage", "simulated lock"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error 文案应含 %q，得 %q", want, err.Error())
		}
	}
	// Stats 反映已走完的表；未走完的表计 0，镜像确无其行。
	expectStats(t, stats, Stats{Turns: 4, Models: 0, Tools: 5})
	expectInt(t, ldb, 4, `SELECT COUNT(*) FROM lat_turn_usage`)
	expectInt(t, ldb, 0, `SELECT COUNT(*) FROM lat_model_usage`)
	expectInt(t, ldb, 5, `SELECT COUNT(*) FROM lat_tool_usage`)
	mustExec(t, ldb, `DROP TRIGGER reject_model`)
	stats, err = SyncFull(zcodePath, dataDir, st)
	if err != nil {
		t.Fatalf("故障消除后 SyncFull 应成功: %v", err)
	}
	expectStats(t, stats, Stats{Turns: 4, Models: 6, Tools: 5})
}

// TestFullSyncAttemptAllowed 退避闸边界：登记即计时、窗内拒绝、满窗放行、
// 成功即清除、时钟回拨不因负差值被长期封堵。
func TestFullSyncAttemptAllowed(t *testing.T) {
	// 进程内状态按数据根隔离：TempDir 保证不与其他用例串扰。
	dir := filepath.Join(t.TempDir(), "data")
	t0 := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	if !fullSyncAttemptAllowed(dir, t0) {
		t.Fatal("首次尝试应放行")
	}
	if fullSyncAttemptAllowed(dir, t0.Add(fullSyncRetryBackoff-time.Nanosecond)) {
		t.Fatal("距未完成尝试不足 1 小时不应放行")
	}
	if !fullSyncAttemptAllowed(dir, t0.Add(fullSyncRetryBackoff)) {
		t.Fatal("满 1 小时应放行")
	}
	// 成功清除登记后立即解除退避（恢复按日节流）：距上次尝试仅 1ns 也放行。
	fullSyncAttemptSucceeded(dir)
	if !fullSyncAttemptAllowed(dir, t0.Add(fullSyncRetryBackoff+time.Nanosecond)) {
		t.Fatal("成功后应清除退避登记")
	}
	// 时钟回拨（now 早于登记时刻）：放行并按新时刻重记，窗内再次拒绝。
	t1 := t0.Add(3 * time.Hour)
	if !fullSyncAttemptAllowed(dir, t1) {
		t.Fatal("前置：回拨前应放行并登记 t1")
	}
	back := t1.Add(-time.Hour)
	if !fullSyncAttemptAllowed(dir, back) {
		t.Fatal("时钟回拨后应放行")
	}
	if fullSyncAttemptAllowed(dir, back.Add(time.Minute)) {
		t.Fatal("回拨放行后应以新时刻重新登记（窗内再次拒绝）")
	}
}

// TestFullSyncDailySchemaMissingMarksDay：源表缺失（ZCode 旧版 schema，
// 重试无益）不算未完成——当日照记已跑；源库打不开（探测查询失败，可
// 重试）不记已跑。
func TestFullSyncDailySchemaMissingMarksDay(t *testing.T) {
	zcodePath, dataDir, zdb, _ := buildFixture(t)
	st := openLat(t, dataDir)
	day := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	mustExec(t, zdb, `DROP TABLE turn_usage`)
	full, ran := FullSyncDaily(zcodePath, dataDir, st, day)
	if !ran || full != (Stats{Turns: 0, Models: 6, Tools: 5}) {
		t.Fatalf("schema 缺失不应算未完成: ran=%v full=%+v", ran, full)
	}
	if d, err := readFullSyncDay(dataDir); err != nil || d != "2026-11-26" {
		t.Fatalf("schema 缺失场景应落去重状态: day=%q err=%v", d, err)
	}
	missing := filepath.Join(t.TempDir(), "no-such.sqlite")
	if _, ran := FullSyncDaily(missing, dataDir, st, day.AddDate(0, 0, 1)); ran {
		t.Fatal("源库打不开不应记为已跑")
	}
	if d, err := readFullSyncDay(dataDir); err != nil || d != "2026-11-26" {
		t.Fatalf("源库打开失败不应改动去重状态: day=%q err=%v", d, err)
	}
}
