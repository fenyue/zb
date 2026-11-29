package analyze

// trend_test.go 覆盖 /api/errors/trend 数据源 ErrorsTrend：跨日本地归属、
// 300s 自愈窗口三边界（同刻/恰 +300000/+300001）、零活动日全 0、days=7
// 截取、days=0 全部模式、requests 口径与 DaySessions 一致（含重试行与
// 非 completed 行）。时间全部相对"今天"构造（本地时区，与 dateOf 同源）。

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// createTrendTables 建满足 verifySchema 五表探测的 mini schema（DDL 口径
// 同 buildFixture；趋势测试需要相对今天的时间，不复用固定历史 fixture）。
func createTrendTables(t *testing.T, db *sql.DB) {
	t.Helper()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表 %q: %v", q, err)
		}
	}
	exec(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
}

func TestErrorsTrend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	createTrendTables(t, db)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	addMU := func(id, sid string, ts time.Time, attempt int64, status string) {
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,model_id,
			started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, attempt, sid, fxModel, ts.UnixMilli(), 100, 10, 0, 0, 0, "t_"+id, status, nil, nil)
	}
	addTU := func(id, sid, tool, status string, ts time.Time) {
		must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,status,
			started_at,exit_code,error_type,error_code,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, sid, "tu_"+id, "call_"+id, tool, status, ts.UnixMilli(), nil, nil, nil, nil)
	}
	addCancelTU := func(id, sid, tool, errType string, ts time.Time) {
		must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,status,
			started_at,exit_code,error_type,error_code,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, sid, "tu_"+id, "call_"+id, tool, "error", ts.UnixMilli(), nil, errType, nil,
			"cancelled fixture row")
	}

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	day := func(n int) time.Time { return today.AddDate(0, 0, n) } // n 天前本地零点
	at := func(base time.Time, h, m, s int) time.Time {
		return base.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}

	// 10 天前：验证 days=7 截取与 days=0 含最早数据日。
	addMU("m_old", "s_old", at(day(-10), 10, 0, 0), 0, "completed")
	addTU("e_old", "s_old", "Edit", "error", at(day(-10), 10, 1, 0))

	d1 := day(-1) // 昨天
	// requests 口径锚点：attempt_index=2 重试行与 rate_limited 非 completed
	// 行都必须计数（与 DaySessions loadUsageIn 无过滤的行集一致）。
	addMU("m_a", "s1", at(d1, 8, 0, 0), 0, "completed")
	addMU("m_b", "s1", at(d1, 9, 0, 0), 2, "completed")
	addMU("m_c", "s1", at(d1, 9, 30, 0), 0, "rate_limited")
	addTU("e1", "s1", "Edit", "error", at(d1, 0, 1, 0))                                               // 昨日首刻边界
	addTU("c1", "s1", "Edit", "completed", at(d1, 0, 1, 0))                                           // 同刻：左开区间 → 不算 healed
	addTU("e2", "s2", "Edit", "error", at(d1, 12, 0, 0))                                              //
	addTU("c2", "s2", "Edit", "completed", at(d1, 12, 0, 0).Add(healedWindowMs*time.Millisecond))     // 恰 +300000 → healed
	addTU("e3", "s3", "Read", "error", at(d1, 18, 0, 0))                                              //
	addTU("c3", "s3", "Read", "completed", at(d1, 18, 0, 0).Add((healedWindowMs+1)*time.Millisecond)) // +300001 → 不算
	addTU("e5", "s5", "Write", "error", at(d1, 23, 59, 50))                                           // 昨日末刻边界
	addTU("c5", "s5", "Write", "completed", at(today, 0, 2, 0))                                       // 跨日 +130s：healed 归错误所在日

	addTU("e6", "s6", "Bash", "error", at(today, 0, 1, 0)) // 今日首刻边界：归属今日
	addMU("m_t", "s6", at(today, 0, 0, 30), 0, "completed")
	// 跨日上界放宽锚点：今日末刻错误 + 明日（winEnd 之后、+300s 窗口内）
	// completed——若 trendCompletedBy 误删 winEnd+healedWindowMs 上界放宽，
	// 该 completed 行拉不进集合，healed 即漏判（此断言随之失败）。
	addTU("e7", "s7", "Edit", "error", at(today, 23, 59, 55))
	addTU("c7", "s7", "Edit", "completed", at(today, 23, 59, 55).Add(2*time.Minute))
	// T2 取消类剔除：两类取消行各一条（昨日/今日），errors/healed 计数
	// 断言（昨日 4/2、今日 2/1）不变即剔除生效的对照证明。
	addCancelTU("xc1", "s1", "Bash", "tool_cancelled", at(d1, 10, 0, 0))
	addCancelTU("xc2", "s6", "TaskOutput", "stream_recovery_interrupted_tool", at(today, 1, 0, 0))
	db.Close() // 写完即关：查询侧 retryZCode 以只读 DSN 重开

	d1s, d0s := d1.Format("2006-01-02"), today.Format("2006-01-02")

	got, err := ErrorsTrend(path, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("days=7 应 7 行, got %d", len(got))
	}
	if want := day(-6).Format("2006-01-02"); got[0].Date != want {
		t.Fatalf("days=7 首日应 %s, got %s", want, got[0].Date)
	}
	if got[6].Date != d0s {
		t.Fatalf("days=7 末日应今天 %s, got %s", d0s, got[6].Date)
	}
	byDate := map[string]ErrorTrendDay{}
	for _, d := range got {
		byDate[d.Date] = d
	}
	// 昨日：errors=4（e1/e2/e3/e5）、healed=2（e2 恰 300s、e5 跨日）、
	// requests=3（含重试行与 rate_limited 行）。
	d1g := byDate[d1s]
	if d1g.Errors != 4 || d1g.Healed != 2 || d1g.Requests != 3 {
		t.Fatalf("昨日 errors/healed/requests = %d/%d/%d, want 4/2/3", d1g.Errors, d1g.Healed, d1g.Requests)
	}
	if d1g.ErrorRate != float64(4)/float64(3) {
		t.Fatalf("昨日 error_rate = %v, want 4/3", d1g.ErrorRate)
	}
	if d1g.HealRate != 0.5 {
		t.Fatalf("昨日 heal_rate = %v, want 0.5", d1g.HealRate)
	}
	// 今日：e6/e7 归今日，e7 由明日 completed 自愈；c5/c7 是 tool_usage
	// 行不进 requests。
	d0g := byDate[d0s]
	if d0g.Errors != 2 || d0g.Healed != 1 || d0g.Requests != 1 || d0g.ErrorRate != 2 {
		t.Fatalf("今日 = %+v, want errors=2/healed=1/requests=1/rate=2", d0g)
	}
	if d0g.HealRate != 0.5 {
		t.Fatalf("今日 heal_rate = %v, want 0.5", d0g.HealRate)
	}
	// 零活动日（前天）：全 0、两率 0。
	d2g := byDate[day(-2).Format("2006-01-02")]
	if d2g != (ErrorTrendDay{Date: d2g.Date}) {
		t.Fatalf("零活动日应全 0, got %+v", d2g)
	}
	// 10 天前被 days=7 截取。
	if _, ok := byDate[day(-10).Format("2006-01-02")]; ok {
		t.Fatal("days=7 不应包含 10 天前")
	}

	// days=0 全部模式：从最早数据日（10 天前）全日历填充到今天。
	got0, err := ErrorsTrend(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got0) != 11 {
		t.Fatalf("days=0 应 11 行（10 天前..今天）, got %d", len(got0))
	}
	if got0[0].Date != day(-10).Format("2006-01-02") || got0[0].Requests != 1 || got0[0].Errors != 1 {
		t.Fatalf("days=0 首日应 10 天前且 1 错误 1 请求, got %+v", got0[0])
	}

	// 口径一致性：同 db 同窗，trend 各日 requests 总和 == DaySessions 总和。
	trendTotal, sessTotal := 0, 0
	for _, d := range got0 {
		trendTotal += d.Requests
		ss, err := DaySessions(path, d.Date)
		if err != nil {
			t.Fatalf("DaySessions(%s): %v", d.Date, err)
		}
		for _, s := range ss {
			sessTotal += s.Requests
		}
	}
	if trendTotal != sessTotal {
		t.Fatalf("requests 口径不一致: trend=%d sessions=%d", trendTotal, sessTotal)
	}
	if trendTotal != 5 { // 10 天前 1 + 昨日 3 + 今日 1
		t.Fatalf("requests 总和 = %d, want 5", trendTotal)
	}
}

func TestErrorsTrendEmptyDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	createTrendTables(t, db)
	db.Close()

	got, err := ErrorsTrend(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("空库 days=0 应空日历, got %d 行", len(got))
	}
	got, err = ErrorsTrend(path, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("空库 days=7 应 7 行全 0, got %d 行", len(got))
	}
	for _, d := range got {
		if d.Errors != 0 || d.Healed != 0 || d.Requests != 0 || d.ErrorRate != 0 || d.HealRate != 0 {
			t.Fatalf("空库行应全 0, got %+v", d)
		}
	}
}
