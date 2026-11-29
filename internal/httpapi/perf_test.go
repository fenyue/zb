package httpapi

// perf_test.go 覆盖新端点 HTTP 层：/api/perf/trend（days 钳制回退、JSON
// null 分位——buildZCodeFixture 的 model_usage 无 duration/ttft 列，天然
// 走缺列 fail-open 分支）、/api/dirs（目录聚合/total_in/短路径）。fixture
// 数据日=fxD9（动态昨天，v9 起随 sessions_test 相对构造），days=0 全部
// 模式从最早数据日填到今天——行数按（今天−首日+1）动态断言，不埋时间炸弹。

import (
	"net/http"
	"testing"
	"time"
)

// perfDays 自 fxD9（fixture 最早数据日）到今天（含）的日历天数。
func perfDays() int {
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	return int(today.Sub(fxD9).Hours()/24) + 1
}

func TestAPIPerfTrend(t *testing.T) {
	t.Parallel()
	ts := newZCodeAPIServer(t)

	// days=0（全部）：从 fixture 最早数据日起全日历填充；fixture 无
	// duration_ms/ttft 列 → 分位 JSON null，cache_rate/samples 正常。
	code, m := getJSON(t, ts.URL+"/api/perf/trend?days=0")
	if code != http.StatusOK {
		t.Fatalf("perf/trend code=%d: %v", code, m)
	}
	days, _ := m["days"].([]any)
	if len(days) != perfDays() {
		t.Fatalf("days=0 应 %d 行（fxD9..今天）, got %d", perfDays(), len(days))
	}
	first, _ := days[0].(map[string]any)
	if first["date"] != fxD9.Format("2006-01-02") {
		t.Fatalf("首日应 %s, got %v", fxD9.Format("2006-01-02"), first["date"])
	}
	// fixture 基准日有 model_usage 行：samples/cache_rate 有观测、分位 null。
	if first["samples"] == float64(0) {
		t.Errorf("fixture 日 samples 应>0: %v", first)
	}
	if cr, _ := first["cache_rate"].(float64); cr <= 0 || cr > 1 {
		t.Errorf("cache_rate=%v 应在 (0,1]", first["cache_rate"])
	}
	for _, k := range []string{"p50", "p90", "ttft_p50"} {
		if first[k] != nil {
			t.Errorf("缺 perf 列 %s 应 JSON null, got %v", k, first[k])
		}
	}

	// days 钳制：非法值回退 7（窗口今天−6..今天，仍全日历 7 行）。
	code, m = getJSON(t, ts.URL+"/api/perf/trend?days=abc")
	if code != http.StatusOK {
		t.Fatalf("days=abc code=%d", code)
	}
	if days, _ = m["days"].([]any); len(days) != 7 {
		t.Errorf("days=abc 应回退 7 行, got %d", len(days))
	}
	// 超上限：回退缺省 7（errors/trend 同款容错——超限视同非法值，
	// 防全日历循环打满常驻 serve CPU，见 maxTrendDays 注释）。
	code, m = getJSON(t, ts.URL+"/api/perf/trend?days=99999")
	if code != http.StatusOK {
		t.Fatalf("days=99999 code=%d", code)
	}
	if days, _ = m["days"].([]any); len(days) != 7 {
		t.Errorf("days=99999 应回退 7 行, got %d", len(days))
	}
}

func TestAPIDirs(t *testing.T) {
	t.Parallel()
	ts := newZCodeAPIServer(t)

	code, m := getJSON(t, ts.URL+"/api/dirs?days=0")
	if code != http.StatusOK {
		t.Fatalf("dirs code=%d: %v", code, m)
	}
	if ti, _ := m["total_in"].(float64); ti != 4030000 {
		// fixture in 合计：proj 3×900000+50000+10000+1000000+20000=3780000
		// + other/proj 250000 = 4030000。
		t.Errorf("total_in=%v 期望 4030000", m["total_in"])
	}
	dirs, _ := m["dirs"].([]any)
	if len(dirs) != 2 {
		t.Fatalf("应 2 目录, got %v", m)
	}
	top, _ := dirs[0].(map[string]any)
	if top["dir"] != "F:/code/proj" || top["short"] != "proj" {
		t.Errorf("top1=%v 期望 proj", top)
	}
	if in, _ := top["in"].(float64); in != 3780000 {
		t.Errorf("top1 in=%v 期望 3780000", top["in"])
	}
	// sessions=有 model_usage 行的去重会话（big+ph=2；err 会话无行不计）。
	if top["sessions"] != float64(2) || top["requests"] != float64(7) {
		t.Errorf("top1 sessions/requests=%v/%v 期望 2/7", top["sessions"], top["requests"])
	}
	second, _ := dirs[1].(map[string]any)
	if second["dir"] != "F:/other/proj" || second["short"] != "proj" {
		t.Errorf("top2=%v", second)
	}

	// days 解析与 perf 同源：非法回退 7（行数不依赖数据落点，仅形状）。
	code, m = getJSON(t, ts.URL+"/api/dirs?days=xyz")
	if code != http.StatusOK {
		t.Fatalf("days=xyz code=%d", code)
	}
	if _, ok := m["dirs"]; !ok {
		t.Errorf("响应缺 dirs: %v", m)
	}
}
