package ops

// pricing_refresh_test.go：integrate 6c 价格刷新矩阵（零真实环境——
// fake HTTP server + 内嵌真实页面形态样本）：禁用跳过/解析三价/同名
// 首档/免费=0/写盘段语义（From=当日+旧段保留+同日幂等）/USD 手编表
// 跳过/空页面 fail-open 警告。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/pricing"
)

// pricingSampleHTML 是官方价格页价格表的形态样本（2026-09-20 实抓
// docs.bigmodel.cn 结构保真裁剪：th 列序+GLM-4.7 多档同名行+免费文本）。
const pricingSampleHTML = `<table><thead><tr>
<th>模型</th><th>上下文长度</th><th>输入（元/百万 Tokens）</th><th>输出（元/百万 Tokens）</th>
<th>缓存存储（元/百万 Tokens/小时）</th><th>缓存命中（元/百万 Tokens）</th><th>输入模态</th>
</tr></thead><tbody>
<tr><td>GLM-5.3</td><td data-numeric="true">1M</td><td data-numeric="true">8</td><td data-numeric="true">28</td><td>限时免费</td><td data-numeric="true">2</td><td>文本</td></tr>
<tr><td>GLM-5.3-Flash</td><td data-numeric="true">1M</td><td data-numeric="true">0.8</td><td data-numeric="true">2.8</td><td>限时免费</td><td data-numeric="true">0.23</td><td>图片、视频、文件、文本</td></tr>
<tr><td>GLM-4.7</td><td>输入 [0, 32K)，输出 [0, 0.2K)</td><td data-numeric="true">2</td><td data-numeric="true">8</td><td>限时免费</td><td data-numeric="true">0.4</td><td>文本</td></tr>
<tr><td>GLM-4.7</td><td>输入 [32K, 200K)</td><td data-numeric="true">4</td><td data-numeric="true">16</td><td>限时免费</td><td data-numeric="true">0.8</td><td>文本</td></tr>
<tr><td>GLM-4.7-Flash</td><td data-numeric="true">200K</td><td>免费</td><td>免费</td><td>限时免费</td><td>免费</td><td>文本</td></tr>
<tr><td>GLM-4.7-FlashX</td><td data-numeric="true">200K</td><td data-numeric="true">0.5</td><td data-numeric="true">3</td><td>限时免费</td><td data-numeric="true">0.1</td><td>文本</td></tr>
</tbody></table>`

// newPricingRunner 构造带 dataDir 的 Runner（IndexDB 指向临时 zkb 目录
// 下的库路径——refreshPricing 只用其所在目录，不需要真库文件）。
func newPricingRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	root := t.TempDir()
	dirs := NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	zkb := filepath.Join(root, "zkbdata")
	if err := os.MkdirAll(zkb, 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(dirs, "")
	r.IndexDB = filepath.Join(zkb, "zkb-index.db")
	return r, zkb
}

func TestParsePricingHTML(t *testing.T) {
	got, bad := parsePricingHTML(pricingSampleHTML)
	if len(bad) != 0 {
		t.Fatalf("正常样本不应有格式异常模型: %v", bad)
	}
	want := map[string]priceTriple{
		"GLM-5.3":        {8, 28, 2},
		"GLM-5.3-Flash":  {0.8, 2.8, 0.23},
		"GLM-4.7":        {2, 8, 0.4}, // 同名多档取首见（首档）
		"GLM-4.7-Flash":  {0, 0, 0},   // 免费文本 → 0
		"GLM-4.7-FlashX": {0.5, 3, 0.1},
	}
	if len(got) != len(want) {
		t.Fatalf("解析出 %d 模型期望 %d: %+v", len(got), len(want), got)
	}
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("缺模型 %s", name)
			continue
		}
		if g != w {
			t.Errorf("%s=%+v 期望 %+v", name, g, w)
		}
	}
	// 空页面/无价格表页 → 0 模型（调用方 fail-open 警告）。
	if n, bad := parsePricingHTML("<html>404 not found</html>"); len(n) != 0 || len(bad) != 0 {
		t.Errorf("无价格表应 0 模型 0 异常, got %d %v", len(n), bad)
	}
}

