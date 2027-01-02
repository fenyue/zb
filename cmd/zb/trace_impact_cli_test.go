package main

// 改动影响面 CLI 测试（2027-01-02 REQ-036）：
//   - TestTraceRunAffected：trace run 默认只跑受影响用例 + --full 全量 +
//     改动点/影响点输出 + scope=affected/changed_files 落库 + 全部新鲜跳过；
//   - TestTraceImpactCLI：add-test/update-test --impact 与 show 显示影响点
//     （显式/自动推导/未映射）。
// 假根 + 假执行件（沙箱起不了 Git Bash，traceExecFn 可替换）。

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"zb/internal/ledger"
)

// openTraceTestDB 只读打开台账库（测试核对落库列用）。
func openTraceTestDB(t *testing.T, data, repo string) *sql.DB {
	t.Helper()
	dbPath := ledger.DBPath(data, repo)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		t.Fatalf("open ledger db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestTraceRunAffected(t *testing.T) {
	// 计数型假执行件：验证默认只跑受影响用例（未受影响不执行）
	execCalls := 0
	oldExec := traceExecFn
	traceExecFn = func(_ string, cmd string, _ time.Duration) (int, string, bool) {
		execCalls++
		switch cmd {
		case "echo ok":
			return 0, "ok\n", false
		case "false":
			return 1, "", false
		}
		return 127, "", false
	}
	t.Cleanup(func() { traceExecFn = oldExec })

	repo := expNewRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "readme.md"), []byte("# docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expTestGit(t, repo, "add", "-A")
	expTestGit(t, repo, "commit", "-q", "-m", "docs")
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	withBase := func(args ...string) []string { return append(args, base...) }

	if rc, out, errOut := traceRunCapture(t, withBase("add-req", "需求一")...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	if rc, out, errOut := traceRunCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "影响work", "--cmd", "echo ok", "--expect", "rc=0", "--impact", "work.txt")...); rc != 0 {
		t.Fatalf("add-test 1 rc=%d out=%s err=%s", rc, out, errOut)
	}
	if rc, out, errOut := traceRunCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "影响docs", "--cmd", "echo ok", "--expect", "rc=0", "--impact", "docs/**")...); rc != 0 {
		t.Fatalf("add-test 2 rc=%d out=%s err=%s", rc, out, errOut)
	}

	// 1) 首次默认 run：两条均未跑（pending）→ 均受影响；改动 work.txt 落 changed_files
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, errOut := traceRunCapture(t, withBase("run")...)
	if rc != 0 {
		t.Fatalf("run affected rc=%d out=%s err=%s", rc, out, errOut)
	}
	for _, want := range []string{
		"改动点: ", "work.txt",
		"受影响用例: TC-001（影响点: work.txt）",
		"受影响用例: TC-002（影响点: docs/**）",
		"PASS TC-001", "PASS TC-002",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("run 输出缺 %q:\n%s", want, out)
		}
	}
	if execCalls != 2 {
		t.Fatalf("首次应执行 2 条受影响用例，实得 %d", execCalls)
	}
	db := openTraceTestDB(t, data, repo)
	var scope, changedFiles, resFP string
	if err := db.QueryRow(`SELECT scope,changed_files FROM test_runs ORDER BY ts DESC,id DESC LIMIT 1`).Scan(&scope, &changedFiles); err != nil {
		t.Fatalf("读 test_runs: %v", err)
	}
	if scope != ledger.RunScopeAffected {
		t.Fatalf("受影响轮 scope=%q 期望 %q", scope, ledger.RunScopeAffected)
	}
	if !strings.Contains(changedFiles, "work.txt") {
		t.Fatalf("changed_files=%q 应含 work.txt", changedFiles)
	}
	if err := db.QueryRow(`SELECT input_fp FROM test_results WHERE test_id='TC-001' ORDER BY ts DESC LIMIT 1`).Scan(&resFP); err != nil || strings.TrimSpace(resFP) == "" {
		t.Fatalf("test_results.input_fp 应非空: fp=%q err=%v", resFP, err)
	}
	var runs int
	_ = db.QueryRow(`SELECT COUNT(*) FROM test_runs`).Scan(&runs)
	if runs != 1 {
		t.Fatalf("test_runs=%d 期望 1", runs)
	}

	// 2) 再跑默认：全部新鲜 → 跳过 exit 0，不产生新轮次、不执行用例
	execCalls = 0
	rc, out, errOut = traceRunCapture(t, withBase("run")...)
	if rc != 0 || !strings.Contains(out, "无受影响用例（全部新鲜），跳过") {
		t.Fatalf("全部新鲜应跳过: rc=%d out=%s err=%s", rc, out, errOut)
	}
	if execCalls != 0 {
		t.Fatalf("全部新鲜不应执行用例，实得 %d 次", execCalls)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM test_runs`).Scan(&runs)
	if runs != 1 {
		t.Fatalf("跳过不应落新轮次，test_runs=%d", runs)
	}

	// 3) 改 docs/readme.md → 只有 TC-002 受影响
	if err := os.WriteFile(filepath.Join(repo, "docs", "readme.md"), []byte("# docs v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 文件内容哈希进程内缓存：测试里改文件后清缓存模拟新进程
	ledger.ResetImpactCache()
	execCalls = 0
	rc, out, errOut = traceRunCapture(t, withBase("run")...)
	if rc != 0 {
		t.Fatalf("run 单受影响 rc=%d out=%s err=%s", rc, out, errOut)
	}
	if execCalls != 1 {
		t.Fatalf("应只执行 1 条受影响用例，实得 %d", execCalls)
	}
	if !strings.Contains(out, "受影响用例: TC-002（影响点: docs/**）") || strings.Contains(out, "受影响用例: TC-001") {
		t.Fatalf("受影响映射不对:\n%s", out)
	}
	if !strings.Contains(out, "docs/readme.md") {
		t.Fatalf("改动点应列 docs/readme.md:\n%s", out)
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM test_runs`).Scan(&runs)
	if runs != 2 {
		t.Fatalf("test_runs=%d 期望 2", runs)
	}

	// 4) --full：跑全部 auto，scope=full，落 changed_files
	execCalls = 0
	rc, out, errOut = traceRunCapture(t, withBase("run", "--full")...)
	if rc != 0 {
		t.Fatalf("run --full rc=%d out=%s err=%s", rc, out, errOut)
	}
	if execCalls != 2 {
		t.Fatalf("--full 应执行全部 2 条 auto 用例，实得 %d", execCalls)
	}
	if err := db.QueryRow(`SELECT scope,changed_files FROM test_runs ORDER BY ts DESC,id DESC LIMIT 1`).Scan(&scope, &changedFiles); err != nil {
		t.Fatalf("读 test_runs(--full): %v", err)
	}
	if scope != ledger.RunScopeFull {
		t.Fatalf("--full 轮 scope=%q 期望 full", scope)
	}
	if !strings.Contains(changedFiles, "docs/readme.md") {
		t.Fatalf("--full changed_files=%q 应含 docs/readme.md", changedFiles)
	}
}

