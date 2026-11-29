package httpapi

// statusbar_test.go：状态条四端点（2026-11-24 M2-M4）。测试零真实环境：
// summary 走 WithZCodeDB 假 db fixture；state 走合成 mini-asar fixture
// （writer 与 internal/statusbar Open 解析侧互为镜像）；asar 路径一律
// WithStatusbarAsar 注入，禁触碰真机 Program Files 与真实 ~/.zcode。

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"zb/internal/statusbar"
	"zb/internal/store"
)

// writeAsarFixture 构造仅含 out/renderer/index.html 与 package.json 两个
// 条目的合成 asar：头部布局与真实 asar 同构（u32@0=4、u32@4=头长、头内
// u32@4=jsonLen、json@8，数据区起点 8+头长），与 statusbar.Open 的解析
// 侧精确互为镜像。
func writeAsarFixture(t *testing.T, html []byte) string {
	t.Helper()
	file := func(size int64, off string) map[string]any {
		return map[string]any{"size": size, "offset": off}
	}
	dir := func(files map[string]any) map[string]any {
		return map[string]any{"files": files}
	}
	tree := dir(map[string]any{
		"out": dir(map[string]any{
			"renderer": dir(map[string]any{
				"index.html": file(int64(len(html)), "0"),
			}),
		}),
		"package.json": file(2, strconv.Itoa(len(html))),
	})
	j, err := json.Marshal(tree)
	if err != nil {
		t.Fatalf("marshal tree: %v", err)
	}
	hdr := make([]byte, 8+len(j))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(j)))
	copy(hdr[8:], j)
	buf := make([]byte, 0, 8+len(hdr)+len(html)+2)
	buf = append(buf, 4, 0, 0, 0)
	h := uint32(len(hdr))
	buf = append(buf, byte(h), byte(h>>8), byte(h>>16), byte(h>>24))
	buf = append(buf, hdr...)
	buf = append(buf, html...)
	buf = append(buf, "{}"...) // package.json 数据
	p := filepath.Join(t.TempDir(), "app.asar")
	if err := os.WriteFile(p, buf, 0o644); err != nil {
		t.Fatalf("write asar fixture: %v", err)
	}
	return p
}

// statusbarFixtureHTML 与 statusbar.sampleHTML 同构（带可压缩 <style> 空白
// +唯一 </body>），供注入路径（Install 等长补丁前置条件）使用。
func statusbarFixtureHTML() []byte {
	style := strings.Repeat("\n    ", 80) // 400 字节可压缩空白
	return []byte(`<!doctype html><html><head><style>html,body{margin:0}` +
		style + `</style></head><body><div id=root></div></body></html>`)
}

// newStoreIn 在指定目录开 store（区别于 seedStore 的隐式 TempDir：state
// 端点的 dataRoot=DataDir 父目录，测试需要可预知的目录拓扑）。
func newStoreIn(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dir, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestStatusbarSummaryNoDB(t *testing.T) {
	// WithZCodeDB("") 显式空：usageLiveDB fail-open（available=false）→
	// summary 仍 ok:true + 四字段显式 null，绝不 500。
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB("")).Handler())
	defer ts.Close()
	code, m := getJSON(t, ts.URL+"/api/statusbar/summary")
	if code != 200 {
		t.Fatalf("GET summary: code=%d", code)
	}
	if m["ok"] != true {
		t.Fatalf("ok 应为 true: %#v", m)
	}
	for _, k := range []string{"tok_s", "ttft_ms", "ctx_tokens", "cache_hit_pct"} {
		v, ok := m[k]
		if !ok || v != nil {
			t.Fatalf("%s 应存在且显式 null，got %#v", k, v)
		}
	}
	if s, _ := m["updated_at"].(string); s == "" {
		t.Fatalf("updated_at 缺失: %#v", m)
	}
}

func TestStatusbarSummaryFixture(t *testing.T) {
	// 复用 buildLiveFixture（usage_live 同源 fixture）：latest=lu0，
	// 1000 tok / 10s → tok_s=100.0；cache 36500/50000 → 73.0。
	dbPath := buildLiveFixture(t, true, true, 10000)
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(dbPath)).Handler())
	defer ts.Close()
	code, m := getJSON(t, ts.URL+"/api/statusbar/summary")
	if code != 200 {
		t.Fatalf("GET summary: code=%d", code)
	}
	want := map[string]float64{"tok_s": 100.0, "ttft_ms": 4520, "ctx_tokens": 50000, "cache_hit_pct": 51.7}
	for k, wv := range want {
		got, ok := m[k].(float64)
		if !ok {
			t.Fatalf("%s 应为数值，got %#v", k, m[k])
		}
		if got != wv {
			t.Fatalf("%s=%v, want %v", k, got, wv)
		}
	}
}

