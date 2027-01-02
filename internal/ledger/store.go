package ledger

// 项目库存储层：schema/开关库/条目操作/事件流/export。
//
// 写路径不变量（裁决 9/10）：
//   - 一切写（条目/事件/迁移）在 withLock 内完成，锁范围覆盖「写事务+
//     备份轮转+备份账写 meta」全程；
//   - 事件一律 INSERT ... ON CONFLICT(dedup_key) DO NOTHING（全类幂等）；
//   - 备份失败不回滚已提交事务（三路同判），只上抛告警由调用方 stderr。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite（与 internal/store 同驱动零新依赖）
)

// schemaVersion 库结构版本（meta.schema_version）。v2=+idx_events_kind
// （checkpoint M1）；v3=+exp_sessions/exp_runs（实验循环 2026-11-28）；
// v4=+testcases/snapshots（需求-用例追踪 2026-12-24）；
// v5=+trace_intakes（用户新点自动登记 2026-12-24）；
// v6=+test_runs/test_results+idx_events_item（测试轮次落库 2026-12-25 REQ-019）；
// v7=+testcases.impact/input_fp + test_runs.changed_files + test_results.input_fp
// （改动影响测哪些：影响点↔改动点关联与回归门增量化 2027-01-02 REQ-036）；
// 迁移链见 checkpoint.go migrateSchema。
const schemaVersion = "7"

// cliLockTimeout CLI 写锁排队窗：2s×2（裁决 9——排队两轮后 exit 3）。
const cliLockTimeout = 4 * time.Second

// hookLockTimeout hook 写锁排队窗：2s 一轮，抢不到放弃（fail-open）。
const hookLockTimeout = 2 * time.Second

// ddl 库结构（裁决 1/2/3/4/5）：journal DELETE + busy_timeout 由 DSN 携带；
// reqs/bugs TEXT PK WITHOUT ROWID；events seq AUTOINCREMENT + UNIQUE dedup。
const ddl = `
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS reqs (
  id          TEXT PRIMARY KEY,
  title       TEXT NOT NULL,
  source      TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL DEFAULT 'todo',
  deliverable TEXT NOT NULL DEFAULT '',
  detail      TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS bugs (
  id         TEXT PRIMARY KEY,
  title      TEXT NOT NULL,
  severity   TEXT NOT NULL DEFAULT 'P2',
  found      TEXT NOT NULL DEFAULT '',
  status     TEXT NOT NULL DEFAULT 'todo',
  detail     TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS events (
  seq        INTEGER PRIMARY KEY AUTOINCREMENT,
  ts         TEXT NOT NULL,
  kind       TEXT NOT NULL,
  item_id    TEXT NOT NULL DEFAULT '',
  session_id TEXT NOT NULL DEFAULT '',
  source     TEXT NOT NULL,
  ref        TEXT NOT NULL DEFAULT '',
  dedup_key  TEXT NOT NULL,
  payload    TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_events_dedup ON events(dedup_key);
CREATE INDEX IF NOT EXISTS idx_events_kind ON events(kind, seq);
` + expDDL + traceDDL + traceIntakeDDL + traceRunDDL // v3 实验循环两表（exp.go 单一来源，旧库由 migrateSchema 补建）+ v4 追踪两表（trace.go）+ v5 用户点自动登记表 + v6 测试轮次两表（trace_run.go）

// Req 需求行（读路径；json 形态=Web API 契约，字段名小写下划线）。
type Req struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Source      string `json:"source"`
	Status      string `json:"status"`
	Deliverable string `json:"deliverable"`
	Detail      string `json:"detail"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// Bug 缺陷行（读路径）。
type Bug struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Severity  string `json:"severity"`
	Found     string `json:"found"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// Event 事件行（读路径；排序恒按 seq）。
type Event struct {
	Seq       int64  `json:"seq"`
	Ts        string `json:"ts"`
	Kind      string `json:"kind"`
	ItemID    string `json:"item_id"`
	SessionID string `json:"session_id"`
	Source    string `json:"source"`
	Ref       string `json:"ref"`
	Payload   string `json:"payload"`
}

