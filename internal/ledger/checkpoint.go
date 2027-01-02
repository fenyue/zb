package ledger

// checkpoint 续接点（方案 A · M1，task/2026-11-16-台账续接入库设计.md）：
//   - 复用 events 表 kind=checkpoint（幂等/备份/锁/时间线白拿），不建独立表；
//   - payload JSON 恒带 "v":1，读端未知 v 或坏 payload 降级为 Raw 原文展示
//     （不炸不丢）；
//   - 限长：narrative ≤2048B、marshal 后总 ≤4096B，超限报错不截断不静默；
//   - schema 迁移链 v1→v2（idx_events_kind + meta.schema_version 同事务）；
//   - CLI 面：zb ledger checkpoint <叙事...> / zb ledger resume（四段输出，
//     坏库降级 exit 2）。
//
// 写路径仍走 writeTx 单事务单入口；M1 恒 CLI 通道锁窗（4s）。M2 hook 接线
// 分派已落地：WriteCheckpointHook 短锁窗（1.5s，hook 快进快出红线）供
// Stop/compact 机械态专用，M1/M3 既有 API 与语义零变化。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// cpNarrativeMax / cpPayloadMax payload 限长（设计致命项 4：防库膨胀与注入
// 超预算；len()=字节口径）。
const (
	cpNarrativeMax = 2048
	cpPayloadMax   = 4096
)

// metaLastCPError checkpoint 写失败计数 meta 键（hook fail-open 落账；
// doctor 仅展示不清理，M2 起由 hook 写入）。
const metaLastCPError = "last_cp_error"

// Checkpoint 续接点（v1 payload 契约：字段名 narrative/plan_path/git_head/
// dirty/kind；ts/session_id 走 events 列，不重复进 payload）。
type Checkpoint struct {
	Kind      string // manual=手动叙事 / stop=Stop 机械态（M2）
	Narrative string
	PlanPath  string
	GitHead   string
	SessionID string
	Dirty     int
	Ts        time.Time
}

// checkpointPayload payload 线格式（读端按 v 分派解析的契约锚点）。
type checkpointPayload struct {
	V         int    `json:"v"`
	Kind      string `json:"kind"`
	Narrative string `json:"narrative"`
	PlanPath  string `json:"plan_path"`
	GitHead   string `json:"git_head"`
	Dirty     int    `json:"dirty"`
}

// ManualDedupKey 手动叙事 dedup 键（键形态恒唯一不去重——跨秒各自成行）：
// cp:manual:<session|anon>:<unix>。
func ManualDedupKey(session string, ts time.Time) string {
	if session == "" {
		session = "anon"
	}
	return fmt.Sprintf("cp:manual:%s:%d", session, ts.Unix())
}

// StopDedupKey Stop 机械态 dedup 键（同 session+同 HEAD+同分钟收敛，对齐
// posttool FreshWindow 先例；head8 空=无 git 库 nomv）：
// cp:stop:<session>:<head8|nomv>:<yyyymmddhhmm>。
func StopDedupKey(session, head8 string, ts time.Time) string {
	if head8 == "" {
		head8 = "nomv"
	}
	return fmt.Sprintf("cp:stop:%s:%s:%s", session, head8, ts.Format("200601021504"))
}

// CompactDedupKey compact 机械态 dedup 键（inject source=compact 顺笔落账，
// 同 session+同分钟收敛）：cp:compact:<session|anon>:<yyyymmddhhmm>。
func CompactDedupKey(session string, ts time.Time) string {
	if session == "" {
		session = "anon"
	}
	return fmt.Sprintf("cp:compact:%s:%s", session, ts.Format("200601021504"))
}

// cpHookLockTimeout checkpoint hook 写锁窗（M2 接线分派位落地）：≤1.5s——
// 比既有 hookLockTimeout(2s) 更紧，Stop/compact hook 快进快出红线，锁占用
// 即放弃（宁可丢一条机械态绝不拖住 hook）。
const cpHookLockTimeout = 1500 * time.Millisecond