// pricingAnomalyHTML 是含非数字价格单元格的页面形态样本（P1-2）：页面
// 改版出现「按需协商」「¥8」「—」类文案时，付费模型不得被静默按 0 价
// 写盘——须跳过并列入异常名单；「免费」是合法零价映射，不入名单。
const pricingAnomalyHTML = `<table><thead><tr>
<th>模型</th><th>输入（元/百万 Tokens）</th><th>输出（元/百万 Tokens）</th>
<th>缓存存储（元/百万 Tokens/小时）</th><th>缓存命中（元/百万 Tokens）</th>
</tr></thead><tbody>
<tr><td>GLM-9.9</td><td>按需协商</td><td>8</td><td>限时免费</td><td>2</td></tr>
<tr><td>GLM-9.8</td><td>¥8</td><td>—</td><td>限时免费</td><td>2</td></tr>
<tr><td>GLM-9.7</td><td>免费</td><td>免费</td><td>限时免费</td><td>免费</td></tr>
<tr><td>GLM-9.8</td><td>6</td><td>7</td><td>限时免费</td><td>1</td></tr>
</tbody></table>`

func TestParsePricingHTMLAnomaly(t *testing.T) {
	got, bad := parsePricingHTML(pricingAnomalyHTML)
	// 非数字价格：跳过 + 入异常名单（GLM-9.8 同名第二行合法也不翻案）。
	if _, ok := got["GLM-9.9"]; ok {
		t.Error("「按需协商」模型不应入价表（防 0 价写盘）")
	}
	if _, ok := got["GLM-9.8"]; ok {
		t.Error("「¥8/—」模型不应入价表（首见异常后同名合法行不翻案）")
	}
	if len(bad) != 2 || !containsStr(bad, "GLM-9.9") || !containsStr(bad, "GLM-9.8") {
		t.Fatalf("异常名单应 [GLM-9.8 GLM-9.9], got %v", bad)
	}
	// 免费文案=合法零价：入表不入名单（与异常可区分）。
	if g, ok := got["GLM-9.7"]; !ok || g != (priceTriple{0, 0, 0}) {
		t.Fatalf("免费模型应合法 0 价: %+v", g)
	}
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func TestRefreshPricingDisabled(t *testing.T) {
	r, zkb := newPricingRunner(t)
	empty := ""
	cfg := Config{PricingSource: &empty} // 显式禁用
	if note := r.refreshPricing(cfg, time.Now()); note != "" {
		t.Fatalf("禁用应无 note: %q", note)
	}
	if _, err := os.Stat(filepath.Join(zkb, "pricing.json")); !os.IsNotExist(err) {
		t.Error("禁用时不应写盘")
	}
}

func TestRefreshPricingFullChain(t *testing.T) {
	r, zkb := newPricingRunner(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, pricingSampleHTML)
	}))
	t.Cleanup(ts.Close)
	src := ts.URL
	cfg := Config{PricingSource: &src}
	now := time.Date(2026, 9, 20, 21, 0, 0, 0, time.Local)

	// 首跑：缺省表（CNY）与页面同价（GLM-5.3-FlashX 仅缺省表有，保留；
	// GLM-4.7-FlashX 同价 0.5/3/0.1）→ 无变化不写盘不记 note。
	note := r.refreshPricing(cfg, now)
	if note != "" {
		t.Fatalf("缺省表同价首跑应无 note: %q", note)
	}
	if _, err := os.Stat(filepath.Join(zkb, "pricing.json")); !os.IsNotExist(err) {
		t.Fatal("无变化不应写盘")
	}

	// 换页面：GLM-5.3 涨价到 10 → 写盘+新段 From=当日。
	changed := strings.Replace(pricingSampleHTML,
		`<td data-numeric="true">8</td><td data-numeric="true">28</td>`,
		`<td data-numeric="true">10</td><td data-numeric="true">28</td>`, 1)
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, changed)
	}))
	t.Cleanup(ts2.Close)
	src2 := ts2.URL
	cfg2 := Config{PricingSource: &src2}
	note = r.refreshPricing(cfg2, now)
	if !strings.Contains(note, "价格表更新") {
		t.Fatalf("应记更新 note: %q", note)
	}
	p := pricing.LoadPricing(zkb)
	if p.Currency != pricing.CurrencyCNY {
		t.Fatalf("写盘表 currency=%q 应 CNY", p.Currency)
	}
	segs := p.Models["GLM-5.3"]
	if len(segs) != 2 {
		t.Fatalf("GLM-5.3 应两段（恒生效旧段+当日新段）: %+v", segs)
	}
	if segs[1].From != "2026-09-20" || segs[1].In != 10 {
		t.Errorf("新段应 From=2026-09-20 in=10: %+v", segs[1])
	}
	// 旧段保留：PickPrice 历史日仍用旧价。
	if eff, _ := pricing.PickPrice(segs, "2026-01-01"); eff.In != 8 {
		t.Errorf("历史日应回放旧价 8: %+v", eff)
	}
	if eff, _ := pricing.PickPrice(segs, "2026-09-20"); eff.In != 10 {
		t.Errorf("当日应用新价 10: %+v", eff)
	}

	// 同日重跑（幂等）：当日段已与页面一致 → 无变化（note 空）且不追加段。
	if note = r.refreshPricing(cfg2, now); note != "" {
		t.Fatalf("幂等重跑应无 note（当日段已一致）: %q", note)
	}
	p = pricing.LoadPricing(zkb)
	if len(p.Models["GLM-5.3"]) != 2 {
		t.Fatalf("同日重跑不应追加段: %+v", p.Models["GLM-5.3"])
	}
}

