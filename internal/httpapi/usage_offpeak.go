// usage_offpeak.go 实现 /api/usage 响应的 off_peak/non_off_peak 两节
// （计划 task/2026-10-21-zb-用量闲时面板与缓存百分比.md）：闲时维度不在
// usage_snapshot，由 ZCode db 直查聚合——条件＝闲时任务时间窗
// （~/.zcode/v2/tasks-index.sqlite off_peak_tasks）∧ provider_id 走闲时票
// （offPeakProviderPattern，2026-11-26 订正：窗内≠闲时），非闲时=
// totals−off_peak 逐字段差。API 层直查不动快照结构，历史快照全兼容。
//
// fail-open 契约：zcodeDB 未配置 / tasks-index 缺库缺表 / 任何查询错误 →
// 两整节省略（调用方不写键）；库在但零窗口 → off_peak 全零（正常空态，
// non_off_peak=totals 原样）。
package httpapi

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// usageOffPeakJSON 是 off_peak 节形状：闲时任务窗口内 model_usage 聚合
// （行口径与 usage_snapshot 全行聚合一致：attempt 行不剔除、in 已含
// cache_read；**含任务派发的子代理行**——session 表 parent_id 链归并，
// 2026-10-21 对账修正；sessions=distinct 父任务会话跨窗口去重（子代理
// 不重复计）；tasks=与请求窗相交后的窗口数）。
type usageOffPeakJSON struct {
	In        int64 `json:"in"`
	Out       int64 `json:"out"`
	CacheRead int64 `json:"cache_read"`
	Requests  int64 `json:"requests"`
	Sessions  int64 `json:"sessions"`
	Tasks     int64 `json:"tasks"`
}

// usageNonOffPeakJSON 是 non_off_peak 节形状（tasks 仅 off_peak 有，本节
// 无该键）：totals−off_peak 逐字段差。totals 无请求数字段，requests 用
// ZCode db 窗口全量 COUNT 同源补齐（窗口内总请求−闲时请求）。注意窗口右
// 端=now 而快照窗口右端=快照末日，model_usage 中快照未覆盖的当日行会使
// off_peak 略高于 totals → 差值理论可为负（数据链固有漂移，契约接受原样
// 输出不钳零）。
type usageNonOffPeakJSON struct {
	In        int64 `json:"in"`
	Out       int64 `json:"out"`
	CacheRead int64 `json:"cache_read"`
	Requests  int64 `json:"requests"`
	Sessions  int64 `json:"sessions"`
}

const (
	// offPeakEndedFallback ended_at 空的窗口兜底时长（闲时票面硬上限 3h 口径）。
	offPeakEndedFallback = 3 * time.Hour
	// offPeakBusyTimeout tasks-index/ZCode db 只读短等待（200ms：统计面板在
	// UI 路径上，宁弃面板不长等并发写）。
	offPeakBusyTimeout = 200 * time.Millisecond
	// offPeakProviderPattern 闲时票的通道标识（model_usage.provider_id 形态
	// `account:bigmodel-offpeak-idle-plan`；与 latency 的 OffpeakSessions 同一
	// 口径）。2026-11-26 口径订正：闲时消耗＝任务时间窗 ∧ 走闲时票——只按
	// 时间窗会把窗内实际走普通套餐的请求算成闲时消耗（闲时任务运行中用户
	// 一发消息，任务剩余请求即切本地套餐且不回；真库 173 个任务取证）。
	// provider_id 为空/NULL 的行不算闲时。
	offPeakProviderPattern = "%offpeak%"
)

// offPeakTasksIndexPath 由 ZCode db 路径派生 tasks-index.sqlite：标准布局
// <home>/.zcode/cli/db/db.sqlite 上溯四级=home，tasks-index 在
// <home>/.zcode/v2/。非标准布局时派生路径不存在 → 打开/查询失败，
// 走 fail-open 省略两节。
func offPeakTasksIndexPath(zcodeDB string) string {
	home := zcodeDB
	for i := 0; i < 4; i++ {
		home = filepath.Dir(home)
	}
	return filepath.Join(home, ".zcode", "v2", "tasks-index.sqlite")
}

// offPeakRoDSN 只读 DSN：analyze.RoDSN 同式转义，busy_timeout 降 200ms
// （与 offPeakBusyTimeout 同值）。
func offPeakRoDSN(path string) string {
	p := strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").
		Replace(filepath.ToSlash(path))
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)",
		p, offPeakBusyTimeout.Milliseconds())
}

