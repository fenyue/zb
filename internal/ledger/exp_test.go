package ledger

// 实验循环存储层测试（假根零真实环境）:会话/run 状态机、假 keep 两方向、
// baseline/best 推进、superseded、status 信号（plateau/doom_loop/hypotheses）、
// 冻结指纹 drift、reset 级联、v2→v3 schema 迁移幂等。

import (
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func expPtr(v float64) *float64 { return &v }

// TestExpSessionRunLogFlow 主线：首个 run 定 baseline、新 run 取代旧 pending、
// 假 keep 拒绝（含 baseline/best/本次）、discard、重复 log 拒绝。
func TestExpSessionRunLogFlow(t *testing.T) {
	st, _, root := newTestStore(t)
	sess, err := st.CreateExpSession(ExpCreated{Name: "loop", Metric: "latency", Unit: "ms",
		Direction: "lower", RepoDir: root})
	if err != nil {
		t.Fatalf("CreateExpSession: %v", err)
	}
	if sess.Direction != ExpDirectionLower || sess.Baseline != nil || sess.Best != nil {
		t.Fatalf("新会话初始态失配: %+v", sess)
	}

	r1, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(100), DurationMS: 10})
	if err != nil {
		t.Fatalf("AddExpRun 1: %v", err)
	}
	if r1.RunNo != 1 || r1.Status != ExpStatusPending {
		t.Fatalf("run1 形态失配: %+v", r1)
	}
	sess, _ = st.GetExpSession(sess.ID)
	if sess.Baseline == nil || *sess.Baseline != 100 {
		t.Fatalf("首个 run 应自动成为 baseline: %+v", sess.Baseline)
	}
	if sess.Best != nil {
		t.Fatalf("未 keep 前 best 应为空: %+v", *sess.Best)
	}

	r2, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(90),
		Metrics: map[string]float64{"checks_exit": 0}, DurationMS: 12})
	if err != nil {
		t.Fatalf("AddExpRun 2: %v", err)
	}
	old, _ := st.ExpRuns(sess.ID, 0)
	if len(old) != 2 || old[0].Status != ExpStatusSuperseded {
		t.Fatalf("旧 pending 应被置 superseded: %+v", old)
	}
	if pend, _ := st.ExpPendingRun(sess.ID); pend == nil || pend.ID != r2.ID {
		t.Fatalf("pending 应指向最新 run: %+v", pend)
	}

	dec, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, nil)
	if err != nil {
		t.Fatalf("首次 keep 应通过（90 < baseline 100）: %v", err)
	}
	if dec.Metric == nil || *dec.Metric != 90 {
		t.Fatalf("定稿指标应取 run 自身 90: %v", ExpFormatValue(dec.Metric))
	}
	if err := st.ApplyExpLog(dec, ExpStatusKeep, "cache size 减半", `{"hypothesis":"cache 是热点"}`, "abc123"); err != nil {
		t.Fatalf("ApplyExpLog keep: %v", err)
	}
	sess, _ = st.GetExpSession(sess.ID)
	if sess.Best == nil || *sess.Best != 90 || sess.Baseline == nil || *sess.Baseline != 100 {
		t.Fatalf("keep 后 baseline=100/best=90 期望失配: baseline=%v best=%v",
			ExpFormatValue(sess.Baseline), ExpFormatValue(sess.Best))
	}

	// 重复 log 同一 run：守卫 UPDATE 应拒。
	if err := st.ApplyExpLog(dec, ExpStatusKeep, "重复", "", ""); err == nil {
		t.Fatal("重复 log 应报错")
	}

	// 假 keep：best=90 时补录 95 被拒，文案含 baseline/best/本次。
	// （run 无实测主指标才允许 --metric 补录——实测值不可覆写。）
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID}); err != nil {
		t.Fatal(err)
	}
	// 先钉 --metric 不可覆写「有实测值」的 run：把上一条换成有实测 95 的。
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(95)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, expPtr(85)); err == nil ||
		!strings.Contains(err.Error(), "已有实测指标") {
		t.Fatalf("run 已有实测值时 --metric 应拒绝: %v", err)
	}
	// 再取代为无实测值的 run，用 --metric 补录 95 触发假 keep。
	pending, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	if pending.Metric != nil {
		t.Fatalf("无 METRIC 行的 run 主指标应为空: %v", ExpFormatValue(pending.Metric))
	}
	_, err = st.PrepareExpLog(sess.ID, ExpStatusKeep, expPtr(95))
	if err == nil {
		t.Fatal("假 keep 应被拒绝")
	}
	for _, want := range []string{"假 keep", "baseline=100", "best=90", "本次 latency=95"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("假 keep 文案缺 %q: %v", want, err)
		}
	}
	// discard 目标指向同一 pending（无覆盖指标）。
	dec2, err := st.PrepareExpLog(sess.ID, ExpStatusDiscard, nil)
	if err != nil {
		t.Fatalf("discard 应通过: %v", err)
	}
	if err := st.ApplyExpLog(dec2, ExpStatusDiscard, "95 变慢", "", ""); err != nil {
		t.Fatalf("ApplyExpLog discard: %v", err)
	}
	if _, err := st.PrepareExpLog(sess.ID, ExpStatusDiscard, nil); err == nil ||
		!strings.Contains(err.Error(), "无待定 run") {
		t.Fatalf("无 pending 时 log 应拒: %v", err)
	}
}

