package ledger

// REQ-019 敏感面破坏性测试第二轮（2026-12-25）：读层换角度——特殊文件名
// （空格/引号/换行/中文混排）经 git plumbing 构造、空提交、快进与 --no-ff
// 合并、子模块与符号链接、浅克隆边界、loadGitCommits 缓存（HEAD 前进的
// 已知取舍 / 失败后恢复）、时间线锚点分页、test/test_update 可点编号端到端、
// worktree 读层补全。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type d2GitEntry struct {
	mode string // 100644 / 120000 / 160000
	kind string // blob / commit
	name string
	data string // kind=blob 的内容
	sha  string // kind=commit（gitlink）的对象号
}

// d2GitCmd 在 repo 下执行 git（stdin 可选），返回 stdout；失败 Fatal。
func d2GitCmd(t *testing.T, repo string, stdin []byte, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// d2GitPlumbingCommit 用 git 对象底层（hash-object + mktree -z + commit-tree）
// 造提交：可包含 Windows 文件系统不允许的文件名（引号/换行/制表符）以及
// 符号链接（120000）与子模块（160000）条目。
func d2GitPlumbingCommit(t *testing.T, repo string, entries []d2GitEntry, subject, date string) string {
	t.Helper()
	// 按 name 排序保证确定性（mktree 会排序，但输入顺序不影响结果）
	sorted := append([]d2GitEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].name < sorted[j].name })
	var treeIn bytes.Buffer
	for _, e := range sorted {
		sha := e.sha
		if e.kind == "blob" {
			sha = d2GitCmd(t, repo, []byte(e.data), nil, "hash-object", "-w", "--stdin")
		}
		if sha == "" {
			t.Fatalf("entry %q 缺对象号", e.name)
		}
		fmt.Fprintf(&treeIn, "%s %s %s\t%s\x00", e.mode, e.kind, sha, e.name)
	}
	tree := d2GitCmd(t, repo, treeIn.Bytes(), nil, "mktree", "-z")
	env := []string{
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date,
	}
	sha := d2GitCmd(t, repo, nil, env, "commit-tree", tree, "-m", subject)
	runGitTest(t, repo, nil, "update-ref", "HEAD", sha)
	return sha
}

// TestDestructive2GitShowFilesWeirdFilenames 文件名含空格/引号/换行/制表符/
// 中文+空格混合/前导换行：gitShowFiles 原样返回完整集合，读层详情与 JSON 序列化
// 不丢不改。
func TestDestructive2GitShowFilesWeirdFilenames(t *testing.T) {
	skipIfNoGit(t)
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	st, _, _ := newTestStore(t)
	repo := t.TempDir()
	isolateGitEnv(t, repo)
	initGitRepo(t, repo)
	dtSetStoreRoot(t, st, repo)

	names := []string{
		"space name.txt",
		"中文 空格 混合.txt",
		`quo"te.txt`,
		"line\nbreak.txt",
		"\nleading.txt",
		"tab\tname.txt",
		"normal.txt",
	}
	entries := make([]d2GitEntry, 0, len(names))
	for i, n := range names {
		entries = append(entries, d2GitEntry{mode: "100644", kind: "blob", name: n, data: fmt.Sprintf("v%d\n", i)})
	}
	const subject = "feat: REQ-001 weird filenames"
	sha := d2GitPlumbingCommit(t, repo, entries, subject, "2026-12-20T10:00:00Z")

	res := gitShowFiles(repo, []string{sha})
	got := res[sha]
	if !dtSameSet(got, names) {
		t.Errorf("[FINDING-P1] gitShowFiles 特殊文件名丢失/失真:\n want=%q\nactual=%q", names, got)
	}
	for _, n := range got {
		if strings.HasPrefix(n, "\n") && n != "\nleading.txt" {
			t.Errorf("前导换行文件名被篡改: %q", n)
		}
	}

	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	detail, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if len(detail.Commits) != 1 {
		t.Fatalf("REQ-001 commits=%d 期望 1: %+v", len(detail.Commits), detail.Commits)
	}
	if !dtSameSet(detail.Commits[0].Files, names) {
		t.Errorf("[FINDING-P1] 接口二详情特殊文件名失真:\n want=%q\nactual=%q", names, detail.Commits[0].Files)
	}
	if b, jerr := json.Marshal(detail); jerr != nil || !json.Valid(b) {
		t.Errorf("含特殊文件名详情 JSON 序列化失败: err=%v valid=%v", jerr, json.Valid(b))
	}
}

