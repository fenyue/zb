package ledger

// 提交事件补记测试（2026-12-25 REQ-019）：只补带记号且无事件的提交、幂等
// （HEAD 未变不再 git log）、已有钩子快照不覆盖、非 git/空仓库 no-op、写失败
// 返回错误且不推进 meta。git 测试一律隔离用户/系统配置与向上查找边界。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func countGitCommand(t *testing.T) *int32 {
	t.Helper()
	orig := gitCommand
	var n int32
	gitCommand = func(ctx context.Context, args ...string) ([]byte, error) {
		atomic.AddInt32(&n, 1)
		return orig(ctx, args...)
	}
	t.Cleanup(func() { gitCommand = orig })
	return &n
}

func readCommitEvents(t *testing.T, st *Store) []Event {
	t.Helper()
	rows, err := st.db.Query(`SELECT seq,ts,kind,item_id,source,ref,payload FROM events WHERE kind='commit' ORDER BY seq`)
	if err != nil {
		t.Fatalf("查 commit 事件: %v", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.Source, &e.Ref, &e.Payload); err != nil {
			t.Fatalf("扫 commit 事件: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 commit 事件: %v", err)
	}
	return out
}

func readMetaValue(t *testing.T, st *Store, key string) string {
	t.Helper()
	var v string
	err := st.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		t.Fatalf("读 meta.%s: %v", key, err)
	}
	return v
}