// TestStatusbarSummaryBySID 覆盖 summary 端点 sid 精确分支（2026-11-25 方案
// 一 T1）。fixture 无信号表（part/input_history）→三档恒=fallback 最新完成
// 行 lu0（sess_l：100.0/4520/50000/73.0）；sess_b 的 lb0 行（33.3/800/
// 10000/100.0）恒异于 fallback，用作「精确命中」的分辨信号。
func TestStatusbarSummaryBySID(t *testing.T) {
	dbPath := buildLiveFixture(t, true, true, 10000)
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(dbPath)).Handler())
	defer ts.Close()

	// fields 提取语义字段（剔除每次必然不同的 updated_at）；T4 起 turns/
	// requests 同入比对集（sid 精确分支非 null，回落分支恒 null）；T6 起
	// 会话起止时间同入（fixture session/turn_usage 均有列，两分支非 null）。
	fields := func(m map[string]any) map[string]any {
		return map[string]any{"ok": m["ok"], "tok_s": m["tok_s"], "ttft_ms": m["ttft_ms"],
			"ctx_tokens": m["ctx_tokens"], "cache_hit_pct": m["cache_hit_pct"],
			"turns": m["turns"], "requests": m["requests"],
			"session_started_at": m["session_started_at"], "last_turn_at": m["last_turn_at"]}
	}
	get := func(t *testing.T, query string) map[string]any {
		t.Helper()
		code, m := getJSON(t, ts.URL+"/api/statusbar/summary"+query)
		if code != 200 || m["ok"] != true {
			t.Fatalf("GET summary%q: code=%d m=%#v", query, code, m)
		}
		return fields(m)
	}
	eq := func(t *testing.T, got, want map[string]any, tag string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %#v, want %#v", tag, got, want)
		}
	}
	// T6 期望值（RFC3339 UTC 现算，时区无关）。
	rfc := func(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }
	// 回落（三档）分支 turns/requests 恒 null（sample 无 sid，T4 定案不硬造）；
	// cache_hit_pct=焦点会话累计（T5 口径：fixture 无信号表→焦点=sess_l，
	// sessionCacheHitAvg=Σ46500/Σ90001→51.7——含 lx1 干扰行 input=1，
	// 该 helper 既有口径 status='completed'∧input>0 不看 query_source）；
	// 会话起止=sess_l 同值（焦点恰为 sess_l）。
	fallback := map[string]any{"ok": true, "tok_s": 100.0, "ttft_ms": 4520.0,
		"ctx_tokens": 50000.0, "cache_hit_pct": 51.7, "turns": nil, "requests": nil,
		"session_started_at": rfc(1700000000000), "last_turn_at": rfc(1700000013000)}

	// ① 合法 sid 精确返回该会话值：sess_b→lb0（异于 fallback 即证精确）；
	// sess_l→lu0（与 fallback 数值同形，焦点恰好重合）。T4：sess_b→turn_usage
	// 1 行/model_usage 1 行；sess_l→3 行/6 行（lu0/lu1/li0 + 干扰 lx1/lx2/lx3
	// 全计入——COUNT(*) 全量口径不看 status）。T5：cache=会话累计，sess_b
	// 单行 9999/10000→100.0、sess_l 46500/90001→51.7（lb0 的 tok/ttft/ctx
	// 仍恒异于 fallback，精确性分辨信号不变）。T6：sess_b started/lastTurn=
	// 1700000001000/1700000015000；sess_l=1700000000000/1700000013000。
	eq(t, get(t, "?sid=sess_b"), map[string]any{"ok": true, "tok_s": 33.3,
		"ttft_ms": 800.0, "ctx_tokens": 10000.0, "cache_hit_pct": 100.0,
		"turns": 1.0, "requests": 1.0,
		"session_started_at": rfc(1700000001000), "last_turn_at": rfc(1700000015000)}, "sid=sess_b")
	eq(t, get(t, "?sid=sess_l"), map[string]any{"ok": true, "tok_s": 100.0,
		"ttft_ms": 4520.0, "ctx_tokens": 50000.0, "cache_hit_pct": 51.7,
		"turns": 3.0, "requests": 6.0,
		"session_started_at": rfc(1700000000000), "last_turn_at": rfc(1700000013000)}, "sid=sess_l")

	// ② 非法 sid 形态（符号/超长/带斜杠/空值）一律回落三档且 200。
	for _, bad := range []string{"draft!!", strings.Repeat("a", 256), "a/b", ""} {
		eq(t, get(t, "?sid="+bad), fallback, "bad sid="+bad)
	}

	// ③ sid=draft 只含字母=合法 sid 形态，但 model_usage 查无行→自然回落，
	// 与无参响应逐字段等价（updated_at 除外）。
	eq(t, get(t, "?sid=draft"), fallback, "sid=draft")
	eq(t, get(t, ""), fallback, "no sid")
	eq(t, get(t, "?sid=draft"), get(t, ""), "draft 等价无参")

	// ④ 合法形态但 model_usage 无该会话行→回落三档。
	eq(t, get(t, "?sid=sess_missing"), fallback, "sid=sess_missing")
}

