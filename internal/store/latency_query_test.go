package store

// latency_query_test.go 覆盖 SpeedSeries（速度曲线按模型分线查询，2026-11-25
// v2 契约，替代单序列混排 SpeedPoints）：零真实环境——临时目录 OpenLatency
// 建库 + UpsertModels 灌数。覆盖矩阵：
//   - 两口径对拍：解码=output*1000/(dur−ttft)、端到端=output*1000/dur
//     （tok/s，出口 round1 到 1 位小数）；
//   - 分母防御：ttft NULL/0/≥dur → 解码退化端到端；duration/output NULL/≤0
//     → 整点丢弃；model NULL → 空串；
//   - 窗口：started_at BETWEEN 闭区间；空窗口空切片非 nil；
//   - 分桶：bucketMs>0 均匀桶（idx=(ts−from)/bucketMs 负值 clamp 0，Ts=桶
//     中点，V=round1 桶内均值，空桶不存在）；bucketMs=1 退化为逐请求直出；
//   - 模型序：有效计数降序、名字升序；maxModels≤0 防御默认 8；截断数经
//     modelsOmitted 透出；
//   - 小时聚合：time.Local 截断，Hour 升序，Avg/Max/Min round1（与桶宽无关）。
// 断言期望值全部手算对拍（时间轴固定基准，禁动态 now 埋点）。

import (
	"math"
	"testing"
	"time"
)

// speedTestBase 是 fixture 时间轴固定基准（ms；非真实 now，期望值稳定）。
const speedTestBase = int64(1700000000000)

// speedHourStart 镜像 impl 的小时截断公式（同进程同 time.Local，期望稳定）。
func speedHourStart(ms int64) int64 {
	t := time.UnixMilli(ms).In(time.Local)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.Local).UnixMilli()
}

// speedModelNames 提取模型名序列（失败信息专用，避免整段打印 Points/Hours）。
func speedModelNames(ss []LatencySpeedSeries) []string {
	names := make([]string, len(ss))
	for i, s := range ss {
		names[i] = s.Model
	}
	return names
}

// speedPointsEq 程序化对拍桶序列：Ts/N 精确相等、V 1e-6 容差（出口 round1）。
func speedPointsEq(t *testing.T, tag string, got, want []LatencySpeedBucket) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s 桶数=%d 期望 %d: %+v", tag, len(got), len(want), got)
	}
	for i, w := range want {
		if g := got[i]; g.Ts != w.Ts || g.N != w.N || math.Abs(g.V-w.V) > 1e-6 {
			t.Fatalf("%s 桶[%d]=%+v 期望 %+v", tag, i, g, w)
		}
	}
}

// speedHoursEq 程序化对拍小时聚合：Hour/N 精确、Avg/Max/Min 1e-6 容差。
func speedHoursEq(t *testing.T, tag string, got, want []LatencySpeedHourStat) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s 小时数=%d 期望 %d: %+v", tag, len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Hour != w.Hour || g.N != w.N ||
			math.Abs(g.Avg-w.Avg) > 1e-6 || math.Abs(g.Max-w.Max) > 1e-6 || math.Abs(g.Min-w.Min) > 1e-6 {
			t.Fatalf("%s 小时[%d]=%+v 期望 %+v", tag, i, g, w)
		}
	}
}