// WriteCheckpoint 幂等写续接点事件（kind=checkpoint，dedupKey 由调用方按
// ManualDedupKey/StopDedupKey 生成，ON CONFLICT DO NOTHING 对齐全类事件）。
// 写入前校验限长，超限返回错误（不截断不静默）；ts 零值取当前时间。
func (s *Store) WriteCheckpoint(p Checkpoint, dedupKey string) error {
	return s.writeCheckpoint(p, dedupKey, cliLockTimeout)
}

// WriteCheckpointHook 短锁窗写续接点（M2 hook 接线专用）：校验/payload/
// 幂等语义与 WriteCheckpoint 完全一致，仅锁窗收紧 cpHookLockTimeout——
// hook 路径禁 CLI 4s 排队（锁占用即放弃，ErrLockTimeout 由调用方 fail-open）。
func (s *Store) WriteCheckpointHook(p Checkpoint, dedupKey string) error {
	return s.writeCheckpoint(p, dedupKey, cpHookLockTimeout)
}

// writeCheckpoint 写公共体：narrative/payload 限长校验（不截断不静默）、
// ts 零值取当前、机械态（kind≠manual）source=hook、单事务单入口。
func (s *Store) writeCheckpoint(p Checkpoint, dedupKey string, lockTimeout time.Duration) error {
	p.Narrative = strings.TrimSpace(p.Narrative)
	if len(p.Narrative) > cpNarrativeMax {
		return fmt.Errorf("%w: narrative %d B 超限 %d（不截断不静默）", os.ErrInvalid, len(p.Narrative), cpNarrativeMax)
	}
	payload, err := json.Marshal(checkpointPayload{
		V: 1, Kind: p.Kind, Narrative: p.Narrative,
		PlanPath: p.PlanPath, GitHead: p.GitHead, Dirty: p.Dirty,
	})
	if err != nil {
		return fmt.Errorf("序列化 checkpoint payload: %w", err)
	}
	if len(payload) > cpPayloadMax {
		return fmt.Errorf("%w: payload %d B 超限 %d", os.ErrInvalid, len(payload), cpPayloadMax)
	}
	ts := p.Ts
	if ts.IsZero() {
		ts = time.Now()
	}
	src := "cli"
	if p.Kind != "manual" {
		src = "hook" // 机械态归属标签；语义以 payload.kind 为准
	}
	return s.writeTx(lockTimeout, p.SessionID, func(tx *sql.Tx) error {
		_, err := insertEventTx(tx, formatRFC3339(ts), "checkpoint", "", p.SessionID,
			src, p.GitHead, dedupKey, string(payload))
		return err
	})
}

// NoteCheckpointWriteFailure checkpoint 写失败计数 +1（meta last_cp_error，
// 工程规范 5 doctor 展示面；hook fail-open 落账，写不进由调用方静默放弃）。
func (s *Store) NoteCheckpointWriteFailure() error {
	n := 0
	if v, err := s.MetaValue(metaLastCPError); err == nil {
		if pv, perr := strconv.Atoi(strings.TrimSpace(v)); perr == nil && pv > 0 {
			n = pv
		}
	}
	return s.setMeta(metaLastCPError, strconv.Itoa(n+1))
}

// CheckpointRow 最新续接点行（Raw=原始 payload JSON；Parsed 仅 v==1 可解析
// 时非 nil——未知版本/坏 payload 降级保留 Raw 不报错）。
type CheckpointRow struct {
	Seq       int64
	Ts        string
	SessionID string
	DedupKey  string
	Raw       string
	Parsed    *Checkpoint
}

