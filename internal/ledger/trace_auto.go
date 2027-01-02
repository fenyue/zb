package ledger

// 追踪自动化（2026-12-24，task/2026-12-24-追踪自动化触发.md）：
//   - trace_intakes：UserPromptSubmit hook 把用户新点自动登记（过滤寒暄/
//     斜杠/过短、同会话 30 分钟去重），Stop hook 对未处理点续跑提醒一次；
//   - trace_gate（meta）：zb trace run 轮次结束时写展示态（指纹/状态/计数）；
//     回归门判定改按用例新鲜度（status=pass 且 input_fp==当前输入指纹，
//     REQ-036），不再比对整树指纹；guard 在 git commit 前判定，不符即拒绝
//     提交（fail-open 仅限 DB/git/go list 异常）；
//   - TraceStatus：SessionStart inject 的追踪状态段数据面。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// traceIntakeDDL schema v5 用户新点自动登记表（trace_auto.go 单一来源，
// Open 的 ddl 与 migrateSchema v4→v5 分支共用）。
const traceIntakeDDL = `
CREATE TABLE IF NOT EXISTS trace_intakes (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  ts         TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '',
  prompt     TEXT NOT NULL,
  status     TEXT NOT NULL DEFAULT 'open',
  req_id     TEXT NOT NULL DEFAULT '',
  reminded   INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_trace_intakes_status ON trace_intakes(status, id);
`

// 用户点状态枚举。
const (
	IntakeOpen      = "open"
	IntakeProcessed = "processed"
	IntakeDismissed = "dismissed"

	intakePromptMax = 4000
)

// intakeAckRe 纯确认/寒暄（不登记为用户点）。
var intakeAckRe = regexp.MustCompile(`(?i)^(好|好的|好滴|行|可以|继续|继续吧|嗯|嗯嗯|ok|okay|yes|y|no|n|对|是|收到|明白|知道了|开始|确认|没问题|go|continue|thanks|谢谢)[。.!！?？\s]*$`)

// TraceIntake 用户点登记行。
type TraceIntake struct {
	ID        int64  `json:"id"`
	Ts        string `json:"ts"`
	SessionID string `json:"session_id"`
	Prompt    string `json:"prompt"`
	Status    string `json:"status"`
	ReqID     string `json:"req_id"`
	Reminded  bool   `json:"reminded"`
	UpdatedAt string `json:"updated_at"`
}

func truncatePromptRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// RecordIntake 登记一条用户点（寒暄/斜杠/过短/同会话 30 分钟内重复返回
// inserted=false 零写入）。
func (s *Store) RecordIntake(sessionID, prompt string) (id int64, inserted bool, err error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" || strings.HasPrefix(prompt, "/") || len([]rune(prompt)) < 4 || intakeAckRe.MatchString(prompt) {
		return 0, false, nil
	}
	prompt = truncatePromptRunes(prompt, intakePromptMax)
	now := nowRFC3339()
	cutoff := formatRFC3339(time.Now().Add(-30 * time.Minute))
	// 锁窗用 hookLockTimeout（2s）而非 cliLockTimeout（4s）：本函数由
	// UserPromptSubmit hook 的 steer 调用，4s 排队 + 其他等待会击穿注册
	// 超时；等不到锁即放弃本次登记（fail-open，下条消息照常登记）。
	err = s.writeTx(hookLockTimeout, sessionID, func(tx *sql.Tx) error {
		var existing int64
		qerr := tx.QueryRow(`SELECT id FROM trace_intakes WHERE session_id=? AND prompt=? AND ts>=? LIMIT 1`,
			sessionID, prompt, cutoff).Scan(&existing)
		if qerr == nil {
			return nil // 同会话 30 分钟内重复
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		res, ierr := tx.Exec(`INSERT INTO trace_intakes(ts,session_id,prompt,status,reminded,updated_at)
			VALUES(?,?,?,?,0,?)`, now, sessionID, prompt, IntakeOpen, now)
		if ierr != nil {
			return ierr
		}
		if n, _ := res.LastInsertId(); n > 0 {
			id = n
		}
		inserted = true
		_, eerr := insertEventTx(tx, now, "intake", "", sessionID, "hook", fmt.Sprintf("%d", id),
			fmt.Sprintf("intake:%d", id), fmt.Sprintf(`{"id":%d,"prompt":%s}`, id, jsonString(truncatePromptRunes(prompt, 200))))
		return eerr
	})
	if err != nil {
		return 0, false, err
	}
	return id, inserted, nil
}