// newSpeedFixture 建 latency 库并灌 9 行 lat_model_usage（id sp1..sp9，
// 时间轴见各行注释），返回打开的句柄（t.Cleanup 关闭——Windows TempDir
// 清理不被打开的 db 文件锁阻塞，同 latency_store_test 口径）。
func newSpeedFixture(t *testing.T) *LatencyStore {
	t.Helper()
	st, err := OpenLatency(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	i64 := func(v int64) *int64 { return &v }
	str := func(v string) *string { return &v }
	b := speedTestBase
	rows := []LatencyModel{
		// 基准有效行：dec=100*1000/(2000-300)=58.8、e2e=50.0。
		{ID: "sp1", SessionID: "s", StartedAt: i64(b), DurationMs: i64(2000),
			TimeToFirstTokenMs: i64(300), OutputTokens: i64(100), ModelID: str("M-A")},
		// ttft NULL → 解码退化端到端（40.0）。
		{ID: "sp2", SessionID: "s", StartedAt: i64(b + 1000), DurationMs: i64(3000),
			OutputTokens: i64(120), ModelID: str("M-B")},
		// ttft≥dur（5000≥4000）→ 解码退化端到端（20.0）。
		{ID: "sp3", SessionID: "s", StartedAt: i64(b + 2000), DurationMs: i64(4000),
			TimeToFirstTokenMs: i64(5000), OutputTokens: i64(80), ModelID: str("M-A")},
		// dur≤0 / out≤0 / dur NULL → 三种整点丢弃形态。
		{ID: "sp4", SessionID: "s", StartedAt: i64(b + 3000), DurationMs: i64(0),
			OutputTokens: i64(50)},
		{ID: "sp5", SessionID: "s", StartedAt: i64(b + 4000), DurationMs: i64(1000),
			OutputTokens: i64(0)},
		{ID: "sp6", SessionID: "s", StartedAt: i64(b + 5000), OutputTokens: i64(30)},
		// model NULL → 空串；ttft NULL → 退化（10.0）。
		{ID: "sp7", SessionID: "s", StartedAt: i64(b + 6000), DurationMs: i64(1000),
			OutputTokens: i64(10)},
		// ttft=0 视为缺失 → 退化端到端（20.0）。
		{ID: "sp8", SessionID: "s", StartedAt: i64(b + 7000), DurationMs: i64(2500),
			TimeToFirstTokenMs: i64(0), OutputTokens: i64(50), ModelID: str("M-B")},
		// 窗口外（base-1000）：窗口过滤断言点（值与 sp1 相同，仅时间不同）。
		{ID: "sp9", SessionID: "s", StartedAt: i64(b - 1000), DurationMs: i64(2000),
			TimeToFirstTokenMs: i64(300), OutputTokens: i64(100), ModelID: str("M-A")},
	}
	if err := st.UpsertModels(rows); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSpeedSeriesCalc(t *testing.T) {
	t.Parallel()
	st := newSpeedFixture(t)
	b := speedTestBase

	ss, omitted, err := st.SpeedSeries(b, b+7000, 1, 8)
	if err != nil {
		t.Fatal(err)
	}
	if omitted != 0 {
		t.Fatalf("3 模型 < cap=8 应 omitted=0, got %d", omitted)
	}
	// 计数 M-A/M-B 各 2、"" 1 → 计数降序并列取名字升序。
	if len(ss) != 3 || ss[0].Model != "M-A" || ss[1].Model != "M-B" || ss[2].Model != "" {
		t.Fatalf("模型序应 M-A,M-B,\"\": %v", speedModelNames(ss))
	}
	// 入点 sp1/sp2/sp3/sp7/sp8（sp4/5/6 丢弃，sp9 窗口外）；bucketMs=1 →
	// idx=ts−from、桶中点=ts 本身（逐请求直出形态）。
	speedPointsEq(t, "M-A.Points", ss[0].Points, []LatencySpeedBucket{
		{Ts: b, V: 58.8, N: 1}, {Ts: b + 2000, V: 20, N: 1},
	})
	speedPointsEq(t, "M-B.Points", ss[1].Points, []LatencySpeedBucket{
		{Ts: b + 1000, V: 40, N: 1}, {Ts: b + 7000, V: 20, N: 1},
	})
	speedPointsEq(t, `"".Points`, ss[2].Points, []LatencySpeedBucket{
		{Ts: b + 6000, V: 10, N: 1},
	})
	// 小时聚合：全落同一本地小时 H（镜像公式算期望）；Avg/Max/Min round1。
	h := speedHourStart(b)
	speedHoursEq(t, "M-A.Hours", ss[0].Hours,
		[]LatencySpeedHourStat{{Hour: h, N: 2, Avg: 39.4, Max: 58.8, Min: 20}})
	speedHoursEq(t, "M-B.Hours", ss[1].Hours,
		[]LatencySpeedHourStat{{Hour: h, N: 2, Avg: 30, Max: 40, Min: 20}})
	speedHoursEq(t, `"".Hours`, ss[2].Hours,
		[]LatencySpeedHourStat{{Hour: h, N: 1, Avg: 10, Max: 10, Min: 10}})
}

func TestSpeedSeriesWindow(t *testing.T) {
	t.Parallel()
	st := newSpeedFixture(t)
	b := speedTestBase

	// 窗口 [b+1000,b+5000]（BETWEEN 闭区间）：入点 sp2(M-B)/sp3(M-A)，
	// sp4/5/6 丢弃；1:1 计数并列 → 名字升序 M-A 先。
	ss, omitted, err := st.SpeedSeries(b+1000, b+5000, 1000, 8)
	if err != nil {
		t.Fatal(err)
	}
	if omitted != 0 || len(ss) != 2 {
		t.Fatalf("窗口应 2 模型 omitted=0, got %d 模型 omitted=%d", len(ss), omitted)
	}
	if ss[0].Model != "M-A" || ss[1].Model != "M-B" {
		t.Fatalf("1:1 并列应字典序 M-A 先: %v", speedModelNames(ss))
	}
	// sp3 ts=b+2000 → idx=(2000−1000)/1000=1 → 中点=b+1000+1×1000+500=b+2500。
	speedPointsEq(t, "M-A.Points", ss[0].Points,
		[]LatencySpeedBucket{{Ts: b + 2500, V: 20, N: 1}})
	// sp2 ts=b+1000 → idx=0 → 中点=b+1500。
	speedPointsEq(t, "M-B.Points", ss[1].Points,
		[]LatencySpeedBucket{{Ts: b + 1500, V: 40, N: 1}})

	// 空窗口：空切片非 nil + omitted=0。
	ss, omitted, err = st.SpeedSeries(b+8000, b+9000, 100, 8)
	if err != nil {
		t.Fatal(err)
	}
	if ss == nil || len(ss) != 0 || omitted != 0 {
		t.Fatalf("空窗口应空切片非 nil omitted=0, got %+v omitted=%d", ss, omitted)
	}
}

func TestSpeedSeriesBucket(t *testing.T) {
	t.Parallel()
	st := newSpeedFixture(t)
	b := speedTestBase

	// bucketMs=2000：idx=(ts−b)/2000 → sp1→0、sp2→0、sp3→1、sp7/sp8→3；
	// Ts=from+idx*2000+1000（桶中点）；桶 2 空 → 不存在（不臆造零点）。
	ss, omitted, err := st.SpeedSeries(b, b+7000, 2000, 8)
	if err != nil {
		t.Fatal(err)
	}
	if omitted != 0 || len(ss) != 3 {
		t.Fatalf("应 3 模型 omitted=0, got %d 模型 omitted=%d", len(ss), omitted)
	}
	speedPointsEq(t, "M-A.Points", ss[0].Points, []LatencySpeedBucket{
		{Ts: b + 1000, V: 58.8, N: 1}, {Ts: b + 3000, V: 20, N: 1},
	})
	speedPointsEq(t, "M-B.Points", ss[1].Points, []LatencySpeedBucket{
		{Ts: b + 1000, V: 40, N: 1}, {Ts: b + 7000, V: 20, N: 1},
	})
	speedPointsEq(t, `"".Points`, ss[2].Points, []LatencySpeedBucket{
		{Ts: b + 7000, V: 10, N: 1},
	})
	// 小时聚合与桶宽无关：期望同 Calc。
	h := speedHourStart(b)
	speedHoursEq(t, "M-A.Hours", ss[0].Hours,
		[]LatencySpeedHourStat{{Hour: h, N: 2, Avg: 39.4, Max: 58.8, Min: 20}})
	speedHoursEq(t, "M-B.Hours", ss[1].Hours,
		[]LatencySpeedHourStat{{Hour: h, N: 2, Avg: 30, Max: 40, Min: 20}})
	speedHoursEq(t, `"".Hours`, ss[2].Hours,
		[]LatencySpeedHourStat{{Hour: h, N: 1, Avg: 10, Max: 10, Min: 10}})
}

func TestSpeedSeriesModelCap(t *testing.T) {
	t.Parallel()
	st := newSpeedFixture(t)
	b := speedTestBase

	// maxModels=1：M-A/M-B 计数 2:2 并列 → 字典序 M-A 留下，截断 2 透出。
	ss, omitted, err := st.SpeedSeries(b, b+7000, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if omitted != 2 || len(ss) != 1 || ss[0].Model != "M-A" {
		t.Fatalf("cap=1 应只 M-A omitted=2, got %v omitted=%d", speedModelNames(ss), omitted)
	}
	speedPointsEq(t, "M-A.Points", ss[0].Points, []LatencySpeedBucket{
		{Ts: b, V: 58.8, N: 1}, {Ts: b + 2000, V: 20, N: 1},
	})

	// maxModels=0：防御默认 8 → 3 模型全出 omitted=0。
	ss, omitted, err = st.SpeedSeries(b, b+7000, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if omitted != 0 || len(ss) != 3 {
		t.Fatalf("cap=0 防御默认应 3 模型 omitted=0, got %d 模型 omitted=%d", len(ss), omitted)
	}
}

func TestSpeedSeriesHours(t *testing.T) {
	t.Parallel()
	// 独立小临时库：两行同模型跨两小时，锁小时聚合行为。
	st, err := OpenLatency(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	i64 := func(v int64) *int64 { return &v }
	str := func(v string) *string { return &v }
	b := speedTestBase
	rows := []LatencyModel{
		// spA：dec=100*1000/(2000−300)=58.8 → 小时 H0。
		{ID: "spA", SessionID: "s", StartedAt: i64(b), DurationMs: i64(2000),
			TimeToFirstTokenMs: i64(300), OutputTokens: i64(100), ModelID: str("M-A")},
		// spB：ttft NULL → e2e=50*1000/1000=50 → 小时 H1（+2h）。
		{ID: "spB", SessionID: "s", StartedAt: i64(b + 7200000), DurationMs: i64(1000),
			OutputTokens: i64(50), ModelID: str("M-A")},
	}
	if err := st.UpsertModels(rows); err != nil {
		t.Fatal(err)
	}

	ss, omitted, err := st.SpeedSeries(b, b+7200000, 1000, 8)
	if err != nil {
		t.Fatal(err)
	}
	if omitted != 0 || len(ss) != 1 || ss[0].Model != "M-A" {
		t.Fatalf("应单模型 M-A omitted=0, got %v omitted=%d", speedModelNames(ss), omitted)
	}
	h0, h1 := speedHourStart(b), speedHourStart(b+7200000)
	if h0 == h1 {
		t.Fatalf("固定基准跨两小时前提破坏: H0==H1==%d", h0)
	}
	// 2 条升序、各自 n=1 且 avg=max=min=本条速度（round1 出口）。
	speedHoursEq(t, "M-A.Hours", ss[0].Hours, []LatencySpeedHourStat{
		{Hour: h0, N: 1, Avg: 58.8, Max: 58.8, Min: 58.8},
		{Hour: h1, N: 1, Avg: 50, Max: 50, Min: 50},
	})
}
