package httpapi

// statusbar_faild_test.go：状态条「⚠ N」失败徽标与失败列表端点（2026-12-08）——
// summary 新增标量 fail_count/fail_last_at、GET /api/statusbar/failures?sid= 列表。
//
// 锁定四件事（领域致命项）：
//  1. 失败口径：status='error' ∧ query_source IN ('main_turn','subagent') ∧
//     error_message 非闲时哨兵；cancelled/完成行、session_title/compact 内部
//     请求、别的会话（含孙会话）一律不进；范围=当前 sid＋直接子会话一层。
//  2. 1 秒轮询索引红线：EXPLAIN 锁计划无全表/全索引 SCAN，两分支都走
//     model_usage_session_turn_idx(session_id=?) 与 session_parent_idx(parent_id=?)。
//  3. SQL 红线：口径字面量全参数化、两条 SQL 共用同一谓词常量、LIMIT 走常量。
//  4. fail-open：无 sid/非法 sid/缺库/缺表/缺列一律 200＋`[]`（绝不 null）与
//     summary 0/0，绝不 500。
//
// 零真实环境：db 在 t.TempDir() 现建（列名/索引名照 2026-12-08 真库只读取样）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// faildOpenDB 在 steerd 夹具基线上补失败相关列、session 与 tool_usage 表：
// 真库列集子集，索引名原样照抄（EXPLAIN 结论只在同一索引集上成立）。
func faildOpenDB(t *testing.T) *steerdDB {
	t.Helper()
	d := steerdOpenDB(t, steerdZCodeSchema)
	d.exec(`ALTER TABLE model_usage ADD COLUMN error_type TEXT`)
	d.exec(`ALTER TABLE model_usage ADD COLUMN error_message TEXT`)
	d.exec(`ALTER TABLE model_usage ADD COLUMN cancelled_by_user INTEGER NOT NULL DEFAULT 0`)
	d.exec(`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT)`)
	d.exec(`CREATE INDEX session_parent_idx ON session(parent_id)`)
	d.exec(`CREATE TABLE tool_usage (
		id TEXT PRIMARY KEY NOT NULL,
		session_id TEXT NOT NULL,
		turn_id TEXT NOT NULL DEFAULT '',
		tool_call_id TEXT NOT NULL,
		tool_name TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'completed',
		cancelled_by_user INTEGER NOT NULL DEFAULT 0,
		error_type TEXT,
		error_message TEXT,
		started_at INTEGER NOT NULL
	)`)
	d.exec(`CREATE UNIQUE INDEX tool_usage_session_tool_call_idx ON tool_usage(session_id, tool_call_id)`)
	d.exec(`CREATE INDEX tool_usage_session_turn_idx ON tool_usage(session_id, turn_id)`)
	return d
}

// failReq 插一行失败请求（agent 区分主/子代理；msg 按第三方不可信文本样本）。
func (d *steerdDB) failReq(id, sid, source, agent, errType, msg string, startedMS int64) {
	d.failReqStatus(id, sid, source, agent, "error", errType, msg, startedMS)
}

