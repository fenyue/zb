package ledger

// 需求-用例追踪（2026-12-24，task/2026-12-24-需求与用例追踪体系.md）：
//   - 复用项目台账库（<data>/ledger/<pid>.db），schema v4 新增 testcases/
//     snapshots 两表；需求仍用既有 reqs 表（REQ-xxx），不重复建表；
//   - 用例 TC-xxx 通过 req_id 关联需求；每次运行结果写回 testcases 并追加
//     events(kind=test_run) 事件流（变化过程可追）；
//   - snapshots 以 commit_sha 唯一保存「该提交时的需求/用例状态与计数」，
//     recordCommit 在既有事务内顺带写一条（每次提交都有状态）；
//   - 所有写走 writeTx 单事务单入口（锁/备份/幂等与既有台账一致），
//     读路径只读查询。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// traceDDL schema v4 两表（trace.go 单一来源，Open 的 ddl 与 migrateSchema
// v3→v4 分支共用；CREATE TABLE IF NOT EXISTS 幂等）。
const traceDDL = `
CREATE TABLE IF NOT EXISTS testcases (
  id          TEXT PRIMARY KEY,
  req_id      TEXT NOT NULL,
  title       TEXT NOT NULL,
  kind        TEXT NOT NULL DEFAULT 'auto',
  cmd         TEXT NOT NULL DEFAULT '',
  expect      TEXT NOT NULL DEFAULT 'rc=0',
  status      TEXT NOT NULL DEFAULT 'pending',
  last_run    TEXT NOT NULL DEFAULT '',
  last_commit TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_testcases_req ON testcases(req_id);
CREATE TABLE IF NOT EXISTS snapshots (
  seq        INTEGER PRIMARY KEY AUTOINCREMENT,
  commit_sha TEXT NOT NULL,
  ts         TEXT NOT NULL,
  state_json TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_snapshots_commit ON snapshots(commit_sha);
`

// 用例类型与状态枚举（校验单一来源）。
const (
	TestKindAuto   = "auto"
	TestKindManual = "manual"

	TestStatusPending = "pending"
	TestStatusPass    = "pass"
	TestStatusFail    = "fail"
	TestStatusBlocked = "blocked"
)

var (
	testKinds    = []string{TestKindAuto, TestKindManual}
	testStatuses = []string{TestStatusPending, TestStatusPass, TestStatusFail, TestStatusBlocked}
	tcIDRe       = regexp.MustCompile(`^TC-\d{3,}$`)
)

// NormalizeTestKind 归一用例类型输入（大小写宽容）；非法返回 false。
func NormalizeTestKind(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, v := range testKinds {
		if s == v {
			return v, true
		}
	}
	return "", false
}

// NormalizeTestStatus 归一用例状态输入；非法返回 false。
func NormalizeTestStatus(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, v := range testStatuses {
		if s == v {
			return v, true
		}
	}
	return "", false
}

// TestCase 用例行（json 形态=CLI/导出契约）。
type TestCase struct {
	ID         string `json:"id"`
	ReqID      string `json:"req_id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Cmd        string `json:"cmd"`
	Expect     string `json:"expect"`
	Status     string `json:"status"`
	LastRun    string `json:"last_run"`
	LastCommit string `json:"last_commit"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// TestUpdate 用例更新字段子集（零值=不改）。
type TestUpdate struct {
	Title, Kind, Cmd, Expect             string
	HasTitle, HasKind, HasCmd, HasExpect bool
}

// TraceReq 状态快照里的需求行（带用例统计）。
type TraceReq struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	TestTotal int    `json:"test_total"`
	TestPass  int    `json:"test_pass"`
	TestFail  int    `json:"test_fail"`
}

// TraceCounts 状态计数（进度总览）。
type TraceCounts struct {
	Reqs    int `json:"reqs"`
	Tests   int `json:"tests"`
	Pass    int `json:"pass"`
	Fail    int `json:"fail"`
	Pending int `json:"pending"`
	Covered int `json:"covered"`
}

// TraceState 某一时刻（通常是某提交）的需求/用例完整状态。
type TraceState struct {
	Commit string      `json:"commit"`
	Ts     string      `json:"ts"`
	Reqs   []TraceReq  `json:"reqs"`
	Tests  []TestCase  `json:"tests"`
	Counts TraceCounts `json:"counts"`
}

