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

// faildOpenDB 在 steerd 夹具基线上补失败相关列与 session 表：真库列集子集，
// 索引名原样照抄（EXPLAIN 结论只在同一索引集上成立）。
func faildOpenDB(t *testing.T) *steerdDB {
	t.Helper()
	d := steerdOpenDB(t, steerdZCodeSchema)
	d.exec(`ALTER TABLE model_usage ADD COLUMN error_type TEXT`)
	d.exec(`ALTER TABLE model_usage ADD COLUMN error_message TEXT`)
	d.exec(`ALTER TABLE model_usage ADD COLUMN cancelled_by_user INTEGER NOT NULL DEFAULT 0`)
	d.exec(`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT)`)
	d.exec(`CREATE INDEX session_parent_idx ON session(parent_id)`)
	return d
}

// failReq 插一行失败请求（agent 区分主/子代理；msg 按第三方不可信文本样本）。
func (d *steerdDB) failReq(id, sid, source, agent, errType, msg string, startedMS int64) {
	d.exec(`INSERT INTO model_usage (id, session_id, turn_id, agent, query_source, status,
		started_at, completed_at, error_type, error_message)
		VALUES (?, ?, ?, ?, ?, 'error', ?, ?, ?, ?)`,
		id, sid, "turn_"+id, agent, source, startedMS, startedMS+1000, errType, msg)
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
// 条件）：正例=本会话主/子代理行＋直接子会话行，按 started_at 倒序。
func TestStatusbarFailuresScope(t *testing.T) {
	d := faildOpenDB(t)
	now := time.Now().UnixMilli()
	const sid = "sess_f"
	// 正例：本会话 main_turn/subagent＋直接子会话（parent_id=sid）。
	d.failReq("f_main", sid, "main_turn", "zcode-agent", "network_error", "boom", now-5000)
	d.failReq("f_sub", sid, "subagent", "zcode-scout", "rate_limited", "429 too many", now-3000)
	d.exec(`INSERT INTO session (id, parent_id) VALUES ('sess_f_sub', 'sess_f')`)
	d.failReq("f_child", "sess_f_sub", "main_turn", "zcode-agent", "auth_failed",
		`<img src=x onerror=alert(1)>`, now-1000) // 第三方文本原样往返（前端 textContent 渲染）
	// 反例：孙会话（会话树一层口径不覆盖）／别的会话／内部来源／闲时哨兵／
	// 取消与完成行。
	d.exec(`INSERT INTO session (id, parent_id) VALUES ('sess_f_grand', 'sess_f_sub')`)
	d.failReq("f_grand", "sess_f_grand", "main_turn", "zcode-agent", "server_error", "grand", now-900)
	d.failReq("f_other", "sess_other", "main_turn", "zcode-agent", "server_error", "other", now-800)
	d.failReq("f_title", sid, "session_title", "zcode-agent", "network_error", "title", now-700)
	d.failReq("f_compact", sid, "compact", "zcode-agent", "network_error", "compact", now-600)
	d.failReq("f_off1", sid, "main_turn", "zcode-agent", "server_error", "off_peak_round_completed", now-500)
	d.failReq("f_off2", sid, "subagent", "zcode-scout", "server_error", "off_peak_cancelled", now-400)
	// 口径锁（2026-12-08 双评审）：status='error' ∧ cancelled_by_user=1 的
	// 合成形态也不进徽标（真库现状 error 行恒 cancelled_by_user=0；锁死防
	// 引擎未来把用户取消记成 error 漂移）。
	d.failReq("f_err_cancel", sid, "main_turn", "zcode-agent", "network_error", "cancelled-err", now-450)
	d.exec(`UPDATE model_usage SET cancelled_by_user = 1 WHERE id = 'f_err_cancel'`)
	d.req("f_cancel", sid, "main_turn", "cancelled", now-300)
	d.req("f_ok", sid, "main_turn", "completed", now-200)

	ts := steerdServer(t, WithZCodeDB(d.path))
	code, cors, body := faildGet(t, ts, "?sid="+sid)
	if code != http.StatusOK || cors != "*" {
		t.Fatalf("code=%d cors=%q, want 200 + *", code, cors)
	}
	var list []statusbarFailure
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("响应不是 JSON 数组: %v（%s）", err, body)
	}
	if len(list) != 3 {
		t.Fatalf("列表=%d 行, want 3（%s）", len(list), body)
	}
	if list[0].StartedAt != now-1000 || list[1].StartedAt != now-3000 || list[2].StartedAt != now-5000 {
		t.Fatalf("应按 started_at 倒序：%+v", list)
	}
	if list[0].ErrorMessage != `<img src=x onerror=alert(1)>` {
		t.Fatalf("第三方文本应原样往返（前端 textContent 渲染），got %q", list[0].ErrorMessage)
	}
	if list[0].Agent != "zcode-agent" || list[0].ErrorType != "auth_failed" || list[0].Model == "" {
		t.Fatalf("行字段缺失：%+v", list[0])
	}
	// summary 标量同源：count 含子孙？不——只含本会话＋直接子会话的 3 行。
	code, m := steerdSummary(t, ts, "?sid="+sid)
	if code != http.StatusOK {
		t.Fatalf("summary code=%d", code)
	}
	if string(m["fail_count"]) != "3" {
		t.Fatalf("fail_count=%s, want 3", m["fail_count"])
	}
	if string(m["fail_last_at"]) != fmt.Sprintf("%d", now-1000) {
		t.Fatalf("fail_last_at=%s, want %d", m["fail_last_at"], now-1000)
	}
	// 别的会话各算各的：sess_other 只有它自己的 1 行（按字段而非 id 断言——
	// 响应不下发行 id，按 id 匹配恒假的断言无意义）。
	_, _, bodyOther := faildGet(t, ts, "?sid=sess_other")
	var other []statusbarFailure
	if err := json.Unmarshal([]byte(bodyOther), &other); err != nil {
		t.Fatalf("sess_other 响应不是 JSON 数组: %v（%s）", err, bodyOther)
	}
	if len(other) != 1 || other[0].ErrorMessage != "other" || other[0].ErrorType != "server_error" {
		t.Fatalf("别的会话列表不对（应只有它自己的 other/server_error）：%s", bodyOther)
	}
	code, m = steerdSummary(t, ts, "?sid=sess_other")
	if code != 200 || string(m["fail_count"]) != "1" {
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
	// 缺列老 schema（无 error_type/error_message）：查询报错 → 200+[]。
	old := steerdOpenDB(t, steerdZCodeSchema)
	tsOld := steerdServer(t, WithZCodeDB(old.path))
	if code, _, body := faildGet(t, tsOld, "?sid=sess_x"); code != 200 || body != "[]" {
		t.Fatalf("老 schema: code=%d body=%q, want 200 + []", code, body)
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
// 同一谓词常量（禁两处手抄漂移）、一元 + 索引提示在位、LIMIT 走常量。
func TestStatusbarFailuresSQLShape(t *testing.T) {
	for _, lit := range []string{"error", "main_turn", "subagent",
		"off_peak_round_completed", "off_peak_cancelled"} {
		for name, q := range map[string]string{"list": statusbarFailureListSQL, "stat": statusbarFailStatSQL} {
			if strings.Contains(q, "'"+lit+"'") {
				t.Fatalf("%s SQL 含字面量 %q（应走绑定参数）", name, lit)
			}
		}
	}
	for name, q := range map[string]string{"list": statusbarFailureListSQL, "stat": statusbarFailStatSQL} {
		if !strings.Contains(q, statusbarFailWhere) {
			t.Fatalf("%s SQL 未复用 statusbarFailWhere（口径会漂移）", name)
		}
	}
	for _, mark := range []string{"+mu.status", "+mu.cancelled_by_user = 0", "+mu.query_source",
		"session_id = ?1", "parent_id = ?1"} {
		if !strings.Contains(statusbarFailWhere, mark) {
			t.Fatalf("谓词缺 %q（索引提示/取消口径/范围口径）", mark)
		}
	}
	if !strings.Contains(statusbarFailureListSQL, fmt.Sprintf("LIMIT %d", statusbarFailuresMax)) {
		t.Fatalf("列表 LIMIT 应走 statusbarFailuresMax 常量")
	}
	if !strings.Contains(statusbarFailureListSQL, "ORDER BY mu.started_at DESC") {
		t.Fatalf("列表应按 started_at 倒序")
	}
	args := statusbarFailArgs("s")
	if len(args) != 6 || args[0] != "s" || args[1] != "error" ||
		args[4] != "off_peak_round_completed" || args[5] != "off_peak_cancelled" {
		t.Fatalf("绑定参数顺序不对：%v", args)
	}
	if strings.Count(statusbarFailWhere, "?") != 7 {
		t.Fatalf("谓词应有 7 处占位符（?1 出现两次＋?2..?6），got %d", strings.Count(statusbarFailWhere, "?"))
	}
}

// TestStatusbarFailuresQueryPlan 锁计划（领域致命项 1：summary 1 秒轮询）：
// 列表与统计两条 SQL 都必须走 model_usage_session_turn_idx(session_id=?) 与
// session_parent_idx(parent_id=?)，不得出现任何 SCAN。
func TestStatusbarFailuresQueryPlan(t *testing.T) {
	d := faildOpenDB(t)
	for name, q := range map[string]string{"list": statusbarFailureListSQL, "stat": statusbarFailStatSQL} {
		plan := steerdPlan(t, d.db, q, statusbarFailArgs("sess_p")...)
		var sawIdx, sawParent int
		for _, line := range plan {
			if strings.Contains(line, "SCAN") {
				t.Errorf("%s 计划含全表/全索引扫描：%q（全计划 %q）", name, line, plan)
			}
			if strings.Contains(line, "USING INDEX model_usage_session_turn_idx") &&
				strings.Contains(line, "(session_id=?)") {
				sawIdx++
			}
			if strings.Contains(line, "USING INDEX session_parent_idx") &&
				strings.Contains(line, "(parent_id=?)") {
				sawParent++
			}
		}
		// OR 两分支各一条 SEARCH（MULTI-INDEX OR）；子查询一条 session 索引定位。
		if sawIdx < 2 || sawParent != 1 {
			t.Fatalf("%s 计划未按会话索引定位（model_usage=%d session_parent=%d）：%q",
				name, sawIdx, sawParent, plan)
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