// failReqStatus 插一行指定状态的 model_usage（completed 带 error_message 的
// 重试前失败尝试用它；cancelled/completed 无错行同理）。
func (d *steerdDB) failReqStatus(id, sid, source, agent, status, errType, msg string, startedMS int64) {
	d.exec(`INSERT INTO model_usage (id, session_id, turn_id, agent, query_source, status,
		started_at, completed_at, error_type, error_message)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, sid, "turn_"+id, agent, source, status, startedMS, startedMS+1000, errType, msg)
}

// toolRow 插一行 tool_usage（status/cancelled_by_user 可指定；error_type/
// error_message 可为 NULL，用 sql.NullString 传入）。
func (d *steerdDB) toolRow(call, sid, toolName, status string, cancelByUser int,
	errType, msg sql.NullString, startedMS int64) {
	d.exec(`INSERT INTO tool_usage (id, session_id, turn_id, tool_call_id, tool_name,
		status, cancelled_by_user, error_type, error_message, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		call, sid, "turn_"+sid, call, toolName, status, cancelByUser, errType, msg, startedMS)
}

// toolFail 插一行工具调用失败（status='error' ∧ cancelled_by_user=0）。
func (d *steerdDB) toolFail(call, sid, toolName, errType, msg string, startedMS int64) {
	d.toolRow(call, sid, toolName, "error", 0,
		sql.NullString{String: errType, Valid: true},
		sql.NullString{String: msg, Valid: true}, startedMS)
}

// faildGet 取 failures 端点：返回状态码、CORS 头与响应原文（断言 [] 与 null
// 的区别必须看字面量）。
func faildGet(t *testing.T, ts *httptest.Server, query string) (int, string, string) {
	t.Helper()
	resp, err := http.Get(ts.URL + "/api/statusbar/failures" + query)
	if err != nil {
		t.Fatalf("GET failures%q: %v", query, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"), strings.TrimSpace(string(raw))
}

// TestStatusbarFailuresScope 逐条件分辨失败口径与查询范围（每个反例只差一个
// 条件）：正例=本会话主/子代理模型行＋直接子会话行＋completed 带 error_message
// 的重试前失败尝试＋本会话/直接子会话的工具调用失败，按 started_at 倒序。
func TestStatusbarFailuresScope(t *testing.T) {
	d := faildOpenDB(t)
	now := time.Now().UnixMilli()
	const sid = "sess_f"
	d.exec(`INSERT INTO session (id, parent_id) VALUES ('sess_f_sub', 'sess_f')`)
	d.exec(`INSERT INTO session (id, parent_id) VALUES ('sess_f_grand', 'sess_f_sub')`)
	// 正例·模型：本会话 main_turn/subagent＋直接子会话（parent_id=sid）＋
	// status='completed' 但 error_message 非空（重试成功前的失败尝试）。
	d.failReq("f_main", sid, "main_turn", "zcode-agent", "network_error", "boom", now-9000)
	d.failReq("f_sub", sid, "subagent", "zcode-scout", "rate_limited", "429 too many", now-7000)
	d.failReq("f_child", "sess_f_sub", "main_turn", "zcode-agent", "auth_failed",
		`<img src=x onerror=alert(1)>`, now-5000) // 第三方文本原样往返（前端 textContent 渲染）
	d.failReqStatus("f_retry", sid, "main_turn", "zcode-agent", "completed",
		"rate_limited", "boom-retry", now-3000)
	// 正例·工具：本会话与直接子会话的 status='error' ∧ cancelled_by_user=0。
	d.toolFail("t_main", sid, "Bash", "tool_execution_failed", "tool boom", now-2000)
	d.toolFail("t_child", "sess_f_sub", "Edit", "permission_denied", "denied", now-1000)
	// 正例·工具（边界）：error_type/error_message 均为 NULL 的合法工具失败行
	// 仍进列表，字段 COALESCE 成空串（它使本用例期望行数从 6 变 7，排序插在
	// now-1500 处）。
	d.toolRow("t_null", sid, "Grep", "error", 0,
		sql.NullString{Valid: false}, sql.NullString{Valid: false}, now-1500)
	// 反例·模型：孙会话（会话树一层口径不覆盖）／别的会话／内部来源／闲时哨兵／
	// 取消与完成行／completed 带哨兵或空错误串／completed 但用户取消。
	d.failReq("f_grand", "sess_f_grand", "main_turn", "zcode-agent", "server_error", "grand", now-900)
	d.failReq("f_other", "sess_other", "main_turn", "zcode-agent", "server_error", "other", now-800)
	d.failReq("f_title", sid, "session_title", "zcode-agent", "network_error", "title", now-700)
	d.failReq("f_compact", sid, "compact", "zcode-agent", "network_error", "compact", now-600)
	d.failReq("f_off1", sid, "main_turn", "zcode-agent", "server_error", "off_peak_round_completed", now-500)
	d.failReq("f_off2", sid, "subagent", "zcode-scout", "server_error", "off_peak_cancelled", now-400)
	// completed ∧ error_message 非空但来源是内部请求（session_title/compact）：
	// query_source 口径锁排除（只差来源一个条件）。
	d.failReqStatus("f_retry_title", sid, "session_title", "zcode-agent", "completed",
		"rate_limited", "title-retry", now-580)
	d.failReqStatus("f_retry_compact", sid, "compact", "zcode-agent", "completed",
		"rate_limited", "compact-retry", now-570)
	// 口径锁（2026-12-08 双评审）：status='error' ∧ cancelled_by_user=1 的
	// 合成形态也不进徽标（真库现状 error 行恒 cancelled_by_user=0；锁死防
	// 引擎未来把用户取消记成 error 漂移）。
	d.failReq("f_err_cancel", sid, "main_turn", "zcode-agent", "network_error", "cancelled-err", now-450)
	d.exec(`UPDATE model_usage SET cancelled_by_user = 1 WHERE id = 'f_err_cancel'`)
	d.failReqStatus("f_cancel", sid, "main_turn", "zcode-agent", "cancelled", "cancelled", "by user", now-300)
	d.failReqStatus("f_ok", sid, "main_turn", "zcode-agent", "completed", "", "", now-200)
	// completed 但 error_message 为 NULL/空串：不是失败尝试，不进。
	d.failReqStatus("f_comp_null", sid, "main_turn", "zcode-agent", "completed",
		"network_error", "", now-950)
	d.exec(`UPDATE model_usage SET error_message = NULL WHERE id = 'f_comp_null'`)
	d.failReqStatus("f_comp_empty", sid, "main_turn", "zcode-agent", "completed",
		"network_error", "", now-940)
	// completed ∧ error_message=闲时哨兵：NOT IN 排除（含 completed 形态）。
	d.failReqStatus("f_comp_off", sid, "main_turn", "zcode-agent", "completed",
		"server_error", "off_peak_cancelled", now-930)
	d.failReqStatus("f_comp_off_round", sid, "main_turn", "zcode-agent", "completed",
		"server_error", "off_peak_round_completed", now-925)
	// completed ∧ cancelled_by_user=1 ∧ error_message 非空：取消口径锁仍排除。
	d.failReqStatus("f_comp_cancel", sid, "main_turn", "zcode-agent", "completed",
		"rate_limited", "cancelled-retry", now-920)
	d.exec(`UPDATE model_usage SET cancelled_by_user = 1 WHERE id = 'f_comp_cancel'`)
	// 反例·工具：用户取消（tool_cancelled / cancelled_by_user=1）、status='running'、
	// status='cancelled'、孙会话、别的会话。
	d.toolRow("t_cancel", sid, "Bash", "error", 1,
		sql.NullString{String: "tool_cancelled", Valid: true},
		sql.NullString{String: "by user", Valid: true}, now-850)
	d.toolRow("t_run", sid, "Bash", "running", 0,
		sql.NullString{String: "timeout", Valid: true},
		sql.NullString{String: "still running", Valid: true}, now-840)
	d.toolRow("t_cancel_status", sid, "Bash", "cancelled", 0,
		sql.NullString{String: "tool_cancelled", Valid: true},
		sql.NullString{String: "cancelled status", Valid: true}, now-810)
	// 反例·工具：status='completed' 且带 error_message（工具侧只认 status='error'，
	// 没有「重试成功前失败」口径）→ 不进。
	d.toolRow("t_completed_err", sid, "Bash", "completed", 0,
		sql.NullString{String: "tool_execution_failed", Valid: true},
		sql.NullString{String: "completed but err", Valid: true}, now-805)
	d.toolFail("t_grand", "sess_f_grand", "Bash", "tool_execution_failed", "grand tool", now-830)
	d.toolFail("t_other", "sess_other", "Bash", "tool_execution_failed", "other tool", now-820)

	ts := steerdServer(t, WithZCodeDB(d.path))
	code, cors, body := faildGet(t, ts, "?sid="+sid)
	if code != http.StatusOK || cors != "*" {
		t.Fatalf("code=%d cors=%q, want 200 + *", code, cors)
	}
	var list []statusbarFailure
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("响应不是 JSON 数组: %v（%s）", err, body)
	}
	if len(list) != 7 {
		t.Fatalf("列表=%d 行, want 7（%s）", len(list), body)
	}
	wantTS := []int64{now - 1000, now - 1500, now - 2000, now - 3000, now - 5000, now - 7000, now - 9000}
	for i, want := range wantTS {
		if list[i].StartedAt != want {
			t.Fatalf("应按 started_at 倒序：第 %d 行=%d want %d（%+v）", i, list[i].StartedAt, want, list)
		}
	}
	// 工具行：kind="tool"，Agent 为工具名，model_id 空串。
	if list[0].Kind != "tool" || list[0].Agent != "Edit" || list[0].ErrorType != "permission_denied" ||
		list[0].ErrorMessage != "denied" || list[0].Model != "" {
		t.Fatalf("子会话工具行字段不对：%+v", list[0])
	}
	// error_type/error_message 为 NULL 的合法工具失败行：仍进列表，COALESCE 空串。
	if list[1].Kind != "tool" || list[1].Agent != "Grep" || list[1].ErrorType != "" ||
		list[1].ErrorMessage != "" || list[1].Model != "" {
		t.Fatalf("NULL 错误列工具行字段不对（应 kind=tool 且两类错误字段为空串）：%+v", list[1])
	}
	if list[2].Kind != "tool" || list[2].Agent != "Bash" || list[2].ErrorType != "tool_execution_failed" ||
		list[2].ErrorMessage != "tool boom" {
		t.Fatalf("本会话工具行字段不对：%+v", list[2])
	}
	// completed 带 error_message 的模型行。
	if list[3].Kind != "model" || list[3].Agent != "zcode-agent" ||
		list[3].ErrorMessage != "boom-retry" || list[3].ErrorType != "rate_limited" || list[3].Model == "" {
		t.Fatalf("重试前失败行字段不对：%+v", list[3])
	}
	if list[4].Kind != "model" || list[4].ErrorMessage != `<img src=x onerror=alert(1)>` {
		t.Fatalf("第三方文本应原样往返（前端 textContent 渲染），got %+v", list[4])
	}
	if list[4].Agent != "zcode-agent" || list[4].ErrorType != "auth_failed" || list[4].Model == "" {
		t.Fatalf("行字段缺失：%+v", list[4])
	}
	if list[5].Kind != "model" || list[5].Agent != "zcode-scout" {
		t.Fatalf("subagent 行字段不对：%+v", list[5])
	}
	if list[6].Kind != "model" || list[6].Agent != "zcode-agent" || list[6].ErrorMessage != "boom" {
		t.Fatalf("main_turn 行字段不对：%+v", list[6])
	}
	if !strings.Contains(body, `"kind":"tool"`) || !strings.Contains(body, `"kind":"model"`) {
		t.Fatalf("JSON 行应带 kind 字段：%s", body)
	}
	// summary 标量同源：count 含本会话＋直接子会话的 7 行（孙会话/取消/哨兵/
	// 内部请求/运行中工具/completed 工具行/空错误串 completed 都不进）。
	code, m := steerdSummary(t, ts, "?sid="+sid)
	if code != http.StatusOK {
		t.Fatalf("summary code=%d", code)
	}
	if string(m["fail_count"]) != "7" {
		t.Fatalf("fail_count=%s, want 7", m["fail_count"])
	}
	if string(m["fail_last_at"]) != fmt.Sprintf("%d", now-1000) {
		t.Fatalf("fail_last_at=%s, want %d", m["fail_last_at"], now-1000)
	}
	// 别的会话各算各的：sess_other 只有它自己的 2 行（模型 other＋工具 other
	// tool；sess_f 的失败不串进来）。
	_, _, bodyOther := faildGet(t, ts, "?sid=sess_other")
	var other []statusbarFailure
	if err := json.Unmarshal([]byte(bodyOther), &other); err != nil {
		t.Fatalf("sess_other 响应不是 JSON 数组: %v（%s）", err, bodyOther)
	}
	if len(other) != 2 ||
		other[0].ErrorMessage != "other" || other[0].ErrorType != "server_error" || other[0].Kind != "model" ||
		other[1].ErrorMessage != "other tool" || other[1].Agent != "Bash" || other[1].Kind != "tool" {
		t.Fatalf("别的会话列表不对（应只有它自己的 other/other tool）：%s", bodyOther)
	}
	code, m = steerdSummary(t, ts, "?sid=sess_other")
	if code != 200 || string(m["fail_count"]) != "2" {
		t.Fatalf("sess_other summary: code=%d fail_count=%s", code, m["fail_count"])
	}
	code, m = steerdSummary(t, ts, "?sid=sess_none")
	if code != 200 || string(m["fail_count"]) != "0" || string(m["fail_last_at"]) != "0" {
		t.Fatalf("无失败会话应 0/0：code=%d count=%s last=%s", code, m["fail_count"], m["fail_last_at"])
	}
	t.Logf("failures: %s", body)
}

// TestStatusbarFailuresCapCountVsList 上限语义：列表 LIMIT 50（保住最新 50
// 条），徽标 fail_count 是全量 COUNT(*)，两者不打架。
func TestStatusbarFailuresCapCountVsList(t *testing.T) {
	d := faildOpenDB(t)
	now := time.Now().UnixMilli()
	const sid = "sess_cap"
	for i := 0; i < 55; i++ {
		d.failReq(fmt.Sprintf("c_%02d", i), sid, "main_turn", "zcode-agent", "server_error",
			fmt.Sprintf("err-%02d", i), now-int64(i)*1000) // i=0 最新
	}
	ts := steerdServer(t, WithZCodeDB(d.path))
	_, _, body := faildGet(t, ts, "?sid="+sid)
	var list []statusbarFailure
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != statusbarFailuresMax {
		t.Fatalf("列表=%d, want %d", len(list), statusbarFailuresMax)
	}
	if list[0].StartedAt != now || list[len(list)-1].StartedAt != now-int64(statusbarFailuresMax-1)*1000 {
		t.Fatalf("截断应保住最新 50 条：首=%d 末=%d", list[0].StartedAt, list[len(list)-1].StartedAt)
	}
	_, m := steerdSummary(t, ts, "?sid="+sid)
	if string(m["fail_count"]) != "55" {
		t.Fatalf("fail_count=%s, want 55（全量 COUNT，不受列表截断）", m["fail_count"])
	}
	if string(m["fail_last_at"]) != fmt.Sprintf("%d", now) {
		t.Fatalf("fail_last_at=%s, want %d", m["fail_last_at"], now)
	}
}

// TestStatusbarFailuresFailOpen 失败一律 200＋`[]`/0：无 sid、非法 sid、空库
// 路径、缺表库、缺列老 schema 都不 500、都不回落全局。
func TestStatusbarFailuresFailOpen(t *testing.T) {
	zdb := faildOpenDB(t)
	ts := steerdServer(t, WithZCodeDB(zdb.path))
	for _, q := range []string{"", "?sid=", "?sid=a/b", "?sid=a%20b", "?sid=" + strings.Repeat("x", 300)} {
		code, _, body := faildGet(t, ts, q)
		if code != http.StatusOK || body != "[]" {
			t.Errorf("failures%q: code=%d body=%q, want 200 + []", q, code, body)
		}
		c, m := steerdSummary(t, ts, q)
		if c != http.StatusOK || string(m["fail_count"]) != "0" || string(m["fail_last_at"]) != "0" {
			t.Errorf("summary%q: code=%d fail_count=%s fail_last_at=%s, want 200 + 0/0",
				q, c, m["fail_count"], m["fail_last_at"])
		}
	}
	// 缺表/乱路径：查询失败 → 200+[]（fail-open）。
	for _, path := range []string{
		filepath.Join(t.TempDir(), "missing.sqlite"),
		filepath.Join(t.TempDir(), "empty.sqlite"),
	} {
		tsX := steerdServer(t, WithZCodeDB(path))
		if code, _, body := faildGet(t, tsX, "?sid=sess_x"); code != 200 || body != "[]" {
			t.Errorf("坏库 %s: code=%d body=%q, want 200 + []", path, code, body)
		}
	}
	// 缺列老 schema（无 error_type/error_message/tool_usage）：查询报错 → 200+[]/0/0。
	old := steerdOpenDB(t, steerdZCodeSchema)
	tsOld := steerdServer(t, WithZCodeDB(old.path))
	if code, _, body := faildGet(t, tsOld, "?sid=sess_x"); code != 200 || body != "[]" {
		t.Fatalf("老 schema: code=%d body=%q, want 200 + []", code, body)
	}
	if c, m := steerdSummary(t, tsOld, "?sid=sess_x"); c != 200 ||
		string(m["fail_count"]) != "0" || string(m["fail_last_at"]) != "0" {
		t.Fatalf("老 schema summary: code=%d count=%s last=%s, want 200 + 0/0",
			c, m["fail_count"], m["fail_last_at"])
	}
	// 有模型新列但缺 tool_usage 表：union 任一分支报错整条查询报错 → 200+[]/0/0。
	noTool := faildOpenDB(t)
	noTool.exec(`DROP TABLE tool_usage`)
	tsNoTool := steerdServer(t, WithZCodeDB(noTool.path))
	if code, _, body := faildGet(t, tsNoTool, "?sid=sess_x"); code != 200 || body != "[]" {
		t.Fatalf("缺 tool_usage: code=%d body=%q, want 200 + []", code, body)
	}
	if c, m := steerdSummary(t, tsNoTool, "?sid=sess_x"); c != 200 ||
		string(m["fail_count"]) != "0" || string(m["fail_last_at"]) != "0" {
		t.Fatalf("缺 tool_usage summary: code=%d count=%s last=%s, want 200 + 0/0",
			c, m["fail_count"], m["fail_last_at"])
	}
	// zcodeDB 未配置：恒 []/0。
	tsNo := steerdServer(t, WithZCodeDB(""))
	if code, _, body := faildGet(t, tsNo, "?sid=sess_x"); code != 200 || body != "[]" {
		t.Fatalf("zcodeDB 空: code=%d body=%q, want 200 + []", code, body)
	}
	code, m := steerdSummary(t, tsNo, "?sid=sess_x")
	if code != 200 || string(m["fail_count"]) != "0" {
		t.Fatalf("zcodeDB 空 summary: code=%d count=%s", code, m["fail_count"])
	}
}

// TestStatusbarFailuresSQLShape SQL 红线：口径字面量全参数化、两条 SQL 共用
// 同一对谓词常量（model/tool 各单点，禁两处手抄漂移）、一元 + 索引提示在位、
// LIMIT 走常量、参数 8 个按 ?1..?8 顺序。
func TestStatusbarFailuresSQLShape(t *testing.T) {
	for _, lit := range []string{"error", "main_turn", "subagent",
		"off_peak_round_completed", "off_peak_cancelled", "completed"} {
		for name, q := range map[string]string{"list": statusbarFailureListSQL, "stat": statusbarFailStatSQL} {
			if strings.Contains(q, "'"+lit+"'") {
				t.Fatalf("%s SQL 含字面量 %q（应走绑定参数）", name, lit)
			}
		}
	}
	for name, q := range map[string]string{"list": statusbarFailureListSQL, "stat": statusbarFailStatSQL} {
		if !strings.Contains(q, statusbarFailWhere) {
			t.Fatalf("%s SQL 未复用 statusbarFailWhere（模型口径会漂移）", name)
		}
		if !strings.Contains(q, statusbarFailToolWhere) {
			t.Fatalf("%s SQL 未复用 statusbarFailToolWhere（工具口径会漂移）", name)
		}
	}
	for _, mark := range []string{"+mu.status", "+mu.cancelled_by_user = 0", "+mu.query_source",
		"session_id = ?1", "parent_id = ?1", "mu.error_message IS NOT NULL",
		"mu.error_message != ''", "?7"} {
		if !strings.Contains(statusbarFailWhere, mark) {
			t.Fatalf("模型谓词缺 %q（索引提示/取消口径/范围口径/重试口径）", mark)
		}
	}
	for _, mark := range []string{"+tu.status", "+tu.cancelled_by_user", "session_id = ?1",
		"parent_id = ?1", "?8"} {
		if !strings.Contains(statusbarFailToolWhere, mark) {
			t.Fatalf("工具谓词缺 %q（索引提示/取消口径/范围口径）", mark)
		}
	}
	if !strings.Contains(statusbarFailureListSQL, fmt.Sprintf("LIMIT %d", statusbarFailuresMax)) {
		t.Fatalf("列表 LIMIT 应走 statusbarFailuresMax 常量")
	}
	if !strings.Contains(statusbarFailureListSQL, "ORDER BY started_at DESC") {
		t.Fatalf("列表应按 started_at 倒序")
	}
	if !strings.Contains(statusbarFailureListSQL, "UNION ALL") ||
		!strings.Contains(statusbarFailStatSQL, "UNION ALL") {
		t.Fatalf("列表与统计都应是 model/tool 两源 UNION ALL")
	}
	args := statusbarFailArgs("s")
	if len(args) != 8 || args[0] != "s" || args[1] != "error" ||
		args[2] != "main_turn" || args[3] != "subagent" ||
		args[4] != "off_peak_round_completed" || args[5] != "off_peak_cancelled" ||
		args[6] != "completed" || args[7] != 0 {
		t.Fatalf("绑定参数顺序不对（want 8 个：sid,error,main_turn,subagent,两哨兵,completed,0）：%v", args)
	}
	// 模型谓词：?1 出现两次（本会话＋子查询）＋?2..?7 各一次＝8 处；
	// 工具谓词：?1 两次＋?2＋?8＝4 处。
	if n := strings.Count(statusbarFailWhere, "?"); n != 8 {
		t.Fatalf("模型谓词应有 8 处占位符（?1 两次＋?2..?7），got %d", n)
	}
	if n := strings.Count(statusbarFailToolWhere, "?"); n != 4 {
		t.Fatalf("工具谓词应有 4 处占位符（?1 两次＋?2＋?8），got %d", n)
	}
}

// TestStatusbarFailuresQueryPlan 锁计划（领域致命项 1：summary 1 秒轮询）：
// 列表与统计两条 SQL 的 model 分支都必须走 model_usage_session_turn_idx
// (session_id=?)，tool 分支走 tool_usage_session_turn_idx(session_id=?)，子
// 查询走 session_parent_idx(parent_id=?)，不得出现任何表/索引 SCAN（统计 SQL
// 对自身 UNION 结果的 `SCAN (subquery-N)` 是聚合子查询的物化结果扫描，不是表
// 扫描，单独放行）。
func TestStatusbarFailuresQueryPlan(t *testing.T) {
	d := faildOpenDB(t)
	for name, q := range map[string]string{"list": statusbarFailureListSQL, "stat": statusbarFailStatSQL} {
		plan := steerdPlan(t, d.db, q, statusbarFailArgs("sess_p")...)
		var sawModel, sawTool, sawParent int
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN") &&
				(name == "list" || !strings.HasPrefix(line, "SCAN (subquery-")) {
				t.Errorf("%s 计划含全表/全索引扫描：%q（全计划 %q）", name, line, plan)
			}
			if strings.Contains(line, "USING INDEX model_usage_session_turn_idx") &&
				strings.Contains(line, "(session_id=?)") {
				sawModel++
			}
			if strings.Contains(line, "USING INDEX tool_usage_session_turn_idx") &&
				strings.Contains(line, "(session_id=?)") {
				sawTool++
			}
			if strings.Contains(line, "USING INDEX session_parent_idx") &&
				strings.Contains(line, "(parent_id=?)") {
				sawParent++
			}
		}
		// 模型与工具两分支各两条按 session_id 的 SEARCH（本会话直查＋子查询内
		// 直接子会话分支）；两个子查询各一条 session_parent_idx(parent_id=?)。
		if sawModel < 2 || sawTool < 2 || sawParent < 2 {
			t.Fatalf("%s 计划未按会话索引定位（model_usage=%d tool_usage=%d session_parent=%d）：%q",
				name, sawModel, sawTool, sawParent, plan)
		}
		t.Logf("%s 计划：%q", name, plan)
	}
}

// TestStatusbarSummaryFailFieldsJSON summary 新字段的 JSON 契约：恒存在且为
// 数字（fail_count 次数/fail_last_at ms），无 sid 亦为 0（fail-open）。
func TestStatusbarSummaryFailFieldsJSON(t *testing.T) {
	d := faildOpenDB(t)
	now := time.Now().UnixMilli()
	d.failReq("j1", "sess_j", "main_turn", "zcode-agent", "network_error", "x", now-10)
	ts := steerdServer(t, WithZCodeDB(d.path))
	for _, q := range []string{"?sid=sess_j", "", "?sid=nope"} {
		code, m := steerdSummary(t, ts, q)
		if code != http.StatusOK {
			t.Fatalf("summary%q code=%d", q, code)
		}
		for _, key := range []string{"fail_count", "fail_last_at"} {
			raw, ok := m[key]
			if !ok || len(raw) == 0 {
				t.Fatalf("summary%q 缺键 %s（原始 %v）", q, key, m)
			}
			var n int64
			if err := json.Unmarshal(raw, &n); err != nil {
				t.Fatalf("summary%q %s 不是数字：%s", q, key, raw)
			}
		}
	}
}
