package pricing

// pricing_test.go 覆盖成本估算（v14 迁出 httpapi 后的包级测试）：
//   - 缺省国区 CNY 表/pricing.json 覆盖（单对象|数组两形态）/未知模型
//     计 0 披露 unpriced_models；
//   - 双计修复双例（全缓存行 cr=in 成本=cr×pcr+out×po；混合行手算对照）
//     与旧 USD 手编文件兼容（无 currency/from → ×RATE 原行为）；
//   - 日期段选择（早于全部 from 回退最早段；多段选 from≤date 最新）；
//   - 货币双轨（CNY 直累禁乘 RATE / USD 分支乘 RATE）。

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"zb/internal/store"
)

// approx 断言近似相等（浮点乘加链，1e-9 内视同）。
func approx(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s=%v 期望 %v", name, got, want)
	}
}

func TestLoadPricing(t *testing.T) {
	dir := t.TempDir()

	// 缺省表：无 pricing.json → 国区 CNY 价（v14 换表）。
	p := LoadPricing(dir)
	want := map[string][3]float64{
		"GLM-5.3":        {8, 28, 2},
		"GLM-5.3-Flash":  {0.8, 2.8, 0.23},
		"GLM-5.3-FlashX": {2, 7, 0.57},
		"GLM-4.7":        {2, 8, 0.4},
		"GLM-4.7-Flash":  {0, 0, 0},
		"GLM-4.7-FlashX": {0.5, 3, 0.1},
	}
	if len(p.Models) != len(want) {
		t.Fatalf("缺省表应 %d 模型, got %d: %v", len(want), len(p.Models), p.Models)
	}
	for name, w := range want {
		segs, ok := p.Models[name]
		if !ok || len(segs) != 1 {
			t.Fatalf("缺省 %s 应单段: %+v", name, segs)
		}
		if segs[0].In != w[0] || segs[0].Out != w[1] || segs[0].CacheRead != w[2] {
			t.Errorf("缺省 %s 价异常: %+v 期望 %v", name, segs[0], w)
		}
	}
	if p.Currency != CurrencyCNY {
		t.Errorf("缺省表 Currency=%q 应 CNY", p.Currency)
	}
	if p.CNYRate != 7.2 {
		t.Errorf("缺省 CNYRate=%v 应 7.2", p.CNYRate)
	}

	// 整体覆盖（旧单对象形态，无 currency/from）：models 被整体替换、
	// currency 缺省归一 USD（向后兼容）、CNY_RATE 缺字段回落 7.2。
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"USD_REF_NOTE":"自编","models":{"glm-5.3":{"in":2,"out":8,"cache_read":0.4,"unit":"USD/M"}}}`),
		0o644); err != nil {
		t.Fatal(err)
	}
	p = LoadPricing(dir)
	if len(p.Models) != 1 {
		t.Fatalf("覆盖后应仅 1 模型（整体覆盖语义）, got %d", len(p.Models))
	}
	if p.Currency != CurrencyUSD {
		t.Errorf("无 currency 字段应归一 USD, got %q", p.Currency)
	}
	if p.CNYRate != 7.2 {
		t.Errorf("手编缺 CNY_RATE 应回落 7.2, got %v", p.CNYRate)
	}
	if segs := p.Models["glm-5.3"]; len(segs) != 1 || segs[0].In != 2 ||
		segs[0].Out != 8 || segs[0].From != "" {
		t.Errorf("单对象形态应解析为无 From 单段: %+v", segs)
	}
	if _, ok := p.Models["GLM-5.3"]; ok {
		t.Error("整体覆盖不应保留缺省键")
	}

	// 数组形态（v14 分段）：兼容解析且段序保留。
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"currency":"CNY","models":{"m":[{"from":"2026-01-01","in":1,"out":2,"cache_read":0.1},{"from":"2026-06-01","in":8,"out":28,"cache_read":2}]}}`),
		0o644); err != nil {
		t.Fatal(err)
	}
	if p = LoadPricing(dir); len(p.Models["m"]) != 2 || p.Models["m"][1].From != "2026-06-01" {
		t.Errorf("数组形态解析异常: %+v", p.Models["m"])
	}

	// 值形态非法（字符串）：解析失败回缺省表（fail-open）。
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"models":{"m":"bad"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if p = LoadPricing(dir); len(p.Models) != len(want) {
		t.Errorf("非法值形态应回缺省表, got %d 模型", len(p.Models))
	}

	// 坏 JSON / models 空：fail-open 回缺省表。
	for _, body := range []string{`{not json`, `{"models":{}}`} {
		if err := os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if p = LoadPricing(dir); len(p.Models) != len(want) {
			t.Errorf("%q 应回缺省表（%d 模型）, got %d", body, len(want), len(p.Models))
		}
	}
}