// Snapshot 提交快照行。
type Snapshot struct {
	Seq       int64  `json:"seq"`
	CommitSHA string `json:"commit_sha"`
	Ts        string `json:"ts"`
	StateJSON string `json:"state_json"`
}

// TraceSummary 进度汇总（zb trace status 用）。
type TraceSummary struct {
	Reqs          int            `json:"reqs"`
	ReqsByStatus  map[string]int `json:"reqs_by_status"`
	Tests         int            `json:"tests"`
	TestsByStatus map[string]int `json:"tests_by_status"`
	Covered       int            `json:"covered"`
	Uncovered     int            `json:"uncovered"`
	LastSnapshot  *Snapshot      `json:"last_snapshot,omitempty"`
}

// queryer 让同一份状态构建逻辑同时跑在 *sql.DB（读）与 *sql.Tx（commit
// hook 事务内快照）上。
type queryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// maxTestSuffix 锁内取 TC 最大序号（防并发重号）。
func maxTestSuffix(tx *sql.Tx) (int, error) {
	rows, err := tx.Query(`SELECT id FROM testcases WHERE id LIKE 'TC-%'`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	max := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(id, "TC-")); err == nil && n > max {
			max = n
		}
	}
	return max, rows.Err()
}

// AddTest 为需求开用例：reqID 必须存在；auto 必须有 cmd；自动取号 TC-xxx。
func (s *Store) AddTest(reqID, title, kind, cmd, expect string) (string, error) {
	reqID = strings.ToUpper(strings.TrimSpace(reqID))
	title = strings.TrimSpace(title)
	if reqID == "" || title == "" {
		return "", fmt.Errorf("%w: req_id/title 必填", os.ErrInvalid)
	}
	if strings.TrimSpace(kind) == "" {
		kind = TestKindAuto
	}
	k, ok := NormalizeTestKind(kind)
	if !ok {
		return "", fmt.Errorf("%w: kind=%q（合法 auto|manual）", os.ErrInvalid, kind)
	}
	cmd = strings.TrimSpace(cmd)
	if k == TestKindAuto && cmd == "" {
		return "", fmt.Errorf("%w: auto 用例必须给 cmd", os.ErrInvalid)
	}
	expect = strings.TrimSpace(expect)
	if expect == "" {
		expect = "rc=0"
	}
	now := nowRFC3339()
	var newID string
	err := s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM reqs WHERE id=?`, reqID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: 需求 %s 不存在（先 add-req）", os.ErrInvalid, reqID)
		}
		max, err := maxTestSuffix(tx)
		if err != nil {
			return err
		}
		newID = fmt.Sprintf("TC-%03d", max+1)
		if _, err := tx.Exec(`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?)`, newID, reqID, title, k, cmd, expect, TestStatusPending, now, now); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{
			"op": "open", "req": reqID, "title": title, "kind": k, "cmd": cmd, "expect": expect,
		})
		_, err = insertEventTx(tx, now, "test", newID, "", "cli", newID, "test:"+newID, string(payload))
		return err
	})
	if err != nil {
		return "", err
	}
	return newID, nil
}

// UpdateTest 更新用例（同值 no-op 合并；auto 用例更新后 cmd 仍不得为空）。
func (s *Store) UpdateTest(id string, u TestUpdate) (bool, error) {
	id = strings.ToUpper(strings.TrimSpace(id))
	if !tcIDRe.MatchString(id) {
		return false, fmt.Errorf("%w: 用例编号非法: %q", os.ErrInvalid, id)
	}
	if u.HasKind {
		k, ok := NormalizeTestKind(u.Kind)
		if !ok {
			return false, fmt.Errorf("%w: kind=%q（合法 auto|manual）", os.ErrInvalid, u.Kind)
		}
		u.Kind = k
	}
	changed := false
	err := s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		var cur TestCase
		err := tx.QueryRow(`SELECT id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at
			FROM testcases WHERE id=?`, id).Scan(&cur.ID, &cur.ReqID, &cur.Title, &cur.Kind, &cur.Cmd,
			&cur.Expect, &cur.Status, &cur.LastRun, &cur.LastCommit, &cur.CreatedAt, &cur.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: 用例 %s 不存在", os.ErrInvalid, id)
		}
		if err != nil {
			return err
		}
		if u.HasTitle {
			cur.Title = strings.TrimSpace(u.Title)
		}
		if u.HasKind {
			cur.Kind = u.Kind
		}
		if u.HasCmd {
			cur.Cmd = strings.TrimSpace(u.Cmd)
		}
		if u.HasExpect {
			cur.Expect = strings.TrimSpace(u.Expect)
			if cur.Expect == "" {
				cur.Expect = "rc=0"
			}
		}
		if cur.Title == "" {
			return fmt.Errorf("%w: title 不得为空", os.ErrInvalid)
		}
		if cur.Kind == TestKindAuto && cur.Cmd == "" {
			return fmt.Errorf("%w: auto 用例必须给 cmd", os.ErrInvalid)
		}
		now := nowRFC3339()
		if _, err := tx.Exec(`UPDATE testcases SET title=?,kind=?,cmd=?,expect=?,updated_at=? WHERE id=?`,
			cur.Title, cur.Kind, cur.Cmd, cur.Expect, now, id); err != nil {
			return err
		}
		changed = true
		payload, _ := json.Marshal(map[string]any{
			"op": "update", "title": cur.Title, "kind": cur.Kind, "cmd": cur.Cmd, "expect": cur.Expect,
		})
		_, err = insertEventTx(tx, now, "test_update", id, "", "cli", id,
			fmt.Sprintf("testupdate:%s:%d", id, time.Now().UnixNano()), string(payload))
		return err
	})
	return changed, err
}

// GetTest 单条用例（不存在返回 nil,nil）。
func (s *Store) GetTest(id string) (*TestCase, error) {
	id = strings.ToUpper(strings.TrimSpace(id))
	row := s.db.QueryRow(`SELECT id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at
		FROM testcases WHERE id=?`, id)
	var t TestCase
	err := row.Scan(&t.ID, &t.ReqID, &t.Title, &t.Kind, &t.Cmd, &t.Expect, &t.Status,
		&t.LastRun, &t.LastCommit, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ListTests 用例清单：reqID 空=全量；按 id 升序。
func (s *Store) ListTests(reqID string) ([]TestCase, error) {
	q := `SELECT id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at FROM testcases`
	args := []any{}
	if rid := strings.ToUpper(strings.TrimSpace(reqID)); rid != "" {
		q += ` WHERE req_id=?`
		args = append(args, rid)
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TestCase
	for rows.Next() {
		var t TestCase
		if err := rows.Scan(&t.ID, &t.ReqID, &t.Title, &t.Kind, &t.Cmd, &t.Expect, &t.Status,
			&t.LastRun, &t.LastCommit, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RecordTestResult 记录一次用例运行结果：回写 testcases 状态并追加事件。
func (s *Store) RecordTestResult(id, status string, rc int, commit, output string) error {
	id = strings.ToUpper(strings.TrimSpace(id))
	if !tcIDRe.MatchString(id) {
		return fmt.Errorf("%w: 用例编号非法: %q", os.ErrInvalid, id)
	}
	st, ok := NormalizeTestStatus(status)
	if !ok {
		return fmt.Errorf("%w: status=%q（合法 pending|pass|fail|blocked）", os.ErrInvalid, status)
	}
	commit = strings.TrimSpace(commit)
	if len(output) > 2048 {
		output = output[:2048]
	}
	now := nowRFC3339()
	return s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM testcases WHERE id=?`, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: 用例 %s 不存在", os.ErrInvalid, id)
		}
		if _, err := tx.Exec(`UPDATE testcases SET status=?,last_run=?,last_commit=?,updated_at=? WHERE id=?`,
			st, now, commit, now, id); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{
			"status": st, "rc": rc, "commit": commit, "output": output,
		})
		_, err := insertEventTx(tx, now, "test_run", id, "", "cli", id,
			fmt.Sprintf("testrun:%s:%d", id, time.Now().UnixNano()), string(payload))
		return err
	})
}

