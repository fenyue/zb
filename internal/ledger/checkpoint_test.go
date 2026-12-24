package ledger

// checkpoint M1 测试（假根零真实环境，对齐 store_test.go 风格）：写读往返/
// 限长拒/未知 v 降级/dedup 幂等/键形态/schema 迁移链/resume 三形态输出+
// 坏库降级/doctor checkpoint 面/CLI 冒烟。

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckpointRoundtrip(t *testing.T) {
	st, _, _ := newTestStore(t)
	if v, _ := st.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("新库 schema_version 应为 %s，实得 %q", schemaVersion, v)
	}
	ts := time.Now().UTC().Truncate(time.Second)
	p := Checkpoint{Kind: "manual", Narrative: "测试叙事：M1 落库", PlanPath: "task/plan.md",
		GitHead: "abcdef1234567890", SessionID: "sess-cp", Dirty: 3, Ts: ts}
	if err := st.WriteCheckpoint(p, ManualDedupKey(p.SessionID, ts)); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	row, err := st.LatestCheckpoint("sess-cp")
	if err != nil || row == nil {
		t.Fatalf("LatestCheckpoint: row=%v err=%v", row, err)
	}
	q := row.Parsed
	if q == nil {
		t.Fatalf("v1 payload 应解析出 Parsed: raw=%s", row.Raw)
	}
	if q.Kind != "manual" || q.Narrative != p.Narrative || q.PlanPath != p.PlanPath ||
		q.GitHead != p.GitHead || q.Dirty != 3 || q.SessionID != "sess-cp" {
		t.Fatalf("字段全等失配: %+v", q)
	}
	if !q.Ts.Equal(ts) {
		t.Fatalf("ts 往返失真: %v != %v", q.Ts, ts)
	}
	if row.DedupKey != ManualDedupKey("sess-cp", ts) || !strings.Contains(row.Raw, `"v":1`) {
		t.Fatalf("dedup/raw 失真: %s %s", row.DedupKey, row.Raw)
	}
	if other, err := st.LatestCheckpoint("sess-other"); err != nil || other != nil {
		t.Fatalf("其他会话应查无: %v %v", other, err)
	}
	if all, _ := st.LatestCheckpoint(""); all == nil || all.Parsed == nil {
		t.Fatal("全库查询（session 空）应命中")
	}
}

func TestCheckpointLimits(t *testing.T) {
	st, _, _ := newTestStore(t)
	ts := time.Now().UTC()
	err := st.WriteCheckpoint(Checkpoint{Kind: "manual", Narrative: strings.Repeat("a", cpNarrativeMax+1), Ts: ts},
		ManualDedupKey("lim", ts))
	if err == nil {
		t.Fatal("narrative 超限应报错（不截断不静默）")
	}
	// narrative 恰好 2048 但 payload 总长超限
	err = st.WriteCheckpoint(Checkpoint{Kind: "manual", Narrative: strings.Repeat("b", cpNarrativeMax),
		PlanPath: strings.Repeat("d", cpPayloadMax), Ts: ts}, ManualDedupKey("lim2", ts))
	if err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("payload 总超限应报错: %v", err)
	}
	evs, _ := st.Events(0, "")
	if len(evs) != 0 {
		t.Fatalf("超限写入不应落行，实得 %d", len(evs))
	}
}

