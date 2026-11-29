package stale

// offpeak_test —— OffPeakSessionRunning / OffPeakRunningTaskPrompt 只读查询
// 测试。闲时提醒档（kickoff/心跳/final 注入+offpeak-state 去重）2026-11-27
// 用户拍板整删（闲时与普通会话同提示，不再区分）；本查询是 off_peak_tasks 票
// 的唯一消费面：guard 写入三档（闲时项目外写=deny）与 statusbar 琥珀「闲时」
// 段共用判据；2026-11-28 起 steer 闲时插话拦截另用 OffPeakRunningTaskPrompt
// （任务原文匹配=派发豁免）。行为契约不变。

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// newTasksDB 假根 tasks-index.sqlite：off_peak_tasks 手写最小 DDL（检测只
// 消费 session_id/status/started_at/updated_at/prompt 五列；列名 2026-10-17
// 对真库 PRAGMA table_info 核验，prompt 列 2026-11-28 steer 豁免 d 消费）。
func newTasksDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, updated_at INTEGER, prompt TEXT)`); err != nil {
		t.Fatal(err)
	}
}

// seedTask 插一条 off_peak_tasks（startedAtMS=unix ms；0=NULL）。
func seedTask(t *testing.T, dbPath, sessionID, status string, startedAtMS int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var started any
	if startedAtMS != 0 {
		started = startedAtMS
	}
	if _, err := db.Exec(
		`INSERT INTO off_peak_tasks(off_peak_task_id, session_id, status, started_at, updated_at)
		 VALUES(?,?,?,?,?)`,
		fmt.Sprintf("opt_%s_%s_%d", sessionID, status, time.Now().UnixNano()),
		sessionID, status, started, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

// OffPeakSessionRunning 只读查询（2026-11-24 围栏写入三档）：running→
// (true,nil)；queued/completed/无行/库缺失→(false,nil)；坏库/表缺→
// (false,err)；零写副作用；home 推导路径（<home>/.zcode/v2/tasks-index.sqlite）
// 经导出入口核验。
func TestOffPeakSessionRunningQuery(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	v2 := filepath.Join(home, ".zcode", "v2")
	if err := os.MkdirAll(v2, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(v2, "tasks-index.sqlite")
	newTasksDB(t, dbPath)
	now := time.Now()
	seedTask(t, dbPath, "sess_q_run", "running", now.Add(-30*time.Minute).UnixMilli())
	seedTask(t, dbPath, "sess_q_queued", "queued", now.UnixMilli())
	seedTask(t, dbPath, "sess_q_done", "completed", now.UnixMilli())

	running, err := OffPeakSessionRunning(home, "sess_q_run")
	if err != nil || !running {
		t.Fatalf("running 应 (true,nil)，得 (%v,%v)", running, err)
	}
	// 非 running 与无行：(false, nil)。
	for _, sid := range []string{"sess_q_queued", "sess_q_done", "sess_q_norow"} {
		running, err := OffPeakSessionRunning(home, sid)
		if err != nil || running {
			t.Fatalf("%s 应 (false,nil)，得 (%v,%v)", sid, running, err)
		}
	}
	// 库缺失：(false, nil)——普通环境常态非错误。
	running, err = OffPeakSessionRunning(filepath.Join(dir, "nohome"), "sess_q_run")
	if err != nil || running {
		t.Fatalf("库缺失应 (false,nil)，得 (%v,%v)", running, err)
	}
	// 坏库与表缺失：(false, err)——消费方按 false（fail-open）。
	badDB := filepath.Join(dir, "bad.sqlite")
	if err := os.WriteFile(badDB, []byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if running, err := offPeakRunningTicket(badDB, "x"); err == nil || running {
		t.Fatalf("坏库应 (false,err)，得 (%v,%v)", running, err)
	}
	notaskDB := filepath.Join(dir, "notasks.sqlite")
	ndb, err := sql.Open("sqlite", notaskDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ndb.Exec(`CREATE TABLE other(x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	ndb.Close()
	if running, err := offPeakRunningTicket(notaskDB, "x"); err == nil || running {
		t.Fatalf("表缺失应 (false,err)，得 (%v,%v)", running, err)
	}
	// 零写副作用：查询路径纯只读，不落任何去重状态文件。
	if _, err := os.Stat(filepath.Join(dir, "offpeak-state.json")); !os.IsNotExist(err) {
		t.Fatalf("只读查询不得落状态文件: %v", err)
	}
}