// Store 项目库句柄（读写态）。Open 保证 schema 就位与 project_root 一致；
// OpenExisting 打开旧库时尝试自动迁移，失败不阻断打开，错误记在 migrateErr
// 供调用方查询（MigrateErr）。
type Store struct {
	dbPath     string
	root       string // 规范形项目根
	db         *sql.DB
	migrateErr error // OpenExisting 自动迁移失败原因（nil=正常/无升级）
}

// MigrateErr 返回打开时自动迁移的错误（仅 OpenExisting 可能非 nil；nil 表示
// 无迁移需求或迁移成功）。调用方据此决定严格失败还是 fail-open。
func (s *Store) MigrateErr() error { return s.migrateErr }

// idRe 条目 CODE 形态（REQ-001/BUG-014）。
var idRe = regexp.MustCompile(`^(REQ|BUG)-\d{3,}$`)

// ParseID 校验条目 CODE 并拆 (kind, id)；非法=使用定位错（CLI exit 2）。
func ParseID(code string) (kind string, id string, ok bool) {
	code = strings.TrimSpace(strings.ToUpper(code))
	if !idRe.MatchString(code) {
		return "", "", false
	}
	return code[:3], code, true
}

// dsnRW 读写 DSN：journal_mode=DELETE（裁决 1，字节拷贝备份免 checkpoint）
// + busy_timeout 2000ms（读侧兜底他写者 EXCLUSIVE 瞬窗）。路径 URI 元字符
// 转义与 internal/store dsn 同源（裁决硬约束）。
func dsnRW(path string) string {
	return "file:" + escapeDSNPath(path) + "?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(2000)"
}

// dsnRWBusy 同 dsnRW，busy_timeout 由调用方指定（hook 限时路径用：SQLite
// 锁等待窗与 .lock 等待窗同源，避免固定 2000ms 击穿 hook 预算）。
func dsnRWBusy(path string, busyMs int) string {
	if busyMs < 1 {
		busyMs = 1
	}
	return "file:" + escapeDSNPath(path) + "?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(" + strconv.Itoa(busyMs) + ")"
}

// dsnRO 只读 DSN（Web API 惰性短开）：mode=ro 拒写锁，busy_timeout 兜底。
func dsnRO(path string) string {
	return "file:" + escapeDSNPath(path) + "?mode=ro&_pragma=busy_timeout(2000)"
}

// escapeDSNPath file: URI 元字符逐个转义（store.go:125 同款，禁改动语义）。
func escapeDSNPath(path string) string {
	p := filepath.ToSlash(path)
	return strings.NewReplacer("%", "%25", " ", "%20", "?", "%3F", "#", "%23").Replace(p)
}

// Open 打开（或创建）项目库并确保 schema/meta 就位；root 必须非空。
// meta.project_root 与请求根不一致时拒绝（防错库写入，致命项 5）。
func Open(dataDir, root string) (*Store, error) {
	croot := CanonicalRoot(root)
	if croot == "" {
		return nil, os.ErrInvalid
	}
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		return nil, fmt.Errorf("创建台账目录: %w", err)
	}
	dbPath := DBPath(dataDir, root)
	db, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	if err := execInitDDL(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化台账库 %s: %w", dbPath, err)
	}
	s := &Store{dbPath: dbPath, root: croot, db: db}
	if err := s.migrateSchema(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.ensureMeta(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// execInitDDL 幂等 schema 初始化（SQLITE_BUSY 短重试）：多会话同时首开时
// 8 并发 DDL 会撞 EXCLUSIVE 瞬窗，busy_timeout 内仍可能失败；DDL 幂等，
// 重试安全，连败 3 次如实上抛。
func execInitDDL(db *sql.DB) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err = db.Exec(ddl); err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "SQLITE_BUSY") && !strings.Contains(err.Error(), "database is locked") {
			return err
		}
		if attempt < 3 {
			time.Sleep(time.Duration(attempt) * 150 * time.Millisecond)
		}
	}
	return err
}

