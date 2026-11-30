package httpapi

// usage_live_test.go 覆盖 GET /api/usage/live（假根 fixture 零真实环境）：
// 正常数据的 tok_s/active/recent 形状、query_source/status/NULL 过滤、
// 老版缺列 fail-open（available=false 而非 500）、db 路径不存在 fail-open。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// buildLiveFixture 建带 live 端点依赖列的 mini model_usage（first_token_at/
// completed_at/query_source/agent + 可选 ttft/cache 列）+ session 表
// （sess_l/sess_b）。withLiveCols=false 时建老版 schema（无这些列）——
// 覆盖缺列 fail-open 用例；withCache=false 建 live 列但无
// cache_read_input_tokens（覆盖 cache 列缺失容错），仅 withLiveCols=true
// 时生效。latestAge 决定最新行 started_at 距 now 的毫秒数（active 断言用）。
//
// 行集（started_at DESC，latestAge=10s 时）：lu0(sess_l) → lb0(sess_b，
// 新于 lu1) → lu1(sess_l) → li0(sess_l, input=0) → 干扰行。lb0 验证
// recent 焦点会话过滤（全局序新于 lu1 却不进 sess_l 的 recent）。
func buildLiveFixture(t *testing.T, withLiveCols, withCache bool, latestAge int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := `CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, status TEXT`
	if withLiveCols {
		base += `, agent TEXT, query_source TEXT,
		first_token_at INTEGER, completed_at INTEGER, time_to_first_token_ms INTEGER`
		if withCache {
			base += `, cache_read_input_tokens INTEGER`
		}
	}
	if _, err := db.Exec(base + ")"); err != nil {
		t.Fatalf("建表: %v", err)
	}
	if !withLiveCols {
		return path
	}
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	must(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, time_created INTEGER)`)
	// time_created 固定值（T6 会话开始时间断言）：sess_l/sess_b 各自差 1s。
	must(`INSERT INTO session(id,title,time_created)
		VALUES('sess_l','主线会话标题',1700000000000),('sess_b','旁支会话',1700000001000)`)
	// turn_usage（2026-11-25 T4 状态条轮次段）：每行=一个已完成回合；
	// sess_z 异会话行证明 COUNT 过滤；sess_l 3 行 vs model_usage 6 行，
	// 两计数不等可证相互独立未串线。completed_at（T6 末轮完成时间断言）：
	// MAX=t_l3 的 1700000013000；t_b1=1700000015000。
	must(`CREATE TABLE turn_usage(session_id TEXT, turn_id TEXT,
		model_request_count INTEGER, status TEXT, completed_at INTEGER)`)
	must(`INSERT INTO turn_usage(session_id,turn_id,model_request_count,status,completed_at)
		VALUES('sess_l','t_l1',2,'completed',1700000011000),
		('sess_l','t_l2',3,'completed',1700000012000),
		('sess_l','t_l3',1,'completed',1700000013000),
		('sess_b','t_b1',1,'completed',1700000015000),
		('sess_z','t_z1',9,'completed',1700000016000)`)
	// mu 插一行 main_turn/completed 回合：streamMs=completed-first_token；
	// cacheRead 写 cache_read_input_tokens（仅 withCache 时建了该列）。
	mu := func(id, sess string, started, first, completed, ttft, in, out, cacheRead int64) {
		if withCache {
			must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,
				output_tokens,status,agent,query_source,first_token_at,completed_at,
				time_to_first_token_ms,cache_read_input_tokens) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				id, sess, "GLM-5.3", started, in, out, "completed",
				"zcode-agent", "main_turn", first, completed, ttft, cacheRead)
			return
		}
		must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,
			output_tokens,status,agent,query_source,first_token_at,completed_at,
			time_to_first_token_ms) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, sess, "GLM-5.3", started, in, out, "completed",
			"zcode-agent", "main_turn", first, completed, ttft)
	}
	now := time.Now().UnixMilli()
	// lu0：最新（latestAge 前），1000 tok / 10s → tok_s=100.0；
	// cache 36500/50000 → cache_hit_pct=73.0。
	mu("lu0", "sess_l", now-int64(latestAge)-200, now-int64(latestAge), now-int64(latestAge)+10000, 4520, 50000, 1000, 36500)
	// lb0：sess_b 异会话，started 恒在 lu0 后 50s（新于 lu1）——全局序含它，
	// sess_l 的 recent 必须排除它（焦点会话过滤验证）。
	mu("lb0", "sess_b", now-int64(latestAge)-50200, now-int64(latestAge)-50000, now-int64(latestAge)-40000, 800, 10000, 333, 9999)
	// lu1：70s 前完成，500 tok / 20s → tok_s=25.0（恒旧于 lu0，active 不受其影响）。
	mu("lu1", "sess_l", now-70000-200, now-70000, now-50000, 3000, 40000, 500, 10000)
	// li0：input=0 → cache_hit_pct=null（除零守卫），cache_read_tokens=50；
	// 100 tok / 10s → tok_s=10.0。
	mu("li0", "sess_l", now-200000, now-200000, now-190000, 900, 0, 100, 50)
	// 干扰行：subagent 来源 / cancelled / completed_at NULL——全部被 WHERE 排除。
	must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,
		output_tokens,status,agent,query_source,first_token_at,completed_at,
		time_to_first_token_ms) VALUES('lx1','sess_l','GLM-5.3',?,1,1,'completed',
		'zcode-agent','subagent',?,?,1000)`, now, now, now+1000)
	must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,
		output_tokens,status,agent,query_source,first_token_at,completed_at,
		time_to_first_token_ms) VALUES('lx2','sess_l','GLM-5.3',?,1,1,'cancelled',
		'zcode-agent','main_turn',?,?,1000)`, now, now, now+1000)
	must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,
		output_tokens,status,agent,query_source) VALUES('lx3','sess_l','GLM-5.3',?,1,1,
		'completed','zcode-agent','main_turn')`, now)
	return path
}

// liveEnvelope 是 /api/usage/live 响应形状（同包直用私有类型）。
type liveEnvelope struct {
	OK   bool `json:"ok"`
	Data struct {
		Available bool              `json:"available"`
		Reason    string            `json:"reason"`
		Active    bool              `json:"active"`
		Session   *usageLiveSession `json:"session"`
		Latest    *usageLiveSample  `json:"latest"`
		Recent    []usageLiveSample `json:"recent"`
		Quota     *quotaResult      `json:"quota"`
	} `json:"data"`
}

// getLive 请求 /api/usage/live 并解 envelope。
func getLive(t *testing.T, ts *httptest.Server) (int, liveEnvelope) {
	t.Helper()
	resp, err := http.Get(ts.URL + "/api/usage/live")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var env liveEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("解响应: %v", err)
	}
	return resp.StatusCode, env
}