// TestComputeCostDoubleCountFix：v14 双计修复双例（CNY 表控制变量，
// 价格 {in:8, out:28, cr:2}）——旧公式对 in 全量乘输入价又对 cr 乘缓存
// 价（例 1 旧值 24、例 2 旧值 48），新公式按 (in−cr) 真实增量（领域
// 致命项 1 回归钉子：防公式回退）。
func TestComputeCostDoubleCountFix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"currency":"CNY","models":{"m":{"in":8,"out":28,"cache_read":2}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// 例 1 全缓存行（cr=in）：真实增量 0，成本=cr×pcr+out×po。
	snaps := []store.UsageRow{{
		Date: "2026-09-20", SessionID: "a", AgentKind: "main", Model: "m",
		TokIn: 1_000_000, TokOut: 500_000, CacheRead: 1_000_000,
	}}
	cost := ComputeCost(dir, snaps, []string{"2026-09-20"})
	// (0×8 + 0.5M×28 + 1M×2)/1e6 = 14+2 = 16（旧公式 8+14+2=24）。
	approx(t, "全缓存行 cny", cost.Days[0].CNY, 16)
	approx(t, "全缓存行 window_cny", cost.WindowCNY, 16)
	if cost.Days[0].USD != 0 {
		t.Errorf("CNY 表下 usd 应 0, got %v", cost.Days[0].USD)
	}

	// 例 2 混合行手算对照：in=3M cr=1M out=0.5M →
	// (2M×8 + 0.5M×28 + 1M×2)/1e6 = 16+14+2 = 32（旧公式 24+14+2=40）。
	snaps[0].TokIn = 3_000_000
	cost = ComputeCost(dir, snaps, []string{"2026-09-20"})
	approx(t, "混合行 cny", cost.Days[0].CNY, 32)
}

