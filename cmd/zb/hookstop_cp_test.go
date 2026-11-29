package main

// hookstop_cp_test.go：Stop 自动机械态（M2 接线，设计验收 2）+退役分支
// 回归。全假根：t.TempDir 台账库+deps 假采集实现，零真实环境（--data 指
// 假根；--db 指不存在路径使 deliveryguard fail-open 静默）。

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
)

const (
	cpSHA1 = "aaaa111122223333444455556666777788889999"
	cpSHA2 = "bbbb111122223333444455556666777788889999"
)

// newCPEnv 假根台账库（withTask=附 task/ 计划文件）。
func newCPEnv(t *testing.T, withTask bool) (dataDir, repo string) {
	t.Helper()
	dataDir = t.TempDir()
	repo = t.TempDir()
	if withTask {
		taskDir := filepath.Join(repo, "task")
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "2026-11-16-m2.md"),
			[]byte("# M2\n\n## 进度\n- [x] M1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := ledger.Open(dataDir, repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir, repo
}

// cpStdin hook stdin JSON（repo 路径反斜杠转义；session 空串=不带键）。
func cpStdin(repo, session string) string {
	sid := ""
	if session != "" {
		sid = `,"session_id":"` + session + `"`
	}
	return `{"cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) + `"` + sid + `}`
}

// cpCount 数项目库 kind=checkpoint 行数（测试断言面）。
func cpCount(t *testing.T, dataDir, repo string) int {
	t.Helper()
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Kind == "checkpoint" {
			n++
		}
	}
	return n
}

// cpFixedDeps 定值采集依赖（假 git/文件，零外部依赖）。
func cpFixedDeps(sha string) *cpDeps {
	return &cpDeps{
		head:  func(string) (string, bool) { return sha, true },
		dirty: func(string) int { return 3 },
		plan:  func(string) (string, bool) { return filepath.ToSlash(filepath.Join("proj", "task", "T.md")), true },
	}
}

// cpArgs 公共 args：--data 假根；--db 指不存在路径（deliveryguard 静默）。
func cpArgs(dataDir string) []string {
	return []string{"--data", dataDir, "--db", filepath.Join(dataDir, "none.db")}
}

// TestHookStopCheckpointRecords 验收 2①：session_id snake/camel 双形态落库
// 字段全等；缺失 session 键零新增。
func TestHookStopCheckpointRecords(t *testing.T) {
	// snake：落库并字段全等
	dataDir, repo := newCPEnv(t, true)
	var out bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir), strings.NewReader(cpStdin(repo, "sess-a")), &out, cpFixedDeps(cpSHA1)); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if out.Len() != 0 {
		t.Fatalf("机械态落库不得改 stdout，得 %q", out.String())
	}
	st, err := ledger.OpenExisting(dataDir, repo)
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.LatestCheckpoint("sess-a")
	if err != nil || row == nil || row.Parsed == nil {
		t.Fatalf("机械 checkpoint 应落库: row=%v err=%v", row, err)
	}
	p := row.Parsed
	if p.Kind != "stop" || p.GitHead != cpSHA1 || p.Dirty != 3 || p.SessionID != "sess-a" {
		t.Fatalf("字段全等失配: %+v", p)
	}
	if !strings.HasSuffix(filepath.ToSlash(p.PlanPath), "proj/task/T.md") {
		t.Fatalf("PlanPath 应来自 deps.plan: %q", p.PlanPath)
	}
	if !strings.HasPrefix(row.DedupKey, "cp:stop:sess-a:aaaa1111:") {
		t.Fatalf("dedup 键形态失守: %q", row.DedupKey)
	}
	if p.Ts.IsZero() {
		t.Fatal("ts 不应为零值")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// camel：sessionId 键同命中
	dataDir2, repo2 := newCPEnv(t, false)
	stdin2 := `{"cwd":"` + strings.ReplaceAll(repo2, `\`, `\\`) + `","sessionId":"sess-b"}`
	var out2 bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir2), strings.NewReader(stdin2), &out2, cpFixedDeps(cpSHA1)); code != 0 {
		t.Fatalf("camel 键恒 exit 0，得 %d", code)
	}
	st2, err := ledger.OpenExisting(dataDir2, repo2)
	if err != nil {
		t.Fatal(err)
	}
	if row2, err := st2.LatestCheckpoint("sess-b"); err != nil || row2 == nil {
		t.Fatalf("camel 键应落库: row=%v err=%v", row2, err)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}

	// 缺失 session 键：零新增（采集面拒绝空 session）
	dataDir3, repo3 := newCPEnv(t, false)
	var out3 bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir3), strings.NewReader(cpStdin(repo3, "")), &out3, cpFixedDeps(cpSHA1)); code != 0 {
		t.Fatalf("缺失 session 恒 exit 0，得 %d", code)
	}
	if got := cpCount(t, dataDir3, repo3); got != 0 {
		t.Fatalf("缺失 session 键应零新增，实得 %d", got)
	}
}