// TestExpKeepHigherDirection direction=higher 反向比较（严格优于才收）。
func TestExpKeepHigherDirection(t *testing.T) {
	st, _, root := newTestStore(t)
	sess, err := st.CreateExpSession(ExpCreated{Name: "tput", Metric: "ops", Direction: "higher", RepoDir: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(10)}); err != nil {
		t.Fatal(err)
	}
	// 与 baseline 相等的首个 keep 视为「无改善」拒绝（严格优于语义）。
	if _, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, nil); err == nil {
		t.Fatal("higher 方向 metric==baseline 应被拒（非严格优于）")
	}
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(15)}); err != nil {
		t.Fatal(err)
	}
	dec, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, nil)
	if err != nil {
		t.Fatalf("higher 方向 15 > baseline 10 应通过: %v", err)
	}
	if err := st.ApplyExpLog(dec, ExpStatusKeep, "提速", "", ""); err != nil {
		t.Fatal(err)
	}
	sess, _ = st.GetExpSession(sess.ID)
	if sess.Best == nil || *sess.Best != 15 {
		t.Fatalf("best 应为 15: %v", ExpFormatValue(sess.Best))
	}
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(12)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, nil); err == nil ||
		!strings.Contains(err.Error(), "假 keep") {
		t.Fatalf("higher 方向 12 < best 15 应假 keep 拒绝: %v", err)
	}
}

// TestExpStatusSignals plateau/doom_loop/hypotheses/最近 10 条截断。
func TestExpStatusSignals(t *testing.T) {
	sess := &ExpSession{ID: 1, Name: "s", Metric: "m", Direction: "lower", Baseline: expPtr(100)}
	var runs []ExpRun
	for i := 1; i <= 6; i++ {
		runs = append(runs, ExpRun{RunNo: i, Status: ExpStatusDiscard,
			Desc: "tune cache size again", ASIJSON: `{"hypothesis":"cache 是热点"}`})
	}
	rep := BuildExpStatus(sess, runs)
	if !rep.Plateau || !rep.DoomLoop {
		t.Fatalf("6 次同描述 discard 应触发 plateau+doom_loop: %+v", rep)
	}
	if rep.TotalRuns != 6 || rep.Keeps != 0 || len(rep.Hypotheses) != 6 {
		t.Fatalf("计数/假设摘要失配: %+v", rep)
	}
	runs[5].Status = ExpStatusKeep
	rep = BuildExpStatus(sess, runs)
	if rep.Plateau {
		t.Fatal("最近 5 次含 keep 不应判 plateau")
	}
	if rep.Keeps != 1 {
		t.Fatalf("keeps 应为 1: %d", rep.Keeps)
	}
	// 最近 10 条截断 + 最新在前
	var many []ExpRun
	for i := 1; i <= 12; i++ {
		many = append(many, ExpRun{RunNo: i, Status: ExpStatusDiscard, Desc: "d"})
	}
	rep = BuildExpStatus(sess, many)
	if len(rep.Runs) != 10 || rep.Runs[0].RunNo != 12 || rep.Runs[9].RunNo != 3 {
		t.Fatalf("最近 10 条倒序失配: %+v", rep.Runs)
	}
}

