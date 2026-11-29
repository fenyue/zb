// guardbump.go：围栏命中聚合 bump 闭环（B2 设计定稿 5，task/2026-09-14-
// zb-guard规则扩展与观测闭环.md）。integrate 每日末段：聚合当日
// guard-hits 按 rule 计数 → 对带 lesson_id 的规则（内置清单常量映射+
// user_rules 与 hints）调既有 bump 通道 → 每日每 (rule,lesson) 对至多
// 一次（幂等状态文件）→ runs note 记 "bumped: R-pyc#147 x3" 样式。
// 全程 fail-open：任何失败跳过该对/记日志，绝不影响 integrate 主流程成败。
//
// bump 通道选型：store.BumpLesson 进程内直调（而非 exec 自身 CLI）——
// 理由：①同进程免 zb CLI 路径解析/权限/工作目录三重不确定性（headless
// 场景下 os.Executable 同样可用但多一次进程冷启动 ~50ms×N 对）；②错误
// 处理走 Go error 而非解析子进程 stderr，fail-open 判定可靠；③写路径
// 仍是 store.PutEntry 单事务单入口（BumpLesson 内部即走该路径，不变量
// 不破）。ops 包直依赖 store 有 exporter.go 先例。

package ops

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"zb/internal/guard"
	"zb/internal/store"
)

// guardBumpStateFile 幂等状态文件名（数据根下，与 guard-hits.jsonl 同级）。
const guardBumpStateFile = "guard-bump-state.json"

// guardBumpState 记当日已 bump 的 rule 集合。一规则至多一个 lesson_id
// （UserRule/Hint 均单值字段），per-rule 去重即 per-(rule,lesson) 去重；
// Date 跨日即整体重置（新的一天重新允许 bump——hits 聚合窗同为当日，
// 语义闭环：当天命中的规则当天最多记一次）。
type guardBumpState struct {
	Date string          `json:"date"`
	Done map[string]bool `json:"done"`
}

// loadGuardBumpState 读幂等状态；文件缺失/坏 JSON/跨日一律返回零值当日
// 状态（fail-open：宁可漏 bump 不重复 bump）。
func loadGuardBumpState(dataRoot, today string) guardBumpState {
	var st guardBumpState
	b, err := os.ReadFile(filepath.Join(dataRoot, guardBumpStateFile))
	if err != nil {
		return guardBumpState{Date: today, Done: map[string]bool{}}
	}
	if err := json.Unmarshal(b, &st); err != nil || st.Date != today || st.Done == nil {
		return guardBumpState{Date: today, Done: map[string]bool{}}
	}
	return st
}

// saveGuardBumpState 原子写幂等状态（失败仅记日志——下次重跑最多多 bump
// 计数一次，无数据损坏面）。
func saveGuardBumpState(dataRoot string, st guardBumpState, logf func(string, ...any)) {
	b, err := json.Marshal(st)
	if err != nil {
		logf("guard bump 状态序列化失败（幂等降级）: %v", err)
		return
	}
	if err := atomicWrite(filepath.Join(dataRoot, guardBumpStateFile), append(b, '\n'), 0o644); err != nil {
		logf("guard bump 状态落盘失败（幂等降级）: %v", err)
	}
}

// guardBumpDayCounts 聚合当日 guard-hits 按 rule 计数（含 deny/ask/hint
// 全 action——A8 hint 命中同参与聚合，B2 契约）。文件缺失/坏行跳过；
// 探针自测命中（probe=true）排除，防污染 lessons bump 计数。
func guardBumpDayCounts(dataRoot string, today string) map[string]int {
	counts := map[string]int{}
	b, err := os.ReadFile(filepath.Join(dataRoot, guard.HitsFile))
	if err != nil {
		return counts
	}
	for _, line := range splitLines(b) {
		var h struct {
			TS    string `json:"ts"`
			Rule  string `json:"rule"`
			Probe bool   `json:"probe"`
		}
		if err := json.Unmarshal(line, &h); err != nil || h.Rule == "" {
			continue // 坏行跳过（fail-open）
		}
		if h.Probe {
			continue // 探针命中不计入 bump（与 obsreport 同口径）
		}
		ts, err := time.Parse(time.RFC3339, h.TS)
		if err != nil || ts.In(time.Local).Format("2006-01-02") != today {
			continue // 非当日（聚合窗=当天本地时区）
		}
		counts[h.Rule]++
	}
	return counts
}

// splitLines 按换行切并去空白行（返回的切片元素是原行内容）。
func splitLines(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			if line := trimSpaceBytes(b[start:i]); len(line) > 0 {
				out = append(out, line)
			}
			start = i + 1
		}
	}
	if line := trimSpaceBytes(b[start:]); len(line) > 0 {
		out = append(out, line)
	}
	return out
}