// buildTraceState 从 queryer 读当前需求/用例并组装状态（读与事务共用）。
func buildTraceState(q queryer, commit, ts string) (*TraceState, error) {
	st := &TraceState{Commit: commit, Ts: ts}
	rows, err := q.Query(`SELECT id,title,status FROM reqs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for rows.Next() {
		var r TraceReq
		if err := rows.Scan(&r.ID, &r.Title, &r.Status); err != nil {
			rows.Close()
			return nil, err
		}
		idx[r.ID] = len(st.Reqs)
		st.Reqs = append(st.Reqs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	trows, err := q.Query(`SELECT id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at FROM testcases ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var t TestCase
		if err := trows.Scan(&t.ID, &t.ReqID, &t.Title, &t.Kind, &t.Cmd, &t.Expect, &t.Status,
			&t.LastRun, &t.LastCommit, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		st.Tests = append(st.Tests, t)
		if i, ok := idx[t.ReqID]; ok {
			st.Reqs[i].TestTotal++
			switch t.Status {
			case TestStatusPass:
				st.Reqs[i].TestPass++
			case TestStatusFail:
				st.Reqs[i].TestFail++
			}
		}
	}
	if err := trows.Err(); err != nil {
		return nil, err
	}
	st.Counts.Reqs = len(st.Reqs)
	st.Counts.Tests = len(st.Tests)
	for _, r := range st.Reqs {
		if r.TestTotal > 0 {
			st.Counts.Covered++
		}
	}
	for _, t := range st.Tests {
		switch t.Status {
		case TestStatusPass:
			st.Counts.Pass++
		case TestStatusFail:
			st.Counts.Fail++
		case TestStatusPending:
			st.Counts.Pending++
		}
	}
	return st, nil
}

// upsertSnapshotTx 事务内写一条提交快照（同 commit 覆盖为最新状态）。
func upsertSnapshotTx(tx *sql.Tx, commit, ts string, stateJSON string) error {
	_, err := tx.Exec(`INSERT INTO snapshots(commit_sha,ts,state_json) VALUES(?,?,?)
		ON CONFLICT(commit_sha) DO UPDATE SET ts=excluded.ts,state_json=excluded.state_json`,
		commit, ts, stateJSON)
	return err
}

// snapshotTx commit hook 事务内快照（旧 v3 库未迁移时静默跳过，不阻断
// commit 事件入库）。
func snapshotTx(tx *sql.Tx, commit, ts string) error {
	state, err := buildTraceState(tx, commit, ts)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return err
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return upsertSnapshotTx(tx, commit, ts, string(b))
}

// SnapshotState 显式记录当前状态为某提交的快照（commit 必填）。
func (s *Store) SnapshotState(commit string) (*TraceState, error) {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return nil, fmt.Errorf("%w: commit 不能为空", os.ErrInvalid)
	}
	now := nowRFC3339()
	state, err := buildTraceState(s.db, commit, now)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	err = s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		return upsertSnapshotTx(tx, commit, now, string(b))
	})
	if err != nil {
		return nil, err
	}
	return state, nil
}