func TestUsageLiveNormal(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, true, 10000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)

	code, env := getLive(t, ts)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 200", code)
	}
	if !env.OK || !env.Data.Available {
		t.Fatalf("ok=%v available=%v, 期望 true/true", env.OK, env.Data.Available)
	}
	if !env.Data.Active {
		t.Error("active = false, 期望 true（最新行 10s 前 < 30s 窗口）")
	}
	if env.Data.Latest == nil {
		t.Fatal("latest = nil, 期望 lu0")
	}
	// tok_s = 1000 / (10000ms/1000) = 100.0；1 位小数。
	if env.Data.Latest.TokS != 100.0 {
		t.Errorf("latest.tok_s = %v, 期望 100.0", env.Data.Latest.TokS)
	}
	if env.Data.Latest.TTFTMs != 4520 || env.Data.Latest.OutTokens != 1000 ||
		env.Data.Latest.CtxTokens != 50000 || env.Data.Latest.DurationMs != 10000 {
		t.Errorf("latest 形状不符: %+v", env.Data.Latest)
	}
	if env.Data.Latest.Agent != "zcode-agent" {
		t.Errorf("agent = %q, 期望 zcode-agent", env.Data.Latest.Agent)
	}
	// recent 仅 sess_l 的 lu0/lu1/li0（lb0 异会话、干扰行被过滤），新→旧。
	if len(env.Data.Recent) != 3 {
		t.Fatalf("len(recent) = %d, 期望 3（sess_b/干扰行被焦点会话与 WHERE 过滤）",
			len(env.Data.Recent))
	}
	if env.Data.Recent[0].TokS != 100.0 || env.Data.Recent[1].TokS != 25.0 ||
		env.Data.Recent[2].TokS != 10.0 {
		t.Errorf("recent tok_s = [%v, %v, %v], 期望 [100, 25, 10]",
			env.Data.Recent[0].TokS, env.Data.Recent[1].TokS, env.Data.Recent[2].TokS)
	}
}

func TestUsageLiveIdle(t *testing.T) {
	t.Parallel()
	// 全部行早于 30s 窗口（lu1 最新完成于 50s 前）→ 有数据但 idle。
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, true, 120000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	if env.Data.Active {
		t.Error("active = true, 期望 false（>30s 窗口）")
	}
}

func TestUsageLiveMissingCols(t *testing.T) {
	t.Parallel()
	// 老版 schema（无 first_token_at/agent 等）→ fail-open available=false，禁 500。
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, false, false, 10000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 200（fail-open）", code)
	}
	if env.Data.Available {
		t.Error("available = true, 期望 false（缺列）")
	}
	if fmt.Sprint(env.Data.Reason) == "" || len(env.Data.Reason) < 4 {
		t.Errorf("reason = %q, 期望含缺列说明", env.Data.Reason)
	}
}

func TestUsageLiveBadPath(t *testing.T) {
	t.Parallel()
	// db 文件不存在 → 打开/探测失败 fail-open，禁 500。
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(filepath.Join(t.TempDir(), "nope.sqlite")),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 200（fail-open）", code)
	}
	if env.Data.Available {
		t.Error("available = true, 期望 false（db 不可读）")
	}
	// db 不可用路径：quota/session 整键省略（契约：data 仅 available+reason）。
	if env.Data.Quota != nil || env.Data.Session != nil {
		t.Errorf("quota=%v session=%v, 期望均缺席", env.Data.Quota, env.Data.Session)
	}
}

func TestUsageLiveFocusSessionAndCache(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, true, 10000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	// 焦点会话回显：id=最新行 session_id，title 查 session 表。
	if d.Session == nil || d.Session.ID != "sess_l" {
		t.Fatalf("session = %+v, 期望 id=sess_l", d.Session)
	}
	if d.Session.Title == nil || *d.Session.Title != "主线会话标题" {
		t.Errorf("session.title = %v, 期望 主线会话标题", d.Session.Title)
	}
	if d.Latest == nil {
		t.Fatal("latest = nil, 期望 lu0")
	}
	// 缓存命中字段：cache_read 36500 / input 50000 → 73.0。
	l := d.Latest
	if l.CacheReadTokens == nil || *l.CacheReadTokens != 36500 {
		t.Errorf("latest.cache_read_tokens = %v, 期望 36500", l.CacheReadTokens)
	}
	if l.CacheHitPct == nil || *l.CacheHitPct != 73.0 {
		t.Errorf("latest.cache_hit_pct = %v, 期望 73.0", l.CacheHitPct)
	}
	// recent[0]=latest；lb0（sess_b，全局新于 lu1）必须被焦点会话过滤。
	if len(d.Recent) != 3 {
		t.Fatalf("len(recent) = %d, 期望 3", len(d.Recent))
	}
	if !reflect.DeepEqual(d.Recent[0], *d.Latest) {
		t.Errorf("recent[0] = %+v, 期望与 latest 相同", d.Recent[0])
	}
	// li0：input=0 → cache_hit_pct=null（除零守卫），cache_read_tokens=50。
	li0 := d.Recent[2]
	if li0.CacheReadTokens == nil || *li0.CacheReadTokens != 50 {
		t.Errorf("li0.cache_read_tokens = %v, 期望 50", li0.CacheReadTokens)
	}
	if li0.CacheHitPct != nil {
		t.Errorf("li0.cache_hit_pct = %v, 期望 null（input=0）", *li0.CacheHitPct)
	}
}

func TestUsageLiveNoCacheCol(t *testing.T) {
	t.Parallel()
	// 老库无 cache_read_input_tokens：不降级 available，行内两 cache 字段 null。
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, false, 10000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true（缺 cache 列不降级）", code, env.Data.Available)
	}
	d := env.Data
	if d.Latest == nil {
		t.Fatal("latest = nil")
	}
	if d.Latest.CacheReadTokens != nil || d.Latest.CacheHitPct != nil {
		t.Errorf("latest cache 字段 = %v/%v, 期望 null/null（列缺失）",
			d.Latest.CacheReadTokens, d.Latest.CacheHitPct)
	}
	if n := len(d.Recent); n > 0 {
		tail := d.Recent[n-1]
		if tail.CacheReadTokens != nil || tail.CacheHitPct != nil {
			t.Errorf("recent 尾行 cache 字段 = %v/%v, 期望 null/null", tail.CacheReadTokens, tail.CacheHitPct)
		}
	}
	if d.Session == nil || d.Session.ID != "sess_l" {
		t.Errorf("session = %+v, 期望 sess_l（session 表不受 cache 列影响）", d.Session)
	}
	// C3：cache 列缺失 → 累计平均字段 null（fail-open，不影响 available）。
	if d.Session.CacheHitAvgPct != nil {
		t.Errorf("session.cache_hit_avg_pct = %v, 期望 null（cache 列缺失）",
			*d.Session.CacheHitAvgPct)
	}
}

