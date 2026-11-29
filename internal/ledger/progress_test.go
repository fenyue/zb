package ledger

// progress 进度台账测试（2026-11-28 M1）：证据门（done 无 commit/假 commit/
// task 不存在拒绝）、doing 无证据通过、同 slug 覆盖、claimed 需 summary、
// 渲染与 AGENTS 标记块 sync 幂等。

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// progressTestGit 临时仓库执行 git（失败即 Fatal）。
func progressTestGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// progressTestRepo 临时 git 仓库（局部身份+初始提交），返回 (仓库根, HEAD)。
func progressTestRepo(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过证据门端到端")
	}
	repo := t.TempDir()
	progressTestGit(t, repo, "init", "-q")
	progressTestGit(t, repo, "config", "user.email", "progress-test@example.com")
	progressTestGit(t, repo, "config", "user.name", "progress-test")
	progressTestGit(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	progressTestGit(t, repo, "add", "-A")
	progressTestGit(t, repo, "commit", "-q", "-m", "init")
	return repo, progressTestGit(t, repo, "rev-parse", "HEAD")
}

// newProgressStoreAt 临时数据根 + 指定项目根开库（cleanup 关闭）。
func newProgressStoreAt(t *testing.T, root string) *Store {
	t.Helper()
	st, err := Open(t.TempDir(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("关闭台账库: %v", err)
		}
	})
	return st
}

// newProgressStore 独立临时项目根开库（无 git 场景）。
func newProgressStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	return newProgressStoreAt(t, root), root
}

// TestProgressDoneRequiresCommit：done 无 --commit 拒绝且不写库。
func TestProgressDoneRequiresCommit(t *testing.T) {
	st, root := newProgressStore(t)
	_, err := st.AddProgressChecked(root, ProgressEntry{Slug: "x", Status: ProgressDone}, "")
	if err == nil || !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("done 无 commit 应返回 os.ErrInvalid，得 %v", err)
	}
	if !strings.Contains(err.Error(), "done 必须提供 --commit") {
		t.Fatalf("错误文案应含「done 必须提供 --commit」，得 %v", err)
	}
	entries, lerr := st.ListProgress(ProgressFilter{})
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(entries) != 0 {
		t.Fatalf("证据校验失败不得写库，得 %+v", entries)
	}
}

// TestProgressFakeCommitRejected：不存在的 commit 拒绝（git cat-file 失败）。
func TestProgressFakeCommitRejected(t *testing.T) {
	repo, _ := progressTestRepo(t)
	st := newProgressStoreAt(t, repo)
	_, err := st.AddProgressChecked(repo, ProgressEntry{Slug: "x", Status: ProgressDone, Commit: "deadbeef"}, "")
	if err == nil || !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("假 commit 应返回 os.ErrInvalid，得 %v", err)
	}
	if !strings.Contains(err.Error(), "不是真实 commit") {
		t.Fatalf("错误文案应含「不是真实 commit」，得 %v", err)
	}
	entries, lerr := st.ListProgress(ProgressFilter{})
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(entries) != 0 {
		t.Fatalf("假 commit 不得写库，得 %+v", entries)
	}
}

// TestProgressTaskMissingRejected：--task 文件不存在拒绝。
func TestProgressTaskMissingRejected(t *testing.T) {
	st, root := newProgressStore(t)
	_, err := st.AddProgressChecked(root, ProgressEntry{Slug: "x", Status: ProgressDoing, Task: "task/no-such-plan.md"}, "")
	if err == nil || !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("task 不存在应返回 os.ErrInvalid，得 %v", err)
	}
	if !strings.Contains(err.Error(), "task 文件不存在") {
		t.Fatalf("错误文案应含「task 文件不存在」，得 %v", err)
	}
	entries, lerr := st.ListProgress(ProgressFilter{})
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(entries) != 0 {
		t.Fatalf("task 校验失败不得写库，得 %+v", entries)
	}
}

