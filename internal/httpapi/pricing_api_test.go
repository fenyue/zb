package httpapi

// pricing_api_test.go：/api/usage 的 cost 节集成测试（v14 从 pricing_test.go
// 拆出——包级单测已迁 internal/pricing；本文件只测 HTTP 契约）。期望值按
// v14 修复公式 ((in−cr)×pIn + out×pOut + cr×pCr)/1e6 手算（fixture 的
// cr>in 脏数据被 clamp 增量 0——口径不变量下不可达，防御负成本）。

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// approxUSD 断言成本近似相等（浮点乘加链，1e-9 内视同）。
func approxUSD(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s=%v 期望 %v", name, got, want)
	}
}

// TestAPIUsageCost：pricing.json 写入 store 数据根后 cost 节按覆盖价
// 计算；无价模型披露。
func TestAPIUsageCost(t *testing.T) {
	t.Parallel()
	s := seedUsage(t) // 模型 glm-5.3/glm-4.7（覆盖表无 glm-4.7 → unpriced）
	if err := os.WriteFile(filepath.Join(s.DataDir(), "pricing.json"),
		[]byte(`{"models":{"glm-5.3":{"in":1,"out":2,"cache_read":0.5,"unit":"USD/M"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s, WithZCodeDB("")).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/usage?days=4")
	if code != http.StatusOK {
		t.Fatalf("usage code=%d: %v", code, m)
	}
	cost, _ := m["cost"].(map[string]any)
	if cost == nil {
		t.Fatalf("响应缺 cost 节: %v", m)
	}
	// 窗口 glm-5.3（两行同模型聚合一次乘）：Σin=4500、Σout=6300、
	// Σcr=12000（fixture 脏数据 cr>in → 增量 clamp 0）→
	// (0×1 + 6300×2 + 12000×0.5)/1e6 = 0.0186 USD（旧公式双计 0.0231）。
	approxUSD(t, "window_usd", cost["window_usd"].(float64), 0.0186)
	// 旧 USD 手编文件（无 currency）→ ×7.2 折算原行为（v11 契约）。
	if cost["cny_rate"] != 7.2 {
		t.Errorf("cny_rate=%v 应 7.2（手编缺字段回落）", cost["cny_rate"])
	}
	approxUSD(t, "window_cny", cost["window_cny"].(float64), 0.0186*7.2)
	if cost["currency"] != "USD" {
		t.Errorf("currency=%v 应 USD（旧文件无 currency 归一）", cost["currency"])
	}
	if cost["priced"] != false {
		t.Errorf("priced=%v 期望 false（glm-4.7 无价）", cost["priced"])
	}
	unpriced, _ := cost["unpriced_models"].([]any)
	if len(unpriced) != 1 || unpriced[0] != "glm-4.7" {
		t.Errorf("unpriced_models=%v 期望 [glm-4.7]", unpriced)
	}
	costDays, _ := cost["days"].([]any)
	if len(costDays) != 4 {
		t.Fatalf("cost.days 应 4 行（对齐外层 days）, got %d", len(costDays))
	}
	// 06-07 行：glm-5.3 独占 → (0×1 + 2000×2 + 5000×0.5)/1e6=0.0065
	//（in=1000<cr=5000 脏数据 clamp；旧公式 0.0075）。
	d0, _ := costDays[0].(map[string]any)
	if d0["date"] != "2025-06-07" {
		t.Fatalf("cost.days[0].date=%v", d0["date"])
	}
	approxUSD(t, "06-07 usd", d0["usd"].(float64), 0.0065)
	d1, _ := costDays[1].(map[string]any)
	if d1["usd"] != float64(0) {
		t.Errorf("缺日 06-08 usd 应 0, got %v", d1["usd"])
	}
}

// TestAPIUsageCostEmptyStore：无快照空态——cost 节存在且为空骨架。
func TestAPIUsageCostEmptyStore(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s, WithZCodeDB("")).Handler())
	defer ts.Close()
	code, m := getJSON(t, ts.URL+"/api/usage")
	if code != http.StatusOK {
		t.Fatalf("usage code=%d: %v", code, m)
	}
	cost, _ := m["cost"].(map[string]any)
	if cost == nil || cost["priced"] != true || cost["window_usd"] != float64(0) {
		t.Fatalf("空库 cost 节异常: %+v", cost)
	}
	if days, _ := cost["days"].([]any); len(days) != 0 {
		t.Errorf("空库 cost.days 应 []: %v", days)
	}
}