func TestTraceImpactCLI(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	withBase := func(args ...string) []string { return append(args, base...) }

	if rc, out, errOut := traceRunCapture(t, withBase("add-req", "需求一")...); rc != 0 {
		t.Fatalf("add-req rc=%d out=%s err=%s", rc, out, errOut)
	}
	// add-test --impact 显式影响点
	if rc, out, errOut := traceRunCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "显式影响点",
		"--cmd", "echo ok", "--expect", "rc=0", "--impact", "internal/ledger/**, scripts/test.sh")...); rc != 0 {
		t.Fatalf("add-test --impact rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, _ := traceRunCapture(t, withBase("show", "TC-001")...)
	if rc != 0 || !strings.Contains(out, "影响点: internal/ledger/**, scripts/test.sh") {
		t.Fatalf("show 应显示显式影响点: rc=%d\n%s", rc, out)
	}
	// update-test --impact
	if rc, out, errOut := traceRunCapture(t, withBase("update-test", "TC-001", "--impact", "docs/**")...); rc != 0 {
		t.Fatalf("update-test --impact rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, _ = traceRunCapture(t, withBase("show", "TC-001")...)
	if rc != 0 || !strings.Contains(out, "影响点: docs/**") {
		t.Fatalf("show 应显示更新后影响点: rc=%d\n%s", rc, out)
	}
	// 未映射用例
	if rc, out, errOut := traceRunCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "未映射",
		"--cmd", "echo hi", "--expect", "rc=0")...); rc != 0 {
		t.Fatalf("add-test 未映射 rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, _ = traceRunCapture(t, withBase("show", "TC-002")...)
	if rc != 0 || !strings.Contains(out, "影响点: 未映射（任何改动都重跑）") {
		t.Fatalf("未映射应显示保守提示: rc=%d\n%s", rc, out)
	}
	// 自动推导：go test 包参数
	if rc, out, errOut := traceRunCapture(t, withBase("add-test", "--req", "REQ-001", "--title", "推导",
		"--cmd", "go test ./internal/ledger -count=1", "--expect", "rc=0")...); rc != 0 {
		t.Fatalf("add-test 推导 rc=%d out=%s err=%s", rc, out, errOut)
	}
	rc, out, _ = traceRunCapture(t, withBase("show", "TC-003")...)
	if rc != 0 || !strings.Contains(out, "影响点: ./internal/ledger") {
		t.Fatalf("show 应显示推导影响点: rc=%d\n%s", rc, out)
	}
	// JSON 形态带 impact 字段
	rc, out, _ = traceRunCapture(t, withBase("show", "TC-001", "--json")...)
	if rc != 0 || !strings.Contains(out, `"impact": "docs/**"`) {
		t.Fatalf("show --json 应带 impact: rc=%d\n%s", rc, out)
	}
	// 落库核对
	db := openTraceTestDB(t, data, repo)
	var impact string
	if err := db.QueryRow(`SELECT impact FROM testcases WHERE id='TC-001'`).Scan(&impact); err != nil || impact != "docs/**" {
		t.Fatalf("testcases.impact=%q err=%v 期望 docs/**", impact, err)
	}
}
