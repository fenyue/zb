package ledger

// 台账读层 git 补全破坏性测试（REQ-019）：loadGitCommits / gitShowFiles /
// isFullSHA / mergeItems / countTraceCommits / commitsAdd 及 loadTraceCore 接线。
// 假根零真实环境：临时 git 仓/台账库一律 t.TempDir；含假 git 可执行文件超时测试。

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// init 假 git 模式：测试进程把自身复制为临时目录里的 git(.exe)，子进程启动时
// 由本 init 接管（在 testing.Main 之前），按环境变量心跳/写 PID/睡眠。
func init() {
	sleepSec := os.Getenv("ZB_DESTRUCTIVE_FAKE_GIT_SLEEP")
	if sleepSec == "" {
		return
	}
	if pf := os.Getenv("ZB_DESTRUCTIVE_FAKE_GIT_PIDFILE"); pf != "" {
		_ = os.WriteFile(pf, []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	hb := os.Getenv("ZB_DESTRUCTIVE_FAKE_GIT_HEARTBEAT")
	n, _ := strconv.Atoi(sleepSec)
	if n <= 0 {
		n = 30
	}
	for i := 0; i < n*10; i++ {
		if hb != "" {
			_ = os.WriteFile(hb, []byte(strconv.Itoa(i)), 0o644)
		}
		time.Sleep(100 * time.Millisecond)
	}
	os.Exit(0)
}

const dtHex40 = "0123456789abcdef0123456789abcdef01234567"

func dtSameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	aa := append([]string(nil), a...)
	bb := append([]string(nil), b...)
	sort.Strings(aa)
	sort.Strings(bb)
	for i := range aa {
		if aa[i] != bb[i] {
			return false
		}
	}
	return true
}

func dtIsolateGitConfig(t *testing.T) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// dtCommitFiles 写多个文件并提交（空格/中文/40hex 文件名均可），返回完整 sha。
func dtCommitFiles(t *testing.T, dir string, names []string, subject, date string) string {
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

// dtGitRawCommit 绕过 git 的消息编码/清理，直写 commit 对象（可含 \x01/非法
// UTF-8/CRLF/多行），并更新 HEAD 指向。
func dtGitRawCommit(t *testing.T, dir, message, parent string) string {
	t.Helper()
	tree := runGitTest(t, dir, nil, "write-tree")
	var b strings.Builder
	fmt.Fprintf(&b, "tree %s\n", tree)
	if parent != "" {
		fmt.Fprintf(&b, "parent %s\n", parent)
	}
	b.WriteString("author test <test@example.com> 1766560000 +0000\n")
	b.WriteString("committer test <test@example.com> 1766560000 +0000\n\n")
	b.WriteString(message)
	cmd := exec.Command("git", "-C", dir, "hash-object", "-t", "commit", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(b.String())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hash-object raw commit: %v\n%s", err, out)
	}
	sha := strings.TrimSpace(string(out))
	runGitTest(t, dir, nil, "update-ref", "HEAD", sha)
	return sha
}

// dtFastImportRepo 用 git fast-import 快速造 n 个线性提交（每个提交改 f.txt，
// 标记 REQ-001），HEAD 指向 refs/heads/main。
func dtFastImportRepo(t *testing.T, n int, subjectFmt string) string {
	t.Helper()
	repo := t.TempDir()
	runGitTest(t, repo, nil, "init", "-q")
	var b strings.Builder
	for i := 1; i <= n; i++ {
		msg := fmt.Sprintf(subjectFmt, i) + "\n"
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

func dtSetStoreRoot(t *testing.T, st *Store, root string) {
	t.Helper()
	if _, err := st.db.Exec(`UPDATE meta SET value=? WHERE key='project_root'`, CanonicalRoot(root)); err != nil {
		t.Fatalf("更新 meta.project_root: %v", err)
	}
}

func dtKillPID(pid int) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func dtFindCI(t *testing.T, cis []*commitInfo, sha string) *commitInfo {
	t.Helper()
	for _, ci := range cis {
		if ci.SHA == sha {
			return ci
		}
	}
	t.Fatalf("loadGitCommits 缺提交 %s（共 %d 条）", sha, len(cis))
	return nil
}

// TestDestructiveIsFullSHA 40 位十六进制判定表。
func TestDestructiveIsFullSHA(t *testing.T) {
	if len(dtHex40) != 40 {
		t.Fatalf("夹具常量长度=%d 期望 40", len(dtHex40))
	}
	cases := []struct {
		in   string
		want bool
	}{
		{dtHex40, true},
		{strings.ToUpper(dtHex40), true},
		{dtHex40[:39], false},
		{dtHex40 + "0", false},
		{"g" + dtHex40[1:], false},
		{dtHex40 + " ", false},
		{" " + dtHex40, false},
		{"", false},
		{strings.Repeat("0", 40), true},
		{"中文中文中文中文中文中文中文中文中文中文中文中文中文中文", false},
	}
	for _, tc := range cases {
		if got := isFullSHA(tc.in); got != tc.want {
			t.Errorf("isFullSHA(%q)=%v 期望 %v", tc.in, got, tc.want)
		}
	}
}

// TestDestructiveGitShowFilesFortyHexFilename 40 位 hex 文件名被当成新提交头。
func TestDestructiveGitShowFilesFortyHexFilename(t *testing.T) {
	skipIfNoGit(t)
	repo := t.TempDir()
	initGitRepo(t, repo)
	sha := dtCommitFiles(t, repo, []string{dtHex40, "a.txt"}, "feat: REQ-001 40hex 文件名", "2026-12-25T10:00:00Z")
	res := gitShowFiles(repo, []string{sha})
	got := res[sha]
	want := []string{dtHex40, "a.txt"}
	if !dtSameSet(got, want) {
		t.Errorf("[FINDING-P2] 40 位 hex 文件名被 isFullSHA 当成新提交头，真实提交 Files 丢失: want=%q actual=%q 全部映射=%v（最小修正：git show 加 -z 用 NUL 分段，或仅信任按请求 SHA 集合的输出头）", want, got, res)
	}
	// 接口二影响：ReadTraceReqDetail 的 commits[].files 同样丢文件。
	st, _, _ := newTestStore(t)
	dtSetStoreRoot(t, st, repo)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	d, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if len(d.Commits) != 1 {
		t.Fatalf("REQ-001 commits=%d 期望 1", len(d.Commits))
	}
	if !dtSameSet(d.Commits[0].Files, want) {
		t.Errorf("[FINDING-P2] Detail Files 丢失: want=%q actual=%q", want, d.Commits[0].Files)
	}
}

// TestDestructiveGitShowFilesChineseQuotePath 默认 core.quotePath 下中文路径
// 被 git 输出为 C 转义带引号串，读层原样当文件名返回。
func TestDestructiveGitShowFilesChineseQuotePath(t *testing.T) {
	skipIfNoGit(t)
	dtIsolateGitConfig(t)
	repo := t.TempDir()
	initGitRepo(t, repo)
	const cn = "中文文件.txt"
	sha := dtCommitFiles(t, repo, []string{"a.txt", cn}, "feat: REQ-001 中文文件名", "2026-12-25T10:00:00Z")
	res := gitShowFiles(repo, []string{sha})
	got := res[sha]
	want := []string{"a.txt", cn}
	if !dtSameSet(got, want) {
		t.Errorf("[FINDING-P2] 默认 core.quotePath=true 时 gitShowFiles 返回 C 转义引号路径: want=%q actual=%q（最小修正：git 参数加 -c core.quotePath=false，或 -z 按 NUL 解析）", want, got)
	}
}

// TestDestructiveGitShowFilesMergeCommit merge 提交默认不输出文件清单 →
// Files 为空数组（读层合理需要带入文件，建议 --diff-merges=first-parent）。
func TestDestructiveGitShowFilesMergeCommit(t *testing.T) {
	skipIfNoGit(t)
	repo := t.TempDir()
	initGitRepo(t, repo)
	dtCommitFiles(t, repo, []string{"base.txt"}, "init: 基础", "2026-12-20T10:00:00Z")
	baseBranch := runGitTest(t, repo, nil, "symbolic-ref", "--short", "HEAD")
	runGitTest(t, repo, nil, "checkout", "-q", "-b", "feature")
	dtCommitFiles(t, repo, []string{"b.txt"}, "feat: REQ-001 分支改动", "2026-12-21T10:00:00Z")
	runGitTest(t, repo, nil, "checkout", "-q", baseBranch)
	dtCommitFiles(t, repo, []string{"c.txt"}, "chore: 主干改动", "2026-12-21T11:00:00Z")
	const mergeSubj = "merge: REQ-001 合并"
	env := []string{"GIT_AUTHOR_DATE=2026-12-22T10:00:00Z", "GIT_COMMITTER_DATE=2026-12-22T10:00:00Z"}
	runGitTest(t, repo, env, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "feature", "-m", mergeSubj)
	mergeSHA := runGitTest(t, repo, nil, "rev-parse", "HEAD")

	res := gitShowFiles(repo, []string{mergeSHA})
	got := res[mergeSHA]
	if len(got) == 0 || !dtSameSet(got, []string{"b.txt"}) {
		t.Errorf("[FINDING-P2] merge 提交 Files 为空/缺失带入文件: actual=%q 期望 [b.txt]（git show 默认不输出 merge diff；最小修正：加 --diff-merges=first-parent 或 -m --first-parent）", got)
	}
	// 接口二影响
	st, _, _ := newTestStore(t)
	dtSetStoreRoot(t, st, repo)
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	d, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	var mergeCommit *TraceReqCommit
	for i := range d.Commits {
		if d.Commits[i].SHA == mergeSHA {
			mergeCommit = &d.Commits[i]
			break
		}
	}
	if mergeCommit == nil {
		t.Fatalf("detail 缺 merge 提交 %s（commits=%+v）", mergeSHA, d.Commits)
	}
	if mergeCommit.Files == nil {
		t.Errorf("merge Files 为 nil，期望非 nil 空数组或 [b.txt]")
	}
	if len(mergeCommit.Files) == 0 {
		t.Errorf("[FINDING-P2] 接口二 merge 提交 files=%v（空数组），看不到带入的 b.txt", mergeCommit.Files)
	}
}

// TestDestructiveGitShowFilesArgvLimit 大量 SHA 一次传给 git show 在 Windows
// 超过 32767 字符命令行上限 → 整批返回 nil（所有提交 Files 全丢）。
func TestDestructiveGitShowFilesArgvLimit(t *testing.T) {
	skipIfNoGit(t)
	const n = 900
	repo := dtFastImportRepo(t, n, "feat: REQ-001 argv #%d")
	shas := strings.Fields(runGitTest(t, repo, nil, "rev-list", "HEAD"))
	if len(shas) != n {
		t.Fatalf("rev-list=%d 期望 %d", len(shas), n)
	}
	res := gitShowFiles(repo, shas)
	if res == nil {
		t.Fatalf("[FINDING-P2] gitShowFiles(%d 个 SHA) 返回 nil：参数长度约 %d 字符，Windows CreateProcess 上限 32767（Linux 可达 2MB，跨平台不对称）；整批文件丢失。最小修正：按批分片（如每批 100 个 SHA）或 stdin --batch", len(shas), len(shas)*41)
	}
	if len(res) != n {
		t.Errorf("gitShowFiles 返回 %d 个提交条目，期望 %d", len(res), n)
	}
	bad := 0
	for _, s := range shas {
		if !dtSameSet(res[s], []string{"f.txt"}) {
			bad++
		}
	}
	if bad != 0 {
		t.Errorf("gitShowFiles 有 %d 个提交缺失 f.txt（示例 %s -> %q）", bad, shas[0], res[shas[0]])
	}
}

// TestDestructiveLoadGitCommitsTruncation 仓库 5005 提交 → -n 5000 截断，最旧
// 5 条静默缺失（锁定当前上限行为）。
func TestDestructiveLoadGitCommitsTruncation(t *testing.T) {
	skipIfNoGit(t)
	const total = 5005
	repo := dtFastImportRepo(t, total, "feat: REQ-001 #%d")
	if got := strings.TrimSpace(runGitTest(t, repo, nil, "rev-list", "--count", "HEAD")); got != strconv.Itoa(total) {
		t.Fatalf("夹具提交数=%s 期望 %d", got, total)
	}
	cis := loadGitCommits(repo)
	if len(cis) != 5000 {
		t.Fatalf("loadGitCommits 条数=%d 期望 5000（-n 5000 上限）", len(cis))
	}
	seen := make(map[string]bool, len(cis))
	for _, ci := range cis {
		seen[ci.Subject] = true
		if !ci.FromGit || strings.Join(ci.Items, ",") != "REQ-001" {
			t.Fatalf("commitInfo 字段异常: %+v", ci)
		}
	}
	if !seen["feat: REQ-001 #5005"] || !seen["feat: REQ-001 #6"] {
		t.Errorf("截断窗口不对: 应含 #6..#5005（实际缺 #5005=%v #6=%v）", !seen["feat: REQ-001 #5005"], !seen["feat: REQ-001 #6"])
	}
	for i := 1; i <= 5; i++ {
		if seen[fmt.Sprintf("feat: REQ-001 #%d", i)] {
			t.Errorf("截断后不应包含最旧提交 #%d", i)
		}
	}
	t.Logf("[OBS-P3] 5005 提交仓库 loadGitCommits 只返回最新 5000 条，最旧 5 条静默缺失（无提示；repo 当前仅几百提交，低危）")
}

// TestDestructiveGitRootVariants 各种异常 root：都不 panic、ReadTracePage 不返回 error。
func TestDestructiveGitRootVariants(t *testing.T) {
	skipIfNoGit(t)

	t.Run("空仓库零提交", func(t *testing.T) {
		st, _, root := newTestStore(t)
		initGitRepo(t, root)
		if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
		page, err := ReadTracePage(st.Path())
		if err != nil {
			t.Fatalf("空仓库 ReadTracePage: %v", err)
		}
		row := findRow(t, page.Reqs, "REQ-001")
		if row.CommitCount != 0 || page.Counts.Commits != 0 {
			t.Errorf("空仓库 commit_count=%d counts.commits=%d 期望 0/0", row.CommitCount, page.Counts.Commits)
		}
	})

	t.Run("root 是文件而非目录", func(t *testing.T) {
		st, _, _ := newTestStore(t)
		f := filepath.Join(t.TempDir(), "plain.txt")
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		dtSetStoreRoot(t, st, f)
		if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadTracePage(st.Path()); err != nil {
			t.Fatalf("root=文件 ReadTracePage: %v", err)
		}
		if got := loadGitCommits(f); got != nil {
			t.Errorf("root=文件 loadGitCommits=%v 期望 nil", got)
		}
	})

	t.Run("root 不存在", func(t *testing.T) {
		st, _, _ := newTestStore(t)
		missing := filepath.Join(t.TempDir(), "no-such-root")
		dtSetStoreRoot(t, st, missing)
		if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadTracePage(st.Path()); err != nil {
			t.Fatalf("root 不存在 ReadTracePage: %v", err)
		}
	})

	t.Run("root 含空格中文引号", func(t *testing.T) {
		name := "sp ace 中文 'q'"
		if runtime.GOOS != "windows" {
			name = `sp ace 中文 "q" 'r'`
		}
		root := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		st, _, _ := newTestStore(t)
		dtSetStoreRoot(t, st, root)
		initGitRepo(t, root)
		dtCommitFiles(t, root, []string{"a.txt"}, "feat: REQ-001 特殊路径", "2026-12-25T10:00:00Z")
		if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
		page, err := ReadTracePage(st.Path())
		if err != nil {
			t.Fatalf("特殊根 ReadTracePage: %v", err)
		}
		row := findRow(t, page.Reqs, "REQ-001")
		if row.CommitCount != 1 {
			t.Errorf("特殊根 commit_count=%d 期望 1（git 补全失效）", row.CommitCount)
		}
		d, err := ReadTraceReqDetail(st.Path(), "REQ-001")
		if err != nil {
			t.Fatalf("特殊根 ReadTraceReqDetail: %v", err)
		}
		if len(d.Commits) != 1 || !dtSameSet(d.Commits[0].Files, []string{"a.txt"}) {
			t.Errorf("特殊根详情异常: commits=%+v", d.Commits)
		}
	})

	t.Run("浅克隆 depth=1", func(t *testing.T) {
		// 等价 depth=1 浅仓：单提交 + .git/shallow 边界（与真浅克隆同一状态；
		// git rev-parse --is-shallow-repository=true）。真 `git clone --depth 1
		// file://…` 在本机 Go 测试环境会偶发 msys sh NtCreateDirectoryObject
		// 0xC0000022（Bash 直跑同命令 rc=0），故直接手工构造浅边界防假红。
		dest := t.TempDir()
		initGitRepo(t, dest)
		dtCommitFiles(t, dest, []string{"b.txt"}, "feat: REQ-002 newer", "2026-12-21T10:00:00Z")
		headSHA := runGitTest(t, dest, nil, "rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(dest, ".git", "shallow"), []byte(headSHA+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(runGitTest(t, dest, nil, "rev-parse", "--is-shallow-repository")); got != "true" {
			t.Fatalf("--is-shallow-repository=%s 期望 true", got)
		}
		if cnt := strings.TrimSpace(runGitTest(t, dest, nil, "rev-list", "--count", "HEAD")); cnt != "1" {
			t.Fatalf("浅克隆提交数=%s 期望 1", cnt)
		}
		st, _, _ := newTestStore(t)
		dtSetStoreRoot(t, st, dest)
		r1, err := st.AddReq("需求一", "用户", "doing", "", "")
		if err != nil {
			t.Fatal(err)
		}
		r2, err := st.AddReq("需求二", "用户", "doing", "", "")
		if err != nil {
			t.Fatal(err)
		}
		page, err := ReadTracePage(st.Path())
		if err != nil {
			t.Fatalf("浅克隆 ReadTracePage: %v", err)
		}
		if got := findRow(t, page.Reqs, r1).CommitCount; got != 0 {
			t.Errorf("浅克隆 REQ-001(旧提交) commit_count=%d 期望 0（浅历史天然缺失）", got)
		}
		if got := findRow(t, page.Reqs, r2).CommitCount; got != 1 {
			t.Errorf("浅克隆 REQ-002(HEAD) commit_count=%d 期望 1", got)
		}
	})

	t.Run("git 不在 PATH", func(t *testing.T) {
		st, _, root := newTestStore(t)
		initGitRepo(t, root)
		dtCommitFiles(t, root, []string{"a.txt"}, "feat: REQ-001 git 提交", "2026-12-25T10:00:00Z")
		if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
		const snap = "1111111111111111111111111111111111111111"
		if err := st.RecordCommit(snap, 1700000000, "feat: REQ-001 快照", "sess-dt", []string{"a.go"}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", "")
		if _, err := exec.LookPath("git"); err == nil {
			t.Fatalf("PATH 置空后仍能找到 git，模拟无效")
		}
		if got := loadGitCommits(root); got != nil {
			t.Errorf("PATH 置空后 loadGitCommits=%v 期望 nil", got)
		}
		page, err := ReadTracePage(st.Path())
		if err != nil {
			t.Fatalf("PATH 置空 ReadTracePage: %v", err)
		}
		row := findRow(t, page.Reqs, "REQ-001")
		if row.CommitCount != 1 {
			t.Errorf("PATH 置空 commit_count=%d 期望 1（仅快照提交）", row.CommitCount)
		}
	})
}

// TestDestructiveGitSubjectBytes 提交标题字节形态：中文原样、\x01 不破坏分段、
// 非法 UTF-8 不 panic 且 JSON 序列化合法、CRLF 被 git %s 折进标题并带出多记号。
func TestDestructiveGitSubjectBytes(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	initGitRepo(t, root)
	for i := 1; i <= 5; i++ {
		if _, err := st.AddReq(fmt.Sprintf("需求%d", i), "用户", "doing", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	parent := ""
	mk := func(name, msg string) string {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, root, nil, "add", "-A")
		sha := dtGitRawCommit(t, root, msg, parent)
		parent = sha
		return sha
	}
	const (
		msgCN   = "feat: REQ-001 中文标题 🎉"
		msgX01  = "feat: REQ-002\x01tail"
		msgBad  = "feat: REQ-003 \xff\xfe bad"
		msgCRLF = "feat: REQ-004\r\nbodyline REQ-005"
		msgFold = "feat: REQ-004 bodyline REQ-005"
	)
	shaCN := mk("cn.txt", msgCN)
	shaX01 := mk("x01.txt", msgX01)
	shaBad := mk("bad.txt", msgBad)
	shaCRLF := mk("crlf.txt", msgCRLF)

	cis := loadGitCommits(root)
	cn := dtFindCI(t, cis, shaCN)
	if cn.Subject != msgCN || strings.Join(cn.Items, ",") != "REQ-001" {
		t.Errorf("中文标题失真: subject=%q items=%v", cn.Subject, cn.Items)
	}
	x01 := dtFindCI(t, cis, shaX01)
	if x01.Subject != msgX01 || strings.Join(x01.Items, ",") != "REQ-002" {
		t.Errorf("\\x01 标题被分段截断: subject=%q items=%v（期望含 \\x01 原样 + REQ-002）", x01.Subject, x01.Items)
	}
	bad := dtFindCI(t, cis, shaBad)
	if bad.Subject != msgBad || strings.Join(bad.Items, ",") != "REQ-003" {
		t.Errorf("非法 UTF-8 标题失真: subject=%q items=%v", bad.Subject, bad.Items)
	}
	crlf := dtFindCI(t, cis, shaCRLF)
	if crlf.Subject != msgFold || strings.Join(crlf.Items, ",") != "REQ-004,REQ-005" {
		t.Errorf("CRLF 标题实际=%q items=%v（预期 git %%s 折行成 %q 且两个记号都入 Items）", crlf.Subject, crlf.Items, msgFold)
	}

	// 非法 UTF-8 标题经接口二返回并在 HTTP JSON 序列化时不得失败（替换字符兜底）。
	dBad, err := ReadTraceReqDetail(st.Path(), "REQ-003")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail REQ-003: %v", err)
	}
	if len(dBad.Commits) != 1 || dBad.Commits[0].Subject != msgBad {
		t.Errorf("REQ-003 详情提交失真: %+v", dBad.Commits)
	}
	for name, v := range map[string]any{"detail": dBad} {
		b, jerr := json.Marshal(v)
		if jerr != nil || !json.Valid(b) {
			t.Errorf("%s JSON 序列化失败: err=%v valid=%v", name, jerr, json.Valid(b))
		}
	}
	dCN, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail REQ-001: %v", err)
	}
	if len(dCN.Commits) != 1 || dCN.Commits[0].Subject != msgCN {
		t.Errorf("REQ-001 中文标题详情失真: %+v", dCN.Commits)
	}
	b, jerr := json.Marshal(dCN)
	if jerr != nil || !json.Valid(b) || !strings.Contains(string(b), "中文标题") {
		t.Errorf("中文标题 JSON 失真: err=%v valid=%v", jerr, json.Valid(b))
	}
}

// TestDestructiveGitUnionOrderStable 同一提交被快照事件与 git 同时命中：
// Items 并集顺序稳定；并集新增条目在 commits 与 changes 的一致性。
func TestDestructiveGitUnionOrderStable(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	initGitRepo(t, root)
	const subject = "fix: REQ-001 BUG-001 REQ-003"
	sha := dtCommitFiles(t, root, []string{"u.txt"}, subject, "2026-12-22T10:00:00Z")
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

	db, err := OpenReadOnly(st.Path())
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer db.Close()
	c1, err := loadTraceCore(db, true)
	if err != nil {
		t.Fatalf("loadTraceCore: %v", err)
	}
	ci := c1.commitBySHA[sha]
	if ci == nil {
		t.Fatalf("commitBySHA 缺 %s", sha)
	}
	const wantOrder = "REQ-003,REQ-001,BUG-001"
	if got := strings.Join(ci.Items, ","); got != wantOrder {
		t.Errorf("并集顺序=%q 期望 %q（快照项在前+git 新项追加）", got, wantOrder)
	}
	if ci.FromGit {
		t.Errorf("同 sha 已有快照时 FromGit 应保持 false，实际 true")
	}
	if ci.Seq == 0 {
		t.Errorf("同 sha 已有快照时 Seq 应保留事件 seq，实际 0")
	}
	if n := countTraceCommits(c1.commits); n != 1 {
		t.Errorf("countTraceCommits=%d 期望 1", n)
	}
	c2, err := loadTraceCore(db, true)
	if err != nil {
		t.Fatalf("loadTraceCore 二次: %v", err)
	}
	if got := strings.Join(c2.commitBySHA[sha].Items, ","); got != wantOrder {
		t.Errorf("重复加载并集顺序不稳定: %q", got)
	}

	page1, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	page2, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage 二次: %v", err)
	}
	if !jsonEqual(page1, page2) {
		t.Errorf("重复 ReadTracePage 结果不一致")
	}
	if page1.Counts.Commits != 1 {
		t.Errorf("Counts.Commits=%d 期望 1", page1.Counts.Commits)
	}
	for _, id := range []string{"REQ-001", "REQ-003"} {
		if row := findRow(t, page1.Reqs, id); row.CommitCount != 1 {
			t.Errorf("%s commit_count=%d 期望 1", id, row.CommitCount)
		}
	}
	if row := findRow(t, page1.Bugs, "BUG-001"); row.CommitCount != 1 {
		t.Errorf("BUG-001 commit_count=%d 期望 1", row.CommitCount)
	}
	dReq, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("detail REQ-001: %v", err)
	}
	if len(dReq.Commits) != 1 || dReq.Commits[0].Via != "snapshot" {
		t.Errorf("REQ-001 commits=%+v 期望 1 条 via snapshot", dReq.Commits)
	}
	commitRows := 0
	for _, ch := range dReq.Changes {
		if ch.Kind == "commit" {
			commitRows++
		}
	}
	if commitRows != 1 {
		t.Errorf("REQ-001 changes commit 行=%d 期望 1", commitRows)
	}
	// BUG-001 经 git 并集获得关联：commits 可见，但 changes 是否同步？
	dBug, err := ReadTraceReqDetail(st.Path(), "BUG-001")
	if err != nil {
		t.Fatalf("detail BUG-001: %v", err)
	}
	if len(dBug.Commits) != 1 {
		t.Errorf("BUG-001 commits=%+v 期望 1（并集）", dBug.Commits)
	}
	bugCommitRows := 0
	for _, ch := range dBug.Changes {
		if ch.Kind == "commit" {
			bugCommitRows++
		}
	}
	if bugCommitRows != 1 {
		t.Errorf("[FINDING-P3] BUG-001 经并集出现在 commits[0]（%d 条）但 changes 缺 commit 行（%d 行）：buildChanges 用事件 payload.items 而非并集后的 Items，台账两处口径不一致。快照 payload.items 为 subject 记号真子集时触发；最小修正：buildChanges commit 分支/eventText 优先取 c.commitBySHA[e.Ref].Items", len(dBug.Commits), bugCommitRows)
	}
}

// TestDestructiveMergeItemsCountCommitsAdd 纯函数边界：并集不改入参/去重保序、
// 计数按 SHA 去重、短号冲突不覆盖先登记项。
func TestDestructiveMergeItemsCountCommitsAdd(t *testing.T) {
	a := []string{"REQ-001", "BUG-001"}
	b := []string{"BUG-001", "REQ-002", "REQ-001"}
	aCopy := append([]string(nil), a...)
	bCopy := append([]string(nil), b...)
	got := mergeItems(a, b)
	if strings.Join(got, ",") != "REQ-001,BUG-001,REQ-002" {
		t.Errorf("mergeItems=%q 期望 REQ-001,BUG-001,REQ-002", got)
	}
	if strings.Join(a, ",") != strings.Join(aCopy, ",") || strings.Join(b, ",") != strings.Join(bCopy, ",") {
		t.Errorf("mergeItems 修改了入参底层数组: a=%v b=%v", a, b)
	}
	if empty := mergeItems(nil, nil); empty == nil || len(empty) != 0 {
		t.Errorf("mergeItems(nil,nil)=%#v 期望非 nil 空切片", empty)
	}

	commits := []*commitInfo{
		{SHA: "aaaaaaa1111111111111111111111111111111111", Items: []string{"REQ-001"}},
		{SHA: "aaaaaaa1111111111111111111111111111111111", Items: []string{"REQ-002"}}, // 同 sha 计一次
		{SHA: "", Items: []string{"REQ-001"}},                                          // 空 sha 忽略
		{SHA: "bbbbbbb1111111111111111111111111111111111", Items: nil},                 // 无 Items 忽略
		{SHA: "ccccccc1111111111111111111111111111111111", Items: []string{"BUG-001"}},
	}
	if n := countTraceCommits(commits); n != 2 {
		t.Errorf("countTraceCommits=%d 期望 2", n)
	}

	c := &traceCore{commitBySHA: map[string]*commitInfo{}, commitByShort: map[string]*commitInfo{}}
	ci1 := &commitInfo{SHA: "aaaaaaa1111111111111111111111111111111111", Short: "aaaaaaa", Items: []string{"REQ-001"}}
	ci2 := &commitInfo{SHA: "aaaaaaa2222222222222222222222222222222222", Short: "aaaaaaa", Items: []string{"BUG-001"}}
	c.commitsAdd(ci1)
	c.commitsAdd(ci2)
	if len(c.commits) != 2 || c.commitBySHA[ci1.SHA] != ci1 || c.commitBySHA[ci2.SHA] != ci2 {
		t.Errorf("commitsAdd 短号冲突下丢失提交: commits=%d bySHA=%d", len(c.commits), len(c.commitBySHA))
	}
	if c.commitByShort["aaaaaaa"] != ci1 {
		t.Errorf("短号冲突应保留先登记项 ci1，实际=%+v", c.commitByShort["aaaaaaa"])
	}
	if n := countTraceCommits(c.commits); n != 2 {
		t.Errorf("短号冲突 countTraceCommits=%d 期望 2", n)
	}
	// 观察：progress 事件按短号查表会把引用 ci2 全号的记录归到 ci1 的 Items。
	e := Event{Kind: "progress", Payload: `{"slug":"x","status":"done","commit":"` + ci2.SHA + `"}`}
	_, _, itemIDs, commit, ok := c.eventText(e)
	if !ok || commit != "aaaaaaa" {
		t.Errorf("eventText(progress) ok=%v commit=%q", ok, commit)
	}
	if len(itemIDs) != 0 && itemIDs[0] == "REQ-001" {
		t.Logf("[FINDING-P3] 短号冲突下 progress 引用 %s 被解析到 commit=%q items=%v（命中先登记 ci1；概率极低，建议 eventText 先用全 SHA 查 commitBySHA 再退回短号）", ci2.SHA, commit, itemIDs)
	}
}

// TestDestructiveGitTimeout 超时：假 git 子进程睡眠 30s，loadGitCommits 应在
// gitLogTimeout(5s) 左右返回 nil，且子进程被 CommandContext 杀掉、无 goroutine 泄漏。
func TestDestructiveGitTimeout(t *testing.T) {
	skipIfNoGit(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	fake := filepath.Join(dir, name)
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatalf("读测试二进制: %v", err)
	}
	if err := os.WriteFile(fake, data, 0o755); err != nil {
		t.Fatalf("写假 git: %v", err)
	}
	hb := filepath.Join(t.TempDir(), "hb.txt")
	pidFile := filepath.Join(t.TempDir(), "pid.txt")
	t.Setenv("PATH", dir)
	t.Setenv("ZB_DESTRUCTIVE_FAKE_GIT_SLEEP", "30")
	t.Setenv("ZB_DESTRUCTIVE_FAKE_GIT_PIDFILE", pidFile)
	t.Setenv("ZB_DESTRUCTIVE_FAKE_GIT_HEARTBEAT", hb)
	lp, lerr := exec.LookPath("git")
	if lerr != nil || !strings.EqualFold(lp, fake) {
		t.Skipf("PATH 覆盖后 LookPath(git)=%q err=%v，假 git 未生效", lp, lerr)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				dtKillPID(pid)
			}
		}
	})
	before := runtime.NumGoroutine()
	start := time.Now()
	got := loadGitCommits(t.TempDir())
	elapsed := time.Since(start)
	if got != nil {
		t.Errorf("超时应返回 nil，实际 %d 条", len(got))
	}
	if elapsed < 4*time.Second || elapsed > 12*time.Second {
		t.Errorf("超时返回耗时=%v，期望约 5s（gitLogTimeout）", elapsed)
	}
	time.Sleep(300 * time.Millisecond)
	h1, _ := os.ReadFile(hb)
	time.Sleep(600 * time.Millisecond)
	h2, _ := os.ReadFile(hb)
	if len(h1) == 0 {
		t.Errorf("假 git 未写心跳文件，超时路径未真正启动子进程")
	} else if string(h1) != string(h2) {
		t.Errorf("超时返回后假 git 仍在运行（心跳 %q→%q），子进程未被杀/泄漏", h1, h2)
	}
	time.Sleep(100 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Errorf("goroutine 可能泄漏: before=%d after=%d", before, after)
	}
}