func TestStatusbarConfigRoundTrip(t *testing.T) {
	tokFile := filepath.Join(t.TempDir(), "zb.token")
	if err := os.WriteFile(tokFile, []byte("tok123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPITok(t, seedStore(t), tokFile, WithZCodeDB("")).Handler())
	defer ts.Close()

	post := func(body, tok string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/statusbar/config", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("X-ZB-Token", tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("响应非 JSON %q: %v", string(raw), err)
		}
		return resp.StatusCode, m
	}

	// GET：缺失文件→默认值
	code, m := getJSON(t, ts.URL+"/api/statusbar/config")
	if code != 200 {
		t.Fatalf("GET config: code=%d", code)
	}
	cfg, _ := m["config"].(map[string]any)
	if cfg == nil || cfg["version"] != float64(1) || cfg["color"] != "" ||
		cfg["font_size"] != float64(16) || cfg["gap"] != float64(10) ||
		cfg["letter_spacing"] != float64(1) ||
		cfg["font_family"] != "Consolas, 'Cascadia Code', monospace" {
		t.Fatalf("默认配置不符（color 空串=自动跟随界面）: %#v", cfg)
	}

	// POST 合法值（部分键=全量替换：未提及键回默认）→ 复读一致
	// （18 与默认 16 相异，证明提及键真实生效而非撞默认）
	code, _ = post(`{"color":"#00ff00","font_size":18}`, "tok123")
	if code != 200 {
		t.Fatalf("POST 合法值: code=%d", code)
	}
	_, m = getJSON(t, ts.URL+"/api/statusbar/config")
	cfg, _ = m["config"].(map[string]any)
	if cfg["color"] != "#00ff00" || cfg["font_size"] != float64(18) ||
		cfg["gap"] != float64(10) || cfg["font_family"] != "Consolas, 'Cascadia Code', monospace" {
		t.Fatalf("全量替换语义不符（提及键生效+未提及键默认）: %#v", cfg)
	}

	// 空串=auto（继承宿主文字色）合法，显式写回自动档
	code, _ = post(`{"color":""}`, "tok123")
	if code != 200 {
		t.Fatalf("POST 空串 color: code=%d", code)
	}
	_, m = getJSON(t, ts.URL+"/api/statusbar/config")
	cfg, _ = m["config"].(map[string]any)
	if cfg["color"] != "" {
		t.Fatalf("空串 color 未落盘: %#v", cfg)
	}

	// rgb() 形态合法
	code, _ = post(`{"color":"rgba(255, 0, 0, 0.5)"}`, "tok123")
	if code != 200 {
		t.Fatalf("POST rgba: code=%d", code)
	}

	// 非法值→400 且旧值保持（rgba(255, 0, 0, 0.5)）
	for _, bad := range []string{
		`{"color":"red"}`,
		`{"nope":1}`,
		`{"font_size":99}`,
		`{"font_size":11.5}`,
		`{"gap":-1}`,
		`{"letter_spacing":11}`,
		`{"font_family":"` + strings.Repeat("字", 81) + `"}`,
	} {
		code, _ = post(bad, "tok123")
		if code != 400 {
			t.Fatalf("POST %s 期望 400，got %d", bad, code)
		}
	}
	_, m = getJSON(t, ts.URL+"/api/statusbar/config")
	cfg, _ = m["config"].(map[string]any)
	if cfg["color"] != "rgba(255, 0, 0, 0.5)" {
		t.Fatalf("400 后配置漂移: %#v", cfg)
	}

	// 错 token→401（本实例 tokenFile 已配置：缺头/不匹配都到不了 handler）
	code, _ = post(`{"color":"#123456"}`, "wrong")
	if code != 401 {
		t.Fatalf("错 token 期望 401，got %d", code)
	}

	// tokenFile 空=写接口 503 的既有语义：起无 tokenFile 的独立实例验证。
	tsNoTok := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB("")).Handler())
	defer tsNoTok.Close()
	req, err := http.NewRequest(http.MethodPost, tsNoTok.URL+"/api/statusbar/config",
		strings.NewReader(`{"color":"#123456"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Fatalf("tokenFile 空 期望 503，got %d", resp.StatusCode)
	}
}

func TestStatusbarStateStates(t *testing.T) {
	// state 端点 dataRoot=DataDir 父目录：store 开在 storeDir，备份/提权
	// 结果文件约定落 <storeDir 父>/statusbar/——Install 与端点同根。
	// 每子测试独立 storeDir/dataRoot：注入态测试的备份文件会残留在共享
	// 根里污染 clean 态的 backup_exists 判定（同 html 同 entry size）。
	setup := func(t *testing.T) string {
		t.Helper()
		storeDir := t.TempDir()
		return storeDir
	}

	t.Run("injected", func(t *testing.T) {
		storeDir := setup(t)
		dataRoot := filepath.Dir(storeDir)
		p := writeAsarFixture(t, statusbarFixtureHTML())
		ar, err := statusbar.Open(p)
		if err != nil {
			t.Fatalf("Open fixture: %v", err)
		}
		if _, err := statusbar.Install(ar, dataRoot, 7900); err != nil {
			t.Fatalf("Install: %v", err)
		}
		ts := httptest.NewServer(newTestAPI(t, newStoreIn(t, storeDir),
			WithZCodeDB(""), WithStatusbarAsar(p)).Handler())
		defer ts.Close()
		code, m := getJSON(t, ts.URL+"/api/statusbar/state")
		if code != 200 || m["ok"] != true {
			t.Fatalf("code=%d m=%#v", code, m)
		}
		if m["injected"] != true || m["state"] != "injected" ||
			m["writable"] != true || m["port"] != float64(7900) ||
			m["backup_exists"] != true || m["needs_reinstall"] != false ||
			m["asar"] != p {
			t.Fatalf("injected 态不符: %#v", m)
		}
	})

	t.Run("clean", func(t *testing.T) {
		storeDir := setup(t)
		p := writeAsarFixture(t, statusbarFixtureHTML())
		ts := httptest.NewServer(newTestAPI(t, newStoreIn(t, storeDir),
			WithZCodeDB(""), WithStatusbarAsar(p)).Handler())
		defer ts.Close()
		code, m := getJSON(t, ts.URL+"/api/statusbar/state")
		if code != 200 || m["ok"] != true {
			t.Fatalf("code=%d m=%#v", code, m)
		}
		if m["injected"] != false || m["state"] != "clean" ||
			m["backup_exists"] != false || m["needs_reinstall"] != false {
			t.Fatalf("clean 态不符: %#v", m)
		}
	})

	t.Run("inaccessible", func(t *testing.T) {
		storeDir := setup(t)
		p := filepath.Join(t.TempDir(), "missing.asar")
		ts := httptest.NewServer(newTestAPI(t, newStoreIn(t, storeDir),
			WithZCodeDB(""), WithStatusbarAsar(p)).Handler())
		defer ts.Close()
		code, m := getJSON(t, ts.URL+"/api/statusbar/state")
		if code != 200 || m["ok"] != true {
			t.Fatalf("fail-open 应回 200 ok:true，code=%d m=%#v", code, m)
		}
		if m["state"] != "inaccessible" || m["injected"] != false {
			t.Fatalf("inaccessible 态不符: %#v", m)
		}
	})
}

func TestStatusbarJS(t *testing.T) {
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB("")).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/statusbar/js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET js: code=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/javascript") {
		t.Fatalf("Content-Type=%q, want text/javascript", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "zb-statusbar") {
		t.Fatalf("js 正文缺 zb-statusbar 标记（前 %d 字节）", len(raw))
	}
	// 2026-11-25 场景兼容 v3：链式挂载（toolbar 并列→flow→兜底胶囊）+点击
	// 详情浮层的特征串必须在位（挂载策略回退检测——脚本回退旧单形态时此
	// 断言即红）。
	js := string(raw)
	for _, mark := range []string{
		"chat-composer-region",                // 锚点选择器
		"[data-composer-leading-content]",     // toolbar 并列首选挂点（插件槽）
		"position:static;display:flex",        // FLOW_CSS 流内次选底座特征
		"position:fixed;left:12px;bottom:4px", // 兜底胶囊定位段
		"cfg.color || ''",                     // color 空串=自动（继承宿主色）
		"zb-statusbar-pop",                    // 点击详情浮层
	} {
		if !strings.Contains(js, mark) {
			t.Fatalf("js 正文缺 v3 挂载标记 %q", mark)
		}
	}
}

func TestStatusbarPage(t *testing.T) {
	// M3 设置页：/statusbar 路由可达+关键中文标记（servePageWithToken 注入
	// 链与 usage/projects 同构已有覆盖；JS 行为浏览器外不测）。
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB("")).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/statusbar")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /statusbar: code=%d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, mark := range []string{"状态条", "安装状态", `data-page="statusbar"`} {
		if !strings.Contains(body, mark) {
			t.Fatalf("页面缺标记 %q", mark)
		}
	}
}