// C3 会话累计平均缓存命中率：session.cache_hit_avg_pct=100*Σcache_read/Σinput
// （仅 completed 且 input>0 行，1 位小数）。本 fixture 三条完成行 Σin=60000
// Σcr=47000 → 78.3，与 latest 单回合 70.0 不同值——防实现误取最新行。
func TestUsageLiveSessionCacheHitAvg(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.part("sess_a", now-1000) // live 焦点 → sess_a
	f.usage("ca2", "sess_a", now-30000, now-29000, now-20000, 1000, 30000, 400, 21000, "p", "v")
	f.usage("ca1", "sess_a", now-130000, now-129000, now-120000, 1000, 20000, 300, 18000, "p", "v")
	f.usage("ca0", "sess_a", now-230000, now-229000, now-220000, 1000, 10000, 200, 8000, "p", "v")
	// 干扰行（WHERE 未排除则期望值分别错成 29.4 / 95.0）：cx0=cancelled 大分母；
	// cx1=completed 但 input=0（既不计分母也不计 cache_read）。
	f.must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,output_tokens,
		status,agent,query_source,first_token_at,completed_at,time_to_first_token_ms,
		cache_read_input_tokens) VALUES('cx0','sess_a','GLM-5.3',?,100000,10,'cancelled',
		'zcode-agent','main_turn',?,?,1000,0)`, now-400000, now-400000, now-390000)
	f.must(`INSERT INTO model_usage(id,session_id,model_id,started_at,input_tokens,output_tokens,
		status,agent,query_source,first_token_at,completed_at,time_to_first_token_ms,
		cache_read_input_tokens) VALUES('cx1','sess_a','GLM-5.3',?,0,10,'completed',
		'zcode-agent','main_turn',?,?,1000,9999)`, now-500000, now-500000, now-490000)
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_a" {
		t.Fatalf("session = %+v, 期望 sess_a", d.Session)
	}
	// Σin=30000+20000+10000=60000, Σcr=21000+18000+8000=47000 →
	// 47000/60000*100=78.333… → round 1 位=78.3（非最新回合 21000/30000=70.0）。
	if d.Session.CacheHitAvgPct == nil {
		t.Fatal("session.cache_hit_avg_pct = null, 期望 78.3")
	}
	if got := *d.Session.CacheHitAvgPct; got != 78.3 {
		t.Errorf("session.cache_hit_avg_pct = %v, 期望 78.3（Σcr/Σin 累计口径）", got)
	}
	if d.Latest == nil || d.Latest.CacheHitPct == nil || *d.Latest.CacheHitPct != 70.0 {
		t.Errorf("latest.cache_hit_pct = %+v, 期望 70.0（单回合口径保留）", d.Latest)
	}
}

// quotaFakePayload 是 quota fake 上游的有效响应（全假数据；OTHER 行验证
// 非 CREDIT_LIMIT 跳过——若泄漏会覆盖 five_hour 断言值）。
const quotaFakePayload = `{"code":200,"msg":"ok","data":{"limits":[` +
	`{"type":"OTHER","unit":3,"usage":1,"currentValue":1},` +
	`{"type":"CREDIT_LIMIT","unit":3,"usage":28000,"currentValue":0},` +
	`{"type":"CREDIT_LIMIT","unit":6,"usage":140000,"currentValue":140039,` +
	`"percentage":100,"nextResetTime":1792045386977}]}}`

func TestUsageLiveQuotaIntegration(t *testing.T) {
	t.Parallel()
	var hits int32
	// fake 上游（假 key；OTHER 行验证非 CREDIT_LIMIT 跳过——若泄漏会覆盖
	// five_hour 断言值）。焦点 provider=bigmodel 家族 → 门控放行走上游。
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, 期望 Bearer test-key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, quotaFakePayload)
	}))
	t.Cleanup(up.Close)
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.selection("sess_a", "glm-4.6", "builtin:bigmodel-coding-plan", "high")
	f.usage("la0", "sess_a", now-20000, now-19000, now-10000, 1000, 40000, 500, 10000,
		"builtin:bigmodel-coding-plan", "high")
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(path), WithQuota(up.URL, "test-key")).Handler())
	t.Cleanup(ts.Close)
	for i := 0; i < 2; i++ { // 第二次应命中 60s TTL 缓存
		code, env := getLive(t, ts)
		if code != http.StatusOK || !env.Data.Available {
			t.Fatalf("第 %d 次: code=%d available=%v, 期望 200/true", i, code, env.Data.Available)
		}
		if env.Data.Session == nil || env.Data.Session.Provider != "builtin:bigmodel-coding-plan" {
			t.Fatalf("session = %+v, 期望 provider=builtin:bigmodel-coding-plan（门控放行源）",
				env.Data.Session)
		}
		q := env.Data.Quota
		if q == nil || !q.Available {
			t.Fatalf("quota = %+v, 期望 available=true", q)
		}
		fh := q.FiveHour
		if fh == nil || fh.Used != 0 || fh.Total != 28000 || fh.Pct != 0 || fh.ResetAt != nil {
			t.Fatalf("five_hour = %+v, 期望 {0,28000,0,null}（percentage 缺省回退，reset_at 缺省 null）", fh)
		}
		wk := q.Week
		if wk == nil || wk.Used != 140039 || wk.Total != 140000 || wk.Pct != 100.0 ||
			wk.ResetAt == nil || *wk.ResetAt != 1792045386977 {
			t.Fatalf("week = %+v, 期望 {140039,140000,100,1792045386977}", wk)
		}
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("上游命中 %d 次, 期望 1（60s TTL 缓存）", n)
	}
}

func TestQuotaParse(t *testing.T) {
	t.Parallel()
	// percentage 缺省回退（1/3→33.3 保留 1 位）、nextResetTime 缺省 null、
	// 非 CREDIT_LIMIT 跳过、total=0→pct=0 除零守卫。
	res := parseQuotaPayload([]byte(`{"code":200,"msg":"ok","data":{"limits":[` +
		`{"type":"OTHER","unit":6,"usage":9,"currentValue":9},` +
		`{"type":"CREDIT_LIMIT","unit":3,"usage":3,"currentValue":1},` +
		`{"type":"CREDIT_LIMIT","unit":6,"usage":0,"currentValue":0,"nextResetTime":null}]}}`))
	if !res.Available || res.FiveHour == nil {
		t.Fatalf("res = %+v, 期望 available 且有 five_hour", res)
	}
	if res.FiveHour.Used != 1 || res.FiveHour.Total != 3 || res.FiveHour.Pct != 33.3 || res.FiveHour.ResetAt != nil {
		t.Errorf("five_hour = %+v, 期望 {1,3,33.3,null}", res.FiveHour)
	}
	if res.Week == nil || res.Week.Used != 0 || res.Week.Total != 0 || res.Week.Pct != 0 || res.Week.ResetAt != nil {
		t.Errorf("week = %+v, 期望 {0,0,0,null}", res.Week)
	}
	neg := [][]byte{
		[]byte(`{"code":500,"msg":"err","data":{"limits":[{"type":"CREDIT_LIMIT","unit":3,"usage":1,"currentValue":1}]}}`),
		[]byte(`not json`),
		[]byte(`{"code":200,"msg":"ok","data":{}}`),
		[]byte(`{"code":200,"msg":"ok","data":{"limits":[]}}`),
		[]byte(`{"code":200,"msg":"ok"}`),
		[]byte(`{"code":200,"msg":"ok","data":null}`),
	}
	for i, b := range neg {
		if r := parseQuotaPayload(b); r.Available {
			t.Errorf("case %d (%s): available=true, 期望 false", i, b)
		}
	}
}

func TestQuotaFetchFailures(t *testing.T) {
	t.Parallel()
	// HTTP 500 → available=false（fail-open）。
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(up.Close)
	if res := newQuotaClient(up.URL, "test-key").Fetch(); res.Available {
		t.Error("HTTP 500: available=true, 期望 false")
	}
	// 空凭据客户端（New 兜底构造形态）：不出网恒 false。
	if res := newQuotaClient("", "").Fetch(); res != (quotaResult{Available: false}) {
		t.Errorf("空凭据: res = %+v, 期望零值 available=false", res)
	}
}

func TestDefaultQuotaCreds(t *testing.T) {
	// 假 HOME（零真实环境）；t.Setenv 与 t.Parallel 互斥，本测试串行。
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfgPath := filepath.Join(home, ".zcode", "v2", "config.json")

	// 无配置文件 → ok=false。
	if _, _, ok := defaultQuotaCreds(home); ok {
		t.Error("无配置文件: ok=true, 期望 false")
	}
	// 正常配置（假 key）→ ok=true + 缺省 url。
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	okCfg := `{"provider":{"` + quotaProviderID + `":{"options":{"apiKey":"test-key-xxx"}}}}`
	if err := os.WriteFile(cfgPath, []byte(okCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	url, key, ok := defaultQuotaCreds(home)
	if !ok || url != defaultQuotaURL || key != "test-key-xxx" {
		t.Errorf("正常配置: ok=%v url=%q key匹配=%v, 期望 true/缺省url/true", ok, url, key == "test-key-xxx")
	}
	// 坏 JSON / 缺层 / 空 key → ok=false。
	for i, bad := range []string{
		`{bad json`,
		`{"provider":{}}`,
		`{"provider":{"` + quotaProviderID + `":{}}}`,
		`{"provider":{"` + quotaProviderID + `":{"options":{"apiKey":""}}}}`,
	} {
		if err := os.WriteFile(cfgPath, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := defaultQuotaCreds(home); ok {
			t.Errorf("case %d: ok=true, 期望 false（坏 JSON/缺层/空 key）", i)
		}
	}
}

func TestQuotaFallbackAlwaysPresent(t *testing.T) {
	// D1 防再犯（声明-兑现一致）：New 不带 WithQuota 也必须兜底构造
	// quota 客户端——缺兜底则 a.quota 恒 nil → quota 键整键省略。
	// 假 HOME 无 config.json → available=false；quota 键必须存在。
	// t.Setenv 与 t.Parallel 互斥，本测试串行。
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, true, 10000))).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	if env.Data.Quota == nil {
		t.Fatal("quota 键缺席, 期望常在（New 兜底构造丢失=再犯）")
	}
	if env.Data.Quota.Available {
		t.Error("quota.available = true, 期望 false（假 HOME 无凭据，禁出网）")
	}
}

// --- C1 焦点矩阵 fixture 与用例（全假根/零真实网络；信号行全部显式插入，
// 避免隐式焦点掩盖断言）。 ---

// focusFixture 是焦点矩阵 fixture 句柄：buildFocusFixture 建 schema 骨架与
// 会话行，场景行由测试经辅助方法插入（信号表/列可缺省以覆盖老 schema 回退）。
type focusFixture struct {
	t  *testing.T
	db *sql.DB
}

// buildFocusFixture 建 C1 焦点 fixture：model_usage（live 全列含 provider_id/
// variant/cache）+ session（sess_a/sess_b 主会话；sess_c parent=sess_b、
// sess_g parent=sess_c 两级子代理链）+ input_history/part/message 信号表。
// withSessionEntry=false 不建 session_entry（覆盖缺表回退）；withParentCol=
// false 的 session 无 parent_id 列（覆盖「约束跳过仍可用」老 schema）。
func buildFocusFixture(t *testing.T, withSessionEntry, withParentCol bool) (string, *focusFixture) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &focusFixture{t: t, db: db}
	f.must(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT,
		provider_id TEXT, variant TEXT, started_at INTEGER, input_tokens INTEGER,
		output_tokens INTEGER, status TEXT, agent TEXT, query_source TEXT,
		first_token_at INTEGER, completed_at INTEGER, time_to_first_token_ms INTEGER,
		cache_read_input_tokens INTEGER)`)
	if withParentCol {
		f.must(`CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT, title TEXT)`)
		f.must(`INSERT INTO session(id,parent_id,title) VALUES('sess_a',NULL,'会话A')`)
		f.must(`INSERT INTO session(id,parent_id,title) VALUES('sess_b',NULL,'会话B')`)
		f.must(`INSERT INTO session(id,parent_id,title) VALUES('sess_c','sess_b','子代理C')`)
		f.must(`INSERT INTO session(id,parent_id,title) VALUES('sess_g','sess_c','孙代理G')`)
	} else {
		f.must(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT)`)
		f.must(`INSERT INTO session(id,title) VALUES('sess_a','会话A')`)
		f.must(`INSERT INTO session(id,title) VALUES('sess_b','会话B')`)
	}
	f.must(`CREATE TABLE input_history(id INTEGER PRIMARY KEY, session_id TEXT, kind TEXT,
		time_created INTEGER)`)
	f.must(`CREATE TABLE part(id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
		time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`)
	f.must(`CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT,
		time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`)
	if withSessionEntry {
		f.must(`CREATE TABLE session_entry(id TEXT PRIMARY KEY, session_id TEXT, type TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT)`)
	}
	return path, f
}

func (f *focusFixture) must(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(q, args...); err != nil {
		f.t.Fatalf("执行 %q: %v", q, err)
	}
}

// input 插一条用户输入行（kind: prompt/steered_input）。
func (f *focusFixture) input(sid string, ts int64, kind string) {
	f.must(`INSERT INTO input_history(session_id,kind,time_created) VALUES(?,?,?)`, sid, kind, ts)
}

// part 插一条 part 行（id 由 sid+ts 生成保证主键唯一；插入序=rowid 序）。
func (f *focusFixture) part(sid string, ts int64) {
	f.must(`INSERT INTO part(id,message_id,session_id,time_created,time_updated,data,sequence)
		VALUES(?,?,?,?,?,?,?)`, fmt.Sprintf("part_%s_%d", sid, ts), "msg_"+sid, sid, ts, ts, "{}", 0)
}

// message 插一条 message 行（time_updated=ts，active 实时信号）。
func (f *focusFixture) message(sid string, ts int64) {
	f.must(`INSERT INTO message(id,session_id,time_created,time_updated,data,sequence)
		VALUES(?,?,?,?,?,?)`, fmt.Sprintf("msg_%s_%d", sid, ts), sid, ts, ts, "{}", 0)
}

// selection 插 runtime/model_selection 行（data JSON 同实机形态）。
func (f *focusFixture) selection(sid, model, provider, thinking string) {
	data := fmt.Sprintf(`{"modelSelection":{"providerId":%q,"modelId":%q,"options":{"reasoningLevel":%q}}}`,
		provider, model, thinking)
	f.must(`INSERT INTO session_entry(id,session_id,type,data) VALUES(?,?,?,?)`,
		"se_"+sid, sid, "runtime/model_selection", data)
}

// usage 插一条 completed main_turn 行（model_id 固定 GLM-5.3；provider/
// variant 可控——session 字段回退链断言用）。
func (f *focusFixture) usage(id, sid string, started, first, completed, ttft, in, out, cacheRead int64,
	providerID, variant string) {
	f.must(`INSERT INTO model_usage(id,session_id,model_id,provider_id,variant,started_at,
		input_tokens,output_tokens,status,agent,query_source,first_token_at,completed_at,
		time_to_first_token_ms,cache_read_input_tokens) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, sid, "GLM-5.3", providerID, variant, started, in, out, "completed",
		"zcode-agent", "main_turn", first, completed, ttft, cacheRead)
}

