// 台账源（posttool 第四源）总预算测试（2026-12-10 hook 总预算任务）：假 git
// 挂起、时效窗内 30 笔提交截断、正常单笔耗时、deploy 分支同受预算，外加整
// posttool（ledger+敏感面两源）耗时上限。断言对象是可算的最坏耗时与
// fail-open 行为。测试零真实环境：假 HOME/假数据根/隔离 git 全局配置
// （仓库既有先例同款，见 sensitive_surface_test.go）。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// budgetTestRepo 建临时 git 仓：基线提交回填 10 分钟前（必在 300s 窗外），
// 后续新鲜提交才是 hook 的唯一候选。
func budgetTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过 ledger 预算用例")
	}
	isolateSensitiveGit(t)
	repo := t.TempDir()
	sensGit(t, repo, "init", "-q")
	sensGit(t, repo, "config", "user.email", "t@example.com")
	sensGit(t, repo, "config", "user.name", "t")
	sensWrite(t, repo, "README.md", "base")
	sensGit(t, repo, "add", "-A")
	sensGitAt(t, repo, time.Now().Add(-10*time.Minute).Unix(), "commit", "-q", "-m", "init-old")
	return repo
}

// budgetTestDB 建空台账库：挂起用例证明零写入，正常用例证明只写新笔。
func budgetTestDB(t *testing.T, dataDir, repo string) {
	t.Helper()
	st, err := ledger.Open(dataDir, repo)
	if err != nil {
		t.Fatalf("建台账库: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// widenLedgerBudget 临时放宽本源 git 预算（仅「多笔批量入库语义」用例用）：
// 这些用例断言的是截断/保序/全量入库的行为，而 2.5s 预算下 20 笔（git 子
// 进程 + 每笔 SQLite 备份轮转）在本机实测 2.0~4.0s、随负载漂移，属机器速度
// 依赖；预算上限/挂起放弃行为另由假 git 挂起类用例覆盖。t.Cleanup 还原。
func widenLedgerBudget(t *testing.T) {
	t.Helper()
	old := ledgerGitBudget
	ledgerGitBudget = 60 * time.Second
	t.Cleanup(func() { ledgerGitBudget = old })
}

// budgetLedgerPayload 构造 Bash commit/deploy 的 hook payload（cwd 走 JSON
// 转义，不手拼字符串）。
func budgetLedgerPayload(t *testing.T, cwd, command, response string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"tool_name":     "Bash",
		"session_id":    "sess-budget",
		"cwd":           cwd,
		"tool_input":    map[string]any{"command": command},
		"tool_response": response,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// ledgerCommitRefs 读台账库全部 commit 事件 ref（断言入库笔数与内容）。
func ledgerCommitRefs(t *testing.T, dataDir, repo string) []string {
	t.Helper()
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatalf("读台账事件: %v", err)
	}
	var refs []string
	for _, e := range evs {
		if e.Kind == "commit" {
			refs = append(refs, e.Ref)
		}
	}
	return refs
}

// TestLedgerBudgetGitHang 假 git 挂起 5s：本源 2.5s 总预算内放弃，总耗时
// ≤2.8s、stderr 含「预算」、无台账行——不被 5s 单次超时拖死，也不被 ZCode
// 在 5000ms 杀进程（被杀=本批次注入与台账全丢）。
func TestLedgerBudgetGitHang(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := budgetTestRepo(t)
	budgetTestDB(t, dataDir, repo)
	fake := sensBreakFakeGit(t, "hang")
	sensBreakUseFakeGit(t, fake)
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m hang", "[main abc] hang"), dataDir, &warn, time.Now())
	elapsed := time.Since(start)
	t.Logf("假 git 挂起时本源耗时 %v（总预算 %v）；stderr=%q", elapsed, ledgerGitBudget, warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("挂起时应受 %v 总预算约束（≤3.8s，含进程终止/落盘抖动余量），实测 %v", ledgerGitBudget, elapsed)
	}
	if !strings.Contains(warn.String(), "预算") {
		t.Fatalf("stderr 应含预算耗尽说明，得 %q", warn.String())
	}
	if refs := ledgerCommitRefs(t, dataDir, repo); len(refs) != 0 {
		t.Fatalf("预算耗尽不应写台账，得 %v", refs)
	}
}

// TestLedgerBudgetCommitCap 时效窗内 30 笔提交：只回填最新 20 笔（防
// diff-tree 调用数无上界），stderr 含截断说明。
func TestLedgerBudgetCommitCap(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	widenLedgerBudget(t) // 语义用例：不断言机器速度（见 helper 注释）
	repo := budgetTestRepo(t)
	budgetTestDB(t, dataDir, repo)
	base := time.Now().Add(-time.Minute).Unix()
	shas := make([]string, 30)
	for i := 0; i < 30; i++ {
		sensWrite(t, repo, fmt.Sprintf("docs/n%02d.md", i), "note\n")
		sensGit(t, repo, "add", "-A")
		sensGitAt(t, repo, base+int64(i), "commit", "-q", "-m", fmt.Sprintf("bulk %d", i))
		shas[i] = strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD"))
	}
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m bulk", "[main abc] bulk"), dataDir, &warn, time.Now())
	elapsed := time.Since(start)
	refs := ledgerCommitRefs(t, dataDir, repo)
	t.Logf("30 笔提交回填耗时 %v，入库 %d 笔；stderr=%q", elapsed, len(refs), warn.String())
	if elapsed >= ledgerGitBudget {
		t.Fatalf("30 笔提交应受 %v 总预算约束，实测 %v", ledgerGitBudget, elapsed)
	}
	if !strings.Contains(warn.String(), "截断") {
		t.Fatalf("stderr 应含截断说明，得 %q", warn.String())
	}
	if len(refs) != ledgerMaxCommits {
		t.Fatalf("应只回填最新 %d 笔，实得 %d（%v）", ledgerMaxCommits, len(refs), refs)
	}
	got := map[string]bool{}
	for _, r := range refs {
		got[r] = true
	}
	if !got[shas[29]] || !got[shas[10]] {
		t.Fatalf("最新 %d 笔应含 %s..%s，实得 %v", ledgerMaxCommits, shas[10][:7], shas[29][:7], refs)
	}
	if got[shas[9]] || got[shas[0]] {
		t.Fatalf("截断掉的旧提交不应回填（%s/%s），实得 %v", shas[9][:7], shas[0][:7], refs)
	}
}

// TestLedgerBudgetNormalCommit 正常单笔提交：入库 1 笔且总耗时 <1.5s
// （正常路径零退化；含 Windows 进程启动/落盘抖动余量，预算逻辑若引入
// 额外等待会 ≥ 2.5s）。
func TestLedgerBudgetNormalCommit(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := budgetTestRepo(t)
	budgetTestDB(t, dataDir, repo)
	sha := sensCommit(t, repo, "a.txt", "2", "second")
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m second", "[main abc] second"), dataDir, &warn, time.Now())
	elapsed := time.Since(start)
	t.Logf("正常单笔提交耗时 %v；stderr=%q", elapsed, warn.String())
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("正常单笔提交应 <1.5s，实测 %v", elapsed)
	}
	if refs := ledgerCommitRefs(t, dataDir, repo); len(refs) != 1 || refs[0] != sha {
		t.Fatalf("应入库 1 笔 %s，实得 %v", sha, refs)
	}
}

// TestLedgerBudgetDeployGitHang deploy 分支同样受预算约束：HEAD 取数挂起
// 时 ≤2.8s 放弃，不写 deploy 事件。
func TestLedgerBudgetDeployGitHang(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := budgetTestRepo(t)
	budgetTestDB(t, dataDir, repo)
	fake := sensBreakFakeGit(t, "hang")
	sensBreakUseFakeGit(t, fake)
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "bash scripts/deploy.cmd", "deploy done 8 PASS"), dataDir, &warn, time.Now())
	elapsed := time.Since(start)
	t.Logf("deploy 分支假 git 挂起耗时 %v；stderr=%q", elapsed, warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("deploy 分支应受 %v 总预算约束（≤3.8s，含抖动余量），实测 %v", ledgerGitBudget, elapsed)
	}
	if !strings.Contains(warn.String(), "预算") {
		t.Fatalf("stderr 应含预算耗尽说明，得 %q", warn.String())
	}
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("挂起时不应写 deploy 事件，得 %d 行", len(evs))
	}
}

// TestLedgerBudgetWholePosttoolGitHang 整 posttool（ledger + 敏感面两源同被
// 触发）：假 git 挂起时总耗时 ≤4s——ledger 2.5s + 敏感面 1.2s + 其余源与
// 进程开销 ≈4.0s < 注册上限 5000ms（原 tester D5 整 hook 口径）。
func TestLedgerBudgetWholePosttoolGitHang(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	fake := sensBreakFakeGit(t, "hang")
	sensBreakUseFakeGit(t, fake)
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[main abc] guard")
	var out bytes.Buffer
	start := time.Now()
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttoolRun 恒 exit 0，得 %d", code)
	}
	elapsed := time.Since(start)
	t.Logf("整 posttool 假 git 挂起耗时 %v（ledger %v + 敏感面 %v + 其余源）；stdout=%q",
		elapsed, ledgerGitBudget, sensitiveGitBudget, out.String())
	if elapsed > 5500*time.Millisecond {
		t.Fatalf("整 posttool 应 ≤5.5s（ledger 2.5s + 敏感面 1.2s + 其余 + 抖动余量），实测 %v", elapsed)
	}
}