func trimSpaceBytes(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\r' || b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	return b
}

// lessonRefByRule 提取 rule→lesson 编号映射：内置清单（BuiltinRules 的
// LessonID 常量映射，修复轮 ③——R-pyc#147/R-taskkill#175/R-redirect-src#180，
// 不依赖规则文件可读）+ 规则文件 user_rules 与 hints 两侧（文件缺失/坏
// JSON 时只剩内置面，fail-open）。
func lessonRefByRule(dataRoot string) map[string]int {
	out := map[string]int{}
	for _, b := range guard.BuiltinRules() {
		if b.LessonID != nil {
			out[b.ID] = *b.LessonID
		}
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		return out
	}
	for _, r := range rf.UserRules {
		if r.LessonID != nil {
			out[r.ID] = *r.LessonID
		}
	}
	for _, h := range rf.Hints {
		if h.LessonID != nil {
			out[h.ID] = *h.LessonID
		}
	}
	return out
}

// guardBump 是 Runner 集成入口（integrate 末段调用）：聚合当日命中→
// 对未处理的带 lesson 规则逐对 bump→更新幂等状态→返回 note 片段
// （"bumped: R-pyc#147 x3; H-001#166 x2" 样式；无 bump 返回空串——
// 天天空 note 是噪音）。IndexDB 为空（统计源缺席）时降级跳过。
func (r *Runner) guardBump(now time.Time) string {
	if r.IndexDB == "" {
		return "" // 无库路径=无 bump 面（zkb 相关面缺席即降级跳过，与 integrate 引擎统计源缺席同精神）
	}
	dataRoot := filepath.Dir(r.Dirs.Root) // ops root 之父=数据根（同 guardHitsPath 推导）
	today := now.Format("2006-01-02")
	logf := func(f string, v ...any) { r.logger().Printf(f, v...) }

	refs := lessonRefByRule(dataRoot)
	if len(refs) == 0 {
		return "" // 防御分支：内置常量映射恒在，实际不可达（保留零开销退出语义）
	}
	counts := guardBumpDayCounts(dataRoot, today)
	if len(counts) == 0 {
		return "" // 当日无任何命中
	}
	st := loadGuardBumpState(dataRoot, today)

	// shard 解析 + 重复计数：schema v2 起 ref 允许重复（双机各自取号/导入撞号），
	// 规则只记住 lesson 编号而无 entry_id——编号命中多条时无法判定目标，必须
	// 跳过而非任取一条（fail-open，见下方 refCount 判定）。
	s, err := store.Open(filepath.Dir(r.IndexDB))
	if err != nil {
		logf("guard bump 开库失败（跳过本轮）: %v", err)
		return ""
	}
	defer s.Close()
	shardByRef := map[string]string{}
	refCount := map[string]int{}
	entries, err := s.ListEntries(store.KindLesson)
	if err != nil {
		logf("guard bump 列 lessons 失败（跳过本轮）: %v", err)
		return ""
	}
	for _, e := range entries {
		shardByRef[e.Ref] = e.Shard
		refCount[e.Ref]++
	}

	var parts []string
	for rule, ref := range refs {
		n := counts[rule]
		if n == 0 || st.Done[rule] {
			continue // 当日无命中或已 bump（幂等）
		}
		refStr := fmt.Sprintf("%d", ref)
		shard, ok := shardByRef[refStr]
		if !ok {
			logf("guard bump：规则 %s 的 lesson #%d 不存在（跳过）", rule, ref)
			continue
		}
		// 编号命中多条（ref 重复）：无 entry_id 可定位，记日志跳过该对
		// （fail-open；BumpLesson 侧亦 fail-closed，双保险防误 bump）。
		if cnt := refCount[refStr]; cnt > 1 {
			logf("guard bump：规则 %s 的 lesson #%d 命中 %d 条（ref 重复，无法唯一确定目标；跳过）", rule, ref, cnt)
			continue
		}
		if _, err := s.BumpLesson(shard, refStr, now); err != nil {
			logf("guard bump：规则 %s bump %s#%d 失败（fail-open 跳过）: %v", rule, shard, ref, err)
			continue // 单对失败不拖垮其余对
		}
		st.Done[rule] = true
		parts = append(parts, fmt.Sprintf("%s#%d x%d", rule, ref, n))
	}
	if len(parts) == 0 {
		return ""
	}
	// note 段稳定序（map 迭代随机，防 runs.jsonl diff 噪音）。
	sort.Strings(parts)
	saveGuardBumpState(dataRoot, st, logf)
	return "bumped: " + strings.Join(parts, "; ")
}