// newFocusServer 组装焦点 fixture 服务端（默认注入空 quota 客户端禁出网；
// 需要 fake 上游的用例经 opts 覆盖 WithQuota——选项后到先得）。
func newFocusServer(t *testing.T, path string, opts ...Option) *httptest.Server {
	t.Helper()
	all := append([]Option{WithZCodeDB(path), WithQuota("", "")}, opts...)
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), all...).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// ① pinned 优先：B 有窗口内输入（子代理 C 的更新输入必须被 parent_id IS
// NULL 过滤），即使 A 有更新的完成行与 part 行；latest/recent 限定焦点会话。
func TestUsageLiveFocusPinned(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	// A：更新的完成行 + 更新的 part 行（live/fallback 都会误选它——陷阱行）。
	f.usage("la0", "sess_a", now-20000, now-19000, now-10000, 1000, 40000, 500, 10000,
		"opencode-go-messages", "max")
	f.part("sess_a", now-500)
	// B：1 分钟前用户输入（pinned 窗口内）+ 较旧的完成行 + 新 message 行。
	f.input("sess_b", now-60000, "prompt")
	f.input("sess_c", now-30000, "steered_input") // 子代理输入：必须被主会话限定排除
	f.selection("sess_b", "deepseek-v4.1-flash", "opencode-go-messages", "max")
	f.usage("lb0", "sess_b", now-200000, now-190000, now-180000, 800, 10000, 333, 9999,
		"opencode-go-messages", "max")
	ts := newFocusServer(t, path)
	// 实时信号必须在请求前一刻写入：CI 慢盘上 fixture 构建可能吃掉 15s
	// 实时窗（实测 Windows runner 该用例 15.4s 才发请求 → active 误判）。
	f.message("sess_b", time.Now().UnixMilli())
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_b" {
		t.Fatalf("session = %+v, 期望 sess_b（pinned 优先于更新完成行/part 行）", d.Session)
	}
	if d.Session.Title == nil || *d.Session.Title != "会话B" {
		t.Errorf("session.title = %v, 期望 会话B", d.Session.Title)
	}
	if d.Session.Model != "deepseek-v4.1-flash" || d.Session.Provider != "opencode-go-messages" ||
		d.Session.Thinking != "max" {
		t.Errorf("session 模型字段 = %q/%q/%q, 期望 deepseek-v4.1-flash/opencode-go-messages/max",
			d.Session.Model, d.Session.Provider, d.Session.Thinking)
	}
	// latest/recent 限定焦点会话（B 的旧完成行，不取 A 的更新行）。
	if d.Latest == nil || d.Latest.CompletedAt != now-180000 {
		t.Fatalf("latest = %+v, 期望 B 行 completed_at=%d", d.Latest, now-180000)
	}
	if len(d.Recent) != 1 {
		t.Errorf("len(recent) = %d, 期望 1（仅焦点会话行）", len(d.Recent))
	}
	// active：实时信号取 B 最新 message（3s 前 ≤15s 窗）。
	if !d.Active {
		t.Error("active = false, 期望 true（message 3s 前）")
	}
	if d.Quota == nil || d.Quota.Available {
		t.Errorf("quota = %+v, 期望 available=false（opencode provider 门控）", d.Quota)
	}
}