// TestExpDrift 冻结指纹：无文件=空串；改动/新增脚本均 drift。
func TestExpDrift(t *testing.T) {
	root := t.TempDir()
	autoDir := filepath.Join(root, ".auto")
	if err := os.MkdirAll(autoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	measure := filepath.Join(autoDir, "measure.sh")
	if err := os.WriteFile(measure, []byte("#!/bin/sh\necho METRIC m=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	msha, csha, err := ExpFreezeHashes(root)
	if err != nil || msha == "" || csha != "" {
		t.Fatalf("指纹失配: msha=%q csha=%q err=%v", msha, csha, err)
	}
	sess := &ExpSession{MeasureSHA: msha, ChecksSHA: csha}
	if drift, _, err := ExpDrift(sess, root); err != nil || drift {
		t.Fatalf("未变不应 drift: %v %v", drift, err)
	}
	if err := os.WriteFile(measure, []byte("#!/bin/sh\necho METRIC m=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	drift, files, err := ExpDrift(sess, root)
	if err != nil || !drift || len(files) != 1 || files[0] != ".auto/measure.sh" {
		t.Fatalf("measure.sh 变更应 drift: drift=%v files=%v err=%v", drift, files, err)
	}
	// 新增 checks.sh 也算 drift（benchmark 语义已变）。
	if err := os.WriteFile(filepath.Join(autoDir, "checks.sh"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if drift, _, err := ExpDrift(sess, root); err != nil || !drift {
		t.Fatalf("新增 checks.sh 应 drift: %v %v", drift, err)
	}
}

// TestExpReset 级联删除会话与 runs。
func TestExpReset(t *testing.T) {
	st, _, root := newTestStore(t)
	sess, err := st.CreateExpSession(ExpCreated{Name: "rm", Metric: "m", RepoDir: root})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(float64(10 + i))}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.ResetExpSession(sess.ID)
	if err != nil || n != 2 {
		t.Fatalf("reset 应删 2 run: n=%d err=%v", n, err)
	}
	if got, _ := st.GetExpSession(sess.ID); got != nil {
		t.Fatalf("会话应已删: %+v", got)
	}
	if runs, _ := st.ExpRuns(sess.ID, 0); len(runs) != 0 {
		t.Fatalf("runs 应级联清空: %d", len(runs))
	}
}

// TestExpSchemaMigrationV2toV3 旧 v2 库打开后：版本升级到 3、旧数据零丢失、
// exp 表就位、重复打开幂等。
func TestExpSchemaMigrationV2toV3(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	fixture := []string{
		v1DDL,
		`CREATE INDEX IF NOT EXISTS idx_events_kind ON events(kind, seq)`,
		`INSERT INTO meta(key,value) VALUES('project_root','` + CanonicalRoot(root) + `'),
			('created_at','2026-01-01'),('schema_version','2')`,
		`INSERT INTO reqs(id,title,created_at,updated_at) VALUES('REQ-001','旧需求','2026-01-01','2026-01-01')`,
	}
	for _, q := range fixture {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建 v2 夹具: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("v2 库应迁移后可开: %v", err)
	}
	if v, _ := st.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("迁移后版本应为 %s: %q", schemaVersion, v)
	}
	if r, _ := st.GetReq("REQ-001"); r == nil || r.Title != "旧需求" {
		t.Fatalf("迁移零丢失失守: %+v", r)
	}
	for _, table := range []string{"exp_sessions", "exp_runs"} {
		var name string
		if err := st.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name); err != nil {
			t.Fatalf("exp 表 %s 未就位: %v", table, err)
		}
	}
	if _, err := st.CreateExpSession(ExpCreated{Name: "mig", Metric: "m", RepoDir: root}); err != nil {
		t.Fatalf("迁移后应可写 exp 会话: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("二次 Open 应幂等: %v", err)
	}
	defer st2.Close()
	if v, _ := st2.MetaValue("schema_version"); v != schemaVersion {
		t.Fatalf("二次 Open 版本应仍为 %s: %q", schemaVersion, v)
	}
}

// TestExpNonFiniteAndOverrideGuard P0（2026-11-28）：NaN/±Inf 全入口拒绝；
// --metric 只在 run 无实测值时补录；落库 CASE 不覆写已有实测 metric。
func TestExpNonFiniteAndOverrideGuard(t *testing.T) {
	st, _, root := newTestStore(t)
	sess, err := st.CreateExpSession(ExpCreated{Name: "guard", Metric: "latency", RepoDir: root})
	if err != nil {
		t.Fatal(err)
	}
	// AddExpRun 拒绝非有限主指标与附加指标。
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(v)}); err == nil {
			t.Fatalf("AddExpRun metric=%v 应拒绝", v)
		}
	}
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(1),
		Metrics: map[string]float64{"bad": math.Inf(1)}}); err == nil {
		t.Fatal("AddExpRun 附加指标 Inf 应拒绝")
	}
	// baseline=100（首个有指标 run）。
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(100)}); err != nil {
		t.Fatal(err)
	}
	// --metric 非有限值在任何状态下都拒绝。
	for _, v := range []float64{math.NaN(), math.Inf(-1), math.Inf(1)} {
		if _, err := st.PrepareExpLog(sess.ID, ExpStatusDiscard, expPtr(v)); err == nil ||
			!strings.Contains(err.Error(), "非有限值") {
			t.Fatalf("PrepareExpLog override=%v 应拒绝: %v", v, err)
		}
	}
	// run 无实测主指标 → --metric 补录可落库。
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID}); err != nil {
		t.Fatal(err)
	}
	dec, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, expPtr(90))
	if err != nil {
		t.Fatalf("无实测指标时应允许 --metric 补录: %v", err)
	}
	if err := st.ApplyExpLog(dec, ExpStatusKeep, "补录", "", ""); err != nil {
		t.Fatal(err)
	}
	runs, err := st.ExpRuns(sess.ID, 0)
	if err != nil || len(runs) != 2 || runs[1].Metric == nil || *runs[1].Metric != 90 {
		t.Fatalf("补录应写入 metric=90: %+v", runs)
	}
	sess, _ = st.GetExpSession(sess.ID)
	if sess.Best == nil || *sess.Best != 90 {
		t.Fatalf("补录 keep 后 best 应为 90: %v", ExpFormatValue(sess.Best))
	}
	// run 已有实测值 → --metric 拒绝（文案说明仅用于补录）。
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(95)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, expPtr(80)); err == nil ||
		!strings.Contains(err.Error(), "已有实测指标") ||
		!strings.Contains(err.Error(), "仅用于无 METRIC 行补录") {
		t.Fatalf("实测值不可被 --metric 覆写: %v", err)
	}
	// 落库 CASE 防线：伪造决策 metric 也不覆写既有实测值。
	if _, err := st.AddExpRun(ExpRunInput{SessionID: sess.ID, Metric: expPtr(80)}); err != nil {
		t.Fatal(err)
	}
	dec2, err := st.PrepareExpLog(sess.ID, ExpStatusKeep, nil)
	if err != nil {
		t.Fatalf("80 优于 best 90 应通过: %v", err)
	}
	dec2.Metric = expPtr(85) // 模拟旁路篡改：SQL 必须保留实测 80
	if err := st.ApplyExpLog(dec2, ExpStatusKeep, "不覆写", "", ""); err != nil {
		t.Fatal(err)
	}
	runs, err = st.ExpRuns(sess.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := runs[len(runs)-1]
	if last.Metric == nil || *last.Metric != 80 {
		t.Fatalf("落库不得覆写实测 metric（应保持 80）: %v", ExpFormatValue(last.Metric))
	}
	// 导出 HTML 不出现 NaN/Inf 字面量。
	page := RenderExpHTML(sess, runs)
	if strings.Contains(page, "NaN") || strings.Contains(page, "Inf") {
		t.Fatalf("导出 HTML 不应出现 NaN/Inf:\n%s", page)
	}
}

