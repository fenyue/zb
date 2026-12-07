package httpapi

// statusbar_steerd_test.go：/api/statusbar/summary 插话相关字段的用例（2026-11-26
// 插话机制完善任务 1＋2；2026-12-07 增 steer_drain_at 与 7d 窗口）——
// steer_consumed（已被模型读到的插话清单）、steer_injected_at（注入时刻基线）、
// steer_drain_at（回合边界信号）与 off_peak_running（闲时运行态＋按 sid 缓存）。
//
// 测试零真实环境：ZCode db 与 tasks-index.sqlite 都在 t.TempDir() 现建（列名
// 与索引名照 2026-11-26 真库只读取证原样照抄——EXPLAIN QUERY PLAN 的结论只在
// 同一索引集上成立），home 经 WithHomeDir 注入假根；禁触碰真实 ~/.zcode 与
// 数据根。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// steerdZCodeSchema 照真库建 session_input 与 model_usage（真库列集的子集：
// 清单查询与 usageLive 过滤用到的列），索引名与列序原样照抄。
const steerdZCodeSchema = `CREATE TABLE session_input (
	id TEXT PRIMARY KEY NOT NULL,
	session_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	delivery TEXT NOT NULL,
	payload TEXT NOT NULL DEFAULT '',
	admitted_sequence INTEGER,
	promoted_sequence INTEGER,
	promoted_message_id TEXT,
	status TEXT NOT NULL,
	status_reason TEXT,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL
);
CREATE INDEX session_input_session_admitted_idx on session_input(session_id, admitted_sequence);
CREATE INDEX session_input_session_status_idx on session_input(session_id, status);
CREATE TABLE model_usage (
	id TEXT PRIMARY KEY NOT NULL,
	logical_request_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL,
	turn_id TEXT NOT NULL DEFAULT '',
	trace_id TEXT NOT NULL DEFAULT '',
	agent TEXT NOT NULL DEFAULT 'zcode-agent',
	query_source TEXT NOT NULL DEFAULT 'main_turn',
	provider_id TEXT NOT NULL DEFAULT '',
	model_id TEXT NOT NULL DEFAULT 'm',
	status TEXT NOT NULL DEFAULT 'completed',
	started_at INTEGER NOT NULL,
	first_token_at INTEGER,
	completed_at INTEGER,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_input_tokens INTEGER
);
CREATE INDEX model_usage_query_source_idx on model_usage(query_source);
CREATE INDEX model_usage_trace_idx on model_usage(trace_id);
CREATE INDEX model_usage_session_turn_idx on model_usage(session_id, turn_id);
CREATE INDEX model_usage_started_model_idx on model_usage(started_at, provider_id, model_id);
`

type steerdDB struct {
	tb   testing.TB
	path string
	db   *sql.DB
}

func steerdOpenDB(tb testing.TB, schema string) *steerdDB {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		tb.Fatalf("sql.Open: %v", err)
	}
	tb.Cleanup(func() { db.Close() })
	if _, err := db.Exec(schema); err != nil {
		tb.Fatalf("建表: %v", err)
	}
	return &steerdDB{tb: tb, path: path, db: db}
}

func (d *steerdDB) exec(query string, args ...any) {
	d.tb.Helper()
	if _, err := d.db.Exec(query, args...); err != nil {
		d.tb.Fatalf("exec %q: %v", query, err)
	}
}

// steer 插一行 session_input：带注入标记时 status='cancelled'（旧引擎形态；
// 2026-11-30 起 markInjected 保持 admitted——清单查询只看 status_reason 与
// time_updated，两种形态等价）；reason 空串＝promoted 队列行（回合边界信号）。
func (d *steerdDB) steer(id, sid, reason string, updatedMS int64) {
	status := "cancelled"
	if reason == "" {
		status = "promoted"
	}
	d.exec(`INSERT INTO session_input (id, session_id, kind, delivery, payload, status, status_reason, time_created, time_updated)
		VALUES (?, ?, 'sendText', 'queue', '', ?, ?, ?, ?)`,
		id, sid, status, sql.NullString{String: reason, Valid: reason != ""},
		updatedMS-3600_000, updatedMS)
}