// LatestCheckpoint 最新续接点（session 空=全库最新）；查无返回 (nil, nil)。
func (s *Store) LatestCheckpoint(session string) (*CheckpointRow, error) {
	q := `SELECT seq,ts,session_id,dedup_key,payload FROM events WHERE kind='checkpoint'`
	args := []any{}
	if session != "" {
		q += ` AND session_id=?`
		args = append(args, session)
	}
	q += ` ORDER BY seq DESC LIMIT 1`
	var r CheckpointRow
	err := s.db.QueryRow(q, args...).Scan(&r.Seq, &r.Ts, &r.SessionID, &r.DedupKey, &r.Raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cp checkpointPayload
	if json.Unmarshal([]byte(r.Raw), &cp) == nil && cp.V == 1 {
		ts, _ := time.Parse(time.RFC3339, r.Ts)
		r.Parsed = &Checkpoint{
			Kind:      cp.Kind,
			Narrative: cp.Narrative,
			PlanPath:  cp.PlanPath,
			GitHead:   cp.GitHead,
			SessionID: r.SessionID,
			Dirty:     cp.Dirty,
			Ts:        ts,
		}
	}
	return &r, nil
}

// MigrateSchema 幂等迁移入口（OpenExisting 自动升级与外部升级共用）：
// 已是当前版直接返回；低于当前逐级补建；高于当前报错拒写。并发安全由
// migrateSchema 内 writeBatch 的写锁保证。
func (s *Store) MigrateSchema() error { return s.migrateSchema() }

// migrateSchema schema 版本迁移链（工程规范 1）：读 meta.schema_version，
// 缺失=v1 既有库；逐级追加 vN→vN+1 分支（v1→v2=建 idx_events_kind；
// v2→v3=建 exp_sessions/exp_runs），本事务内写版本键（同事务，走 writeBatch
// 锁+备份轮转不变量）；已是当前版跳过；高于当前版报错拒开（防新库旧 exe
// 误写）。
func (s *Store) migrateSchema() error {
	var ver string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		ver = "1" // 更老的库连版本键都没有
	case err != nil:
		return fmt.Errorf("读 schema_version: %w", err)
	}
	cur, parseErr := strconv.Atoi(ver)
	if parseErr != nil {
		return fmt.Errorf("schema_version %q 非法", ver)
	}
	want, _ := strconv.Atoi(schemaVersion)
	if cur == want {
		return nil
	}
	if cur > want {
		return fmt.Errorf("schema_version %d 高于本 exe 支持的 %d（防新库旧 exe 误写），请升级 zb", cur, want)
	}
	return s.writeBatch(func(tx *sql.Tx) error {
		if cur < 2 {
			if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_events_kind ON events(kind, seq)`); err != nil {
				return fmt.Errorf("v%d→v2 建 idx_events_kind: %w", cur, err)
			}
		}
		if cur < 3 {
			if _, err := tx.Exec(expDDL); err != nil {
				return fmt.Errorf("v%d→v3 建 exp 表: %w", cur, err)
			}
		}
		if cur < 4 {
			if _, err := tx.Exec(traceDDL); err != nil {
				return fmt.Errorf("v%d→v4 建 trace 表: %w", cur, err)
			}
		}
		if cur < 5 {
			if _, err := tx.Exec(traceIntakeDDL); err != nil {
				return fmt.Errorf("v%d→v5 建 trace_intakes 表: %w", cur, err)
			}
		}
		if cur < 6 {
			if _, err := tx.Exec(traceRunDDL); err != nil {
				return fmt.Errorf("v%d→v6 建测试轮次表: %w", cur, err)
			}
		}
		if cur < 7 {
			// v6→v7：既有表加列（新库经 cur<4/cur<6 建表已带新列，先查
			// PRAGMA table_info 跳过；重复执行幂等）。
			for _, c := range []struct{ table, col, def string }{
				{"testcases", "impact", "TEXT NOT NULL DEFAULT ''"},
				{"testcases", "input_fp", "TEXT NOT NULL DEFAULT ''"},
				{"test_runs", "changed_files", "TEXT NOT NULL DEFAULT ''"},
				{"test_results", "input_fp", "TEXT NOT NULL DEFAULT ''"},
			} {
				exists, cerr := columnExistsTx(tx, c.table, c.col)
				if cerr != nil {
					return fmt.Errorf("v%d→v7 检查列 %s.%s: %w", cur, c.table, c.col, cerr)
				}
				if exists {
					continue
				}
				if _, err := tx.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.col + ` ` + c.def); err != nil {
					return fmt.Errorf("v%d→v7 加列 %s.%s: %w", cur, c.table, c.col, err)
				}
			}
		}
		return setMetaTx(tx, "schema_version", schemaVersion)
	})
}

// columnExistsTx 事务内查表列是否存在（PRAGMA table_info；表不存在返回 false）。
func columnExistsTx(tx *sql.Tx, table, col string) (bool, error) {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, col) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ---- M3 保留策略（integrate 6e 消费；设计「配套收敛」+工程规范 3）----

// cpPruneKinds 机械态 payload.kind 白名单：保留策略只清 stop/compact 两类；
// manual 与未知 kind/坏 payload 一律保守不删（宁多勿丢，对齐 hits 压缩
// fail-safe）。events.source 恒由 WriteCheckpoint 单一出口写入（cli=manual、
// hook=机械态），SQL 层先以 source 粗筛、Go 层再按 payload.kind 终判。
var cpPruneKinds = map[string]bool{"stop": true, "compact": true}

// PruneCheckpoints 机械态 checkpoint 保留策略：kind∈{stop,compact} 且非本
// session 最新 keepLatestPerSession 条 且 ts 距今超 retentionDays 天 → 删除
// （三条件同时成立才删——窗内不删、每 session 恒留最新、manual 全留）。
// 单事务（writeBatch 锁+备份轮转不变量）；幂等：无候选不开写事务直接返回
// 0（避免无谓锁窗与备份写放大，对齐 compressGuardHits「无剔行不动文件」）；
// ts 解析失败/坏 payload/未知 kind 一律保守不删。
func (s *Store) PruneCheckpoints(retentionDays, keepLatestPerSession int) (int64, error) {
	if keepLatestPerSession < 1 {
		keepLatestPerSession = 1
	}
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	rows, err := s.db.Query(`SELECT seq,session_id,ts,payload FROM events
		WHERE kind='checkpoint' AND source<>'cli' ORDER BY seq`)
	if err != nil {
		return 0, fmt.Errorf("读机械态 checkpoint 行: %w", err)
	}
	defer rows.Close()
	type cpRow struct {
		seq         int64
		session, ts string
		payload     string
	}
	var all []cpRow
	for rows.Next() {
		var r cpRow
		if err := rows.Scan(&r.seq, &r.session, &r.ts, &r.payload); err != nil {
			return 0, fmt.Errorf("扫描 checkpoint 行: %w", err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("遍历 checkpoint 行: %w", err)
	}
	// seq 升序已到手，倒序扫=从最新往回：每 session 前 keepLatest 条保留，
	// 其余在超窗时进入删除候选（ts 非法/坏 payload/未知 kind 保守跳过）。
	keptPerSession := map[string]int{}
	var victims []int64
	for i := len(all) - 1; i >= 0; i-- {
		r := all[i]
		var p checkpointPayload
		if json.Unmarshal([]byte(r.payload), &p) != nil || !cpPruneKinds[p.Kind] {
			continue
		}
		if keptPerSession[r.session] < keepLatestPerSession {
			keptPerSession[r.session]++
			continue
		}
		ts, terr := time.Parse(time.RFC3339, r.ts)
		if terr != nil || ts.After(cutoff) {
			continue // ts 非法保守不删；窗内不删
		}
		victims = append(victims, r.seq)
	}
	if len(victims) == 0 {
		return 0, nil
	}
	err = s.writeBatch(func(tx *sql.Tx) error {
		st, err := tx.Prepare(`DELETE FROM events WHERE seq=?`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, seq := range victims {
			if _, err := st.Exec(seq); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int64(len(victims)), nil
}

// PruneCheckpointsAll 对数据根下每个台账库执行 PruneCheckpoints（M3
// integrate 6e 入口；projects 遍历形态=ReadDir *.db）。单库 fail-soft：
// 定位 root 失败（孤儿/坏库）或开库失败只记日志跳过，不阻断其余库——
// 对齐 ScanProjects 容错口径。台账目录不存在=正常空态返回 0,nil。
func PruneCheckpointsAll(dataDir string, retentionDays, keepLatestPerSession int,
	logf func(string, ...any)) (int64, error) {
	ents, err := os.ReadDir(Dir(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("扫台账目录 %s: %w", Dir(dataDir), err)
	}
	var deleted int64
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		dbPath := filepath.Join(Dir(dataDir), e.Name())
		root, rerr := projectRootOf(dbPath)
		if rerr != nil {
			logf("checkpoint 保留策略跳过 %s（读 project_root）: %v", e.Name(), rerr)
			continue
		}
		st, oerr := Open(dataDir, root)
		if oerr != nil {
			logf("checkpoint 保留策略跳过 %s（开库）: %v", e.Name(), oerr)
			continue
		}
		n, perr := st.PruneCheckpoints(retentionDays, keepLatestPerSession)
		cerr := st.Close()
		if perr != nil {
			logf("checkpoint 保留策略失败 %s: %v", e.Name(), perr)
			continue
		}
		if cerr != nil {
			logf("关闭台账库 %s: %v", e.Name(), cerr)
		}
		deleted += n
	}
	return deleted, nil
}

// projectRootOf 只读短开取 meta.project_root（PruneCheckpointsAll 定位
// Open 所需 root；meta.project_root 恒为 CanonicalRoot 规范形，Open 强校验
// 必过）。坏库/孤儿库报错由调用方 fail-soft 跳过。
func projectRootOf(dbPath string) (string, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var root string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='project_root'`).Scan(&root); err != nil {
		return "", err
	}
	return root, nil
}

// ---- CLI 面（zb ledger checkpoint / resume，cli.go runSub 分派）----

// cmdCheckpoint 手动叙事写入+回显（manual 键恒唯一，回现行即本行）。
func cmdCheckpoint(st *Store, session, narrative string, w io.Writer) (int, error) {
	ts := time.Now().UTC()
	cp := Checkpoint{Kind: "manual", Narrative: narrative, SessionID: session, Ts: ts}
	if err := st.WriteCheckpoint(cp, ManualDedupKey(session, ts)); err != nil {
		return usageOrInternal(err), err
	}
	row, err := st.LatestCheckpoint("")
	if err != nil {
		return 1, err
	}
	if row == nil {
		return 1, errors.New("checkpoint 写入后读回为空（防御分支，不应到达）")
	}
	fmt.Fprintf(w, "checkpoint #%d %s recorded\n", row.Seq, row.Ts)
	return 0, nil
}

// cmdResume 续接四段（设计验收 4）：①最新续接点 ②开放项（既有未决口径
// todo/doing/fixing）③最近 5 条 events ④task/ 最新计划文件指针。
// 坏库/孤儿库（Open 失败）降级：输出可用段+doctor 提示，退出码 2。
func cmdResume(dataDir, root string, w io.Writer) (int, error) {
	st, err := Open(dataDir, root)
	if err != nil {
		fmt.Fprintln(w, "== 续接点 ==")
		fmt.Fprintln(w, "  库不可读，降级跳过")
		fmt.Fprintln(w, "== 计划文件 ==")
		writeResumePlanSection(root, w)
		fmt.Fprintf(w, "库打开失败，开放项/事件段降级跳过；请运行 zb ledger doctor 体检: %v\n", err)
		return 2, nil
	}
	defer st.Close()

	fmt.Fprintln(w, "== 续接点 ==")
	row, err := st.LatestCheckpoint("")
	if err != nil {
		return 1, err
	}
	switch {
	case row == nil:
		fmt.Fprintln(w, "  无续接点")
	case row.Parsed != nil:
		p := row.Parsed
		fmt.Fprintf(w, "  #%d %s kind=%s\n", row.Seq, row.Ts, p.Kind)
		fmt.Fprintf(w, "  叙事: %s\n", p.Narrative)
		if p.GitHead != "" {
			fmt.Fprintf(w, "  git: %s（脏文件 %d）\n", p.GitHead, p.Dirty)
		}
		if p.PlanPath != "" {
			fmt.Fprintf(w, "  计划: %s\n", p.PlanPath)
		}
	default:
		fmt.Fprintln(w, "  payload 版本未知，原文如下")
		fmt.Fprintf(w, "  %s\n", row.Raw)
	}

	fmt.Fprintln(w, "== 开放项 ==")
	reqs, err := st.ListReqs([]string{StatusTodo, StatusDoing, StatusFixing})
	if err != nil {
		return 1, err
	}
	bugs, err := st.ListBugs([]string{StatusTodo, StatusDoing, StatusFixing})
	if err != nil {
		return 1, err
	}
	if len(reqs) == 0 && len(bugs) == 0 {
		fmt.Fprintln(w, "  （无）")
	}
	for _, r := range reqs {
		fmt.Fprintf(w, "  %s [%s] %s\n", r.ID, StatusLabel(r.Status), r.Title)
	}
	for _, b := range bugs {
		fmt.Fprintf(w, "  %s [%s|%s] %s\n", b.ID, b.Severity, StatusLabel(b.Status), b.Title)
	}

	fmt.Fprintln(w, "== 最近事件 ==")
	evs, err := st.Events(5, "")
	if err != nil {
		return 1, err
	}
	if len(evs) == 0 {
		fmt.Fprintln(w, "  （无）")
	}
	for _, e := range evs {
		fmt.Fprintf(w, "  #%d %s %s %s %s\n", e.Seq, e.Ts, e.Kind, e.ItemID, summarizeEvent(e))
	}

	fmt.Fprintln(w, "== 计划文件 ==")
	writeResumePlanSection(root, w)
	return 0, nil
}

// writeResumePlanSection resume 第④段：task/ 最新计划文件指针（mtime 最新
// +进度段尾部 ≤3 行）；无 task/ 注「无计划文件」。
func writeResumePlanSection(root string, w io.Writer) {
	matches, err := filepath.Glob(filepath.Join(root, "task", "*.md"))
	if err != nil || len(matches) == 0 {
		fmt.Fprintln(w, "  无计划文件")
		return
	}
	var latest string
	var latestMod time.Time
	for _, m := range matches {
		fi, statErr := os.Stat(m)
		if statErr != nil {
			continue
		}
		if latest == "" || fi.ModTime().After(latestMod) {
			latest, latestMod = m, fi.ModTime()
		}
	}
	if latest == "" {
		fmt.Fprintln(w, "  无计划文件")
		return
	}
	rel, relErr := filepath.Rel(root, latest)
	if relErr != nil {
		rel = latest
	}
	fmt.Fprintf(w, "  %s（mtime %s）\n", filepath.ToSlash(rel), latestMod.Format("2006-01-02 15:04"))
	for _, line := range progressTail(latest, 3) {
		fmt.Fprintf(w, "    %s\n", line)
	}
}

// progressTail 计划文件「进度」段尾部 ≤n 行（多处进度段取最后一处；找不到
// 段/读失败返回 nil）。
func progressTail(path string, n int) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	lines := strings.Split(string(data), "\n")
	start := -1
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "#") && strings.Contains(t, "进度") {
			start = i + 1
		}
	}
	if start < 0 {
		return nil
	}
	var body []string
	for _, ln := range lines[start:] {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "#") {
			break // 下一节开始
		}
		if t != "" {
			body = append(body, t)
		}
	}
	if len(body) > n {
		body = body[len(body)-n:]
	}
	return body
}

// summarizeEvent 事件摘要（resume 事件段）：checkpoint 取 narrative，
// 其余取 payload 前 60 字（rune 安全截断防中文切半）。
func summarizeEvent(e Event) string {
	if e.Kind == "checkpoint" {
		var cp checkpointPayload
		if json.Unmarshal([]byte(e.Payload), &cp) == nil && cp.V == 1 && cp.Narrative != "" {
			return cp.Narrative
		}
	}
	return truncateRunes(e.Payload, 60)
}

// truncateRunes rune 安全截断。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
