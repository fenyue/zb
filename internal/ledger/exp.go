package ledger

// 实验循环存储层（zb exp，2026-11-28，autoresearch 插件替代）：表结构、CRUD、
// 状态机与假 keep 判定。
//
// 语义不变量：
//   - exp_sessions 每会话一行（name/metric/direction/repo_dir + 冻结指纹）；
//     exp_runs 每次测量一行：status 空=pending，决策后写 keep/discard/crash/
//     checks_failed；被新 run 取代的 pending 记 superseded（status 列无 CHECK，
//     取值只由本文件单一出口写）。
//   - baseline=首个有主指标的 run（参照原点，此后不变）；best=已 keep 的
//     最小/最大值。假 keep：keep 的主指标必须严格优于 best——best 未设时对
//     baseline 比较，两者皆空（首次有指标即 keep）才无条件接受。
//   - 决策两阶段：PrepareExpLog 只读预检（状态机+假 keep），CLI 完成 git
//     副作用（commit/checkout）后 ApplyExpLog 落库——git 失败绝不改库。
//   - 写路径统一 writeTx（锁+事务+备份轮转不变量）；reset 显式删 runs 再删
//     session（级联删除由 SQL 两表删除保证；DDL 的 ON DELETE CASCADE 是
//     **声明性**的——本包未开 PRAGMA foreign_keys=ON，实际不生效）。
//   - 主指标必须是有限值（拒绝 NaN/±Inf）：非线性值会毒化 best/baseline 比较
//     （lower 方向一旦 best=NaN 恒无值能 keep）并让导出 HTML 出现 NaN。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// expDDL 实验循环两表（v3 新增；CREATE TABLE IF NOT EXISTS 幂等，旧库由
// migrateSchema v2→v3 分支与 Open 的 ddl 共同保证就位）。
const expDDL = `
CREATE TABLE IF NOT EXISTS exp_sessions (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  name        TEXT NOT NULL,
  metric      TEXT NOT NULL,
  unit        TEXT,
  direction   TEXT NOT NULL CHECK(direction IN ('lower','higher')),
  repo_dir    TEXT NOT NULL,
  baseline    REAL,
  best        REAL,
  measure_sha TEXT,
  checks_sha  TEXT,
  created_at  TEXT NOT NULL,
  ended_at    TEXT
);
CREATE TABLE IF NOT EXISTS exp_runs (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id   INTEGER NOT NULL REFERENCES exp_sessions(id) ON DELETE CASCADE, -- 声明性：未开 PRAGMA foreign_keys=ON，不生效；级联由 ResetExpSession 显式删两表
  run_no       INTEGER NOT NULL,
  status       TEXT,
  metric       REAL,
  metrics_json TEXT,
  duration_ms  INTEGER,
  "desc"       TEXT,
  asi_json     TEXT,
  commit_sha   TEXT,
  created_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_exp_runs_session ON exp_runs(session_id, run_no);
`

// 实验 run 状态（落库 slug；pending=空串）。
const (
	ExpStatusPending      = ""
	ExpStatusKeep         = "keep"
	ExpStatusDiscard      = "discard"
	ExpStatusCrash        = "crash"
	ExpStatusChecksFailed = "checks_failed"
	// ExpStatusSuperseded 未决策的旧 run 被新 run 取代（非 log 可选值）。
	ExpStatusSuperseded = "superseded"
)

// 指标方向（session.direction 的合法取值）。
const (
	ExpDirectionLower  = "lower"
	ExpDirectionHigher = "higher"
)

// ExpSession 实验会话行（json 形态=CLI status/export 契约）。
type ExpSession struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Metric     string   `json:"metric"`
	Unit       string   `json:"unit"`
	Direction  string   `json:"direction"`
	RepoDir    string   `json:"repo_dir"`
	Baseline   *float64 `json:"baseline"`
	Best       *float64 `json:"best"`
	MeasureSHA string   `json:"measure_sha"`
	ChecksSHA  string   `json:"checks_sha"`
	CreatedAt  string   `json:"created_at"`
	EndedAt    string   `json:"ended_at"`
}