// ② pinned 过期（20min > 15min 窗口）且无 part → fallback 最新完成行会话。
func TestUsageLiveFocusPinnedExpired(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.input("sess_b", now-20*60*1000, "prompt")
	f.usage("lb0", "sess_b", now-300000, now-290000, now-280000, 900, 20000, 400, 5000,
		"opencode-go-messages", "max")
	f.usage("la0", "sess_a", now-20000, now-19000, now-10000, 1000, 40000, 500, 10000,
		"opencode-go-messages", "max")
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_a" {
		t.Fatalf("session = %+v, 期望 sess_a（pinned 过期→fallback）", d.Session)
	}
	if d.Latest == nil || d.Latest.CompletedAt != now-10000 {
		t.Fatalf("latest = %+v, 期望 A 行（fallback 焦点会话最新完成行）", d.Latest)
	}
}

// ③ live：无输入；孙代理 G（G→C→B 两级链）part 最新 → 归并到主会话根 B。
func TestUsageLiveFocusLiveSubagentMerge(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.part("sess_a", now-20000) // A 较旧 part（不得成为焦点）
	f.part("sess_g", now-1000)  // 孙代理最新 part（插入序=rowid 序）
	f.usage("lb0", "sess_b", now-100000, now-95000, now-90000, 1000, 20000, 400, 5000,
		"opencode-go-messages", "max")
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_b" {
		t.Fatalf("session = %+v, 期望 sess_b（子代理链归并到根）", d.Session)
	}
	if d.Latest == nil || d.Latest.TokS != 80.0 { // 400 tok / 5s
		t.Fatalf("latest = %+v, 期望 B 行 tok_s=80", d.Latest)
	}
	if !d.Active {
		t.Error("active = false, 期望 true（part 1s 前 ≤15s 实时窗）")
	}
}