// TestLegacyUSDCompat：v14 前旧 USD 手编文件（无 currency/from 字段）
// 原行为不变——×RATE 折算、currency 归一 USD（约束红线 1）。
func TestLegacyUSDCompat(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"CNY_RATE":7.2,"models":{"m":{"in":8,"out":28,"cache_read":2,"unit":"USD/M"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	snaps := []store.UsageRow{{
		Date: "2026-09-20", SessionID: "a", AgentKind: "main", Model: "m",
		TokIn: 1_000_000, TokOut: 500_000, CacheRead: 1_000_000,
	}}
	cost := ComputeCost(dir, snaps, []string{"2026-09-20"})
	if cost.Currency != CurrencyUSD {
		t.Fatalf("旧文件 currency=%q 应归一 USD", cost.Currency)
	}
	// 新公式 usd=16（修复双计），cny=usd×7.2 一次乘（v11 契约不变）。
	approx(t, "旧 USD 文件 window_usd", cost.WindowUSD, 16)
	approx(t, "旧 USD 文件 window_cny", cost.WindowCNY, 16*7.2)
	approx(t, "旧 USD 文件 days[0].cny", cost.Days[0].CNY, 16*7.2)
	if cost.CNYRate != 7.2 {
		t.Errorf("cny_rate=%v 应 7.2", cost.CNYRate)
	}
}

// TestSegmentSelection：日期段选择（领域致命项 2 定案：早于全部 from
// 回退最早段；多段取 from≤date 最新段）。
func TestSegmentSelection(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"currency":"CNY","models":{"m":[`+
			`{"from":"2026-01-01","in":1,"out":1,"cache_read":0},`+
			`{"from":"2026-06-01","in":8,"out":8,"cache_read":0}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	row := func(date string) store.UsageRow {
		return store.UsageRow{Date: date, SessionID: "a", AgentKind: "main",
			Model: "m", TokIn: 1_000_000, TokOut: 0, CacheRead: 0}
	}
	snaps := []store.UsageRow{
		row("2025-12-31"), // 早于全部 from → 回退最早段（in=1）
		row("2026-03-01"), // 两段之间 → 2026-01-01 段（in=1）
		row("2026-07-01"), // 两段之后 → 2026-06-01 段（in=8）
	}
	cost := ComputeCost(dir, snaps, []string{"2025-12-31", "2026-03-01", "2026-07-01"})
	approx(t, "回退最早段（2025-12-31）", cost.Days[0].CNY, 1)
	approx(t, "段间选旧段（2026-03-01）", cost.Days[1].CNY, 1)
	approx(t, "选最新段（2026-07-01）", cost.Days[2].CNY, 8)
}

// TestCurrencyDualTrack：货币双轨（领域致命项 6 测试矩阵两币各一例，
// CNY_RATE=8 陷阱值——CNY 表误乘即 8 倍炸、USD 表漏乘即 cny==usd）。
func TestCurrencyDualTrack(t *testing.T) {
	snaps := []store.UsageRow{{
		Date: "2026-09-20", SessionID: "a", AgentKind: "main", Model: "m",
		TokIn: 1_000_000, TokOut: 1_000_000, CacheRead: 0,
	}}
	dir := t.TempDir()

	// CNY 表：直累 2 元，禁乘 RATE（×8 陷阱=16）。
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"currency":"CNY","CNY_RATE":8,"models":{"m":{"in":1,"out":1,"cache_read":0}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cost := ComputeCost(dir, snaps, []string{"2026-09-20"})
	if cost.Currency != CurrencyCNY {
		t.Fatalf("currency=%q 应 CNY", cost.Currency)
	}
	approx(t, "CNY 直累 window_cny", cost.WindowCNY, 2)
	approx(t, "CNY 表 usd 恒 0", cost.WindowUSD, 0)

	// USD 表：usd=2、cny=usd×8（原样 ×RATE）。
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"CNY_RATE":8,"models":{"m":{"in":1,"out":1,"cache_read":0,"unit":"USD/M"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cost = ComputeCost(dir, snaps, []string{"2026-09-20"})
	if cost.Currency != CurrencyUSD {
		t.Fatalf("currency=%q 应 USD", cost.Currency)
	}
	approx(t, "USD window_usd", cost.WindowUSD, 2)
	approx(t, "USD window_cny=usd×rate", cost.WindowCNY, 16)
}

// TestComputeCostDefaultCNY：缺省国区表聚合（Σtokens 一次乘+骨架对齐+
// unpriced 披露+JSON 契约字段），迁移自 httpapi 并按 v14 语义改写。
func TestComputeCostDefaultCNY(t *testing.T) {
	dir := t.TempDir() // 无 pricing.json → 缺省 CNY 表
	snaps := []store.UsageRow{
		// 06-01 两条同模型 GLM-5.3（跨行聚合后一次乘）：
		// Σin=2M Σout=1M Σcr=1M
		{Date: "2025-06-01", SessionID: "a", AgentKind: "main", Model: "GLM-5.3",
			TokIn: 1_500_000, TokOut: 600_000, CacheRead: 700_000},
		{Date: "2025-06-01", SessionID: "b", AgentKind: "main", Model: "GLM-5.3",
			TokIn: 500_000, TokOut: 400_000, CacheRead: 300_000},
		// 06-02 一条 Flash + 一条未知模型（计 0、入 unpriced）。
		{Date: "2025-06-02", SessionID: "c", AgentKind: "main", Model: "GLM-5.3-Flash",
			TokIn: 1_000_000, TokOut: 500_000, CacheRead: 200_000},
		{Date: "2025-06-02", SessionID: "d", AgentKind: "main", Model: "x-unknown",
			TokIn: 999_999, TokOut: 1, CacheRead: 0},
	}
	cost := ComputeCost(dir, snaps, []string{"2025-05-31", "2025-06-01", "2025-06-02"})
	if len(cost.Days) != 3 || cost.Days[0].Date != "2025-05-31" || cost.Days[0].CNY != 0 {
		t.Fatalf("cost.days 应与窗口骨架对齐: %+v", cost.Days)
	}
	// 06-01：((2M−1M)×8 + 1M×28 + 1M×2)/1e6 = 8+28+2 = 38。
	approx(t, "06-01 cny", cost.Days[1].CNY, 38)
	// 06-02：((1M−0.2M)×0.8 + 0.5M×2.8 + 0.2M×0.23)/1e6 = 0.64+1.4+0.046。
	approx(t, "06-02 cny", cost.Days[2].CNY, 2.086)
	approx(t, "window_cny", cost.WindowCNY, 40.086)
	if cost.WindowUSD != 0 || cost.Days[1].USD != 0 {
		t.Errorf("CNY 表下 usd 恒 0: %+v", cost.Days)
	}
	if cost.Currency != CurrencyCNY {
		t.Errorf("currency=%q 应 CNY", cost.Currency)
	}
	if cost.Priced {
		t.Error("含未知模型 priced 应 false")
	}
	if len(cost.UnpricedModels) != 1 || cost.UnpricedModels[0] != "x-unknown" {
		t.Errorf("unpriced_models=%v 期望 [x-unknown]", cost.UnpricedModels)
	}

	// 整体覆盖为 USD 表：仅 x-unknown 有价（GLM 系 unpriced）。
	// x-unknown：((999999−0)×1 + 1×1)/1e6 = 1.0 USD。
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"models":{"x-unknown":{"in":1,"out":1,"cache_read":0,"unit":"USD/M"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cost = ComputeCost(dir, snaps, []string{"2025-06-01", "2025-06-02"})
	approx(t, "覆盖后 window_usd（仅 x-unknown 有价）", cost.WindowUSD, 1.0)
	if cost.Priced {
		t.Error("GLM 系无价（被整体覆盖替换）priced 应 false")
	}
	if len(cost.UnpricedModels) != 2 || cost.UnpricedModels[0] != "GLM-5.3" {
		t.Errorf("unpriced_models=%v 期望排序后 [GLM-5.3 GLM-5.3-Flash]", cost.UnpricedModels)
	}
	empty := ComputeCost(dir, nil, []string{"2025-06-01"})
	if empty.WindowUSD != 0 || !empty.Priced || len(empty.UnpricedModels) != 0 {
		t.Errorf("空窗口 cost 异常: %+v", empty)
	}
}

// TestClampDirtyCR：cr>in 脏数据 clamp 增量 0（防御负成本——口径不变量
// 下不可达，但 fixture/迁移数据可能违背）。
func TestClampDirtyCR(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"currency":"CNY","models":{"m":{"in":8,"out":0,"cache_read":2}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cost := ComputeCost(dir, []store.UsageRow{{
		Date: "2026-09-20", SessionID: "a", AgentKind: "main", Model: "m",
		TokIn: 1_000, TokOut: 0, CacheRead: 5_000,
	}}, []string{"2026-09-20"})
	// clamp 后增量 0：0×8 + 5K×2/1e6 = 0.01（不 clamp 则 (1K−5K)×8 负贡献）。
	approx(t, "脏数据 clamp cny", cost.Days[0].CNY, 0.01)
}

// TestDoubleCountInequality：双计红线不等式（tester 补强）——同数据程序化
// 计算旧公式值对照：cr>0 行新公式必须严格小于旧公式（旧式对 in 全量乘
// 输入价又对 cr 乘缓存价）；cr=0 无缓存行两式恒等（修复不误伤）。与
// TestComputeCostDoubleCountFix 的点值对照互补，红线不等式自文档化。
func TestDoubleCountInequality(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"currency":"CNY","models":{"m":{"in":8,"out":28,"cache_read":2}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	pin, pout, pcr := 8.0, 28.0, 2.0
	cases := []struct {
		name        string
		in, out, cr int64
	}{
		{"全缓存行 cr=in", 2_000_000, 500_000, 2_000_000},
		{"半缓存行", 2_000_000, 500_000, 1_000_000},
		{"浅缓存行 cr=in/100", 2_000_000, 500_000, 20_000},
		{"无缓存行 cr=0", 2_000_000, 500_000, 0},
	}
	for _, c := range cases {
		snaps := []store.UsageRow{{Date: "2026-09-20", SessionID: "a", AgentKind: "main",
			Model: "m", TokIn: c.in, TokOut: c.out, CacheRead: c.cr}}
		cost := ComputeCost(dir, snaps, []string{"2026-09-20"})
		newV := cost.Days[0].CNY
		oldV := (float64(c.in)*pin + float64(c.out)*pout + float64(c.cr)*pcr) / 1e6
		if c.cr > 0 {
			if !(newV < oldV) {
				t.Errorf("%s: 新公式 %v 应严格小于旧公式 %v（双计回退）", c.name, newV, oldV)
			}
		} else if math.Abs(newV-oldV) > 1e-9 {
			t.Errorf("%s: cr=0 两式应恒等: new=%v old=%v", c.name, newV, oldV)
		}
	}
}

// TestLegacyMinimalUSDFile：最素旧 USD 手编文件（仅 models 单对象，无
// currency/from/CNY_RATE 任何 v14 新字段）走 loadPricing+ComputeCost 全链
// （红线 1 向后兼容）：currency 归一 USD、RATE 回落 7.2、cny=usd×RATE 一次。
func TestLegacyMinimalUSDFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"),
		[]byte(`{"models":{"m":{"in":8,"out":28,"cache_read":2,"unit":"USD/M"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	snaps := []store.UsageRow{{
		Date: "2026-09-20", SessionID: "a", AgentKind: "main", Model: "m",
		TokIn: 3_000_000, TokOut: 500_000, CacheRead: 1_000_000,
	}}
	cost := ComputeCost(dir, snaps, []string{"2026-09-20"})
	if cost.Currency != CurrencyUSD {
		t.Fatalf("最素旧文件 currency=%q 应归一 USD", cost.Currency)
	}
	if cost.CNYRate != 7.2 {
		t.Errorf("缺 CNY_RATE 应回落 7.2, got %v", cost.CNYRate)
	}
	// 修复公式 usd=(2M×8+0.5M×28+1M×2)/1e6=16+14+2=32；cny=×7.2 一次。
	approx(t, "最素旧文件 window_usd", cost.WindowUSD, 32)
	approx(t, "最素旧文件 window_cny", cost.WindowCNY, 32*7.2)
}

// TestCostJSONShape：cost 节 JSON 契约（currency 字段入列、days 骨架）。
func TestCostJSONShape(t *testing.T) {
	cost := Cost{Days: []CostDay{}, Priced: true, UnpricedModels: []string{},
		Currency: CurrencyCNY, CNYRate: 7.2}
	b, err := json.Marshal(cost)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"currency":"CNY"`, `"window_usd"`, `"window_cny"`, `"cny_rate"`, `"priced"`, `"unpriced_models"`} {
		if !strings.Contains(string(b), key) {
			t.Errorf("cost JSON 缺契约键 %s: %s", key, b)
		}
	}
}

// TestLoadPricingDefaultNotAliased：缺省表别名防御回归（v14 返工 P0-1）。
// LoadPricing 在 pricing.json 缺失/损坏/解析失败路径曾返回 defaultPricing
// 的浅拷贝别名（Models map 与包级全局共享）——ops 的 refreshPricing 原地
// 写返回表（cur.Models[name]=segs / 段元素赋值）会写穿全局：serve 进程内
// scheduler 与 /api/usage 并发读写同一 map=runtime fatal 不可 recover +
// 内置缺省表永久污染。此处照抄 refreshPricing 的变异手法逐式打在各失败
// 路径返回值上，断言 defaultPricing 深度不变。快照手工深拷（不复用
// deepCopyTable——被测函数自身若浅拷，同源快照会跟着变异令对比恒真）。
func TestLoadPricingDefaultNotAliased(t *testing.T) {
	snapModels := make(map[string]PriceSegments, len(defaultPricing.Models))
	for name, segs := range defaultPricing.Models {
		cp := make(PriceSegments, len(segs))
		copy(cp, segs)
		snapModels[name] = cp
	}
	for _, body := range []string{"<missing>", `{not json`, `{"models":{}}`, `{"models":{"m":"bad"}}`} {
		dir := t.TempDir()
		if body != "<missing>" {
			if err := os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cur := LoadPricing(dir)
		// 照抄 refreshPricing（pricing_refresh.go 6c）的变异手法。
		segs := cur.Models["GLM-5.3"]
		segs[len(segs)-1] = ModelPrice{From: "2026-09-20", In: 99, Out: 99, CacheRead: 99, Unit: "CNY/M"}
		cur.Models["GLM-5.3"] = segs
		cur.Models["GLM-4.7"] = append(cur.Models["GLM-4.7"],
			ModelPrice{From: "2026-09-21", In: 1, Out: 1, CacheRead: 1, Unit: "CNY/M"})
		cur.Models["zz-new"] = PriceSegments{{From: "2026-09-22", In: 1, Unit: "CNY/M"}}
	}
	if !reflect.DeepEqual(defaultPricing.Models, snapModels) {
		t.Fatalf("defaultPricing 被写穿（LoadPricing 缺省路径别名全局）:\ngot  %+v\nwant %+v",
			defaultPricing.Models, snapModels)
	}
	// 下一轮 LoadPricing 不见任何变异（别名断链）。
	p2 := LoadPricing(t.TempDir())
	if segs := p2.Models["GLM-5.3"]; len(segs) != 1 || segs[0].In != 8 {
		t.Fatalf("缺省表已被污染: %+v", segs)
	}
	if _, ok := p2.Models["zz-new"]; ok {
		t.Fatal("写穿键泄漏到后续加载")
	}
}