// TestExpRenderHTML 自包含 dashboard：会话/指标/折线/假设齐备、零 script、
// 空态可渲染。
func TestExpRenderHTML(t *testing.T) {
	sess := &ExpSession{Name: "web-loop", Metric: "latency", Unit: "ms",
		Direction: "lower", Baseline: expPtr(100), Best: expPtr(90)}
	runs := []ExpRun{
		{RunNo: 1, Status: ExpStatusKeep, Metric: expPtr(100), Desc: "起始",
			ASIJSON: `{"hypothesis":"cache 是热点"}`},
		{RunNo: 2, Status: ExpStatusDiscard, Metric: expPtr(95), Desc: "回退"},
	}
	page := RenderExpHTML(sess, runs)
	for _, want := range []string{"web-loop", "latency", "<svg", "baseline", "best",
		"run #1: 100", "cache 是热点", "已试方向"} {
		if !strings.Contains(page, want) {
			t.Fatalf("HTML 缺 %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "<script") {
		t.Fatal("dashboard 不应依赖 JS")
	}
	empty := RenderExpHTML(nil, nil)
	if !strings.Contains(empty, "暂无 run") {
		t.Fatalf("空态应可渲染: %s", empty)
	}
	if strings.Contains(empty, "%s") {
		t.Fatalf("空态不得残留格式占位符: %s", empty)
	}
	escaped := RenderExpHTML(&ExpSession{Name: "u", Metric: "m", Unit: `<ms>`}, nil)
	if !strings.Contains(escaped, "&lt;ms&gt;") || strings.Contains(escaped, "<ms>") {
		t.Fatalf("unit 应转义: %s", escaped)
	}
}