func TestRefreshPricingUSDManualSkip(t *testing.T) {
	r, zkb := newPricingRunner(t)
	// 旧 USD 手编表：自动刷新不碰（用户权威）。
	if err := os.WriteFile(filepath.Join(zkb, "pricing.json"),
		[]byte(`{"models":{"m":{"in":1,"out":2,"cache_read":0.5,"unit":"USD/M"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, pricingSampleHTML)
	}))
	t.Cleanup(ts.Close)
	src := ts.URL
	note := r.refreshPricing(Config{PricingSource: &src}, time.Now())
	if !strings.Contains(note, "跳过") || !strings.Contains(note, "USD") {
		t.Fatalf("USD 手编表应跳过: %q", note)
	}
}

func TestRefreshPricingFailOpen(t *testing.T) {
	r, _ := newPricingRunner(t)
	// 空页面：0 模型警告（不写盘不 error）。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "<html></html>")
	}))
	t.Cleanup(ts.Close)
	src := ts.URL
	note := r.refreshPricing(Config{PricingSource: &src}, time.Now())
	if !strings.Contains(note, "不阻断") {
		t.Fatalf("解析失败应 fail-open 警告: %q", note)
	}
	// 网络错（端口无服务）：同样 fail-open。
	dead := "http://127.0.0.1:1"
	if note = r.refreshPricing(Config{PricingSource: &dead}, time.Now()); !strings.Contains(note, "不阻断") {
		t.Fatalf("网络错应 fail-open 警告: %q", note)
	}
}

// TestRefreshPricingAnomalySkip（P1-2）：页面出现非数字价格（按需协商）
// 时该模型跳过不入本次更新段（绝不 0 价写盘）、note 报「N 模型（M 个
// 格式异常跳过：…）」；同页合法变价模型照常更新。
func TestRefreshPricingAnomalySkip(t *testing.T) {
	r, zkb := newPricingRunner(t)
	// GLM-5.3 输入价改「按需协商」（异常）；GLM-5.3-Flash 输入 0.8→1.2
	// （合法变价）。
	page := strings.Replace(pricingSampleHTML,
		`<td data-numeric="true">8</td><td data-numeric="true">28</td>`,
		`<td>按需协商</td><td data-numeric="true">28</td>`, 1)
	page = strings.Replace(page,
		`<td data-numeric="true">0.8</td>`,
		`<td data-numeric="true">1.2</td>`, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, page)
	}))
	t.Cleanup(ts.Close)
	src := ts.URL
	now := time.Date(2026, 9, 20, 21, 0, 0, 0, time.Local)
	note := r.refreshPricing(Config{PricingSource: &src}, now)
	if !strings.Contains(note, "价格表更新: 1 个模型") {
		t.Fatalf("合法变价模型应照常更新: %q", note)
	}
	if !strings.Contains(note, "1 个模型价格格式异常跳过(不阻断): GLM-5.3") {
		t.Fatalf("note 应报格式异常跳过名单: %q", note)
	}
	p := pricing.LoadPricing(zkb)
	// 异常模型不被 0 价写盘：GLM-5.3 保持缺省单段 8/28/2。
	if segs := p.Models["GLM-5.3"]; len(segs) != 1 || segs[0].In != 8 || segs[0].Out != 28 {
		t.Fatalf("格式异常模型不得入本次更新段: %+v", segs)
	}
	// 合法变价模型：新段 From=当日 in=1.2。
	if segs := p.Models["GLM-5.3-Flash"]; len(segs) != 2 ||
		segs[1].From != "2026-09-20" || segs[1].In != 1.2 {
		t.Fatalf("合法变价应落当日新段: %+v", segs)
	}
}

// TestRefreshPricingDisorderedSameDay（P2-1）：乱序手编表（当日段不在
// 末位）同日重跑幂等——任意段 From==today 即原地更新，绝不重复追加。
func TestRefreshPricingDisorderedSameDay(t *testing.T) {
	r, zkb := newPricingRunner(t)
	// 当日段在前、旧段在后（乱序）；页面 GLM-5.3 输入价 8→10。
	if err := os.WriteFile(filepath.Join(zkb, "pricing.json"),
		[]byte(`{"currency":"CNY","models":{"GLM-5.3":[`+
			`{"from":"2026-09-20","in":8,"out":28,"cache_read":2,"unit":"CNY/M"},`+
			`{"from":"2026-01-01","in":4,"out":14,"cache_read":0.8,"unit":"CNY/M"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	page := strings.Replace(pricingSampleHTML,
		`<td data-numeric="true">8</td><td data-numeric="true">28</td>`,
		`<td data-numeric="true">10</td><td data-numeric="true">28</td>`, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, page)
	}))
	t.Cleanup(ts.Close)
	src := ts.URL
	now := time.Date(2026, 9, 20, 21, 0, 0, 0, time.Local)
	if note := r.refreshPricing(Config{PricingSource: &src}, now); !strings.Contains(note, "价格表更新") {
		t.Fatalf("应记更新 note: %q", note)
	}
	p := pricing.LoadPricing(zkb)
	segs := p.Models["GLM-5.3"]
	if len(segs) != 2 {
		t.Fatalf("乱序表当日段应原地更新而非追加（仍 2 段）: %+v", segs)
	}
	if segs[0].From != "2026-09-20" || segs[0].In != 10 {
		t.Fatalf("当日段应更新为 in=10: %+v", segs[0])
	}
	if segs[1].From != "2026-01-01" || segs[1].In != 4 {
		t.Fatalf("旧段应原样保留: %+v", segs[1])
	}
}

// guardRoundTripper 计数并拒绝一切请求（守卫测试专用：传输层可见的
// 外呼计数，连接都不建立——离线环境不挂 60s）。
type guardRoundTripper struct{ n *int }

func (g guardRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	*g.n++
	return nil, fmt.Errorf("守卫：测试禁止真实外呼")
}

// TestRunnerFixtureNoExternalPricingCall（P0-2 守卫）：默认 fixture
// （readyRunner 种下的配置）必须显式禁用价格刷新——否则 go test 的
// integrate 成功链会真抓官方价格页（日志实锤「价格表更新: 26 个模型」，
// 违反零真实环境红线+离线 60s 挂起）。注入计数客户端从传输层断言：
// 整条 Run 链 0 次外呼 + note 无价格痕迹 + 不落 pricing.json。
func TestRunnerFixtureNoExternalPricingCall(t *testing.T) {
	r, dirs, _, _ := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	readyRunner(t, r, dirs)
	calls := 0
	old := pricingHTTPClient
	pricingHTTPClient = &http.Client{Transport: guardRoundTripper{&calls}}
	t.Cleanup(func() { pricingHTTPClient = old })
	rec := r.Run(context.Background(), TaskIntegrate, true)
	if rec.Status != "success" {
		t.Fatalf("应 success: %+v", rec)
	}
	if calls != 0 {
		t.Fatalf("默认 fixture 触发 %d 次价格页外呼（readyRunner 须显式禁用 pricing_source）", calls)
	}
	if strings.Contains(rec.Note, "价格") {
		t.Fatalf("note 含价格刷新痕迹（外呼或配置缺口）: %q", rec.Note)
	}
	if dataDir := filepath.Dir(r.IndexDB); dataDir != "" {
		if _, err := os.Stat(filepath.Join(dataDir, "pricing.json")); !os.IsNotExist(err) {
			t.Fatal("禁用状态下不应落 pricing.json")
		}
	}
}

// TestFetchPricingTimeout：抓取超时受 60s 硬顶约束（用阻塞 server 不可
// 行——60s 太长；此处仅验证 ctx 取消传播形态，用已取消 ctx 断言快速失败）。
func TestFetchPricingTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立即取消：请求应即刻失败而非发出
	if _, _, err := fetchPricingPage(ctx, "http://127.0.0.1:1"); err == nil {
		t.Fatal("已取消 ctx 应快速失败")
	}
}

// TestPricingSourceRoundTrip：指针字段的三态语义经 SaveConfig/LoadConfig
// 往返不丢——nil（缺省）、空串（显式禁用）、自定义 URL。空串禁用若被
// omitempty 吞掉，用户禁用会在下次 UI 保存配置后静默复活（fail-open
// 变 fail-never，故钉死）。
func TestPricingSourceRoundTrip(t *testing.T) {
	root := t.TempDir()
	dirs := NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	src := "https://example.test/pricing"
	for name, ps := range map[string]*string{
		"显式禁用": ptrTo(""),
		"自定义源": ptrTo(src),
	} {
		cfg := DefaultConfig()
		cfg.PricingSource = ps
		if err := SaveConfig(dirs, cfg); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig(dirs)
		if err != nil {
			t.Fatal(err)
		}
		if got.PricingSource == nil || *got.PricingSource != *ps {
			t.Errorf("%s 往返丢失: got %+v want %v", name, got.PricingSource, *ps)
		}
	}
	// 缺省三态的运行时解析：nil → 官方 URL；显式空串 → 禁用。
	fresh := DefaultConfig()
	if fresh.PricingSource != nil {
		t.Fatal("DefaultConfig 不应预填 PricingSource")
	}
	if s := fresh.pricingSource(); s != DefaultPricingSource {
		t.Errorf("nil 应回落官方 URL, got %q", s)
	}
	empty := ""
	if s := (&Config{PricingSource: &empty}).pricingSource(); s != "" {
		t.Errorf("显式空串应禁用(空串), got %q", s)
	}
}

func ptrTo(s string) *string { return &s }