// ensureMeta 建补 meta 行并强校验 project_root（新库写入；旧库不一致即拒）。
func (s *Store) ensureMeta() error {
	now := nowRFC3339()
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO meta(key,value) VALUES('schema_version',?),('project_root',?),('created_at',?)`,
		schemaVersion, s.root, now); err != nil {
		return fmt.Errorf("写 meta: %w", err)
	}
	var got string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key='project_root'`).Scan(&got)
	if err != nil {
		return fmt.Errorf("读 meta.project_root: %w", err)
	}
	if got != s.root {
		return fmt.Errorf("%w: 库内 %s != 请求 %s", ErrProjectMismatch, got, s.root)
	}
	return nil
}

// OpenReadOnly 只读短开（Web API 惰性读）：不建库不写 schema——库不存在/
// 非法直接报错由调用方 fail-soft。调用方负责 Close。
func OpenReadOnly(dbPath string) (*sql.DB, error) {
	if !fileExists(dbPath) {
		return nil, os.ErrNotExist
	}
	db, err := sql.Open("sqlite", dsnRO(dbPath))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return db, nil
}

// Close 关闭底层连接。
func (s *Store) Close() error { return s.db.Close() }

// Path 返回库文件路径（doctor/restore/迁移归档注记用）。
func (s *Store) Path() string { return s.dbPath }

// Root 返回规范形项目根。
func (s *Store) Root() string { return s.root }

