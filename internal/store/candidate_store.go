// candidate_store.go 提供 T6 错误签名聚类的落库与读回：candidate 表
// （analyze 生成/更新，HTTP promote/dismiss 翻转状态）、lesson 编号分配
// （复刻 lessons.py next_id_all：全库 ref 首数字最大值+1）、analyze 运行数据
// 的按日期读回（/api/report 数据源）。
package store

import (
	"database/sql"
	"fmt"
	"strconv"

	"zb/internal/parser"
)

// candidate.status 取值。rejected（CLI reject，带理由）与 dismissed（/kb 页
// dismiss，无理由）语义相近但留痕通道不同，分别保留——analyze 重跑只看
// "非 candidate 即终态"，两个值均不回退。
const (
	CandStatusCandidate = "candidate"
	CandStatusPromoted  = "promoted"
	CandStatusRejected  = "rejected"
	CandStatusDismissed = "dismissed"
)

// Candidate 是 candidate 表一行。Signature 是聚类键（归一化错误文本；
// knowledge 人工提交候选用 "knowledge:" 前缀标识，不参与聚类比对）；
// Draft 是 CandidateDraft 的 JSON 串（聚簇材料包或 knowledge 入库材料包）；
// Note 是终态决策留痕（promote 的证据摘要 / reject 的理由；candidate 期为空）。
// Kind 是候选类型（lesson=错误聚类候选 / knowledge=知识人工提交候选）；
// 旧库行经迁移补列默认 lesson，读路径对空串兜底同值。
type Candidate struct {
	ID            int64
	SourceSession string
	Signature     string
	Draft         string
	Status        string
	Created       string
	Note          string
	Kind          string
}

// candidateMigrations 是 candidate 表的增量列迁移表（v2 加 note——决策
// 留痕；v3 加 kind——知识入库通道候选类型，旧行默认 lesson）。新装库由
// indexSchema 建全列；旧库经 migrateCandidateNote 幂等补列。
var candidateMigrations = []struct{ col, ddl string }{
	{"note", `ALTER TABLE candidate ADD COLUMN note TEXT NOT NULL DEFAULT ''`},
	{"kind", `ALTER TABLE candidate ADD COLUMN kind TEXT NOT NULL DEFAULT 'lesson'`},
}

