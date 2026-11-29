// guardhits_test.go：/api/guard/hits 端点矩阵（假根 fixture jsonl——
// 好行+坏行+超窗口行；days 校验 400；文件缺失空结构 200）。
package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ops"
)

// writeGuardFixture 用 main.go 同款（写侧）推导定位留痕文件：--data 是 db
// 目录（数据根/db），留痕=filepath.Join(filepath.Dir(dbDir),"guard-hits.
// jsonl")（cmd/zb guardRun 公式）。不复用端点侧 guardHitsPath 写 fixture
// ——写读双侧推导漂移时 fixture 立即失配（消除自证循环，warning 修复⑤）。
func writeGuardFixture(t *testing.T, dirs ops.Dirs, lines []string) {
	t.Helper()
	dbDir := filepath.Join(filepath.Dir(dirs.Root), "db") // main.go: ops root=数据根/ops → db=数据根/db
	hitsPath := filepath.Join(filepath.Dir(dbDir), "guard-hits.jsonl")
	if err := os.MkdirAll(filepath.Dir(hitsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hitsPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGuardHitsAggregation(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	now := time.Now()
	// 锚定今天上午 10 点再取相对偏移：直接相对 now 的 -2h30m 在午夜后
	// 运行会落到昨天，by_day 断言恒红（2026-10-18 02:19 实证）。
	base := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, time.Local)
	tsIn := func(offset time.Duration) string { return base.Add(offset).Format(time.RFC3339) }
	dayOf := func(offset time.Duration) string {
		return base.Add(offset).In(time.Local).Format("2006-01-02")
	}
	// 窗口内 3 行（R-del 两条 / R-pyc 一条，时间倒序穿插验证 recent 按 ts
	// 而非文件序）+ 坏行（截断 JSON）+ 超窗口行（40 天前）+ 坏时间戳行。
	writeGuardFixture(t, dirs, []string{
		`{"ts":"` + tsIn(-2*time.Hour) + `","rule":"R-del","action":"ask","paths":["D:/x.txt"],"project":"F:/p1","cmd":"rm D:/x.txt"}`,
		`{"ts":"INVALID","rule":"R-del","action":"ask"}`, // 坏 ts：跳过
		`{"ts":"` + tsIn(-3*24*time.Hour) + `","rule":"R-pyc","action":"deny","paths":[],"project":"F:/p2","cmd":"python -c \"print(1)\""}`,
		`not-json-at-all`, // 坏行：跳过
		`{"ts":"` + tsIn(-2*time.Hour-30*time.Minute) + `","rule":"R-del","action":"deny","paths":["E:/y.log"],"project":"F:/p1","cmd":"del E:\\y.log"}`,
		`{"ts":"` + tsIn(-40*24*time.Hour) + `","rule":"R-del","action":"ask","paths":[],"project":"F:/old","cmd":"old"}`,            // 超窗口
		`{"ts":"` + tsIn(-1*time.Hour) + `","rule":"R-del","action":"deny","paths":[],"project":"F:/p1","cmd":"probe","probe":true}`, // 探针行：计入 probe_excluded 不计 total/recent
	})

	code, m := getJSON(t, ts.URL+"/api/guard/hits")
	if code != 200 {
		t.Fatalf("code=%d: %v", code, m)
	}
	if m["days"] != float64(7) || m["total"] != float64(3) {
		t.Fatalf("days/total 不符（期望 7/3，坏行与超窗口行不计）: %v", m)
	}
	if m["probe_excluded"] != float64(1) {
		t.Fatalf("probe_excluded 应为 1（探针行单列排除）: %v", m)
	}
	byRule, _ := m["by_rule"].([]any)
	if len(byRule) != 2 {
		t.Fatalf("by_rule 应 2 条规则: %v", byRule)
	}
	first, _ := byRule[0].(map[string]any)
	if first["rule"] != "R-del" || first["count"] != float64(2) {
		t.Fatalf("by_rule[0] 应 R-del×2（count 降序）: %v", first)
	}
	second, _ := byRule[1].(map[string]any)
	if second["rule"] != "R-pyc" || second["count"] != float64(1) {
		t.Fatalf("by_rule[1] 应 R-pyc×1: %v", second)
	}
	byDay, _ := m["by_day"].([]any)
	if len(byDay) != 2 { // 今日（2 行）+ 3 天前（1 行）
		t.Fatalf("by_day 应 2 个有记录日: %v", byDay)
	}
	d0, _ := byDay[0].(map[string]any)
	d1, _ := byDay[1].(map[string]any)
	if d1["date"] != dayOf(-2*time.Hour) || d1["count"] != float64(2) {
		t.Fatalf("by_day[0] 应今日×2: %v %v", d0, d1)
	}
	if d0["date"] != dayOf(-3*24*time.Hour) || d0["count"] != float64(1) {
		t.Fatalf("by_day 升序且 3 天前×1: %v %v", d0, d1)
	}
	recent, _ := m["recent"].([]any)
	if len(recent) != 3 {
		t.Fatalf("recent 应 3 条: %v", recent)
	}
	r0, _ := recent[0].(string)
	if !strings.Contains(r0, `"R-del"`) || strings.Contains(r0, "E:") {
		t.Fatalf("recent[0] 应为 ts 最新的行（-2h 行先于 -2.5h 行）: %q", r0)
	}

	// days=1：3 天前与超窗口行均出窗，只剩今日 2 行。
	code, m = getJSON(t, ts.URL+"/api/guard/hits?days=1")
	if code != 200 || m["total"] != float64(2) {
		t.Fatalf("days=1 应只剩 2 行: code=%d %v", code, m)
	}
}

func TestGuardHitsDaysValidation(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	writeGuardFixture(t, dirs, []string{
		`{"ts":"` + time.Now().Format(time.RFC3339) + `","rule":"R-del","action":"ask","paths":[],"project":"p","cmd":"c"}`,
	})
	for _, bad := range []string{"abc", "0", "-1", "366", "1.5"} {
		code, m := getJSON(t, ts.URL+"/api/guard/hits?days="+bad)
		if code != 400 || m["error"] == nil {
			t.Fatalf("days=%q 应 400: code=%d %v", bad, code, m)
		}
	}
	// 边界合法值：1 与 365 均应 200。
	for _, okv := range []string{"1", "365"} {
		code, _ := getJSON(t, ts.URL+"/api/guard/hits?days="+okv)
		if code != 200 {
			t.Fatalf("days=%q 应 200: code=%d", okv, code)
		}
	}
}

func TestGuardHitsMissingFile(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	// 不写 guard-hits.jsonl（数据根只有 ops/）——围栏从未命中的正常空态。
	if _, err := os.Stat(filepath.Dir(dirs.Root)); err != nil {
		t.Fatalf("数据根应存在: %v", err)
	}
	code, m := getJSON(t, ts.URL+"/api/guard/hits")
	if code != 200 {
		t.Fatalf("文件缺失应 200 空结构: code=%d %v", code, m)
	}
	if m["total"] != float64(0) {
		t.Fatalf("total 应 0: %v", m)
	}
	for _, key := range []string{"by_rule", "by_day", "recent"} {
		arr, ok := m[key].([]any)
		if !ok || len(arr) != 0 {
			t.Fatalf("%s 应为空数组（非 null）: %v", key, m[key])
		}
	}
}