// ④ fallback + 缺 session_entry 回退链：无 input/part → 最新完成行会话；
// session 字段回退 latest.provider_id/variant（老 schema 路径，禁 500）。
func TestUsageLiveFocusFallbackVariant(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, false, true)
	now := time.Now().UnixMilli()
	f.usage("lb0", "sess_b", now-70000, now-65000, now-60000, 900, 20000, 400, 5000,
		"p-open", "low")
	f.usage("la0", "sess_a", now-20000, now-19000, now-10000, 1000, 40000, 500, 10000,
		"prov-x", "high")
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true（缺 session_entry 表禁 500）", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_a" {
		t.Fatalf("session = %+v, 期望 sess_a（fallback 最新完成行会话）", d.Session)
	}
	if d.Session.Model != "GLM-5.3" || d.Session.Provider != "prov-x" || d.Session.Thinking != "high" {
		t.Errorf("session 模型字段 = %q/%q/%q, 期望 GLM-5.3/prov-x/high（latest 回退链）",
			d.Session.Model, d.Session.Provider, d.Session.Thinking)
	}
}

// ⑤ model_selection 解析 + quota 门控：provider=opencode-go-messages →
// session 字段取选择行（优先于 latest）、quota 恒 available=false 且假上游零命中。
func TestUsageLiveSelectionParseAndQuotaGated(t *testing.T) {
	t.Parallel()
	var hits int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = io.WriteString(w, quotaFakePayload)
	}))
	t.Cleanup(up.Close)
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.selection("sess_a", "deepseek-v4.1-flash", "opencode-go-messages", "max")
	f.usage("la0", "sess_a", now-20000, now-19000, now-10000, 1000, 40000, 500, 10000,
		"OTHER-PROVIDER", "low")
	ts := newFocusServer(t, path, WithQuota(up.URL, "test-key"))
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.Model != "deepseek-v4.1-flash" ||
		d.Session.Provider != "opencode-go-messages" || d.Session.Thinking != "max" {
		t.Fatalf("session = %+v, 期望选择行覆盖 latest（OTHER-PROVIDER/low）", d.Session)
	}
	if d.Quota == nil || d.Quota.Available {
		t.Fatalf("quota = %+v, 期望 available=false（非 bigmodel 门控）", d.Quota)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Errorf("假上游命中 %d 次, 期望 0（非 bigmodel provider 禁出网）", n)
	}
}

// ⑦ 焦点会话无完成行：latest=null/recent=[]/active 由 part 判定；其他会话
// 的完成行不得泄漏进 latest；session 模型字段仍取选择行。
func TestUsageLiveNoCompletedRows(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.selection("sess_a", "m1", "p1", "enabled")
	f.usage("lb0", "sess_b", now-20000, now-19000, now-10000, 1000, 40000, 500, 10000, "p", "v")
	ts := newFocusServer(t, path)
	// 实时信号贴请求写入（同 TestUsageLiveFocusPinned：CI 慢盘不得吃掉 15s 窗）。
	f.part("sess_a", time.Now().UnixMilli())
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_a" {
		t.Fatalf("session = %+v, 期望 sess_a（part 焦点）", d.Session)
	}
	if d.Latest != nil {
		t.Errorf("latest = %+v, 期望 null（焦点无完成行，禁取 B 行）", d.Latest)
	}
	if len(d.Recent) != 0 {
		t.Errorf("len(recent) = %d, 期望 0", len(d.Recent))
	}
	if !d.Active {
		t.Error("active = false, 期望 true（part 1s 前）")
	}
	if d.Session.Model != "m1" || d.Session.Provider != "p1" || d.Session.Thinking != "enabled" {
		t.Errorf("session 字段 = %+v, 期望选择行回显（无完成行不受影响）", d.Session)
	}
	// C3：焦点会话零完成行 → 累计平均 null（会话限定；B 会话 lb0 行禁泄漏）。
	if d.Session.CacheHitAvgPct != nil {
		t.Errorf("session.cache_hit_avg_pct = %v, 期望 null（无完成行）", *d.Session.CacheHitAvgPct)
	}
}

// ⑦b 实时信号超 15s 窗且无完成行 → active=false（实时窗而非 30s 旧窗）。
func TestUsageLiveRealtimeIdle(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.part("sess_a", now-60000)
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_a" {
		t.Fatalf("session = %+v, 期望 sess_a", d.Session)
	}
	if d.Active {
		t.Error("active = true, 期望 false（part 60s 前 >15s 实时窗）")
	}
	if d.Latest != nil || len(d.Recent) != 0 {
		t.Errorf("latest/recent = %+v/%d, 期望 null/0", d.Latest, len(d.Recent))
	}
}

// ⑧ parent_id 列缺失（老 schema）：主会话约束跳过，pinned 仍可用，禁 500。
func TestUsageLivePinnedNoParentCol(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, false, false)
	now := time.Now().UnixMilli()
	f.input("sess_b", now-30000, "prompt")
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	if env.Data.Session == nil || env.Data.Session.ID != "sess_b" {
		t.Fatalf("session = %+v, 期望 sess_b（parent_id 列缺失→约束跳过）", env.Data.Session)
	}
}

// ⑧ 老 schema 列回退：无 session_entry/无 provider_id/variant 列 →
// session.model 回退 model_id，provider/thinking 空串（禁 500）。
func TestUsageLiveSessionFieldFallbackEmpty(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, true, 10000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_l" {
		t.Fatalf("session = %+v, 期望 sess_l", d.Session)
	}
	if d.Session.Model != "GLM-5.3" || d.Session.Provider != "" || d.Session.Thinking != "" {
		t.Errorf("session 模型字段 = %q/%q/%q, 期望 GLM-5.3/空/空（列缺失回退）",
			d.Session.Model, d.Session.Provider, d.Session.Thinking)
	}
}

// getLiveRaw 取 /api/usage/live 原始响应体（形状断言用）：Go 解码会把
// null 与 [] 都变成 len(nil)==0，只有 raw body 能区分 JSON 形状。
func getLiveRaw(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp, err := http.Get(ts.URL + "/api/usage/live")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体: %v", err)
	}
	return string(b)
}

