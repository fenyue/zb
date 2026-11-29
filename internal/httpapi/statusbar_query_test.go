package httpapi

// statusbar_query_test.go：状态条按会话查询的 rowid-IN 改写对拍（C3，
// 2026-11-26）。
//
// 背景：旧谓词 " AND session_id = ?" 让规划器在无统计信息的 ZCode 库上误选
// query_source 索引——每次扫全部 main_turn 行再排序，真实库（5.5 万行）单次
// 69~149ms，而状态条每秒查一次。改写后先用 (session_id,turn_id) 索引取本会话
// 行 rowid 再回表，成本只随本会话行数增长。
//
// 红线：结果逐行相同、「最新完成行」语义不变、口径单一来源。对拍基准=改写前
// 的线上 SQL 文本（legacySQL，字符串冻结，禁止「同步」成新形态）；被测文本
// 取自生产构造点（statusbarSidSQL／usageLiveBaseSQL+usageLiveSidPred），不在
// 测试里重拼列清单。
//
// 夹具同构（教训 aef2：镜像外部表须抄录真实 DDL）：列名/类型/NOT NULL/CHECK/
// 索引列集照 2026-11-26 真实库 PRAGMA table_info + sqlite_master 抄录，仅保留
// 查询相关列、去掉指向 session 表的外键子句与两张 session_purge 触发器。
// 5 万行级：让「扫全量 main_turn 行」的旧形态与「只回表本会话行」的新形态在
// 耗时上拉开数量级（耗时断言见「耗时」子测试）。