// TestDestructive2GitShowFilesEmptyCommit --allow-empty 空提交：gitShowFiles 返回
// 该 sha 的空文件清单（key 存在、长度 0），读层 Files 为非 nil 空数组。
func TestDestructive2GitShowFilesEmptyCommit(t *testing.T) {
	skipIfNoGit(t)
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	repo := t.TempDir()
	isolateGitEnv(t, repo)
	initGitRepo(t, repo)
	_ = gitCommitFile(t, repo, "a.txt", "feat: REQ-001 first", "2026-12-20T10:00:00Z")
	env := []string{"GIT_AUTHOR_DATE=2026-12-25T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-25T10:00:00Z"}
	runGitTest(t, repo, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-q", "-m", "chore: REQ-001 empty")
	emptySHA := runGitTest(t, repo, nil, "rev-parse", "HEAD")

	res := gitShowFiles(repo, []string{emptySHA})
	files, present := res[emptySHA]
	if !present {
		t.Errorf("[FINDING-P2] 空提交在 gitShowFiles 结果中缺 key %s: %v", emptySHA, res)
	} else if len(files) != 0 {
		t.Errorf("空提交文件清单应为空，实得 %q", files)
	}

	st, _, _ := newTestStore(t)
	dtSetStoreRoot(t, st, repo)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	detail, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	var found bool
	for _, c := range detail.Commits {
		if c.SHA == emptySHA {
			found = true
			if c.Files == nil {
				t.Errorf("空提交详情 Files 应非 nil 空数组，实得 nil")
			} else if len(c.Files) != 0 {
				t.Errorf("空提交详情 Files 应为空，实得 %q", c.Files)
			}
		}
	}
	if !found {
		t.Fatalf("详情缺空提交 %s: %+v", emptySHA, detail.Commits)
	}
}

// TestDestructive2GitShowFilesMergeVariants 快进合并与 --no-ff 双提交分支合并：
// 快进后 HEAD 是分支末端提交（文件清单=该提交自身改动）；--no-ff 合并提交按
// 第一父取改动（分支两个文件都带入）。
func TestDestructive2GitShowFilesMergeVariants(t *testing.T) {
	skipIfNoGit(t)
	t.Run("快进合并", func(t *testing.T) {
		resetGitCommitsCache()
		t.Cleanup(resetGitCommitsCache)
		repo := t.TempDir()
		isolateGitEnv(t, repo)
		initGitRepo(t, repo)
		dtCommitFiles(t, repo, []string{"base.txt"}, "init: base", "2026-12-20T10:00:00Z")
		baseBranch := runGitTest(t, repo, nil, "symbolic-ref", "--short", "HEAD")
		runGitTest(t, repo, nil, "checkout", "-q", "-b", "feature")
		dtCommitFiles(t, repo, []string{"f1.txt"}, "feat: REQ-001 f1", "2026-12-21T10:00:00Z")
		f2 := dtCommitFiles(t, repo, []string{"f2.txt"}, "feat: REQ-001 f2", "2026-12-21T11:00:00Z")
		runGitTest(t, repo, nil, "checkout", "-q", baseBranch)
		runGitTest(t, repo, nil, "merge", "-q", "--ff-only", "feature")
		head := runGitTest(t, repo, nil, "rev-parse", "HEAD")
		if head != f2 {
			t.Fatalf("快进合并后 HEAD=%s 期望 %s", head, f2)
		}
		res := gitShowFiles(repo, []string{head})
		if got := res[head]; len(got) == 0 || !dtSameSet(got, []string{"f2.txt"}) {
			t.Errorf("[FINDING-P2] 快进合并后 HEAD 提交文件清单=%q 期望 [f2.txt]", got)
		}
		cis := loadGitCommits(repo)
		seen := map[string]bool{}
		for _, ci := range cis {
			seen[ci.Subject] = true
		}
		if !seen["feat: REQ-001 f1"] || !seen["feat: REQ-001 f2"] {
			t.Errorf("快进合并后 git 补全缺分支提交: %v", seen)
		}
	})

	t.Run("no-ff双提交分支", func(t *testing.T) {
		resetGitCommitsCache()
		t.Cleanup(resetGitCommitsCache)
		repo := t.TempDir()
		isolateGitEnv(t, repo)
		initGitRepo(t, repo)
		dtCommitFiles(t, repo, []string{"base.txt"}, "init: base", "2026-12-20T10:00:00Z")
		baseBranch := runGitTest(t, repo, nil, "symbolic-ref", "--short", "HEAD")
		runGitTest(t, repo, nil, "checkout", "-q", "-b", "feature")
		dtCommitFiles(t, repo, []string{"f1.txt"}, "feat: REQ-001 f1", "2026-12-21T10:00:00Z")
		dtCommitFiles(t, repo, []string{"f2.txt"}, "feat: REQ-001 f2", "2026-12-21T11:00:00Z")
		runGitTest(t, repo, nil, "checkout", "-q", baseBranch)
		dtCommitFiles(t, repo, []string{"main_only.txt"}, "chore: main", "2026-12-21T12:00:00Z")
		env := []string{"GIT_AUTHOR_DATE=2026-12-22T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-22T10:00:00Z"}
		runGitTest(t, repo, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
			"-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "feature", "-m", "merge: REQ-001 merge")
		mergeSHA := runGitTest(t, repo, nil, "rev-parse", "HEAD")
		if got := runGitTest(t, repo, nil, "rev-list", "--parents", "-n", "1", mergeSHA); len(strings.Fields(got)) != 3 {
			t.Fatalf("合并提交应有两个父: %q", got)
		}
		res := gitShowFiles(repo, []string{mergeSHA})
		got := res[mergeSHA]
		want := []string{"f1.txt", "f2.txt"}
		if !dtSameSet(got, want) {
			t.Errorf("[FINDING-P2] --no-ff 双提交分支合并提交文件清单=%q 期望 %q（相对第一父应带入分支全部改动）", got, want)
		}
		if len(got) > 0 && (containsString(got, "main_only.txt") || containsString(got, "base.txt")) {
			t.Errorf("合并提交相对第一父不应含主干文件: %q", got)
		}
	})
}

// TestDestructive2GitShowFilesSpecialEntries 子模块（160000）与符号链接（120000）
// 条目：gitShowFiles 返回路径且不崩。
func TestDestructive2GitShowFilesSpecialEntries(t *testing.T) {
	skipIfNoGit(t)
	repo := t.TempDir()
	isolateGitEnv(t, repo)
	initGitRepo(t, repo)
	dtCommitFiles(t, repo, []string{"base.txt"}, "init: base", "2026-12-20T10:00:00Z")
	blob := d2GitCmd(t, repo, []byte("../target.txt"), nil, "hash-object", "-w", "--stdin")
	subSHA := strings.Repeat("a", 40)
	runGitTest(t, repo, nil, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",submod")
	runGitTest(t, repo, nil, "update-index", "--add", "--cacheinfo", "120000,"+blob+",linkfile")
	env := []string{"GIT_AUTHOR_DATE=2026-12-25T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-25T10:00:00Z"}
	runGitTest(t, repo, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", "feat: REQ-001 special entries")
	sha := runGitTest(t, repo, nil, "rev-parse", "HEAD")

	res := gitShowFiles(repo, []string{sha})
	got := res[sha]
	want := []string{"linkfile", "submod"}
	if !dtSameSet(got, want) {
		t.Errorf("[FINDING-P2] 符号链接/子模块条目文件清单=%q 期望 %q", got, want)
	}
}

// TestDestructive2GitShowFilesShallowBoundary 浅克隆边界（手工 .git/shallow）：
// 边界提交被 git 当根提交 → 文件清单为整棵树（观察项）；loadGitCommits 只见
// 边界内提交；不崩。
func TestDestructive2GitShowFilesShallowBoundary(t *testing.T) {
	skipIfNoGit(t)
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	repo := t.TempDir()
	isolateGitEnv(t, repo)
	initGitRepo(t, repo)
	shaA := dtCommitFiles(t, repo, []string{"a.txt"}, "feat: REQ-001 A", "2026-12-20T10:00:00Z")
	shaB := dtCommitFiles(t, repo, []string{"b.txt"}, "feat: REQ-002 B", "2026-12-21T10:00:00Z")
	if err := os.WriteFile(filepath.Join(repo, ".git", "shallow"), []byte(shaB+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runGitTest(t, repo, nil, "rev-parse", "--is-shallow-repository")); got != "true" {
		t.Fatalf("--is-shallow-repository=%s 期望 true", got)
	}
	res := gitShowFiles(repo, []string{shaB, shaA})
	got := res[shaB]
	want := []string{"a.txt", "b.txt"}
	if !dtSameSet(got, want) {
		t.Errorf("浅克隆边界提交文件清单=%q 期望 %q（边界提交相对无父=整棵树）", got, want)
	}
	t.Logf("[OBS-P3] 浅克隆边界提交 %s 的 Files 为整棵树 %q 而非真实改动（git 无法跨浅边界取父；界面会显示该提交改了全部文件）；loadGitCommits 仅见边界内提交", shaB[:7], got)
	// 边界外提交在 shallow 下不可遍历，但直接按对象号给 git show 不应导致 panic
	dest := t.TempDir()
	initGitRepo(t, dest)
	dtCommitFiles(t, dest, []string{"x.txt"}, "feat: REQ-003 x", "2026-12-22T10:00:00Z")
	_ = gitShowFiles(dest, []string{shaA})
	cis := loadGitCommits(repo)
	if len(cis) != 1 || cis[0].SHA != shaB {
		t.Errorf("浅克隆 loadGitCommits=%d 条期望仅边界 B: %+v", len(cis), cis)
	}
}

// TestDestructive2GitCommitsCacheStaleOnHeadAdvance 缓存期内 HEAD 前进：
// 10 秒 TTL 内返回旧结果（已知取舍），过期后可见新提交。
func TestDestructive2GitCommitsCacheStaleOnHeadAdvance(t *testing.T) {
	skipIfNoGit(t)
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddReq("需求二", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	_ = gitCommitFile(t, root, "a.txt", "feat: REQ-001 first", "2026-12-20T10:00:00Z")
	page1, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage first: %v", err)
	}
	if got := findRow(t, page1.Reqs, "REQ-002").CommitCount; got != 0 {
		t.Fatalf("初始 REQ-002 commit_count=%d 期望 0", got)
	}
	_ = gitCommitFile(t, root, "b.txt", "feat: REQ-002 second", "2026-12-20T11:00:00Z")
	page2, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage second: %v", err)
	}
	if got := findRow(t, page2.Reqs, "REQ-002").CommitCount; got != 0 {
		t.Errorf("缓存期内 HEAD 前进后 REQ-002 commit_count=%d 期望仍为 0（TTL 10s 内返回旧缓存）：主体行为与注释一致；[OBS-P3] 影响=Web 读层在 10 秒窗口内看不到新提交（纯 git 提交无 hook 事件时），属已知取舍", got)
	} else {
		t.Logf("[OBS-P3] 10 秒 TTL 缓存期内 HEAD 前进仍返回旧结果（REQ-002 暂不可见），过期后重取")
	}
	key := CanonicalRoot(root)
	gitCacheMu.Lock()
	if e, ok := gitCache[key]; ok {
		e.expire = time.Now().Add(-time.Second)
	} else {
		t.Errorf("gitCache 缺缓存条目 key=%q（现有=%v）", key, len(gitCache))
	}
	gitCacheMu.Unlock()
	page3, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage third: %v", err)
	}
	if got := findRow(t, page3.Reqs, "REQ-002").CommitCount; got != 1 {
		t.Errorf("缓存过期后 REQ-002 commit_count=%d 期望 1", got)
	}
	if got := findRow(t, page3.Reqs, "REQ-001").CommitCount; got != 1 {
		t.Errorf("缓存过期后 REQ-001 commit_count=%d 期望 1", got)
	}
}

// TestDestructive2GitCommitsCacheFailureRecovery git 失败不污染缓存：失败一次后
// 恢复，下一次调用应重新执行 git 并返回正确提交，而非返回空缓存。
func TestDestructive2GitCommitsCacheFailureRecovery(t *testing.T) {
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	root := t.TempDir()
	sha := strings.Repeat("e", 40)
	payload := sha + "\x011700000000\x01feat: REQ-001 recovered\n"
	var fail bool
	n := stubGitCommand(t, func(ctx context.Context, args ...string) ([]byte, error) {
		if fail {
			return nil, fmt.Errorf("git 不可用")
		}
		return []byte(payload), nil
	})
	fail = true
	if got := loadGitCommits(root); got != nil {
		t.Fatalf("失败应返回 nil: %+v", got)
	}
	fail = false
	got := loadGitCommits(root)
	if len(got) != 1 || got[0].SHA != sha {
		t.Errorf("失败后恢复：loadGitCommits=%+v 期望 1 条 %s（失败不得缓存）", got, sha)
	}
	if got := atomic.LoadInt32(n); got != 2 {
		t.Errorf("失败+成功应共调 git 2 次，实际 %d", got)
	}
}

func d2ReadOnlyScalarInt(t *testing.T, dbPath, query string, args ...any) int64 {
	t.Helper()
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	var n int64
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("查询 %q: %v", query, err)
	}
	return n
}

func d2ReadOnlyScalarStr(t *testing.T, dbPath, query string, args ...any) string {
	t.Helper()
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	var s string
	if err := db.QueryRow(query, args...).Scan(&s); err != nil {
		t.Fatalf("查询 %q: %v", query, err)
	}
	return s
}

// TestDestructive2TimelinePaginationWithAnchors 补入零结果锚点后时间线 seq
// 严格单调、锚点 seq 等于事件 seq 字面值、before_seq 连续翻页不重不漏、
// kinds=test_run 过滤翻页一致。
func TestDestructive2TimelinePaginationWithAnchors(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("时间线需求", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tc1, err := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	tc2, err := st.AddTest(rid, "用例二", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTest(rid, "人工用例", "manual", "", "rc=0"); err != nil {
		t.Fatal(err)
	}
	// 轮次 1：两条结果
	if err := st.RecordTestRun(&TestRun{
		ID: "run:one", Ts: "2026-12-25T01:00:00.000000000Z", Commit: "aaa1111",
		Scope: RunScopeFull, Trigger: TriggerCLI, Total: 2, Pass: 1, Fail: 1,
		Results: []TestResult{
			{TestID: tc1, Status: TestStatusPass, RC: 0},
			{TestID: tc2, Status: TestStatusFail, RC: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// 轮次 2：零结果（全人工跳过）→ 锚点事件
	if err := st.RecordTestRun(&TestRun{
		ID: "run:two", Ts: "2026-12-25T02:00:00.000000000Z", Commit: "bbb2222",
		Scope: RunScopeFull, Trigger: TriggerVerify, Total: 1, Skipped: 1,
	}); err != nil {
		t.Fatal(err)
	}
	// 轮次 3：一条结果
	if err := st.RecordTestRun(&TestRun{
		ID: "run:three", Ts: "2026-12-25T03:00:00.000000000Z", Commit: "ccc3333",
		Scope: RunScopeFull, Trigger: TriggerCLI, Total: 1, Pass: 1,
		Results: []TestResult{{TestID: tc1, Status: TestStatusPass, RC: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	// 普通事件（未进 tests 轮次）
	insertEventRaw(t, st, "2026-12-25T02:30:00.000000000Z", "note", rid, rid, "note:page", `{"text":"分页备注"}`)

	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Runs) != 3 {
		t.Fatalf("runs=%d 期望 3: %+v", len(page.Runs), page.Runs)
	}
	minRunSeq := func(runID string) int64 {
		return d2ReadOnlyScalarInt(t, st.Path(),
			`SELECT MIN(seq) FROM events WHERE kind='test_run' AND (dedup_key=? OR dedup_key LIKE ?)`,
			"testrun:"+runID, "testrun:%:"+runID)
	}
	anchorSeq := d2ReadOnlyScalarInt(t, st.Path(), `SELECT seq FROM events WHERE dedup_key=?`, "testrun:run:two")
	if anchorSeq <= 0 {
		t.Fatalf("锚点事件 seq=%d 应 >0", anchorSeq)
	}
	// 锚点 payload 字段交叉核对
	var anchorPayload string
	db, err := OpenReadOnly(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT payload FROM events WHERE dedup_key=?`, "testrun:run:two").Scan(&anchorPayload); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	var ap map[string]any
	if err := json.Unmarshal([]byte(anchorPayload), &ap); err != nil {
		t.Fatalf("锚点 payload 非法: %v", err)
	}
	if ap["run_id"] != "run:two" || ap["commit"] != "bbb2222" || ap["total"] != float64(1) || ap["scope"] != RunScopeFull || ap["trigger"] != TriggerVerify || ap["status"] != "" {
		t.Errorf("锚点 payload 字段不符: %v", ap)
	}

	full, err := ReadTraceTimeline(st.Path(), "", 200, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline full: %v", err)
	}
	if len(full.Items) != 8 { // 5 非轮次事件 + 3 轮次
		t.Errorf("时间线总条数=%d 期望 8（5 普通事件 + 3 轮次）: %+v", len(full.Items), full.Items)
	}
	for i, it := range full.Items {
		if it.Seq <= 0 {
			t.Errorf("时间线[%d] seq=%d 应 >0: %+v", i, it.Seq, it)
		}
		// 现行契约：按 (ts DESC, seq DESC) 排序（轮次锚点事件的 ts 晚于同库
		// 更早写入的事件，seq 不保证单调）。
		if i > 0 && !d2TimelineAfter(full.Items[i-1], it) {
			t.Errorf("时间线非 (ts, seq) 降序: [%d]=(%s,%d) [%d]=(%s,%d)", i-1, full.Items[i-1].Ts, full.Items[i-1].Seq, i, it.Ts, it.Seq)
		}
	}
	wantRunText := map[string]string{
		"run:one":   "第 1 轮 1/2 通过（手动）",
		"run:two":   "第 2 轮 0/0 通过（验收重跑）",
		"run:three": "第 3 轮 1/1 通过（手动）",
	}
	for _, r := range page.Runs {
		var found bool
		for _, it := range full.Items {
			if it.Kind == "test_run" && it.Round == r.Round {
				found = true
				if it.ItemID != "" {
					t.Errorf("轮次 %d 时间线条目 ItemID=%q 期望空串", r.Round, it.ItemID)
				}
				if wantSeq := minRunSeq(r.ID); it.Seq != wantSeq {
					t.Errorf("轮次 %s 时间线 seq=%d 期望事件最小 seq=%d", r.ID, it.Seq, wantSeq)
				}
				if it.Text != wantRunText[r.ID] {
					t.Errorf("轮次 %s 时间线正文=%q 期望 %q", r.ID, it.Text, wantRunText[r.ID])
				}
			}
		}
		if !found {
			t.Errorf("时间线缺轮次 %s（Round=%d）: %+v", r.ID, r.Round, full.Items)
		}
	}
	// run:two 的 seq 必须等于锚点事件 seq 字面值
	runTwoSeq := minRunSeq("run:two")
	if runTwoSeq != anchorSeq {
		t.Errorf("run:two 时间线 seq=%d 期望锚点事件 seq=%d", runTwoSeq, anchorSeq)
	}

	paginate := func(limit int, kinds string) ([]TraceTimelineItem, int) {
		var got []TraceTimelineItem
		before := int64(0)
		beforeTs := ""
		pages := 0
		for ; pages < 50; pages++ {
			pg, perr := ReadTraceTimeline(st.Path(), kinds, limit, before, beforeTs)
			if perr != nil {
				t.Fatalf("ReadTraceTimeline limit=%d before=(%s,%d): %v", limit, beforeTs, before, perr)
			}
			if len(pg.Items) > limit {
				t.Fatalf("单页 %d 条超过 limit=%d", len(pg.Items), limit)
			}
			for i, it := range pg.Items {
				if before > 0 || beforeTs != "" {
					if !d2TimelineAfter(TraceTimelineItem{Seq: before, Ts: beforeTs}, it) {
						t.Fatalf("游标 (%s,%d) 未严格晚于本条 (%s,%d)", beforeTs, before, it.Ts, it.Seq)
					}
				}
				if i > 0 && !d2TimelineAfter(pg.Items[i-1], it) {
					t.Fatalf("页内非 (ts, seq) 降序: (%s,%d) 不晚于 (%s,%d)", pg.Items[i-1].Ts, pg.Items[i-1].Seq, it.Ts, it.Seq)
				}
				got = append(got, it)
			}
			if !pg.More {
				break
			}
			if len(pg.Items) == 0 {
				t.Fatalf("more=true 但空页 before=(%s,%d)", beforeTs, before)
			}
			before = pg.Items[len(pg.Items)-1].Seq
			beforeTs = pg.Items[len(pg.Items)-1].Ts
		}
		if pages >= 50 {
			t.Fatalf("翻页未收敛（limit=%d kinds=%q）", limit, kinds)
		}
		return got, pages
	}
	fullSeqs := make([]int64, len(full.Items))
	for i, it := range full.Items {
		fullSeqs[i] = it.Seq
	}
	for _, limit := range []int{1, 2, 5} {
		got, _ := paginate(limit, "")
		if len(got) != len(full.Items) {
			t.Errorf("limit=%d 翻页合计=%d 期望 %d（漏或重）", limit, len(got), len(full.Items))
			continue
		}
		for i := range got {
			if got[i].Seq != fullSeqs[i] || got[i].Kind != full.Items[i].Kind {
				t.Errorf("limit=%d 翻页第 %d 条=%+v 期望 seq=%d kind=%s", limit, i, got[i], fullSeqs[i], full.Items[i].Kind)
				break
			}
		}
	}
	// kinds=test_run 过滤翻页
	gotRun, _ := paginate(1, "test_run")
	if len(gotRun) != 3 {
		t.Errorf("kinds=test_run 翻页合计=%d 期望 3: %+v", len(gotRun), gotRun)
	} else {
		for i, it := range gotRun {
			if it.Kind != "test_run" || it.Round != 3-i {
				t.Errorf("kinds=test_run 翻页第 %d 条异常: %+v", i, it)
			}
		}
	}
}

// d2TimelineAfter 游标/顺序判定：a 严格晚于 b（按 (ts, seq) 字典序）。
func d2TimelineAfter(a, b TraceTimelineItem) bool {
	at, bt := parseTraceTs(a.Ts), parseTraceTs(b.Ts)
	return at.After(bt) || (at.Equal(bt) && a.Seq > b.Seq)
}

// TestDestructive2EventTextStoreLevel test/test_update 事件端到端：挂到用例所属
// 功能点；用例没有所属功能点（req_id 空 / 用例行不存在）时不产生可点编号，且
// 不混入功能点变化记录。
func TestDestructive2EventTextStoreLevel(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	tc, err := st.AddTest(rid, "用例一", "auto", "true", "rc=0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTest(tc, TestUpdate{HasTitle: true, Title: "用例一改"}); err != nil {
		t.Fatal(err)
	}
	// 无所属功能点的用例（req_id 空）与不存在的用例
	if _, err := st.db.Exec(`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at)
		VALUES('TC-900','','孤儿用例','manual','','','pending','2026-12-25T00:00:00Z','2026-12-25T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	insertEventRaw(t, st, "2026-12-25T00:00:01.000000000Z", "test", "TC-900", "TC-900", "test:TC-900", `{"title":"孤儿用例"}`)
	insertEventRaw(t, st, "2026-12-25T00:00:02.000000000Z", "test", "TC-998", "TC-998", "test:TC-998", `{"title":"不存在用例"}`)
	insertEventRaw(t, st, "2026-12-25T00:00:03.000000000Z", "test_update", "TC-998", "TC-998", "testupdate:TC-998", `{"title":"不存在用例改"}`)

	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	if len(page.Tests) != 2 {
		t.Errorf("ReadTracePage tests=%d 期望 2（TC-001 + TC-900）: %+v", len(page.Tests), page.Tests)
	}
	seen := map[string]TraceTimelineItem{}
	tl, err := ReadTraceTimeline(st.Path(), "", 100, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	for _, it := range tl.Items {
		if it.Kind == "test" || it.Kind == "test_update" {
			seen[it.Kind+":"+it.ItemID] = it
		}
	}
	checkIDs := func(key string, want []string, forbid string) {
		t.Helper()
		it, ok := seen[key]
		if !ok {
			t.Fatalf("时间线缺事件 %s（现有: %v）", key, seen)
		}
		if strings.Join(it.ItemIDs, ",") != strings.Join(want, ",") {
			t.Errorf("%s ItemIDs=%v 期望 %v（text=%q）", key, it.ItemIDs, want, it.Text)
		}
		if forbid != "" && containsString(it.ItemIDs, forbid) {
			t.Errorf("%s 不应产生可点编号 %q: %v", key, forbid, it.ItemIDs)
		}
	}
	checkIDs("test:"+tc, []string{rid}, "")
	checkIDs("test_update:"+tc, []string{rid}, "")
	checkIDs("test:TC-900", []string{}, "TC-900")
	checkIDs("test:TC-998", []string{}, "TC-998")
	checkIDs("test_update:TC-998", []string{}, "TC-998")
	if got := seen["test:"+tc].Text; got != "新建用例 "+tc+" 用例一" {
		t.Errorf("test 事件正文=%q", got)
	}
	if got := seen["test_update:"+tc].Text; got != "更新用例 "+tc {
		t.Errorf("test_update 事件正文=%q", got)
	}

	detail, err := ReadTraceReqDetail(st.Path(), rid)
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	var testRows, updRows int
	for _, ch := range detail.Changes {
		switch ch.Kind {
		case "test":
			testRows++
			if !strings.Contains(ch.Text, tc) {
				t.Errorf("REQ-001 变化记录混入非本需求用例: %q", ch.Text)
			}
		case "test_update":
			updRows++
			if !strings.Contains(ch.Text, tc) {
				t.Errorf("REQ-001 变化记录混入非本需求用例更新: %q", ch.Text)
			}
		}
	}
	if testRows != 1 || updRows != 1 {
		t.Errorf("REQ-001 变化记录 test=%d test_update=%d 期望 1/1: %+v", testRows, updRows, detail.Changes)
	}
}

// TestDestructive2ReadLayerWorktree .git 为文件的 worktree 作为项目根时，读层
// git 历史补全（loadGitCommits / ReadTracePage）能取到分支与基础提交。
func TestDestructive2ReadLayerWorktree(t *testing.T) {
	skipIfNoGit(t)
	resetGitCommitsCache()
	t.Cleanup(resetGitCommitsCache)
	base := t.TempDir()
	isolateGitEnv(t, base)
	repo := filepath.Join(base, "main")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	initGitRepo(t, repo)
	_ = gitCommitFile(t, repo, "a.txt", "feat: REQ-001 main", "2026-12-20T10:00:00Z")
	wt := filepath.Join(base, "wt dir")
	runGitTest(t, repo, nil, "worktree", "add", "-q", "-b", "wt-branch", wt, "HEAD")
	if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, wt, nil, "add", "-A")
	env := []string{"GIT_AUTHOR_DATE=2026-12-21T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-21T10:00:00Z"}
	runGitTest(t, wt, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "commit", "-q", "-m", "feat: REQ-002 wt")
	st, _, _ := newTestStore(t)
	dtSetStoreRoot(t, st, wt)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddReq("需求二", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage(worktree): %v", err)
	}
	if got := findRow(t, page.Reqs, "REQ-001").CommitCount; got != 1 {
		t.Errorf("[FINDING-P2] worktree 根读层 REQ-001 commit_count=%d 期望 1（.git 文件场景 git 补全失效）", got)
	}
	if got := findRow(t, page.Reqs, "REQ-002").CommitCount; got != 1 {
		t.Errorf("[FINDING-P2] worktree 根读层 REQ-002 commit_count=%d 期望 1", got)
	}
	d, err := ReadTraceReqDetail(st.Path(), "REQ-002")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail(worktree): %v", err)
	}
	if len(d.Commits) != 1 || !dtSameSet(d.Commits[0].Files, []string{"b.txt"}) {
		t.Errorf("worktree 根详情 REQ-002 commits=%+v 期望 1 条含 b.txt", d.Commits)
	}
}
