package httpapi

// 提交事件补记的 HTTP 读面测试（2026-12-25 REQ-019）：补记后的提交进时间线
// （时间=提交时间）与详情关联提交表（tests=-1/-1、via=git），且汇总关联提交
// 不因「事件 + git 补全」双算同一条。时间线只断言条目存在与时间，不断言排序
// 位置（排序正由另一路改为按时间倒序）。

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
	"zb/internal/store"
)

func traceGitRun(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func traceGitCommit(t *testing.T, dir, name, subject, date string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(subject+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	traceGitRun(t, dir, nil, "add", "-A")
	env := []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}
	traceGitRun(t, dir, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", subject)
	return traceGitRun(t, dir, nil, "rev-parse", "HEAD")
}

func TestTraceBackfillTimelineAndDetail(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过补记测试")
	}
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	isolateTraceGitEnv(t, root)
	traceGitRun(t, root, nil, "init", "-q")
	sha1 := traceGitCommit(t, root, "a.txt", "feat: REQ-001 补记提交一", "2026-12-20T10:00:00Z")
	_ = traceGitCommit(t, root, "b.txt", "chore: 无记号提交", "2026-12-21T10:00:00Z")
	sha2 := traceGitCommit(t, root, "c.txt", "fix: REQ-001 补记提交二", "2026-12-22T10:00:00Z")

	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddReq("需求甲", "用户", "doing", "交付物甲", ""); err != nil {
		t.Fatal(err)
	}
	inserted, err := lst.BackfillCommitEvents(root)
	if err != nil {
		t.Fatalf("BackfillCommitEvents: %v", err)
	}
	if inserted != 2 {
		t.Fatalf("inserted=%d 期望 2", inserted)
	}
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	id := ledger.ProjectID(root)

	// 详情：关联提交表里补记提交 tests=-1、via=git，files 来自 git
	resp, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace/reqs/REQ-001")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("详情 status=%d", resp.StatusCode)
	}
	var detail ledger.TraceReqDetail
	if err := jsonDecode(resp.Body, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Error != "" {
		t.Fatalf("详情 error=%q", detail.Error)
	}
	if len(detail.Commits) != 2 {
		t.Fatalf("关联提交数=%d 期望 2（补记两条，无记号不补）: %+v", len(detail.Commits), detail.Commits)
	}
	bySHA := map[string]ledger.TraceReqCommit{}
	for _, c := range detail.Commits {
		bySHA[c.SHA] = c
		if c.Via != "git" {
			t.Fatalf("补记提交 %s via=%q 期望 git", c.Short, c.Via)
		}
		if c.TestsPass != -1 || c.TestsTotal != -1 || c.StatusAt != "" {
			t.Fatalf("补记提交 %s 快照字段应为 -1/-1/空: %+v", c.Short, c)
		}
		if len(c.Files) == 0 {
			t.Fatalf("补记提交 %s files 为空", c.Short)
		}
	}
	if bySHA[sha1].Files[0] != "a.txt" || bySHA[sha2].Files[0] != "c.txt" {
		t.Fatalf("files 不对: %+v", detail.Commits)
	}
	// 变化记录里显示补记提交行（正文「提交 <短号> <标题前 80 字>」）。
	// 注：本分支只改 parseCommitInfo，buildChanges 的去重由并行读层任务负责，
	// 故这里只断言两条补记提交都在变化记录里且正文口径一致，不卡死行数。
	seenChange := map[string]bool{}
	for _, ch := range detail.Changes {
		if ch.Kind != "commit" {
			continue
		}
		if !strings.HasPrefix(ch.Text, "提交 "+ch.Commit+" ") {
			t.Fatalf("commit 变化行正文=%q", ch.Text)
		}
		seenChange[ch.Commit] = true
	}
	if !seenChange[sha1[:7]] || !seenChange[sha2[:7]] {
		t.Fatalf("变化记录缺补记提交行: %v（期望 %s 与 %s）", seenChange, sha1[:7], sha2[:7])
	}

	// 汇总：关联提交不双算
	respPage, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace")
	if err != nil {
		t.Fatal(err)
	}
	defer respPage.Body.Close()
	var page ledger.TracePage
	if err := jsonDecode(respPage.Body, &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if page.Counts.Commits != 2 {
		t.Fatalf("counts.commits=%d 期望 2（事件+git 补全不双算）", page.Counts.Commits)
	}

	// 时间线：含补记提交且时间=提交时间（只断言存在性，不依赖排序）
	respTL, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace/timeline?kinds=commit&limit=50")
	if err != nil {
		t.Fatal(err)
	}
	defer respTL.Body.Close()
	bodyTL, _ := io.ReadAll(respTL.Body)
	var tl ledger.TraceTimelinePage
	if err := json.Unmarshal(bodyTL, &tl); err != nil {
		t.Fatalf("decode timeline: %v", err)
	}
	gotTs := map[string]string{}
	for _, it := range tl.Items {
		if it.Kind == "commit" && it.Commit != "" {
			gotTs[it.Commit] = it.Ts
		}
	}
	if gotTs[sha1[:7]] != "2026-12-20T10:00:00.000000000Z" {
		t.Fatalf("时间线缺补记提交 %s 或时间不对: %+v", sha1[:7], tl.Items)
	}
	if gotTs[sha2[:7]] != "2026-12-22T10:00:00.000000000Z" {
		t.Fatalf("时间线缺补记提交 %s 或时间不对: %+v", sha2[:7], tl.Items)
	}
	if len(gotTs) != 2 {
		t.Fatalf("时间线 commit 条目=%d 期望 2（无记号提交不补）: %+v", len(gotTs), tl.Items)
	}
}

// TestTraceBackfillLazyOnPageRequest 页面读接口懒触发：没有任何人调用过补记
// 时，第一次请求时间线首页就把缺失的提交事件补进台账（长驻的 serve 不能只靠
// 启动时补一次）；随后整页请求不重复；带游标的翻页请求不再触发。
func TestTraceBackfillLazyOnPageRequest(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过补记测试")
	}
	dataDir := t.TempDir()
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	root := t.TempDir()
	isolateTraceGitEnv(t, root)
	traceGitRun(t, root, nil, "init", "-q")
	sha1 := traceGitCommit(t, root, "a.txt", "feat: REQ-001 懒触发提交一", "2026-12-20T10:00:00Z")
	sha2 := traceGitCommit(t, root, "c.txt", "fix: REQ-001 懒触发提交二", "2026-12-22T10:00:00Z")

	lst, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddReq("需求甲", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	id := ledger.ProjectID(root)

	commitEvents := func() int {
		t.Helper()
		raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(ledger.DBPath(dataDir, root)))
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		var n int
		if err := raw.QueryRow(`SELECT count(*) FROM events WHERE kind='commit'`).Scan(&n); err != nil {
			t.Fatalf("数 commit 事件: %v", err)
		}
		return n
	}
	if n := commitEvents(); n != 0 {
		t.Fatalf("前置：尚无提交事件，实得 %d", n)
	}

	resp, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace/timeline?limit=200")
	if err != nil {
		t.Fatal(err)
	}
	var tl ledger.TraceTimelinePage
	if err := func() error {
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("时间线 status=%d", resp.StatusCode)
		}
		return jsonDecode(resp.Body, &tl)
	}(); err != nil {
		t.Fatalf("decode timeline: %v", err)
	}
	if tl.Error != "" {
		t.Fatalf("时间线 error=%q", tl.Error)
	}
	got := map[string]string{}
	for _, it := range tl.Items {
		if it.Kind == "commit" {
			got[it.Commit] = it.Ts
		}
	}
	if got[sha1[:7]] != "2026-12-20T10:00:00.000000000Z" || got[sha2[:7]] != "2026-12-22T10:00:00.000000000Z" {
		t.Fatalf("时间线首页应含两条补记提交且时间=提交时间，得 %+v", tl.Items)
	}
	if n := commitEvents(); n != 2 {
		t.Fatalf("懒触发后 commit 事件=%d 期望 2", n)
	}

	for i := 0; i < 2; i++ {
		resp, err := http.Get(ts.URL + "/api/ledger/projects/" + id + "/trace")
		if err != nil {
			t.Fatal(err)
		}
		var page ledger.TracePage
		err = func() error {
			defer resp.Body.Close()
			return jsonDecode(resp.Body, &page)
		}()
		if err != nil {
			t.Fatalf("decode page: %v", err)
		}
		if page.Error != "" {
			t.Fatalf("整页 error=%q", page.Error)
		}
	}
	if n := commitEvents(); n != 2 {
		t.Fatalf("重复请求后 commit 事件=%d 期望仍为 2（不重复补记）", n)
	}
}