// TestHookStopCheckpointThrottleAndHead 验收 2②③：300s 内二次 Stop 零新增；
// HEAD 变化强制新增 1 条。
func TestHookStopCheckpointThrottleAndHead(t *testing.T) {
	dataDir, repo := newCPEnv(t, false)
	args := cpArgs(dataDir)
	run := func(sha string) {
		var out bytes.Buffer
		if code := hookStopRun(args, strings.NewReader(cpStdin(repo, "sess-th")), &out, cpFixedDeps(sha)); code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		if out.Len() != 0 {
			t.Fatalf("stdout 应空: %q", out.String())
		}
	}
	run(cpSHA1)
	if got := cpCount(t, dataDir, repo); got != 1 {
		t.Fatalf("首次应 1 行，实得 %d", got)
	}
	run(cpSHA1) // 300s 内二次（真实时钟）
	if got := cpCount(t, dataDir, repo); got != 1 {
		t.Fatalf("节流窗内二次应零新增，实得 %d", got)
	}
	run(cpSHA2) // HEAD 变化强制新增
	if got := cpCount(t, dataDir, repo); got != 2 {
		t.Fatalf("HEAD 变化应强制新增（共 2），实得 %d", got)
	}
}

// TestHookStopCheckpointBadDB 写失败 fail-open（验收 2④）：坏库时退出码 0、
// stdout 与无此功能时逐字节一致（非 block 路径恒空串）。
func TestHookStopCheckpointBadDB(t *testing.T) {
	dataDir, repo := newCPEnv(t, false)
	dbPath := ledger.DBPath(dataDir, repo)
	if err := os.WriteFile(dbPath, []byte("junk-not-sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir), strings.NewReader(cpStdin(repo, "sess-bad")), &out, cpFixedDeps(cpSHA1)); code != 0 {
		t.Fatalf("坏库恒 exit 0，得 %d", code)
	}
	if out.String() != "" {
		t.Fatalf("坏库 stdout 应与无此功能时逐字节一致（空串），得 %q", out.String())
	}
}

// TestHookStopCheckpointLockBusy 锁占用 fail-open（验收 2④）：占住 .lock
// 文件（新鲜 mtime 不触发 10s 接管）→ 1.5s 短锁窗超时放弃，退出码 0、
// stdout 空、零新增。
func TestHookStopCheckpointLockBusy(t *testing.T) {
	dataDir, repo := newCPEnv(t, false)
	lockPath := ledger.DBPath(dataDir, repo) + ".lock"
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(lockPath) }()
	var out bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir), strings.NewReader(cpStdin(repo, "sess-lock")), &out, cpFixedDeps(cpSHA1)); code != 0 {
		t.Fatalf("锁占用恒 exit 0，得 %d", code)
	}
	if out.String() != "" {
		t.Fatalf("锁占用 stdout 应空，得 %q", out.String())
	}
	if got := cpCount(t, dataDir, repo); got != 0 {
		t.Fatalf("锁占用应零新增，实得 %d", got)
	}
}

// TestHookStopRetiredCoverageBranch 退役回归：旧 ShouldCheckpoint 分支条件下
// （有计划文件+有 HEAD+未覆盖）纯 commit 后 Stop 不再输出进度段提醒——
// stdout 空、退出码 0，改落机械 checkpoint 1 条。
func TestHookStopRetiredCoverageBranch(t *testing.T) {
	dataDir, repo := newCPEnv(t, true) // 有 task 计划文件（旧分支必拦的形态）
	var out bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir), strings.NewReader(cpStdin(repo, "sess-ret")), &out, cpFixedDeps(cpSHA1)); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if out.String() != "" {
		t.Fatalf("退役分支不得再输出进度段提醒: %q", out.String())
	}
	if got := cpCount(t, dataDir, repo); got != 1 {
		t.Fatalf("应改落机械 checkpoint 1 条，实得 %d", got)
	}
}

// TestHookStopCheckpointPanicFailOpen 采集 panic 被 recover 兜成恒 exit 0
// （机械态是增值非关键路径——fail-open 落点验证）。
func TestHookStopCheckpointPanicFailOpen(t *testing.T) {
	dataDir, repo := newCPEnv(t, false)
	deps := &cpDeps{
		head:  func(string) (string, bool) { panic("boom") },
		dirty: func(string) int { return 0 },
		plan:  func(string) (string, bool) { return "", false },
	}
	var out bytes.Buffer
	if code := hookStopRun(cpArgs(dataDir), strings.NewReader(cpStdin(repo, "sess-panic")), &out, deps); code != 0 {
		t.Fatalf("panic 应兜成恒 exit 0，得 %d", code)
	}
	if out.String() != "" {
		t.Fatalf("panic 路径 stdout 应空: %q", out.String())
	}
}