// seedTaskPrompt 插一条带任务原文的 off_peak_tasks 票（updatedAtMS 显式：
// 新查询按 updated_at 倒序取首）。
func seedTaskPrompt(t *testing.T, dbPath, sessionID, status, prompt string, updatedAtMS int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		`INSERT INTO off_peak_tasks(off_peak_task_id, session_id, status, started_at, updated_at, prompt)
		 VALUES(?,?,?,?,?,?)`,
		fmt.Sprintf("opt_%s_%s_%d", sessionID, status, time.Now().UnixNano()),
		sessionID, status, updatedAtMS, updatedAtMS, prompt); err != nil {
		t.Fatal(err)
	}
}

// OffPeakRunningTaskPrompt 只读查询（2026-11-28 steer 豁免 d）：一次拿到最新
// 一行票的 prompt 与 running；updated_at 倒序取首；running/completed/无行/
// 库缺失/坏库/表缺全覆盖；零写副作用。
func TestOffPeakRunningTaskPrompt(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	dbPath := filepath.Join(home, ".zcode", "v2", "tasks-index.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	newTasksDB(t, dbPath)
	now := time.Now()
	seedTaskPrompt(t, dbPath, "sess_p_run", "running", "整理今天的候选教训", now.Add(-30*time.Minute).UnixMilli())
	seedTaskPrompt(t, dbPath, "sess_p_done", "completed", "已完成的任务原文", now.UnixMilli())
	// 同会话两行：updated_at 新者胜（倒序取首）。
	seedTaskPrompt(t, dbPath, "sess_p_multi", "completed", "旧任务原文", now.Add(-time.Hour).UnixMilli())
	seedTaskPrompt(t, dbPath, "sess_p_multi", "running", "新任务原文", now.UnixMilli())

	prompt, running, err := OffPeakRunningTaskPrompt(home, "sess_p_run")
	if err != nil || !running || prompt != "整理今天的候选教训" {
		t.Fatalf("running 应 (任务原文,true,nil)，得 (%q,%v,%v)", prompt, running, err)
	}
	if prompt, running, err := OffPeakRunningTaskPrompt(home, "sess_p_done"); err != nil || running {
		t.Fatalf("completed 应 (_,false,nil)，得 (%q,%v,%v)", prompt, running, err)
	}
	if prompt, running, err := OffPeakRunningTaskPrompt(home, "sess_p_multi"); err != nil || !running || prompt != "新任务原文" {
		t.Fatalf("updated_at 倒序取首应 (新任务原文,true,nil)，得 (%q,%v,%v)", prompt, running, err)
	}
	if prompt, running, err := OffPeakRunningTaskPrompt(home, "sess_p_norow"); err != nil || running || prompt != "" {
		t.Fatalf("无行应 (\"\",false,nil)，得 (%q,%v,%v)", prompt, running, err)
	}
	// 库缺失：(false, nil)——普通环境常态非错误。
	if prompt, running, err := OffPeakRunningTaskPrompt(filepath.Join(dir, "nohome"), "sess_p_run"); err != nil || running || prompt != "" {
		t.Fatalf("库缺失应 (\"\",false,nil)，得 (%q,%v,%v)", prompt, running, err)
	}
	// 坏库与表缺失：("", false, err)——消费方按 false（fail-open）。
	badDB := filepath.Join(dir, "bad.sqlite")
	if err := os.WriteFile(badDB, []byte("this is not a sqlite database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if prompt, running, err := offPeakRunningTicketPrompt(badDB, "x"); err == nil || running || prompt != "" {
		t.Fatalf("坏库应 (\"\",false,err)，得 (%q,%v,%v)", prompt, running, err)
	}
	notaskDB := filepath.Join(dir, "notasks.sqlite")
	ndb, err := sql.Open("sqlite", notaskDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ndb.Exec(`CREATE TABLE other(x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	ndb.Close()
	if prompt, running, err := offPeakRunningTicketPrompt(notaskDB, "x"); err == nil || running || prompt != "" {
		t.Fatalf("表缺失应 (\"\",false,err)，得 (%q,%v,%v)", prompt, running, err)
	}
}