func scanIntake(row interface{ Scan(...any) error }) (*TraceIntake, error) {
	var it TraceIntake
	var rem int
	if err := row.Scan(&it.ID, &it.Ts, &it.SessionID, &it.Prompt, &it.Status, &it.ReqID, &rem, &it.UpdatedAt); err != nil {
		return nil, err
	}
	it.Reminded = rem != 0
	return &it, nil
}

// GetIntake 单条用户点（不存在返回 nil,nil）。
func (s *Store) GetIntake(id int64) (*TraceIntake, error) {
	it, err := scanIntake(s.db.QueryRow(`SELECT id,ts,session_id,prompt,status,req_id,reminded,updated_at
		FROM trace_intakes WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// ListIntakes 用户点清单（status 空=全量；id 降序）。
func (s *Store) ListIntakes(status string, limit int) ([]TraceIntake, error) {
	q := `SELECT id,ts,session_id,prompt,status,req_id,reminded,updated_at FROM trace_intakes`
	args := []any{}
	if st := strings.TrimSpace(status); st != "" {
		q += ` WHERE status=?`
		args = append(args, st)
	}
	q += ` ORDER BY id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TraceIntake
	for rows.Next() {
		it, err := scanIntake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// ProcessIntake 标记用户点已落实为需求（reqID 可空）。
func (s *Store) ProcessIntake(id int64, reqID string) error {
	return s.updateIntakeStatus(id, IntakeProcessed, reqID)
}

// DismissIntake 显式忽略用户点（纯咨询/闲聊/重复）。
func (s *Store) DismissIntake(id int64) error {
	return s.updateIntakeStatus(id, IntakeDismissed, "")
}

func (s *Store) updateIntakeStatus(id int64, status, reqID string) error {
	return s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE trace_intakes SET status=?, req_id=?, updated_at=? WHERE id=?`,
			status, reqID, nowRFC3339(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: 用户点 #%d 不存在", os.ErrInvalid, id)
		}
		return nil
	})
}

// TakeIntakeToRemind Stop hook 用：取该会话最早一条未提醒的 open 用户点并
// 置 reminded=1（每条只提醒一次防续跑循环）。库不存在/无点返回 nil,nil。
func TakeIntakeToRemind(dataDir, root, session string) (*TraceIntake, error) {
	return TakeIntakeToRemindWithTimeout(dataDir, root, session, hookLockTimeout)
}

// isSQLiteBusyErr 判断错误是否为 SQLite 锁忙（database is locked /
// SQLITE_BUSY，小写匹配；与 deliveryguard.isLockError 同口径）。
func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "sqlite_locked")
}

// TakeIntakeToRemindWithTimeout 同 TakeIntakeToRemind，总等待预算由调用方
// 指定（形态同 RecordHookEventWithTimeout）：打开库的 SQLite busy_timeout
// 与 .lock 写锁等待窗各受 lockTimeout 约束（最坏约 2×lockTimeout；不做
// schema 自动迁移——迁移写锁窗 cliLockTimeout 4s 会击穿 hook 预算，旧 schema
// 无 trace_intakes 表视为无点静默返回）。锁/库忙超时返回 ErrLockTimeout 且
// 不消费 reminded——放弃提醒的那一回合绝不能把 reminded 置 1，否则下回合
// 不再提醒、用户点被静默吞掉。事务已提交（reminded=1）但备份轮转失败属
// 非致命告警，仍返回本次用户点（避免「已消费却没提醒」）。
func TakeIntakeToRemindWithTimeout(dataDir, root, session string, lockTimeout time.Duration) (*TraceIntake, error) {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(session) == "" {
		return nil, nil
	}
	busyMs := int(lockTimeout.Milliseconds())
	if busyMs < 1 {
		busyMs = 1
	}
	st, err := openExistingHookBounded(dataDir, root, busyMs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		if isSQLiteBusyErr(err) {
			return nil, ErrLockTimeout
		}
		return nil, err
	}
	defer st.Close()
	// 旧 schema 无 trace_intakes 表（不迁移）：无用户点，静默返回。
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='trace_intakes'`).Scan(&n); err != nil {
		if isSQLiteBusyErr(err) {
			return nil, ErrLockTimeout
		}
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	// 写锁等待窗直接用 lockTimeout 而非「剩余」：开库/元信息查询在慢盘负载下
	// 可耗掉数百毫秒，若按剩余计算会在锁其实空闲时也直接判超时（实测整包测试
	// 负载下 TestHookStopBlockMergesApproval 假红）。锁空闲时 writeTx 立即成功；
	// 锁被占用时总等待 ≤ 开库窗 + lockTimeout ≈ 2×lockTimeout（与注释一致）。
	var out *TraceIntake
	err = st.writeTx(lockTimeout, session, func(tx *sql.Tx) error {
		it, err := scanIntake(tx.QueryRow(`SELECT id,ts,session_id,prompt,status,req_id,reminded,updated_at
			FROM trace_intakes WHERE session_id=? AND status='open' AND reminded=0 ORDER BY id LIMIT 1`, session))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE trace_intakes SET reminded=1, updated_at=? WHERE id=?`, nowRFC3339(), it.ID); err != nil {
			return err
		}
		it.Reminded = true
		out = it
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrBackupRotateAfterCommit) {
			return out, nil // 事务已提交：备份轮转告警非致命（有 out 仍返回，无 out 视为无点）
		}
		if errors.Is(err, ErrLockTimeout) || isSQLiteBusyErr(err) {
			return nil, ErrLockTimeout
		}
		return nil, err
	}
	return out, nil
}

// ---- 回归门（提交前卡住）----

// metaTraceGate meta 键：最近一次完整 zb trace run 的门状态。
const metaTraceGate = "trace_gate"

// TraceGateState 回归门状态（工作树+用例指纹 / pass|fail / 计数）。
type TraceGateState struct {
	Fingerprint string `json:"fingerprint"`
	Status      string `json:"status"`
	Ts          string `json:"ts"`
	Commit      string `json:"commit"`
	Pass        int    `json:"pass"`
	Fail        int    `json:"fail"`
}

// SetTraceGate 写回归门状态（zb trace run 全量结束后调用）。
func (s *Store) SetTraceGate(fp, status, commit string, pass, fail int) error {
	b, err := json.Marshal(TraceGateState{
		Fingerprint: fp, Status: status, Ts: nowRFC3339(), Commit: commit, Pass: pass, Fail: fail,
	})
	if err != nil {
		return err
	}
	return s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		return setMetaTx(tx, metaTraceGate, string(b))
	})
}

// TraceGate 读回归门状态（未运行返回 nil,nil）。
func (s *Store) TraceGate() (*TraceGateState, error) {
	raw, err := s.MetaValue(metaTraceGate)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, err
	}
	var g TraceGateState
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		return nil, nil // 损坏按未运行处理
	}
	return &g, nil
}

// TraceTreeFingerprint 当前工作树指纹：HEAD + `git diff HEAD` 内容哈希 +
// 未跟踪文件内容哈希（≤200 个）。git 异常上抛（调用方 fail-open）。
//
// Deprecated: 回归门已改用用例级输入指纹（TestInputFingerprint /
// AffectedTests，REQ-036）；本函数与 TraceGateFingerprint 仅保留供门状态
// 展示（meta trace_gate）兼容。
func TraceTreeFingerprint(root string) (string, error) {
	sha, _, _, err := GitHead(root, 3*time.Second)
	if err != nil {
		return "", err
	}
	diff, err := gitOutput(root, 3*time.Second, "diff", "HEAD")
	if err != nil {
		return "", err
	}
	untracked, err := gitOutput(root, 3*time.Second, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "head:%s\n", sha)
	ds := sha256.Sum256([]byte(diff))
	fmt.Fprintf(h, "diff:%x\n", ds)
	for i, name := range strings.Split(strings.TrimSpace(untracked), "\n") {
		if name == "" {
			continue
		}
		if i >= 200 {
			fmt.Fprintln(h, "more")
			break
		}
		b, rerr := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if rerr != nil {
			fmt.Fprintf(h, "u:%s:err\n", name)
			continue
		}
		us := sha256.Sum256(b)
		fmt.Fprintf(h, "u:%s:%x\n", name, us)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// TraceGateFingerprint 工作树指纹 + auto 用例定义哈希（改用例后旧通过失效）。
//
// Deprecated: 同 TraceTreeFingerprint，仅作门状态展示用。
func (s *Store) TraceGateFingerprint(root string) (string, error) {
	fp, err := TraceTreeFingerprint(root)
	if err != nil {
		return "", err
	}
	tests, err := s.ListTests("")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, t := range tests {
		if t.Kind == TestKindAuto {
			fmt.Fprintf(h, "%s|%s|%s\n", t.ID, t.Cmd, t.Expect)
		}
	}
	return fp + ":" + hex.EncodeToString(h.Sum(nil)), nil
}

// TraceGateVerdict 回归门判定（REQ-036 按用例新鲜度）：对每个 auto 用例
// 计算当前输入指纹，全部 status==pass 且 input_fp==当前 → 放行；否则拒绝并
// 列出需重跑用例（前 5 个 + 总数）。enforced=false 表示不适用（无 auto 用例/
// DB 或 git/go list 异常 fail-open）。
func (s *Store) TraceGateVerdict(root string) (enforced, ok bool, reason string) {
	tests, err := s.ListTests("")
	if err != nil {
		return false, true, ""
	}
	auto := make([]TestCase, 0, len(tests))
	for _, t := range tests {
		if t.Kind == TestKindAuto {
			auto = append(auto, t)
		}
	}
	if len(auto) == 0 {
		return false, true, ""
	}
	affected, reasons, aerr := AffectedTests(root, auto)
	if aerr != nil {
		return false, true, "" // git/go list 异常 fail-open（不误拦）
	}
	if len(affected) == 0 {
		return true, true, ""
	}
	const maxList = 5
	parts := make([]string, 0, maxList)
	for i, t := range affected {
		if i >= maxList {
			break
		}
		parts = append(parts, fmt.Sprintf("%s %s", t.ID, reasons[t.ID]))
	}
	list := strings.Join(parts, "、")
	if len(affected) > maxList {
		list += fmt.Sprintf(" 等共 %d 条", len(affected))
	}
	return true, false, fmt.Sprintf("需重跑 %d 条 auto 用例（%s）；请运行 zb trace run（默认只跑受影响用例）", len(affected), list)
}

// ---- SessionStart 状态段 ----

// TraceStatus 注入/展示用追踪状态汇总。
type TraceStatus struct {
	OpenIntakes int    `json:"open_intakes"`
	Reqs        int    `json:"reqs"`
	Covered     int    `json:"covered"`
	Tests       int    `json:"tests"`
	Pass        int    `json:"pass"`
	Fail        int    `json:"fail"`
	GateStatus  string `json:"gate_status"`
	GateCommit  string `json:"gate_commit"`
	GateTs      string `json:"gate_ts"`
}

// TraceStatus 当前追踪状态（只读查询）。
func (s *Store) TraceStatus() (*TraceStatus, error) {
	sum, err := s.TraceSummary()
	if err != nil {
		return nil, err
	}
	out := &TraceStatus{
		Reqs:    sum.Reqs,
		Covered: sum.Covered,
		Tests:   sum.Tests,
		Pass:    sum.TestsByStatus[TestStatusPass],
		Fail:    sum.TestsByStatus[TestStatusFail],
	}
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM trace_intakes WHERE status='open'`).Scan(&out.OpenIntakes)
	if g, gerr := s.TraceGate(); gerr == nil && g != nil {
		out.GateStatus = g.Status
		out.GateCommit = g.Commit
		out.GateTs = g.Ts
	}
	return out, nil
}

// ReadTraceStatusAt 按库文件只读短开取状态（inject 用；不建库不写）。
func ReadTraceStatusAt(dbPath string) (*TraceStatus, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return (&Store{dbPath: dbPath, db: db}).TraceStatus()
}
