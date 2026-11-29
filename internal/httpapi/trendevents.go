package httpapi

// trendevents.go：/review 异常趋势卡「重大调整节点」清单数据化（2026-10-18，
// 计划 task/2026-10-18-zb-重大调整节点数据化.md）。清单原为 app.js 前端
// 硬编码常量（改清单=改代码），现迁 zb 数据根 milestones.json（与
// net-mirror.json/pricing.json 同范式：每请求读，改文件立即生效，请求频低）。
// 契约：GET /api/trend/events 恒 200 fail-open
// {"events":[{"date","label"},...],"source":"file"|"builtin"}。

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// trendEvent 单条重大调整节点。
type trendEvent struct {
	Date  string `json:"date"`
	Label string `json:"label"`
}

// trendBuiltinEvents 内置默认表（本版本已知节点，恒为输出基线）；数据根
// milestones.json 的条目与之合并（同 date 覆盖、他 date 追加，见
// loadTrendEvents）。与 README「重大调整节点清单」节同源——新增批次两边同步。
var trendBuiltinEvents = []trendEvent{
	{Date: "2026-08-23", Label: "教训库初建"},
	{Date: "2026-08-29", Label: "子代理流水线启用"},
	{Date: "2026-09-10", Label: "lessons 自动注入上线"},
	{Date: "2026-09-11", Label: "统计链 v3"},
	{Date: "2026-09-12", Label: "深色 HUD v4+每日双任务"},
	{Date: "2026-09-21", Label: "结构化执行通道 MCP"},
	{Date: "2026-09-29", Label: "MCP 超时修复+恰时注入"},
	{Date: "2026-10-09", Label: "steer 并入+增量测试"},
	{Date: "2026-10-13", Label: "HUD 三轮+guard region 修复"},
	{Date: "2026-10-17", Label: "子代理级联+搜索 Key 回退"},
}

// trendDateRe date 形态守卫：YYYY-MM-DD 定长形态（2026-1-1 拒）。
var trendDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// validTrendDate 形态之外再验真实日历日（2026-13-01/2026-02-30 拒）。
func validTrendDate(s string) bool {
	if !trendDateRe.MatchString(s) {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// loadTrendEvents 读数据根 milestones.json 并与内置默认表合并。容错契约
// （fail-open）：文件缺失/坏 JSON/空数组/无一条有效条目 → 纯内置默认
// （source=builtin）；有有效条目则「内置基线 ∪ 文件条目」合并输出
// （source=file），按 date 升序。
//
// 合并（而非整体替换）语义的理由：里程碑是随版本累积的历史清单，内置表
// 承载"本版本已知节点"、数据根文件承载用户补充/改写；整体替换会让用户建
// 文件后永久看不到后续版本新增的内置节点。同 date 条目以文件为准（=可改
// 内置节点的 label），逐条校验（date=YYYY-MM-DD 真实日历日、label 非空
// ≤40 rune），坏条目跳过好条保留。
func loadTrendEvents(dataDir string) ([]trendEvent, string) {
	builtin := func() ([]trendEvent, string) {
		out := make([]trendEvent, len(trendBuiltinEvents))
		copy(out, trendBuiltinEvents)
		return out, "builtin"
	}
	if dataDir == "" {
		return builtin()
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "milestones.json"))
	if err != nil {
		return builtin()
	}
	var file []trendEvent
	if err := json.Unmarshal(b, &file); err != nil || len(file) == 0 {
		return builtin()
	}
	byDate := make(map[string]trendEvent, len(trendBuiltinEvents)+len(file))
	for _, ev := range trendBuiltinEvents {
		byDate[ev.Date] = ev
	}
	valid := 0
	for _, ev := range file {
		if !validTrendDate(ev.Date) || ev.Label == "" || len([]rune(ev.Label)) > 40 {
			continue
		}
		valid++
		byDate[ev.Date] = ev
	}
	if valid == 0 {
		return builtin()
	}
	out := make([]trendEvent, 0, len(byDate))
	for _, ev := range byDate {
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, "file"
}

// handleTrendEvents 是 GET /api/trend/events：恒 200 fail-open（GET 免
// token——外层中间件只校验非 GET/HEAD），不碰 ZCode db（事件线与 ZCode db
// 30 天保留期彻底解耦）。
func (a *API) handleTrendEvents(w http.ResponseWriter, r *http.Request) {
	events, source := loadTrendEvents(a.dataDir)
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "source": source})
}
