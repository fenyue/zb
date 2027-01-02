package ledger

// 测试轮次落库（schema v6，2026-12-25 REQ-019）：
//   - test_runs 一轮一行（开始时间/提交/范围/触发来源/计数/总耗时/指纹）；
//   - test_results 一轮逐用例一行（run_id,test_id 主键），输出截 2048 字节；
//   - 一轮的轮次行、逐用例结果行、testcases 最新态与逐用例 test_run 事件在
//     同一事务落库（致命项 1：中途失败不留半轮）；
//   - 历史轮次（payload 无 run_id 的 test_run 事件）不入库，由读层推算（见
//     trace_read.go deriveLegacyRuns）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// traceRunDDL schema v6 两表 + 索引（Open 的 ddl 与 migrateSchema v5→v6
// 分支共用；CREATE ... IF NOT EXISTS 幂等，只建新表新索引不改写既有表）。
const traceRunDDL = `
CREATE TABLE IF NOT EXISTS test_runs (
  id          TEXT PRIMARY KEY,
  ts          TEXT NOT NULL,
  "commit"    TEXT NOT NULL DEFAULT '',
  scope       TEXT NOT NULL DEFAULT 'full',
  scope_id    TEXT NOT NULL DEFAULT '',
  trigger     TEXT NOT NULL DEFAULT 'cli',
  total       INTEGER NOT NULL DEFAULT 0,
  pass        INTEGER NOT NULL DEFAULT 0,
  fail        INTEGER NOT NULL DEFAULT 0,
  skipped     INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  fingerprint TEXT NOT NULL DEFAULT '',
  changed_files TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS test_results (
  run_id      TEXT NOT NULL,
  test_id     TEXT NOT NULL,
  req_id      TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL,
  rc          INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  output      TEXT NOT NULL DEFAULT '',
  ts          TEXT NOT NULL,
  input_fp    TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (run_id, test_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_test_results_req ON test_results(req_id, ts);
CREATE INDEX IF NOT EXISTS idx_events_item ON events(item_id, seq);
`

// 轮次范围枚举。
const (
	RunScopeFull     = "full"
	RunScopeReq      = "req"
	RunScopeOnly     = "only"
	RunScopeAffected = "affected" // 按改动影响面选择受影响用例（REQ-036）
)

// 触发来源枚举（写入值；legacy 仅读层推算产出，不接受 CLI 传入）。
const (
	TriggerCLI     = "cli"
	TriggerVerify  = "verify"
	TriggerTest    = "test"
	TriggerDeploy  = "deploy"
	TriggerRegress = "regress"
	TriggerCommit  = "commit"
	TriggerLegacy  = "legacy"
)

// outputMaxBytes 逐用例输出截断上限（与既有 RecordTestResult 一致）。
const outputMaxBytes = 2048

// TestRun 一轮测试（写路径入参与读层共用）。
type TestRun struct {
	ID           string
	Ts           string
	Commit       string
	Scope        string
	ScopeID      string
	Trigger      string
	Total        int
	Pass         int
	Fail         int
	Skipped      int
	DurationMs   int64
	Fingerprint  string
	ChangedFiles string
	Results      []TestResult
}

// TestResult 单个用例的一次执行结果。
type TestResult struct {
	TestID     string
	ReqID      string
	Status     string
	RC         int
	DurationMs int64
	Output     string
	Ts         string
	InputFP    string
}

// NormalizeTrigger 归一触发来源输入（大小写宽容）；非法返回 false。
// legacy 是读层推算标签，不接受外部写入。
func NormalizeTrigger(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case TriggerCLI, TriggerVerify, TriggerTest, TriggerDeploy, TriggerRegress, TriggerCommit:
		return s, true
	}
	return "", false
}

// triggerLabel 触发来源中文展示标签。
func triggerLabel(trigger string) string {
	switch trigger {
	case TriggerCLI:
		return "手动"
	case TriggerVerify:
		return "验收重跑"
	case TriggerTest:
		return "测试脚本"
	case TriggerDeploy:
		return "部署前"
	case TriggerRegress:
		return "回归脚本"
	case TriggerCommit:
		return "提交门"
	case TriggerLegacy:
		// 标签不带括号：它会拼进「第 N 轮 x/y 通过（<标签>）」，带括号就成了括号套括号
		return "历史推算"
	}
	return trigger
}

// normalizeRunScope 校验轮次范围；空值缺省 full。
func normalizeRunScope(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return RunScopeFull, true
	}
	switch s {
	case RunScopeFull, RunScopeReq, RunScopeOnly, RunScopeAffected:
		return s, true
	}
	return "", false
}

// ConfirmManualTest 人工用例确认落库（2027-01-01）：仅接受 manual 用例
// （auto 用例结果只能由 zb trace run 实跑产生，拒绝以免伪造通过）；写一轮
// scope=only、trigger=cli 的测试轮次（单事务：轮次行+结果行+用例最新态+
// test_run 事件），note 记入结果 output。scope≠full 不会触碰回归门状态。
func (s *Store) ConfirmManualTest(id, status, note, commit string) error {
	id = strings.ToUpper(strings.TrimSpace(id))
	st, ok := NormalizeTestStatus(status)
	if !ok || st == TestStatusPending {
		return fmt.Errorf("%w: status=%q（人工确认合法值 pass|fail|blocked）", os.ErrInvalid, status)
	}
	t, err := s.GetTest(id)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("%w: 用例 %s 不存在", os.ErrInvalid, id)
	}
	if t.Kind != TestKindManual {
		return fmt.Errorf("%w: 用例 %s 是 %s 用例，结果只能由 zb trace run 实跑产生", os.ErrInvalid, id, t.Kind)
	}
	note = strings.TrimSpace(note)
	if note == "" {
		note = "人工确认（无备注）"
	}
	pass, fail := 0, 0
	switch st {
	case TestStatusPass:
		pass = 1
	case TestStatusFail:
		fail = 1
	}
	run := &TestRun{
		Ts: FormatRFC3339(time.Now()), Commit: strings.TrimSpace(commit),
		Scope: RunScopeOnly, ScopeID: id, Trigger: TriggerCLI, Total: 1,
		Pass: pass, Fail: fail,
		Results: []TestResult{{TestID: id, ReqID: t.ReqID, Status: st, Output: note}},
	}
	return s.RecordTestRun(run)
}