// insertEventTx 单事件幂等插入（ON CONFLICT DO NOTHING）；返回是否新插入。
func insertEventTx(tx *sql.Tx, ts, kind, itemID, sessionID, source, ref, dedupKey, payload string) (bool, error) {
	res, err := tx.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(dedup_key) DO NOTHING`,
		ts, kind, itemID, sessionID, source, ref, dedupKey, payload)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// setMetaTx 事务内写 meta 单键（备份账/迁移闸）。
func setMetaTx(tx *sql.Tx, key, val string) error {
	_, err := tx.Exec(`INSERT INTO meta(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
	return err
}

// UpdateField 更新字段子集（零值=不改）；同状态 no-op 合并返回 changed=false。
type UpdateField struct {
	Title       string
	HasTitle    bool
	Status      string
	HasStatus   bool
	Source      string
	HasSource   bool
	Deliverable string
	HasDeliv    bool
	Severity    string
	HasSeverity bool
	Found       string
	HasFound    bool
	Detail      string
	HasDetail   bool
}

// AddReq 开需求项：锁内自动取号（同前缀 max+1 补零 3 位）+条目落库+item
// open 事件。成功返回新 CODE。
func (s *Store) AddReq(title, source, status, deliverable, detail string) (string, error) {
	return s.addItem("REQ", title, "", source, "", status, deliverable, detail)
}

// AddBug 开缺陷项：同 AddReq，severity 归一（空=缺省 P2）。
func (s *Store) AddBug(title, severity, found, status, detail string) (string, error) {
	if strings.TrimSpace(severity) == "" {
		severity = "P2"
	}
	sev, ok := NormalizeSeverity(severity)
	if !ok {
		return "", fmt.Errorf("%w: severity=%q（合法 P0~P3）", os.ErrInvalid, severity)
	}
	return s.addItem("BUG", title, sev, found, "", status, "", detail)
}

// addItem 开项公共体（表名/列映射按 kind 分派，列名硬编码防错位）。
// REQ 用 deliverable、BUG 用 found，detail 两态共用；sessionID 空=CLI 本地。
func (s *Store) addItem(kind, title, severity, found, sessionID, status, deliverable, detail string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", fmt.Errorf("%w: title 空", os.ErrInvalid)
	}
	if strings.TrimSpace(status) == "" {
		status = StatusTodo
	}
	st, ok := NormalizeStatus(status)
	if !ok {
		return "", fmt.Errorf("%w: status=%q", os.ErrInvalid, status)
	}
	now := nowRFC3339()
	var newID string
	err := s.writeTx(cliLockTimeout, sessionID, func(tx *sql.Tx) error {
		max, err := maxSuffix(tx, kind)
		if err != nil {
			return err
		}
		newID = fmt.Sprintf("%s-%03d", kind, max+1)
		if kindIsBug(kind) {
			if _, err := tx.Exec(`INSERT INTO bugs(id,title,severity,found,status,detail,created_at,updated_at)
				VALUES(?,?,?,?,?,?,?,?)`, newID, title, severity, found, st, detail, now, now); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at)
				VALUES(?,?,?,?,?,?,?,?)`, newID, title, found, st, deliverable, detail, now, now); err != nil {
				return err
			}
		}
		_, err = insertEventTx(tx, now, "item", newID, sessionID, "cli", newID,
			"item:"+newID, fmt.Sprintf(`{"op":"open","title":%s}`, jsonString(title)))
		return err
	})
	if err != nil {
		return "", err
	}
	return newID, nil
}

// Update 更新条目（位置参数 CODE 定位）：同状态 no-op 合并（裁决 9——无
// 变更不落 status 事件、不轮备份）；有变更才 updated_at+status 事件。
func (s *Store) Update(code string, u UpdateField, sessionID string) (bool, error) {
	kind, id, ok := ParseID(code)
	if !ok {
		return false, fmt.Errorf("%w: CODE=%q（形态 REQ-001/BUG-001）", os.ErrInvalid, code)
	}
	if u.HasStatus {
		st, ok := NormalizeStatus(u.Status)
		if !ok {
			return false, fmt.Errorf("%w: status=%q", os.ErrInvalid, u.Status)
		}
		u.Status = st
	}
	if u.HasSeverity && !kindIsBug(kind) {
		return false, fmt.Errorf("%w: reqs 无 severity 列（裁决 3）", os.ErrInvalid)
	}
	if u.HasSeverity {
		sev, ok := NormalizeSeverity(u.Severity)
		if !ok {
			return false, fmt.Errorf("%w: severity=%q", os.ErrInvalid, u.Severity)
		}
		u.Severity = sev
	}
	changed := false
	err := s.writeTx(cliLockTimeout, sessionID, func(tx *sql.Tx) error {
		var curStatus string
		var err error
		if kindIsBug(kind) {
			err = tx.QueryRow(`SELECT status FROM bugs WHERE id=?`, id).Scan(&curStatus)
		} else {
			err = tx.QueryRow(`SELECT status FROM reqs WHERE id=?`, id).Scan(&curStatus)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s 不存在", os.ErrInvalid, id)
		}
		if err != nil {
			return err
		}
		// 同状态 no-op 合并（裁决 9）：无任何列变更=纯 no-op；状态变更才落
		// status 事件，其余列变更只刷 updated_at 不产事件。
		statusChanged := u.HasStatus && u.Status != curStatus
		otherChanged := u.HasTitle || u.HasSource || u.HasDeliv || u.HasSeverity || u.HasFound || u.HasDetail
		if !statusChanged && !otherChanged {
			return nil
		}
		changed = true
		now := nowRFC3339()
		sets, args := updateSets(kind, u)
		sets = append(sets, "updated_at=?")
		args = append(args, now, id)
		if _, err := tx.Exec(`UPDATE `+kindTable(kind)+` SET `+strings.Join(sets, ",")+` WHERE id=?`, args...); err != nil {
			return err
		}
		if statusChanged {
			_, err := insertEventTx(tx, now, "status", id, sessionID, "cli", id,
				fmt.Sprintf("status:%s:%s->%s:@%d", id, curStatus, u.Status, time.Now().Unix()),
				fmt.Sprintf(`{"from":%s,"to":%s}`, jsonString(curStatus), jsonString(u.Status)))
			if err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}

// Note 追加条目备注（kind=note 事件流；正文只在 events.payload，不进
// reqs/bugs 列——show/export 从事件流拼装）。
func (s *Store) Note(code, text, sessionID string) error {
	// kind 取 ParseID 归一产物（内部已 TrimSpace+ToUpper）：带空格/小写
	// 前缀的 code 不再误选表假报不存在（审计 P3-1 2026-11-24）。
	kind, id, ok := ParseID(code)
	if !ok {
		return fmt.Errorf("%w: CODE=%q", os.ErrInvalid, code)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("%w: note 空", os.ErrInvalid)
	}
	return s.writeTx(cliLockTimeout, sessionID, func(tx *sql.Tx) error {
		var n int
		table := "reqs"
		if kindIsBug(kind) {
			table = "bugs"
		}
		if err := tx.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE id=?`, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: %s 不存在", os.ErrInvalid, id)
		}
		_, err := insertEventTx(tx, nowRFC3339(), "note", id, sessionID, "cli", id,
			"note:"+id+":"+sha16(text),
			fmt.Sprintf(`{"text":%s}`, jsonString(text)))
		return err
	})
}

