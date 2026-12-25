package ledger

// 台账读层修正（2026-12-25 REQ-019）：关联提交按 git 历史补全 / 并集去重 /
// 无 git 容错 / 最近变化跳过测试轮次 / 空摘要续接点不进时间线。
// 假根零真实环境（newTestStore + t.TempDir）；git 测试隔离用户/系统配置与
// 向上查找边界（GIT_CEILING_DIRECTORIES），不依赖宿主仓库或真实 gitconfig。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func skipIfNoGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过 git 补全测试")
	}
}

// isolateGitEnv 隔离 git 环境：不继承真实用户/系统 git 配置（空 global 配置），
// 且 GIT_CEILING_DIRECTORIES 指向 root 的上一级，防止 git -C 向上找到宿主仓库。
// 不能用 t.Parallel（t.Setenv 与并行测试互斥）。
func isolateGitEnv(t *testing.T, root string) {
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

// stubGitCommand 替换包级 gitCommand 计数（返回固定输出）；cleanup 时还原。
func stubGitCommand(t *testing.T, fn func(ctx context.Context, args ...string) ([]byte, error)) *int32 {
	t.Helper()
	orig := gitCommand
	var n int32
	gitCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		atomic.AddInt32(&n, 1)
		return fn(ctx, args...)
	}
	t.Cleanup(func() { gitCommand = orig })
	return &n
}

// runGitTest 在 dir 内执行 git（-C 定位），失败即 Fatal。
func runGitTest(t *testing.T, dir string, env []string, args ...string) string {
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

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	runGitTest(t, dir, nil, "init", "-q")
}

// gitCommitFile 写一个文件并提交，返回完整 sha。
func gitCommitFile(t *testing.T, dir, name, subject, date string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(subject+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, nil, "add", "-A")
	env := []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}
	runGitTest(t, dir, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", subject)
	return runGitTest(t, dir, nil, "rev-parse", "HEAD")
}

func insertEventRaw(t *testing.T, st *Store, ts, kind, itemID, ref, dedupKey, payload string) {
	t.Helper()
	_, err := st.db.Exec(`INSERT INTO events(ts,kind,item_id,session_id,source,ref,dedup_key,payload)
		VALUES(?,?,?,?,?,?,?,?)`, ts, kind, itemID, "", "cli", ref, dedupKey, payload)
	if err != nil {
		t.Fatalf("写 %s 事件: %v", kind, err)
	}
}