import (
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// legacySidTail 是改写前线上 SQL 的 FROM…LIMIT 段（状态条 sid 查询与
// usage_live 焦点会话行共用，只差 LIMIT）。冻结为对拍基准。
const legacySidTail = ` FROM model_usage
	WHERE agent='zcode-agent' AND query_source='main_turn' AND status='completed'
	  AND completed_at IS NOT NULL AND first_token_at IS NOT NULL AND session_id = ?
	ORDER BY started_at DESC LIMIT `

// legacySQL 复刻改写前的线上查询文本（列清单=旧 baseQ，sessExpr=session_id）。
func legacySQL(limit int, providerExpr, variantExpr, ttftExpr, cacheExpr string) string {
	return "SELECT session_id, model_id, " + providerExpr + ", " + variantExpr +
		", agent, output_tokens, input_tokens, " + ttftExpr + ", " + cacheExpr +
		", completed_at - first_token_at AS stream_ms, completed_at" + legacySidTail + fmt.Sprint(limit)
}

// sbQCols 是可选列全在时的列表达式（生产 PRAGMA 探测在真实库上的结果）。
var sbQCols = []string{"provider_id", "variant", "time_to_first_token_ms", "cache_read_input_tokens"}

// newSidSQL 是改写后的焦点会话行查询（usage_live 的 LIMIT 8 形态）。
func newSidSQL(limit int, providerExpr, variantExpr, ttftExpr, cacheExpr string) string {
	return usageLiveBaseSQL("session_id", providerExpr, variantExpr, ttftExpr, cacheExpr) +
		usageLiveSidPred + fmt.Sprintf(" ORDER BY started_at DESC LIMIT %d", limit)
}

// sbQFixtureDDL=model_usage 真实 DDL 的子集（见文件头「夹具同构」）。
const sbQFixtureDDL = `CREATE TABLE model_usage (
	id text primary key,
	logical_request_id text not null,
	session_id text not null,
	turn_id text,
	trace_id text,
	query_source text not null,
	provider_id text not null,
	model_id text not null,
	variant text,
	agent text,
	status text not null check(status in ('running', 'completed', 'error', 'cancelled')),
	started_at integer not null,
	first_token_at integer,
	completed_at integer,
	time_to_first_token_ms integer,
	input_tokens integer not null default 0,
	output_tokens integer not null default 0,
	cache_read_input_tokens integer not null default 0
);
CREATE INDEX model_usage_query_source_idx on model_usage(query_source);
CREATE INDEX model_usage_session_turn_idx on model_usage(session_id, turn_id);
CREATE INDEX model_usage_started_model_idx on model_usage(started_at, provider_id, model_id);
CREATE INDEX model_usage_trace_idx on model_usage(trace_id);`

// sbQWhere 是口径过滤条件（供夹具自检的独立查询使用）。
const sbQWhere = `agent='zcode-agent' AND query_source='main_turn' AND status='completed'
	AND completed_at IS NOT NULL AND first_token_at IS NOT NULL`

const (
	sbQRegularSessions = 500 // 普通会话数：5 万行随机散落其中（多会话混合）
	sbQRows            = 50000
	sbQBigRows         = 3000 // 单会话多行：最新一行不在最大 rowid（验 ORDER BY started_at）
	sbQNoiseRows       = 40   // 有行但无一行过 WHERE（该会话「无有效完成行」）
	sbQBigSession      = "sess_big"
	sbQNoiseSession    = "sess_only_noise"
)

type sbQRow struct {
	id, sess, turn, qs, status string
	agent                      any // string 或 nil（真实库 agent 列可空）
	started                    int64
	first, completed           any // int64 或 nil
	in, out, cache             int64
}

// buildSidQueryFixture 建 5.3 万行夹具库并返回路径。started_at 全库唯一
// （无并列——并列行的先后新旧两者皆由计划决定，不属对拍范围）且与插入顺序
// 无关（rowid 序≠started_at 序，照真实库「started_at 非单调」形态）。
func buildSidQueryFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(sbQFixtureDDL); err != nil {
		t.Fatalf("建夹具表: %v", err)
	}
	rnd := rand.New(rand.NewSource(20261126))
	const base = int64(1760000000000)
	perm := rnd.Perm(sbQRows + sbQBigRows + sbQNoiseRows)
	k := 0
	next := func() int64 {
		v := base + int64(perm[k])*37
		k++
		return v
	}
	nullable := func(pct int, v int64) any {
		if rnd.Intn(100) < pct {
			return nil
		}
		return v
	}
	pick := func(i int, sess string) sbQRow {
		started := next()
		r := sbQRow{id: fmt.Sprintf("usage_model_main_turn_msg_%08d_0", i), sess: sess,
			turn: fmt.Sprintf("t%05d", rnd.Intn(400)), started: started,
			in: int64(rnd.Intn(200000)), out: int64(rnd.Intn(4000)), cache: int64(rnd.Intn(150000))}
		switch p := rnd.Intn(100); {
		case p < 88:
			r.qs = "main_turn"
		case p < 95:
			r.qs = "subagent"
		default:
			r.qs = "other"
		}
		if rnd.Intn(100) < 96 {
			r.agent = "zcode-agent"
		}
		switch p := rnd.Intn(100); {
		case p < 90:
			r.status = "completed"
		case p < 95:
			r.status = "error"
		default:
			r.status = "cancelled"
		}
		r.first = nullable(2, started+int64(50+rnd.Intn(3000)))
		r.completed = nullable(2, started+int64(3000+rnd.Intn(90000)))
		return r
	}
	rows := make([]sbQRow, 0, sbQRows+sbQBigRows+sbQNoiseRows)
	for i := 0; i < sbQRows; i++ {
		rows = append(rows, pick(i, fmt.Sprintf("sess_%03d", rnd.Intn(sbQRegularSessions))))
	}
	for i := 0; i < sbQBigRows; i++ {
		rows = append(rows, pick(sbQRows+i, sbQBigSession))
	}
	for i := 0; i < sbQNoiseRows; i++ {
		r := pick(sbQRows+sbQBigRows+i, sbQNoiseSession)
		if r.qs == "main_turn" && r.status == "completed" && r.first != nil && r.completed != nil && r.agent != nil {
			r.status = "cancelled"
		}
		rows = append(rows, r)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() // noop：Commit 后回滚是空操作
	stmt, err := tx.Prepare(`INSERT INTO model_usage(id, logical_request_id, session_id, turn_id,
		query_source, provider_id, model_id, agent, status, started_at, first_token_at, completed_at,
		time_to_first_token_ms, input_tokens, output_tokens, cache_read_input_tokens)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		t.Fatalf("预编译插入: %v", err)
	}
	for _, r := range rows {
		if _, err := stmt.Exec(r.id, "lreq_"+r.id, r.sess, r.turn, r.qs, "bigmodel", "GLM-5.3",
			r.agent, r.status, r.started, r.first, r.completed, 100, r.in, r.out, r.cache); err != nil {
			t.Fatalf("插入 %s: %v", r.id, err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交夹具: %v", err)
	}
	return path
}

// dumpRows 逐行逐列取结果（每行拼成一串，NULL=<nil>），供新旧对拍。
func dumpRows(t *testing.T, db *sql.DB, query, sid string) []string {
	t.Helper()
	rows, err := db.Query(query, sid)
	if err != nil {
		t.Fatalf("查询失败 [%s]: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("扫描行: %v", err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			parts[i] = fmt.Sprintf("%v", v)
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("行集: %v", err)
	}
	return out
}

// scanLegacy 用生产的 scanLiveRows 扫旧 SQL 结果（列序即旧 baseQ）。
func scanLegacy(t *testing.T, db *sql.DB, query, sid string) []usageLiveRow {
	t.Helper()
	rows, err := db.Query(query, sid)
	if err != nil {
		t.Fatalf("查询失败 [%s]: %v", query, err)
	}
	out, err := scanLiveRows(rows) // scanLiveRows 负责 Close
	if err != nil {
		t.Fatalf("扫描行: %v", err)
	}
	return out
}

func explainQueryPlan(t *testing.T, db *sql.DB, query, sid string) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, sid)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN [%s]: %v", query, err)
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

func bestOf(n int, fn func()) time.Duration {
	best := time.Duration(1 << 62)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		fn()
		if d := time.Since(t0); d < best {
			best = d
		}
	}
	return best
}

// sidQueryTargets 是对拍的会话矩阵：普通会话抽样（多会话混合）＋大会话＋
// 纯噪声会话＋查无此会话＋边界形态（空串/大小写不同/含引号/尾空格/超长）。
func sidQueryTargets() []string {
	sids := []string{sbQBigSession, sbQNoiseSession, "sess_999", "sess_missing", "",
		"SESS_001", "sess'001", "sess_001 ", strings.Repeat("s", 300)}
	for i := 0; i < sbQRegularSessions; i += 12 {
		sids = append(sids, fmt.Sprintf("sess_%03d", i))
	}
	return sids
}

func TestStatusbarSidQueryRewrite(t *testing.T) {
	path := buildSidQueryFixture(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatalf("计数 %q: %v", q, err)
		}
		return n
	}

	t.Run("夹具自检", func(t *testing.T) {
		if n := count(`SELECT COUNT(*) FROM model_usage`); n != sbQRows+sbQBigRows+sbQNoiseRows {
			t.Fatalf("夹具行数=%d，want %d", n, sbQRows+sbQBigRows+sbQNoiseRows)
		}
		// 大会话：started_at 最新的一行不是 rowid 最大的行——「取最新」必须靠
		// ORDER BY started_at 而非 rowid 序，否则对拍分不出两种语义。
		latest := count(`SELECT rowid FROM model_usage WHERE session_id=? AND `+sbQWhere+` ORDER BY started_at DESC LIMIT 1`, sbQBigSession)
		maxRowid := count(`SELECT MAX(rowid) FROM model_usage WHERE session_id=? AND `+sbQWhere, sbQBigSession)
		if latest == maxRowid {
			t.Fatalf("夹具退化：大会话最新行的 rowid=%d 恰为最大 rowid，应不同", latest)
		}
		if n := count(`SELECT COUNT(*) FROM model_usage WHERE session_id=? AND `+sbQWhere, sbQNoiseSession); n != 0 {
			t.Fatalf("纯噪声会话应无有效完成行，got %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM (SELECT session_id FROM model_usage WHERE ` + sbQWhere +
			` GROUP BY session_id HAVING COUNT(*) >= 8)`); n == 0 {
			t.Fatal("夹具应有 ≥8 行有效完成行的普通会话（验 LIMIT 8 截断）")
		}
	})

	// 可选列两种形态：全在（真实库）／全缺（老 schema，表达式传 NULL）。
	type colMode struct{ name, provider, variant, ttft, cache string }
	modes := []colMode{
		{"可选列全在", sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]},
		{"可选列全缺", "NULL", "NULL", "NULL", "NULL"},
	}

	t.Run("逐行对拍", func(t *testing.T) {
		seen, empty := 0, 0
		cmp := func(sid string, m colMode, lim int) {
			t.Helper()
			legacy := dumpRows(t, db, legacySQL(lim, m.provider, m.variant, m.ttft, m.cache), sid)
			rew := dumpRows(t, db, newSidSQL(lim, m.provider, m.variant, m.ttft, m.cache), sid)
			if !reflect.DeepEqual(legacy, rew) {
				t.Fatalf("sid=%q 模式=%s LIMIT %d：新旧结果不一致\n旧=%v\n新=%v", sid, m.name, lim, legacy, rew)
			}
			seen += len(legacy)
			if len(legacy) == 0 {
				empty++
			}
		}
		// 全矩阵（两种可选列形态 × LIMIT 1/8）：9 个边界形态＋前 4 个普通会话；
		// 其余普通会话（多会话混合）隔一取一，只跑「可选列全在 × LIMIT 8」
		// ——旧形态每条查询都要扫全量 main_turn 行（夹具内 ~29ms），全矩阵
		// 跑满会把整包拖慢数秒，覆盖面靠抽样保证。
		targets := sidQueryTargets()
		if len(targets) < 33 {
			t.Fatalf("对拍会话矩阵规模异常: %d", len(targets))
		}
		core, extended := targets[:13], targets[13:]
		for _, sid := range core {
			for _, m := range modes {
				for _, lim := range []int{1, 8} {
					cmp(sid, m, lim)
				}
			}
		}
		for i, sid := range extended {
			if i%2 == 0 {
				cmp(sid, modes[0], 8)
			}
		}
		if seen == 0 || empty == 0 {
			t.Fatalf("对拍矩阵退化：有行结果 %d 个、空结果 %d 个，两类都应出现", seen, empty)
		}
		// 同会话多行取最新：LIMIT 1 = LIMIT 8 的首行（新形态）。
		one := dumpRows(t, db, statusbarSidSQL(sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), sbQBigSession)
		eight := dumpRows(t, db, newSidSQL(8, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), sbQBigSession)
		if len(one) != 1 || len(eight) != 8 || one[0] != eight[0] {
			t.Fatalf("大会话应取到最新一行且为 LIMIT 8 首行：len1=%d len8=%d", len(one), len(eight))
		}
	})

	t.Run("函数级对拍", func(t *testing.T) {
		api := newTestAPI(t, seedStore(t), WithZCodeDB(path))
		for _, sid := range []string{sbQBigSession, "sess_000", "sess_007", sbQNoiseSession, "sess_missing"} {
			want := scanLegacy(t, db, legacySQL(1, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), sid)
			got, _, ok := api.statusbarSummaryBySID(sid)
			if ok != (len(want) > 0) {
				t.Fatalf("sid=%q：命中=%v，旧 SQL 行数=%d", sid, ok, len(want))
			}
			if ok && !reflect.DeepEqual(got, want[0].usageLiveSample) {
				t.Fatalf("sid=%q：statusbarSummaryBySID=%+v，旧 SQL=%+v", sid, got, want[0].usageLiveSample)
			}
		}
		// usage_live 端到端：夹具无信号表→焦点三档恒=fallback（全局最新完成行
		// 所属会话），latest/recent 即焦点会话行查询（LIMIT 8 形态）的产物。
		data, _, ok := api.usageLiveDB()
		if !ok {
			t.Fatalf("usageLiveDB 不可用: %#v", data)
		}
		global := strings.Replace(legacySQL(1, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), " AND session_id = ?", "", 1)
		focus := scanLegacy(t, db, global, "")
		if len(focus) != 1 || !focus[0].SessionID.Valid {
			t.Fatalf("全局最新完成行: %+v", focus)
		}
		want := scanLegacy(t, db, legacySQL(8, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), focus[0].SessionID.String)
		var wantSamples []usageLiveSample
		for _, r := range want {
			wantSamples = append(wantSamples, r.usageLiveSample)
		}
		recent, _ := data["recent"].([]usageLiveSample)
		if len(wantSamples) > 0 && !reflect.DeepEqual(recent, wantSamples) {
			t.Fatalf("usage_live recent 与旧 SQL 不一致：\n got=%+v\nwant=%+v", recent, wantSamples)
		}
		if latest, _ := data["latest"].(usageLiveSample); len(wantSamples) > 0 && !reflect.DeepEqual(latest, wantSamples[0]) {
			t.Fatalf("usage_live latest 与旧 SQL 不一致：got=%+v want=%+v", latest, wantSamples[0])
		}
	})

	t.Run("查询计划", func(t *testing.T) {
		fullScan := regexp.MustCompile(`^SCAN model_usage$`) // 全表扫描（无索引）
		for _, tc := range []struct{ name, query string }{
			{"状态条 LIMIT 1", statusbarSidSQL(sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3])},
			{"焦点会话 LIMIT 8", newSidSQL(8, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3])},
		} {
			lines := explainQueryPlan(t, db, tc.query, "sess_000")
			t.Logf("计划[%s]: %s", tc.name, strings.Join(lines, " | "))
			for _, l := range lines {
				if fullScan.MatchString(l) {
					t.Errorf("[%s] 出现 model_usage 全表扫描: %q", tc.name, l)
				}
			}
			// 会话定位必须由 session 索引承担（rowid 子查询走索引，才不退化成
			// 按别的索引扫全量行）。
			if !hasPlanLine(lines, "(session_id=?)") {
				t.Errorf("[%s] 会话定位未走 session 索引: %q", tc.name, lines)
			}
		}
		t.Logf("旧谓词计划（对照）: %s", strings.Join(explainQueryPlan(t, db,
			legacySQL(1, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), "sess_000"), " | "))
	})

	t.Run("耗时", func(t *testing.T) {
		measure := func(query, sid string, n int) time.Duration {
			return bestOf(n, func() {
				if rows := dumpRows(t, db, query, sid); len(rows) == 0 && sid == sbQBigSession {
					t.Fatalf("大会话应返回行")
				}
			})
		}
		// 典型会话=普通会话中有效完成行数居中的那个（真实会话的量级）。
		var typical string
		if err := db.QueryRow(`SELECT session_id FROM model_usage WHERE session_id GLOB 'sess_[0-9][0-9][0-9]' AND ` + sbQWhere +
			` GROUP BY session_id ORDER BY COUNT(*) LIMIT 1 OFFSET 250`).Scan(&typical); err != nil {
			t.Fatalf("取典型会话: %v", err)
		}
		for _, sid := range []string{typical, sbQBigSession} {
			dNew := measure(statusbarSidSQL(sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), sid, 5)
			dLegacy := measure(legacySQL(1, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), sid, 3)
			dNew8 := measure(newSidSQL(8, sbQCols[0], sbQCols[1], sbQCols[2], sbQCols[3]), sid, 5)
			t.Logf("sid=%s 单次耗时（best-of-N）：旧 LIMIT 1=%s｜新 LIMIT 1=%s｜新 LIMIT 8=%s", sid, dLegacy, dNew, dNew8)
			if sid == sbQBigSession {
				// 3000 行的会话远超真实规模：新形态按本会话行数线性回表，不设
				// 绝对阈值，只断言仍数倍快于扫全量 main_turn 行的旧形态。
				if dNew*2 >= dLegacy {
					t.Errorf("大会话：新形态 %s 应不到旧形态 %s 的一半", dNew, dLegacy)
				}
				continue
			}
			// 绝对阈值取得远宽于典型会话实测（亚毫秒级），防 CI 抖动误报。
			for _, d := range []time.Duration{dNew, dNew8} {
				if d >= 5*time.Millisecond {
					t.Errorf("sid=%s：新形态单次耗时 %s ≥ 5ms", sid, d)
				}
			}
		}
	})
}

func hasPlanLine(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}
