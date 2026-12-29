package analyze

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// buildBulkFixture 建 DaySessionsBulk 对等测试 fixture（假库 t.TempDir）：
// 跨午夜哨兵会话（前一日同刻 attempt 1/2 并列 + 当日首行 1M 依赖哨兵 900K
// 才不判幻影）、当日/跨日工具错误（含 healed、取消类剔除、无 usage 行的
// 幽灵会话）、日内幻影行 + compact 豁免、多日窗口与空日、子代理与空目录。
func buildBulkFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表 %q: %v", q, err)
		}
	}
	exec(`CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT, query_source TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)

	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	type mu struct {
		id, rid, sid, model, turn, qs string
		attempt                       int64
		ts                            time.Time
		in, out, cr, cw, rn           int64
	}
	addMU := func(m mu) {
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message,query_source)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			m.id, m.rid, m.attempt, m.sid, m.model, m.ts.UnixMilli(), m.in, m.out,
			m.cr, m.cw, m.rn, m.turn, "completed", nil, nil, m.qs)
	}
	at := func(day, h, m int) time.Time {
		return time.Date(2026, 9, day, h, m, 0, 0, time.Local)
	}

	const (
		s1 = "sess_main_bulk_sentinel"
		s2 = "sess_main_bulk_err"
		s3 = "sess_main_bulk_phantom"
		s4 = "sess_subagent_agent_bulk"
		s5 = "sess_main_bulk_midnight"
		s6 = "sess_main_bulk_tie"
	)

	// S1 跨日哨兵：09-09 23:50 同刻两行（attempt 1=50K / attempt 2=900K），
	// 09-10 00:10 首行 1M —— 哨兵须取 attempt 2（900K）才使 1M 不判幻影；
	// 09-10 00:20 20K 为当日次邻。
	addMU(mu{id: "b1", rid: "req_b1", attempt: 1, sid: s1, model: "GLM-5.3", ts: at(9, 23, 50), in: 50000, out: 100, turn: "t_b1"})
	addMU(mu{id: "b2", rid: "req_b2", attempt: 2, sid: s1, model: "GLM-5.3", ts: at(9, 23, 50), in: 900000, out: 500, cr: 899000, cw: 1000, turn: "t_b2"})
	addMU(mu{id: "b3", rid: "req_b3", attempt: 1, sid: s1, model: "GLM-5.3", ts: at(10, 0, 10), in: 1000000, out: 500, cr: 999000, cw: 1000, turn: "t_b3"})
	addMU(mu{id: "b4", rid: "req_b4", attempt: 1, sid: s1, model: "GLM-5.3", ts: at(10, 0, 20), in: 20000, out: 200, cr: 8000, turn: "t_b4"})

	// S2 当日错误：09-10 一行 usage + 09-09/09-10 各一条错误（healed / 取消类）。
	addMU(mu{id: "e1", rid: "req_e1", attempt: 1, sid: s2, model: "GLM-5.3-Flash", ts: at(10, 10, 0), in: 30000, out: 300, cr: 10000, cw: 500, turn: "t_e1"})

	// S3 日内幻影：10K / 1M(幻影) / 20K / 1M(compact 豁免)。
	addMU(mu{id: "p1", rid: "req_p1", attempt: 1, sid: s3, model: "GLM-5.3", ts: at(10, 11, 0), in: 10000, out: 100, cr: 5000, turn: "t_p1"})
	addMU(mu{id: "p2", rid: "req_p2", attempt: 1, sid: s3, model: "GLM-5.3", ts: at(10, 11, 1), in: 1000000, out: 500, cr: 999000, turn: "t_p2"})
	addMU(mu{id: "p3", rid: "req_p3", attempt: 1, sid: s3, model: "GLM-5.3", ts: at(10, 11, 2), in: 20000, out: 200, cr: 8000, turn: "t_p3"})
	addMU(mu{id: "p4", rid: "req_p4", attempt: 1, sid: s3, model: "GLM-5.3", ts: at(10, 11, 3), in: 1000000, out: 500, cr: 999000, turn: "t_p4", qs: "compact"})

	// S4 子代理：09-12 单行（另一日；session.directory 为 NULL）。
	addMU(mu{id: "s4r", rid: "req_s4", attempt: 1, sid: s4, model: "GLM-5.3-Flash", ts: at(12, 9, 0), in: 5000, out: 50, turn: "t_s4"})

	// S5 午夜边界：23:59:59.999 归前一日且作次日哨兵；00:00:00.000 恰在
	// 本地日界归次日（哨兵严格 < dayStart）。
	addMU(mu{id: "mid0", rid: "req_mid0", attempt: 1, sid: s5, model: "GLM-5.3",
		ts: at(9, 23, 59).Add(999 * time.Millisecond), in: 900000, out: 500, cr: 899000, turn: "t_mid0"})
	addMU(mu{id: "mid1", rid: "req_mid1", attempt: 1, sid: s5, model: "GLM-5.3", ts: at(10, 0, 0), in: 1000000, out: 500, cr: 999000, turn: "t_mid1"})
	addMU(mu{id: "mid2", rid: "req_mid2", attempt: 1, sid: s5, model: "GLM-5.3", ts: at(10, 0, 5), in: 20000, out: 200, cr: 8000, turn: "t_mid2"})

	// S6 同 started_at 且同 attempt_index 不同 ID：哨兵取 (attempt,id) 尾
	// （z_b 900K），否则 09-10 首行 1M 会被误判幻影。
	addMU(mu{id: "z_a", rid: "req_za", attempt: 1, sid: s6, model: "GLM-5.3", ts: at(9, 23, 55), in: 50000, out: 100, turn: "t_za"})
	addMU(mu{id: "z_b", rid: "req_zb", attempt: 1, sid: s6, model: "GLM-5.3", ts: at(9, 23, 55), in: 900000, out: 500, cr: 899000, turn: "t_zb"})
	addMU(mu{id: "z_d1", rid: "req_zd1", attempt: 1, sid: s6, model: "GLM-5.3", ts: at(10, 0, 10), in: 1000000, out: 500, cr: 999000, turn: "t_zd1"})
	addMU(mu{id: "z_d2", rid: "req_zd2", attempt: 1, sid: s6, model: "GLM-5.3", ts: at(10, 0, 20), in: 20000, out: 200, cr: 8000, turn: "t_zd2"})

	addSess := func(id, title string, dir any) {
		must(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			id, title, "C:/w", dir, at(9, 8, 0).UnixMilli())
	}
	addSess(s1, "跨日哨兵会话", "F:/p/one")
	addSess(s2, "当日错误会话", "F:/p/two")
	addSess(s3, "幻影会话", "F:/p/three")
	addSess(s4, "子代理", nil)
	addSess(s5, "午夜边界会话", "F:/p/five")
	addSess(s6, "同刻同attempt取尾会话", "F:/p/six")

	// tool_usage 主源：tu1 归 09-09（无当日 usage 行 → 零请求错误会话）；
	// tu2 归 09-10 并配同工具 completed 行（覆盖 healed 查询路径；DaySession
	// 输出不含 Healed 字段，仅保证 healed 判定不影响分日计数）；tu3 取消类
	// 剔除；tu4 幽灵会话（session 表也无记录）仅错误。
	addErr := func(id, sid, call, tool string, ts time.Time, errType, msg any) {
		must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,
			status,started_at,exit_code,error_type,error_code,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, sid, "t_"+id, call, tool, "error", ts.UnixMilli(), 1, errType, nil, msg)
	}
	addErr("tu1", s2, "c1", "Edit", at(9, 15, 0), nil, "File has not been read yet. (F:/x.go)")
	addErr("tu2", s2, "c2", "Read", at(10, 10, 5), nil, `String to replace not found in file. String: "zzz"`)
	addErr("tu3", s2, "c3", "Bash", at(10, 10, 8), "tool_cancelled", "Bash was cancelled")
	addErr("tu4", "sess_ghost", "c4", "Write", at(10, 12, 0), nil, "File has been modified since read")
	must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,
		status,started_at,exit_code,error_type,error_code,error_message)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		"tu2c", s2, "t_tu2c", "c2b", "Read", "completed", at(10, 10, 7).UnixMilli(), 0, nil, nil, nil)
	return path
}

func sessionByID(t *testing.T, list []DaySession, sid string) DaySession {
	t.Helper()
	for _, s := range list {
		if s.SessionID == sid {
			return s
		}
	}
	t.Fatalf("会话 %s 未出现: %+v", sid, list)
	return DaySession{}
}

func anomalyCountOf(s DaySession, typ string) int {
	for _, a := range s.Anomalies {
		if a.Type == typ {
			return a.Count
		}
	}
	return 0
}

// TestDaySessionsBulkParity 锁定 DaySessionsBulk 与逐日 DaySessions 逐字段
// 等价（reflect.DeepEqual，含顺序/切片 Anomalies）：覆盖跨午夜哨兵（同刻
// attempt 并列取尾）、当日/跨日错误分桶（healed/取消剔除/零请求错误会话）、
// 日内幻影与 compact 豁免、多日乱序入参、空日、重复日期；另测空 dates 不
// 打开库与非法日期报错。
func TestDaySessionsBulkParity(t *testing.T) {
	dbPath := buildBulkFixture(t)
	dates := []string{"2026-09-12", "2026-09-09", "2026-09-11", "2026-09-10"}

	bulk, err := DaySessionsBulk(dbPath, dates)
	if err != nil {
		t.Fatalf("DaySessionsBulk: %v", err)
	}
	if len(bulk) != len(dates) {
		t.Fatalf("bulk 返回 %d 个日期，want %d", len(bulk), len(dates))
	}
	for _, date := range []string{"2026-09-09", "2026-09-10", "2026-09-11", "2026-09-12"} {
		want, err := DaySessions(dbPath, date)
		if err != nil {
			t.Fatalf("DaySessions(%s): %v", date, err)
		}
		got, ok := bulk[date]
		if !ok {
			t.Fatalf("bulk 缺日期 %s", date)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("date=%s bulk 与 DaySessions 不等\n got=%+v\nwant=%+v", date, got, want)
		}
	}

	// 正向控制：fixture 确实命中哨兵/幻影/错误分日语义（防对等退化为双空转）。
	day1, day2 := bulk["2026-09-09"], bulk["2026-09-10"]
	s1d2 := sessionByID(t, day2, "sess_main_bulk_sentinel")
	if s1d2.In != 1_020_000 || s1d2.Requests != 2 {
		t.Errorf("S1 09-10 应受哨兵保护（1M 非幻影）: In=%d Requests=%d", s1d2.In, s1d2.Requests)
	}
	s1d1 := sessionByID(t, day1, "sess_main_bulk_sentinel")
	if s1d1.In != 50_000 || s1d1.Requests != 2 {
		t.Errorf("S1 09-09 900K 无哨兵应判幻影: In=%d Requests=%d", s1d1.In, s1d1.Requests)
	}
	s3d2 := sessionByID(t, day2, "sess_main_bulk_phantom")
	if s3d2.In != 1_030_000 || s3d2.Requests != 4 {
		t.Errorf("S3 09-10 应剔 1M 幻影并留 compact 1M: In=%d Requests=%d", s3d2.In, s3d2.Requests)
	}
	s2d1 := sessionByID(t, day1, "sess_main_bulk_err")
	if s2d1.Requests != 0 || anomalyCountOf(s2d1, AnomalyToolErrors) != 1 {
		t.Errorf("S2 09-09 应零请求 + 1 错误: %+v", s2d1)
	}
	s2d2 := sessionByID(t, day2, "sess_main_bulk_err")
	if s2d2.Requests != 1 || anomalyCountOf(s2d2, AnomalyToolErrors) != 1 {
		t.Errorf("S2 09-10 应 1 请求 + 1 错误（取消类剔除/前日不串）: %+v", s2d2)
	}
	ghost := sessionByID(t, day2, "sess_ghost")
	if ghost.Requests != 0 || anomalyCountOf(ghost, AnomalyToolErrors) != 1 {
		t.Errorf("幽灵会话应零请求 + 1 错误: %+v", ghost)
	}
	if empty := bulk["2026-09-11"]; len(empty) != 0 || empty == nil {
		t.Errorf("空日应返回非 nil 空切片: %#v", empty)
	}
	s4 := sessionByID(t, bulk["2026-09-12"], "sess_subagent_agent_bulk")
	if s4.AgentKind != KindSubagent || s4.Directory != "" {
		t.Errorf("子代理会话元数据异常: %+v", s4)
	}
	midnight := time.Date(2026, 9, 10, 0, 0, 0, 0, time.Local).UnixMilli()
	s5d1 := sessionByID(t, day1, "sess_main_bulk_midnight")
	if s5d1.Requests != 1 || s5d1.In != 900_000 {
		t.Errorf("S5 09-09 应只含 23:59:59.999 行: In=%d Requests=%d", s5d1.In, s5d1.Requests)
	}
	s5d2 := sessionByID(t, day2, "sess_main_bulk_midnight")
	if s5d2.Requests != 2 || s5d2.In != 1_020_000 || s5d2.StartedAt != midnight {
		t.Errorf("S5 09-10 应含 00:00:00.000 边界行且哨兵取 23:59:59.999: In=%d Requests=%d StartedAt=%d want=%d",
			s5d2.In, s5d2.Requests, s5d2.StartedAt, midnight)
	}
	s6d1 := sessionByID(t, day1, "sess_main_bulk_tie")
	if s6d1.Requests != 2 || s6d1.In != 50_000 {
		t.Errorf("S6 09-09 900K 无哨兵应判幻影: In=%d Requests=%d", s6d1.In, s6d1.Requests)
	}
	s6d2 := sessionByID(t, day2, "sess_main_bulk_tie")
	if s6d2.Requests != 2 || s6d2.In != 1_020_000 {
		t.Errorf("S6 09-10 哨兵应取同刻同 attempt 的 ID 尾（900K）: In=%d Requests=%d", s6d2.In, s6d2.Requests)
	}

	// 重复日期只算一次。
	dup, err := DaySessionsBulk(dbPath, []string{"2026-09-10", "2026-09-10"})
	if err != nil {
		t.Fatalf("重复日期: %v", err)
	}
	if len(dup) != 1 || !reflect.DeepEqual(dup["2026-09-10"], bulk["2026-09-10"]) {
		t.Errorf("重复日期结果异常: len=%d", len(dup))
	}

	// 空 dates：返回空 map 且不打开库（dbPath 传空串仍成功）。
	for _, emptyDates := range [][]string{nil, {}} {
		empty, err := DaySessionsBulk("", emptyDates)
		if err != nil {
			t.Fatalf("空 dates 不应报错（不应打开库）: %v", err)
		}
		if empty == nil || len(empty) != 0 {
			t.Errorf("空 dates 应返回空 map: %#v", empty)
		}
	}

	// 非法日期：报错且含契约提示（校验先于打开库）。
	if _, err := DaySessionsBulk(dbPath, []string{"2026-09-10", "2026-9-1"}); err == nil ||
		!strings.Contains(err.Error(), "YYYY-MM-DD") {
		t.Errorf("非法日期应报 YYYY-MM-DD 错误: %v", err)
	}
	if _, err := DaySessionsBulk("", []string{"bad"}); err == nil {
		t.Error("非法日期应先行报错（不依赖 db 打开）")
	}

	// 缺失 DB 路径：错误传播（不静默返回空结果）。
	missing := filepath.Join(t.TempDir(), "missing.sqlite")
	if got, err := DaySessionsBulk(missing, []string{"2026-09-10"}); err == nil || got != nil {
		t.Errorf("缺失 DB 应报错传播: got=%v err=%v", got, err)
	}
}