// RecordCommit hook 自动入库 commit 事件（裁决 6）：dedup=commit:<sha>，
// source=hook。库不存在由调用方（hook）先行判存，这里只管幂等写入。
func (s *Store) RecordCommit(sha string, commitUnix int64, subject, sessionID string, files []string) error {
	return s.recordCommit(hookLockTimeout, sha, commitUnix, subject, sessionID, files)
}

// recordCommit RecordCommit 的锁等待可配形态：hook 进程壳把写锁排队计入
// 自身总预算，剩余不足时传更短 lockTimeout 提前放弃（R1 D3）。
func (s *Store) recordCommit(lockTimeout time.Duration, sha string, commitUnix int64, subject, sessionID string, files []string) error {
	sha = strings.TrimSpace(sha)
	if len(sha) < 7 {
		return fmt.Errorf("%w: sha=%q", os.ErrInvalid, sha)
	}
	payload := fmt.Sprintf(`{"sha":%s,"subject":%s,"commit_unix":%d,"files":%s,"items":%s}`,
		jsonString(sha), jsonString(subject), commitUnix, jsonString(strings.Join(files, "\n")),
		jsonStringSlice(AllItemIDs(subject)))
	return s.writeTx(lockTimeout, sessionID, func(tx *sql.Tx) error {
		// item_id=首个 REQ-/BUG- 记号（工程规范 4 需求-提交自动追溯；无记号
		// 恒空串）——subject 权威值来自重执行 git log -1。
		now := nowRFC3339()
		if _, err := insertEventTx(tx, now, "commit", FirstItemID(subject), sessionID, "hook", sha,
			"commit:"+sha, payload); err != nil {
			return err
		}
		// 同事务快照该提交时刻的需求/用例状态（需求-用例追踪体系，
		// task/2026-12-24）；旧 v3 库未迁移时 snapshotTx 静默跳过。
		return snapshotTx(tx, sha, now)
	})
}

// RecordDeploy hook 自动入库 deploy 事件（裁决 7）：dedup=deploy:<sha>，
// 同 HEAD 重复部署收敛为一行。
func (s *Store) RecordDeploy(sha, sessionID string) error {
	return s.recordDeploy(hookLockTimeout, sha, sessionID)
}

// recordDeploy RecordDeploy 的锁等待可配形态（R1 D3 同 recordCommit）。
func (s *Store) recordDeploy(lockTimeout time.Duration, sha, sessionID string) error {
	sha = strings.TrimSpace(sha)
	if len(sha) < 7 {
		return fmt.Errorf("%w: sha=%q", os.ErrInvalid, sha)
	}
	return s.writeTx(lockTimeout, sessionID, func(tx *sql.Tx) error {
		_, err := insertEventTx(tx, nowRFC3339(), "deploy", "", sessionID, "hook", sha,
			"deploy:"+sha, fmt.Sprintf(`{"sha":%s}`, jsonString(sha)))
		return err
	})
}

