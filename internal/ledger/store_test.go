package ledger

// 测试零真实环境（假根）：dataDir/项目根全走 t.TempDir；git 用例临时仓。
// 断言面：增查往返、dedup 幂等、同状态 no-op、并发 8 写全存活、备份轮转
// 三份+校验账、restore 三路径（健康拒/坏库还原/全损 exit4）、迁移幂等+
// 解析守卫+归档注记、commit 判定 token 面、GapNote、节流。

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestStore 假根开库：返回 store 与项目根（存在目录，孤儿判定为否）。
func newTestStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	dataDir := t.TempDir()
	root := t.TempDir()
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st, dataDir, root
}

func TestAddListRoundtrip(t *testing.T) {
	st, _, _ := newTestStore(t)
	id1, err := st.AddReq("需求一", "用户", "进行", "交付物A", "详情A")
	if err != nil || id1 != "REQ-001" {
		t.Fatalf("AddReq: id=%s err=%v", id1, err)
	}
	id2, err := st.AddReq("需求二", "", "", "", "")
	if err != nil || id2 != "REQ-002" {
		t.Fatalf("AddReq 2: id=%s err=%v", id2, err)
	}
	bid, err := st.AddBug("缺陷一", "p1", "11-16 审计", "", "")
	if err != nil || bid != "BUG-001" {
		t.Fatalf("AddBug: id=%s err=%v", bid, err)
	}
	b, _ := st.GetBug(bid)
	if b == nil || b.Severity != "P1" || b.Status != StatusTodo || b.Found != "11-16 审计" {
		t.Fatalf("GetBug 往返失真: %+v", b)
	}
	r, _ := st.GetReq(id1)
	if r == nil || r.Status != StatusDoing || r.Deliverable != "交付物A" {
		t.Fatalf("GetReq 往返失真: %+v", r)
	}
	reqs, _ := st.ListReqs(nil)
	bugs, _ := st.ListBugs(nil)
	if len(reqs) != 2 || len(bugs) != 1 {
		t.Fatalf("list: reqs=%d bugs=%d", len(reqs), len(bugs))
	}
	// 状态归一：中文别名收，非法拒
	if _, err := st.AddReq("x", "", "搁置", "", ""); err != nil {
		t.Fatalf("中文别名应被收: %v", err)
	}
	if _, err := st.AddReq("x", "", "不存在态", "", ""); err == nil {
		t.Fatal("非法状态应拒")
	}
	// 事件流：3 次 add + 1 次搁置 add = 4 个 item open 事件
	evs, _ := st.Events(0, "")
	if len(evs) != 4 {
		t.Fatalf("events=%d 期望 4", len(evs))
	}
	if evs[0].Kind != "item" || evs[0].Seq <= evs[1].Seq {
		t.Fatalf("事件应按 seq 倒序: top=%+v", evs[0])
	}
}

func TestUpdateNoopMerge(t *testing.T) {
	st, _, _ := newTestStore(t)
	id, _ := st.AddReq("t", "s", "todo", "", "")
	changed, err := st.Update(id, UpdateField{Status: "todo", HasStatus: true}, "sess1")
	if err != nil || changed {
		t.Fatalf("同状态应为 no-op: changed=%v err=%v", changed, err)
	}
	changed, err = st.Update(id, UpdateField{Status: "待办", HasStatus: true}, "sess1")
	if err != nil || changed {
		t.Fatalf("中文别名同状态也应 no-op: changed=%v err=%v", changed, err)
	}
	changed, err = st.Update(id, UpdateField{Status: "doing", HasStatus: true}, "sess1")
	if err != nil || !changed {
		t.Fatalf("状态变更应成功: %v %v", changed, err)
	}
	evs, _ := st.Events(0, id)
	for _, e := range evs {
		if e.Kind == "status" && e.Payload != `{"from":"todo","to":"doing"}` {
			t.Fatalf("status 事件 payload 失真: %s", e.Payload)
		}
	}
	if _, err := st.Update("REQ-999", UpdateField{Status: "doing", HasStatus: true}, ""); err == nil {
		t.Fatal("不存在条目应报错")
	}
	// reqs 无 severity 列（裁决 3）
	if _, err := st.Update(id, UpdateField{Severity: "P1", HasSeverity: true}, ""); err == nil {
		t.Fatal("reqs 更新 severity 应拒")
	}
}