// GetSnapshot 按提交查快照：先精确后前缀（短 sha）；不存在返回 nil,nil。
func (s *Store) GetSnapshot(commit string) (*Snapshot, error) {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return nil, fmt.Errorf("%w: commit 不能为空", os.ErrInvalid)
	}
	scan := func(row *sql.Row) (*Snapshot, error) {
		var sn Snapshot
		err := row.Scan(&sn.Seq, &sn.CommitSHA, &sn.Ts, &sn.StateJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &sn, nil
	}
	sn, err := scan(s.db.QueryRow(`SELECT seq,commit_sha,ts,state_json FROM snapshots WHERE commit_sha=?`, commit))
	if err != nil || sn != nil {
		return sn, err
	}
	return scan(s.db.QueryRow(`SELECT seq,commit_sha,ts,state_json FROM snapshots WHERE commit_sha LIKE ? ORDER BY ts DESC LIMIT 1`, commit+"%"))
}

// ListSnapshots 最近快照（seq 降序）。
func (s *Store) ListSnapshots(limit int) ([]Snapshot, error) {
	q := `SELECT seq,commit_sha,ts,state_json FROM snapshots ORDER BY seq DESC`
	args := []any{}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		var sn Snapshot
		if err := rows.Scan(&sn.Seq, &sn.CommitSHA, &sn.Ts, &sn.StateJSON); err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	return out, rows.Err()
}