// truncateOutput 输出截断到 maxBytes 字节（UTF-8 安全：不切断半个字符）。
func truncateOutput(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	b := []byte(s)[:maxBytes]
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

// FormatRFC3339 定长 UTC 时间串（CLI 记轮次开始时间用，与库内事件时间同源）。
func FormatRFC3339(t time.Time) string { return formatRFC3339(t) }

// RecordTestRun 单事务落库一轮测试：写 test_runs 一行、test_results 逐用例
// 行、更新 testcases 最新态、逐用例追加 kind=test_run 事件（payload 带
// run_id 与 duration_ms）；零结果轮次（全人工用例等）改追加一条锚点事件
// （item_id 空串、dedup=testrun:<run_id>），保证读层仍能取到该轮 seq。
// 事件 source 记本轮 trigger；结果行 ts、testcases.last_run/updated_at 与
// 锚点 ts 用入库时刻（同一事务内取一次 now，避免并发轮次用开始时间覆盖
// 最新态）。中途任一失败整轮回滚（不留半轮）。
func (s *Store) RecordTestRun(run *TestRun) error {
	if run == nil {
		return fmt.Errorf("%w: run 为空", os.ErrInvalid)
	}
	trigger, ok := NormalizeTrigger(run.Trigger)
	if !ok {
		if strings.TrimSpace(run.Trigger) == "" {
			trigger = TriggerCLI
		} else {
			return fmt.Errorf("%w: trigger=%q", os.ErrInvalid, run.Trigger)
		}
	}
	scope, ok := normalizeRunScope(run.Scope)
	if !ok {
		return fmt.Errorf("%w: scope=%q", os.ErrInvalid, run.Scope)
	}
	ts := strings.TrimSpace(run.Ts)
	if ts == "" {
		ts = nowRFC3339()
	}
	id := strings.TrimSpace(run.ID)
	if id == "" {
		id = fmt.Sprintf("run:%d", time.Now().UnixNano())
	}
	commit := strings.TrimSpace(run.Commit)
	results := make([]TestResult, len(run.Results))
	for i, r := range run.Results {
		tid := strings.ToUpper(strings.TrimSpace(r.TestID))
		if !tcIDRe.MatchString(tid) {
			return fmt.Errorf("%w: 用例编号非法: %q", os.ErrInvalid, r.TestID)
		}
		st, ok := NormalizeTestStatus(r.Status)
		if !ok {
			return fmt.Errorf("%w: status=%q（合法 pending|pass|fail|blocked）", os.ErrInvalid, r.Status)
		}
		r.TestID = tid
		r.Status = st
		r.Output = truncateOutput(r.Output, outputMaxBytes)
		results[i] = r
	}
	return s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		now := nowRFC3339() // 入库时刻：结果行 ts / 最新态 / 锚点事件共用一次取值
		if _, err := tx.Exec(`INSERT INTO test_runs(id,ts,"commit",scope,scope_id,trigger,total,pass,fail,skipped,duration_ms,fingerprint,changed_files)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, ts, commit, scope, run.ScopeID, trigger, run.Total, run.Pass, run.Fail, run.Skipped, run.DurationMs, run.Fingerprint, run.ChangedFiles); err != nil {
			return err
		}
		for _, r := range results {
			resTs := now // 结果行/事件 ts 恒取入库时刻，不随调用方传入的开始时间
			var reqID string
			err := tx.QueryRow(`SELECT req_id FROM testcases WHERE id=?`, r.TestID).Scan(&reqID)
			if err == sql.ErrNoRows {
				return fmt.Errorf("%w: 用例 %s 不存在", os.ErrInvalid, r.TestID)
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO test_results(run_id,test_id,req_id,status,rc,duration_ms,output,ts,input_fp)
				VALUES(?,?,?,?,?,?,?,?,?)`, id, r.TestID, reqID, r.Status, r.RC, r.DurationMs, r.Output, resTs, r.InputFP); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE testcases SET status=?,last_run=?,last_commit=?,input_fp=?,updated_at=? WHERE id=?`,
				r.Status, now, commit, r.InputFP, now, r.TestID); err != nil {
				return err
			}
			payload, err := json.Marshal(map[string]any{
				"status": r.Status, "rc": r.RC, "commit": commit, "output": r.Output,
				"run_id": id, "duration_ms": r.DurationMs,
			})
			if err != nil {
				return err
			}
			if _, err := insertEventTx(tx, resTs, "test_run", r.TestID, "", trigger, r.TestID,
				fmt.Sprintf("testrun:%s:%s", r.TestID, id), string(payload)); err != nil {
				return err
			}
		}
		if len(results) == 0 {
			// 零结果轮次锚点：读层按 payload.run_id 认领 seq（item_id 空串不误挂条目）。
			payload, err := json.Marshal(map[string]any{
				"run_id": id, "status": "", "commit": commit,
				"total": run.Total, "scope": scope, "trigger": trigger,
			})
			if err != nil {
				return err
			}
			if _, err := insertEventTx(tx, now, "test_run", "", "", trigger, "",
				"testrun:"+id, string(payload)); err != nil {
				return err
			}
		}
		return nil
	})
}
