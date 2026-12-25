package ledger

// 进度台账读层（2026-12-25 REQ-019）：功能点×轮次、功能点变化记录、项目
// 时间线三个只读接口的数据组装与中文描述生成。全部只读短开（OpenReadOnly），
// 库缺失/损坏/缺表一律上抛错误由 HTTP 层转 200+error 占位（库缺失 404 由
// HTTP 层先判）。
//
// 关键不变量：
//   - 轮次编号：新轮次（test_runs 表）∪ 历史推算轮次（payload 无 run_id 的
//     test_run 事件）∪ 同步补录轮次（payload 有 run_id 但 test_runs 无行），
//     按 ts 升序统一编号 round=1..N；
//   - 历史推算确定性：按 commit 分组、组内按 seq，用例编号可解析时按「编号
//     ≤ 上一条 或 间隔 >120 秒」开新组（编号回退即新一轮，编号递增的慢用例
//     不拆轮）；编号解析不出时退回「同一用例再次出现」；范围未知标
//     scope=legacy；同库同结果；
//   - 时间线每轮一条（不逐用例刷屏），seq 取该轮最小事件 seq（含零结果轮次
//     的锚点事件）；seq==0 的轮次不进时间线（轮次表照常有它）；按 (ts DESC,
//     seq DESC) 排序，游标 before_ts+before_seq（响应给 next_before_ts/seq）；
//   - 按项视图（最近变化/变化记录）不收录 migrate/checkpoint（续接点）噪音，
//     它们只保留在项目时间线里；
//   - 单条事件 payload 解析失败跳过该条，不让整个请求失败；
//   - /trace 整页固定 9 条 SQL（表存在性 1 条合并 + meta/reqs/bugs/testcases/
//     test_runs/test_results/events/trace_intakes 8 条数据）；
//   - git 历史补全结果进程内缓存 10 秒（按项目根，single-flight，失败不缓存）；
//     时间线接口不走 git 补全。

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	legacyGapSeconds   = 120
	timelineDefault    = 100
	timelineMaxLimit   = 200
	changeNoteMaxRunes = 100
	changeSubjMaxRunes = 80
	changeCPMaxRunes   = 80
	shortSHALen        = 7
	gitLogTimeout      = 5 * time.Second
	gitWaitDelay       = time.Second
	gitFilesMax        = 200
	// gitShowBatchMax 单次 git show 的 sha 个数上限（Windows 命令行长度约束）。
	gitShowBatchMax = 200
	// traceSchemaVersion 读层要求的最低库结构版本（v6=test_runs/test_results）。
	traceSchemaVersion = 6
)

// 读层专用枚举值（写路径不接受外部写入，故不放 trace_run.go 的写入枚举）。
const (
	// RunScopeLegacy 历史推算/同步补录轮次的范围：真实范围未知，不能当全量。
	RunScopeLegacy = "legacy"
	// TriggerSynced 同步补录轮次（对端同步来带 run_id 但本库 test_runs 无行）。
	TriggerSynced = "synced"
)

// ---- 接口 JSON 契约结构（字段名=前后端唯一依据，勿改） ----

// TraceReqTests 功能点用例汇总。
type TraceReqTests struct {
	Total   int    `json:"total"`
	Auto    int    `json:"auto"`
	Manual  int    `json:"manual"`
	Pass    int    `json:"pass"`
	Fail    int    `json:"fail"`
	Pending int    `json:"pending"`
	LastRun string `json:"last_run"`
}

// TraceCommitRef 最近关联提交摘要。
type TraceCommitRef struct {
	SHA     string `json:"sha"`
	Short   string `json:"short"`
	Ts      string `json:"ts"`
	Subject string `json:"subject"`
}

// TraceLastChange 功能点最近一条变化（精简形态）。
type TraceLastChange struct {
	Ts     string `json:"ts"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Round  int    `json:"round"`
	Commit string `json:"commit"`
}

// TraceReqRow 功能点行（接口一 reqs[]/bugs[] 元素）。
type TraceReqRow struct {
	ID          string           `json:"id"`
	Title       string           `json:"title"`
	Status      string           `json:"status"`
	StatusLabel string           `json:"status_label"`
	Detail      string           `json:"detail"`
	CreatedAt   string           `json:"created_at"`
	UpdatedAt   string           `json:"updated_at"`
	Deliverable string           `json:"deliverable"`
	Source      string           `json:"source"`
	Tests       TraceReqTests    `json:"tests"`
	CommitCount int              `json:"commit_count"`
	LastCommit  *TraceCommitRef  `json:"last_commit"`
	LastChange  *TraceLastChange `json:"last_change"`
}

// TraceRunView 测试轮次（接口一 runs[] 元素）。
type TraceRunView struct {
	ID           string `json:"id"`
	Round        int    `json:"round"`
	Ts           string `json:"ts"`
	Commit       string `json:"commit"`
	Scope        string `json:"scope"`
	ScopeID      string `json:"scope_id"`
	Trigger      string `json:"trigger"`
	TriggerLabel string `json:"trigger_label"`
	Total        int    `json:"total"`
	Pass         int    `json:"pass"`
	Fail         int    `json:"fail"`
	Skipped      int    `json:"skipped"`
	DurationMs   int64  `json:"duration_ms"`
	Legacy       bool   `json:"legacy"`
}

// TraceResultView 稀疏结果（只列执行过的用例）。
type TraceResultView struct {
	RunID  string `json:"run_id"`
	Round  int    `json:"round"`
	ReqID  string `json:"req_id"`
	TestID string `json:"test_id"`
	Status string `json:"status"`
}

// TraceTestView 用例行（接口一 tests[] 元素）。
type TraceTestView struct {
	ID         string `json:"id"`
	ReqID      string `json:"req_id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	LastRun    string `json:"last_run"`
	LastCommit string `json:"last_commit"`
	Cmd        string `json:"cmd"`
	Expect     string `json:"expect"`
	LastRound  int    `json:"last_round"`
}

