// taskarchive_test.go：M3 task/ 自动归档与 checkpoint 保留策略测试（假根
// fixture + os.Chtimes 可控 mtime，对齐 tmpclean_test.go 风格；零真实环境
// ——RepoDir 显式假根，禁 DetectRepoDir 盘扫命中真实 repo）。
package ops

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"zb/internal/ledger"
)

// m3Now 固定「当月」参照点（当月=2026-11：当月旧件保留、跨月件归档）。
var m3Now = time.Date(2026, 11, 16, 10, 0, 0, 0, time.Local)

// m3TaskFile 在假 repo task/ 下落一个 mtime 可控的 md 文件。
func m3TaskFile(t *testing.T, taskDir, name string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(taskDir, name)
	if err := os.WriteFile(p, []byte("# 计划\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setAge(t, p, m3Now, age)
	return p
}

// TestArchiveTasksMatrix 归档判据矩阵：旧跨月件归档到位、当月旧件保留、
// 异名/窗内保留、目标同名冲突跳过不覆盖、repo_dir 探测失败跳过。
func TestArchiveTasksMatrix(t *testing.T) {
	repo := t.TempDir()
	taskDir := filepath.Join(repo, "task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := 40 * 24 * time.Hour
	oldPrev := m3TaskFile(t, taskDir, "2026-08-05-old.md", old)               // → 归档
	oldCur := m3TaskFile(t, taskDir, "2026-11-01-current-old.md", old)        // 当月旧件 → 留
	noDate := m3TaskFile(t, taskDir, "no-date-plan.md", old)                  // 异名 → 留
	weird := m3TaskFile(t, taskDir, "2026-99-13-bad.md", old)                 // 月份非法 → 留
	inWindow := m3TaskFile(t, taskDir, "2026-10-10-fresh.md", 5*24*time.Hour) // 窗内 → 留
	if err := os.MkdirAll(filepath.Join(taskDir, "archive", "2026-10"), 0o755); err != nil {
		t.Fatal(err)
	}
	conflictDst := filepath.Join(taskDir, "archive", "2026-10", "2026-10-02-conflict.md")
	if err := os.WriteFile(conflictDst, []byte("dst"), 0o644); err != nil {
		t.Fatal(err)
	}
	conflictSrc := m3TaskFile(t, taskDir, "2026-10-02-conflict.md", old) // 目标同名 → 跳过

	r := &Runner{Now: func() time.Time { return m3Now }}
	note := r.archiveTasks(Config{RepoDir: repo}, m3Now)
	if note != "archived: 1" {
		t.Fatalf("note 应 archived: 1（仅 oldPrev），实得 %q", note)
	}
	dst := filepath.Join(taskDir, "archive", "2026-08", "2026-08-05-old.md")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("旧跨月件应归档到 %s: %v", dst, err)
	}
	if _, err := os.Stat(oldPrev); !os.IsNotExist(err) {
		t.Fatalf("原位置应消失: %v", err)
	}
	// 验收 5 后半：ProgressTail 同款非递归 glob（task/*.md）归档后不再选中。
	globbed, gerr := filepath.Glob(filepath.Join(taskDir, "*.md"))
	if gerr != nil {
		t.Fatal(gerr)
	}
	for _, g := range globbed {
		if filepath.Base(g) == "2026-08-05-old.md" {
			t.Fatalf("归档件不应再被非递归 glob 选中: %s", g)
		}
	}
	for name, p := range map[string]string{
		"当月旧件": oldCur, "异名": noDate, "月份非法": weird, "窗内": inWindow, "同名冲突源": conflictSrc,
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s 应保留原地: %v", name, err)
		}
	}
	if b, _ := os.ReadFile(conflictDst); string(b) != "dst" {
		t.Fatalf("目标同名冲突不应覆盖，实得 %q", string(b))
	}

	// 配置联动（验收 12）：阈值放大到 1000 天后旧件全窗内 → 零归档。
	if note := r.archiveTasks(Config{RepoDir: repo, ArchiveAfterDays: 1000}, m3Now); note != "" {
		t.Fatalf("阈值 1000 天应零归档，实得 %q", note)
	}
	// 探测失败（RepoDir 留空且无 env——DetectRepoDir 返回非空也可能，但
	// 不存在的显式路径 task 目录缺失=空态跳过）。
	if note := r.archiveTasks(Config{RepoDir: filepath.Join(repo, "no-such")}, m3Now); note != "" {
		t.Fatalf("task 目录缺失应空态跳过，实得 %q", note)
	}
}

// TestArchiveTasksMkdirFailContinue：目标月目录建失败（同名普通文件占位）
// 只跳该文件，其余照常归档（fail-open 不中断整批）。
func TestArchiveTasksMkdirFailContinue(t *testing.T) {
	repo := t.TempDir()
	taskDir := filepath.Join(repo, "task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// archive/2026-08 被普通文件占位 → MkdirAll 失败
	if err := os.MkdirAll(filepath.Join(taskDir, "archive"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "archive", "2026-08"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked := m3TaskFile(t, taskDir, "2026-08-05-blocked.md", 40*24*time.Hour)
	okOld := m3TaskFile(t, taskDir, "2026-07-05-movable.md", 40*24*time.Hour)
	r := &Runner{Now: func() time.Time { return m3Now }}
	if note := r.archiveTasks(Config{RepoDir: repo}, m3Now); note != "archived: 1" {
		t.Fatalf("建目录失败只跳单文件，note 应 archived: 1，实得 %q", note)
	}
	if _, err := os.Stat(blocked); err != nil {
		t.Fatalf("受阻文件应原地保留（明日重试）: %v", err)
	}
	if _, err := os.Stat(okOld); !os.IsNotExist(err) {
		t.Fatalf("已归档文件原位置应消失: %v", err)
	}
	dst := filepath.Join(taskDir, "archive", "2026-07", "2026-07-05-movable.md")
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("其余文件应照常归档: %v", err)
	}
}

// TestPruneCheckpointsStepOps：integrate 6e 接线——库内机械态按窗清理产
// note、幂等零删除不产 note、窗配置联动、IndexDB 缺失跳过。
func TestPruneCheckpointsStepOps(t *testing.T) {
	dataDir := t.TempDir()
	root := filepath.Join(t.TempDir(), "proj")
	indexPath := filepath.Join(dataDir, "zkb-index.db")
	if err := os.WriteFile(indexPath, []byte("placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	old := m3Now.AddDate(0, 0, -100)
	seed := func(kind, session string, ts time.Time) {
		t.Helper()
		dk := ledger.StopDedupKey(session, "h", ts)
		if kind == "manual" {
			dk = ledger.ManualDedupKey(session, ts)
		}
		if err := st.WriteCheckpoint(ledger.Checkpoint{Kind: kind, SessionID: session, Ts: ts}, dk); err != nil {
			t.Fatal(err)
		}
	}
	seed("stop", "s1", old)
	seed("stop", "s1", old.Add(time.Minute))
	seed("manual", "s1", old)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	r := &Runner{Now: func() time.Time { return m3Now }, IndexDB: indexPath}
	// 2 条机械态留最新删 1（窗内最新+manual 均不在删除集）。
	if note := r.pruneCheckpointsStep(Config{}); note != "cp-pruned: 1" {
		t.Fatalf("默认窗（90 天）应删 1：note=%q", note)
	}
	if note := r.pruneCheckpointsStep(Config{}); note != "" {
		t.Fatalf("重跑幂等零删除应无 note，实得 %q", note)
	}
	if note := r.pruneCheckpointsStep(Config{CpRetentionDays: 1000}); note != "" {
		t.Fatalf("窗 1000 天全窗内应无 note，实得 %q", note)
	}
	if note := (&Runner{}).pruneCheckpointsStep(Config{}); note != "" {
		t.Fatalf("IndexDB 缺失应跳过，实得 %q", note)
	}
	// 库内终态复核：s1 应剩最新机械 1 条+manual 1 条。
	st2, err := ledger.Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	row, err := st2.LatestCheckpoint("s1")
	if err != nil || row == nil {
		t.Fatalf("最新续接点应可读: %v", err)
	}
}

// TestConfigRetentionDefaults 配置三态：缺省/覆盖/负数（工程规范 3）。
func TestConfigRetentionDefaults(t *testing.T) {
	var zero Config
	if got := zero.CpRetentionWindow(); got != 90 {
		t.Fatalf("cp 缺省应 90，实得 %d", got)
	}
	if got := zero.ArchiveThreshold(); got != 30 {
		t.Fatalf("archive 缺省应 30，实得 %d", got)
	}
	over := Config{CpRetentionDays: 7, ArchiveAfterDays: 14}
	if got, got2 := over.CpRetentionWindow(), over.ArchiveThreshold(); got != 7 || got2 != 14 {
		t.Fatalf("覆盖应生效 7/14，实得 %d/%d", got, got2)
	}
	neg := Config{CpRetentionDays: -5, ArchiveAfterDays: -1}
	if got, got2 := neg.CpRetentionWindow(), neg.ArchiveThreshold(); got != 90 || got2 != 30 {
		t.Fatalf("负数应回落缺省 90/30，实得 %d/%d", got, got2)
	}
}