// TestProgressTaskArchivedBasenameAccepted：原路径不存在但 task/archive/**
// 有同 basename 归档 → 通过。
func TestProgressTaskArchivedBasenameAccepted(t *testing.T) {
	st, root := newProgressStore(t)
	arch := filepath.Join(root, "task", "archive", "2026-10")
	if err := os.MkdirAll(arch, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(arch, "plan-a.md"), []byte("# x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := st.AddProgressChecked(root, ProgressEntry{Slug: "arch", Status: ProgressDoing, Task: "task/plan-a.md"}, "")
	if err != nil {
		t.Fatalf("归档 basename 命中应通过，得 %v", err)
	}
	if res.Entry.Task != "task/plan-a.md" {
		t.Fatalf("task 应原样保留，得 %q", res.Entry.Task)
	}
}

// TestProgressDoingNoProof：doing 无证据要求，正常写库。
func TestProgressDoingNoProof(t *testing.T) {
	st, root := newProgressStore(t)
	res, err := st.AddProgressChecked(root, ProgressEntry{Slug: "doing-1", Status: ProgressDoing, Summary: "进行中"}, "")
	if err != nil {
		t.Fatalf("doing 无证据应通过，得 %v", err)
	}
	if res.Entry.ProofKind != "none" {
		t.Fatalf("doing proof_kind 应为 none，得 %q", res.Entry.ProofKind)
	}
	got, err := st.GetProgress("doing-1")
	if err != nil || got == nil {
		t.Fatalf("读回失败: got=%v err=%v", got, err)
	}
	if got.Status != ProgressDoing || got.Summary != "进行中" {
		t.Fatalf("读回字段不符: %+v", got)
	}
}

// TestProgressSameSlugLatestWins：同 slug 多次 add 追加两条事件，当前状态取最新。
func TestProgressSameSlugLatestWins(t *testing.T) {
	repo, sha := progressTestRepo(t)
	st := newProgressStoreAt(t, repo)
	first, err := st.AddProgressChecked(repo, ProgressEntry{Slug: "same", Status: ProgressDoing}, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.AddProgressChecked(repo, ProgressEntry{Slug: "same", Status: ProgressDone, Commit: sha}, "")
	if err != nil {
		t.Fatal(err)
	}
	if second.Seq <= first.Seq {
		t.Fatalf("第二次写入 seq 应更大: %d <= %d", second.Seq, first.Seq)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind='progress' AND item_id='same'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("同 slug 应追加两条事件，得 %d", n)
	}
	entries, err := st.ListProgress(ProgressFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("当前状态列表同 slug 应只有一条，得 %+v", entries)
	}
	if entries[0].Status != ProgressDone {
		t.Fatalf("当前状态应取最新 done，得 %+v", entries[0])
	}
	doneOnly, err := st.ListProgress(ProgressFilter{Status: ProgressDone})
	if err != nil || len(doneOnly) != 1 {
		t.Fatalf("--status done 应命中最新 done: len=%d err=%v", len(doneOnly), err)
	}
}

// TestProgressClaimedNeedsSummary：claimed 必须带 summary；不得混入 done 过滤。
func TestProgressClaimedNeedsSummary(t *testing.T) {
	st, root := newProgressStore(t)
	_, err := st.AddProgressChecked(root, ProgressEntry{Slug: "c1", Status: ProgressClaimed}, "")
	if err == nil || !strings.Contains(err.Error(), "claimed 必须提供 --summary") {
		t.Fatalf("claimed 无 summary 应拒绝，得 %v", err)
	}
	res, err := st.AddProgressChecked(root, ProgressEntry{Slug: "c1", Status: ProgressClaimed, Summary: "已部署待重启，无法机验"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Entry.ProofKind != "unverified" {
		t.Fatalf("claimed proof_kind 应为 unverified，得 %q", res.Entry.ProofKind)
	}
	doneOnly, err := st.ListProgress(ProgressFilter{Status: ProgressDone})
	if err != nil {
		t.Fatal(err)
	}
	if len(doneOnly) != 0 {
		t.Fatalf("list --status done 不得返回 claimed，得 %+v", doneOnly)
	}
}

// TestProgressListOrderAndLimit：按日期倒序，limit 截断。
func TestProgressListOrderAndLimit(t *testing.T) {
	st, root := newProgressStore(t)
	for _, tc := range []struct{ slug, date string }{
		{"p1", "2026-11-01"}, {"p2", "2026-11-03"}, {"p3", "2026-11-02"},
	} {
		if _, err := st.AddProgressChecked(root, ProgressEntry{Slug: tc.slug, Status: ProgressDoing, Date: tc.date}, ""); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := st.ListProgress(ProgressFilter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Slug != "p2" || entries[1].Slug != "p3" {
		t.Fatalf("应按日期倒序取前二（p2,p3），得 %+v", entries)
	}
}

// TestProgressSummaryTruncated：超长 summary UTF-8 安全截断并提示。
func TestProgressSummaryTruncated(t *testing.T) {
	st, root := newProgressStore(t)
	long := strings.Repeat("中", 1000) // 3000 字节 > 1024
	res, err := st.AddProgressChecked(root, ProgressEntry{Slug: "long", Status: ProgressDoing, Summary: long}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Fatal("超长 summary 应报告截断")
	}
	if len(res.Entry.Summary) > ProgressSummaryMax {
		t.Fatalf("截断后 %d B 仍超上限 %d", len(res.Entry.Summary), ProgressSummaryMax)
	}
	if !strings.HasSuffix(res.Entry.Summary, "…") {
		t.Fatalf("截断应带省略号: %q", res.Entry.Summary)
	}
}

// TestRenderProgressTable：表头/状态/证据/详情链接形态。
func TestRenderProgressTable(t *testing.T) {
	entries := []ProgressEntry{
		{Slug: "exp", Status: ProgressDone, Date: "2026-11-28", Summary: "exp 实验循环", Commit: "77b4335aaaa", Task: "task/2026-11-28-exp.md"},
		{Slug: "mac", Status: ProgressClaimed, Date: "2026-11-27", Summary: "Mac exe 推送"},
		{Slug: "do", Status: ProgressDoing, Date: "2026-11-26", Summary: "进行中"},
		{Slug: "bl", Status: ProgressBlocked, Date: "2026-11-25", Summary: "阻塞"},
	}
	table := RenderProgressTable(entries)
	for _, want := range []string{
		"| 日期 | 任务 | 状态 | 证据 | 详情 |",
		"| 11-28 | exp 实验循环 | ✅ done | commit 77b4335 | [task/2026-11-28-exp.md](task/2026-11-28-exp.md) |",
		"| 11-27 | Mac exe 推送 | ⚠️未验证 | 未验证 | - |",
		"🔄 doing",
		"⛔ blocked",
	} {
		if !strings.Contains(table, want) {
			t.Fatalf("表格缺少 %q:\n%s", want, table)
		}
	}
	if RenderProgressTable(nil) != "" {
		t.Fatal("空列表应返回空串")
	}
	block := RenderProgressBlock(entries)
	if !strings.HasPrefix(block, "# 进度台账") {
		t.Fatalf("注入块应带标题头: %q", block)
	}
}

// TestSyncProgressFileInsertIdempotent：标记缺失插入「历史批次」之前；两次
// sync 逐字节相等；手写段不破坏。
func TestSyncProgressFileInsertIdempotent(t *testing.T) {
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	src := "# 项目\n\n## 进度指针\n\n（只放状态）\n\n| 日期 | 任务 |\n|---|---|\n| 11-01 | 旧手写 |\n\n**未完成**：\n- x\n\n历史批次（一行一段）：\n- old\n\n## 其他\nkeep\n"
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := []ProgressEntry{{
		Slug: "a", Status: ProgressDone, Date: "2026-11-28",
		Summary: "任务甲", Commit: "1234567890", Task: "task/plan.md",
	}}
	changed, block, err := SyncProgressFile(entries, file, false)
	if err != nil || !changed {
		t.Fatalf("首次 sync 应写入: changed=%v err=%v", changed, err)
	}
	if !strings.Contains(block, ProgressBeginMarker) || !strings.Contains(block, "✅ done") {
		t.Fatalf("返回块形态不符: %q", block)
	}
	data1, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s1 := string(data1)
	if strings.Count(s1, ProgressBeginMarker) != 1 || strings.Count(s1, ProgressEndMarker) != 1 {
		t.Fatalf("标记应各出现一次:\n%s", s1)
	}
	if strings.Index(s1, ProgressEndMarker) > strings.Index(s1, "历史批次") {
		t.Fatalf("标记块应插在「历史批次」之前:\n%s", s1)
	}
	for _, keep := range []string{"（只放状态）", "| 11-01 | 旧手写 |", "- x", "- old", "## 其他\nkeep"} {
		if !strings.Contains(s1, keep) {
			t.Fatalf("手写段被破坏，缺 %q:\n%s", keep, s1)
		}
	}
	changed2, _, err := SyncProgressFile(entries, file, false)
	if err != nil {
		t.Fatal(err)
	}
	if changed2 {
		t.Fatal("第二次 sync 应报告无变化")
	}
	data2, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data2) != s1 {
		t.Fatalf("两次 sync 应逐字节相等:\n--1--\n%s\n--2--\n%s", s1, string(data2))
	}
}

// TestSyncProgressFileDryRun：dry-run 不写盘，仅返回块。
func TestSyncProgressFileDryRun(t *testing.T) {
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	src := "## 进度指针\n\n历史批次：\n- old\n"
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, block, err := SyncProgressFile([]ProgressEntry{{Slug: "a", Status: ProgressDoing, Summary: "做"}}, file, true)
	if err != nil || !changed {
		t.Fatalf("dry-run 应报告将变化: changed=%v err=%v", changed, err)
	}
	if !strings.Contains(block, "🔄 doing") {
		t.Fatalf("块应含状态行: %q", block)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != src {
		t.Fatalf("dry-run 不得写盘，得:\n%s", string(data))
	}
}

// TestSyncProgressFileReplacesExistingBlock：既有标记之间内容被替换。
func TestSyncProgressFileReplacesExistingBlock(t *testing.T) {
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	src := "## 进度指针\n\n" + ProgressBeginMarker + "\n旧内容\n" + ProgressEndMarker + "\n\n历史批次：\n- old\n"
	if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := []ProgressEntry{{Slug: "a", Status: ProgressClaimed, Summary: "已部署待验证"}}
	if _, _, err := SyncProgressFile(entries, file, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if strings.Contains(s, "旧内容") {
		t.Fatalf("旧标记内容应被替换:\n%s", s)
	}
	if !strings.Contains(s, "⚠️未验证") {
		t.Fatalf("新内容应含未验证标记:\n%s", s)
	}
	if !strings.Contains(s, "历史批次：\n- old") {
		t.Fatalf("标记块外内容应保留:\n%s", s)
	}
}

// TestSyncProgressFileMissingSection：无「## 进度指针」节报错（exit 2 面）。
func TestSyncProgressFileMissingSection(t *testing.T) {
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(file, []byte("# 只有标题\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := SyncProgressFile(nil, file, false)
	if err == nil || !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("缺节应返回 os.ErrInvalid，得 %v", err)
	}
}