// ExpRun 单次测量/决策行（json 形态=CLI status/export 契约）。
type ExpRun struct {
	ID          int64    `json:"id"`
	SessionID   int64    `json:"session_id"`
	RunNo       int      `json:"run_no"`
	Status      string   `json:"status"`
	Metric      *float64 `json:"metric"`
	MetricsJSON string   `json:"metrics_json"`
	DurationMS  int64    `json:"duration_ms"`
	Desc        string   `json:"desc"`
	ASIJSON     string   `json:"asi_json"`
	CommitSHA   string   `json:"commit_sha"`
	CreatedAt   string   `json:"created_at"`
}

// NormalizeExpStatus 归档状态输入：仅 keep/discard/crash/checks_failed 可 log。
func NormalizeExpStatus(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case ExpStatusKeep:
		return ExpStatusKeep, true
	case ExpStatusDiscard:
		return ExpStatusDiscard, true
	case ExpStatusCrash:
		return ExpStatusCrash, true
	case ExpStatusChecksFailed:
		return ExpStatusChecksFailed, true
	}
	return "", false
}

// ExpStatusLabel 状态→中文展示标签（CLI/HTML 共用映射）。
func ExpStatusLabel(status string) string {
	switch status {
	case ExpStatusPending:
		return "待定"
	case ExpStatusKeep:
		return "保留"
	case ExpStatusDiscard:
		return "丢弃"
	case ExpStatusCrash:
		return "崩溃"
	case ExpStatusChecksFailed:
		return "检查失败"
	case ExpStatusSuperseded:
		return "已被取代"
	}
	return status // 未知取值原样透出（不臆造标签）
}

// ExpFinite 报告指标值是否有限（拒绝 NaN/±Inf）。非有限值会毒化
// best/baseline 比较（NaN 与任何值比较恒 false，lower 方向一旦 best=NaN 就
// 再无值能 keep）并让导出 HTML 出现 NaN——所有入口（run 解析 / --metric /
// 落库）共用本判据。
func ExpFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// ExpBetter 判定 a 是否严格优于 b（direction=lower 则更小更优）。
func ExpBetter(direction string, a, b float64) bool {
	if direction == ExpDirectionHigher {
		return a > b
	}
	return a < b
}

// ExpCreated 新建实验会话入参。
type ExpCreated struct {
	Name       string
	Metric     string
	Unit       string
	Direction  string // 空=lower
	RepoDir    string // 仓库根绝对路径（缺省=进程 cwd）
	MeasureSHA string // .auto/measure.sh 冻结指纹（空=无此文件）
	ChecksSHA  string // .auto/checks.sh 冻结指纹
}

