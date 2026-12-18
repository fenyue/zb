// audit CLI 退出码契约测试（2026-12-18 M4）：进程内调用 cmdAudit，临时夹具
// db（--db 注入，零真实环境）覆盖 0=无卡死 / 2=有卡死 / 1=运行错误 /
// 2=用法错，以及 --json 三契约键与 stdout 纯 JSON。
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// newAuditFixtureDB 建四表夹具：stuck=true 插一个 C1 卡死会话（最新 part
// step-start 且距今 2h），否则只插新鲜会话。
func newAuditFixtureDB(t *testing.T, stuck bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	newest := ms(-5 * time.Minute)
	data := `{"type":"text","text":"进行中"}`
	kind := "新鲜会话"
	if stuck {
		newest = ms(-2 * time.Hour)
		data = `{"type":"step-start"}`
		kind = "卡死会话"
	}
	stmts := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT,
			time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT,
			started_at INTEGER, completed_at INTEGER, status TEXT,
			error_type TEXT, error_message TEXT)`,
		`INSERT INTO session VALUES ('sess-cli-0001', '` + kind + `', 1, 2)`,
		`INSERT INTO part VALUES ('p1', 'm1', 'sess-cli-0001', ` +
			strconv.FormatInt(newest, 10) + `, ` + strconv.FormatInt(newest, 10) + `, '` + data + `', 1)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("夹具语句失败: %v\n%s", err, s)
		}
	}
	return path
}

// runAudit 进程内调用 cmdAudit（stdout/stderr 走缓冲，零真实终端）。
func runAudit(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var so, se bytes.Buffer
	code = cmdAudit(args, &so, &se)
	return code, so.String(), se.String()
}

// TestAuditStuckCLIExitCodes 退出码与 --json 契约。
func TestAuditStuckCLIExitCodes(t *testing.T) {
	// 有卡死 → exit 2，--json 三契约键齐全，stdout 纯 JSON
	stuckDB := newAuditFixtureDB(t, true)
	code, out, errOut := runAudit(t, "stuck", "--db", stuckDB, "--json")
	if code != 2 {
		t.Fatalf("有卡死应 exit 2，得 %d（stderr=%q）", code, errOut)
	}
	if errOut != "" {
		t.Fatalf("--json 模式 stderr 应为空，得 %q", errOut)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("stdout 应为纯 JSON 对象，解析失败: %v\n%s", err, out)
	}
	for _, k := range []string{"stale_sessions", "error_signatures", "skipped_rows"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("--json 应恒含契约键 %q，实际: %v", k, m)
		}
	}
	if v, ok := m["skipped_rows"].(float64); !ok || v != 0 {
		t.Fatalf("JSON skipped_rows 应为 0，得 %v", m["skipped_rows"])
	}

	// 无卡死 → exit 0
	cleanDB := newAuditFixtureDB(t, false)
	code, out, errOut = runAudit(t, "stuck", "--db", cleanDB, "--json")
	if code != 0 {
		t.Fatalf("无卡死应 exit 0，得 %d（stderr=%q out=%q）", code, errOut, out)
	}
	var m0 map[string]any
	if err := json.Unmarshal([]byte(out), &m0); err != nil {
		t.Fatalf("无卡死 stdout 应为纯 JSON，解析失败: %v\n%s", err, out)
	}
	ss, ok := m0["stale_sessions"].([]any)
	if !ok || len(ss) != 0 {
		t.Fatalf("无卡死 stale_sessions 应为空数组，得 %v", m0["stale_sessions"])
	}

	// db 文件不存在 → exit 1（只读打开失败属运行错误）
	missing := filepath.Join(t.TempDir(), "nope.sqlite")
	code, _, _ = runAudit(t, "stuck", "--db", missing, "--json")
	if code != 1 {
		t.Fatalf("db 不存在应 exit 1，得 %d", code)
	}

	// 用法错 → exit 2
	for _, args := range [][]string{
		{},                           // 缺子命令
		{"nonsense"},                 // 未知子命令
		{"stuck", "--days", "0"},     // 非法阈值
		{"stuck", "extra"},           // 多余位置参数
		{"stuck", "--stale-h", "-1"}, // 负阈值
	} {
		code, _, _ = runAudit(t, args...)
		if code != 2 {
			t.Fatalf("用法错 %v 应 exit 2，得 %d", args, code)
		}
	}

	// help → exit 0
	if code, _, _ = runAudit(t, "help"); code != 0 {
		t.Fatalf("audit help 应 exit 0，得 %d", code)
	}
}