func TestNoteDedup(t *testing.T) {
	st, _, _ := newTestStore(t)
	id, _ := st.AddBug("b", "", "", "", "")
	if err := st.Note(id, "第一次备注", "s1"); err != nil {
		t.Fatalf("Note: %v", err)
	}
	if err := st.Note(id, "第一次备注", "s1"); err != nil {
		t.Fatalf("重复 Note 应幂等成功: %v", err)
	}
	evs, _ := st.Events(0, id)
	n := 0
	for _, e := range evs {
		if e.Kind == "note" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("同文本 note 应 dedup 为 1 行，实得 %d", n)
	}
}

func TestEventDedupCommitDeploy(t *testing.T) {
	st, _, _ := newTestStore(t)
	if err := st.RecordCommit("abc1234567890", time.Now().Unix(), "s", "sess", []string{"a.go"}); err != nil {
		t.Fatalf("RecordCommit: %v", err)
	}
	if err := st.RecordCommit("abc1234567890", time.Now().Unix(), "s", "sess", []string{"a.go"}); err != nil {
		t.Fatalf("重复 RecordCommit 应幂等: %v", err)
	}
	if err := st.RecordDeploy("abc1234567890", "sess"); err != nil {
		t.Fatalf("RecordDeploy: %v", err)
	}
	if err := st.RecordDeploy("abc1234567890", "sess2"); err != nil {
		t.Fatalf("同 HEAD 不同会话 deploy 也应收敛: %v", err)
	}
	evs, _ := st.Events(0, "")
	if len(evs) != 2 {
		t.Fatalf("commit+deploy 各 1 行，实得 %d", len(evs))
	}
}

// TestConcurrentAddBugs 8 并发写全存活（文件锁串行化；e2e 另有真 8 进程面）。
func TestConcurrentAddBugs(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			st, err := Open(dataDir, root)
			if err != nil {
				errs <- err
				return
			}
			defer st.Close()
			// 有界重试：4s 锁排队窗是生产语义（CLI exit 3 让用户重试），
			// CI 慢盘上 8 路并发写可能排队超窗——本用例只断言最终全存活，
			// 不把慢环境的排队耗时误判为实现缺陷。
			for attempt := 0; attempt < 4; attempt++ {
				if _, err = st.AddBug("并发缺陷", "", "", "", ""); !errors.Is(err, ErrLockTimeout) {
					break
				}
			}
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("并发写 #%d: %v", i, err)
		}
	}
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	bugs, _ := st.ListBugs(nil)
	if len(bugs) != n {
		t.Fatalf("并发后 bugs=%d 期望 %d", len(bugs), n)
	}
	seen := map[string]bool{}
	for _, b := range bugs {
		if seen[b.ID] {
			t.Fatalf("重号: %s", b.ID)
		}
		seen[b.ID] = true
	}
}