// req 插一行 model_usage：请求结束时才落行（completed_at 非空），同真库形态。
func (d *steerdDB) req(id, sid, source, status string, startedMS int64) {
	d.exec(`INSERT INTO model_usage (id, session_id, turn_id, query_source, status, started_at, first_token_at, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, sid, "turn_"+id, source, status, startedMS, startedMS+100, startedMS+1000)
}

// steerdTasksIndex 在假 home 下建 tasks-index.sqlite（列照 stale 包查询所用），
// rows＝session_id→status。
func steerdTasksIndex(t *testing.T, home string, rows map[string]string) string {
	t.Helper()
	dir := filepath.Join(home, ".zcode", "v2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tasks-index.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE off_peak_tasks (session_id TEXT NOT NULL, status TEXT NOT NULL,
		started_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for sid, status := range rows {
		if _, err := db.Exec(`INSERT INTO off_peak_tasks VALUES (?, ?, ?, ?)`, sid, status, now, now); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func steerdServer(t *testing.T, opts ...Option) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), opts...).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// steerdSummary 取 summary 顶层键→原样 JSON 值：断言 [] 与 null 的区别必须
// 看字面量（Unmarshal 到 []string 时两者都是 nil）。
func steerdSummary(t *testing.T, ts *httptest.Server, query string) (int, map[string]json.RawMessage) {
	t.Helper()
	resp, err := http.Get(ts.URL + "/api/statusbar/summary" + query)
	if err != nil {
		t.Fatalf("GET summary%q: %v", query, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("summary%q 不是 JSON 对象: %v（%s）", query, err, raw)
	}
	return resp.StatusCode, m
}

func steerdList(t *testing.T, m map[string]json.RawMessage) []string {
	t.Helper()
	var out []string
	if err := json.Unmarshal(m["steer_consumed"], &out); err != nil {
		t.Fatalf("steer_consumed=%s: %v", m["steer_consumed"], err)
	}
	return out
}

// steerdPlan 取 EXPLAIN QUERY PLAN 各行 detail（只准备不执行）。
func steerdPlan(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestStatusbarSteerConsumedConditions 逐条件分辨：只有四条件齐（本会话∧已
// 注入标记∧7d 窗内∧其后确有主线完成请求）的 id 进清单；每个反例只差一个条件。
func TestStatusbarSteerConsumedConditions(t *testing.T) {
	d := steerdOpenDB(t, steerdZCodeSchema)
	now := time.Now()
	at := func(dur time.Duration) int64 { return now.Add(dur).UnixMilli() }
	const in = "zb-steer-injected"

	// 正例会话：四条件齐的四种形态全进清单，按注入时刻倒序（新在前）。
	const sid = "sess_A"
	d.steer("c_ok", sid, in, at(-time.Hour))
	d.req("r_ok", sid, "main_turn", "completed", at(-time.Hour)+106)
	d.steer("c_edge7d", sid, in, at(-statusbarSteerWindow+time.Minute)) // 贴 7d 下界之内
	d.req("r_edge7d", sid, "main_turn", "completed", at(-statusbarSteerWindow+time.Minute)+1)
	d.steer("c_same_ms", sid, in, at(-3*time.Hour))
	d.req("r_same_ms", sid, "main_turn", "completed", at(-3*time.Hour)) // 与注入同毫秒：>= 含等号
	d.steer("c_retry", sid, in, at(-2*time.Hour))
	d.req("r_retry_err", sid, "main_turn", "error", at(-2*time.Hour)+50)
	d.req("r_retry_ok", sid, "main_turn", "completed", at(-2*time.Hour)+2000) // 出错后重试成功
	// 别的会话四条件齐：只进它自己的清单。
	d.steer("o_other", "sess_B", in, at(-time.Hour))
	d.req("r_other", "sess_B", "main_turn", "completed", at(-time.Hour)+106)

	type reqSpec struct {
		source, status string
		afterMS        int64 // 相对注入时刻的偏移
	}
	// 反例各占一个会话（防同会话别处的完成请求把反例「顺带满足」）。
	negs := []struct {
		name, reason string
		updated      int64
		reqs         []reqSpec
	}{
		{"n_none", in, at(-20 * time.Minute), nil},                                                            // 注入后无任何请求（用户 Stop 等）
		{"n_before", in, at(-30 * time.Minute), []reqSpec{{"main_turn", "completed", -1}}},                    // 只有注入前的请求
		{"n_title", in, at(-19 * time.Minute), []reqSpec{{"session_title", "completed", 10}}},                 // 其后只有标题请求
		{"n_compact", in, at(-16 * time.Minute), []reqSpec{{"compact", "completed", 10}}},                     // 其后只有压缩请求
		{"n_subagent", in, at(-15 * time.Minute), []reqSpec{{"subagent", "completed", 10}}},                   // 其后只有子代理请求
		{"n_error", in, at(-14 * time.Minute), []reqSpec{{"main_turn", "error", 10}}},                         // 其后只有出错请求
		{"n_cancel", in, at(-13 * time.Minute), []reqSpec{{"main_turn", "cancelled", 10}}},                    // 其后只有被取消请求
		{"n_stale7d", in, at(-statusbarSteerWindow - time.Second), []reqSpec{{"main_turn", "completed", 10}}}, // 超 7d
		{"n_noinject", "", at(-5 * time.Minute), []reqSpec{{"main_turn", "completed", 10}}},                   // 无注入标记
	}
	for _, n := range negs {
		sidN := "sess_" + n.name
		d.steer("row_"+n.name, sidN, n.reason, n.updated)
		for i, r := range n.reqs {
			d.req(fmt.Sprintf("r_%s_%d", n.name, i), sidN, r.source, r.status, n.updated+r.afterMS)
		}
	}
	// id 含选择器敏感字符：四条件齐也不进清单（后端白名单与注入侧同值）。
	d.steer(`bad"]id`, "sess_badid", in, at(-6*time.Minute))
	d.req("r_badid", "sess_badid", "main_turn", "completed", at(-6*time.Minute)+10)

	ts := steerdServer(t, WithZCodeDB(d.path))
	_, m := steerdSummary(t, ts, "?sid="+sid)
	want := []string{"c_ok", "c_retry", "c_same_ms", "c_edge7d"}
	if got := steerdList(t, m); !reflect.DeepEqual(got, want) {
		t.Fatalf("sess_A 清单=%v, want %v", got, want)
	}
	_, m = steerdSummary(t, ts, "?sid=sess_B")
	if got := steerdList(t, m); !reflect.DeepEqual(got, []string{"o_other"}) {
		t.Fatalf("sess_B 清单=%v, want [o_other]（别的会话的行不得混入）", got)
	}
	for _, n := range negs {
		_, m = steerdSummary(t, ts, "?sid=sess_"+n.name)
		if got := steerdList(t, m); len(got) != 0 {
			t.Errorf("%s 应不进清单，got %v", n.name, got)
		}
	}
	_, m = steerdSummary(t, ts, "?sid=sess_badid")
	if got := steerdList(t, m); len(got) != 0 {
		t.Errorf("id 含选择器敏感字符应被白名单滤掉，got %q", got)
	}
}

// TestStatusbarSteerConsumedCap 上限 50＋按注入时刻倒序：乱序 id 插入证明排序
// 来自 ORDER BY 而非 rowid/字母序；未消费行混在其间不得占名额，且截断保住
// 最新的 50 条（7d 窗下 id 非时间序，按 id 截断会挤掉最新行）。
func TestStatusbarSteerConsumedCap(t *testing.T) {
	d := steerdOpenDB(t, steerdZCodeSchema)
	now := time.Now().UnixMilli()
	const sid = "sess_cap"
	var want []string
	for i := 66; i >= 1; i-- {
		id := fmt.Sprintf("m_%03d", i)
		if i%11 == 0 {
			// 11 的倍数＝未消费行：注入时刻放在本会话全部请求之后（同会话别处
			// 更晚的完成请求不得把它「顺带满足」），不进清单
			d.steer(id, sid, "zb-steer-injected", now-10_000)
			continue
		}
		d.steer(id, sid, "zb-steer-injected", now-int64(200-i)*1000)
		d.req("r_"+id, sid, "main_turn", "completed", now-int64(200-i)*1000+5)
	}
	// 注入时刻随 i 增大→最新在前：65,64,…（跳过 11 的倍数），取前 50。
	for i := 66; i >= 1 && len(want) < statusbarSteerConsumedMax; i-- {
		if i%11 != 0 {
			want = append(want, fmt.Sprintf("m_%03d", i))
		}
	}
	if len(want) != statusbarSteerConsumedMax || want[0] != "m_065" || want[len(want)-1] != "m_012" {
		t.Fatalf("期望集构造有误：n=%d first=%s last=%s", len(want), want[0], want[len(want)-1])
	}
	ts := steerdServer(t, WithZCodeDB(d.path))
	_, m := steerdSummary(t, ts, "?sid="+sid)
	got := steerdList(t, m)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("清单 n=%d first=%v last=%v, want n=%d 按注入时刻倒序前 50（last %s）",
			len(got), got[:1], got[len(got)-1:], len(want), want[len(want)-1])
	}
	// SQL 里的 LIMIT 与常量同源（防两处各写各的漂移）。
	if !strings.Contains(statusbarSteerConsumedSQL, fmt.Sprintf("LIMIT %d", statusbarSteerConsumedMax)) {
		t.Fatalf("SQL 的 LIMIT 与 statusbarSteerConsumedMax=%d 不一致", statusbarSteerConsumedMax)
	}
}