// RecordDeployEventWithTimeout hook 自动入库带来源的 deploy 事件（项目无
// 台账库静默返回 nil）：via=exe（当前 exe 构建提交）payload 带 modified，
// via=cmd（命令判定兜底）只带 via；dedup=deploy:<sha> 同提交收敛。
func RecordDeployEventWithTimeout(dataDir, root, sha, sessionID, via string, modified bool, lockTimeout time.Duration) error {
	st, err := OpenExisting(dataDir, root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer st.Close()
	return st.recordDeployMeta(lockTimeout, sha, sessionID, via, modified)
}

// recordDeployMeta 带 via/modified 的 deploy 事件写入口（modified 仅
// via=exe 有语义：cmd 判定无此字段，读层按 via 区分文案）。
func (s *Store) recordDeployMeta(lockTimeout time.Duration, sha, sessionID, via string, modified bool) error {
	sha = strings.TrimSpace(sha)
	if len(sha) < 7 {
		return fmt.Errorf("%w: sha=%q", os.ErrInvalid, sha)
	}
	type deployPayload struct {
		SHA      string `json:"sha"`
		Via      string `json:"via,omitempty"`
		Modified *bool  `json:"modified,omitempty"`
	}
	p := deployPayload{SHA: sha, Via: via}
	if via == "exe" {
		m := modified
		p.Modified = &m
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.writeTx(lockTimeout, sessionID, func(tx *sql.Tx) error {
		_, err := insertEventTx(tx, nowRFC3339(), "deploy", "", sessionID, "hook", sha,
			"deploy:"+sha, string(raw))
		return err
	})
}

// GetReq 单条需求（不存在返回 nil,nil）。
func (s *Store) GetReq(id string) (*Req, error) {
	row := s.db.QueryRow(`SELECT id,title,source,status,deliverable,detail,created_at,updated_at FROM reqs WHERE id=?`, strings.ToUpper(id))
	var r Req
	err := row.Scan(&r.ID, &r.Title, &r.Source, &r.Status, &r.Deliverable, &r.Detail, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// GetBug 单条缺陷。
func (s *Store) GetBug(id string) (*Bug, error) {
	row := s.db.QueryRow(`SELECT id,title,severity,found,status,detail,created_at,updated_at FROM bugs WHERE id=?`, strings.ToUpper(id))
	var b Bug
	err := row.Scan(&b.ID, &b.Title, &b.Severity, &b.Found, &b.Status, &b.Detail, &b.CreatedAt, &b.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// ListReqs 需求清单：statuses 空=全量；按 id 升序。
func (s *Store) ListReqs(statuses []string) ([]Req, error) {
	q := `SELECT id,title,source,status,deliverable,detail,created_at,updated_at FROM reqs`
	args := []any{}
	if len(statuses) > 0 {
		q += ` WHERE status IN (?` + strings.Repeat(",?", len(statuses)-1) + `)`
		for _, st := range statuses {
			args = append(args, st)
		}
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Req
	for rows.Next() {
		var r Req
		if err := rows.Scan(&r.ID, &r.Title, &r.Source, &r.Status, &r.Deliverable, &r.Detail, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListBugs 缺陷清单：statuses 空=全量；severity P0→P3 再 id。
func (s *Store) ListBugs(statuses []string) ([]Bug, error) {
	q := `SELECT id,title,severity,found,status,detail,created_at,updated_at FROM bugs`
	args := []any{}
	if len(statuses) > 0 {
		q += ` WHERE status IN (?` + strings.Repeat(",?", len(statuses)-1) + `)`
		for _, st := range statuses {
			args = append(args, st)
		}
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bug
	for rows.Next() {
		var b Bug
		if err := rows.Scan(&b.ID, &b.Title, &b.Severity, &b.Found, &b.Status, &b.Detail, &b.CreatedAt, &b.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := SeverityRank(out[i].Severity), SeverityRank(out[j].Severity)
		if ri != rj {
			return ri < rj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Events 事件流倒序（seq 降序=最新在前）：item 非空=过滤条目；limit<=0=全部。
func (s *Store) Events(limit int, item string) ([]Event, error) {
	q := `SELECT seq,ts,kind,item_id,session_id,source,ref,payload FROM events`
	args := []any{}
	if item != "" {
		q += ` WHERE item_id=?`
		args = append(args, strings.ToUpper(item))
	}
	q += ` ORDER BY seq DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.SessionID, &e.Source, &e.Ref, &e.Payload); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// sessionCommits 会话首事件 ts 与 commit ref 集合（Stop 缺口计算的数据
// 面）已迁 hook.go 包级函数（GapNote 用 ro 短开，不经 Store 句柄）。

// PendingCounts 未决/总量计数（API projects 列表用）。
func (s *Store) PendingCounts() (reqOpen, bugOpen, reqTotal, bugTotal int, err error) {
	if err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status IN ('todo','doing','fixing') THEN 1 ELSE 0 END),0) FROM reqs`).Scan(&reqTotal, &reqOpen); err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN status IN ('todo','doing','fixing') THEN 1 ELSE 0 END),0) FROM bugs`).Scan(&bugTotal, &bugOpen)
	return
}

// LastActivity 最近事件 ts（空库返回 ""）。
func (s *Store) LastActivity() (string, error) {
	var last sql.NullString
	err := s.db.QueryRow(`SELECT MAX(ts) FROM events`).Scan(&last)
	if err != nil {
		return "", err
	}
	return last.String, nil
}

// MetaValue 读 meta 单键（缺失返回 ""）。
func (s *Store) MetaValue(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// setMeta 写 meta 单键（备份账/迁移闸；调用方持锁）。
func (s *Store) setMeta(key, val string) error {
	_, err := s.db.Exec(`INSERT INTO meta(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
	return err
}

// writeTx 锁内单事务写公共体：抢锁 → BEGIN → fn(tx) → COMMIT → 备份轮转
// （失败仅上抛告警不回滚已提交事务——三路同判；备份账在轮转后独立小事务
// 写 meta）。sessionID 占位留待扩展（事件已带 session_id 列）。
func (s *Store) writeTx(lockTimeout time.Duration, _sessionID string, fn func(tx *sql.Tx) error) error {
	return s.writeBatchWithLock(lockTimeout, fn)
}

// writeBatch 多语句写批（迁移整批一次锁+一次备份轮转）。
func (s *Store) writeBatch(fn func(tx *sql.Tx) error) error {
	return s.writeBatchWithLock(cliLockTimeout, fn)
}

// writeBatchWithLock 锁+事务+备份的公共体（一切写路径的唯一形态）。
func (s *Store) writeBatchWithLock(lockTimeout time.Duration, fn func(tx *sql.Tx) error) error {
	return withLock(s.dbPath+".lock", lockTimeout, func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if berr := rotateBackups(s.dbPath, s.setMeta); berr != nil {
			// 备份失败不回滚已提交事务：主写已完成。哨兵包裹上抛——add 类
			// CLI 命中以 0 退出+告警（重试=重复条目），hook/其余调用方按
			// 错误呈现（数据无损，doctor 报备份面 FAIL，下次写轮转自愈）。
			return fmt.Errorf("%w: %v", ErrBackupRotateAfterCommit, berr)
		}
		return nil
	})
}

// ---- 辅助 ----

func kindIsBug(kind string) bool { return strings.EqualFold(kind, "BUG") }
func kindTable(kind string) string {
	if kindIsBug(kind) {
		return "bugs"
	}
	return "reqs"
}

// maxSuffix 同前缀现有 id 的最大序号（锁内取号防并发重号）。
func maxSuffix(tx *sql.Tx, kind string) (int, error) {
	rows, err := tx.Query(`SELECT id FROM `+kindTable(kind)+` WHERE id LIKE ?`, kind+"-%")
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
		if n, err := strconv.Atoi(strings.TrimPrefix(id, kind+"-")); err == nil && n > max {
			max = n
		}
	}
	return max, rows.Err()
}

// updateSets 拼 UPDATE SET 子句（列名白名单硬编码，禁拼接用户输入）。
func updateSets(kind string, u UpdateField) ([]string, []any) {
	var sets []string
	var args []any
	add := func(col string, on bool, v string) {
		if on {
			sets = append(sets, col+"=?")
			args = append(args, v)
		}
	}
	if kindIsBug(kind) {
		add("title", u.HasTitle, u.Title)
		add("severity", u.HasSeverity, u.Severity)
		add("found", u.HasFound, u.Found)
		add("detail", u.HasDetail, u.Detail)
	} else {
		add("title", u.HasTitle, u.Title)
		add("source", u.HasSource, u.Source)
		add("deliverable", u.HasDeliv, u.Deliverable)
		add("detail", u.HasDetail, u.Detail)
	}
	add("status", u.HasStatus, u.Status)
	return sets, args
}

// jsonStringSlice JSON 字符串数组字面量（nil/空→[]，payload 组装用）。
func jsonStringSlice(ss []string) string {
	if len(ss) == 0 {
		return "[]"
	}
	b, err := json.Marshal(ss)
	if err != nil {
		return "[]" // []string marshal 恒成功；兜底空数组保 payload 合法 JSON
	}
	return string(b)
}

// jsonString JSON 字符串字面量（payload 组装单一出口；encoding/json 转义
// 引号/换行/emoji，SQL 层仍参数化双保险）。
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""` // marshal string 恒成功；兜底空串保 payload 合法 JSON
	}
	return string(b)
}