// CreateExpSession 建实验会话（可为同库追加新会话；status 默认最近一个）。
func (s *Store) CreateExpSession(in ExpCreated) (*ExpSession, error) {
	name := strings.TrimSpace(in.Name)
	metric := strings.TrimSpace(in.Metric)
	if name == "" {
		return nil, fmt.Errorf("%w: 会话名必填", os.ErrInvalid)
	}
	if metric == "" || strings.ContainsAny(metric, " \t\r\n") {
		return nil, fmt.Errorf("%w: --metric 必填且不含空白（得 %q）", os.ErrInvalid, in.Metric)
	}
	dir := strings.ToLower(strings.TrimSpace(in.Direction))
	if dir == "" {
		dir = ExpDirectionLower
	}
	if dir != ExpDirectionLower && dir != ExpDirectionHigher {
		return nil, fmt.Errorf("%w: --direction=%q（lower|higher）", os.ErrInvalid, in.Direction)
	}
	repoDir := strings.TrimSpace(in.RepoDir)
	if repoDir == "" {
		return nil, fmt.Errorf("%w: 仓库根缺失", os.ErrInvalid)
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("解析仓库根 %s: %w", repoDir, err)
	}
	now := nowRFC3339()
	var id int64
	err = s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO exp_sessions(name,metric,unit,direction,repo_dir,measure_sha,checks_sha,created_at)
			VALUES(?,?,?,?,?,?,?,?)`,
			name, metric, nullIfEmpty(in.Unit), dir, filepath.Clean(abs),
			nullIfEmpty(in.MeasureSHA), nullIfEmpty(in.ChecksSHA), now)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("落库实验会话: %w", err)
	}
	return s.GetExpSession(id)
}

// GetExpSession 按 id 取会话（不存在返回 nil,nil）。
func (s *Store) GetExpSession(id int64) (*ExpSession, error) {
	row := s.db.QueryRow(`SELECT `+expSessionCols+` FROM exp_sessions WHERE id=?`, id)
	sess, err := scanExpSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// CurrentExpSession 最近一次实验会话（无会话返回 nil,nil）。
func (s *Store) CurrentExpSession() (*ExpSession, error) {
	row := s.db.QueryRow(`SELECT ` + expSessionCols + ` FROM exp_sessions ORDER BY id DESC LIMIT 1`)
	sess, err := scanExpSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// ExpRunInput 一次测量的落库入参（status 恒 pending）。
type ExpRunInput struct {
	SessionID  int64
	Metric     *float64           // 主指标（NULL=本次未解析到）
	Metrics    map[string]float64 // 其余指标（含 checks_exit 等附加项）
	DurationMS int64
}

// AddExpRun 追加一次测量：旧 pending 置 superseded → 取 run_no → 首指标定
// baseline → 插入 pending 行。metric 非有限值（NaN/±Inf）一律拒绝落库。
func (s *Store) AddExpRun(in ExpRunInput) (*ExpRun, error) {
	if in.Metric != nil && !ExpFinite(*in.Metric) {
		return nil, fmt.Errorf("%w: 主指标 %v 非有限值（拒绝 NaN/Inf）", os.ErrInvalid, *in.Metric)
	}
	for name, v := range in.Metrics {
		if !ExpFinite(v) {
			return nil, fmt.Errorf("%w: 指标 %s=%v 非有限值（拒绝 NaN/Inf）", os.ErrInvalid, name, v)
		}
	}
	metricsJSON := ""
	if len(in.Metrics) > 0 {
		b, err := json.Marshal(in.Metrics)
		if err != nil {
			return nil, fmt.Errorf("序列化指标: %w", err)
		}
		metricsJSON = string(b)
	}
	now := nowRFC3339()
	out := ExpRun{
		SessionID: in.SessionID, Status: ExpStatusPending, Metric: in.Metric,
		MetricsJSON: metricsJSON, DurationMS: in.DurationMS, CreatedAt: now,
	}
	err := s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		var baseline, best sql.NullFloat64
		var direction string
		err := tx.QueryRow(`SELECT direction,baseline,best FROM exp_sessions WHERE id=?`, in.SessionID).
			Scan(&direction, &baseline, &best)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: 会话 %d 不存在", os.ErrInvalid, in.SessionID)
		}
		if err != nil {
			return err
		}
		// 未决策的旧 run 被本次取代（状态机恒只有一个 pending）。
		if _, err := tx.Exec(`UPDATE exp_runs SET status=? WHERE session_id=? AND status IS NULL`,
			ExpStatusSuperseded, in.SessionID); err != nil {
			return err
		}
		var maxNo int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(run_no),0) FROM exp_runs WHERE session_id=?`, in.SessionID).
			Scan(&maxNo); err != nil {
			return err
		}
		out.RunNo = maxNo + 1
		// 首个有主指标的 run 自动成为 baseline（参照原点，此后不变）。
		if !baseline.Valid && in.Metric != nil {
			if _, err := tx.Exec(`UPDATE exp_sessions SET baseline=? WHERE id=?`, *in.Metric, in.SessionID); err != nil {
				return err
			}
		}
		res, err := tx.Exec(`INSERT INTO exp_runs(session_id,run_no,metric,metrics_json,duration_ms,created_at)
			VALUES(?,?,?,?,?,?)`, in.SessionID, out.RunNo, nullFloat(in.Metric), metricsJSON, in.DurationMS, now)
		if err != nil {
			return err
		}
		out.ID, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("落库实验 run: %w", err)
	}
	return &out, nil
}