func TestBackupRotationAndDoctor(t *testing.T) {
	st, dataDir, root := newTestStore(t)
	dbPath := st.Path()
	for i := 0; i < 4; i++ {
		if _, err := st.AddReq("r"+string(rune('a'+i)), "", "", "", ""); err != nil {
			t.Fatalf("add #%d: %v", i, err)
		}
	}
	for _, suf := range backupSuffixes {
		if !fileExists(dbPath + suf) {
			t.Fatalf("4 次写后 %s 应存在", suf)
		}
	}
	sha, _ := st.MetaValue(metaBackupSHA)
	if len(sha) != 64 {
		t.Fatalf("校验账缺失: %q", sha)
	}
	checks, err := Doctor(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks {
		if !c.Pass {
			t.Fatalf("doctor %s 应 PASS: %s", c.Name, c.Detail)
		}
	}
}

func TestRestorePaths(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	st, _ := Open(dataDir, root)
	if _, err := st.AddReq("v1", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	st.Close()
	// ①健康库无 --force 拒绝
	if _, err := Restore(dataDir, root, false); !errors.Is(err, ErrHealthyNeedsForce) {
		t.Fatalf("健康库还原应要求 --force，实得 %v", err)
	}
	// ②坏库还原走 bak1（先写坏字节；写前必须关闭全部句柄——否则 Windows
	// 下 rename 留证步被占用打不开，正是本用例要防的面）
	stH, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stH.AddReq("v2", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := stH.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DBPath(dataDir, root), []byte("corrupted bytes not a db"), 0o644); err != nil {
		t.Fatal(err)
	}
	picked, err := Restore(dataDir, root, false)
	if err != nil || picked != DBPath(dataDir, root)+".bak1" {
		t.Fatalf("坏库应自 bak1 还原: picked=%s err=%v", picked, err)
	}
	m, _ := filepath.Glob(DBPath(dataDir, root) + ".corrupt-*")
	if len(m) != 1 {
		t.Fatalf("坏库应留证 .corrupt-*，实得 %d", len(m))
	}
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("还原后应可开: %v", err)
	}
	defer st2.Close()
	r, _ := st2.GetReq("REQ-001")
	if r == nil || r.Title != "v1" {
		t.Fatalf("还原内容失真: %+v", r)
	}
	// ③三份全损 exit 4 语义
	dataDir2 := t.TempDir()
	root2 := t.TempDir()
	st3, _ := Open(dataDir2, root2)
	st3.Close()
	for _, suf := range backupSuffixes {
		os.Remove(DBPath(dataDir2, root2) + suf)
	}
	if _, err := Restore(dataDir2, root2, true); !errors.Is(err, ErrAllLoss) {
		t.Fatalf("三份全损应 ErrAllLoss，实得 %v", err)
	}
}

func TestProjectMismatch(t *testing.T) {
	dataDir := t.TempDir()
	rootA := t.TempDir()
	st, err := Open(dataDir, rootA)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	// 同一 dataDir 下不同根 → 不同 project-id，互不干扰
	rootB := t.TempDir()
	stB, err := Open(dataDir, rootB)
	if err != nil {
		t.Fatalf("不同根应各自建库: %v", err)
	}
	stB.Close()
	// project-id 碰撞守卫（致命项 5）：把 A 库 meta 改写成 B 根（模拟碰撞/
	// 复制库错位），再以 A 根打开必须 ErrProjectMismatch 拒写。
	if CanonicalRoot(strings.ToUpper(rootA)) != CanonicalRoot(rootA) {
		t.Fatal("CanonicalRoot 应大小写归一")
	}
	if ProjectID(rootA) == ProjectID(rootB) {
		t.Fatal("不同根 project-id 应不同")
	}
	func() {
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(DBPath(dataDir, rootA)))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`UPDATE meta SET value=? WHERE key='project_root'`, CanonicalRoot(rootB)); err != nil {
			t.Fatal(err)
		}
	}()
	_, err = Open(dataDir, rootA)
	if !errors.Is(err, ErrProjectMismatch) {
		t.Fatalf("meta 根不一致应 ErrProjectMismatch，实得 %v", err)
	}
}

// ---- hook 面 ----

func TestIsGitCommitCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"git commit -m x", true},
		{"git -C path commit -m x", true},
		{"git -c key=val commit -m x", true},
		{"git --git-dir=x commit", true},
		{"git --git-dir x commit", true},
		{"cd /a && git commit -m x", true},
		{"echo hello; git commit", true},
		{"git status", false},
		{"echo git commit", false},        // 禁裸子串
		{"git commitish", false},          // 动词必须整 token
		{"echo done | git log -1", false}, // 非 commit 动词
		{"git log --grep=commit", false},  // 选项值含 commit 不误判
		{"", false},
		{"ls && echo ok", false},
	}
	for _, c := range cases {
		if got := IsGitCommitCommand(c.cmd); got != c.want {
			t.Errorf("IsGitCommitCommand(%q)=%v 期望 %v", c.cmd, got, c.want)
		}
	}
	if !IsDeployCommand("bash scripts/deploy-e.cmd") {
		t.Error("deploy 命令应命中")
	}
	if ResponseSignalsFailure([]byte(`{"output":"ALL PASS"}`)) {
		t.Error("无 FAIL/ERROR 不应判失败")
	}
	if !ResponseSignalsFailure([]byte(`deploy FAILED: ERROR x`)) {
		t.Error("含 FAIL/ERROR 应判失败")
	}
}