// TestStatusbarSteerConsumedFailOpen 任何失败都不得 500、不得 null：db 缺失/
// 缺表/坏文件/无 sid/非法 sid 一律空数组字面量 []，off_peak_running false。
func TestStatusbarSteerConsumedFailOpen(t *testing.T) {
	junk := filepath.Join(t.TempDir(), "junk.sqlite")
	if err := os.WriteFile(junk, []byte("this is not a sqlite database\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	onlyMU := steerdOpenDB(t, `CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT, started_at INTEGER, query_source TEXT, status TEXT)`)
	cases := []struct {
		name string
		opt  Option
	}{
		{"zcodeDB 未配置", WithZCodeDB("")},
		{"db 文件不存在", WithZCodeDB(filepath.Join(t.TempDir(), "nope", "db.sqlite"))},
		{"缺 session_input 表", WithZCodeDB(onlyMU.path)},
		{"文件不是 sqlite 库", WithZCodeDB(junk)},
	}
	for _, c := range cases {
		ts := steerdServer(t, c.opt)
		for _, q := range []string{"?sid=sess_x", ""} {
			code, m := steerdSummary(t, ts, q)
			if code != 200 || string(m["ok"]) != "true" {
				t.Errorf("%s summary%q: code=%d ok=%s", c.name, q, code, m["ok"])
			}
			if string(m["steer_consumed"]) != "[]" {
				t.Errorf("%s summary%q: steer_consumed=%s, want []", c.name, q, m["steer_consumed"])
			}
			if string(m["steer_drain_at"]) != "0" {
				t.Errorf("%s summary%q: steer_drain_at=%s, want 0", c.name, q, m["steer_drain_at"])
			}
			if string(m["off_peak_running"]) != "false" {
				t.Errorf("%s summary%q: off_peak_running=%s, want false", c.name, q, m["off_peak_running"])
			}
		}
	}

	// 有已消费行但请求没带合法 sid：回落三档照常 200，清单恒空（焦点会话可能
	// 是别的窗口的会话——宁缺勿错）。
	d := steerdOpenDB(t, steerdZCodeSchema)
	now := time.Now().UnixMilli()
	d.steer("c1", "sess_A", "zb-steer-injected", now-1000)
	d.req("r1", "sess_A", "main_turn", "completed", now-500)
	ts := steerdServer(t, WithZCodeDB(d.path))
	for _, q := range []string{"", "?sid=", "?sid=a/b", "?sid=" + strings.Repeat("a", 256), "?sid=sess_A%00"} {
		code, m := steerdSummary(t, ts, q)
		if code != 200 || string(m["steer_consumed"]) != "[]" {
			t.Errorf("summary%q: code=%d steer_consumed=%s, want 200 + []", q, code, m["steer_consumed"])
		}
		if string(m["steer_drain_at"]) != "0" {
			t.Errorf("summary%q: steer_drain_at=%s, want 0（无合法 sid 不得触发清理）", q, m["steer_drain_at"])
		}
	}
	// 对照：带合法 sid 即出数（证明上面为空是因为没 sid，不是查不出）。
	_, m := steerdSummary(t, ts, "?sid=sess_A")
	if got := steerdList(t, m); !reflect.DeepEqual(got, []string{"c1"}) {
		t.Fatalf("sess_A 清单=%v, want [c1]", got)
	}
}

// TestStatusbarSteerInjectedAt 注入时刻映射与清单一一对应（注入侧正文基线的
// 时间锚，见 steerBaseline）：键集合＝清单、值＝该行 time_updated（zb
// markInjected 写入的毫秒）；未消费/别的会话的行不得出现。查无与无 sid 恒为
// {} 字面量（绝不 null）。
func TestStatusbarSteerInjectedAt(t *testing.T) {
	d := steerdOpenDB(t, steerdZCodeSchema)
	now := time.Now().UnixMilli()
	const in = "zb-steer-injected"
	// sess_A：两条已消费（注入时刻不同）＋一条注入后无完成请求（未消费）。
	d.steer("a1", "sess_A", in, now-7_200_000)
	d.req("ra1", "sess_A", "main_turn", "completed", now-7_199_000)
	d.steer("a2", "sess_A", in, now-3_600_000)
	d.req("ra2", "sess_A", "main_turn", "completed", now-3_599_500)
	d.steer("a3_unread", "sess_A", in, now-60_000)
	// sess_B：一条已消费，不得混入 sess_A 的映射。
	d.steer("b1", "sess_B", in, now-1_800_000)
	d.req("rb1", "sess_B", "main_turn", "completed", now-1_799_000)

	ts := steerdServer(t, WithZCodeDB(d.path))
	_, m := steerdSummary(t, ts, "?sid=sess_A")
	want := map[string]int64{"a1": now - 7_200_000, "a2": now - 3_600_000}
	var got map[string]int64
	if err := json.Unmarshal(m["steer_injected_at"], &got); err != nil {
		t.Fatalf("steer_injected_at=%s: %v", m["steer_injected_at"], err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sess_A 注入时刻=%v, want %v", got, want)
	}
	ids := steerdList(t, m)
	if len(ids) != len(got) {
		t.Fatalf("清单 %v 与注入时刻映射 %v 不一一对应", ids, got)
	}
	for _, id := range ids {
		if _, ok := got[id]; !ok {
			t.Fatalf("清单 id %q 在注入时刻映射里缺失", id)
		}
	}
	_, m = steerdSummary(t, ts, "?sid=sess_B")
	if string(m["steer_injected_at"]) != fmt.Sprintf(`{"b1":%d}`, now-1_800_000) {
		t.Fatalf("sess_B 注入时刻=%s", m["steer_injected_at"])
	}
	// 查无（会话无行）与无/非法 sid：恒 {} 字面量。
	for _, q := range []string{"?sid=sess_none", "", "?sid=a/b"} {
		code, m := steerdSummary(t, ts, q)
		if code != 200 || string(m["steer_injected_at"]) != "{}" {
			t.Errorf("summary%q: code=%d steer_injected_at=%s, want 200 + {}", q, code, m["steer_injected_at"])
		}
	}
}

// TestStatusbarSteerDrainAt 回合边界信号＝本会话最近一条 promoted sendText 行
// 的 time_updated（ms）：delivery 不设限（真库 30 天 promoted sendText 里
// startNow 1168 条为主、queue 仅 28 条，两类同为用户消息进入正式投递）；
// 别的会话／非 promoted／kind 不符的行不得成为信号；无行/无合法 sid/坏库
// 恒 0（fail-open：注入侧据此不触发清理）。
func TestStatusbarSteerDrainAt(t *testing.T) {
	d := steerdOpenDB(t, steerdZCodeSchema)
	now := time.Now().UnixMilli()
	const sid = "sess_drain"
	// promoted sendText 行＝回合边界（steer() 的 reason 空串形态为 queue
	// delivery），取最新一条。
	d.steer("p_old", sid, "", now-120_000)
	d.steer("p_new", sid, "", now-30_000)
	// 已注入行（status 非 promoted）更新更晚：不得顶替 drain 信号。
	d.steer("inj_latest", sid, "zb-steer-injected", now-5_000)
	// 别的会话的 promoted 行（时间更新）：按会话隔离，不得混入。
	d.steer("p_other", "sess_other", "", now-1_000)
	// P0 修复：delivery=startNow（用户发新消息即 promote 的主流形态）必须算
	// 回合边界，且成为本会话最新信号。
	d.exec(`INSERT INTO session_input (id, session_id, kind, delivery, payload, status, status_reason, time_created, time_updated)
		VALUES (?, ?, ?, ?, '', 'promoted', NULL, ?, ?)`,
		"p_startnow", sid, "sendText", "startNow", now-12_000, now-12_000)
	// delivery=guide 同为用户消息投递形态：计入（不是最新）。
	d.exec(`INSERT INTO session_input (id, session_id, kind, delivery, payload, status, status_reason, time_created, time_updated)
		VALUES (?, ?, ?, ?, '', 'promoted', NULL, ?, ?)`,
		"p_guide", sid, "sendText", "guide", now-20_000, now-20_000)
	// kind 不是 sendText 的 promoted 行（更新更晚）：不算回合边界。
	d.exec(`INSERT INTO session_input (id, session_id, kind, delivery, payload, status, status_reason, time_created, time_updated)
		VALUES (?, ?, ?, ?, '', 'promoted', NULL, ?, ?)`,
		"p_kind", sid, "backgroundNotification", "queue", now-2_000, now-2_000)
	// 只有 guide 形态的会话：同样出数（delivery 不过滤）。
	d.exec(`INSERT INTO session_input (id, session_id, kind, delivery, payload, status, status_reason, time_created, time_updated)
		VALUES (?, ?, ?, ?, '', 'promoted', NULL, ?, ?)`,
		"g_only", "sess_guide", "sendText", "guide", now-8_000, now-8_000)

	ts := steerdServer(t, WithZCodeDB(d.path))
	_, m := steerdSummary(t, ts, "?sid="+sid)
	var got int64
	if err := json.Unmarshal(m["steer_drain_at"], &got); err != nil {
		t.Fatalf("steer_drain_at=%s: %v", m["steer_drain_at"], err)
	}
	if got != now-12_000 {
		t.Fatalf("steer_drain_at=%d, want %d（本会话最新 promoted sendText 行）", got, now-12_000)
	}
	_, m = steerdSummary(t, ts, "?sid=sess_guide")
	if string(m["steer_drain_at"]) != fmt.Sprintf("%d", now-8_000) {
		t.Fatalf("guide delivery 也应算回合边界：%s", m["steer_drain_at"])
	}
	_, m = steerdSummary(t, ts, "?sid=sess_other")
	if string(m["steer_drain_at"]) != fmt.Sprintf("%d", now-1_000) {
		t.Fatalf("别的会话应各算各的 drain：%s", m["steer_drain_at"])
	}
	// 查无会话／无 sid／非法 sid：恒 0 字面量（fail-open）。
	for _, q := range []string{"?sid=sess_none", "", "?sid=a/b"} {
		code, m := steerdSummary(t, ts, q)
		if code != 200 || string(m["steer_drain_at"]) != "0" {
			t.Errorf("summary%q: code=%d steer_drain_at=%s, want 200 + 0", q, code, m["steer_drain_at"])
		}
	}
	// SQL 红线：字面量不得进 SQL（全参数据绑定）；P0 修复后不得再按 delivery 过滤。
	for _, lit := range []string{"sendText", "promoted"} {
		if strings.Contains(statusbarSteerDrainSQL, "'"+lit+"'") {
			t.Fatalf("drain SQL 含字面量 %q（应走绑定参数）", lit)
		}
	}
	if strings.Contains(statusbarSteerDrainSQL, "delivery") {
		t.Fatalf("drain SQL 不得按 delivery 过滤（startNow 是主流形态，只认 kind+status）")
	}
}

// TestStatusbarSteerWindowSevenDays 锁窗口常量＝7d（2026-12-07 由 24h 放宽）：
// 6d23h 内的注入行进清单，超 7d 一行不进（两组只差窗口一个条件）。
func TestStatusbarSteerWindowSevenDays(t *testing.T) {
	if statusbarSteerWindow != 7*24*time.Hour {
		t.Fatalf("statusbarSteerWindow=%v, want 168h", statusbarSteerWindow)
	}
	d := steerdOpenDB(t, steerdZCodeSchema)
	now := time.Now()
	at := func(dur time.Duration) int64 { return now.Add(dur).UnixMilli() }
	const in = "zb-steer-injected"
	const sid = "sess_7d"
	d.steer("w_in", sid, in, at(-6*24*time.Hour-time.Hour))
	d.req("r_w_in", sid, "main_turn", "completed", at(-6*24*time.Hour-time.Hour)+10)
	d.steer("w_out", sid, in, at(-7*24*time.Hour-time.Second))
	d.req("r_w_out", sid, "main_turn", "completed", at(-7*24*time.Hour-time.Second)+10)
	ts := steerdServer(t, WithZCodeDB(d.path))
	_, m := steerdSummary(t, ts, "?sid="+sid)
	if got := steerdList(t, m); !reflect.DeepEqual(got, []string{"w_in"}) {
		t.Fatalf("清单=%v, want [w_in]（窗口 7d）", got)
	}
}

// TestStatusbarSteerConsumedQueryPlan 锁计划（领域致命项 5：summary 1 秒轮询）：
// 真库索引集下两表都必须走 session_id 索引定位，不得出现任何 SCAN。
func TestStatusbarSteerConsumedQueryPlan(t *testing.T) {
	d := steerdOpenDB(t, steerdZCodeSchema)
	plan := steerdPlan(t, d.db, statusbarSteerConsumedSQL,
		"sess_p", "zb-steer-injected", 0, "main_turn", "completed")
	var sawSI, sawMU bool
	for _, line := range plan {
		if strings.Contains(line, "SCAN") {
			t.Errorf("计划含全表/全索引扫描：%q（全计划 %q）", line, plan)
		}
		if strings.HasPrefix(line, "SEARCH si USING INDEX session_input_session_") &&
			strings.HasSuffix(line, "(session_id=?)") {
			sawSI = true
		}
		// EXISTS 探测在该版 SQLite 的计划文本里带 EXISTS 关键字（"SEARCH mu
		// EXISTS USING INDEX ..."），故按片段匹配而非整行相等。
		if strings.HasPrefix(line, "SEARCH mu ") &&
			strings.Contains(line, "USING INDEX model_usage_session_turn_idx (session_id=?)") {
			sawMU = true
		}
	}
	if !sawSI || !sawMU {
		t.Fatalf("两表应各按 session_id 索引定位（got si=%v mu=%v）：%q", sawSI, sawMU, plan)
	}
	t.Logf("计划：%q", plan)
	// 对照（只记录不断言）：去掉一元 + 后规划器改选 query_source 索引——
	// 真库实测单次 249~287ms，即 SQL 注记里那个坑。
	control := strings.ReplaceAll(strings.ReplaceAll(statusbarSteerConsumedSQL,
		"+mu.query_source", "mu.query_source"), "+mu.status", "mu.status")
	t.Logf("无 + 提示的对照计划：%q", steerdPlan(t, d.db, control,
		"sess_p", "zb-steer-injected", 0, "main_turn", "completed"))
}

// TestStatusbarSteerDrainQueryPlan 锁 drain 聚合查询计划（同样 1 秒轮询）：
// 必须走 session_input 的会话索引定位，不得出现任何 SCAN。
func TestStatusbarSteerDrainQueryPlan(t *testing.T) {
	d := steerdOpenDB(t, steerdZCodeSchema)
	plan := steerdPlan(t, d.db, statusbarSteerDrainSQL, "sess_p", "sendText", "promoted")
	saw := false
	for _, line := range plan {
		if strings.Contains(line, "SCAN") {
			t.Errorf("计划含全表/全索引扫描：%q（全计划 %q）", line, plan)
		}
		if strings.Contains(line, "USING INDEX session_input_session_") &&
			strings.Contains(line, "session_id=?") {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("drain 查询应走 session_input 会话索引：%q", plan)
	}
	t.Logf("计划：%q", plan)
}

// TestStatusbarOffPeakRunning 假 tasks-index：仅本会话最新一行票 status=
// 'running' 为 true；其余状态/无行/缺库/无合法 sid 一律 false。
func TestStatusbarOffPeakRunning(t *testing.T) {
	home := t.TempDir()
	steerdTasksIndex(t, home, map[string]string{
		"s_run": "running", "s_done": "completed", "s_fail": "failed",
	})
	ts := steerdServer(t, WithZCodeDB(""), WithHomeDir(home))
	want := map[string]string{
		"?sid=s_run": "true", "?sid=s_done": "false", "?sid=s_fail": "false",
		"?sid=s_norow": "false", "?sid=": "false", "?sid=a/b": "false",
	}
	for q, w := range want {
		code, m := steerdSummary(t, ts, q)
		if code != 200 || string(m["off_peak_running"]) != w {
			t.Errorf("summary%q: code=%d off_peak_running=%s, want %s", q, code, m["off_peak_running"], w)
		}
	}
	// 缺库（从没跑过闲时任务的机器＝常态）→false 且 200。
	ts2 := steerdServer(t, WithZCodeDB(""), WithHomeDir(t.TempDir()))
	code, m := steerdSummary(t, ts2, "?sid=s_run")
	if code != 200 || string(m["off_peak_running"]) != "false" {
		t.Fatalf("缺 tasks-index: code=%d off_peak_running=%s, want 200 + false", code, m["off_peak_running"])
	}
}

// TestStatusbarOffPeakCacheTTL 缓存 TTL 与「10 秒内第二次不再开库」的计数断言
// （受控时钟＋计数 lookup，直接测缓存类型，不动包级单例）。
func TestStatusbarOffPeakCacheTTL(t *testing.T) {
	calls := 0
	c := &sbBoolCache{m: map[string]sbBoolEntry{}, lookup: func(_, sid string) (bool, error) {
		calls++
		return sid == "yes", nil
	}}
	t0 := time.Unix(1700000000, 0)
	if !c.get("h", "yes", t0) || calls != 1 {
		t.Fatalf("首次应查库得 true：calls=%d", calls)
	}
	for _, d := range []time.Duration{0, time.Second, statusbarOffPeakTTL - time.Millisecond} {
		if !c.get("h", "yes", t0.Add(d)) || calls != 1 {
			t.Fatalf("TTL 内（+%v）应命中缓存且不再开库：calls=%d", d, calls)
		}
	}
	if !c.get("h", "yes", t0.Add(statusbarOffPeakTTL)) || calls != 2 {
		t.Fatalf("满 TTL 应过期重查：calls=%d", calls)
	}
	if c.get("h", "no", t0) || calls != 3 {
		t.Fatalf("别的 sid 应各查一次且按各自票面得 false：calls=%d", calls)
	}
	c.get("h2", "yes", t0)
	if calls != 4 {
		t.Fatalf("键须含 home（同 sid 换 home 不得串）：calls=%d", calls)
	}

	errCalls := 0
	ce := &sbBoolCache{m: map[string]sbBoolEntry{}, lookup: func(_, _ string) (bool, error) {
		errCalls++
		return false, errors.New("database is locked")
	}}
	if ce.get("h", "s", t0) || errCalls != 1 {
		t.Fatalf("查询出错应 false：errCalls=%d", errCalls)
	}
	if ce.get("h", "s", t0.Add(statusbarOffPeakTTL-time.Millisecond)) || errCalls != 1 {
		t.Fatalf("出错结论同样缓存一个 TTL（否则过期前每秒重试慢查询）：errCalls=%d", errCalls)
	}
	ce.get("h", "s", t0.Add(statusbarOffPeakTTL))
	if errCalls != 2 {
		t.Fatalf("出错结论满 TTL 应重查：errCalls=%d", errCalls)
	}
}

// TestStatusbarOffPeakCacheBound 条目有界：sid 来自客户端查询参数，到顶先清
// 过期项、仍满则整体重置。
func TestStatusbarOffPeakCacheBound(t *testing.T) {
	c := &sbBoolCache{m: map[string]sbBoolEntry{}, lookup: func(_, _ string) (bool, error) { return false, nil }}
	t0 := time.Unix(1700000000, 0)
	for i := 0; i < statusbarOffPeakCacheMax+20; i++ {
		c.get("h", fmt.Sprintf("s%d", i), t0)
	}
	c.mu.Lock()
	n := len(c.m)
	c.mu.Unlock()
	if n > statusbarOffPeakCacheMax {
		t.Fatalf("缓存条目 %d 超上限 %d", n, statusbarOffPeakCacheMax)
	}
	c = &sbBoolCache{m: map[string]sbBoolEntry{}, lookup: func(_, _ string) (bool, error) { return false, nil }}
	for i := 0; i < statusbarOffPeakCacheMax; i++ {
		c.get("h", fmt.Sprintf("s%d", i), t0)
	}
	c.get("h", "fresh", t0.Add(statusbarOffPeakTTL+time.Second))
	c.mu.Lock()
	n = len(c.m)
	c.mu.Unlock()
	if n != 1 {
		t.Fatalf("到顶时应清掉已过期项后只剩新条目，got %d", n)
	}
}

// TestStatusbarOffPeakRunningCache 端到端验缓存：TTL 内把库里的票改成已结束，
// 再请求仍是 true＝这次没有查库（查了必得 false）；未缓存的 sid 现查照常。
func TestStatusbarOffPeakRunningCache(t *testing.T) {
	home := t.TempDir()
	dbPath := steerdTasksIndex(t, home, map[string]string{"s_run": "running"})
	ts := steerdServer(t, WithZCodeDB(""), WithHomeDir(home))
	_, m := steerdSummary(t, ts, "?sid=s_run")
	if string(m["off_peak_running"]) != "true" {
		t.Fatalf("首次应为 true，got %s", m["off_peak_running"])
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for sid, status := range map[string]string{"s_run": "completed", "s_new": "running"} {
		if _, err := db.Exec(`INSERT INTO off_peak_tasks VALUES (?, ?, 1, 2)`, sid, status); err != nil {
			t.Fatal(err)
		}
	}
	_, m = steerdSummary(t, ts, "?sid=s_run")
	if string(m["off_peak_running"]) != "true" {
		t.Fatalf("TTL 内应沿用缓存的 true（库里已改 completed，再查必得 false），got %s", m["off_peak_running"])
	}
	_, m = steerdSummary(t, ts, "?sid=s_new")
	if string(m["off_peak_running"]) != "true" {
		t.Fatalf("未缓存的 sid 应现查库，got %s", m["off_peak_running"])
	}
	_, m = steerdSummary(t, ts, "?sid=s_absent")
	if string(m["off_peak_running"]) != "false" {
		t.Fatalf("无票会话应为 false，got %s", m["off_peak_running"])
	}
}

// BenchmarkSteerConsumed 量 summary 每次多出的开销（自开自关一次 ro 连接＋清单
// 查询）：本会话 2000 条主线完成请求，20 条已消费＋20 条未消费（未消费行每条
// 都要把本会话 model_usage 索引项扫完＝最坏形态）。
func BenchmarkSteerConsumed(b *testing.B) {
	d := steerdOpenDB(b, steerdZCodeSchema)
	now := time.Now().UnixMilli()
	const sid = "sess_bench"
	for i := 0; i < 2000; i++ {
		d.req(fmt.Sprintf("r%04d", i), sid, "main_turn", "completed", now-int64(3000-i)*1000)
	}
	for i := 0; i < 20; i++ {
		d.steer(fmt.Sprintf("c%02d", i), sid, "zb-steer-injected", now-int64(2000-i)*1000)
		d.steer(fmt.Sprintf("u%02d", i), sid, "zb-steer-injected", now-int64(100-i)*1000)
	}
	a := &API{zcodeDB: d.path}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if n := len(a.steerConsumed(sid)); n != 20 {
			b.Fatalf("清单长度=%d, want 20", n)
		}
	}
}
