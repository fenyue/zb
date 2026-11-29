package httpapi

// trendevents_test.go：/api/trend/events 端点红绿（2026-10-18 数据化，计划
// task/2026-10-18-zb-重大调整节点数据化.md）。假根零真实环境——
// seedStore(t).DataDir() 即数据根，milestones.json 写删全在临时目录内。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTrendEventsEndpoint：端点契约五相——无文件 builtin、写文件 file、
// 改文件立即生效（每请求读）、坏 JSON 回退、半坏条目跳坏留好。
func TestTrendEventsEndpoint(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()
	fetch := func() ([]map[string]any, string) {
		t.Helper()
		code, m := getJSON(t, ts.URL+"/api/trend/events")
		if code != http.StatusOK {
			t.Fatalf("code=%d: %v", code, m)
		}
		events, _ := m["events"].([]any)
		source, _ := m["source"].(string)
		out := make([]map[string]any, 0, len(events))
		for _, e := range events {
			if em, ok := e.(map[string]any); ok {
				out = append(out, em)
			}
		}
		return out, source
	}

	// ① 假根无 milestones.json → builtin 恒 200，10 条内置默认。
	events, source := fetch()
	if source != "builtin" || len(events) != len(trendBuiltinEvents) {
		t.Fatalf("无文件: source=%s n=%d 期望 builtin/%d", source, len(events), len(trendBuiltinEvents))
	}
	if events[0]["date"] != "2026-08-23" || events[0]["label"] != "教训库初建" {
		t.Fatalf("builtin[0]=%v 期望 2026-08-23/教训库初建", events[0])
	}

	// ② 文件新增日期 → 与内置默认合并（内置 10 + 新增 2 = 12），date 升序。
	mp := filepath.Join(s.DataDir(), "milestones.json")
	if err := os.WriteFile(mp, []byte(
		`[{"date":"2026-10-18","label":"事件清单数据化"},{"date":"2026-11-01","label":"下一里程碑"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	events, source = fetch()
	if source != "file" || len(events) != len(trendBuiltinEvents)+2 {
		t.Fatalf("合并新增: source=%s n=%d 期望 file/%d", source, len(events), len(trendBuiltinEvents)+2)
	}
	if events[0]["date"] != "2026-08-23" || events[len(events)-1]["date"] != "2026-11-01" {
		t.Fatalf("合并排序: 首=%v 尾=%v 期望 2026-08-23/2026-11-01", events[0], events[len(events)-1])
	}

	// ③ 文件同 date 覆盖内置 label（条目总数不变）+ 改文件立即生效（每请求读）。
	if err := os.WriteFile(mp, []byte(`[{"date":"2026-10-17","label":"改后标签"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	events, source = fetch()
	if source != "file" || len(events) != len(trendBuiltinEvents) {
		t.Fatalf("同 date 覆盖: source=%s n=%d 期望 file/%d", source, len(events), len(trendBuiltinEvents))
	}
	if got := labelOf(events, "2026-10-17"); got != "改后标签" {
		t.Fatalf("覆盖后 2026-10-17 label=%q 期望 改后标签", got)
	}

	// ④ 坏 JSON/空数组 → 纯内置回退（fail-open）。
	for _, bad := range []string{"{broken", "[]"} {
		if err := os.WriteFile(mp, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		events, source = fetch()
		if source != "builtin" || len(events) != len(trendBuiltinEvents) {
			t.Fatalf("坏文件 %q: source=%s n=%d 期望 builtin/%d",
				bad, source, len(events), len(trendBuiltinEvents))
		}
	}

	// ⑤ 半坏条目逐条跳过：13 月/2 月 30 日/形态不齐/空 label/41 rune 超长
	// 全跳；40 rune 与合法条目保留并与内置合并（内置 10 + 2 = 12）。
	long40 := strings.Repeat("节", 40)
	bad := `[` +
		`{"date":"2026-13-01","label":"月份越界"},` +
		`{"date":"2026-02-30","label":"日历不存在"},` +
		`{"date":"2026-1-1","label":"形态不齐"},` +
		`{"date":"2026-10-18","label":""},` +
		`{"date":"2026-10-18","label":"` + strings.Repeat("节", 41) + `"},` +
		`{"date":"2026-10-18","label":"` + long40 + `"},` +
		`{"date":"2026-12-31","label":"合法条目"}]`
	if err := os.WriteFile(mp, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	events, source = fetch()
	if source != "file" || len(events) != len(trendBuiltinEvents)+2 {
		t.Fatalf("半坏条目: source=%s n=%d 期望 file/%d（跳 5 留 2）", source, len(events), len(trendBuiltinEvents)+2)
	}
	if got := labelOf(events, "2026-10-18"); got != long40 {
		t.Fatalf("40rune 保留不符: %q", got)
	}
	if got := labelOf(events, "2026-12-31"); got != "合法条目" {
		t.Fatalf("合法条目保留不符: %q", got)
	}
}

// labelOf 取 events 中指定 date 的 label（无则空串）。
func labelOf(events []map[string]any, date string) string {
	for _, e := range events {
		if e["date"] == date {
			s, _ := e["label"].(string)
			return s
		}
	}
	return ""
}