// BuildTraceState 当前状态（不落快照；CLI status/export 用）。
func (s *Store) BuildTraceState(commit string) (*TraceState, error) {
	return buildTraceState(s.db, commit, nowRFC3339())
}

// TraceSummary 进度汇总：需求/用例状态分布、覆盖率、最近快照。
func (s *Store) TraceSummary() (*TraceSummary, error) {
	state, err := buildTraceState(s.db, "", "")
	if err != nil {
		return nil, err
	}
	reqs, err := s.ListReqs(nil)
	if err != nil {
		return nil, err
	}
	tests, err := s.ListTests("")
	if err != nil {
		return nil, err
	}
	sum := &TraceSummary{
		Reqs:          len(reqs),
		ReqsByStatus:  map[string]int{},
		Tests:         len(tests),
		TestsByStatus: map[string]int{},
		Covered:       state.Counts.Covered,
	}
	for _, r := range reqs {
		sum.ReqsByStatus[r.Status]++
	}
	for _, t := range tests {
		sum.TestsByStatus[t.Status]++
	}
	sum.Uncovered = sum.Reqs - sum.Covered
	snaps, err := s.ListSnapshots(1)
	if err != nil {
		return nil, err
	}
	if len(snaps) > 0 {
		sum.LastSnapshot = &snaps[0]
	}
	return sum, nil
}

// ExportTraceMarkdown 渲染人类可读的需求表/用例表/变化/快照视图。
func (s *Store) ExportTraceMarkdown() (string, error) {
	state, err := buildTraceState(s.db, "", nowRFC3339())
	if err != nil {
		return "", err
	}
	events, err := s.Events(20, "")
	if err != nil {
		return "", err
	}
	snaps, err := s.ListSnapshots(10)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# 需求与用例追踪\n\n生成时间: %s\n\n", state.Ts)
	fmt.Fprintf(&b, "进度: 需求 %d（覆盖 %d / 未覆盖 %d）；用例 %d（通过 %d / 失败 %d / 待跑 %d）\n\n",
		state.Counts.Reqs, state.Counts.Covered, state.Counts.Reqs-state.Counts.Covered,
		state.Counts.Tests, state.Counts.Pass, state.Counts.Fail, state.Counts.Pending)
	b.WriteString("## 需求表\n\n| 需求 | 标题 | 状态 | 用例(通过/失败/总数) |\n|---|---|---|---|\n")
	for _, r := range state.Reqs {
		fmt.Fprintf(&b, "| %s | %s | %s | %d/%d/%d |\n", r.ID, traceMDCell(r.Title), r.Status, r.TestPass, r.TestFail, r.TestTotal)
	}
	b.WriteString("\n## 用例表\n\n| 用例 | 需求 | 标题 | 类型 | 状态 | 最近运行 | 提交 |\n|---|---|---|---|---|---|---|\n")
	for _, t := range state.Tests {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			t.ID, t.ReqID, traceMDCell(t.Title), t.Kind, t.Status, shortStr(t.LastRun, 19), shortStr(t.LastCommit, 7))
	}
	b.WriteString("\n## 最近变化\n\n| 时间 | 事件 | 条目 | 摘要 |\n|---|---|---|---|\n")
	for _, e := range events {
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", shortStr(e.Ts, 19), e.Kind, shortStr(e.ItemID, 8), traceMDCell(shortStr(e.Payload, 80)))
	}
	b.WriteString("\n## 提交状态快照\n\n| 提交 | 时间 | 需求 | 用例 | 通过 | 失败 | 待跑 |\n|---|---|---|---|---|---|---|\n")
	for _, sn := range snaps {
		var st TraceState
		_ = json.Unmarshal([]byte(sn.StateJSON), &st)
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %d |\n",
			shortStr(sn.CommitSHA, 7), shortStr(sn.Ts, 19), st.Counts.Reqs, st.Counts.Tests, st.Counts.Pass, st.Counts.Fail, st.Counts.Pending)
	}
	return b.String(), nil
}

// mdCell 表格单元格转义（换行→空格，竖线转义）。
func traceMDCell(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", `\|`)
	return s
}

// shortStr 截断到 n 字节（UTF-8 安全，仅用于展示）。
func shortStr(s string, n int) string {
	if s == "" {
		return "-"
	}
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