// TestReadLatestCheckpointRO 只读辅助三态（M4 Web 端点数据面）：有行（v1
// 出 Parsed）、查无（(nil,nil) 不报错）、坏库（报错由 httpapi 层转 fail-open）。
func TestReadLatestCheckpointRO(t *testing.T) {
	st, dataDir, root := newTestStore(t)
	ts := time.Now().UTC().Truncate(time.Second)
	p := Checkpoint{Kind: "manual", Narrative: "只读面往返", GitHead: "abcd1234ef567890",
		SessionID: "s1", Ts: ts}
	if err := st.WriteCheckpoint(p, ManualDedupKey("s1", ts)); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	dbPath := filepath.Join(Dir(dataDir), ProjectID(root)+".db")
	row, err := ReadLatestCheckpoint(dbPath)
	if err != nil || row == nil || row.Parsed == nil {
		t.Fatalf("ReadLatestCheckpoint: row=%v err=%v", row, err)
	}
	if row.Parsed.Narrative != p.Narrative || row.Parsed.GitHead != "abcd1234ef567890" ||
		row.Parsed.SessionID != "s1" || row.Seq <= 0 || !strings.Contains(row.Raw, `"v":1`) {
		t.Fatalf("字段失真: %+v raw=%s", row, row.Raw)
	}
	// 查无：同数据根第二空库
	emptyRoot := t.TempDir()
	st2, err := Open(dataDir, emptyRoot)
	if err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(Dir(dataDir), ProjectID(emptyRoot)+".db")
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	if row2, err := ReadLatestCheckpoint(emptyPath); err != nil || row2 != nil {
		t.Fatalf("空库应 (nil,nil): row=%v err=%v", row2, err)
	}
	// 坏库：非 db 字节应报错
	badPath := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(badPath, []byte("junk-not-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLatestCheckpoint(badPath); err == nil {
		t.Fatal("坏库应报错（fail-open 转换在 httpapi 层）")
	}
}

func TestCheckpointUnknownVersionDegraded(t *testing.T) {
	st, _, _ := newTestStore(t)
	// 手工插坏 payload 行与未知 v 行（绕过 WriteCheckpoint 校验面）
	if _, err := st.db.Exec(`INSERT INTO events(ts,kind,session_id,source,dedup_key,payload)
		VALUES('2026-11-16T00:00:00.000000000Z','checkpoint','s9','hook','cp:x:bad','not-json')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO events(ts,kind,session_id,source,dedup_key,payload)
		VALUES('2026-11-16T00:00:01.000000000Z','checkpoint','s9','hook','cp:x:99','{"v":99,"narrative":"future"}')`); err != nil {
		t.Fatal(err)
	}
	row, err := st.LatestCheckpoint("s9")
	if err != nil || row == nil {
		t.Fatalf("LatestCheckpoint: %v %v", row, err)
	}
	if row.Parsed != nil {
		t.Fatalf("未知 v 应降级 Parsed=nil: %+v", row.Parsed)
	}
	if row.Raw != `{"v":99,"narrative":"future"}` {
		t.Fatalf("Raw 应保留原文: %q", row.Raw)
	}
	if row.DedupKey != "cp:x:99" {
		t.Fatalf("dedup_key 应回带: %q", row.DedupKey)
	}
}

func TestCheckpointDedupIdempotent(t *testing.T) {
	st, _, _ := newTestStore(t)
	ts := time.Now().UTC()
	dk := StopDedupKey("sess-dup", "abcd1234", ts)
	p := Checkpoint{Kind: "stop", SessionID: "sess-dup", GitHead: "abcd1234", Ts: ts}
	if err := st.WriteCheckpoint(p, dk); err != nil {
		t.Fatalf("首次写: %v", err)
	}
	if err := st.WriteCheckpoint(p, dk); err != nil {
		t.Fatalf("同键重写应幂等成功: %v", err)
	}
	n := 0
	evs, _ := st.Events(0, "")
	for _, e := range evs {
		if e.Kind == "checkpoint" {
			n++
			if e.Source != "hook" {
				t.Fatalf("stop 形态 source 应为 hook: %s", e.Source)
			}
		}
	}
	if n != 1 {
		t.Fatalf("同 dedupKey 二写应仅 1 行，实得 %d", n)
	}
}

func TestDedupKeyShapes(t *testing.T) {
	ts := time.Date(2026, 11, 16, 15, 30, 5, 0, time.UTC)
	if got, want := ManualDedupKey("", ts), fmt.Sprintf("cp:manual:anon:%d", ts.Unix()); got != want {
		t.Fatalf("ManualDedupKey anon: %s != %s", got, want)
	}
	if got, want := ManualDedupKey("s1", ts), fmt.Sprintf("cp:manual:s1:%d", ts.Unix()); got != want {
		t.Fatalf("ManualDedupKey: %s != %s", got, want)
	}
	if got, want := StopDedupKey("s1", "", ts), "cp:stop:s1:nomv:202611161530"; got != want {
		t.Fatalf("StopDedupKey nomv: %s != %s", got, want)
	}
	if got, want := StopDedupKey("s1", "abcd1234", ts), "cp:stop:s1:abcd1234:202611161530"; got != want {
		t.Fatalf("StopDedupKey: %s != %s", got, want)
	}
}

// v1DDL 旧 schema 夹具（无 idx_events_kind、不写 schema_version 键）。
const v1DDL = `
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
`

func TestSchemaMigrationChain(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	dbPath := DBPath(dataDir, root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	// 旧库夹具：v1 schema + 一行 req，无 schema_version 键
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(v1DDL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO meta(key,value) VALUES('project_root',?),('created_at','2026-01-01')`, CanonicalRoot(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO reqs(id,title,created_at,updated_at) VALUES('REQ-001','旧需求','2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Open 触发迁移：版本键=3、req 零丢失、idx_events_kind 存在
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("v1 库应迁移后可开: %v", err)
	}
	if v, _ := st.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("迁移后 schema_version 应为 %s，实得 %q", schemaVersion, v)
	}
	if r, _ := st.GetReq("REQ-001"); r == nil || r.Title != "旧需求" {
		t.Fatalf("迁移零丢失失守: %+v", r)
	}
	var name string
	if err := st.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_events_kind'`).Scan(&name); err != nil || name != "idx_events_kind" {
		t.Fatalf("idx_events_kind 应存在: %q %v", name, err)
	}
	ts := time.Now().UTC()
	if err := st.WriteCheckpoint(Checkpoint{Kind: "manual", Narrative: "迁移后写入", Ts: ts}, ManualDedupKey("m", ts)); err != nil {
		t.Fatalf("迁移后应可正常写 checkpoint: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// 已是当前版重复 Open 幂等
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("二次 Open 应幂等: %v", err)
	}
	if v, _ := st2.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("二次 Open 后版本应仍为 %s: %q", schemaVersion, v)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	// 版本高于当前 → 拒开（防新库旧 exe 误写）
	db3, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db3.Exec(`UPDATE meta SET value='99' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := db3.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dataDir, root); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("版本高于当前应拒开: %v", err)
	}
}

func TestResumeOutputForms(t *testing.T) {
	// 形态1：有 checkpoint + 开放项 + events + task/ 计划文件
	st, dataDir, root := newTestStore(t)
	if _, err := st.AddReq("需求甲", "", "todo", "", ""); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(root, "task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	plan := filepath.Join(taskDir, "2026-11-16-续接计划.md")
	planBody := "# 续接计划\n\n## 目标\n\n做事情\n\n## 进度\n\n- [x] M1 完成\n- [ ] M2 接线\n- [ ] M3 integrate\n- [ ] M4 web\n"
	if err := os.WriteFile(plan, []byte(planBody), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UTC()
	if err := st.WriteCheckpoint(Checkpoint{Kind: "manual", Narrative: "resume 快照叙事", SessionID: "sr",
		GitHead: "abcd1234ffff0000", Dirty: 2, Ts: ts}, ManualDedupKey("sr", ts)); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	rc, err := cmdResume(dataDir, root, &buf)
	if err != nil || rc != 0 {
		t.Fatalf("resume rc=%d err=%v", rc, err)
	}
	out := buf.String()
	for _, want := range []string{
		"== 续接点 ==", "resume 快照叙事", "abcd1234ffff0000", "== 开放项 ==", "REQ-001",
		"== 最近事件 ==", "checkpoint", "== 计划文件 ==", "task/2026-11-16-续接计划.md",
		"M2 接线", "M4 web",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("resume 输出缺 %q:\n%s", want, out)
		}
	}
	// 进度段尾部 ≤3 行：4 行进度取尾 3（M2/M3/M4），M1 行应被截去
	if strings.Contains(out, "M1 完成") {
		t.Fatalf("进度尾部应 ≤3 行（M1 行应被截去）:\n%s", out)
	}

	// 形态2：无 checkpoint（新库零事件）→「无续接点」；无 task/ →「无计划文件」
	dataDir2, root2 := t.TempDir(), t.TempDir()
	st2, err := Open(dataDir2, root2)
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	buf2 := &bytes.Buffer{}
	if rc, err := cmdResume(dataDir2, root2, buf2); err != nil || rc != 0 {
		t.Fatalf("空库 resume rc=%d err=%v", rc, err)
	}
	out2 := buf2.String()
	if !strings.Contains(out2, "无续接点") || !strings.Contains(out2, "无计划文件") {
		t.Fatalf("空库 resume 应注无续接点/无计划文件:\n%s", out2)
	}
	if !strings.Contains(out2, "（无）") {
		t.Fatalf("空库开放项/事件应为（无）:\n%s", out2)
	}
}

func TestResumeDegradedBadDB(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Dir(DBPath(dataDir, root)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DBPath(dataDir, root), []byte("corrupted bytes not a db"), 0o644); err != nil {
		t.Fatal(err)
	}
	buf := &bytes.Buffer{}
	rc, err := cmdResume(dataDir, root, buf)
	if err != nil {
		t.Fatalf("降级路径不应上抛错误（诊断随输出自带）: %v", err)
	}
	if rc != 2 {
		t.Fatalf("坏库 resume 应退出码 2，实得 %d", rc)
	}
	out := buf.String()
	if !strings.Contains(out, "zb ledger doctor") || !strings.Contains(out, "无计划文件") {
		t.Fatalf("降级输出应含 doctor 提示与计划文件段:\n%s", out)
	}
}

func TestDoctorCheckpointFace(t *testing.T) {
	st, dataDir, root := newTestStore(t)
	checks, err := Doctor(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	var recent, failCnt *DoctorCheck
	for i := range checks {
		switch checks[i].Name {
		case "checkpoint 最近":
			recent = &checks[i]
		case "checkpoint 写失败计数":
			failCnt = &checks[i]
		}
	}
	if recent == nil || failCnt == nil {
		t.Fatalf("doctor 应含 checkpoint 面两行: %+v", checks)
	}
	if recent.Detail != "从未" {
		t.Fatalf("无 checkpoint 应注从未: %q", recent.Detail)
	}
	if failCnt.Detail != "0" {
		t.Fatalf("无失败计数应 0: %q", failCnt.Detail)
	}
	ts := time.Now().UTC()
	if err := st.WriteCheckpoint(Checkpoint{Kind: "manual", Narrative: "n", Ts: ts}, ManualDedupKey("d", ts)); err != nil {
		t.Fatal(err)
	}
	if err := st.setMeta(metaLastCPError, "2"); err != nil {
		t.Fatal(err)
	}
	checks, err = Doctor(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if c.Name == "checkpoint 最近" && c.Detail == "从未" {
			t.Fatal("写入后最近时间应更新")
		}
		if c.Name == "checkpoint 写失败计数" && c.Detail != "2" {
			t.Fatalf("失败计数应展示 2: %q", c.Detail)
		}
	}
}

// TestCmdCheckpointSmoke CLI 冒烟：cmdCheckpoint 写入+回显形态（runSub→
// os.Stdout 的粘合层不经重定向无法捕获，M2 hook 面会补端到端）。
func TestCmdCheckpointSmoke(t *testing.T) {
	st, _, _ := newTestStore(t)
	var buf bytes.Buffer
	rc, err := cmdCheckpoint(st, "sess-cli", "CLI 冒烟叙事", &buf)
	if err != nil || rc != 0 {
		t.Fatalf("cmdCheckpoint rc=%d err=%v", rc, err)
	}
	line := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(line, "checkpoint #") || !strings.HasSuffix(line, "recorded") {
		t.Fatalf("输出形态失守: %q", line)
	}
	row, _ := st.LatestCheckpoint("sess-cli")
	if row == nil || row.Parsed == nil || row.Parsed.Narrative != "CLI 冒烟叙事" {
		t.Fatalf("CLI 写入应落库: %+v", row)
	}
}

// ---- M3 保留策略测试（假根零真实环境；对齐 checkpoint 既有风格）----

// cpSeed 写一条 checkpoint（ts 错开保证 dedup 键唯一）。
func cpSeed(t *testing.T, st *Store, kind, session string, ts time.Time) {
	t.Helper()
	dk := StopDedupKey(session, "head1", ts)
	if kind == "manual" {
		dk = ManualDedupKey(session, ts)
	}
	if err := st.WriteCheckpoint(Checkpoint{Kind: kind, SessionID: session, GitHead: "head1", Ts: ts}, dk); err != nil {
		t.Fatalf("seed %s/%s@%s: %v", kind, session, ts.Format(time.RFC3339), err)
	}
}

// cpCheckpoints 列全库 checkpoint 行（ts 升序断言用）。
func cpCheckpoints(t *testing.T, st *Store, session string) []CheckpointRow {
	t.Helper()
	q := `SELECT seq,ts,session_id,dedup_key,payload FROM events WHERE kind='checkpoint'`
	args := []any{}
	if session != "" {
		q += ` AND session_id=?`
		args = append(args, session)
	}
	q += ` ORDER BY seq`
	rows, err := st.db.Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []CheckpointRow
	for rows.Next() {
		var r CheckpointRow
		if err := rows.Scan(&r.Seq, &r.Ts, &r.SessionID, &r.DedupKey, &r.Raw); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// TestPruneCheckpointsRetention 保留矩阵：每 session 恒留最新 1 条、窗内
// 不删、manual 全留、重跑幂等 0。
func TestPruneCheckpointsRetention(t *testing.T) {
	st, _, _ := newTestStore(t)
	now := time.Now().UTC()
	old1 := now.AddDate(0, 0, -100)
	old2 := now.AddDate(0, 0, -95)
	fresh := now.AddDate(0, 0, -10)
	cpSeed(t, st, "stop", "sess-a", old1)
	cpSeed(t, st, "stop", "sess-a", old2)
	cpSeed(t, st, "stop", "sess-a", fresh) // sess-a 最新=窗内
	cpSeed(t, st, "stop", "sess-b", old1)
	cpSeed(t, st, "stop", "sess-b", old2) // sess-b 最新=超窗也留
	cpSeed(t, st, "manual", "sess-m", old1)

	n, err := st.PruneCheckpoints(90, 1)
	if err != nil {
		t.Fatalf("PruneCheckpoints: %v", err)
	}
	if n != 3 { // sess-a 删 2 条超窗非最新、sess-b 删 1 条超窗非最新
		t.Fatalf("应删 3 条，实得 %d", n)
	}
	a := cpCheckpoints(t, st, "sess-a")
	if len(a) != 1 {
		t.Fatalf("sess-a 应剩 1 条，实得 %d", len(a))
	}
	if ta, _ := time.Parse(time.RFC3339, a[0].Ts); !ta.Equal(fresh) {
		t.Fatalf("sess-a 应留最新窗内条，实得 %s", a[0].Ts)
	}
	b := cpCheckpoints(t, st, "sess-b")
	if len(b) != 1 {
		t.Fatalf("sess-b 应剩最新 1 条，实得 %d", len(b))
	}
	if tb, _ := time.Parse(time.RFC3339, b[0].Ts); !tb.Equal(old2) {
		t.Fatalf("sess-b 应留最新（超窗也留），实得 %s", b[0].Ts)
	}
	if m := cpCheckpoints(t, st, "sess-m"); len(m) != 1 {
		t.Fatalf("manual 不删，实得 %d", len(m))
	}
	if again, err := st.PruneCheckpoints(90, 1); err != nil || again != 0 {
		t.Fatalf("重跑应幂等 0: n=%d err=%v", again, err)
	}
}

// TestPruneCheckpointsKeepLatest2：keepLatestPerSession=2 每 session 留最新
// 2 条；keepLatestPerSession<1 归一为 1。
func TestPruneCheckpointsKeepLatest2(t *testing.T) {
	st, _, _ := newTestStore(t)
	now := time.Now().UTC()
	// 三条全部超窗（300/200/100 天前，分钟错开保 dedup 唯一）。
	for i, days := range []int{300, 200, 100} {
		cpSeed(t, st, "stop", "sess-k", now.AddDate(0, 0, -days).Add(time.Duration(i)*time.Minute))
	}
	n, err := st.PruneCheckpoints(90, 2)
	if err != nil || n != 1 {
		t.Fatalf("keep=2 应删最旧 1 条: n=%d err=%v", n, err)
	}
	if got := cpCheckpoints(t, st, "sess-k"); len(got) != 2 {
		t.Fatalf("keep=2 应剩 2 条，实得 %d", len(got))
	}
	// keep<1 归一 1：保留集缩小，次新那条（仍超窗）再删 1。
	if n, err := st.PruneCheckpoints(90, 0); err != nil || n != 1 {
		t.Fatalf("keep<1 归一 1 应再删 1: n=%d err=%v", n, err)
	}
	if got := cpCheckpoints(t, st, "sess-k"); len(got) != 1 {
		t.Fatalf("归一后应只剩最新 1 条，实得 %d", len(got))
	}
	if n, err := st.PruneCheckpoints(90, 1); err != nil || n != 0 {
		t.Fatalf("稳态重跑应幂等 0: n=%d err=%v", n, err)
	}
}

// TestPruneCheckpointsBadPayloadKept：坏 payload/未知 kind/source=cli 手工行
// 一律保守不删。
func TestPruneCheckpointsBadPayloadKept(t *testing.T) {
	st, _, _ := newTestStore(t)
	oldTs := formatRFC3339(time.Now().UTC().AddDate(0, 0, -100))
	seeds := []struct{ dk, payload string }{
		{"cp:x:bad", "not-json"},
		{"cp:x:v99", `{"v":99,"kind":"stop"}`},          // 未知 payload 版本
		{"cp:x:future", `{"v":1,"kind":"future-kind"}`}, // 未知机械 kind
	}
	for _, s := range seeds {
		if _, err := st.db.Exec(`INSERT INTO events(ts,kind,session_id,source,dedup_key,payload)
			VALUES(?,'checkpoint','sess-bad','hook',?,?)`, oldTs, s.dk, s.payload); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.db.Exec(`INSERT INTO events(ts,kind,session_id,source,dedup_key,payload)
		VALUES(?,'checkpoint','sess-cli-old','cli','cp:manual:old:1','{"v":1,"kind":"manual"}')`, oldTs); err != nil {
		t.Fatal(err)
	}
	n, err := st.PruneCheckpoints(90, 1)
	if err != nil || n != 0 {
		t.Fatalf("坏 payload/未知 kind/cli 行应零删除: n=%d err=%v", n, err)
	}
}

// TestPruneCheckpointsAll 多库遍历：汇总删除数、坏 db 文件 fail-soft 跳过、
// 无台账目录空态、重跑幂等。
func TestPruneCheckpointsAll(t *testing.T) {
	dataDir := t.TempDir()
	rootA, rootB := filepath.Join(t.TempDir(), "projA"), filepath.Join(t.TempDir(), "projB")
	stA, err := Open(dataDir, rootA)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().AddDate(0, 0, -100)
	// 库 A：同 session 两条机械（留最新删最旧 1）+1 条 manual（不动）。
	cpSeed(t, stA, "stop", "sa", old.Add(-time.Minute))
	cpSeed(t, stA, "stop", "sa", old)
	cpSeed(t, stA, "manual", "sa", old.Add(time.Minute))
	if err := stA.Close(); err != nil {
		t.Fatal(err)
	}
	stB, err := Open(dataDir, rootB)
	if err != nil {
		t.Fatal(err)
	}
	cpSeed(t, stB, "compact", "sb", old.Add(-time.Minute))
	cpSeed(t, stB, "compact", "sb", old)
	if err := stB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Dir(dataDir), "bad.db"), []byte("not a db"), 0o644); err != nil {
		t.Fatal(err)
	}
	logf := func(string, ...any) {}
	n, err := PruneCheckpointsAll(dataDir, 90, 1, logf)
	if err != nil || n != 2 { // A 删 1 留 1（manual）+ B 删 1
		t.Fatalf("应汇总删 2: n=%d err=%v", n, err)
	}
	if n, err := PruneCheckpointsAll(dataDir, 90, 1, logf); err != nil || n != 0 {
		t.Fatalf("重跑幂等: n=%d err=%v", n, err)
	}
	empty := t.TempDir() // 无 ledger 子目录=空态
	if n, err := PruneCheckpointsAll(empty, 90, 1, logf); err != nil || n != 0 {
		t.Fatalf("空数据根应 0,nil: n=%d err=%v", n, err)
	}
}