func TestBackfillCommitEventsInsertsMissing(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)

	shaA := gitCommitFile(t, root, "a.txt", "feat: REQ-001 第一笔", "2026-12-20T10:00:00Z")
	_ = gitCommitFile(t, root, "b.txt", "chore: 无记号提交", "2026-12-20T11:00:00Z")
	shaC := gitCommitFile(t, root, "c.txt", "fix: REQ-001 BUG-002 第二笔", "2026-12-21T10:00:00Z")
	shaD := gitCommitFile(t, root, "d.txt", "feat: REQ-001 钩子先写入", "2026-12-22T10:00:00Z")

	// 已有事件：一笔钩子快照（shaD，带快照） + 一条晚于所有提交的开项事件
	// （验证补记事件按提交时间落库，即使早于已有事件）。
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCommit(shaD, 1797933600, "feat: REQ-001 钩子先写入", "sess-hook", []string{"d.txt"}); err != nil {
		t.Fatal(err)
	}

	inserted, err := st.BackfillCommitEvents(root)
	if err != nil {
		t.Fatalf("BackfillCommitEvents: %v", err)
	}
	if inserted != 2 {
		t.Fatalf("首次补记 inserted=%d 期望 2（shaA+shaC）", inserted)
	}
	events := readCommitEvents(t, st)
	if len(events) != 3 {
		t.Fatalf("commit 事件数=%d 期望 3（2 补记 + 1 钩子）", len(events))
	}
	byRef := map[string]Event{}
	for _, e := range events {
		byRef[e.Ref] = e
	}
	// 补记事件字段
	for _, want := range []struct {
		sha, itemID, subject, ts, files string
		items                           []string
		unix                            int64
	}{
		{shaA, "REQ-001", "feat: REQ-001 第一笔", "2026-12-20T10:00:00.000000000Z", "a.txt", []string{"REQ-001"}, 1797760800},
		{shaC, "REQ-001", "fix: REQ-001 BUG-002 第二笔", "2026-12-21T10:00:00.000000000Z", "c.txt", []string{"REQ-001", "BUG-002"}, 1797847200},
	} {
		e, ok := byRef[want.sha]
		if !ok {
			t.Fatalf("缺补记事件 %s", want.sha)
		}
		if e.ItemID != want.itemID {
			t.Fatalf("%s item_id=%q 期望 %q", want.sha, e.ItemID, want.itemID)
		}
		if e.Ts != want.ts {
			t.Fatalf("%s ts=%q 期望提交时间 %q", want.sha, e.Ts, want.ts)
		}
		if e.Source != "git" {
			t.Fatalf("%s source=%q 期望 git", want.sha, e.Source)
		}
		var p struct {
			SHA        string   `json:"sha"`
			Subject    string   `json:"subject"`
			CommitUnix int64    `json:"commit_unix"`
			Items      []string `json:"items"`
			Files      string   `json:"files"`
			Via        string   `json:"via"`
		}
		if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
			t.Fatalf("%s payload 非法: %v: %s", want.sha, err, e.Payload)
		}
		if p.SHA != want.sha || p.Subject != want.subject || p.Via != "git" {
			t.Fatalf("%s payload 基本字段不对: %+v", want.sha, p)
		}
		if p.CommitUnix != want.unix {
			t.Fatalf("%s commit_unix=%d 期望 %d", want.sha, p.CommitUnix, want.unix)
		}
		if strings.Join(p.Items, ",") != strings.Join(want.items, ",") {
			t.Fatalf("%s items=%v 期望 %v", want.sha, p.Items, want.items)
		}
		if p.Files != want.files {
			t.Fatalf("%s files=%q 期望 %q", want.sha, p.Files, want.files)
		}
	}
	// 已有钩子快照事件不被覆盖（payload 仍无 via，带原 files）
	hookEv, ok := byRef[shaD]
	if !ok {
		t.Fatalf("钩子事件 %s 丢失", shaD)
	}
	if strings.Contains(hookEv.Payload, `"via"`) {
		t.Fatalf("钩子事件被补记覆盖: %s", hookEv.Payload)
	}
	var hookP struct {
		Files string `json:"files"`
	}
	if err := json.Unmarshal([]byte(hookEv.Payload), &hookP); err != nil || hookP.Files != "d.txt" {
		t.Fatalf("钩子事件 payload 被改: %s", hookEv.Payload)
	}
	// 无记号提交不补
	for _, e := range events {
		if strings.Contains(e.Payload, "无记号提交") {
			t.Fatalf("无记号提交不应补记: %s", e.Payload)
		}
	}
	// meta 推进到 HEAD
	head, _, _, err := GitHead(root, backfillGitTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if got := readMetaValue(t, st, backfillHeadMetaKey); got != head {
		t.Fatalf("backfill_head=%q 期望 HEAD %q", got, head)
	}
	// 补记不写快照（快照只在钩子当场拿得到）
	var snapCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM snapshots WHERE commit_sha=?`, shaA).Scan(&snapCount); err != nil {
		t.Fatal(err)
	}
	if snapCount != 0 {
		t.Fatalf("补记提交 %s 不应有快照，得 %d 条", shaA, snapCount)
	}

	// 二次调用：插入 0 且不再调 git（gitCommand 计数=0）
	n := countGitCommand(t)
	inserted, err = st.BackfillCommitEvents(root)
	if err != nil {
		t.Fatalf("二次 BackfillCommitEvents: %v", err)
	}
	if inserted != 0 {
		t.Fatalf("二次 inserted=%d 期望 0", inserted)
	}
	if got := atomic.LoadInt32(n); got != 0 {
		t.Fatalf("HEAD 未变时不应调用 git 子命令，实际 %d 次", got)
	}

	// HEAD 前进：只补新增的
	shaE := gitCommitFile(t, root, "e.txt", "feat: REQ-001 第三笔", "2026-12-23T10:00:00Z")
	inserted, err = st.BackfillCommitEvents(root)
	if err != nil {
		t.Fatalf("前进后 BackfillCommitEvents: %v", err)
	}
	if inserted != 1 {
		t.Fatalf("HEAD 前进后 inserted=%d 期望 1", inserted)
	}
	events = readCommitEvents(t, st)
	foundE := false
	for _, e := range events {
		if e.Ref == shaE {
			foundE = true
		}
	}
	if !foundE {
		t.Fatalf("新提交 %s 未补记", shaE)
	}
	if len(events) != 4 {
		t.Fatalf("前进后 commit 事件数=%d 期望 4", len(events))
	}
}

func TestBackfillCommitEventsNoop(t *testing.T) {
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	// 非 git 根
	inserted, err := st.BackfillCommitEvents(root)
	if err != nil || inserted != 0 {
		t.Fatalf("非 git 根应 (0,nil)，得 (%d,%v)", inserted, err)
	}
	if got := readMetaValue(t, st, backfillHeadMetaKey); got != "" {
		t.Fatalf("非 git 根不应写 backfill_head，得 %q", got)
	}
	// 空仓库（init 后无提交）
	skipIfNoGit(t)
	initGitRepo(t, root)
	inserted, err = st.BackfillCommitEvents(root)
	if err != nil || inserted != 0 {
		t.Fatalf("空仓库应 (0,nil)，得 (%d,%v)", inserted, err)
	}
	if got := readMetaValue(t, st, backfillHeadMetaKey); got != "" {
		t.Fatalf("空仓库不应写 backfill_head，得 %q", got)
	}
}

func TestBackfillCommitEventsWriteFailure(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	_ = gitCommitFile(t, root, "a.txt", "feat: REQ-001 写失败测试", "2026-12-20T10:00:00Z")

	// 只读连接模拟写失败：meta 读与 git 均成功，INSERT 报只读错误。
	roDB, err := OpenReadOnly(st.Path())
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer roDB.Close()
	ro := &Store{dbPath: st.Path(), root: CanonicalRoot(root), db: roDB}
	inserted, err := ro.BackfillCommitEvents(root)
	if err == nil {
		t.Fatalf("只读库补记应返回错误，得 inserted=%d err=nil", inserted)
	}
	if inserted != 0 {
		t.Fatalf("失败时 inserted=%d 期望 0", inserted)
	}
	// 不写 meta、不写事件
	if got := readMetaValue(t, st, backfillHeadMetaKey); got != "" {
		t.Fatalf("写失败后不应写 backfill_head，得 %q", got)
	}
	if evs := readCommitEvents(t, st); len(evs) != 0 {
		t.Fatalf("写失败后不应有 commit 事件，得 %d 条", len(evs))
	}
	// 恢复可写后重试成功（下次重试语义）
	inserted, err = st.BackfillCommitEvents(root)
	if err != nil || inserted != 1 {
		t.Fatalf("可写后重试应补 1 条，得 (%d,%v)", inserted, err)
	}
}

// TestBackfillCommitSingleChangeRow 补记的提交事件（via=git，无快照）在功能点
// 的变化记录与关联提交表里各只出现一条：事件行与「读时按 git 补全」不得各出
// 一条（两路并行改动合并后实测重复）。
func TestBackfillCommitSingleChangeRow(t *testing.T) {
	skipIfNoGit(t)
	st, _, root := newTestStore(t)
	isolateGitEnv(t, root)
	initGitRepo(t, root)
	gitCommitFile(t, root, "a.txt", "feat: REQ-001 第一笔", "2026-12-20T10:00:00Z")
	gitCommitFile(t, root, "c.txt", "fix: REQ-001 BUG-002 第二笔", "2026-12-21T10:00:00Z")
	if _, err := st.AddReq("需求一", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BackfillCommitEvents(root); err != nil {
		t.Fatalf("BackfillCommitEvents: %v", err)
	}
	d, err := ReadTraceReqDetail(st.Path(), "REQ-001")
	if err != nil {
		t.Fatalf("ReadTraceReqDetail: %v", err)
	}
	if d.Error != "" {
		t.Fatalf("详情 error=%q", d.Error)
	}
	if len(d.Commits) != 2 {
		t.Fatalf("关联提交数=%d 期望 2（无重复）：%+v", len(d.Commits), d.Commits)
	}
	commitRows := 0
	for _, ch := range d.Changes {
		if ch.Kind == "commit" {
			commitRows++
		}
	}
	if commitRows != 2 {
		t.Fatalf("变化记录里的提交行=%d 期望 2（每个补记提交一条）：%+v", commitRows, d.Changes)
	}
	for _, c := range d.Commits {
		if c.Via != "git" || c.TestsPass != -1 || c.TestsTotal != -1 || len(c.Files) != 1 {
			t.Fatalf("补记提交 %s 口径不对：via=%q tests=%d/%d files=%v", c.Short, c.Via, c.TestsPass, c.TestsTotal, c.Files)
		}
	}
}