// buildNoSessColFixture 建 model_usage 缺 session_id 列（老 schema 形态：
// 必需列齐全、无 session_id）但带 input_history/part 信号表与一条完成行的
// fixture——P2-2 缺列守卫用例（修复前 pinned/live 推出焦点后
// «AND session_id = ?» 报错 → 整端点降级 available=false）。
func buildNoSessColFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("执行 %q: %v", q, err)
		}
	}
	must(`CREATE TABLE model_usage(id TEXT PRIMARY KEY, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, status TEXT, agent TEXT, query_source TEXT,
		first_token_at INTEGER, completed_at INTEGER)`)
	must(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT)`)
	must(`CREATE TABLE input_history(id INTEGER PRIMARY KEY, session_id TEXT, kind TEXT,
		time_created INTEGER)`)
	must(`CREATE TABLE part(id TEXT PRIMARY KEY, session_id TEXT, time_updated INTEGER)`)
	now := time.Now().UnixMilli()
	must(`INSERT INTO session(id,title) VALUES('sess_x','会话X')`)
	must(`INSERT INTO input_history(session_id,kind,time_created) VALUES('sess_x','prompt',?)`, now-1000)
	must(`INSERT INTO part(session_id,time_updated) VALUES('sess_x',?)`, now-500)
	must(`INSERT INTO model_usage(id,model_id,started_at,input_tokens,output_tokens,status,agent,
		query_source,first_token_at,completed_at) VALUES('m0','GLM-5.3',?,100,10,'completed',
		'zcode-agent','main_turn',?,?)`, now-2000, now-1500, now-1000)
	return path
}

// P2-7(a) 老 schema 无 session_id 列 + 信号表存在：跳过会话限定查询，
// 200+available=true+session/latest=null+recent=[]（禁整端点降级）。
func TestUsageLiveNoSessionCol(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildNoSessColFixture(t)), WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	code, env := getLive(t, ts)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 200（缺 session_id 列禁 500/降级）", code)
	}
	if !env.OK || !env.Data.Available {
		t.Fatalf("ok=%v available=%v, 期望 true/true（必需列齐全）",
			env.OK, env.Data.Available)
	}
	if env.Data.Session != nil {
		t.Errorf("session = %+v, 期望 null（无 session_id 列不可归会话）", env.Data.Session)
	}
	if env.Data.Latest != nil {
		t.Errorf("latest = %+v, 期望 null（无 session_id 列不输出未归属行）", env.Data.Latest)
	}
	if len(env.Data.Recent) != 0 {
		t.Errorf("len(recent) = %d, 期望 0", len(env.Data.Recent))
	}
	// 原始 JSON 形状（P2-7c）：Go 解码会把 null/[] 都归并成 len==0。
	raw := getLiveRaw(t, ts)
	for _, want := range []string{`"session":null`, `"latest":null`, `"recent":[]`, `"available":true`} {
		if !strings.Contains(raw, want) {
			t.Errorf("raw body 缺 %s: %s", want, raw)
		}
	}
}

// P2-7(b) 三档全空（无 input_history/part/main_turn 行）→ session=null、
// available=true、latest=null、recent=[]（raw 形状断言）。
func TestUsageLiveNoFocusAnyTier(t *testing.T) {
	t.Parallel()
	path, _ := buildFocusFixture(t, true, true) // 表齐但零信号/零完成行
	ts := newFocusServer(t, path)
	code, env := getLive(t, ts)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d, 期望 200", code)
	}
	if !env.Data.Available {
		t.Error("available = false, 期望 true（三档全空仍 200 可用）")
	}
	if env.Data.Session != nil {
		t.Errorf("session = %+v, 期望 null", env.Data.Session)
	}
	if env.Data.Latest != nil {
		t.Errorf("latest = %+v, 期望 null", env.Data.Latest)
	}
	if len(env.Data.Recent) != 0 {
		t.Errorf("len(recent) = %d, 期望 0", len(env.Data.Recent))
	}
	raw := getLiveRaw(t, ts)
	for _, want := range []string{`"session":null`, `"recent":[]`} {
		if !strings.Contains(raw, want) {
			t.Errorf("raw body 缺 %s: %s", want, raw)
		}
	}
}

// P1 回归：pinned 命中时 part 扫描仍提供实时信号——B 有 part 行（1s 前，
// 流式中）但 message 行陈旧（90s 前）→ active 必须 true（修复前 pinned
// 短路不扫 part，只剩 message 粒度 → 流式中误示 idle）。
func TestUsageLivePinnedPartRealtime(t *testing.T) {
	t.Parallel()
	path, f := buildFocusFixture(t, true, true)
	now := time.Now().UnixMilli()
	f.input("sess_b", now-30000, "prompt") // pinned 命中
	f.message("sess_b", now-90000)         // 陈旧 message：不得拖累实时判定
	f.usage("lb0", "sess_b", now-200000, now-190000, now-180000, 800, 10000, 333, 9999,
		"opencode-go-messages", "max")
	ts := newFocusServer(t, path)
	// 流式 part 信号贴请求写入（同上：CI 慢盘不得吃掉 15s 实时窗）。
	f.part("sess_b", time.Now().UnixMilli())
	code, env := getLive(t, ts)
	if code != http.StatusOK || !env.Data.Available {
		t.Fatalf("code=%d available=%v, 期望 200/true", code, env.Data.Available)
	}
	d := env.Data
	if d.Session == nil || d.Session.ID != "sess_b" {
		t.Fatalf("session = %+v, 期望 sess_b（pinned）", d.Session)
	}
	if !d.Active {
		t.Error("active = false, 期望 true（part 1s 前；pinned 也必须消费 part 实时信号）")
	}
}

// --- 短 TTL 进程内缓存（消费端轮询热路径去 DB 开销）。本组测试改写包级
// seam（usageLiveNowMs/读 usageLiveDBFetches），禁 Parallel：非并行测试
// 先于并行组执行完毕（seam 已还原），计数窗口内零并发干扰。 ---

// fakeLiveClock 把 TTL 时钟钉到可推进的假钟（禁真等 1.5s）；返回指针供
// 测试推进时间，t.Cleanup 还原生产时钟。
func fakeLiveClock(t *testing.T) *int64 {
	t.Helper()
	now := int64(5_000_000)
	prev := usageLiveNowMs
	usageLiveNowMs = func() int64 { return now }
	t.Cleanup(func() { usageLiveNowMs = prev })
	return &now
}

// ① TTL 内第二次请求不重开 DB（计数 seam），推进假钟超 TTL 后再穿透；
// 命中缓存时响应形状（session/latest）与首次一致。
func TestUsageLiveCacheTTLWindow(t *testing.T) {
	clock := fakeLiveClock(t)
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildLiveFixture(t, true, true, 10000)),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)

	before := usageLiveDBFetches.Load()
	code, e1 := getLive(t, ts)
	if code != http.StatusOK || !e1.Data.Available {
		t.Fatalf("首次: code=%d available=%v, 期望 200/true", code, e1.Data.Available)
	}
	if got := usageLiveDBFetches.Load() - before; got != 1 {
		t.Fatalf("首次穿透计数 = %d, 期望 1", got)
	}
	_, e2 := getLive(t, ts) // TTL 内：必须命中缓存，零 DB 穿透
	if got := usageLiveDBFetches.Load() - before; got != 1 {
		t.Fatalf("TTL 内第二次穿透 = %d, 期望 1（命中缓存不重开 DB）", got)
	}
	if e2.Data.Session == nil || e1.Data.Session == nil ||
		e2.Data.Session.ID != e1.Data.Session.ID {
		t.Fatalf("缓存响应 session = %+v, 期望同首次 %v", e2.Data.Session, e1.Data.Session)
	}
	if (e2.Data.Latest == nil) != (e1.Data.Latest == nil) ||
		(e2.Data.Latest != nil && !reflect.DeepEqual(*e2.Data.Latest, *e1.Data.Latest)) {
		t.Fatalf("缓存响应 latest = %+v, 期望同首次 %+v", e2.Data.Latest, e1.Data.Latest)
	}
	*clock += usageLiveCacheTTLMs + 1 // 假钟推进超窗 → 过期再穿透
	_, _ = getLive(t, ts)
	if got := usageLiveDBFetches.Load() - before; got != 2 {
		t.Fatalf("过期后穿透计数 = %d, 期望 2（TTL 过期必须重新查 DB）", got)
	}
}

// ② 不同 db（不同焦点数据）key 不串缓存：两会话 id 同为 sess_l、最新行
// 模型不同——证明区分靠 db 路径 key 而非数据巧合；B 请求不得污染 A 快照。
func TestUsageLiveCacheKeyIsolation(t *testing.T) {
	fakeLiveClock(t) // 冻结 TTL：全部请求落缓存窗内，纯验隔离
	pathA := buildLiveFixture(t, true, true, 10000)
	pathB := buildLiveFixture(t, true, true, 10000)
	dbB, err := sql.Open("sqlite", pathB)
	if err != nil {
		t.Fatal(err)
	}
	defer dbB.Close()
	if _, err := dbB.Exec(`UPDATE model_usage SET model_id='GLM-OTHER' WHERE id='lu0'`); err != nil {
		t.Fatalf("改 B 库最新行模型: %v", err)
	}
	mk := func(path string) *httptest.Server {
		ts := httptest.NewServer(newTestAPI(t, seedStore(t),
			WithZCodeDB(path), WithQuota("", "")).Handler())
		t.Cleanup(ts.Close)
		return ts
	}
	tsA, tsB := mk(pathA), mk(pathB)
	_, eA1 := getLive(t, tsA)
	_, eB := getLive(t, tsB)
	_, eA2 := getLive(t, tsA)
	for i, env := range []liveEnvelope{eA1, eA2} {
		if env.Data.Latest == nil || env.Data.Latest.Model != "GLM-5.3" {
			t.Errorf("A 第 %d 次 latest.model = %+v, 期望 GLM-5.3（不被 B 污染）",
				i+1, env.Data.Latest)
		}
	}
	if eB.Data.Latest == nil || eB.Data.Latest.Model != "GLM-OTHER" {
		t.Errorf("B latest.model = %+v, 期望 GLM-OTHER（各自 db 各自缓存）", eB.Data.Latest)
	}
}

// ③ 失败不缓存：db 不可读连续两次均 fail-open（available=false + quota
// 键缺席），且每请求都真穿透重试 DB（计数 +2）——db 恢复即时自愈无陈旧
// 失败窗口。
func TestUsageLiveCacheNoCacheOnFailure(t *testing.T) {
	fakeLiveClock(t) // 冻结 TTL：若失败被缓存，第二次会零穿透吃旧失败
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(filepath.Join(t.TempDir(), "nope.sqlite")),
		WithQuota("", "")).Handler())
	t.Cleanup(ts.Close)
	before := usageLiveDBFetches.Load()
	for i := 0; i < 2; i++ {
		code, env := getLive(t, ts)
		if code != http.StatusOK || env.Data.Available {
			t.Fatalf("第 %d 次: code=%d available=%v, 期望 200/false（fail-open）",
				i+1, code, env.Data.Available)
		}
		if env.Data.Quota != nil {
			t.Errorf("第 %d 次 quota 键出席, 期望缺席（失败响应仅 available+reason）", i+1)
		}
	}
	if got := usageLiveDBFetches.Load() - before; got != 2 {
		t.Fatalf("失败后穿透计数 = %d, 期望 2（失败不缓存，每请求重试 DB）", got)
	}
}

// TestUsageLiveRequiredColsComplete 必需列清单必须覆盖 baseQ 文本无条件引用
// 的全部列（2026-11-26 补齐 model_id/input_tokens/output_tokens/started_at/
// status——此前缺这些列时 reason 是裸 SQL 错误）：逐列造「独缺该列」的库，
// 端点必须走可读降级（available=false 且 reason 含「model_usage 缺列: <列
// 名>」），绝不能把 no such column 当 reason 丢给前端；状态条 sid 分支共用
// 本清单，缺列时回落而非 500。末段反向自检：夹具全列里既不在必需清单、也
// 不在可选清单的列=清单漏项。
func TestUsageLiveRequiredColsComplete(t *testing.T) {
	// 夹具全列（buildLiveFixture 同款列集）；可选列=缺则按表达式 NULL fail-open。
	all := []string{"id", "session_id", "model_id", "started_at", "input_tokens",
		"output_tokens", "status", "agent", "query_source", "first_token_at",
		"completed_at", "time_to_first_token_ms", "cache_read_input_tokens"}
	// id 是主键列，查询不引用——只进建表 DDL，不进清单反向自检。
	optional := map[string]bool{"id": true, "session_id": true, "time_to_first_token_ms": true,
		"cache_read_input_tokens": true}
	required := map[string]bool{}
	for _, c := range usageLiveRequiredCols {
		required[c] = true
	}
	for _, c := range all {
		if !required[c] && !optional[c] {
			t.Errorf("列 %s 既不在 usageLiveRequiredCols 也不在可选列——缺它时端点将报裸 SQL 错误", c)
		}
	}
	for _, missing := range usageLiveRequiredCols {
		t.Run(missing, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db.sqlite")
			db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cols := make([]string, 0, len(all))
			for _, c := range all {
				if c != missing {
					cols = append(cols, c+" TEXT")
				}
			}
			if _, err := db.Exec("CREATE TABLE model_usage(" + strings.Join(cols, ",") + ")"); err != nil {
				t.Fatalf("建表（缺 %s）: %v", missing, err)
			}
			ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(path), WithQuota("", "")).Handler())
			t.Cleanup(ts.Close)
			code, env := getLive(t, ts)
			if code != http.StatusOK || !env.OK {
				t.Fatalf("code=%d ok=%v，期望 200/true（降级响应不 500）", code, env.OK)
			}
			if env.Data.Available {
				t.Fatalf("缺 %s 列应 available=false", missing)
			}
			if want := "model_usage 缺列: " + missing; !strings.Contains(env.Data.Reason, want) {
				t.Fatalf("缺 %s 列的 reason=%q，应含 %q", missing, env.Data.Reason, want)
			}
			if strings.Contains(env.Data.Reason, "no such column") {
				t.Fatalf("缺 %s 列漏出裸 SQL 错误: %q", missing, env.Data.Reason)
			}
			// 状态条 sid 精确分支共用本清单：缺列→回落三档（同样 available=false），绝不 500。
			scode, m := getJSON(t, ts.URL+"/api/statusbar/summary?sid=sess_l")
			if scode != http.StatusOK || m["ok"] != true {
				t.Fatalf("summary 缺 %s 列: code=%d body=%v，期望 200+ok", missing, scode, m)
			}
		})
	}
}