// TraceTestDetail 用例行（接口二 tests[]，多 cmd/expect）。
type TraceTestDetail struct {
	ID         string `json:"id"`
	ReqID      string `json:"req_id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	LastRun    string `json:"last_run"`
	LastCommit string `json:"last_commit"`
	Cmd        string `json:"cmd"`
	Expect     string `json:"expect"`
}

// TraceKindCount 时间线类型与数量。
type TraceKindCount struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

// TracePageCounts 接口一 counts。
type TracePageCounts struct {
	Reqs        int `json:"reqs"`
	Bugs        int `json:"bugs"`
	Tests       int `json:"tests"`
	Commits     int `json:"commits"`
	IntakesOpen int `json:"intakes_open"`
	Rounds      int `json:"rounds"`
}

// TracePage 接口一响应。
type TracePage struct {
	ID            string            `json:"id"`
	Root          string            `json:"root"`
	SchemaVersion string            `json:"schema_version"`
	Reqs          []TraceReqRow     `json:"reqs"`
	Bugs          []TraceReqRow     `json:"bugs"`
	Runs          []TraceRunView    `json:"runs"`
	Results       []TraceResultView `json:"results"`
	Tests         []TraceTestView   `json:"tests"`
	Kinds         []TraceKindCount  `json:"kinds"`
	Gate          *TraceGateState   `json:"gate"`
	Counts        TracePageCounts   `json:"counts"`
	Error         string            `json:"error"`
}

// TraceReqCommit 功能点关联提交（带快照状态与用例通过数）。
type TraceReqCommit struct {
	SHA        string   `json:"sha"`
	Short      string   `json:"short"`
	Ts         string   `json:"ts"`
	Subject    string   `json:"subject"`
	Files      []string `json:"files"`
	TestsPass  int      `json:"tests_pass"`
	TestsTotal int      `json:"tests_total"`
	StatusAt   string   `json:"status_at"`
	Via        string   `json:"via"`
}

// TraceChange 功能点变化记录（接口二 changes[] 元素）。
type TraceChange struct {
	Seq    int64  `json:"seq"`
	Ts     string `json:"ts"`
	Kind   string `json:"kind"`
	Label  string `json:"label"`
	Text   string `json:"text"`
	Round  int    `json:"round"`
	Commit string `json:"commit"`
}

// TraceReqRoundResult 某功能点在某轮里的一条用例结果。
type TraceReqRoundResult struct {
	TestID     string `json:"test_id"`
	Status     string `json:"status"`
	RC         int    `json:"rc"`
	DurationMs int64  `json:"duration_ms"`
	Output     string `json:"output"`
	Ts         string `json:"ts"`
}

// TraceReqRound 执行过该功能点用例的轮次（接口二 rounds[] 元素）。
type TraceReqRound struct {
	ID           string                `json:"id"`
	Round        int                   `json:"round"`
	Ts           string                `json:"ts"`
	Commit       string                `json:"commit"`
	Scope        string                `json:"scope"`
	Trigger      string                `json:"trigger"`
	TriggerLabel string                `json:"trigger_label"`
	Total        int                   `json:"total"`
	Pass         int                   `json:"pass"`
	Fail         int                   `json:"fail"`
	Results      []TraceReqRoundResult `json:"results"`
}

// TraceReqDetail 接口二响应。
type TraceReqDetail struct {
	Req     *TraceReqRow      `json:"req"`
	Tests   []TraceTestDetail `json:"tests"`
	Commits []TraceReqCommit  `json:"commits"`
	Changes []TraceChange     `json:"changes"`
	Rounds  []TraceReqRound   `json:"rounds"`
	Error   string            `json:"error"`
}

// TraceTimelineItem 项目时间线条目（接口三 items[] 元素）。
type TraceTimelineItem struct {
	Seq     int64    `json:"seq"`
	Ts      string   `json:"ts"`
	Kind    string   `json:"kind"`
	Label   string   `json:"label"`
	ItemID  string   `json:"item_id"`
	ItemIDs []string `json:"item_ids"`
	Text    string   `json:"text"`
	Round   int      `json:"round"`
	Commit  string   `json:"commit"`
}

// TraceTimelinePage 接口三响应。NextBeforeTs/NextBeforeSeq=本页最后一条的
// (ts, seq)，more=true 时作为下一页 before_ts/before_seq 游标。
type TraceTimelinePage struct {
	Items         []TraceTimelineItem `json:"items"`
	More          bool                `json:"more"`
	NextBeforeTs  string              `json:"next_before_ts"`
	NextBeforeSeq int64               `json:"next_before_seq"`
	Error         string              `json:"error"`
}

// ---- 空值占位（坏库/缺表时 200+error，顶层键齐全） ----

// EmptyTracePage 接口一错误占位（顶层键齐全的空值）。
func EmptyTracePage(id, errMsg string) *TracePage {
	return &TracePage{
		ID: id, Reqs: []TraceReqRow{}, Bugs: []TraceReqRow{}, Runs: []TraceRunView{},
		Results: []TraceResultView{}, Tests: []TraceTestView{}, Kinds: []TraceKindCount{},
		Error: errMsg,
	}
}

// EmptyTraceReqDetail 接口二错误占位。
func EmptyTraceReqDetail(errMsg string) *TraceReqDetail {
	return &TraceReqDetail{
		Tests: []TraceTestDetail{}, Commits: []TraceReqCommit{}, Changes: []TraceChange{},
		Rounds: []TraceReqRound{}, Error: errMsg,
	}
}

// EmptyTraceTimelinePage 接口三错误占位。
func EmptyTraceTimelinePage(errMsg string) *TraceTimelinePage {
	return &TraceTimelinePage{Items: []TraceTimelineItem{}, Error: errMsg}
}

// ---- 内部统一模型 ----

type runResult struct {
	TestID, ReqID, Status string
	RC                    int
	DurationMs            int64
	Output, Ts            string
}

type runView struct {
	ID          string
	Ts          string
	Commit      string
	Scope       string
	ScopeID     string
	Trigger     string
	Total       int
	Pass        int
	Fail        int
	Skipped     int
	DurationMs  int64
	Fingerprint string
	Legacy      bool
	Seq         int64
	Round       int
	Results     []runResult
}

type commitInfo struct {
	Seq     int64
	SHA     string
	Short   string
	Ts      string
	Subject string
	Items   []string
	Files   []string
	FromGit bool // true=仅来自 git 历史补全（无提交快照事件）
}

type traceCore struct {
	root          string
	schemaVer     string
	gate          *TraceGateState
	reqs          []Req
	bugs          []Bug
	tests         []TestCase
	testReq       map[string]string
	events        []Event    // seq 升序
	parsed        []evParsed // 与 events 对齐的事件中文描述缓存（避免每功能点重复解析）
	intakes       map[int64]string
	intakesOpen   int
	runs          []*runView // ts 升序，Round 已编号
	commits       []*commitInfo
	commitBySHA   map[string]*commitInfo
	commitByShort map[string]*commitInfo
}

// ---- 公共读入口 ----

// ReadTracePage 接口一：功能点×轮次整页数据（只读短开）。
func ReadTracePage(dbPath string) (*TracePage, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	c, err := loadTraceCore(db, true)
	if err != nil {
		return nil, err
	}
	items := c.buildTimelineItems()
	reqs := make([]TraceReqRow, 0, len(c.reqs))
	for _, r := range c.reqs {
		reqs = append(reqs, c.buildReqRow(r.ID, r.Title, r.Status, r.Detail, r.CreatedAt, r.UpdatedAt))
	}
	bugs := make([]TraceReqRow, 0, len(c.bugs))
	for _, b := range c.bugs {
		bugs = append(bugs, c.buildReqRow(b.ID, b.Title, b.Status, b.Detail, b.CreatedAt, b.UpdatedAt))
	}
	runs := make([]TraceRunView, 0, len(c.runs))
	results := []TraceResultView{}
	// 用例最近结果所在轮次：runs 已按 ts 升序编号，后写覆盖即最近一轮
	lastRound := make(map[string]int, len(c.tests))
	for _, r := range c.runs {
		runs = append(runs, r.view())
		for _, res := range r.Results {
			results = append(results, TraceResultView{
				RunID: r.ID, Round: r.Round, ReqID: res.ReqID, TestID: res.TestID, Status: res.Status,
			})
			lastRound[res.TestID] = r.Round
		}
	}
	tests := make([]TraceTestView, 0, len(c.tests))
	for _, t := range c.tests {
		tests = append(tests, TraceTestView{
			ID: t.ID, ReqID: t.ReqID, Title: t.Title, Kind: t.Kind, Status: t.Status,
			LastRun: t.LastRun, LastCommit: t.LastCommit,
			Cmd: t.Cmd, Expect: t.Expect, LastRound: lastRound[t.ID],
		})
	}
	return &TracePage{
		Root: c.root, SchemaVersion: c.schemaVer,
		Reqs: reqs, Bugs: bugs, Runs: runs, Results: results, Tests: tests,
		Kinds: kindCounts(items), Gate: c.gate,
		Counts: TracePageCounts{
			Reqs: len(c.reqs), Bugs: len(c.bugs), Tests: len(c.tests),
			Commits: countTraceCommits(c.commits), IntakesOpen: c.intakesOpen, Rounds: len(c.runs),
		},
		Error: "",
	}, nil
}

// ReadTraceReqDetail 接口二：单功能点详情（只读短开）。REQ 不存在返回
// 200 语义的 Error 字段（不返回 Go error）。
func ReadTraceReqDetail(dbPath, reqID string) (*TraceReqDetail, error) {
	reqID = strings.ToUpper(strings.TrimSpace(reqID))
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	c, err := loadTraceCore(db, true)
	if err != nil {
		return nil, err
	}
	var row *TraceReqRow
	for _, r := range c.reqs {
		if r.ID == reqID {
			v := c.buildReqRow(r.ID, r.Title, r.Status, r.Detail, r.CreatedAt, r.UpdatedAt)
			row = &v
			break
		}
	}
	if row == nil {
		for _, b := range c.bugs {
			if b.ID == reqID {
				v := c.buildReqRow(b.ID, b.Title, b.Status, b.Detail, b.CreatedAt, b.UpdatedAt)
				row = &v
				break
			}
		}
	}
	if row == nil {
		out := EmptyTraceReqDetail(reqID + " 不存在")
		return out, nil
	}
	tests := make([]TraceTestDetail, 0)
	for _, t := range c.tests {
		if t.ReqID != reqID {
			continue
		}
		tests = append(tests, TraceTestDetail{
			ID: t.ID, ReqID: t.ReqID, Title: t.Title, Kind: t.Kind, Status: t.Status,
			LastRun: t.LastRun, LastCommit: t.LastCommit, Cmd: t.Cmd, Expect: t.Expect,
		})
	}
	snaps, err := loadSnapshotStates(db)
	if err != nil {
		return nil, err
	}
	commits := make([]TraceReqCommit, 0)
	reqCommits := c.reqCommits(reqID)
	gitSHAs := make([]string, 0, len(reqCommits))
	for _, ci := range reqCommits {
		// 按 git 历史补记的提交事件自带文件清单，不再回查 git
		if ci.FromGit && len(ci.Files) == 0 {
			gitSHAs = append(gitSHAs, ci.SHA)
		}
	}
	gitFiles := gitShowFiles(c.root, gitSHAs)
	for _, ci := range reqCommits {
		if ci.FromGit {
			files := ci.Files
			if len(files) == 0 {
				files = gitFiles[ci.SHA]
			}
			commits = append(commits, TraceReqCommit{
				SHA: ci.SHA, Short: ci.Short, Ts: ci.Ts, Subject: ci.Subject,
				// 契约：无快照的 git 补全提交用 -1/-1 表示「未测/未知」（页面显示「—」）
				Files: nonNilStrings(files), TestsPass: -1, TestsTotal: -1, StatusAt: "", Via: "git",
			})
			continue
		}
		tp, tt, st := -1, -1, ""
		if state, ok := snaps[ci.SHA]; ok {
			for _, sr := range state.Reqs {
				if sr.ID == reqID {
					tp, tt, st = sr.TestPass, sr.TestTotal, sr.Status
					break
				}
			}
		}
		commits = append(commits, TraceReqCommit{
			SHA: ci.SHA, Short: ci.Short, Ts: ci.Ts, Subject: ci.Subject,
			Files: nonNilStrings(ci.Files), TestsPass: tp, TestsTotal: tt, StatusAt: st, Via: "snapshot",
		})
	}
	rounds := make([]TraceReqRound, 0)
	for _, r := range c.runs {
		var results []TraceReqRoundResult
		for _, res := range r.Results {
			if res.ReqID != reqID {
				continue
			}
			results = append(results, TraceReqRoundResult{
				TestID: res.TestID, Status: res.Status, RC: res.RC,
				DurationMs: res.DurationMs, Output: res.Output, Ts: res.Ts,
			})
		}
		if len(results) == 0 {
			continue
		}
		rounds = append(rounds, TraceReqRound{
			ID: r.ID, Round: r.Round, Ts: r.Ts, Commit: r.Commit, Scope: r.Scope,
			Trigger: r.Trigger, TriggerLabel: runTriggerLabel(r.Trigger),
			Total: r.Total, Pass: r.Pass, Fail: r.Fail, Results: results,
		})
	}
	return &TraceReqDetail{
		Req: row, Tests: tests, Commits: commits,
		Changes: c.buildChanges(reqID), Rounds: rounds, Error: "",
	}, nil
}

// parseTraceTs 解析时间线展示时间（RFC3339Nano：库内小数位长度不一，不能按
// 字符串比较）；解析失败返回零时间（排到最早）。
func parseTraceTs(ts string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ts))
	if err != nil {
		return time.Time{}
	}
	return t
}

// ReadTraceTimeline 接口三：项目时间线（按 (ts DESC, seq DESC) 时间倒序 + kinds
// 过滤 + 游标分页）。kinds 逗号分隔，空/非法值按全部；limit 1..200 缺省 100。
//
// 游标语义：
//   - beforeTs（RFC3339Nano）给出且合法：返回 (ts, seq) 严格小于 (beforeTs,
//     beforeSeq) 的条目，即 ts < beforeTs，或 ts == beforeTs 且 seq < beforeSeq
//     （beforeSeq<=0 时同 ts 条目一律排除，等价于只按 ts 翻页）；
//   - 只给 beforeSeq 不给 beforeTs（或 beforeTs 非法）：保持旧语义 seq < beforeSeq，
//     但排序仍按时间；
//   - 都不给：首页。
func ReadTraceTimeline(dbPath, kindsCSV string, limit int, beforeSeq int64, beforeTs string) (*TraceTimelinePage, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// 时间线不需要提交关联，跳过 git 历史补全（省每次请求 ~140ms）
	c, err := loadTraceCore(db, false)
	if err != nil {
		return nil, err
	}
	all := c.buildTimelineItems() // (ts, seq) 降序
	filter := parseTimelineKinds(kindsCSV)
	if limit <= 0 {
		limit = timelineDefault
	}
	if limit > timelineMaxLimit {
		limit = timelineMaxLimit
	}
	useTs := false
	var cursorTs time.Time
	if strings.TrimSpace(beforeTs) != "" {
		if t, perr := time.Parse(time.RFC3339Nano, strings.TrimSpace(beforeTs)); perr == nil {
			useTs = true
			cursorTs = t
		}
		// 非法 before_ts 忽略：有 before_seq 按旧语义，否则回落首页
	}
	filtered := make([]TraceTimelineItem, 0, len(all))
	for _, it := range all {
		if useTs {
			itTs := parseTraceTs(it.Ts)
			if itTs.After(cursorTs) {
				continue
			}
			if itTs.Equal(cursorTs) && it.Seq >= beforeSeq {
				continue
			}
		} else if beforeSeq > 0 && it.Seq >= beforeSeq {
			continue
		}
		if len(filter) > 0 && !filter[it.Kind] {
			continue
		}
		filtered = append(filtered, it)
	}
	more := len(filtered) > limit
	if more {
		filtered = filtered[:limit]
	}
	page := &TraceTimelinePage{Items: filtered, More: more, Error: ""}
	if n := len(filtered); n > 0 {
		page.NextBeforeTs = filtered[n-1].Ts
		page.NextBeforeSeq = filtered[n-1].Seq
	}
	return page, nil
}

// ---- 核心加载 ----

// requiredTraceTables v6 读面必需表（缺表按版本区分旧库提示与损坏提示）。
var requiredTraceTables = []string{"reqs", "bugs", "events", "testcases", "test_runs", "test_results"}

// missingTraceTables 一次查询取全部必需表的存在性（原 6 次 tableExists 合并成 1 条 SQL）。
func missingTraceTables(db *sql.DB) ([]string, error) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(requiredTraceTables)), ",")
	args := make([]any, len(requiredTraceTables))
	for i, name := range requiredTraceTables {
		args[i] = name
	}
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	present := make(map[string]bool, len(requiredTraceTables))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	missing := make([]string, 0, len(requiredTraceTables))
	for _, name := range requiredTraceTables {
		if !present[name] {
			missing = append(missing, name)
		}
	}
	return missing, nil
}

// loadTraceCore 加载读层统一模型；withGit=false 跳过 git 历史补全（时间线用）。
func loadTraceCore(db *sql.DB, withGit bool) (*traceCore, error) {
	c := &traceCore{
		testReq:       map[string]string{},
		intakes:       map[int64]string{},
		commitBySHA:   map[string]*commitInfo{},
		commitByShort: map[string]*commitInfo{},
	}
	// 1) meta
	rows, err := db.Query(`SELECT key,value FROM meta WHERE key IN ('project_root','schema_version','trace_gate')`)
	if err != nil {
		return nil, err
	}
	meta := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return nil, err
		}
		meta[k] = v
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	c.root = meta["project_root"]
	if c.root == "" {
		return nil, fmt.Errorf("meta.project_root 缺失（非台账库或库损坏）")
	}
	c.schemaVer = meta["schema_version"]
	if raw := strings.TrimSpace(meta["trace_gate"]); raw != "" {
		var g TraceGateState
		if json.Unmarshal([]byte(raw), &g) == nil {
			c.gate = &g
		}
	}
	// 缺表按版本给可执行提示：旧版本库（<v6）引导跑一条写命令自动升级；已是
	// v6 还缺表才是库结构损坏。
	missing, err := missingTraceTables(db)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		verNum, verErr := strconv.Atoi(strings.TrimSpace(c.schemaVer))
		if verErr != nil {
			return nil, fmt.Errorf("台账库版本号缺失或非法（schema_version=%q），库结构不完整或已损坏，请运行 zb doctor", c.schemaVer)
		}
		if verNum < traceSchemaVersion {
			return nil, fmt.Errorf("台账库还是旧版本（v%d）：在项目里运行任意一条写命令（如 zb trace run 或 zb ledger list）即可自动升级，刷新本页即可", verNum)
		}
		return nil, fmt.Errorf("库结构不完整或已损坏（缺表 %s），请运行 zb doctor", strings.Join(missing, ", "))
	}
	// 2) reqs
	if err := queryRows(db, `SELECT id,title,source,status,deliverable,detail,created_at,updated_at FROM reqs ORDER BY id`,
		func(r *sql.Rows) error {
			var v Req
			if err := r.Scan(&v.ID, &v.Title, &v.Source, &v.Status, &v.Deliverable, &v.Detail, &v.CreatedAt, &v.UpdatedAt); err != nil {
				return err
			}
			c.reqs = append(c.reqs, v)
			return nil
		}); err != nil {
		return nil, err
	}
	// 3) bugs
	if err := queryRows(db, `SELECT id,title,severity,found,status,detail,created_at,updated_at FROM bugs ORDER BY id`,
		func(r *sql.Rows) error {
			var v Bug
			if err := r.Scan(&v.ID, &v.Title, &v.Severity, &v.Found, &v.Status, &v.Detail, &v.CreatedAt, &v.UpdatedAt); err != nil {
				return err
			}
			c.bugs = append(c.bugs, v)
			return nil
		}); err != nil {
		return nil, err
	}
	// 4) testcases
	if err := queryRows(db, `SELECT id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at FROM testcases ORDER BY id`,
		func(r *sql.Rows) error {
			var t TestCase
			if err := r.Scan(&t.ID, &t.ReqID, &t.Title, &t.Kind, &t.Cmd, &t.Expect, &t.Status,
				&t.LastRun, &t.LastCommit, &t.CreatedAt, &t.UpdatedAt); err != nil {
				return err
			}
			c.tests = append(c.tests, t)
			c.testReq[t.ID] = t.ReqID
			return nil
		}); err != nil {
		return nil, err
	}
	// 5) test_runs + 6) test_results
	stored := []*runView{}
	byID := map[string]*runView{}
	if err := queryRows(db, `SELECT id,ts,"commit",scope,scope_id,trigger,total,pass,fail,skipped,duration_ms,fingerprint FROM test_runs ORDER BY ts,id`,
		func(r *sql.Rows) error {
			v := &runView{}
			if err := r.Scan(&v.ID, &v.Ts, &v.Commit, &v.Scope, &v.ScopeID, &v.Trigger,
				&v.Total, &v.Pass, &v.Fail, &v.Skipped, &v.DurationMs, &v.Fingerprint); err != nil {
				return err
			}
			stored = append(stored, v)
			byID[v.ID] = v
			return nil
		}); err != nil {
		return nil, err
	}
	if err := queryRows(db, `SELECT run_id,test_id,req_id,status,rc,duration_ms,output,ts FROM test_results ORDER BY run_id,test_id`,
		func(r *sql.Rows) error {
			var runID string
			var res runResult
			if err := r.Scan(&runID, &res.TestID, &res.ReqID, &res.Status, &res.RC, &res.DurationMs, &res.Output, &res.Ts); err != nil {
				return err
			}
			if v, ok := byID[runID]; ok {
				v.Results = append(v.Results, res)
			}
			return nil
		}); err != nil {
		return nil, err
	}
	// 7) events
	if err := queryRows(db, `SELECT seq,ts,kind,item_id,session_id,source,ref,payload FROM events ORDER BY seq`,
		func(r *sql.Rows) error {
			var e Event
			if err := r.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.SessionID, &e.Source, &e.Ref, &e.Payload); err != nil {
				return err
			}
			c.events = append(c.events, e)
			return nil
		}); err != nil {
		return nil, err
	}
	// 8) trace_intakes
	if err := queryRows(db, `SELECT id,req_id,status FROM trace_intakes`,
		func(r *sql.Rows) error {
			var id int64
			var reqID, status string
			if err := r.Scan(&id, &reqID, &status); err != nil {
				return err
			}
			c.intakes[id] = reqID
			if status == IntakeOpen {
				c.intakesOpen++
			}
			return nil
		}); err != nil {
		return nil, err
	}
	// commit 事件索引 + 存储轮次的 timeline seq（取该轮最小 test_run 事件 seq；
	// 零结果轮次的锚点事件 item_id 为空但 payload.run_id 非空，同样参与赋 seq）
	for _, e := range c.events {
		if e.Kind == "commit" {
			if ci := parseCommitInfo(e); ci != nil {
				c.commitsAdd(ci)
			}
		} else if e.Kind == "test_run" {
			var p testRunPayload
			if json.Unmarshal([]byte(e.Payload), &p) == nil && p.RunID != "" {
				if v, ok := byID[p.RunID]; ok && (v.Seq == 0 || e.Seq < v.Seq) {
					v.Seq = e.Seq
				}
			}
		}
	}
	// git 历史补全：worktree 分支提交与 merge 提交不产生快照事件，按标题记号
	// 并入关联集合；同 sha 已有快照只并集 Items，其余字段保持快照权威。
	if withGit {
		for _, ci := range loadGitCommits(c.root) {
			if existing, ok := c.commitBySHA[ci.SHA]; ok {
				existing.Items = mergeItems(existing.Items, ci.Items)
				continue
			}
			c.commitsAdd(ci)
		}
	}
	legacy := deriveLegacyRuns(c.events, c.testReq)
	synced := deriveSyncedRuns(c.events, byID, c.testReq)
	c.runs = append(append(stored, legacy...), synced...)
	sort.SliceStable(c.runs, func(i, j int) bool {
		if c.runs[i].Ts != c.runs[j].Ts {
			return c.runs[i].Ts < c.runs[j].Ts
		}
		return c.runs[i].ID < c.runs[j].ID
	})
	for i, r := range c.runs {
		r.Round = i + 1
	}
	// 事件中文描述一次性解析缓存（test_run 由轮次统一出，不逐条解析）
	c.parsed = make([]evParsed, len(c.events))
	for i, e := range c.events {
		if e.Kind == "test_run" {
			continue
		}
		label, text, itemIDs, commit, ok := c.eventText(e)
		c.parsed[i] = evParsed{ts: eventDisplayTs(e), label: label, text: text, itemIDs: itemIDs, commit: commit, ok: ok}
	}
	return c, nil
}

// evParsed 单条事件的中文描述缓存。
type evParsed struct {
	ts      string // 展示时间：commit 事件取提交时间，其余=事件 ts
	label   string
	text    string
	itemIDs []string
	commit  string
	ok      bool
}

// eventDisplayTs 事件展示时间：commit 事件取 payload.commit_unix（钩子事后
// 一次性补记的多笔提交共用同一 ts，只有提交时间能还原先后），缺失/非法时
// 回退事件 ts；其余类型一律事件 ts。
func eventDisplayTs(e Event) string {
	if e.Kind != "commit" {
		return e.Ts
	}
	var p struct {
		CommitUnix int64 `json:"commit_unix"`
	}
	if json.Unmarshal([]byte(e.Payload), &p) != nil || p.CommitUnix <= 0 {
		return e.Ts
	}
	return formatRFC3339(time.Unix(p.CommitUnix, 0))
}

// commitsAdd 登记提交到列表与 sha/短号索引（短号冲突时不覆盖先登记的项）。
func (c *traceCore) commitsAdd(ci *commitInfo) {
	c.commits = append(c.commits, ci)
	c.commitBySHA[ci.SHA] = ci
	if _, ok := c.commitByShort[ci.Short]; !ok {
		c.commitByShort[ci.Short] = ci
	}
}

// mergeItems 并集去重并保持出现顺序（不修改入参底层数组）。
func mergeItems(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, s := range list {
			if seen[s] {
				continue
			}
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// countTraceCommits 关联到至少一个 REQ/BUG 的去重提交数（快照 ∪ git）。
func countTraceCommits(commits []*commitInfo) int {
	seen := map[string]bool{}
	for _, ci := range commits {
		if ci.SHA == "" || len(ci.Items) == 0 {
			continue
		}
		seen[ci.SHA] = true
	}
	return len(seen)
}

// gitCommand 执行 git 子命令并返回 stdout（包级变量：测试可替换为计数/失败替身）。
var gitCommand = func(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	// 超时后不等孙进程释放管道：否则 Output 会阻塞到子进程退出才返回
	cmd.WaitDelay = gitWaitDelay
	return cmd.Output()
}

// gitCommitsCacheTTL 进程内 git 提交列表缓存有效期（按项目根；测试可缩短）。
var gitCommitsCacheTTL = 10 * time.Second

type gitCommitsEntry struct {
	commits []*commitInfo
	expire  time.Time
}

// gitCommitsFlight 同根并发请求合并：leader 执行 git，其余等 done 后共享结果。
type gitCommitsFlight struct {
	done    chan struct{}
	commits []*commitInfo
}

var (
	gitCacheMu      sync.Mutex
	gitCache        = map[string]*gitCommitsEntry{}
	gitCacheFlights = map[string]*gitCommitsFlight{}
)

// resetGitCommitsCache 清空进程内缓存（测试隔离用）。
func resetGitCommitsCache() {
	gitCacheMu.Lock()
	defer gitCacheMu.Unlock()
	gitCache = map[string]*gitCommitsEntry{}
	gitCacheFlights = map[string]*gitCommitsFlight{}
}

// loadGitCommits 按 git 历史补全关联提交（worktree 分支提交与 merge 提交
// 不触发钩子、没有快照事件）。结果进程内缓存 TTL 10 秒、同根并发合并成一次
// git 调用；任何失败返回 nil 且不缓存：台账在无 git 环境照常可用。
func loadGitCommits(root string) []*commitInfo {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	gitCacheMu.Lock()
	if e, ok := gitCache[root]; ok && time.Now().Before(e.expire) {
		commits := e.commits
		gitCacheMu.Unlock()
		return commits
	}
	if f, ok := gitCacheFlights[root]; ok {
		gitCacheMu.Unlock()
		<-f.done
		return f.commits
	}
	f := &gitCommitsFlight{done: make(chan struct{})}
	gitCacheFlights[root] = f
	gitCacheMu.Unlock()

	commits, ok := gitLogCommits(root)

	gitCacheMu.Lock()
	f.commits = commits
	delete(gitCacheFlights, root)
	if ok {
		gitCache[root] = &gitCommitsEntry{commits: commits, expire: time.Now().Add(gitCommitsCacheTTL)}
	}
	gitCacheMu.Unlock()
	close(f.done)
	return commits
}

// gitLogCommits 实际执行 git log 并解析带记号提交；ok=false 表示失败（不缓存）。
func gitLogCommits(root string) ([]*commitInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), gitLogTimeout)
	defer cancel()
	out, err := gitCommand(ctx, "-C", root, "log", "-n", "5000", "--format=%H%x01%ct%x01%s")
	if err != nil {
		return nil, false
	}
	var commits []*commitInfo
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x01", 3)
		if len(parts) != 3 {
			continue
		}
		sha := strings.TrimSpace(parts[0])
		ct, perr := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if sha == "" || perr != nil {
			continue
		}
		subject := parts[2]
		items := AllItemIDs(subject)
		if len(items) == 0 {
			continue
		}
		commits = append(commits, &commitInfo{
			SHA: sha, Short: shortSHA(sha), Ts: formatRFC3339(time.Unix(ct, 0)),
			Subject: subject, Items: items, Files: nil, FromGit: true,
		})
	}
	return commits, true
}

// isFullSHA 40 位十六进制整串=合法提交 sha（进 git 参数前的前置校验）。
func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// gitShowFiles 批量取 git 来源提交的改动文件（每个提交最多 gitFilesMax 条）。
// sha 先过 40 位十六进制校验（防参数注入），并按 gitShowBatchMax 分批调用
// （避免 Windows 命令行长度超限导致整批为空）；单批失败不丢其他批结果。
// 输出用 -z 按 NUL 分段读取（文件名不做 C 转义，中文路径原样）；合并提交用
// --diff-merges=first-parent 带入相对第一父的改动（老 git 退回 -m --first-parent）。
func gitShowFiles(root string, shas []string) map[string][]string {
	if len(shas) == 0 || strings.TrimSpace(root) == "" {
		return nil
	}
	valid := make([]string, 0, len(shas))
	wanted := make(map[string]bool, len(shas))
	for _, s := range shas {
		s = strings.TrimSpace(s)
		if isFullSHA(s) && !wanted[s] {
			wanted[s] = true
			valid = append(valid, s)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	res := map[string][]string{}
	for start := 0; start < len(valid); start += gitShowBatchMax {
		end := start + gitShowBatchMax
		if end > len(valid) {
			end = len(valid)
		}
		// sha 之后加 -- 终止选项/路径解析（sha 已校验为 40 位十六进制，不会以 - 开头）
		base := []string{"-C", root, "-c", "core.quotePath=false", "show",
			"--format=" + gitShowHeaderPrefix + "%H", "--name-only", "-z"}
		batch := valid[start:end]
		args := append(append([]string{}, base...), "--diff-merges=first-parent")
		args = append(append(args, batch...), "--")
		ctx, cancel := context.WithTimeout(context.Background(), gitLogTimeout)
		out, err := gitCommand(ctx, args...)
		if err != nil {
			// 老版本 git 不认 --diff-merges：退回等价的 -m --first-parent
			fallback := append(append([]string{}, base...), "-m", "--first-parent")
			fallback = append(append(fallback, batch...), "--")
			out, err = gitCommand(ctx, fallback...)
		}
		cancel()
		if err != nil {
			continue
		}
		parseGitShowFiles(out, wanted, res)
	}
	return res
}

// gitShowHeaderPrefix git show -z 输出的提交头记录前缀（与 40 位 sha 拼接成
// 一条 NUL 分段，文件名不会带此前缀+合法 sha，避免 40 位十六进制文件名被误判）。
const gitShowHeaderPrefix = "H "

// parseGitShowFiles 解析 git show -z 输出：记录以 NUL 分隔，头记录形如
// 「H <40位sha>」且必须在请求集合内，其余记录为原始文件名。
func parseGitShowFiles(out []byte, wanted map[string]bool, res map[string][]string) {
	cur := ""
	afterHeader := false
	for _, tok := range bytes.Split(out, []byte{0}) {
		if len(tok) == 0 {
			continue
		}
		if afterHeader {
			// git 在提交头与首个文件名之间插入一个换行分隔符
			tok = bytes.TrimPrefix(tok, []byte("\n"))
			afterHeader = false
			if len(tok) == 0 {
				continue
			}
		}
		s := string(tok)
		if strings.HasPrefix(s, gitShowHeaderPrefix) {
			if sha := strings.TrimPrefix(s, gitShowHeaderPrefix); isFullSHA(sha) && wanted[sha] {
				cur = sha
				afterHeader = true
				if _, ok := res[cur]; !ok {
					res[cur] = []string{}
				}
				continue
			}
		}
		if cur == "" || len(res[cur]) >= gitFilesMax {
			continue
		}
		res[cur] = append(res[cur], s)
	}
}

func queryRows(db *sql.DB, q string, scan func(*sql.Rows) error) error {
	rows, err := db.Query(q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func loadSnapshotStates(db *sql.DB) (map[string]TraceState, error) {
	out := map[string]TraceState{}
	err := queryRows(db, `SELECT commit_sha,state_json FROM snapshots`, func(r *sql.Rows) error {
		var sha, raw string
		if err := r.Scan(&sha, &raw); err != nil {
			return err
		}
		var st TraceState
		if json.Unmarshal([]byte(raw), &st) == nil {
			out[sha] = st
		}
		return nil
	})
	return out, err
}

// ---- 历史轮次推算 ----

type testRunPayload struct {
	Status     string `json:"status"`
	RC         int    `json:"rc"`
	Commit     string `json:"commit"`
	Output     string `json:"output"`
	RunID      string `json:"run_id"`
	DurationMs int64  `json:"duration_ms"`
	// 锚点事件（零结果轮次）与对端同步事件携带的轮次级字段
	Total   int    `json:"total"`
	Scope   string `json:"scope"`
	Trigger string `json:"trigger"`
}

// tcSeqNumber 取用例编号 TC-<数字> 的数字部分（切分历史轮次按编号比较用）；
// 非标准编号返回 false（调用方退回「同一用例再次出现」规则）。
func tcSeqNumber(testID string) (int, bool) {
	if !tcIDRe.MatchString(testID) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(testID, "TC-"))
	if err != nil {
		return 0, false
	}
	return n, true
}

// deriveLegacyRuns 历史轮次推算：取 kind=test_run 且 payload 无 run_id 的事件，
// 按 commit 分组、组内按 seq 排序；用例编号可解析时按「本条编号 ≤ 上一条编号
// 或 与上一条间隔 >120 秒」开新组（编号回退=新一轮，编号递增的慢用例不拆轮），
// 编号解析不出时退回「同一用例再次出现」；每组=一轮（trigger=legacy、
// scope=legacy 范围未知、ts=组内首条、duration=0、skipped=0）。确定性：只依赖
// events 顺序与内容。
func deriveLegacyRuns(events []Event, testReq map[string]string) []*runView {
	type legEv struct {
		seq    int64
		ts     string
		testID string
		status string
		rc     int
		output string
	}
	order := []string{}
	byCommit := map[string][]legEv{}
	for _, e := range events {
		if e.Kind != "test_run" {
			continue
		}
		var p testRunPayload
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			continue // 坏 payload 跳过（确定性：不依赖失败重试）
		}
		if p.RunID != "" {
			continue // 新轮次（已落 test_runs 表）或同步补录轮次不重复计入历史
		}
		commit := p.Commit
		if _, ok := byCommit[commit]; !ok {
			order = append(order, commit)
		}
		byCommit[commit] = append(byCommit[commit], legEv{
			seq: e.Seq, ts: e.Ts, testID: strings.ToUpper(e.ItemID),
			status: p.Status, rc: p.RC, output: p.Output,
		})
	}
	out := []*runView{}
	for _, commit := range order {
		list := byCommit[commit]
		sort.SliceStable(list, func(i, j int) bool { return list[i].seq < list[j].seq })
		var cur []legEv
		seen := map[string]bool{}
		var prevTs time.Time
		prevNum, prevNumOK := 0, false
		flush := func() {
			if len(cur) == 0 {
				return
			}
			first := cur[0]
			r := &runView{
				ID:      fmt.Sprintf("legacy:%s:%d", commit, first.seq),
				Ts:      first.ts,
				Commit:  commit,
				Scope:   RunScopeLegacy,
				Trigger: TriggerLegacy,
				Legacy:  true,
				Seq:     first.seq,
			}
			for _, ev := range cur {
				r.Results = append(r.Results, runResult{
					TestID: ev.testID, ReqID: testReq[ev.testID], Status: ev.status,
					RC: ev.rc, Output: ev.output, Ts: ev.ts,
				})
				switch ev.status {
				case TestStatusPass:
					r.Pass++
				case TestStatusFail:
					r.Fail++
				}
			}
			r.Total = len(cur)
			out = append(out, r)
			cur = nil
			seen = map[string]bool{}
			prevTs = time.Time{}
			prevNum, prevNumOK = 0, false
		}
		for _, ev := range list {
			split := false
			if len(cur) > 0 {
				num, numOK := tcSeqNumber(ev.testID)
				if numOK && prevNumOK {
					// 编号可解析：编号回退/重复（≤ 上一条）即新一轮。
					split = num <= prevNum
				} else {
					// 编号解析不出：退回「同一用例再次出现」。
					split = seen[ev.testID]
				}
				if !split {
					// 间隔 >120 秒也是新一轮——与编号能否解析无关（慢用例在
					// 120 秒内不拆）。
					if t, perr := time.Parse(time.RFC3339, ev.ts); perr == nil && !prevTs.IsZero() {
						split = t.Sub(prevTs) > legacyGapSeconds*time.Second
					}
				}
			}
			if split {
				flush()
			}
			cur = append(cur, ev)
			seen[ev.testID] = true
			if t, perr := time.Parse(time.RFC3339, ev.ts); perr == nil {
				prevTs = t
			}
			prevNum, prevNumOK = tcSeqNumber(ev.testID)
		}
		flush()
	}
	return out
}

// deriveSyncedRuns 同步补录轮次：对端同步来的 kind=test_run 事件 payload.run_id
// 非空但本库 test_runs 无对应行（sync-export 只带 events 不带 test_runs），按
// run_id 分组还原为一轮：trigger=synced、scope 取 payload（缺省 legacy）、
// seq 取组内最小事件 seq；item_id 为空的锚点事件只贡献 seq/计数不产生结果行。
func deriveSyncedRuns(events []Event, storedByID map[string]*runView, testReq map[string]string) []*runView {
	order := []string{}
	byRun := map[string][]Event{}
	for _, e := range events {
		if e.Kind != "test_run" {
			continue
		}
		var p testRunPayload
		if json.Unmarshal([]byte(e.Payload), &p) != nil || p.RunID == "" {
			continue
		}
		if _, ok := storedByID[p.RunID]; ok {
			continue // 本库落库轮次（含零结果锚点）走 test_runs 行
		}
		if _, ok := byRun[p.RunID]; !ok {
			order = append(order, p.RunID)
		}
		byRun[p.RunID] = append(byRun[p.RunID], e)
	}
	out := []*runView{}
	for _, runID := range order {
		list := byRun[runID]
		r := &runView{
			ID:      "synced:" + runID,
			Trigger: TriggerSynced,
			Scope:   RunScopeLegacy,
			Legacy:  true,
		}
		seenTest := map[string]bool{}
		for _, e := range list {
			if r.Seq == 0 || e.Seq < r.Seq {
				r.Seq = e.Seq
			}
			if r.Ts == "" {
				r.Ts = e.Ts
			}
			var p testRunPayload
			if json.Unmarshal([]byte(e.Payload), &p) != nil {
				continue
			}
			if r.Commit == "" && strings.TrimSpace(p.Commit) != "" {
				r.Commit = strings.TrimSpace(p.Commit)
			}
			if r.Scope == RunScopeLegacy && strings.TrimSpace(p.Scope) != "" {
				if scope, ok := normalizeRunScope(p.Scope); ok {
					r.Scope = scope
				}
			}
			if r.Total == 0 && p.Total > 0 {
				r.Total = p.Total
			}
			// 锚点事件 item_id 为空：不是结果行
			testID := strings.ToUpper(strings.TrimSpace(e.ItemID))
			if testID == "" || seenTest[testID] {
				continue
			}
			seenTest[testID] = true
			r.Results = append(r.Results, runResult{
				TestID: testID, ReqID: testReq[testID], Status: p.Status,
				RC: p.RC, DurationMs: p.DurationMs, Output: p.Output, Ts: e.Ts,
			})
			switch p.Status {
			case TestStatusPass:
				r.Pass++
			case TestStatusFail:
				r.Fail++
			}
		}
		if r.Total == 0 {
			r.Total = len(r.Results)
		}
		out = append(out, r)
	}
	return out
}

// ---- commit 事件解析 ----

func parseCommitInfo(e Event) *commitInfo {
	var p struct {
		SHA        string          `json:"sha"`
		Subject    string          `json:"subject"`
		CommitUnix int64           `json:"commit_unix"`
		Files      json.RawMessage `json:"files"`
		Items      []string        `json:"items"`
		Via        string          `json:"via"`
	}
	if json.Unmarshal([]byte(e.Payload), &p) != nil {
		return nil
	}
	sha := strings.TrimSpace(p.SHA)
	if sha == "" {
		sha = strings.TrimSpace(e.Ref)
	}
	if sha == "" {
		return nil
	}
	items := p.Items
	if len(items) == 0 {
		// 旧事件无 items：按 subject 重解析全部记号（兼容）
		items = AllItemIDs(p.Subject)
	}
	ts := e.Ts
	if p.CommitUnix > 0 {
		ts = formatRFC3339(time.Unix(p.CommitUnix, 0))
	}
	return &commitInfo{
		Seq: e.Seq, SHA: sha, Short: shortSHA(sha), Ts: ts, Subject: p.Subject,
		Items: items, Files: parseCommitFiles(p.Files),
		// via=git（按 git 历史补记的事件，无提交当场快照）：与读时按 git
		// 补全的提交同一口径——详情关联提交表走 -1/-1/空/git 分支。
		FromGit: p.Via == "git",
	}
}

// parseCommitFiles payload.files：现行是换行拼接字符串，兼容数组形态。
func parseCommitFiles(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return []string{}
	}
	var joined string
	if json.Unmarshal(raw, &joined) == nil {
		out := []string{}
		for _, s := range strings.Split(joined, "\n") {
			if strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return nonNilStrings(arr)
	}
	return []string{}
}

func shortSHA(sha string) string {
	if len(sha) > shortSHALen {
		return sha[:shortSHALen]
	}
	return sha
}

// ---- 描述生成 ----

func kindLabel(kind string) string {
	switch kind {
	case "item":
		return "开项"
	case "status":
		return "状态流转"
	case "note":
		return "备注"
	case "commit":
		return "提交"
	case "deploy":
		return "部署"
	case "test":
		return "新建用例"
	case "test_update":
		return "更新用例"
	case "test_run":
		return "测试轮次"
	case "intake":
		return "用户点"
	case "progress":
		return "进度台账"
	case "checkpoint":
		return "续接点"
	case "migrate":
		return "台账迁移"
	}
	return kind
}

// perItemHiddenKinds 按项视图（主表「最近变化」/详情「变化记录」）不收录的事件
// 类型：台账迁移与续接点（会话压缩写入的 checkpoint，含 payload.kind=compact）
// 不对应单个功能点，正文里提到的编号也不代表真实关联——只保留在项目时间线里。
var perItemHiddenKinds = map[string]bool{"migrate": true, "checkpoint": true, "compact": true}

// timelineKinds 时间线合法类型集合（kinds 过滤白名单；未知值按全部处理）。
var timelineKinds = map[string]bool{
	"item": true, "status": true, "note": true, "commit": true, "deploy": true,
	"test": true, "test_update": true, "test_run": true, "intake": true,
	"progress": true, "checkpoint": true, "migrate": true,
}

func parseTimelineKinds(csv string) map[string]bool {
	out := map[string]bool{}
	for _, s := range strings.Split(csv, ",") {
		s = strings.ToLower(strings.TrimSpace(s))
		if timelineKinds[s] {
			out[s] = true
		}
	}
	if len(out) == 0 {
		return nil // 空或全非法=按全部
	}
	return out
}

func runeTrunc(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// runTriggerLabel 轮次触发来源中文标签：读层专有的 synced 在此映射（不改
// trace_run.go 的写路径标签表），其余沿用 triggerLabel。
func runTriggerLabel(trigger string) string {
	if trigger == TriggerSynced {
		return "同步补录"
	}
	return triggerLabel(trigger)
}

// progressStatusLabel 进度台账状态中文标签（doing/done/blocked/claimed 四档；
// 其余走 StatusLabel 兼容条目状态别名，未知原样透出）。
func progressStatusLabel(status string) string {
	switch status {
	case ProgressDoing:
		return "进行"
	case ProgressDone:
		return "已交付"
	case ProgressBlocked:
		return "受阻"
	case ProgressClaimed:
		return "未验证"
	}
	return StatusLabel(status)
}

func roundText(r *runView) string {
	return fmt.Sprintf("第 %d 轮 %d/%d 通过（%s）", r.Round, r.Pass, r.Pass+r.Fail, runTriggerLabel(r.Trigger))
}

func nonNilStrings(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}

// eventText 单条非 test_run 事件的中文 label/text/关联条目/提交短 sha。
// ok=false 表示 payload 解析失败（调用方跳过该条）。
func (c *traceCore) eventText(e Event) (label, text string, itemIDs []string, commit string, ok bool) {
	label = kindLabel(e.Kind)
	itemIDs = []string{}
	if e.ItemID != "" {
		itemIDs = []string{e.ItemID}
	}
	switch e.Kind {
	case "item":
		var p struct {
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		text = "开项：" + p.Title
	case "status":
		var p struct {
			From string `json:"from"`
			To   string `json:"to"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		text = StatusLabel(p.From) + " → " + StatusLabel(p.To)
	case "note":
		var p struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		text = "备注：" + runeTrunc(p.Text, changeNoteMaxRunes)
	case "commit":
		var p struct {
			SHA     string   `json:"sha"`
			Subject string   `json:"subject"`
			Items   []string `json:"items"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		sha := strings.TrimSpace(p.SHA)
		if sha == "" {
			sha = strings.TrimSpace(e.Ref)
		}
		commit = shortSHA(sha)
		// 关联对象取并集后的提交索引（快照 payload.items 可能只是 git 标题记号的
		// 子集，commits 与 changes 必须同口径）；索引里没有才退回事件自身字段。
		if items := c.commitItems(sha); len(items) > 0 {
			itemIDs = nonNilStrings(items)
		} else {
			items := p.Items
			if len(items) == 0 {
				items = AllItemIDs(p.Subject)
			}
			itemIDs = nonNilStrings(items)
		}
		text = "提交 " + commit + " " + runeTrunc(p.Subject, changeSubjMaxRunes)
	case "deploy":
		var p struct {
			SHA      string `json:"sha"`
			Via      string `json:"via"`
			Modified bool   `json:"modified"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		sha := strings.TrimSpace(p.SHA)
		if sha == "" {
			sha = strings.TrimSpace(e.Ref)
		}
		commit = shortSHA(sha)
		if items := c.commitItems(sha); len(items) > 0 {
			itemIDs = nonNilStrings(items)
		}
		// 正文不再铺 40 位提交号：via=exe 是「程序构建自某提交」（附未提交
		// 改动提示），via=cmd/老事件是「对应提交」。
		short := shortSHA(sha)
		if p.Via == "exe" {
			text = "部署：程序构建自 " + short
			if p.Modified {
				text += "（含未提交改动）"
			}
		} else {
			text = "部署：对应提交 " + short
		}
	case "test":
		var p struct {
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		text = "新建用例 " + e.ItemID + " " + p.Title
		// ItemID 是用例编号 TC-xxx：可点编号应指向该用例所属功能点
		itemIDs = c.testReqIDs(e.ItemID)
	case "test_update":
		var p struct {
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		text = "更新用例 " + e.ItemID
		itemIDs = c.testReqIDs(e.ItemID)
	case "intake":
		var p struct {
			ID int64 `json:"id"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		id := p.ID
		if id == 0 {
			if n, perr := strconv.ParseInt(strings.TrimSpace(e.Ref), 10, 64); perr == nil {
				id = n
			}
		}
		reqID := c.intakes[id]
		if reqID != "" {
			text = fmt.Sprintf("用户点 #%d → %s", id, reqID)
			itemIDs = []string{reqID}
		} else {
			text = fmt.Sprintf("用户点 #%d", id)
			itemIDs = []string{}
		}
	case "progress":
		var p struct {
			Slug    string `json:"slug"`
			Status  string `json:"status"`
			Commit  string `json:"commit"`
			Summary string `json:"summary"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		text = "进度台账：" + p.Slug + " " + progressStatusLabel(p.Status)
		rawCommit := strings.TrimSpace(p.Commit)
		commit = shortSHA(rawCommit)
		// 先按全号查（短号撞车时不被归到先登记的另一提交），查不到退回短号索引
		items := c.commitItems(rawCommit)
		// 只扫 slug/summary 两个自然语言字段里的 REQ/BUG 记号：e.ItemID 是英文
		// 短名（不是功能点编号），payload 其余字段是路径/提交号等噪声。
		items = mergeItems(items, AllItemIDs(p.Slug+" "+p.Summary))
		itemIDs = nonNilStrings(items)
	case "checkpoint":
		var p struct {
			Narrative string `json:"narrative"`
		}
		if json.Unmarshal([]byte(e.Payload), &p) != nil {
			return "", "", nil, "", false
		}
		// 上下文压缩自动写入的续接点无叙事摘要，进时间线只会显示「续接点：」噪音
		if strings.TrimSpace(p.Narrative) == "" {
			return "", "", nil, "", false
		}
		text = "续接点：" + runeTrunc(p.Narrative, changeCPMaxRunes)
		items := AllItemIDs(p.Narrative)
		if len(items) == 0 && e.ItemID != "" {
			items = []string{e.ItemID}
		}
		itemIDs = nonNilStrings(items)
	case "migrate":
		text = "台账迁移"
	default:
		// 未知类型：不解析 payload，原文截断展示
		text = runeTrunc(e.Payload, changeSubjMaxRunes)
		if text == "" {
			text = e.Kind
		}
	}
	return label, text, itemIDs, commit, true
}

// commitItems 按提交号取关联条目：先按全号查 commitBySHA（防短号撞车时被归到
// 先登记的另一提交），查不到再退回短号索引。
func (c *traceCore) commitItems(sha string) []string {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return nil
	}
	if ci, ok := c.commitBySHA[sha]; ok {
		return ci.Items
	}
	if ci, ok := c.commitByShort[shortSHA(sha)]; ok {
		return ci.Items
	}
	return nil
}

// testReqIDs 用例编号 → 所属功能点编号（找不到返回空切片，不把 TC-xxx 当功能点编号）。
func (c *traceCore) testReqIDs(testID string) []string {
	if reqID, ok := c.testReq[strings.ToUpper(strings.TrimSpace(testID))]; ok && reqID != "" {
		return []string{reqID}
	}
	return []string{}
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// ---- 时间线组装 ----

// buildTimelineItems 项目时间线：每轮测试一条（不逐用例刷屏）+ 其余事件
// 逐条；按 (ts DESC, seq DESC) 排序（提交行显示提交时间，按 seq 排会与时间
// 倒挂；同秒内再按 seq 倒序）。时间线每轮 seq=该轮最小 test_run 事件 seq（含
// 零结果轮次的锚点事件）；seq==0 的轮次（无任何关联事件）不进时间线，轮次表仍有。
func (c *traceCore) buildTimelineItems() []TraceTimelineItem {
	items := make([]TraceTimelineItem, 0, len(c.events)+len(c.runs))
	for i, e := range c.events {
		if e.Kind == "test_run" {
			continue
		}
		p := c.parsed[i]
		if !p.ok {
			continue
		}
		items = append(items, TraceTimelineItem{
			Seq: e.Seq, Ts: p.ts, Kind: e.Kind, Label: p.label, ItemID: e.ItemID,
			ItemIDs: nonNilStrings(p.itemIDs), Text: p.text, Round: 0, Commit: p.commit,
		})
	}
	for _, r := range c.runs {
		if r.Seq == 0 {
			continue
		}
		seen := map[string]bool{}
		reqIDs := []string{}
		for _, res := range r.Results {
			if res.ReqID != "" && !seen[res.ReqID] {
				seen[res.ReqID] = true
				reqIDs = append(reqIDs, res.ReqID)
			}
		}
		sort.Strings(reqIDs)
		items = append(items, TraceTimelineItem{
			Seq: r.Seq, Ts: r.Ts, Kind: "test_run", Label: kindLabel("test_run"),
			ItemID: "", ItemIDs: reqIDs, Text: roundText(r), Round: r.Round,
			Commit: shortSHA(r.Commit),
		})
	}
	// 排序键预先解析一次 time.Time（ts 字符串小数位长度不一，不能直接比字符串）
	keys := make([]time.Time, len(items))
	for i := range items {
		keys[i] = parseTraceTs(items[i].Ts)
	}
	idx := make([]int, len(items))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		i, j := idx[a], idx[b]
		if !keys[i].Equal(keys[j]) {
			return keys[i].After(keys[j])
		}
		return items[i].Seq > items[j].Seq
	})
	sorted := make([]TraceTimelineItem, len(items))
	for i, k := range idx {
		sorted[i] = items[k]
	}
	return sorted
}

func kindCounts(items []TraceTimelineItem) []TraceKindCount {
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Kind]++
	}
	out := make([]TraceKindCount, 0, len(counts))
	for k, n := range counts {
		out = append(out, TraceKindCount{Kind: k, Label: kindLabel(k), Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// ---- 功能点行 / 变化记录 ----

// reqCommits 功能点关联提交（时间倒序；payload.items 或旧事件按 subject 重解析）。
func (c *traceCore) reqCommits(itemID string) []*commitInfo {
	out := []*commitInfo{}
	for _, ci := range c.commits {
		if containsString(ci.Items, itemID) {
			out = append(out, ci)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ts != out[j].Ts {
			return out[i].Ts > out[j].Ts
		}
		return out[i].Seq > out[j].Seq
	})
	return out
}

// buildReqRow 功能点行（用例汇总/关联提交/最近变化）。交付物/来源只在
// REQ 上存在（BUG 无此两列 → 空串）。
func (c *traceCore) buildReqRow(id, title, status, detail, createdAt, updatedAt string) TraceReqRow {
	var deliverable, source string
	for _, r := range c.reqs {
		if r.ID == id {
			deliverable, source = r.Deliverable, r.Source
			break
		}
	}
	var ts TraceReqTests
	for _, t := range c.tests {
		if t.ReqID != id {
			continue
		}
		ts.Total++
		if t.Kind == TestKindManual {
			ts.Manual++
		} else {
			ts.Auto++
		}
		switch t.Status {
		case TestStatusPass:
			ts.Pass++
		case TestStatusFail:
			ts.Fail++
		}
		if t.LastRun > ts.LastRun {
			ts.LastRun = t.LastRun
		}
	}
	ts.Pending = ts.Total - ts.Pass - ts.Fail
	if ts.Pending < 0 {
		ts.Pending = 0
	}
	commits := c.reqCommits(id)
	row := TraceReqRow{
		ID: id, Title: title, Status: status, StatusLabel: StatusLabel(status),
		Detail: detail, CreatedAt: createdAt, UpdatedAt: updatedAt,
		Deliverable: deliverable, Source: source,
		Tests: ts, CommitCount: len(commits),
	}
	if len(commits) > 0 {
		ci := commits[0]
		row.LastCommit = &TraceCommitRef{SHA: ci.SHA, Short: ci.Short, Ts: ci.Ts, Subject: ci.Subject}
	}
	changes := c.buildChanges(id)
	// 最近变化跳过逐轮测试记录：每轮都有的 test_run 会盖住状态流转/提交/备注；
	// 迁移/续接点噪音已在 buildChanges 过滤（这里再兜一层，防后续改动回流）
	for _, ch := range changes {
		if ch.Kind == "test_run" || perItemHiddenKinds[ch.Kind] {
			continue
		}
		row.LastChange = &TraceLastChange{Ts: ch.Ts, Kind: ch.Kind, Text: ch.Text, Round: ch.Round, Commit: ch.Commit}
		break
	}
	if row.LastChange == nil && len(changes) > 0 {
		ch := changes[0]
		row.LastChange = &TraceLastChange{Ts: ch.Ts, Kind: ch.Kind, Text: ch.Text, Round: ch.Round, Commit: ch.Commit}
	}
	return row
}

// buildChanges 功能点全部变化（时间倒序）：该条目的 item/status/note/commit/
// deploy/intake/progress 事件 + 其用例的 test/test_update 事件 + 每个执行过
// 其用例的轮次一条 test_run 记录。迁移与续接点（perItemHiddenKinds）不收录，
// 只保留在项目时间线里。
func (c *traceCore) buildChanges(itemID string) []TraceChange {
	tcSet := map[string]bool{}
	for _, t := range c.tests {
		if t.ReqID == itemID {
			tcSet[t.ID] = true
		}
	}
	out := make([]TraceChange, 0)
	for i, e := range c.events {
		if e.Kind == "test_run" || perItemHiddenKinds[e.Kind] {
			continue
		}
		p := c.parsed[i]
		if !p.ok {
			continue
		}
		hit := false
		switch e.Kind {
		case "item", "status", "note":
			hit = e.ItemID == itemID
		case "commit", "deploy", "progress":
			hit = containsString(p.itemIDs, itemID)
		case "intake":
			hit = containsString(p.itemIDs, itemID)
		case "test", "test_update":
			hit = tcSet[e.ItemID] || e.ItemID == itemID
		default:
			hit = e.ItemID == itemID
		}
		if !hit {
			continue
		}
		out = append(out, TraceChange{
			Seq: e.Seq, Ts: p.ts, Kind: e.Kind, Label: p.label, Text: p.text, Round: 0, Commit: p.commit,
		})
	}
	// git 补全的提交（无提交事件）补进变化记录；已有事件的提交（含按 git 历史
	// 补记的 via=git 事件，Seq>0）走上面事件行，不重复
	for _, ci := range c.commits {
		if !ci.FromGit || ci.Seq > 0 || !containsString(ci.Items, itemID) {
			continue
		}
		out = append(out, TraceChange{
			Seq: 0, Ts: ci.Ts, Kind: "commit", Label: kindLabel("commit"),
			// 与提交事件行文案一致：「提交 <短号> <标题前 80 字>」
			Text: "提交 " + ci.Short + " " + runeTrunc(ci.Subject, changeSubjMaxRunes), Round: 0, Commit: ci.Short,
		})
	}
	for _, r := range c.runs {
		touched := false
		for _, res := range r.Results {
			if res.ReqID == itemID {
				touched = true
				break
			}
		}
		if !touched {
			continue
		}
		out = append(out, TraceChange{
			Seq: r.Seq, Ts: r.Ts, Kind: "test_run", Label: kindLabel("test_run"),
			Text: roundText(r), Round: r.Round, Commit: shortSHA(r.Commit),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Ts != out[j].Ts {
			return out[i].Ts > out[j].Ts
		}
		return out[i].Seq > out[j].Seq
	})
	return out
}

// view 内部 runView → 接口一 runs[] 元素。
func (r *runView) view() TraceRunView {
	return TraceRunView{
		ID: r.ID, Round: r.Round, Ts: r.Ts, Commit: r.Commit,
		Scope: r.Scope, ScopeID: r.ScopeID, Trigger: r.Trigger,
		TriggerLabel: runTriggerLabel(r.Trigger),
		Total:        r.Total, Pass: r.Pass, Fail: r.Fail, Skipped: r.Skipped,
		DurationMs: r.DurationMs, Legacy: r.Legacy,
	}
}