// TestGapNoteAndThrottle 真 git 仓面：commit 未入账→缺口；入账→无缺口；
// 提醒节流 30min/≤2 次。
func TestGapNoteAndThrottle(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	st, _ := Open(dataDir, root)
	defer st.Close()

	// 造仓+两笔提交（第一笔入账、第二笔不入账→缺口=1）
	runGit := func(args ...string) string {
		t.Helper()
		out, err := gitOutput(root, 10*time.Second, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	runGit("init", "-q")
	runGit("config", "user.email", "t@t")
	runGit("config", "user.name", "t")
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("1"), 0o644)
	runGit("add", ".")
	runGit("commit", "-q", "-m", "first")
	sha1, _, _, err := GitHead(root, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCommit(sha1, time.Now().Unix(), "first", "sess-gap", nil); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "b.txt"), []byte("2"), 0o644)
	runGit("add", ".")
	runGit("commit", "-q", "-m", "second")

	note := GapNote(dataDir, root, "sess-gap")
	if note == "" || !strings.Contains(note, "1 个") {
		t.Fatalf("应报 1 个缺口: %q", note)
	}
	if GapNote(dataDir, root, "sess-none") != "" {
		t.Fatal("无会话事件应静默")
	}
	if GapNote(dataDir, t.TempDir(), "sess-gap") != "" {
		t.Fatal("非 git 仓应静默")
	}
	// 补记第二笔后缺口清零
	out, _ := gitOutput(root, 10*time.Second, "log", "--format=%H")
	sha2 := strings.SplitN(out, "\n", 2)[0]
	if err := st.RecordCommit(sha2, time.Now().Unix(), "second", "sess-gap", nil); err != nil {
		t.Fatal(err)
	}
	if GapNote(dataDir, root, "sess-gap") != "" {
		t.Fatal("入账后应无缺口")
	}

	// 节流：首两次允许，窗内第三次拒绝；跨窗计数达 2 后终身拒绝。
	now := time.Now()
	if !RemindAllow(dataDir, "s1", now) {
		t.Fatal("首次应允许")
	}
	if RemindAllow(dataDir, "s1", now.Add(time.Minute)) {
		t.Fatal("30min 窗内应拒绝")
	}
	if !RemindAllow(dataDir, "s1", now.Add(31*time.Minute)) {
		t.Fatal("跨窗第二次应允许")
	}
	if RemindAllow(dataDir, "s1", now.Add(62*time.Minute)) {
		t.Fatal("累计 2 次后应拒绝")
	}
	if !RemindAllow(dataDir, "s2", now) {
		t.Fatal("其他会话独立计数")
	}
}

// ---- 迁移 ----

const fixtureLEDGER = `# 项目台账（测试）

## 需求表

| ID | 需求 | 来源 | 状态 | 验收/交付物 | 详情 |
|---|---|---|---|---|---|
| REQ-001 | 需求甲 | 用户 | 进行 | 交付一 | d1 |
| REQ-002 | 需求乙 | 用户 | 已交付 | 交付二 | d2 |
| REQ-BAD | 坏行 | x | 待办 | | 缺形态 |

## 缺陷表

| ID | 缺陷 | 级别 | 发现 | 状态 | 详情 |
|---|---|---|---|---|---|
| BUG-001 | 缺陷甲 | P1 | 11-16 审计 | 已修复 | bd1 |
| BUG-002 | 缺陷乙 | p3 | 2026-11-15 | 待办 | bd2 |

## 进度表（时间线）

| 日期 | 事项 | 事件 |
|---|---|---|
| 11-16 | 事项甲 | 交付 |
| 11-16 | 事项乙 | 修复 |
`

func writeFixture(t *testing.T, content string) (string, string) {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "LEDGER.md")
	if err := os.WriteFile(src, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, src
}

