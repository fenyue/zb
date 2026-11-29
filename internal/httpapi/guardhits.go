// guardhits.go 实现 GET /api/guard/hits（B1 观测闭环读取侧）：只读聚合
// 数据根 guard-hits.jsonl（PreToolUse 围栏 deny/ask 留痕，写侧见
// internal/guard RecordHit——本端点只消费不写）。留痕文件与 db 目录同级
// （数据根 = ops root 之父 = db 目录之父，与 store.Open 目录的父一致）；
// 全程 fail-open：文件缺失/坏行/坏时间戳一律跳过，空态是正常态。
package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"zb/internal/guard"
)

// guardHitsFile 是留痕文件名（契约见任务计划 B1 节：字段 ts/rule/action/
// paths/project/cmd/cwd——cwd 尾加（2026-09-19 T3）记 stdin cwd 原值供
// MSYS/Windows 形态混用误报溯源；cmd 写入侧已截 500 rune。本端点聚合只
// 消费 ts/rule，recent 原文整行透传前端，新尾字段天然透传无需逐字段展开）。
const guardHitsFile = guard.HitsFile

// maxGuardHitsDays 是 days 参数上限（防一次拖超长窗口；实际数据量由
// deny/ask 频率决定，一年足够观测）。
const maxGuardHitsDays = 365

// guardRecentLimit 是 recent 原文行数上限（契约：最近 50 条）。
const guardRecentLimit = 50

type guardRuleCount struct {
	Rule  string `json:"rule"`
	Count int    `json:"count"`
}

type guardDayCount struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type guardHitsSummary struct {
	Days          int              `json:"days"`
	Total         int              `json:"total"`
	ProbeExcluded int              `json:"probe_excluded"` // 探针自测命中数（已从 total/by_rule/by_day/recent 排除；全文件口径不受 days 窗口限制，与 obsreport 同口径）
	ByRule        []guardRuleCount `json:"by_rule"`
	ByDay         []guardDayCount  `json:"by_day"`
	Recent        []string         `json:"recent"` // 窗口内最近 50 条原始 JSON 行（后端已滤坏行+探针行，前端可直接 parse）
}

// guardHitsPath 从 ops 布局推导留痕文件路径：数据根 = ops root 之父
// （main.go 中 ops.NewDirs(filepath.Dir(dataAbs)) 的逆向）。
func guardHitsPath(root string) string {
	return filepath.Join(filepath.Dir(root), guardHitsFile)
}

// handleGuardHits 是 GET /api/guard/hits?days=N：N 缺省 7，须为 1..365
// 整数（非法 400，与 parseTrendDays 的静默回退不同——本端点参数面小，
// 严格校验便于前端暴露拼接错误）。按规则（count 降序、并列 rule 升序）
// 与按日（date 升序，只列有记录日）聚合 + 窗口内最近 50 条原文。
func (a *API) handleGuardHits(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	days := 7
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxGuardHitsDays {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "days 须为 1.." + strconv.Itoa(maxGuardHitsDays) + " 的整数",
			})
			return
		}
		days = n
	}
	out := guardHitsSummary{Days: days,
		ByRule: []guardRuleCount{}, ByDay: []guardDayCount{}, Recent: []string{}}
	data, err := os.ReadFile(guardHitsPath(svc.dirs.Root))
	if err != nil {
		// 文件不存在=围栏从未命中（正常空态）；其余读失败同样 fail-open
		// 返回空结构——观测端点绝不因数据源缺席报错。
		writeJSON(w, http.StatusOK, out)
		return
	}

	type hitRow struct {
		ts  time.Time
		raw string
	}
	windowStart := time.Now().AddDate(0, 0, -days)
	ruleCounts := map[string]int{}
	dayCounts := map[string]int{}
	var hits []hitRow
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var h struct {
			TS    string `json:"ts"`
			Rule  string `json:"rule"`
			Probe bool   `json:"probe"`
		}
		if err := json.Unmarshal(line, &h); err != nil {
			continue // 坏行跳过（fail-open：半行/手改文件不拖垮聚合）
		}
		if h.Probe {
			out.ProbeExcluded++
			continue // 探针自测命中（ZB_GUARD_PROBE 标记），与 obsreport 同口径排除
		}
		ts, err := time.Parse(time.RFC3339, h.TS)
		if err != nil {
			continue
		}
		if ts.Before(windowStart) {
			continue // 超窗口
		}
		out.Total++
		ruleCounts[h.Rule]++
		dayCounts[ts.In(time.Local).Format("2006-01-02")]++
		hits = append(hits, hitRow{ts: ts, raw: string(line)})
	}

	for rule, n := range ruleCounts {
		out.ByRule = append(out.ByRule, guardRuleCount{Rule: rule, Count: n})
	}
	sort.Slice(out.ByRule, func(i, j int) bool {
		if out.ByRule[i].Count != out.ByRule[j].Count {
			return out.ByRule[i].Count > out.ByRule[j].Count
		}
		return out.ByRule[i].Rule < out.ByRule[j].Rule
	})
	for date, n := range dayCounts {
		out.ByDay = append(out.ByDay, guardDayCount{Date: date, Count: n})
	}
	sort.Slice(out.ByDay, func(i, j int) bool { return out.ByDay[i].Date < out.ByDay[j].Date })

	// recent：按 ts 降序取前 50（文件 append-only 天然近时间序，此处以行内
	// ts 为权威再排——容忍手写/合并导致的乱序）。
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].ts.After(hits[j].ts) })
	for i := 0; i < len(hits) && len(out.Recent) < guardRecentLimit; i++ {
		out.Recent = append(out.Recent, hits[i].raw)
	}
	writeJSON(w, http.StatusOK, out)
}
