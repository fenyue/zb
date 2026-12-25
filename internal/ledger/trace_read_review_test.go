package ledger

// 读层评审修复测试（2026-12-25 REQ-019）：旧库缺表可执行提示 / 零结果轮次锚点
// 事件与时间线 seq / 同步补录轮次 / 可点编号 / 中文文案 / 并集一致性 / 短号撞车。
// 假根零真实环境（newTestStore + t.TempDir；git 测试隔离配置与向上查找边界）。

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// newRawLedgerDB 建一个只含 v5 表结构的原始库（缺 test_runs/test_results）。
func newRawLedgerDB(t *testing.T, version string) (dbPath string) {
	t.Helper()
	dataDir, root := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath = DBPath(dataDir, root)
	raw, err := sql.Open("sqlite", dsnRW(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(v5DDL); err != nil {
		t.Fatalf("建 v5 夹具: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO meta(key,value) VALUES('schema_version',?),('project_root',?),('created_at','2026-12-01T00:00:00Z')`,
		version, CanonicalRoot(root)); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// 缺表错误文案按版本区分：旧版本给可执行升级指引；v6 缺表提示库损坏。
func TestTraceReadMissingTablesHint(t *testing.T) {
	oldDB := newRawLedgerDB(t, "5")
	if _, err := ReadTracePage(oldDB); err == nil {
		t.Fatal("v5 缺表库 ReadTracePage 应报错")
	} else {
		msg := err.Error()
		for _, want := range []string{"台账库还是旧版本（v5）", "zb trace run", "zb ledger list", "自动升级"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("旧版本缺表文案缺 %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, "库损坏") || strings.Contains(msg, "已损坏") {
			t.Fatalf("旧版本缺表不应说库损坏: %s", msg)
		}
	}
	brokenDB := newRawLedgerDB(t, "6")
	if _, err := ReadTracePage(brokenDB); err == nil {
		t.Fatal("v6 缺表库 ReadTracePage 应报错")
	} else {
		msg := err.Error()
		for _, want := range []string{"库结构不完整或已损坏", "zb doctor"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("v6 缺表文案缺 %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, "旧版本") {
			t.Fatalf("v6 缺表不应说旧版本: %s", msg)
		}
	}
}

// 零结果轮次落锚点事件：时间线有一条且 seq>0；锚点事件不单独成条、不算结果；
// before_seq 连续两页不重复。
func TestTraceAnchorEventZeroResultRun(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO test_runs(id,ts,"commit",scope,scope_id,trigger,total,pass,fail,skipped,duration_ms,fingerprint)
		VALUES('run:zero','2026-12-25T02:00:00.000000000Z','abc1234','full','','cli',0,0,0,0,10,'')`); err != nil {
		t.Fatal(err)
	}
	insertEventRaw(t, st, "2026-12-25T02:00:00.000000000Z", "test_run", "", "", "testrun:run:zero",
		`{"run_id":"run:zero","status":"","commit":"abc1234","total":0,"scope":"full","trigger":"cli"}`)
	// 一条普通事件（seq 比锚点小）用于分页验证
	insertEventRaw(t, st, "2026-12-25T01:00:00.000000000Z", "note", rid, rid, "note:anchor",
		`{"text":"早先备注"}`)

	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("runs=%d 期望 1（零结果轮次也展示）: %+v", len(page.Runs), page.Runs)
	}
	if page.Runs[0].Total != 0 || page.Runs[0].Round != 1 {
		t.Fatalf("零结果轮次字段不对: %+v", page.Runs[0])
	}
	if len(page.Results) != 0 {
		t.Fatalf("锚点事件不应产生结果行: %+v", page.Results)
	}

	all, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	runItems := 0
	for _, it := range all.Items {
		if it.Kind == "test_run" {
			runItems++
			if it.Seq <= 0 {
				t.Fatalf("零结果轮次时间线 seq 应 >0: %+v", it)
			}
			if it.Round != 1 || it.Text != "第 1 轮 0/0 通过（手动）" {
				t.Fatalf("零结果轮次时间线条目不对: %+v", it)
			}
		}
	}
	if runItems != 1 {
		t.Fatalf("时间线 test_run 条数=%d 期望 1（锚点不单独成条）: %+v", runItems, all.Items)
	}
	if len(all.Items) != 3 {
		t.Fatalf("时间线总条数=%d 期望 3（开项 + 1 note + 1 轮次）: %+v", len(all.Items), all.Items)
	}

	// 分页：limit=1 用 (ts, seq) 游标连续翻页，不重不漏且合计 3 条
	seen := map[int64]bool{}
	beforeTs, before := "", int64(0)
	for pageIdx := 0; pageIdx < 5; pageIdx++ {
		pg, err := ReadTraceTimeline(st.Path(), "", 1, before, beforeTs)
		if err != nil {
			t.Fatalf("ReadTraceTimeline 分页: %v", err)
		}
		if len(pg.Items) == 0 {
			if pg.More {
				t.Fatal("more=true 但下一页为空")
			}
			break
		}
		for _, it := range pg.Items {
			if seen[it.Seq] {
				t.Fatalf("分页重复 seq=%d", it.Seq)
			}
			seen[it.Seq] = true
		}
		beforeTs = pg.NextBeforeTs
		before = pg.NextBeforeSeq
		if !pg.More {
			break
		}
	}
	if len(seen) != 3 {
		t.Fatalf("分页合计 %d 条期望 3", len(seen))
	}
}

// 同步补录轮次：payload.run_id 非空但 test_runs 无行 → trigger=synced 中文
// 「同步补录」、scope 取 payload（缺省 legacy）、seq>0；与 stored/legacy 同库
// 时轮次编号连续不重复。
func TestTraceSyncedRunsAndMixedNumbering(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tc1, err := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	tc2, err := st.AddTest(rid, "用例二", "auto", "false", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	// 1) 历史推算轮次（无 run_id）
	insertLegacyRunEvent(t, st, "2026-12-25T00:00:00.000000000Z", tc1, "fff3333", TestStatusPass, 0)
	// 2) 本库落库轮次（test_runs 有行）
	if err := st.RecordTestRun(&TestRun{
		Ts: "2026-12-25T01:00:00.000000000Z", Commit: "aaa1111", Scope: RunScopeFull, Trigger: TriggerCLI,
		Total: 1, Pass: 1, Results: []TestResult{{TestID: tc1, Status: TestStatusPass}},
	}); err != nil {
		t.Fatal(err)
	}
	// 3) 同步补录轮次 1：两条逐用例事件（scope=only）
	insertEventRaw(t, st, "2026-12-25T02:00:00.000000000Z", "test_run", tc1, tc1, "testrun:run:sync1:tc1",
		`{"run_id":"run:sync1","status":"pass","rc":0,"commit":"ddd1111","output":"ok","duration_ms":7,"scope":"only"}`)
	insertEventRaw(t, st, "2026-12-25T02:00:01.000000000Z", "test_run", tc2, tc2, "testrun:run:sync1:tc2",
		`{"run_id":"run:sync1","status":"fail","rc":1,"commit":"ddd1111","output":"bad","duration_ms":9,"scope":"only"}`)
	// 4) 同步补录轮次 2：只有锚点事件（scope=full、total=3、无结果行）
	insertEventRaw(t, st, "2026-12-25T03:00:00.000000000Z", "test_run", "", "", "testrun:run:sync2",
		`{"run_id":"run:sync2","status":"","commit":"eee2222","total":3,"scope":"full","trigger":"verify"}`)

	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 4 {
		t.Fatalf("runs=%d 期望 4（legacy+stored+synced×2）: %+v", len(page.Runs), page.Runs)
	}
	for i, r := range page.Runs {
		if r.Round != i+1 {
			t.Fatalf("轮次编号不连续: 第 %d 个 Round=%d", i+1, r.Round)
		}
	}
	byID := map[string]TraceRunView{}
	for _, r := range page.Runs {
		byID[r.ID] = r
	}
	s1, ok := byID["synced:run:sync1"]
	if !ok {
		t.Fatalf("缺同步补录轮次 synced:run:sync1: %+v", page.Runs)
	}
	if s1.Trigger != "synced" || s1.TriggerLabel != "同步补录" || s1.Scope != "only" ||
		s1.Commit != "ddd1111" || s1.Total != 2 || s1.Pass != 1 || s1.Fail != 1 || !s1.Legacy {
		t.Fatalf("同步补录轮次 1 字段不对: %+v", s1)
	}
	s2, ok := byID["synced:run:sync2"]
	if !ok {
		t.Fatalf("缺同步补录轮次 synced:run:sync2: %+v", page.Runs)
	}
	if s2.Trigger != "synced" || s2.TriggerLabel != "同步补录" ||
		s2.Scope != "full" || s2.Total != 3 || s2.Pass != 0 || s2.Fail != 0 {
		t.Fatalf("同步补录轮次 2 字段不对: %+v", s2)
	}
	for _, r := range page.Runs {
		if r.Trigger == "legacy" && r.Scope != RunScopeLegacy {
			t.Fatalf("历史推算轮次范围应为 legacy: %+v", r)
		}
	}
	if len(page.Results) != 4 {
		t.Fatalf("results=%d 期望 4（legacy 1 + stored 1 + synced1 2）: %+v", len(page.Results), page.Results)
	}

	// 时间线：每轮恰一条且 seq>0（锚点不单独成条）
	tl, err := ReadTraceTimeline(st.Path(), "test_run", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	if len(tl.Items) != 4 {
		t.Fatalf("时间线 test_run 条数=%d 期望 4: %+v", len(tl.Items), tl.Items)
	}
	for _, it := range tl.Items {
		if it.Seq <= 0 {
			t.Fatalf("时间线轮次 seq 应 >0: %+v", it)
		}
	}
	// 同步补录轮次正文标签用中文
	found := false
	for _, it := range tl.Items {
		if strings.Contains(it.Text, "同步补录") {
			found = true
		}
	}
	if !found {
		t.Fatalf("时间线缺「同步补录」文案: %+v", tl.Items)
	}
}

// 可点编号：test/test_update 指向所属功能点；progress 只扫 slug/summary 里的
// REQ/BUG 记号（不用英文短名 item_id、不扫整个 payload）；进度状态显示中文。
func TestTraceEventItemIDsAndProgressText(t *testing.T) {
	c := &traceCore{
		testReq:       map[string]string{"TC-001": "REQ-001"},
		commitBySHA:   map[string]*commitInfo{},
		commitByShort: map[string]*commitInfo{},
		intakes:       map[int64]string{},
	}
	cases := []struct {
		name    string
		e       Event
		wantIDs []string
		wantTxt string
	}{
		{
			name:    "test 事件指向所属功能点",
			e:       Event{Kind: "test", ItemID: "TC-001", Payload: `{"title":"用例一"}`},
			wantIDs: []string{"REQ-001"},
			wantTxt: "新建用例 TC-001 用例一",
		},
		{
			name:    "test_update 事件指向所属功能点",
			e:       Event{Kind: "test_update", ItemID: "TC-001", Payload: `{"title":"用例一"}`},
			wantIDs: []string{"REQ-001"},
			wantTxt: "更新用例 TC-001",
		},
		{
			name:    "test 事件用例不存在时不把 TC 当功能点",
			e:       Event{Kind: "test", ItemID: "TC-999", Payload: `{"title":"孤儿用例"}`},
			wantIDs: []string{},
			wantTxt: "新建用例 TC-999 孤儿用例",
		},
		{
			name: "progress 只扫 slug/summary 记号",
			e: Event{Kind: "progress", ItemID: "task-x-slug", Payload: `{"slug":"task-x-slug","summary":"修 REQ-002 的问题",` +
				`"status":"done","commit":"","task":"task/REQ-009.md"}`},
			wantIDs: []string{"REQ-002"},
			wantTxt: "进度台账：task-x-slug 已交付",
		},
		{
			name:    "progress 无记号时不把短名当编号",
			e:       Event{Kind: "progress", ItemID: "task-x-slug", Payload: `{"slug":"task-x-slug","summary":"普通摘要","status":"doing"}`},
			wantIDs: []string{},
			wantTxt: "进度台账：task-x-slug 进行",
		},
		{
			name:    "progress blocked 中文",
			e:       Event{Kind: "progress", Payload: `{"slug":"s","status":"blocked"}`},
			wantIDs: []string{},
			wantTxt: "进度台账：s 受阻",
		},
		{
			name:    "progress claimed 中文",
			e:       Event{Kind: "progress", Payload: `{"slug":"s","status":"claimed"}`},
			wantIDs: []string{},
			wantTxt: "进度台账：s 未验证",
		},
	}
	for _, tc := range cases {
		label, text, ids, _, ok := c.eventText(tc.e)
		if !ok {
			t.Fatalf("%s: eventText ok=false", tc.name)
		}
		if text != tc.wantTxt {
			t.Fatalf("%s: text=%q 期望 %q（label=%q）", tc.name, text, tc.wantTxt, label)
		}
		if strings.Join(ids, ",") != strings.Join(tc.wantIDs, ",") {
			t.Fatalf("%s: itemIDs=%v 期望 %v", tc.name, ids, tc.wantIDs)
		}
	}
}

// 短号撞车：progress 引用第二个提交全号时按全号命中，不归到先登记的同短号提交。
func TestTraceProgressCommitShortCollision(t *testing.T) {
	sha1 := "aaaaaaa1111111111111111111111111111111111"
	sha2 := "aaaaaaa2222222222222222222222222222222222"
	ci1 := &commitInfo{SHA: sha1, Short: shortSHA(sha1), Items: []string{"REQ-001"}}
	ci2 := &commitInfo{SHA: sha2, Short: shortSHA(sha2), Items: []string{"BUG-002"}}
	if ci1.Short != ci2.Short {
		t.Fatalf("夹具短号应撞车: %q vs %q", ci1.Short, ci2.Short)
	}
	c := &traceCore{
		commitBySHA:   map[string]*commitInfo{sha1: ci1, sha2: ci2},
		commitByShort: map[string]*commitInfo{ci1.Short: ci1},
		testReq:       map[string]string{},
		intakes:       map[int64]string{},
	}
	_, _, ids, commit, ok := c.eventText(Event{Kind: "progress", Payload: `{"slug":"x","status":"done","commit":"` + sha2 + `"}`})
	if !ok || commit != ci1.Short {
		t.Fatalf("eventText(progress) ok=%v commit=%q", ok, commit)
	}
	if strings.Join(ids, ",") != "BUG-002" {
		t.Fatalf("短号撞车时 progress 归属错位: itemIDs=%v 期望 [BUG-002]", ids)
	}
}

// 并集后 commits 与 changes 同口径：快照 payload.items 是 git 标题记号子集时，
// 并集新增条目（BUG-001）的 changes 里也有该提交行。
func TestTraceUnionCommitChangesConsistent(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	const subject = "fix: REQ-001 BUG-001 REQ-003"
	sha := commitFilesTest(t, root, []string{"u.txt"}, subject, "2026-12-22T10:00:00Z")
	for i := 1; i <= 3; i++ {
		if _, err := st.AddReq(fmt.Sprintf("需求%d", i), "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AddBug("缺陷一", "P2", "测试", "todo", ""); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"sha":%q,"subject":%q,"commit_unix":1,"files":"u.txt","items":["REQ-003","REQ-001"]}`, sha, subject)
	insertEventRaw(t, st, "2026-12-22T10:00:00.000000000Z", "commit", "REQ-003", sha, "commit:"+sha, payload)

	detail, err := ReadTraceReqDetail(st.Path(), "BUG-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail(BUG-001): %v", err)
	}
	if len(detail.Commits) != 1 {
		t.Fatalf("BUG-001 commits=%d 期望 1（并集）: %+v", len(detail.Commits), detail.Commits)
	}
	commitRows := 0
	for _, ch := range detail.Changes {
		if ch.Kind == "commit" {
			commitRows++
			if !strings.Contains(ch.Text, sha[:7]) {
				t.Fatalf("BUG-001 commit 变化行缺短号: %+v", ch)
			}
		}
	}
	if commitRows != 1 {
		t.Fatalf("BUG-001 changes commit 行=%d 期望 1（与 commits 同口径）: %+v", commitRows, detail.Changes)
	}
}

// 各 kind 中文标签与文案逐一断言（时间线口径）。
func TestTraceKindLabelsAndTexts(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求甲", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tc, err := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTestRun(&TestRun{
		Ts: "2026-12-25T01:00:00.000000000Z", Commit: "abc1234", Scope: RunScopeFull, Trigger: TriggerCLI,
		Total: 1, Pass: 1, Results: []TestResult{{TestID: tc, Status: TestStatusPass}},
	}); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("d", 40)
	insertEventRaw(t, st, "2026-12-25T02:00:00.000000000Z", "status", rid, rid, "k:status", `{"from":"doing","to":"delivered"}`)
	insertEventRaw(t, st, "2026-12-25T02:01:00.000000000Z", "note", rid, rid, "k:note", `{"text":"备注内容"}`)
	insertEventRaw(t, st, "2026-12-25T02:02:00.000000000Z", "commit", rid, sha, "k:commit",
		fmt.Sprintf(`{"sha":%q,"subject":"feat: REQ-001 提交","items":["REQ-001"]}`, sha))
	insertEventRaw(t, st, "2026-12-25T02:03:00.000000000Z", "deploy", "", sha, "k:deploy",
		fmt.Sprintf(`{"sha":%q,"via":"exe","modified":true}`, sha))
	insertEventRaw(t, st, "2026-12-25T02:04:00.000000000Z", "test_update", tc, tc, "k:test_update", `{"title":"用例一"}`)
	insertEventRaw(t, st, "2026-12-25T02:05:00.000000000Z", "progress", "task-x", "", "k:progress",
		`{"slug":"task-x","status":"done","commit":"","summary":"完成 REQ-001"}`)
	insertEventRaw(t, st, "2026-12-25T02:06:00.000000000Z", "checkpoint", "", "head", "k:checkpoint",
		`{"v":1,"session_id":"s","narrative":"REQ-001 续接摘要"}`)
	insertEventRaw(t, st, "2026-12-25T02:07:00.000000000Z", "migrate", "", "", "k:migrate", `{}`)
	if _, err := st.db.Exec(`INSERT INTO trace_intakes(id,ts,session_id,prompt,status,req_id,reminded,updated_at)
		VALUES(1,'2026-12-25T02:08:00.000000000Z','s','用户说的一句话','converted','REQ-001',0,'2026-12-25T02:08:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	insertEventRaw(t, st, "2026-12-25T02:08:00.000000000Z", "intake", "", "1", "k:intake", `{"id":1}`)

	tl, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	type pair struct{ label, text string }
	got := map[string][]pair{}
	for _, it := range tl.Items {
		got[it.Kind] = append(got[it.Kind], pair{it.Label, it.Text})
	}
	want := map[string]pair{
		"item":        {"开项", "开项：需求甲"},
		"status":      {"状态流转", "进行 → 已交付"},
		"note":        {"备注", "备注：备注内容"},
		"commit":      {"提交", "提交 " + sha[:7] + " feat: REQ-001 提交"},
		"deploy":      {"部署", "部署：程序构建自 " + sha[:7] + "（含未提交改动）"},
		"test":        {"新建用例", "新建用例 TC-001 用例一"},
		"test_update": {"更新用例", "更新用例 TC-001"},
		"test_run":    {"测试轮次", "第 1 轮 1/1 通过（手动）"},
		"intake":      {"用户点", "用户点 #1 → REQ-001"},
		"progress":    {"进度台账", "进度台账：task-x 已交付"},
		"checkpoint":  {"续接点", "续接点：REQ-001 续接摘要"},
		"migrate":     {"台账迁移", "台账迁移"},
	}
	for kind, w := range want {
		list := got[kind]
		if len(list) == 0 {
			t.Fatalf("时间线缺 %s 事件: %+v", kind, tl.Items)
		}
		for _, p := range list {
			if p.label != w.label || p.text != w.text {
				t.Fatalf("%s 文案=%+v 期望 %+v", kind, p, w)
			}
		}
	}
}

// 无任何关联事件的轮次（seq==0）：轮次表照常有它，时间线不显示。
func TestTraceSeqZeroRunHiddenFromTimeline(t *testing.T) {
	st, _, _ := newTestStore(t)
	if _, err := st.db.Exec(`INSERT INTO test_runs(id,ts,"commit",scope,scope_id,trigger,total,pass,fail,skipped,duration_ms,fingerprint)
		VALUES('run:orphan','2026-12-25T02:00:00.000000000Z','abc1234','full','','cli',0,0,0,0,10,'')`); err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 1 || page.Runs[0].Round != 1 {
		t.Fatalf("轮次表应照常含无事件轮次: %+v", page.Runs)
	}
	tl, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	for _, it := range tl.Items {
		if it.Kind == "test_run" {
			t.Fatalf("seq==0 的轮次不应进时间线: %+v", it)
		}
	}
}

// 按项视图（最近变化/变化记录）跳过迁移与续接点噪音：只有这两类事件的项
// 最近变化为空、变化记录为空；有提交事件时取提交那条；时间线仍返回这两类。
func TestTracePerItemSkipsMigrateAndCheckpoint(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// 删掉开项事件，构造「只有迁移/续接点事件」的功能点
	if _, err := st.db.Exec(`DELETE FROM events WHERE kind='item' AND item_id=?`, rid); err != nil {
		t.Fatal(err)
	}
	insertEventRaw(t, st, "2026-12-25T01:00:00.000000000Z", "migrate", rid, rid, "mig:1", `{}`)
	insertEventRaw(t, st, "2026-12-25T01:01:00.000000000Z", "checkpoint", "", "head-1", "cp:1",
		`{"v":1,"session_id":"s","narrative":"REQ-001 续接摘要"}`)
	// 旧库可能出现的 compact 类型（续接点变体）也不应进按项视图
	insertEventRaw(t, st, "2026-12-25T01:02:00.000000000Z", "compact", rid, rid, "compact:1", `{"text":"REQ-001 compact"}`)

	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	row := findRow(t, page.Reqs, rid)
	if row.LastChange != nil {
		t.Fatalf("只有迁移/续接点时最近变化应为空: %+v", row.LastChange)
	}
	detail, err := ReadTraceReqDetail(st.Path(), rid)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if len(detail.Changes) != 0 {
		t.Fatalf("只有迁移/续接点时变化记录应为空: %+v", detail.Changes)
	}
	// 时间线仍返回迁移与续接点
	tl, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	kinds := map[string]bool{}
	for _, it := range tl.Items {
		kinds[it.Kind] = true
	}
	for _, want := range []string{"migrate", "checkpoint"} {
		if !kinds[want] {
			t.Fatalf("时间线缺 %s 事件: %+v", want, tl.Items)
		}
	}

	// 再加一条提交事件：最近变化取提交那条，变化记录只有提交（迁移/续接点仍被过滤）
	sha := strings.Repeat("e", 40)
	insertEventRaw(t, st, "2026-12-25T02:00:00.000000000Z", "commit", rid, sha, "commit:"+sha,
		fmt.Sprintf(`{"sha":%q,"subject":"feat: REQ-001 提交","commit_unix":%d,"files":"a.go","items":["REQ-001"]}`,
			sha, time.Date(2026, 12, 25, 2, 0, 0, 0, time.UTC).Unix()))
	page2, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage 二次: %v", err)
	}
	row2 := findRow(t, page2.Reqs, rid)
	if row2.LastChange == nil || row2.LastChange.Kind != "commit" || !strings.Contains(row2.LastChange.Text, sha[:7]) {
		t.Fatalf("最近变化应落到提交: %+v", row2.LastChange)
	}
	detail2, err := ReadTraceReqDetail(st.Path(), rid)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail 二次: %v", err)
	}
	if len(detail2.Changes) != 1 || detail2.Changes[0].Kind != "commit" {
		t.Fatalf("变化记录应只有提交行: %+v", detail2.Changes)
	}
}
