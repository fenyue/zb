// latency_fullsync_test.go：syncLatency（incr 成功路径）挂接的每日全窗重拉
// ——迟插入行被增量水位漏掉后由全窗重拉补回；同日不重复、跨天再跑；进程
// 内时间门与落盘去重状态双保险（落盘状态丢失时同进程同日仍不重放）。零
// 真实环境（TempDir 自建源库与数据根 + 固定 Now 注入）。
package serve

import (
	"database/sql"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/latency"
	"zb/internal/store"
)

func TestSyncLatencyDailyFullPull(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	dir := t.TempDir()
	zcodePath := filepath.Join(dir, "zcode.sqlite")
	dataDir := filepath.Join(dir, "data")
	p := strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(filepath.ToSlash(zcodePath))
	zdb, err := sql.Open("sqlite", "file:"+p+"?mode=rwc") // driver 由 store 包 blank import 注册
	if err != nil {
		t.Fatalf("打开源库: %v", err)
	}
	t.Cleanup(func() { zdb.Close() })
	// 仅 model_usage（latency 同步所需全部列）；turn/tool 源表不存在走
	// fail-open 跳过（schema 缺失类不算未完成），不影响断言。
	if _, err := zdb.Exec(`CREATE TABLE model_usage (
		id TEXT PRIMARY KEY, session_id TEXT NOT NULL, turn_id TEXT, agent TEXT,
		model_id TEXT, provider_id TEXT, query_source TEXT, status TEXT,
		started_at INTEGER, duration_ms INTEGER, time_to_first_token_ms INTEGER,
		retry_count INTEGER, input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, cancelled_by_user INTEGER, error_type TEXT
	)`); err != nil {
		t.Fatalf("建源表: %v", err)
	}
	insertModel := func(id string, startedAt int64) {
		t.Helper()
		if _, err := zdb.Exec(`INSERT INTO model_usage VALUES
			(?,'s1','t1','main','m','p','api','completed',?,10,1,0,100,5,50,0,NULL)`, id, startedAt); err != nil {
			t.Fatalf("插 %s: %v", id, err)
		}
	}
	insertModel("m1", now.Add(-2*time.Hour).UnixMilli())
	sched := &Scheduler{
		ZCodeDB: zcodePath, DataDir: dataDir,
		Now: func() time.Time { return now },
		Log: log.New(io.Discard, "", 0),
	}
	t.Cleanup(sched.CloseLatency) // 直调 syncLatency 不走 Start 的 goroutine defer
	raw, err := sql.Open("sqlite", filepath.Join(dataDir, store.LatencyDBFile))
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	count := func() int64 {
		t.Helper()
		var n int64
		if err := raw.QueryRow(`SELECT COUNT(*) FROM lat_model_usage`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	// tick 模拟 incrRun 成功路径的后半段：增量同步 + 每日全窗重拉。
	tick := func() {
		sched.syncLatency()
		sched.latencyFullSync()
	}

	// 首跑：增量（镜像空=全量）+ 当日全窗重拉（落盘状态+进程内时间门置位）。
	tick()
	if got := count(); got != 1 {
		t.Fatalf("首跑后镜像应 1 行，得 %d", got)
	}
	// 迟插入行：started_at 早于水位-回退窗（10min）——增量拉不到。
	insertModel("m-late", now.Add(-6*time.Hour).UnixMilli())
	// 落盘状态丢失（模拟状态写失败/被清）：同进程同日仍受进程内时间门
	// 拦截，不逐 tick 重放全量——迟插入行此刻仍缺（增量漏行的复现）。
	if err := os.Remove(latency.FullSyncStatePath(dataDir)); err != nil {
		t.Fatalf("删状态文件: %v", err)
	}
	tick()
	if got := count(); got != 1 {
		t.Fatalf("同日（进程内门）不应重放全量，迟插入行应仍缺失，得 %d 行", got)
	}
	// 跨天：全窗重拉补回，行数与源一致。
	now = now.AddDate(0, 0, 1)
	tick()
	if got := count(); got != 2 {
		t.Fatalf("跨天全窗重拉应补回迟插入行（源 2 行），得 %d 行", got)
	}
}

// TestLatencyFullSyncBackoffAfterIncomplete：全窗重拉未完成时不落去重状态
// ——若不退避，其后每个有新请求的增量 tick（5 分钟）都会重放一次全量。
// 进程内退避 1 小时：故障消除后窗内仍不重放，窗外重试并落状态；增量主链
// （syncLatency）不受退避牵连。「是否重放」以去重状态文件为证：故障已
// 消除，再尝试一次全量就会成功落状态。
func TestLatencyFullSyncBackoffAfterIncomplete(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	dir := t.TempDir()
	zcodePath := filepath.Join(dir, "zcode.sqlite")
	dataDir := filepath.Join(dir, "data")
	p := strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(filepath.ToSlash(zcodePath))
	zdb, err := sql.Open("sqlite", "file:"+p+"?mode=rwc")
	if err != nil {
		t.Fatalf("打开源库: %v", err)
	}
	t.Cleanup(func() { zdb.Close() })
	if _, err := zdb.Exec(`CREATE TABLE model_usage (
		id TEXT PRIMARY KEY, session_id TEXT NOT NULL, turn_id TEXT, agent TEXT,
		model_id TEXT, provider_id TEXT, query_source TEXT, status TEXT,
		started_at INTEGER, duration_ms INTEGER, time_to_first_token_ms INTEGER,
		retry_count INTEGER, input_tokens INTEGER, output_tokens INTEGER,
		cache_read_input_tokens INTEGER, cancelled_by_user INTEGER, error_type TEXT
	)`); err != nil {
		t.Fatalf("建源表: %v", err)
	}
	if _, err := zdb.Exec(`INSERT INTO model_usage VALUES
		(?,'s1','t1','main','m','p','api','completed',?,10,1,0,100,5,50,0,NULL)`,
		"m1", now.Add(-2*time.Hour).UnixMilli()); err != nil {
		t.Fatalf("插 m1: %v", err)
	}
	sched := &Scheduler{
		ZCodeDB: zcodePath, DataDir: dataDir,
		Now: func() time.Time { return now },
		Log: log.New(io.Discard, "", 0),
	}
	t.Cleanup(sched.CloseLatency)
	sched.syncLatency() // 首轮增量：建镜像库并入 1 行
	raw, err := sql.Open("sqlite", filepath.Join(dataDir, store.LatencyDBFile))
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	// 单表可重试失败：全窗重拉对 lat_model_usage 的写入一律被拒。
	if _, err := raw.Exec(`CREATE TRIGGER reject_model BEFORE INSERT ON lat_model_usage
		BEGIN SELECT RAISE(ABORT, 'simulated lock'); END`); err != nil {
		t.Fatalf("挂拒写触发器: %v", err)
	}
	state := func() string {
		b, err := os.ReadFile(latency.FullSyncStatePath(dataDir))
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			t.Fatalf("读去重状态: %v", err)
		}
		return string(b)
	}
	tick := func() {
		sched.syncLatency()
		sched.latencyFullSync()
	}

	// 未完成：不落去重状态，进程内时间门也不置位。
	tick()
	if st, day := state(), sched.lastLatFullDay; st != "" || day != "" {
		t.Fatalf("未完成不应落去重状态/置时间门: state=%q day=%q", st, day)
	}
	// 故障消除后的下一个增量 tick（5 分钟后）：退避窗内不重放。
	if _, err := raw.Exec(`DROP TRIGGER reject_model`); err != nil {
		t.Fatalf("撤触发器: %v", err)
	}
	now = now.Add(5 * time.Minute)
	tick()
	if st, day := state(), sched.lastLatFullDay; st != "" || day != "" {
		t.Fatalf("未完成后 1 小时内不应重放全窗重拉（状态落盘=又跑了一次全量）: state=%q day=%q", st, day)
	}
	// 退避窗过后：重试完成，落状态+置时间门（恢复按日节流）。
	now = now.Add(time.Hour)
	tick()
	if st, day := state(), sched.lastLatFullDay; !strings.Contains(st, `"full_sync_day":"2026-11-26"`) || day != "2026-11-26" {
		t.Fatalf("退避窗过后应重试并完成: state=%q day=%q", st, day)
	}
}
