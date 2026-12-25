package httpapi

// 进度台账三个新只读端点测试（2026-12-25 REQ-019）：字段契约、全记号提交
// 关联、变化记录倒序、时间线筛选分页、坏库 200+error。假根零真实环境。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
	"zb/internal/store"
)

type traceSeed struct {
	ts   *httptest.Server
	id   string
	sha1 string // 双记号提交（REQ-001 + REQ-002）
	sha2 string // 单记号提交（REQ-001）
	sha3 string // 旧事件（无 items，subject 含 REQ-002）
}

// isolateTraceGitEnv 测试隔离 git 环境：不继承真实用户/系统 git 配置，且
// GIT_CEILING_DIRECTORIES 指向 root 上一级（防 git -C 向上找到宿主仓库）。
// 用 t.Setenv 的测试不能 t.Parallel。
func isolateTraceGitEnv(t *testing.T, root string) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
}

// seedTraceAPI 假根台账：2 功能点 / 2 用例 / 3 提交 / 1 轮测试 / 1 次状态流转。
func seedTraceAPI(t *testing.T) traceSeed {
	t.Helper()
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	isolateTraceGitEnv(t, root)
	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddReq("需求甲", "用户", "doing", "交付物甲", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddReq("需求乙", "用户", "todo", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddTest("REQ-001", "用例一", "auto", "true", "rc=0"); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddTest("REQ-001", "用例二", "auto", "false", "rc=0"); err != nil {
		t.Fatal(err)
	}
	// REQ-002 下挂一条从未执行的用例（last_round 应为 0）
	if _, err := lst.AddTest("REQ-002", "用例三", "manual", "", "rc=0"); err != nil {
		t.Fatal(err)
	}
	sha1 := "1111111111111111111111111111111111111111"
	sha2 := "2222222222222222222222222222222222222222"
	sha3 := "3333333333333333333333333333333333333333"
	if err := lst.RecordCommit(sha1, 1700000000, "feat: 双记号 REQ-001 REQ-002", "sess", []string{"a.go", "b.go"}); err != nil {
		t.Fatal(err)
	}
	if err := lst.RecordCommit(sha2, 1700000001, "fix: REQ-001 单记号", "sess", []string{"c.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := lst.Update("REQ-001", ledger.UpdateField{Status: "delivered", HasStatus: true}, "sess"); err != nil {
		t.Fatal(err)
	}
	if err := lst.RecordTestRun(&ledger.TestRun{
		Commit: sha2, Scope: ledger.RunScopeFull, Trigger: ledger.TriggerDeploy,
		Total: 2, Pass: 1, Fail: 1, DurationMs: 120,
		Results: []ledger.TestResult{
			{TestID: "TC-001", Status: ledger.TestStatusPass, RC: 0, DurationMs: 50, Output: "ok"},
			{TestID: "TC-002", Status: ledger.TestStatusFail, RC: 1, DurationMs: 70, Output: "bad"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// 旧提交事件（payload 无 items）→ 读层按 subject 重解析；无快照 → -1/-1/""
	payload := `{"sha":"` + sha3 + `","subject":"old: REQ-002 旧事件","commit_unix":1,"files":""}`
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(ledger.DBPath(dataDir, root)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES(?,?,?,?,?,?,?,?)`, "2026-12-25T00:00:00.000000000Z", "commit", "REQ-002", "", "hook", sha3,
		"commit:"+sha3, payload); err != nil {
		t.Fatal(err)
	}
	rawDB.Close()
	badID := "badbadbadbad"
	if err := os.WriteFile(filepath.Join(ledger.Dir(dataDir), badID+".db"), []byte("junk-not-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	return traceSeed{ts: ts, id: ledger.ProjectID(root), sha1: sha1, sha2: sha2, sha3: sha3}
}

func TestTracePageEndpoint(t *testing.T) {
	seed := seedTraceAPI(t)
	resp, err := http.Get(seed.ts.URL + "/api/ledger/projects/" + seed.id + "/trace")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var raw map[string]json.RawMessage
	body, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"id", "root", "schema_version", "reqs", "bugs", "runs", "results", "tests", "kinds", "gate", "counts", "error"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("顶层缺键 %q", k)
		}
	}
	var page ledger.TracePage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if page.ID != seed.id || page.SchemaVersion != "6" || page.Error != "" || page.Root == "" {
		t.Fatalf("顶层字段不对: id=%s schema=%s err=%q root=%q", page.ID, page.SchemaVersion, page.Error, page.Root)
	}
	if len(page.Reqs) != 2 || len(page.Bugs) != 0 {
		t.Fatalf("reqs=%d bugs=%d", len(page.Reqs), len(page.Bugs))
	}
	var r1, r2 *ledger.TraceReqRow
	for i := range page.Reqs {
		if page.Reqs[i].ID == "REQ-001" {
			r1 = &page.Reqs[i]
		}
		if page.Reqs[i].ID == "REQ-002" {
			r2 = &page.Reqs[i]
		}
	}
	if r1 == nil || r2 == nil {
		t.Fatalf("缺功能点: %+v", page.Reqs)
	}
	// 双记号提交让两个功能点 commit_count 都 +1（REQ-001: sha1+sha2=2；REQ-002: sha1+sha3=2）
	if r1.CommitCount != 2 || r2.CommitCount != 2 {
		t.Fatalf("commit_count REQ-001=%d REQ-002=%d 期望 2/2", r1.CommitCount, r2.CommitCount)
	}
	if r1.StatusLabel != "已交付" || r1.Tests.Total != 2 || r1.Tests.Auto != 2 ||
		r1.Tests.Pass != 1 || r1.Tests.Fail != 1 || r1.Tests.Pending != 0 || r1.Tests.LastRun == "" {
		t.Fatalf("REQ-001 行不对: %+v tests=%+v", r1, r1.Tests)
	}
	if r1.LastCommit == nil || r1.LastCommit.SHA != seed.sha2 || r1.LastCommit.Short != seed.sha2[:7] {
		t.Fatalf("REQ-001 last_commit 不对: %+v", r1.LastCommit)
	}
	if r1.Deliverable != "交付物甲" || r1.Source != "用户" {
		t.Fatalf("REQ-001 deliverable/source 不对: %+v", r1)
	}
	// 最近变化跳过 test_run：seed 中最后一条非测试变化是状态流转
	if r1.LastChange == nil || r1.LastChange.Kind != "status" || r1.LastChange.Text != "进行 → 已交付" {
		t.Fatalf("REQ-001 last_change 不对: %+v", r1.LastChange)
	}
	if len(page.Runs) != 1 {
		t.Fatalf("runs=%d 期望 1", len(page.Runs))
	}
	run := page.Runs[0]
	if run.Round != 1 || run.Trigger != "deploy" || run.TriggerLabel != "部署前" || run.Legacy ||
		run.Commit != seed.sha2 || run.Total != 2 || run.Pass != 1 || run.Fail != 1 || run.DurationMs != 120 {
		t.Fatalf("run 不对: %+v", run)
	}
	if len(page.Results) != 2 || page.Results[0].Round != 1 || page.Results[0].ReqID != "REQ-001" {
		t.Fatalf("results 不对: %+v", page.Results)
	}
	if len(page.Tests) != 3 || page.Tests[0].ID != "TC-001" {
		t.Fatalf("tests 不对: %+v", page.Tests)
	}
	// 新字段：已执行用例 last_round=1 且带 cmd/expect；从未执行用例 last_round=0
	tc1, tc3 := page.Tests[0], page.Tests[2]
	if tc1.Cmd != "true" || tc1.Expect != "rc=0" || tc1.LastRound != 1 {
		t.Fatalf("TC-001 新字段不对: %+v", tc1)
	}
	if tc3.ID != "TC-003" || tc3.LastRound != 0 {
		t.Fatalf("TC-003 从未执行 last_round 应为 0: %+v", tc3)
	}
	if page.Counts.Reqs != 2 || page.Counts.Bugs != 0 || page.Counts.Tests != 3 ||
		page.Counts.Commits != 3 || page.Counts.Rounds != 1 || page.Counts.IntakesOpen != 0 {
		t.Fatalf("counts 不对: %+v", page.Counts)
	}
	if page.Gate != nil {
		t.Fatalf("无 gate 时应为 null: %+v", page.Gate)
	}
	kindCount := map[string]int{}
	for _, k := range page.Kinds {
		kindCount[k.Kind] = k.Count
	}
	if kindCount["commit"] != 3 || kindCount["test_run"] != 1 || kindCount["item"] != 2 || kindCount["test"] != 3 {
		t.Fatalf("kinds 计数不对: %+v", page.Kinds)
	}

	// 坏库：200 + 非空 error + 顶层键齐全的空值
	resp2, err := http.Get(seed.ts.URL + "/api/ledger/projects/badbadbadbad/trace")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("坏库 status=%d 期望 200", resp2.StatusCode)
	}
	var rawBad map[string]json.RawMessage
	badBody, _ := io.ReadAll(resp2.Body)
	if err := json.Unmarshal(badBody, &rawBad); err != nil {
		t.Fatalf("decode bad: %v", err)
	}
	for _, k := range []string{"id", "root", "schema_version", "reqs", "bugs", "runs", "results", "tests", "kinds", "gate", "counts", "error"} {
		if _, ok := rawBad[k]; !ok {
			t.Fatalf("坏库响应缺顶层键 %q", k)
		}
	}
	var badPage ledger.TracePage
	if err := json.Unmarshal(badBody, &badPage); err != nil {
		t.Fatal(err)
	}
	if badPage.Error == "" {
		t.Fatal("坏库应带非空 error")
	}
	if badPage.Reqs == nil || badPage.Runs == nil || badPage.Results == nil || badPage.Tests == nil || badPage.Kinds == nil {
		t.Fatalf("坏库空值应为空数组非 null: %s", string(badBody))
	}
}

func TestTraceReqDetailEndpoint(t *testing.T) {
	seed := seedTraceAPI(t)
	resp, err := http.Get(seed.ts.URL + "/api/ledger/projects/" + seed.id + "/trace/reqs/REQ-001")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var d ledger.TraceReqDetail
	if err := jsonDecode(resp.Body, &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d.Error != "" || d.Req == nil || d.Req.ID != "REQ-001" {
		t.Fatalf("req 不对: err=%q req=%+v", d.Error, d.Req)
	}
	if len(d.Tests) != 2 || d.Tests[0].Cmd == "" || d.Tests[0].Expect == "" {
		t.Fatalf("tests 应带 cmd/expect: %+v", d.Tests)
	}
	if len(d.Commits) != 2 {
		t.Fatalf("commits=%d 期望 2（REQ-001 关联 sha1+sha2）", len(d.Commits))
	}
	// 时间倒序：sha2 在前
	if d.Commits[0].SHA != seed.sha2 {
		t.Fatalf("commits 非时间倒序: %+v", d.Commits)
	}
	if strings.Join(d.Commits[0].Files, ",") != "c.go" {
		t.Fatalf("sha2 files=%v", d.Commits[0].Files)
	}
	if d.Commits[0].TestsTotal != 2 || d.Commits[0].TestsPass != 0 || d.Commits[0].StatusAt != "doing" {
		t.Fatalf("sha2 快照字段不对: %+v", d.Commits[0])
	}
	if strings.Join(d.Commits[1].Files, ",") != "a.go,b.go" {
		t.Fatalf("sha1 files=%v", d.Commits[1].Files)
	}

	// changes：时间倒序 + 每轮一条 test_run + 各类型中文描述
	if len(d.Changes) == 0 {
		t.Fatal("changes 为空")
	}
	for i := 1; i < len(d.Changes); i++ {
		if d.Changes[i-1].Ts < d.Changes[i].Ts {
			t.Fatalf("changes 非时间倒序: %s < %s", d.Changes[i-1].Ts, d.Changes[i].Ts)
		}
	}
	runChanges := 0
	var texts []string
	for _, ch := range d.Changes {
		texts = append(texts, ch.Kind+"|"+ch.Text)
		if ch.Kind == "test_run" {
			runChanges++
			if ch.Text != "第 1 轮 1/2 通过（部署前）" || ch.Round != 1 || ch.Label != "测试轮次" {
				t.Fatalf("test_run 变化不对: %+v", ch)
			}
		}
	}
	if runChanges != 1 {
		t.Fatalf("每轮应只有一条 test_run 记录，实得 %d: %v", runChanges, texts)
	}
	allText := strings.Join(texts, "\n")
	for _, want := range []string{
		"item|开项：需求甲",
		"status|进行 → 已交付",
		"test|新建用例 TC-001 用例一",
		"commit|提交 " + seed.sha2[:7] + " fix: REQ-001 单记号",
	} {
		if !strings.Contains(allText, want) {
			t.Fatalf("changes 缺 %q:\n%s", want, allText)
		}
	}
	// 旧事件提交（subject 含 REQ-002）不挂在 REQ-001 下
	if strings.Contains(allText, seed.sha3[:7]) {
		t.Fatalf("REQ-002 的旧提交误挂到 REQ-001:\n%s", allText)
	}

	// rounds：执行过该功能点用例的轮次（时间升序，带逐用例结果与输出）
	if len(d.Rounds) != 1 {
		t.Fatalf("rounds=%d 期望 1", len(d.Rounds))
	}
	rd := d.Rounds[0]
	if rd.Round != 1 || rd.Trigger != "deploy" || rd.TriggerLabel != "部署前" || len(rd.Results) != 2 {
		t.Fatalf("round 不对: %+v", rd)
	}
	if rd.Results[0].Output != "ok" || rd.Results[1].Output != "bad" || rd.Results[1].RC != 1 {
		t.Fatalf("round results 不对: %+v", rd.Results)
	}

	// 未知 REQ：200 + error + 空数组
	resp2, err := http.Get(seed.ts.URL + "/api/ledger/projects/" + seed.id + "/trace/reqs/REQ-999")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("未知 REQ status=%d 期望 200", resp2.StatusCode)
	}
	var d2 ledger.TraceReqDetail
	if err := jsonDecode(resp2.Body, &d2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d2.Error, "REQ-999 不存在") {
		t.Fatalf("未知 REQ error=%q", d2.Error)
	}
	if d2.Tests == nil || d2.Commits == nil || d2.Changes == nil || d2.Rounds == nil {
		t.Fatalf("未知 REQ 空值应为空数组: %+v", d2)
	}
	if len(d2.Tests)+len(d2.Commits)+len(d2.Changes)+len(d2.Rounds) != 0 {
		t.Fatalf("未知 REQ 应全空: %+v", d2)
	}

	// 坏库：200 + error + 顶层键
	resp3, err := http.Get(seed.ts.URL + "/api/ledger/projects/badbadbadbad/trace/reqs/REQ-001")
	if err != nil {
		t.Fatal(err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Fatalf("坏库 detail status=%d 期望 200", resp3.StatusCode)
	}
	var raw map[string]json.RawMessage
	body, _ := io.ReadAll(resp3.Body)
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"req", "tests", "commits", "changes", "rounds", "error"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("坏库 detail 缺顶层键 %q", k)
		}
	}
	var d3 ledger.TraceReqDetail
	if err := json.Unmarshal(body, &d3); err != nil {
		t.Fatal(err)
	}
	if d3.Error == "" {
		t.Fatal("坏库 detail 应带非空 error")
	}
}

func TestTraceTimelineEndpoint(t *testing.T) {
	seed := seedTraceAPI(t)
	base := seed.ts.URL + "/api/ledger/projects/" + seed.id + "/trace/timeline"
	get := func(url string) ledger.TraceTimelinePage {
		t.Helper()
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		var p ledger.TraceTimelinePage
		if err := jsonDecode(resp.Body, &p); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return p
	}
	all := get(base)
	if all.Error != "" {
		t.Fatalf("error=%q", all.Error)
	}
	// 10 条：item2+test3+commit3+status1+test_run1（2 条逐用例 test_run 折叠为 1 条）
	if len(all.Items) != 10 {
		t.Fatalf("items=%d 期望 10: %+v", len(all.Items), all.Items)
	}
	// 排序按 (ts DESC, seq DESC)：ts 用 RFC3339Nano 解析后比较；同秒按 seq 倒序
	parseTs := func(s string) time.Time {
		t.Helper()
		v, perr := time.Parse(time.RFC3339Nano, s)
		if perr != nil {
			t.Fatalf("时间线 ts 非法 %q: %v", s, perr)
		}
		return v
	}
	for i := 1; i < len(all.Items); i++ {
		prev, cur := all.Items[i-1], all.Items[i]
		pt, ct := parseTs(prev.Ts), parseTs(cur.Ts)
		if pt.Before(ct) {
			t.Fatalf("时间线未按时间倒序: %s(%s) < %s(%s)", prev.Ts, prev.Kind, cur.Ts, cur.Kind)
		}
		if pt.Equal(ct) && prev.Seq <= cur.Seq {
			t.Fatalf("同秒未按 seq 倒序: %d <= %d", prev.Seq, cur.Seq)
		}
	}
	runItems := 0
	for _, it := range all.Items {
		if it.Kind == "test_run" {
			runItems++
			if it.Round != 1 || it.Text != "第 1 轮 1/2 通过（部署前）" || it.Label != "测试轮次" {
				t.Fatalf("test_run 时间线条目不对: %+v", it)
			}
		}
		if it.Kind == "commit" && len(it.ItemIDs) == 0 {
			t.Fatalf("commit 条目缺 item_ids: %+v", it)
		}
	}
	if runItems != 1 {
		t.Fatalf("时间线每轮应只有一条 test_run，实得 %d", runItems)
	}
	// kinds 过滤
	if got := get(base + "?kinds=commit"); len(got.Items) != 3 {
		t.Fatalf("kinds=commit items=%d 期望 3", len(got.Items))
	} else {
		for _, it := range got.Items {
			if it.Kind != "commit" {
				t.Fatalf("kinds=commit 混入 %s", it.Kind)
			}
		}
	}
	if got := get(base + "?kinds=commit,status"); len(got.Items) != 4 {
		t.Fatalf("kinds=commit,status items=%d 期望 4", len(got.Items))
	}
	if got := get(base + "?kinds=bogus"); len(got.Items) != 10 {
		t.Fatalf("非法 kinds 应按全部: items=%d", len(got.Items))
	}
	if got := get(base + "?kinds="); len(got.Items) != 10 {
		t.Fatalf("空 kinds 应按全部: items=%d", len(got.Items))
	}
	// limit / (before_ts, before_seq) 游标分页：next_before_ts/seq 翻页不重不漏
	first := get(base + "?limit=2")
	if len(first.Items) != 2 || !first.More {
		t.Fatalf("首页 limit=2 不对: len=%d more=%v", len(first.Items), first.More)
	}
	last := first.Items[len(first.Items)-1]
	if first.NextBeforeTs != last.Ts || first.NextBeforeSeq != last.Seq {
		t.Fatalf("next_before 游标应为本页最后一条: %q/%d vs %+v", first.NextBeforeTs, first.NextBeforeSeq, last)
	}
	seen := map[int64]bool{}
	for _, it := range first.Items {
		seen[it.Seq] = true
	}
	cursorTs, cursorSeq := first.NextBeforeTs, first.NextBeforeSeq
	pages := 1
	more := first.More
	for more {
		next := get(fmt.Sprintf("%s?limit=2&before_ts=%s&before_seq=%d", base, cursorTs, cursorSeq))
		if len(next.Items) == 0 {
			t.Fatalf("more=true 但下一页为空")
		}
		ct := parseTs(cursorTs)
		for _, it := range next.Items {
			itTs := parseTs(it.Ts)
			if itTs.After(ct) || (itTs.Equal(ct) && it.Seq >= cursorSeq) {
				t.Fatalf("游标未严格小于: item=(%s,%d) cursor=(%s,%d)", it.Ts, it.Seq, cursorTs, cursorSeq)
			}
			if seen[it.Seq] {
				t.Fatalf("分页重复 seq=%d", it.Seq)
			}
			seen[it.Seq] = true
		}
		nextLast := next.Items[len(next.Items)-1]
		cursorTs, cursorSeq = next.NextBeforeTs, next.NextBeforeSeq
		if cursorTs != nextLast.Ts || cursorSeq != nextLast.Seq {
			t.Fatalf("下一页 next_before 游标不对: %q/%d vs %+v", cursorTs, cursorSeq, nextLast)
		}
		more = next.More
		pages++
		if pages > 20 {
			t.Fatal("分页未收敛")
		}
	}
	if len(seen) != 10 {
		t.Fatalf("分页合计 %d 条期望 10", len(seen))
	}
	// 非法 before_ts 忽略（回落首页）；只给 before_seq 保持旧语义
	if got := get(base + "?before_ts=not-a-time"); len(got.Items) != 10 {
		t.Fatalf("非法 before_ts 应回落首页: %d 条", len(got.Items))
	}
	// 只给 before_seq 保持旧语义：seq < 2 → 只剩 seq=1 的开项事件（仍按时间排序）
	if got := get(base + "?before_seq=2"); len(got.Items) != 1 || got.Items[0].Seq != 1 {
		t.Fatalf("只给 before_seq 旧语义不对: %+v", got.Items)
	}
	// limit 上限夹紧
	if got := get(base + "?limit=999"); len(got.Items) != 10 || got.More {
		t.Fatalf("limit=999 应夹紧到 200: len=%d more=%v", len(got.Items), got.More)
	}
	// 坏库：200 + error + 空数组
	resp, err := http.Get(seed.ts.URL + "/api/ledger/projects/badbadbadbad/trace/timeline")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("坏库 timeline status=%d 期望 200", resp.StatusCode)
	}
	var bad ledger.TraceTimelinePage
	if err := jsonDecode(resp.Body, &bad); err != nil {
		t.Fatal(err)
	}
	if bad.Error == "" || bad.Items == nil || len(bad.Items) != 0 {
		t.Fatalf("坏库 timeline 不对: %+v", bad)
	}
}

// v5TraceDDL 旧版本（v5）库结构夹具：缺 test_runs/test_results。表结构须与真实
// v5 库一致（含 trace_intakes——页面升级后会读它；夹具缺表会让升级后的页面读
// 报 no such table，那是夹具失真不是产品缺陷）。
const v5TraceDDL = `
CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE reqs (id TEXT PRIMARY KEY, title TEXT NOT NULL, source TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'todo', deliverable TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE bugs (id TEXT PRIMARY KEY, title TEXT NOT NULL, severity TEXT NOT NULL DEFAULT 'P2',
  found TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'todo',
  detail TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE events (seq INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL, kind TEXT NOT NULL,
  item_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', source TEXT NOT NULL,
  ref TEXT NOT NULL DEFAULT '', dedup_key TEXT NOT NULL, payload TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX idx_events_dedup ON events(dedup_key);
CREATE TABLE testcases (id TEXT PRIMARY KEY, req_id TEXT NOT NULL, title TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'auto', cmd TEXT NOT NULL DEFAULT '', expect TEXT NOT NULL DEFAULT 'rc=0',
  status TEXT NOT NULL DEFAULT 'pending', last_run TEXT NOT NULL DEFAULT '',
  last_commit TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE trace_intakes (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  ts         TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '',
  prompt     TEXT NOT NULL,
  status     TEXT NOT NULL DEFAULT 'open',
  req_id     TEXT NOT NULL DEFAULT '',
  reminded   INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);
CREATE INDEX idx_trace_intakes_status ON trace_intakes(status, id);
`

// seedV5TraceDB 在 dataDir 下建一个 v5 旧版本台账库夹具（缺 v6 新表），
// 返回项目 id 与库路径。
func seedV5TraceDB(t *testing.T, dataDir string) (string, string) {
	t.Helper()
	root := t.TempDir()
	isolateTraceGitEnv(t, root)
	id := ledger.ProjectID(root)
	if err := os.MkdirAll(ledger.Dir(dataDir), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(ledger.Dir(dataDir), id+".db")
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(v5TraceDDL); err != nil {
		t.Fatalf("建 v5 夹具: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO meta(key,value) VALUES('schema_version','5'),('project_root',?),('created_at','2026-12-01T00:00:00Z')`,
		ledger.CanonicalRoot(root)); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	return id, dbPath
}

// traceSchemaVersion 读台账库里的 schema_version（测试核对用）。
func traceSchemaVersion(t *testing.T, dbPath string) string {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var ver string
	if err := raw.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver); err != nil {
		t.Fatalf("读 schema_version: %v", err)
	}
	return ver
}

// 旧版本库（v5，缺 v6 新表）请求 /trace：
//   - 库可写：页面请求顺带把它升级到 v6（懒触发补记走「打开即升级」），正常返回无 error；
//   - 库只读（升级失败）：200 + 可执行升级提示，空值为空数组非 null。
func TestTraceOldVersionHint(t *testing.T) {
	t.Run("可写则页面请求自动升级", func(t *testing.T) {
		dataDir := t.TempDir()
		s, err := store.Open(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		id, dbPath := seedV5TraceDB(t, dataDir)
		ts := httptest.NewServer(newTestAPI(t, s).Handler())
		t.Cleanup(ts.Close)

		resp, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("旧版本库 status=%d 期望 200", resp.StatusCode)
		}
		var page ledger.TracePage
		if err := jsonDecode(resp.Body, &page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if page.Error != "" {
			t.Fatalf("可写的旧版本库应被页面请求自动升级、不报错，得 error=%q", page.Error)
		}
		if page.Runs == nil || page.Tests == nil {
			t.Fatalf("升级后空值应为空数组非 null: %+v", page)
		}
		if ver := traceSchemaVersion(t, dbPath); ver != "6" {
			t.Fatalf("页面请求后 schema_version=%s 期望 6", ver)
		}
	})
	t.Run("只读则给升级提示", func(t *testing.T) {
		dataDir := t.TempDir()
		s, err := store.Open(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		id, dbPath := seedV5TraceDB(t, dataDir)
		if err := os.Chmod(dbPath, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dbPath, 0o644) })
		ts := httptest.NewServer(newTestAPI(t, s).Handler())
		t.Cleanup(ts.Close)

		resp, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("只读旧版本库 status=%d 期望 200", resp.StatusCode)
		}
		var page ledger.TracePage
		if err := jsonDecode(resp.Body, &page); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, want := range []string{"台账库还是旧版本（v5）", "zb trace run", "zb ledger list", "自动升级"} {
			if !strings.Contains(page.Error, want) {
				t.Fatalf("旧版本提示缺 %q: %q", want, page.Error)
			}
		}
		if page.Reqs == nil || page.Runs == nil {
			t.Fatalf("旧版本空值应为空数组非 null: %+v", page)
		}
	})
}

// 时间线 limit 上限与边界（≥205 条事件，避免在 9 条库上恒真）：
// limit=999/201 夹紧到 200 且 more=true；limit=1 返回 1；limit=0/负数回落 100；
// before_seq 不存在/负数；kinds 合法+非法混合只按合法过滤。
func TestTraceTimelineLimitCap(t *testing.T) {
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	isolateTraceGitEnv(t, root)
	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	rid, err := lst.AddReq("需求甲", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	dbPath := lst.Path()
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 210; i++ {
		ts := fmt.Sprintf("2026-12-25T%02d:%02d:00.000000000Z", i/60, i%60)
		if _, err := tx.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
			VALUES(?,?,?,?,?,?,?,?)`, ts, "note", rid, "", "cli", rid, fmt.Sprintf("bulk:note:%d", i), `{"text":"批量备注"}`); err != nil {
			t.Fatalf("写第 %d 条 note: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	base := ts.URL + "/api/ledger/projects/" + ledger.ProjectID(root) + "/trace/timeline"
	get := func(url string) ledger.TraceTimelinePage {
		t.Helper()
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d url=%s", resp.StatusCode, url)
		}
		var p ledger.TraceTimelinePage
		if err := jsonDecode(resp.Body, &p); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return p
	}
	// 211 条（210 note + 1 开项）：缺省 limit=100
	if got := get(base); len(got.Items) != 100 || !got.More {
		t.Fatalf("缺省 limit: len=%d more=%v 期望 100/true", len(got.Items), got.More)
	}
	if got := get(base + "?limit=999"); len(got.Items) != 200 || !got.More {
		t.Fatalf("limit=999 应夹紧到 200: len=%d more=%v", len(got.Items), got.More)
	}
	if got := get(base + "?limit=201"); len(got.Items) != 200 || !got.More {
		t.Fatalf("limit=201 应夹紧到 200: len=%d more=%v", len(got.Items), got.More)
	}
	if got := get(base + "?limit=1"); len(got.Items) != 1 || !got.More {
		t.Fatalf("limit=1: len=%d more=%v", len(got.Items), got.More)
	}
	if got := get(base + "?limit=0"); len(got.Items) != 100 || !got.More {
		t.Fatalf("limit=0 应回落 100: len=%d more=%v", len(got.Items), got.More)
	}
	if got := get(base + "?limit=-5"); len(got.Items) != 100 || !got.More {
		t.Fatalf("limit=-5 应回落 100: len=%d more=%v", len(got.Items), got.More)
	}
	// before_seq 指向不存在的（超大）seq：全部满足 < before_seq → 仍按 limit 截断
	if got := get(base + "?before_seq=999999&limit=999"); len(got.Items) != 200 || !got.More {
		t.Fatalf("before_seq=999999: len=%d more=%v", len(got.Items), got.More)
	}
	// before_seq 负数被忽略（按无 before_seq 处理）
	if got := get(base + "?before_seq=-3"); len(got.Items) != 100 || !got.More {
		t.Fatalf("before_seq=-3: len=%d more=%v", len(got.Items), got.More)
	}
	// kinds 合法+非法混合：非法值忽略，只按合法过滤
	got := get(base + "?kinds=note,bogus&limit=999")
	if len(got.Items) != 200 || !got.More {
		t.Fatalf("kinds=note,bogus: len=%d more=%v", len(got.Items), got.More)
	}
	for _, it := range got.Items {
		if it.Kind != "note" {
			t.Fatalf("kinds=note,bogus 混入 %s", it.Kind)
		}
	}
	// kinds 全非法：按全部处理
	if got := get(base + "?kinds=bogus,xx&limit=999"); len(got.Items) != 200 || !got.More {
		t.Fatalf("kinds 全非法应按全部: len=%d more=%v", len(got.Items), got.More)
	}
}

// 接口二：BUG 编号可查；REQ 存在但零用例零轮次。
func TestTraceReqDetailBugAndEmptyReq(t *testing.T) {
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	isolateTraceGitEnv(t, root)
	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	bugID, err := lst.AddBug("缺陷甲", "P2", "测试", "todo", "")
	if err != nil {
		t.Fatal(err)
	}
	reqID, err := lst.AddReq("零用例需求", "用户", "todo", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	base := ts.URL + "/api/ledger/projects/" + ledger.ProjectID(root) + "/trace/reqs/"
	for _, id := range []string{bugID, reqID} {
		resp, err := http.Get(base + id)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			t.Fatalf("%s status=%d 期望 200", id, resp.StatusCode)
		}
		var d ledger.TraceReqDetail
		if err := jsonDecode(resp.Body, &d); err != nil {
			resp.Body.Close()
			t.Fatalf("decode %s: %v", id, err)
		}
		resp.Body.Close()
		if d.Error != "" || d.Req == nil || d.Req.ID != id {
			t.Fatalf("%s 详情不对: err=%q req=%+v", id, d.Error, d.Req)
		}
		if len(d.Tests) != 0 || len(d.Rounds) != 0 {
			t.Fatalf("%s 应零用例零轮次: tests=%+v rounds=%+v", id, d.Tests, d.Rounds)
		}
		if d.Tests == nil || d.Rounds == nil || d.Commits == nil || d.Changes == nil {
			t.Fatalf("%s 空值应为空数组非 null: %+v", id, d)
		}
		hasItem := false
		for _, ch := range d.Changes {
			if ch.Kind == "item" {
				hasItem = true
			}
		}
		if !hasItem {
			t.Fatalf("%s 变化记录缺开项行: %+v", id, d.Changes)
		}
	}
}