func findRow(t *testing.T, rows []TraceReqRow, id string) TraceReqRow {
	t.Helper()
	for _, r := range rows {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("找不到功能点 %s: %+v", id, rows)
	return TraceReqRow{}
}

// V1 git 补全：无任何快照事件，仅凭提交标题记号从 git 历史补全关联提交。
func TestTraceGitCommitBackfill(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	gitCommitFile(t, root, "a.txt", "feat: REQ-001 初版", "2026-12-20T10:00:00Z")
	_ = gitCommitFile(t, root, "b.txt", "fix: REQ-001 二版", "2026-12-21T10:00:00Z")
	sha3 := gitCommitFile(t, root, "c.txt", "fix: BUG-002 REQ-001 多记号", "2026-12-22T10:00:00Z")
	_ = gitCommitFile(t, root, "d.txt", "chore: 无记号", "2026-12-23T10:00:00Z")
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBug("缺陷一", "P2", "测试", "todo", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBug("缺陷二", "P1", "测试", "todo", ""); err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	reqRow := findRow(t, page.Reqs, "REQ-001")
	if reqRow.CommitCount != 3 {
		t.Fatalf("REQ-001 commit_count=%d 期望 3", reqRow.CommitCount)
	}
	if reqRow.LastCommit == nil || reqRow.LastCommit.SHA != sha3 {
		t.Fatalf("REQ-001 last_commit=%+v 期望最新带记号提交 %s", reqRow.LastCommit, sha3)
	}
	bugRow := findRow(t, page.Bugs, "BUG-002")
	if bugRow.CommitCount != 1 {
		t.Fatalf("BUG-002 commit_count=%d 期望 1", bugRow.CommitCount)
	}
	if page.Counts.Commits != 3 {
		t.Fatalf("Counts.Commits=%d 期望 3（无记号提交不计）", page.Counts.Commits)
	}
	detail, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if len(detail.Commits) != 3 {
		t.Fatalf("REQ-001 详情 commits=%d 期望 3", len(detail.Commits))
	}
	filesNonEmpty := 0
	for _, c := range detail.Commits {
		if c.Via != "git" {
			t.Fatalf("提交 %s via=%q 期望 git", c.Short, c.Via)
		}
		if c.TestsPass != -1 || c.TestsTotal != -1 || c.StatusAt != "" {
			t.Fatalf("git 来源提交快照字段应为 -1/-1/空: %+v", c)
		}
		if len(c.Files) > 0 {
			filesNonEmpty++
		}
	}
	if filesNonEmpty == 0 {
		t.Fatalf("git 来源提交 Files 全空: %+v", detail.Commits)
	}
	if detail.Commits[0].SHA != sha3 {
		t.Fatalf("详情 commits 非时间倒序: %+v", detail.Commits)
	}
	// 无快照的 git 提交也进变化记录
	commitChanges := 0
	for _, ch := range detail.Changes {
		if ch.Kind == "commit" {
			commitChanges++
		}
	}
	if commitChanges != 3 {
		t.Fatalf("REQ-001 变化记录 commit 行数=%d 期望 3", commitChanges)
	}
	// git 补全提交的变化行正文与提交事件一致：「提交 <短号> <标题前 80 字>」
	for _, ch := range detail.Changes {
		if ch.Kind != "commit" {
			continue
		}
		if !strings.HasPrefix(ch.Text, "提交 "+ch.Commit+" ") {
			t.Fatalf("git 补全 commit 变化行正文=%q 期望「提交 <短号> <标题>」", ch.Text)
		}
	}
}

// V2 并集去重：同一提交既有快照事件又在 git 标题里多记号 → 只算一个提交，
// Items 取并集，不产生重复变化记录行。
func TestTraceGitCommitUnionWithSnapshot(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	const subject = "fix: REQ-001 BUG-002 并集"
	sha := gitCommitFile(t, root, "u.txt", subject, "2026-12-22T10:00:00Z")
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBug("缺陷一", "P2", "测试", "todo", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBug("缺陷二", "P1", "测试", "todo", ""); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"sha":%q,"subject":%q,"commit_unix":1,"files":"u.txt","items":["REQ-001"]}`, sha, subject)
	insertEventRaw(t, st, "2026-12-22T10:00:00.000000000Z", "commit", "REQ-001", sha, "commit:"+sha, payload)

	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	reqRow := findRow(t, page.Reqs, "REQ-001")
	bugRow := findRow(t, page.Bugs, "BUG-002")
	if reqRow.CommitCount != 1 || bugRow.CommitCount != 1 {
		t.Fatalf("commit_count REQ-001=%d BUG-002=%d 期望 1/1", reqRow.CommitCount, bugRow.CommitCount)
	}
	if page.Counts.Commits != 1 {
		t.Fatalf("Counts.Commits=%d 期望 1（并集去重）", page.Counts.Commits)
	}
	detail, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if len(detail.Commits) != 1 || detail.Commits[0].Via != "snapshot" {
		t.Fatalf("并集提交应保留快照来源且只一条: %+v", detail.Commits)
	}
	commitRows := 0
	for _, ch := range detail.Changes {
		if ch.Kind == "commit" {
			commitRows++
		}
	}
	if commitRows != 1 {
		t.Fatalf("变化记录 commit 行数=%d 期望 1（不重复）", commitRows)
	}
}

// V3 无 git 容错：root 不存在/非仓库时 ReadTracePage 不报错，结果与无补全一致。
func TestTraceGitMissingRootTolerant(t *testing.T) {
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	sha := "1111111111111111111111111111111111111111"
	if err := st.RecordCommit(sha, 1700000000, "feat: REQ-001 快照提交", "sess", []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	// 非 git 仓库的普通目录
	plainRoot := t.TempDir()
	if _, err := st.db.Exec(`UPDATE meta SET value=? WHERE key='project_root'`, CanonicalRoot(plainRoot)); err != nil {
		t.Fatal(err)
	}
	pagePlain, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("非仓库目录 ReadTracePage: %v", err)
	}
	// 不存在的目录
	missing := filepath.Join(t.TempDir(), "no-such-root")
	if _, err := st.db.Exec(`UPDATE meta SET value=? WHERE key='project_root'`, CanonicalRoot(missing)); err != nil {
		t.Fatal(err)
	}
	pageMissing, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("不存在目录 ReadTracePage: %v", err)
	}
	for _, p := range []*TracePage{pagePlain, pageMissing} {
		row := findRow(t, p.Reqs, "REQ-001")
		if row.CommitCount != 1 || p.Counts.Commits != 1 {
			t.Fatalf("无 git 容错结果不对: commit_count=%d counts.commits=%d", row.CommitCount, p.Counts.Commits)
		}
	}
	if !jsonEqual(pagePlain.Reqs, pageMissing.Reqs) || !jsonEqual(pagePlain.Counts, pageMissing.Counts) {
		t.Fatalf("无 git 两种根结果不一致:\n%+v\n%+v", pagePlain.Reqs, pageMissing.Reqs)
	}
}

// V4 最近变化跳过 test_run：有更早 note 时取 note；只有 test_run 时退回 test_run。
func TestTraceLastChangeSkipsTestRun(t *testing.T) {
	st, _, _ := newTestStore(t)
	r1, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tc1, err := st.AddTest(r1, "用例一", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTestRun(&TestRun{
		Commit: "aaa1111", Scope: RunScopeFull, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tc1, Status: TestStatusPass, RC: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	insertEventRaw(t, st, "2030-01-01T00:00:00.000000000Z", "note", r1, r1, "note:req1",
		`{"text":"早先备注"}`)

	r2, err := st.AddReq("需求二", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tc2, err := st.AddTest(r2, "用例二", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordTestRun(&TestRun{
		Commit: "bbb2222", Scope: RunScopeFull, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tc2, Status: TestStatusPass, RC: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	// 删掉 REQ-002 的开项/建用例事件，构造「只有 test_run」的功能点
	if _, err := st.db.Exec(`DELETE FROM events WHERE kind IN ('item','test') AND item_id IN (?,?)`, r2, tc2); err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	row1 := findRow(t, page.Reqs, r1)
	if row1.LastChange == nil || row1.LastChange.Kind != "note" {
		t.Fatalf("REQ-001 last_change=%+v 期望 note", row1.LastChange)
	}
	row2 := findRow(t, page.Reqs, r2)
	if row2.LastChange == nil || row2.LastChange.Kind != "test_run" {
		t.Fatalf("REQ-002 last_change=%+v 期望 test_run（退回原逻辑）", row2.LastChange)
	}
}

// V5 空摘要续接点不进时间线：只保留有 narrative 的续接点。
func TestTraceEmptyCheckpointSkipped(t *testing.T) {
	st, _, _ := newTestStore(t)
	r1, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	insertEventRaw(t, st, "2026-12-25T01:00:00.000000000Z", "checkpoint", "", "head-a", "cp:empty",
		`{"v":1,"session_id":"s1","narrative":""}`)
	insertEventRaw(t, st, "2026-12-25T02:00:00.000000000Z", "checkpoint", "", "head-b", "cp:full",
		`{"v":1,"session_id":"s1","narrative":"REQ-001 续接摘要"}`)
	tl, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	cpItems := 0
	for _, it := range tl.Items {
		if it.Kind != "checkpoint" {
			continue
		}
		cpItems++
		if !strings.Contains(it.Text, "续接摘要") {
			t.Fatalf("时间线出现空/异常续接点: %+v", it)
		}
	}
	if cpItems != 1 {
		t.Fatalf("时间线 checkpoint 条数=%d 期望 1", cpItems)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	cpCount := 0
	for _, k := range page.Kinds {
		if k.Kind == "checkpoint" {
			cpCount = k.Count
		}
	}
	if cpCount != 1 {
		t.Fatalf("kinds checkpoint 计数=%d 期望 1", cpCount)
	}
	detail, err := ReadTraceReqDetail(st.Path(), r1)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	// 续接点只保留在项目时间线里：详情变化记录不再收录 checkpoint
	cpChanges := 0
	for _, ch := range detail.Changes {
		if ch.Kind == "checkpoint" {
			cpChanges++
		}
	}
	if cpChanges != 0 {
		t.Fatalf("变化记录不应含 checkpoint（只留时间线）: %d 条", cpChanges)
	}
}

// commitFilesTest 写多个文件并提交（中文/40 位十六进制/子目录名均可），返回完整 sha。
func commitFilesTest(t *testing.T, dir string, names []string, subject, date string) string {
	t.Helper()
	for _, n := range names {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(subject+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGitTest(t, dir, nil, "add", "-A")
	env := []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}
	runGitTest(t, dir, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", subject)
	return runGitTest(t, dir, nil, "rev-parse", "HEAD")
}

// fastImportRepo 用 git fast-import 快速造 n 个线性提交（每个改 f.txt，标题带 REQ-001）。
func fastImportRepo(t *testing.T, n int) string {
	t.Helper()
	repo := t.TempDir()
	initGitRepo(t, repo)
	var b strings.Builder
	for i := 1; i <= n; i++ {
		msg := fmt.Sprintf("feat: REQ-001 #%d\n", i)
		fmt.Fprintf(&b, "commit refs/heads/main\ncommitter test <test@example.com> 1700000000 +0000\ndata %d\n%s", len(msg), msg)
		data := fmt.Sprintf("v%d\n", i)
		fmt.Fprintf(&b, "M 100644 inline f.txt\ndata %d\n%s", len(data), data)
	}
	cmd := exec.Command("git", "-C", repo, "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import %d 提交: %v\n%s", n, err, out)
	}
	runGitTest(t, repo, nil, "symbolic-ref", "HEAD", "refs/heads/main")
	return repo
}

// 40 位十六进制文件名不被误当成提交头：原样出现在 Files 里。
func TestTraceGitShowFilesFortyHexFilename(t *testing.T) {
	skipIfNoGit(t)
	root := t.TempDir()
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	hexName := strings.Repeat("a", 40)
	sha := commitFilesTest(t, root, []string{hexName, "a.txt"}, "feat: REQ-001 40hex 文件名", "2026-12-25T10:00:00Z")
	res := gitShowFiles(root, []string{sha})
	got := res[sha]
	if len(got) != 2 || !containsString(got, hexName) || !containsString(got, "a.txt") {
		t.Fatalf("40 位十六进制文件名应原样返回: %q", got)
	}
}

// 中文路径原样返回（显式空 global 配置 + GIT_CONFIG_NOSYSTEM=1 → core.quotePath 默认 true）。
func TestTraceGitShowFilesChinesePath(t *testing.T) {
	skipIfNoGit(t)
	root := t.TempDir()
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	const cn = "中文文件.txt"
	sha := commitFilesTest(t, root, []string{"a.txt", cn}, "feat: REQ-001 中文路径", "2026-12-25T10:00:00Z")
	res := gitShowFiles(root, []string{sha})
	got := res[sha]
	if len(got) != 2 || !containsString(got, cn) || !containsString(got, "a.txt") {
		t.Fatalf("默认 core.quotePath 下中文路径应原样返回（不转义）: %q", got)
	}
}

// 合并提交（--no-ff）带入相对第一父的改动文件。
func TestTraceGitShowFilesMergeCommit(t *testing.T) {
	skipIfNoGit(t)
	root := t.TempDir()
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	commitFilesTest(t, root, []string{"base.txt"}, "init: 基础", "2026-12-20T10:00:00Z")
	baseBranch := runGitTest(t, root, nil, "symbolic-ref", "--short", "HEAD")
	runGitTest(t, root, nil, "checkout", "-q", "-b", "feature")
	commitFilesTest(t, root, []string{"b.txt"}, "feat: REQ-001 分支改动", "2026-12-21T10:00:00Z")
	runGitTest(t, root, nil, "checkout", "-q", baseBranch)
	commitFilesTest(t, root, []string{"c.txt"}, "chore: 主干改动", "2026-12-21T11:00:00Z")
	env := []string{"GIT_AUTHOR_DATE=2026-12-22T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-22T10:00:00Z"}
	runGitTest(t, root, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "feature", "-m", "merge: REQ-001 合并")
	mergeSHA := runGitTest(t, root, nil, "rev-parse", "HEAD")
	res := gitShowFiles(root, []string{mergeSHA})
	got := res[mergeSHA]
	if len(got) != 1 || got[0] != "b.txt" {
		t.Fatalf("merge 提交应带入相对第一父的改动 b.txt: %q", got)
	}
	// 两种等价写法输出一致（本机 git 支持 --diff-merges=first-parent；不支持时退回 -m --first-parent）
	out1, err1 := exec.Command("git", "-C", root, "show", "--format=%H", "--name-only",
		"--diff-merges=first-parent", mergeSHA, "--").Output()
	out2, err2 := exec.Command("git", "-C", root, "show", "--format=%H", "--name-only",
		"-m", "--first-parent", mergeSHA, "--").Output()
	if err1 != nil || err2 != nil {
		t.Logf("本机 git 不支持 --diff-merges=first-parent（err1=%v err2=%v），已走 -m --first-parent 退回", err1, err2)
	} else if !strings.Contains(string(out1), "b.txt") || !strings.Contains(string(out2), "b.txt") {
		t.Fatalf("两种 merge flag 写法输出不一致: %q / %q", out1, out2)
	}
}

// 非法 sha 被过滤：不进入 git 参数、不出现在结果、不影响合法 sha。
func TestTraceGitShowFilesInvalidSHAFiltered(t *testing.T) {
	skipIfNoGit(t)
	root := t.TempDir()
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	sha := commitFilesTest(t, root, []string{"a.txt"}, "feat: REQ-001 合法", "2026-12-25T10:00:00Z")
	res := gitShowFiles(root, []string{"--upload-pack=evil", "short", strings.Repeat("z", 40), sha})
	if len(res) != 1 || !containsString(res[sha], "a.txt") {
		t.Fatalf("非法 sha 应被过滤且不影响合法 sha: %+v", res)
	}
	if _, bad := res["--upload-pack=evil"]; bad {
		t.Fatal("非法 sha 不应出现在结果里")
	}
}

// 超过 200 个 sha 时分批调用，仍拿全所有提交的文件列表。
func TestTraceGitShowFilesBatching(t *testing.T) {
	skipIfNoGit(t)
	const n = 205
	repo := fastImportRepo(t, n)
	isolateGitEnv(t, repo)
	shas := strings.Fields(runGitTest(t, repo, nil, "rev-list", "HEAD"))
	if len(shas) != n {
		t.Fatalf("rev-list=%d 期望 %d", len(shas), n)
	}
	calls := 0
	orig := gitCommand
	gitCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		calls++
		return orig(ctx, args...)
	}
	t.Cleanup(func() { gitCommand = orig })
	res := gitShowFiles(repo, shas)
	if calls < 2 {
		t.Fatalf("gitShowFiles(%d sha) 调用次数=%d 期望 >=2（分批）", n, calls)
	}
	if len(res) != n {
		t.Fatalf("gitShowFiles 返回 %d 个提交条目，期望 %d", len(res), n)
	}
	for _, s := range shas {
		if len(res[s]) != 1 || res[s][0] != "f.txt" {
			t.Fatalf("提交 %s 文件=%q 期望 [f.txt]", s, res[s])
		}
	}
}

// git 提交列表进程内缓存：TTL 内同根只调一次 git；TTL 过期重取；失败不缓存。
func TestTraceGitCommitsCache(t *testing.T) {
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	origTTL := gitCommitsCacheTTL
	t.Cleanup(func() { gitCommitsCacheTTL = origTTL })

	root := t.TempDir()
	sha := strings.Repeat("b", 40)
	payload := sha + "\x011700000000\x01feat: REQ-001 cached\n"
	var fail atomic.Bool
	n := stubGitCommand(t, func(ctx context.Context, args ...string) ([]byte, error) {
		if fail.Load() {
			return nil, fmt.Errorf("git 不可用")
		}
		return []byte(payload), nil
	})
	c1 := loadGitCommits(root)
	c2 := loadGitCommits(root)
	if len(c1) != 1 || len(c2) != 1 || c1[0].SHA != sha || c2[0].SHA != sha {
		t.Fatalf("缓存结果异常: %+v / %+v", c1, c2)
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Fatalf("TTL 内同根应只调一次 git: 调用 %d 次", got)
	}
	// TTL 过期后重取（直接令缓存条目过期，免真实等待 10 秒）
	gitCacheMu.Lock()
	gitCache[root].expire = time.Now().Add(-time.Second)
	gitCacheMu.Unlock()
	c3 := loadGitCommits(root)
	if len(c3) != 1 || atomic.LoadInt32(n) != 2 {
		t.Fatalf("TTL 过期应重取: 调用 %d 次", atomic.LoadInt32(n))
	}
	// 失败不缓存：新根连续两次失败 → 两次都真调 git
	resetGitCommitsCache()
	fail.Store(true)
	root2 := t.TempDir()
	if got := loadGitCommits(root2); got != nil {
		t.Fatalf("失败应返回 nil: %+v", got)
	}
	if got := loadGitCommits(root2); got != nil {
		t.Fatalf("失败应返回 nil: %+v", got)
	}
	if got := atomic.LoadInt32(n); got != 4 {
		t.Fatalf("失败结果不应缓存: 总调用 %d 次期望 4", got)
	}
}

// 同根并发请求合并成一次 git 调用（single-flight）。
func TestTraceGitCommitsSingleFlight(t *testing.T) {
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	root := t.TempDir()
	sha := strings.Repeat("c", 40)
	payload := sha + "\x011700000000\x01feat: REQ-001 single\n"
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	n := stubGitCommand(t, func(ctx context.Context, args ...string) ([]byte, error) {
		once.Do(func() { close(entered) })
		<-release
		return []byte(payload), nil
	})
	var wg sync.WaitGroup
	results := make([][]*commitInfo, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = loadGitCommits(root)
		}(i)
	}
	<-entered
	time.Sleep(30 * time.Millisecond) // 让第二个调用进入 single-flight 等待
	close(release)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("single-flight 等待超时")
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Fatalf("并发同根应合并为一次 git 调用，实际 %d", got)
	}
	for i, r := range results {
		if len(r) != 1 || r[0].SHA != sha {
			t.Fatalf("结果[%d] 异常: %+v", i, r)
		}
	}
}

// 时间线接口完全不走 git 补全（loadTraceCore withGit=false）。
func TestTraceTimelineSkipsGit(t *testing.T) {
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	st, _, _ := newTestStore(t)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	n := stubGitCommand(t, func(ctx context.Context, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("时间线不应调用 git")
	})
	if _, err := ReadTraceTimeline(st.Path(), "", 0, 0, ""); err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	if got := atomic.LoadInt32(n); got != 0 {
		t.Fatalf("ReadTraceTimeline 不应调 git，实际 %d 次", got)
	}
}