// usageOffPeakAgg 聚合请求窗（winStart=窗口首日 00:00 本地，右端=now——
// model_usage 可有快照未覆盖的当日行）内闲时任务消耗。返回 off_peak 聚合
// 与窗口全量请求数（non_off_peak.requests 差集分子）；ok=false=两整节省略。
func (a *API) usageOffPeakAgg(winStart time.Time) (op usageOffPeakJSON, winRequests int64, ok bool) {
	if a.zcodeDB == "" {
		return op, 0, false
	}
	winEnd := time.Now()

	// ① tasks-index 拉窗口（status 任意：completed/failed/running 都算闲时
	// 消耗；ended_at 空=started+3h 兜底同 stale 口径）。
	tdb, err := sql.Open("sqlite", offPeakRoDSN(offPeakTasksIndexPath(a.zcodeDB)))
	if err != nil {
		return op, 0, false
	}
	defer tdb.Close()
	tdb.SetMaxOpenConns(1)
	rows, err := tdb.Query(`SELECT session_id, started_at, ended_at FROM off_peak_tasks`)
	if err != nil {
		return op, 0, false
	}
	defer rows.Close()
	type taskWin struct {
		sid  string
		s, e time.Time
	}
	var wins []taskWin
	for rows.Next() {
		// session_id/started_at 均可空：ZCode 排队中的闲时任务（status=queued
		// 尚未开始）两列均为 NULL。必须按 NullString 扫——直接扫进 string
		// 会因 NULL 报错，把 off_peak/non_off_peak 两整节一起 fail-open 吞掉。
		var sid sql.NullString
		var started, ended sql.NullInt64
		if err := rows.Scan(&sid, &started, &ended); err != nil {
			return op, 0, false
		}
		if !sid.Valid || sid.String == "" || !started.Valid || started.Int64 <= 0 {
			continue // 残缺行（无起点无法归属）跳过，不拖垮整节
		}
		s := time.UnixMilli(started.Int64)
		e := s.Add(offPeakEndedFallback)
		if ended.Valid && ended.Int64 > 0 {
			e = time.UnixMilli(ended.Int64)
		}
		if e.Before(s) {
			continue // 脏数据 ended<started：零长窗口
		}
		if s.Before(winStart) { // 与请求窗相交裁剪（首日 00:00 本地 ~ now）
			s = winStart
		}
		if e.After(winEnd) {
			e = winEnd
		}
		if !s.Before(e) {
			continue // 与请求窗不相交（或裁后零长）
		}
		wins = append(wins, taskWin{sid.String, s, e})
	}
	if err := rows.Err(); err != nil {
		return op, 0, false
	}

	// ② ZCode db 逐窗口聚合累加（单连接复用；COUNT(DISTINCT turn_id) 为计划
	// 契约聚合位，输出形状暂无对应键，扫出不序列化）。
	// 子代理归并（2026-10-21 对账修正）：闲时任务派发的子代理（scout/coder
	// 等）请求挂在独立 sess_subagent_* 会话下，仅按任务 session_id 聚合会漏
	// 掉整段子代理消耗——session 表 parent_id 链（usage_live.subagentParentMap
	// 同源）把子代理行归并进父任务窗口；映射不可达=按原 id 退化（fail-open）。
	// sessions 仍按父任务会话计数（子代理不重复计）。
	zdb, err := sql.Open("sqlite", offPeakRoDSN(a.zcodeDB))
	if err != nil {
		return op, 0, false
	}
	defer zdb.Close()
	zdb.SetMaxOpenConns(1)
	parentMap := subagentParentMap(zdb)
	childrenOf := map[string][]string{}
	if parentMap != nil {
		for child := range parentMap {
			if root := focusRoot(child, parentMap); root != child {
				childrenOf[root] = append(childrenOf[root], child)
			}
		}
	}
	sessSeen := map[string]bool{}
	for _, w := range wins {
		sids := append([]string{w.sid}, childrenOf[w.sid]...)
		ph := strings.Repeat("?,", len(sids)-1) + "?"
		args := make([]any, 0, len(sids)+2)
		for _, s := range sids {
			args = append(args, s)
		}
		args = append(args, w.s.UnixMilli(), w.e.UnixMilli(), offPeakProviderPattern) // 窗内且走闲时票才算
		var in, out, cr, req, turns int64
		if err := zdb.QueryRow(
			`SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			        COALESCE(SUM(cache_read_input_tokens),0), COUNT(*), COUNT(DISTINCT turn_id)
			 FROM model_usage
			 WHERE session_id IN (`+ph+`) AND started_at>=? AND started_at<=? AND provider_id LIKE ?`,
			args...).Scan(&in, &out, &cr, &req, &turns); err != nil {
			return op, 0, false
		}
		op.In += in
		op.Out += out
		op.CacheRead += cr
		op.Requests += req
		if !sessSeen[w.sid] { // sessions=distinct session_id，跨窗口去重
			sessSeen[w.sid] = true
			op.Sessions++
		}
	}

	// ③ 窗口全量请求数（零窗口也查：non_off_peak.requests 差集保持同源一致）。
	if err := zdb.QueryRow(
		`SELECT COUNT(*) FROM model_usage WHERE started_at>=? AND started_at<=?`,
		winStart.UnixMilli(), winEnd.UnixMilli()).Scan(&winRequests); err != nil {
		return op, 0, false
	}
	op.Tasks = int64(len(wins))
	return op, winRequests, true
}