func TestMigrateRoundtripIdempotent(t *testing.T) {
	root, src := writeFixture(t, fixtureLEDGER)
	dataDir := t.TempDir()
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// dry-run 零副作用
	res, err := Migrate(st, MigrateOpts{SrcPath: src, DetailDir: filepath.Join(root, "ledger"), DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if res.Reqs != 2 || res.Bugs != 2 || res.Progress != 2 || len(res.Skipped) != 1 {
		t.Fatalf("dry-run 计数: %+v", res)
	}
	if fileExists(DBPath(dataDir, root)) {
		// Open 允许建库文件（schema 就位），但 dry-run 必须零行零事件。
		reqs, _ := st.ListReqs(nil)
		bugs, _ := st.ListBugs(nil)
		evs, _ := st.Events(0, "")
		if len(reqs) != 0 || len(bugs) != 0 || len(evs) != 0 {
			t.Fatal("dry-run 不应落任何行/事件")
		}
	}
	// 正式迁移
	res, err = Migrate(st, MigrateOpts{SrcPath: src, DetailDir: filepath.Join(root, "ledger")})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if res.Reqs != 2 || res.Bugs != 2 || res.Progress != 2 {
		t.Fatalf("迁移计数: %+v", res)
	}
	reqs, _ := st.ListReqs(nil)
	bugs, _ := st.ListBugs(nil)
	if len(reqs) != 2 || len(bugs) != 2 {
		t.Fatalf("落行: reqs=%d bugs=%d", len(reqs), len(bugs))
	}
	if reqs[0].Status != StatusDoing || bugs[0].Severity != "P1" || bugs[0].Status != StatusDelivered {
		t.Fatalf("slug 归一失真: %+v %+v", reqs[0], bugs[0])
	}
	if bugs[1].Severity != "P3" {
		t.Fatalf("p3 大小写归一失真: %+v", bugs[1])
	}
	// completeYear 按 now.Year() 补当年——期望值必须动态取年，硬编码 2026
	// 会在跨年后假失败（2027-01-01 实测：期望 2026-11-16 实得 2027-11-16）。
	if want := time.Now().Format("2006") + "-11-16 审计"; bugs[0].Found != want {
		t.Fatalf("年份补全失真: %q (want %q)", bugs[0].Found, want)
	}
	// 重跑零重复
	res2, err := Migrate(st, MigrateOpts{SrcPath: src})
	if err != nil {
		t.Fatalf("重跑: %v", err)
	}
	if res2.Already != true {
		t.Fatal("重跑应命中 migrated_at 双闸")
	}
	reqs2, _ := st.ListReqs(nil)
	bugs2, _ := st.ListBugs(nil)
	if len(reqs2) != 2 || len(bugs2) != 2 {
		t.Fatalf("重跑应零重复: reqs=%d bugs=%d", len(reqs2), len(bugs2))
	}
	// 归档注记：源文件首行后插入且幂等
	raw, _ := os.ReadFile(src)
	s := string(raw)
	if !strings.Contains(s, migrateMarker) {
		t.Fatal("LEDGER.md 应含归档注记")
	}
	if !strings.HasPrefix(s, "# 项目台账（测试）\n\n>") {
		t.Fatalf("注记应紧随首标题: %q", s[:min(60, len(s))])
	}
	if _, err := Migrate(st, MigrateOpts{SrcPath: src}); err != nil {
		// 第三次迁移因 migrated_at 已设跳过注记，但迁移本体仍应幂等成功
		t.Fatalf("重跑迁移应成功: %v", err)
	}
}

func TestMigrateGuard(t *testing.T) {
	root, src := writeFixture(t, "# 无表文件\n\n随便几行\n")
	dataDir := t.TempDir()
	st, _ := Open(dataDir, root)
	defer st.Close()
	_, err := Migrate(st, MigrateOpts{SrcPath: src})
	if err == nil || !strings.Contains(err.Error(), "解析守卫") {
		t.Fatalf("REQ=0 应触发解析守卫: %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ---- P2 审计修复回归（2026-11-18）----

// TestRestoreOverwriteUnderLock Restore 覆盖写必须持写锁：持锁窗内主库
// 不得被覆盖/留证挪走（旧实现锁外覆盖写会丢并发写者恰窗内提交的事务）。
func TestRestoreOverwriteUnderLock(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddReq("v1", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	// 第二笔写触发轮转：bak1 ← 含 v1 的库态（还原内容断言的前提）
	if err := st.Note("REQ-001", "触发第二次轮转", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	dbPath := DBPath(dataDir, root)
	corrupted := "corrupted bytes not a db"
	if err := os.WriteFile(dbPath, []byte(corrupted), 0o644); err != nil {
		t.Fatal(err)
	}
	// 占住写锁（慢写者模拟：restore 必须等放锁才能动主库）。held=锁已占住
	// 信号，release=主测放行——两 channel 缺一不可（同 channel close 后
	// 接收立即返回，持锁窗会静默消失）。
	held := make(chan struct{})
	release := make(chan struct{})
	holdErr := make(chan error, 1)
	go func() {
		holdErr <- withLock(dbPath+".lock", 10*time.Second, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	restErr := make(chan error, 1)
	go func() {
		_, err := Restore(dataDir, root, false)
		restErr <- err
	}()
	// 锁窗内旧实现（锁外覆盖写）早已完成——坏字节仍在=覆盖写被锁挡住
	time.Sleep(500 * time.Millisecond)
	got, rerr := os.ReadFile(dbPath)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(got) != corrupted {
		t.Fatalf("持锁窗内主库被覆盖写（锁外写回归）: %q", got)
	}
	if m, _ := filepath.Glob(dbPath + ".corrupt-*"); len(m) != 0 {
		t.Fatalf("持锁窗内坏库已被留证挪走: %v", m)
	}
	close(release)
	if err := <-restErr; err != nil {
		t.Fatalf("还原失败: %v", err)
	}
	if err := <-holdErr; err != nil {
		t.Fatalf("持锁失败: %v", err)
	}
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("还原后应可开: %v", err)
	}
	defer st2.Close()
	if r, _ := st2.GetReq("REQ-001"); r == nil || r.Title != "v1" {
		t.Fatalf("还原内容失真: %+v", r)
	}
}

// TestAddReqBackupRotateFailWarnsExitZero 备份轮转失败但写已提交（哨兵
// ErrBackupRotateAfterCommit）→ add-req stderr 告警后 exit 0；写必须已落库
// （旧语义 exit 1 诱导用户重试=重复条目）。
func TestAddReqBackupRotateFailWarnsExitZero(t *testing.T) {
	dataDir, root := t.TempDir(), t.TempDir()
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddReq("seed", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// bak3 做成非空目录 → 轮转第一步 os.Remove 必败（Windows/Unix 同败）
	bak3 := DBPath(dataDir, root) + ".bak3"
	if err := os.MkdirAll(bak3, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bak3, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 捕获 stderr（CLI 告警通道；诊断禁走 stdout）
	f, ferr := os.CreateTemp(t.TempDir(), "stderr")
	if ferr != nil {
		t.Fatal(ferr)
	}
	oldErr := os.Stderr
	os.Stderr = f
	code, err := runSub("add-req", []string{"backup-fail 用例", "--data", dataDir, "--project", root})
	os.Stderr = oldErr
	f.Close()
	warn, _ := os.ReadFile(f.Name())
	if code != 0 {
		t.Fatalf("写已提交仅备份轮转失败应 exit 0，实得 %d err=%v", code, err)
	}
	if err != nil {
		t.Fatalf("出口已处理应不再上抛 err，实得 %v", err)
	}
	if !strings.Contains(string(warn), "勿重试") {
		t.Fatalf("stderr 应含勿重试告警: %q", warn)
	}
	st2, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if r, _ := st2.GetReq("REQ-002"); r == nil || r.Title != "backup-fail 用例" {
		t.Fatalf("写应已提交: %+v", r)
	}
}

// TestExportSnapshotPipeEscape md 表格单元格竖线转义往返：\| 还原回 | 得
// 原文；行裸竖线数=列边界数（6 列 → 7 根）。
func TestExportSnapshotPipeEscape(t *testing.T) {
	st, _, _ := newTestStore(t)
	if _, err := st.AddReq("标题含|竖线", "src|x", "", "验收|条目", "详情|文本"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddBug("缺陷|标题", "P1", "review|x", "", "细节|文本"); err != nil {
		t.Fatal(err)
	}
	md, err := ExportSnapshot(st)
	if err != nil {
		t.Fatal(err)
	}
	for _, cell := range []string{"标题含|竖线", "src|x", "验收|条目", "详情|文本", "缺陷|标题", "review|x", "细节|文本"} {
		esc := mdCell(cell)
		if !strings.Contains(md, esc) {
			t.Fatalf("导出应含转义形态 %q", esc)
		}
		if back := strings.ReplaceAll(esc, `\|`, "|"); back != cell {
			t.Fatalf("转义往返失真: %q -> %q", cell, back)
		}
	}
	for _, line := range strings.Split(md, "\n") {
		if !strings.HasPrefix(line, "| REQ-") && !strings.HasPrefix(line, "| BUG-") {
			continue
		}
		if bare := strings.Count(strings.ReplaceAll(line, `\|`, ""), "|"); bare != 7 {
			t.Fatalf("行裸竖线应 7 根实得 %d: %s", bare, line)
		}
	}
}
