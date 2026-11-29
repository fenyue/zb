// latency_retention_test.go：syncLatency 成功路径后的每日保留期清理
// 时间门测试——首跑清旧行置位门；同日二次调用被拦截（新插超期行不删）；
// 跨日门放行续删。零真实环境（TempDir 假根 + 固定 Now 注入）。
package serve

import (
	"database/sql"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"zb/internal/ops"
	"zb/internal/store"
)

func TestLatencyRetentionDayGate(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.Local)
	// 真实层级（审计 P1 2026-11-24）：dataRoot=数据根，dataDir=<root>/db，
	// ops 根=<root>/ops（Scheduler 须经 OpsRunner.Dirs 读那份 config）。
	// 两处 config 内容不同：旧 bug（读 <dataDir>/ops）会取 90 → 364 天行
	// 也被删；新语义取 365 → 364 天行留。两处均在 TempDir 内。
	dataRoot := t.TempDir()
	dataDir := filepath.Join(dataRoot, "db")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll db: %v", err)
	}
	// 错误路径（<dataDir>/ops/config.json）：锁死旧 bug 语义永不再现。
	if err := ops.SaveConfig(ops.NewDirs(dataDir), ops.Config{LatRetentionDays: 90}); err != nil {
		t.Fatalf("SaveConfig(wrong path): %v", err)
	}
	// 保留天数走 ops config 真路径（提案 #4：lat_retention_days=365 保
	// 366/364 边界语义；缺省 180 的守卫见 TestLatencyRetentionDefaultWindow）。
	if err := ops.SaveConfig(ops.NewDirs(dataRoot), ops.Config{LatRetentionDays: 365}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	sched := &Scheduler{
		DataDir:   dataDir,
		OpsRunner: &ops.Runner{Dirs: ops.NewDirs(dataRoot)},
		Now:       func() time.Time { return now },
		Log:       log.New(io.Discard, "", 0),
	}
	st, err := store.OpenLatency(dataDir)
	if err != nil {
		t.Fatalf("OpenLatency: %v", err)
	}
	sched.latStore = st
	t.Cleanup(sched.CloseLatency)

	// 独立连接数三表总行数（LatencyStore 不导出 count；WAL 多连接读安全）。
	raw, err := sql.Open("sqlite", filepath.Join(dataDir, store.LatencyDBFile))
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	countAll := func() int64 {
		t.Helper()
		var n int64
		if err := raw.QueryRow(`SELECT
			(SELECT COUNT(*) FROM lat_turn_usage) +
			(SELECT COUNT(*) FROM lat_model_usage) +
			(SELECT COUNT(*) FROM lat_tool_usage)`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	addTurn := func(tag string, ageDays int) {
		t.Helper()
		ts := now.AddDate(0, 0, -ageDays).UnixMilli()
		if err := st.UpsertTurns([]store.LatencyTurn{
			{SessionID: "s-" + tag, TurnID: tag, StartedAt: &ts},
		}); err != nil {
			t.Fatalf("upsert %s: %v", tag, err)
		}
	}

	// 首跑：366 天旧行被删（364 天新行留），时间门置位。
	addTurn("old1", 366)
	addTurn("new1", 364)
	sched.latencyRetention()
	if got := countAll(); got != 1 {
		t.Fatalf("首跑后应剩 1 行（364 天新行），得 %d", got)
	}
	// 同日二次调用：门拦截——期间新插的 366 天旧行不被删。
	addTurn("old2", 366)
	sched.latencyRetention()
	if got := countAll(); got != 2 {
		t.Fatalf("同日二次调用应被时间门拦截（old2 应保留），得 %d 行", got)
	}
	// 跨日：门放行，old2（相对新 now 已 367 天）被删。
	tomorrow := now.AddDate(0, 0, 1)
	sched.Now = func() time.Time { return tomorrow }
	sched.latencyRetention()
	if got := countAll(); got != 1 {
		t.Fatalf("跨日重跑应删 old2（剩 1 行），得 %d", got)
	}
	// 提案 #4：被删旧行进 lat_monthly（两轮共删 old1/old2，同月同组累加）。
	var aggCnt int64
	if err := raw.QueryRow(`SELECT COALESCE(SUM(cnt),0) FROM lat_monthly WHERE scope='turn'`).Scan(&aggCnt); err != nil {
		t.Fatalf("读 lat_monthly: %v", err)
	}
	if aggCnt != 2 {
		t.Fatalf("lat_monthly turn 组 cnt 应 2（old1+old2），得 %d", aggCnt)
	}
}

// TestLatencyRetentionDefaultWindow：无 config 文件时保留窗回落缺省 180
// （提案 #4：365→180）——200 天行删、179 天行留。
func TestLatencyRetentionDefaultWindow(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.Local)
	dataRoot := t.TempDir()
	dataDir := filepath.Join(dataRoot, "db")
	// 刻意不写任何 config（含错误路径 <dataDir>/ops 也不写）：走
	// DefaultLatRetentionDays=180；装配方式与 DayGate 一致（真路径语义）。
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll db: %v", err)
	}
	sched := &Scheduler{
		DataDir:   dataDir,
		OpsRunner: &ops.Runner{Dirs: ops.NewDirs(dataRoot)},
		Now:       func() time.Time { return now },
		Log:       log.New(io.Discard, "", 0),
	}
	st, err := store.OpenLatency(dataDir)
	if err != nil {
		t.Fatalf("OpenLatency: %v", err)
	}
	sched.latStore = st
	t.Cleanup(sched.CloseLatency)
	for _, tag := range []string{"d200", "d179"} {
		age := 200
		if tag == "d179" {
			age = 179
		}
		ts := now.AddDate(0, 0, -age).UnixMilli()
		if err := st.UpsertTurns([]store.LatencyTurn{
			{SessionID: "s-" + tag, TurnID: tag, StartedAt: &ts},
		}); err != nil {
			t.Fatalf("upsert %s: %v", tag, err)
		}
	}
	sched.latencyRetention()
	raw, err := sql.Open("sqlite", filepath.Join(dataDir, store.LatencyDBFile))
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	var n int64
	if err := raw.QueryRow(`SELECT COUNT(*) FROM lat_turn_usage`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("缺省 180 窗：200 天行删、179 天行留（应剩 1），得 %d", n)
	}
	var aggCnt int64
	if err := raw.QueryRow(`SELECT cnt FROM lat_monthly WHERE scope='turn'`).Scan(&aggCnt); err != nil {
		t.Fatalf("读 lat_monthly: %v", err)
	}
	if aggCnt != 1 {
		t.Fatalf("lat_monthly turn cnt 应 1（d200），得 %d", aggCnt)
	}
}