// ExpRuns 会话的 run 列表（run_no 升序；limit>0=只取最近 limit 条）。
func (s *Store) ExpRuns(sessionID int64, limit int) ([]ExpRun, error) {
	rows, err := s.db.Query(`SELECT `+expRunCols+` FROM exp_runs WHERE session_id=? ORDER BY run_no`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExpRun
	for rows.Next() {
		r, err := scanExpRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// ExpPendingRun 会话最近一次未决策 run（无则 nil,nil）。
func (s *Store) ExpPendingRun(sessionID int64) (*ExpRun, error) {
	row := s.db.QueryRow(`SELECT `+expRunCols+` FROM exp_runs
		WHERE session_id=? AND status IS NULL ORDER BY run_no DESC LIMIT 1`, sessionID)
	r, err := scanExpRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ExpDecision log 决策的只读预检产物。
type ExpDecision struct {
	Session *ExpSession
	Run     *ExpRun
	Metric  *float64 // 定稿主指标（--metric 覆盖或 run 自身；crash 类可为空）
}

// PrepareExpLog 只读预检：状态机（log 必须对应最近 pending run）+ 假 keep
// 判定 + 定稿主指标。返回错误一律包裹 os.ErrInvalid（CLI 映射 exit 2）。
//
// --metric 覆写仅用于「run 未解析到主指标」的补录：run 已有实测值时拒绝
// （绝不覆盖实测数据）。参与比较/落库的主指标必须有限（拒绝 NaN/±Inf）。
func (s *Store) PrepareExpLog(sessionID int64, status string, metricOverride *float64) (*ExpDecision, error) {
	st, ok := NormalizeExpStatus(status)
	if !ok {
		return nil, fmt.Errorf("%w: --status=%q（keep|discard|crash|checks_failed）", os.ErrInvalid, status)
	}
	if metricOverride != nil && !ExpFinite(*metricOverride) {
		return nil, fmt.Errorf("%w: --metric=%v 非有限值（拒绝 NaN/Inf）", os.ErrInvalid, *metricOverride)
	}
	sess, err := s.GetExpSession(sessionID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, fmt.Errorf("%w: 会话 %d 不存在", os.ErrInvalid, sessionID)
	}
	run, err := s.ExpPendingRun(sessionID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, fmt.Errorf("%w: 无待定 run——先 zb exp run（同一 run 不可重复 log）", os.ErrInvalid)
	}
	metric := run.Metric
	if metricOverride != nil {
		if run.Metric != nil {
			return nil, fmt.Errorf("%w: run #%d 已有实测指标 %s，--metric 仅用于无 METRIC 行补录（不覆写实测值）",
				os.ErrInvalid, run.RunNo, ExpFormatValue(run.Metric))
		}
		metric = metricOverride
	}
	if metric != nil && !ExpFinite(*metric) {
		return nil, fmt.Errorf("%w: run #%d 主指标 %v 非有限值（拒绝 NaN/Inf；请 --metric 补录有限值）",
			os.ErrInvalid, run.RunNo, *metric)
	}
	// 只有 keep 必须有主指标（discard/crash/checks_failed 允许无指标定案）。
	if st == ExpStatusKeep {
		if metric == nil {
			return nil, fmt.Errorf("%w: run #%d 未解析到主指标，须 --metric 指定", os.ErrInvalid, run.RunNo)
		}
		target := sess.Best
		if target == nil {
			target = sess.Baseline
		}
		if target != nil && !ExpBetter(sess.Direction, *metric, *target) {
			return nil, expFakeKeepError(sess, *metric)
		}
	}
	return &ExpDecision{Session: sess, Run: run, Metric: metric}, nil
}

// ApplyExpLog 写回决策：run 状态/metric/desc/asi/commit_sha + keep 推进 best
// （baseline 未定则回填）。run 必须仍是 pending（守卫 UPDATE 防重复 log）。
func (s *Store) ApplyExpLog(d *ExpDecision, status, desc, asiJSON, commitSHA string) error {
	if d == nil || d.Session == nil || d.Run == nil {
		return fmt.Errorf("%w: 决策产物缺失", os.ErrInvalid)
	}
	if d.Metric != nil && !ExpFinite(*d.Metric) {
		return fmt.Errorf("%w: 决策主指标 %v 非有限值（拒绝 NaN/Inf）", os.ErrInvalid, *d.Metric)
	}
	st, ok := NormalizeExpStatus(status)
	if !ok {
		return fmt.Errorf("%w: --status=%q", os.ErrInvalid, status)
	}
	return s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		// metric 只在 NULL 时补录（无 METRIC 行的 run 用 --metric 定稿）；
		// 已有实测值绝不覆写。
		res, err := tx.Exec(`UPDATE exp_runs SET status=?,
				metric=CASE WHEN metric IS NULL THEN ? ELSE metric END, "desc"=COALESCE(NULLIF(?,''),"desc"),
				asi_json=COALESCE(NULLIF(?,''),asi_json),
				commit_sha=COALESCE(NULLIF(?,''),commit_sha)
			WHERE id=? AND status IS NULL`,
			st, nullFloat(d.Metric), strings.TrimSpace(desc), asiJSON, commitSHA, d.Run.ID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: run #%d 已定状态（不可重复 log）", os.ErrInvalid, d.Run.RunNo)
		}
		if st != ExpStatusKeep {
			return nil
		}
		if d.Metric == nil {
			return fmt.Errorf("%w: keep 缺主指标", os.ErrInvalid)
		}
		var baseline, best sql.NullFloat64
		var direction string
		if err := tx.QueryRow(`SELECT direction,baseline,best FROM exp_sessions WHERE id=?`, d.Session.ID).
			Scan(&direction, &baseline, &best); err != nil {
			return err
		}
		needBaseline := !baseline.Valid
		needBest := !best.Valid || ExpBetter(direction, *d.Metric, best.Float64)
		if !needBaseline && !needBest {
			return nil
		}
		if needBaseline {
			if _, err := tx.Exec(`UPDATE exp_sessions SET baseline=? WHERE id=?`, *d.Metric, d.Session.ID); err != nil {
				return err
			}
		}
		if needBest {
			if _, err := tx.Exec(`UPDATE exp_sessions SET best=? WHERE id=?`, *d.Metric, d.Session.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetExpSession 删除会话与其全部 runs（--yes 确认由 CLI 层负责）。
func (s *Store) ResetExpSession(sessionID int64) (int64, error) {
	var deleted int64
	err := s.writeTx(cliLockTimeout, "", func(tx *sql.Tx) error {
		var err error
		res, err := tx.Exec(`DELETE FROM exp_runs WHERE session_id=?`, sessionID)
		if err != nil {
			return err
		}
		if deleted, err = res.RowsAffected(); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM exp_sessions WHERE id=?`, sessionID)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("删除实验会话: %w", err)
	}
	return deleted, nil
}

// ExpHypothesis 已试方向（asi.hypothesis 摘要）。
type ExpHypothesis struct {
	RunNo      int    `json:"run_no"`
	Status     string `json:"status"`
	Hypothesis string `json:"hypothesis"`
	Desc       string `json:"desc"`
}

// ExpStatusReport status 命令的完整产物（--json 即本结构）。
type ExpStatusReport struct {
	Session    *ExpSession     `json:"session"`
	Baseline   *float64        `json:"baseline"`
	Best       *float64        `json:"best"`
	TotalRuns  int             `json:"total_runs"`
	Keeps      int             `json:"keeps"`
	Runs       []ExpRun        `json:"runs"` // 最近 10 条，最新在前
	Hypotheses []ExpHypothesis `json:"hypotheses"`
	Plateau    bool            `json:"plateau"`
	DoomLoop   bool            `json:"doom_loop"`
}

// BuildExpStatus 由会话+run 序列（run_no 升序）生成 status 报告：
//   - runs=最近 10 条倒序；
//   - plateau=最近 5 次已决策 run 无一次 keep；
//   - doom_loop=最近 6 次已决策 run 的 desc 两两相邻相似度均值≥0.7。
func BuildExpStatus(sess *ExpSession, runs []ExpRun) *ExpStatusReport {
	rep := &ExpStatusReport{
		Session: sess, TotalRuns: len(runs),
		Runs: []ExpRun{}, Hypotheses: []ExpHypothesis{},
	}
	if sess != nil {
		rep.Baseline = sess.Baseline
		rep.Best = sess.Best
	}
	var decided []ExpRun
	for _, r := range runs {
		if r.Status != ExpStatusPending && r.Status != ExpStatusSuperseded {
			decided = append(decided, r)
		}
		if r.Status == ExpStatusKeep {
			rep.Keeps++
		}
	}
	for i := len(runs) - 1; i >= 0 && len(rep.Runs) < 10; i-- {
		rep.Runs = append(rep.Runs, runs[i])
	}
	for i := len(runs) - 1; i >= 0 && len(rep.Hypotheses) < 10; i-- {
		if h := expRunHypothesis(runs[i]); h != "" {
			rep.Hypotheses = append(rep.Hypotheses, ExpHypothesis{
				RunNo: runs[i].RunNo, Status: runs[i].Status,
				Hypothesis: h, Desc: runs[i].Desc,
			})
		}
	}
	if n := len(decided); n >= 5 {
		rep.Plateau = true
		for _, r := range decided[n-5:] {
			if r.Status == ExpStatusKeep {
				rep.Plateau = false
				break
			}
		}
	}
	if n := len(decided); n >= 6 {
		last := decided[n-6:]
		allDesc := true
		for _, r := range last {
			if strings.TrimSpace(r.Desc) == "" {
				allDesc = false
				break
			}
		}
		if allDesc {
			sum, pairs := 0.0, 0
			for i := 1; i < len(last); i++ {
				sum += expDescSimilarity(last[i-1].Desc, last[i].Desc)
				pairs++
			}
			rep.DoomLoop = pairs > 0 && sum/float64(pairs) >= 0.7
		}
	}
	return rep
}

// expRunHypothesis 取 run 的 asi.hypothesis（坏 JSON/缺失/空白返回空串）。
func expRunHypothesis(r ExpRun) string {
	if r.ASIJSON == "" {
		return ""
	}
	var asi struct {
		Hypothesis string `json:"hypothesis"`
	}
	if json.Unmarshal([]byte(r.ASIJSON), &asi) != nil {
		return ""
	}
	return strings.TrimSpace(asi.Hypothesis)
}

// ExpFreezeHashes 计算 .auto/measure.sh 与 .auto/checks.sh 的 sha256（文件
// 缺失=空串；其他读错上抛）。
func ExpFreezeHashes(repoDir string) (measureSHA, checksSHA string, err error) {
	measureSHA, err = expFileSHA256(filepath.Join(repoDir, ".auto", "measure.sh"))
	if err != nil {
		return "", "", err
	}
	checksSHA, err = expFileSHA256(filepath.Join(repoDir, ".auto", "checks.sh"))
	if err != nil {
		return "", "", err
	}
	return measureSHA, checksSHA, nil
}

// ExpDrift 冻结指纹比对：与 init 记录不一致（含新增/删除脚本）即 drift。
func ExpDrift(sess *ExpSession, repoDir string) (bool, []string, error) {
	msha, csha, err := ExpFreezeHashes(repoDir)
	if err != nil {
		return false, nil, fmt.Errorf("算冻结指纹: %w", err)
	}
	var changed []string
	if sess.MeasureSHA != msha {
		changed = append(changed, ".auto/measure.sh")
	}
	if sess.ChecksSHA != csha {
		changed = append(changed, ".auto/checks.sh")
	}
	return len(changed) > 0, changed, nil
}

// ExpFormatValue 指标数值的稳定文本形态（CLI/错误文案单一出口）。
func ExpFormatValue(v *float64) string {
	if v == nil {
		return "未设"
	}
	return strconv.FormatFloat(*v, 'g', -1, 64)
}

// ExpFormatFloat 同 ExpFormatValue 的非指针形态。
func ExpFormatFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// ---- 内部 ----

const expSessionCols = `id,name,metric,COALESCE(unit,''),direction,repo_dir,
	baseline,best,COALESCE(measure_sha,''),COALESCE(checks_sha,''),created_at,COALESCE(ended_at,'')`

const expRunCols = `id,session_id,run_no,COALESCE(status,''),metric,COALESCE(metrics_json,''),
	COALESCE(duration_ms,0),COALESCE("desc",''),COALESCE(asi_json,''),COALESCE(commit_sha,''),created_at`

// rowScanner *sql.Row/*sql.Rows 公共面（会话/run 扫描共用）。
type rowScanner interface{ Scan(dest ...any) error }

func scanExpSession(sc rowScanner) (*ExpSession, error) {
	var sess ExpSession
	var baseline, best sql.NullFloat64
	if err := sc.Scan(&sess.ID, &sess.Name, &sess.Metric, &sess.Unit, &sess.Direction,
		&sess.RepoDir, &baseline, &best, &sess.MeasureSHA, &sess.ChecksSHA,
		&sess.CreatedAt, &sess.EndedAt); err != nil {
		return nil, err
	}
	if baseline.Valid {
		v := baseline.Float64
		sess.Baseline = &v
	}
	if best.Valid {
		v := best.Float64
		sess.Best = &v
	}
	return &sess, nil
}

func scanExpRun(sc rowScanner) (*ExpRun, error) {
	var r ExpRun
	var metric sql.NullFloat64
	if err := sc.Scan(&r.ID, &r.SessionID, &r.RunNo, &r.Status, &metric,
		&r.MetricsJSON, &r.DurationMS, &r.Desc, &r.ASIJSON, &r.CommitSHA,
		&r.CreatedAt); err != nil {
		return nil, err
	}
	if metric.Valid {
		v := metric.Float64
		r.Metric = &v
	}
	return &r, nil
}

// expFakeKeepError 假 keep 拒绝文案（含 baseline/best/本次三分量，CLI 输出）。
func expFakeKeepError(sess *ExpSession, current float64) error {
	return fmt.Errorf("%w: 假 keep 拒绝——本次 %s=%s 未严格优于 best=%s（baseline=%s，direction=%s）",
		os.ErrInvalid, sess.Metric, ExpFormatFloat(current),
		ExpFormatValue(sess.Best), ExpFormatValue(sess.Baseline), sess.Direction)
}

// expFileSHA256 文件 sha256 hex（缺失返回空串；其余错误上抛——与备份账
// fileSHA256 的差异：冻结指纹把「文件不存在」视为合法空态）。
func expFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("读 %s: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("算 %s sha256: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// expDescSimilarity desc 相似度：归一化后的 rune bigram Jaccard（中文友好；
// 两侧均短于 2 rune 时退化为全等判定）。
func expDescSimilarity(a, b string) float64 {
	na, nb := expNormalizeDesc(a), expNormalizeDesc(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	set := func(s string) map[string]bool {
		rs := []rune(s)
		m := map[string]bool{}
		if len(rs) < 2 {
			m[string(rs)] = true
			return m
		}
		for i := 0; i+1 < len(rs); i++ {
			m[string(rs[i:i+2])] = true
		}
		return m
	}
	sa, sb := set(na), set(nb)
	inter := 0
	for g := range sa {
		if sb[g] {
			inter++
		}
	}
	union := len(sa) + len(sb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// expNormalizeDesc 描述归一化：小写+仅留字母/数字/汉字/空白（空白压单空格）。
func expNormalizeDesc(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteRune(' ')
			}
			space = false
			b.WriteRune(r)
		case unicode.IsSpace(r) || unicode.IsPunct(r):
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}