// migrateCandidateNote 为旧版 zkb-index.db 幂等补 candidate 缺列（note/kind）。
// PRAGMA table_info 只读探测，列已存在零写返回；缺列才 ALTER。
func migrateCandidateNote(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(candidate)`)
	if err != nil {
		return fmt.Errorf("探测 candidate 列: %w", err)
	}
	defer rows.Close()
	// notNull/pk 等列按 migrateUsageSnapshot 同款全量 Scan（driver 列数一致）。
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("探测 candidate 列行: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("探测 candidate 列读取: %w", err)
	}
	if len(existing) == 0 {
		return nil // 表不存在=该库早于 candidate 功能，无列可补（fail-open）
	}
	for _, m := range candidateMigrations {
		if existing[m.col] {
			continue
		}
		if _, err := db.Exec(m.ddl); err != nil {
			return fmt.Errorf("加列 %s: %w", m.col, err)
		}
	}
	return nil
}

// CandidateDraft 是 candidate.draft 列的 JSON 结构。WindowCounts 按"窗口串→
// 该窗口内此签名出现次数"记账：重跑同窗口覆盖同键（幂等），不同窗口累加
// （count=Σ值）——兼得"跨窗口累计"与"同窗口幂等"两个语义。
// knowledge 候选（表列 kind='knowledge'）复用本结构存完整入库材料包：
// Kind/Title/Shard/Aliases/Summary/Body 六字段（Kind 恒 "knowledge"），聚类字段
// 全零值；omitempty 保持 lesson 候选既有 JSON 形态逐字节不变（analyze
// upsert 幂等比对 draft 原文，扩形不得漂移）。
// lessons_submit 提交候选（kind=lesson）复用 Summary（提交方完整摘要，
// 不经 representative 的 300 rune 截断）与 RootCause/Fix 存提交方已写好的
// 三字段材料（候选期持久化，/kb 人审表单预填复用）——analyze 聚类候选
// 不写三字段，omitempty 下 JSON 形态与既有逐字节一致。
type CandidateDraft struct {
	Representative string         `json:"representative"` // 出现次数最多的原始 error 文本（前 300 rune）
	Sessions       []string       `json:"sessions"`       // 出现会话（去重升序）
	Count          int            `json:"count"`          // 总出现次数 = Σ WindowCounts
	FirstSeen      string         `json:"first_seen"`     // YYYY-MM-DD（ISO 序 min/max 可比）
	LastSeen       string         `json:"last_seen"`
	SuggestedShard string         `json:"suggested_shard"` // 按 error 文本特征猜（人定终稿）
	WindowCounts   map[string]int `json:"window_counts"`
	Kind           string         `json:"kind,omitempty"`  // knowledge 候选标识（lesson 候选省略）
	Title          string         `json:"title,omitempty"` // 以下五项=knowledge 入库材料（lesson 候选省略）
	Shard          string         `json:"shard,omitempty"` // 知识域（与聚类 SuggestedShard 语义不同）
	Aliases        string         `json:"aliases,omitempty"`
	Summary        string         `json:"summary,omitempty"`
	Body           string         `json:"body,omitempty"`
	RootCause      string         `json:"root_cause,omitempty"` // lessons_submit 提交材料：提交方已写的根因（原文不转义，promote 时统一 EscapePipes）
	Fix            string         `json:"fix,omitempty"`        // lessons_submit 提交材料：提交方已写的正确模式
	Tags           []string       `json:"tags,omitempty"`       // lessons_submit 提交材料：词表过滤后的标签（wontfix 直入库失败时人工恢复依据）
}

// candidateKindOf 是 kind 列读值的兜底（空串仅出现于迁移缺位的非常态库，
// 按 lesson 处理保持旧行为）。
func candidateKindOf(kind string) string {
	if kind == "" {
		return KindLesson
	}
	return kind
}

// ListCandidates 列举指定状态的 candidate（id 升序）；status 空串=全量。
func (s *Store) ListCandidates(status string) ([]Candidate, error) {
	q := `SELECT id, source_session, signature, draft, status, created, note, kind FROM candidate`
	args := []any{}
	if status != "" {
		q += ` WHERE status=?`
		args = append(args, status)
	}
	q += ` ORDER BY id`
	rows, err := s.index.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.ID, &c.SourceSession, &c.Signature, &c.Draft, &c.Status, &c.Created, &c.Note, &c.Kind); err != nil {
			return nil, err
		}
		c.Kind = candidateKindOf(c.Kind)
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCandidate 按 id 点查。
func (s *Store) GetCandidate(id int64) (Candidate, bool, error) {
	var c Candidate
	err := s.index.QueryRow(
		`SELECT id, source_session, signature, draft, status, created, note, kind FROM candidate WHERE id=?`, id).
		Scan(&c.ID, &c.SourceSession, &c.Signature, &c.Draft, &c.Status, &c.Created, &c.Note, &c.Kind)
	if err == errNoRows() {
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, err
	}
	c.Kind = candidateKindOf(c.Kind)
	return c, true, nil
}

// GetCandidateBySignature 按签名点查（analyze upsert 幂等用）。
func (s *Store) GetCandidateBySignature(signature string) (Candidate, bool, error) {
	var c Candidate
	err := s.index.QueryRow(
		`SELECT id, source_session, signature, draft, status, created, note, kind FROM candidate WHERE signature=?`,
		signature).Scan(&c.ID, &c.SourceSession, &c.Signature, &c.Draft, &c.Status, &c.Created, &c.Note, &c.Kind)
	if err == errNoRows() {
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, err
	}
	c.Kind = candidateKindOf(c.Kind)
	return c, true, nil
}

// GetPendingCandidateBySignature 按签名点查待审行（status='candidate'
// 过滤，ORDER BY id LIMIT 1）：同签名多行（提交通道 reject 后重提、
// analyze 并发产物）时锁定最早 pending 行——lessons_submit 的 pending
// 查重语义是"存在任一待审行即拒"，不得被更早的 rejected/dismissed 行
// 误导重复入队（P1-1：无 status 过滤的点查拿到终态行→判定落空→每次
// 重提净增一条候选无限累积）。
func (s *Store) GetPendingCandidateBySignature(signature string) (Candidate, bool, error) {
	var c Candidate
	err := s.index.QueryRow(
		`SELECT id, source_session, signature, draft, status, created, note, kind FROM candidate
		 WHERE signature=? AND status=? ORDER BY id LIMIT 1`,
		signature, CandStatusCandidate).Scan(&c.ID, &c.SourceSession, &c.Signature, &c.Draft, &c.Status, &c.Created, &c.Note, &c.Kind)
	if err == errNoRows() {
		return Candidate{}, false, nil
	}
	if err != nil {
		return Candidate{}, false, err
	}
	c.Kind = candidateKindOf(c.Kind)
	return c, true, nil
}

// LessonSignatures 返回已入库为 lesson 的签名集合（确定性 integrate 粗筛
// 的层2 比对基线）：candidate 表 status=promoted 行的 signature→candidate id。
// entry 表无 signature 列，promote 不删 candidate 行（仅翻状态）——签名与
// 已入库教训的关联以 promoted 行为权威来源（id 供 reject 留痕引用，/kb 与
// changelog 可由此回溯）。只读参数化查询，不触碰写路径单入口不变量；
// 同签名多条 promoted（历史缺陷）时保留 id 较小者。
func (s *Store) LessonSignatures() (map[string]int64, error) {
	rows, err := s.index.Query(`SELECT signature, id FROM candidate WHERE status=?`, CandStatusPromoted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var sig string
		var id int64
		if err := rows.Scan(&sig, &id); err != nil {
			return nil, err
		}
		if old, ok := out[sig]; !ok || id < old {
			out[sig] = id
		}
	}
	return out, rows.Err()
}

// InsertCandidate 新建 candidate（status 恒为 candidate，created 由调用方
// 给定；Kind 空=lesson 与旧行为一致，knowledge 候选显式传 KindKnowledge）。
// Note 一并写入（既有调用方传零值=”与列默认一致零影响；lessons_submit
// 通道在 candidate 期即留来源标记）。
func (s *Store) InsertCandidate(c Candidate) (int64, error) {
	kind := candidateKindOf(c.Kind)
	res, err := s.index.Exec(
		`INSERT INTO candidate(source_session, signature, draft, status, created, kind, note) VALUES (?,?,?,?,?,?,?)`,
		c.SourceSession, c.Signature, c.Draft, CandStatusCandidate, c.Created, kind, c.Note)
	if err != nil {
		return 0, fmt.Errorf("写 candidate %q: %w", c.Signature, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, nil
}

// UpdateCandidateDraft 覆盖 draft 与 source_session（status/created/id 不动——
// promoted/dismissed 的终态不因 analyze 重跑回退）。
func (s *Store) UpdateCandidateDraft(id int64, sourceSession, draft string) error {
	if _, err := s.index.Exec(
		`UPDATE candidate SET source_session=?, draft=? WHERE id=?`, sourceSession, draft, id); err != nil {
		return fmt.Errorf("更新 candidate %d: %w", id, err)
	}
	return nil
}

// SetCandidateStatus 翻转状态（promote→promoted / dismiss→dismissed）。
func (s *Store) SetCandidateStatus(id int64, status string) error {
	if _, err := s.index.Exec(`UPDATE candidate SET status=? WHERE id=?`, status, id); err != nil {
		return fmt.Errorf("更新 candidate %d 状态: %w", id, err)
	}
	return nil
}

// SetCandidateStatusNote 翻转状态并落决策留痕（promote 证据摘要 / reject
// 理由）——终态可回溯（领域致命项 1：自动入库须全程留痕）。单语句独立
// 事务；promote 原子路径复用同款 SQL 的内层 setCandidateStatusNoteTx，
// 两处改表结构须同步。
func (s *Store) SetCandidateStatusNote(id int64, status, note string) error {
	if _, err := s.index.Exec(`UPDATE candidate SET status=?, note=? WHERE id=?`, status, note, id); err != nil {
		return fmt.Errorf("更新 candidate %d 状态: %w", id, err)
	}
	return nil
}

// SetCandidateStatusGuarded 带状态守卫的翻转+留痕（自动审核通道专用）：
// WHERE 附 status='candidate'（同 setCandidateStatusNoteTx 取号守卫语义）——
// 评审窗口（模型调用数十秒）内人工先定终态时 RowsAffected=0 →
// ErrNotCandidateState，自动流程不覆盖人工决策（integrate「人工优先」
// 同原则），调用方按哨兵归 manual。SetCandidateStatus/SetCandidateStatusNote
// 的无条件 UPDATE 形态保留给人审通道（前置状态检查在 httpapi 层）。
func (s *Store) SetCandidateStatusGuarded(id int64, status, note string) error {
	res, err := s.index.Exec(
		`UPDATE candidate SET status=?, note=? WHERE id=? AND status=?`,
		status, note, id, CandStatusCandidate)
	if err != nil {
		return fmt.Errorf("更新 candidate %d 状态: %w", id, err)
	}
	if n, rerr := res.RowsAffected(); rerr == nil && n == 0 {
		return ErrNotCandidateState
	}
	return nil
}

// setCandidateStatusNoteTx 是状态翻转+留痕的单事务内层（promote/approve
// 原子路径用：与 entry 插入同事务，失败整体回滚）。WHERE 附 status='candidate'
// 守卫收紧取号竞态：前置 GetCandidate 状态检查与事务提交间存在 TOCTOU 窗口，
// 并发决策后到者的 UPDATE 匹配零行（RowsAffected=0）→ 报 ErrNotCandidateState
// 冲突并整体回滚（多取的 ref 编号随之作废，不产生重复条目）。SQL 与
// SetCandidateStatusNote 保持同步——后者不加 status 守卫（reject 路径自有
// 前置守卫，独立事务无原子性诉求）。
func setCandidateStatusNoteTx(tx *sql.Tx, id int64, status, note string) error {
	res, err := tx.Exec(`UPDATE candidate SET status=?, note=? WHERE id=? AND status=?`,
		status, note, id, CandStatusCandidate)
	if err != nil {
		return fmt.Errorf("更新 candidate %d 状态: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取 candidate %d 状态更新行数: %w", id, err)
	}
	if n == 0 {
		return markf(ErrNotCandidateState,
			"candidate %d 状态已被并发决策翻转，本次入库回滚（刷新后重试）", id)
	}
	return nil
}

// dbQuerier 抽象 *sql.DB 与 *sql.Tx 共有的 Query——取号循环既可独立执行
// （NextLessonRef），也可在 promote 单事务内执行（与插入同生共死）。
type dbQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// NextLessonRef 分配下一个 lesson 编号：全库 kind=lesson 的 ref 取首数字
// 最大值+1（复刻 lessons.py next_id_all——counts 键即全部分片编号集合）。
// 无前导数字的 ref（理论不存在于 lessons）跳过不参与。
func (s *Store) NextLessonRef() (string, error) { return nextLessonRef(s.index) }

func nextLessonRef(q dbQuerier) (string, error) {
	rows, err := q.Query(`SELECT ref FROM entry WHERE kind=?`, KindLesson)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	max := 0
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return "", err
		}
		if n, err := parser.LeadingNum(ref); err == nil && n > max {
			max = n
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return strconv.Itoa(max + 1), nil
}

// ReadDailyReport 点查某日日报 summary_json；无报告返回 ok=false。
func (s *Store) ReadDailyReport(date string) (string, bool, error) {
	var js string
	err := s.index.QueryRow(`SELECT summary_json FROM daily_report WHERE date=?`, date).Scan(&js)
	if err == errNoRows() {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return js, true, nil
}

// LatestDailyReportDate 返回最新日报日期（无任何日报返回 ok=false）。
func (s *Store) LatestDailyReportDate() (string, bool, error) {
	var d string
	err := s.index.QueryRow(`SELECT date FROM daily_report ORDER BY date DESC LIMIT 1`).Scan(&d)
	if err == errNoRows() {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return d, true, nil
}

// ReadSessionHealthByDate 读某日 session_cache 行（/api/report 会话表数据源）。
func (s *Store) ReadSessionHealthByDate(date string) ([]SessionHealthRow, error) {
	rows, err := s.index.Query(
		`SELECT session_id, date, tokens, anomalies_json FROM session_cache WHERE date=? ORDER BY tokens DESC`,
		date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionHealthRow
	for rows.Next() {
		var r SessionHealthRow
		if err := rows.Scan(&r.SessionID, &r.Date, &r.Tokens, &r.AnomaliesJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReadUsageSnapshotsByDate 读某日 usage_snapshot 行（/api/report 取
// agent_kind：同会话多模型取首行 kind，与 analyze 归类口径一致）。
func (s *Store) ReadUsageSnapshotsByDate(date string) ([]UsageRow, error) {
	rows, err := s.index.Query(`SELECT date, session_id, agent_kind, model,
		tok_in, tok_out, cache_read, cache_write, reasoning, phantom FROM usage_snapshot
		WHERE date=? ORDER BY session_id, model`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRow
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Date, &r.SessionID, &r.AgentKind, &r.Model,
			&r.TokIn, &r.TokOut, &r.CacheRead, &r.CacheWrite, &r.Reasoning, &r.Phantom); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// errNoRows 统一 sql.ErrNoRows 判定。
func errNoRows() error { return sql.ErrNoRows }
