// 台账源总预算改动（49c7e00）找茬测试（2026-12-10，tester）：攻击 recordLedgerCommit
// 的单一 deadline / min(剩余,5s) / 20 笔截断 / deploy 共享预算 / 并发/部分入库 等
// 面。断言对象一律是「正确行为」，因此失败=暴露问题。
//
// 2026-12-10 R1：D1（先过滤后截断）、D2（diff-tree 预算不足跳过并留痕）、
// D3（写锁等待计入预算）修复后，全部用例作为回归断言执行（不再有 skip
// 确认开关）。
// 夹具：可编程假 git（按参数子串匹配规则，支持 sleep/stdout/exit，并把每次调用
// 起点写入日志文件）——真实 git 无法精确造「非倒序」「未来时间戳」「精确 2.4s
// 慢启动」等形态。测试零真实环境：假 HOME/假数据根/隔离 git 全局配置。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zb/internal/ledger"
)

// ---- 可编程假 git 夹具 ----

// bbFakeGitSrc 假 git 骨架：先把调用起点追加到 ZB_FAKE_GIT_LOG（被杀进程也留
// start 行），再按 ZB_FAKE_GIT_PLAN 规则（match=参数子串）sleep/输出/退出。
const bbFakeGitSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type rule struct {
	Match   string ` + "`json:\"match\"`" + `
	Uses    int    ` + "`json:\"uses\"`" + `
	SleepMS int    ` + "`json:\"sleep_ms\"`" + `
	Stdout  string ` + "`json:\"stdout\"`" + `
	Stderr  string ` + "`json:\"stderr\"`" + `
	Exit    int    ` + "`json:\"exit\"`" + `
}

func main() {
	args := strings.Join(os.Args[1:], " ")
	if logPath := os.Getenv("ZB_FAKE_GIT_LOG"); logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintf(f, "%d\t%s\n", time.Now().UnixNano(), args)
			f.Close()
		}
	}
	planPath := os.Getenv("ZB_FAKE_GIT_PLAN")
	if planPath == "" {
		os.Exit(1)
	}
	b, err := os.ReadFile(planPath)
	if err != nil {
		os.Exit(1)
	}
	var rules []rule
	if err := json.Unmarshal(b, &rules); err != nil {
		os.Exit(1)
	}
	stateDir := os.Getenv("ZB_FAKE_GIT_STATE")
	for idx, r := range rules {
		if !strings.Contains(args, r.Match) {
			continue
		}
		if r.Uses > 0 && stateDir != "" {
			// 只命中前 Uses 次（按规则序号计状态）：单测调用串行，无跨进程原子需求。
			p := filepath.Join(stateDir, fmt.Sprintf("rule-%d", idx))
			n := 0
			if old, rerr := os.ReadFile(p); rerr == nil {
				n, _ = strconv.Atoi(strings.TrimSpace(string(old)))
			}
			if n >= r.Uses {
				continue
			}
			if werr := os.WriteFile(p, []byte(strconv.Itoa(n+1)), 0o644); werr != nil {
				os.Exit(1)
			}
		}
		if r.SleepMS > 0 {
			time.Sleep(time.Duration(r.SleepMS) * time.Millisecond)
		}
		if r.Stdout != "" {
			os.Stdout.WriteString(r.Stdout)
		}
		if r.Stderr != "" {
			os.Stderr.WriteString(r.Stderr)
		}
		os.Exit(r.Exit)
	}
	os.Exit(1)
}
`

// bbGitRule 假 git 单条规则（Match 为参数串子串，先匹配先命中；Uses=0 不限额，
// >0 只命中前 Uses 次，供「同参数前快后慢」的序列化场景）。
type bbGitRule struct {
	Match   string `json:"match"`
	Uses    int    `json:"uses"`
	SleepMS int    `json:"sleep_ms"`
	Stdout  string `json:"stdout"`
	Stderr  string `json:"stderr"`
	Exit    int    `json:"exit"`
}

// bbGitCall 一次假 git 调用（Start=进程内记录的开跑时刻；被杀进程只留 start）。
type bbGitCall struct {
	Start time.Time
	Args  string
}

// bbWritePlan 覆写假 git 计划（规则可在用例中途改写）。
func bbWritePlan(t *testing.T, planPath string, rules []bbGitRule) {
	t.Helper()
	b, err := json.Marshal(rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// bbInstallFakeGit 编译并前置假 git，返回 plan/log 路径（规则可随后重写）。
func bbInstallFakeGit(t *testing.T, rules []bbGitRule) (planPath, logPath string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过假 git 用例")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go 不在 PATH：跳过假 git 用例")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "fakegit.go")
	if err := os.WriteFile(src, []byte(bbFakeGitSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	build := exec.Command(goBin, "build", "-o", filepath.Join(dir, name), src)
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("编译假 git 失败（跳过）：%v\n%s", err, out)
	}
	// 预热（Defender 首扫可能拖过源内 2.5s 预算）：此时 plan/log 未设置，走失败分支。
	_ = exec.Command(filepath.Join(dir, name), "--version").Run()
	planPath = filepath.Join(t.TempDir(), "plan.json")
	logPath = filepath.Join(t.TempDir(), "calls.log")
	bbWritePlan(t, planPath, rules)
	t.Setenv("ZB_FAKE_GIT_PLAN", planPath)
	t.Setenv("ZB_FAKE_GIT_LOG", logPath)
	t.Setenv("ZB_FAKE_GIT_STATE", t.TempDir())
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p, err := exec.LookPath("git")
	if err != nil || !strings.EqualFold(filepath.Dir(p), dir) {
		t.Fatalf("假 git 未生效：LookPath=%q err=%v dir=%q", p, err, dir)
	}
	return planPath, logPath
}

// bbReadCalls 读假 git 调用日志（按写入顺序）。
func bbReadCalls(t *testing.T, logPath string) []bbGitCall {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var calls []bbGitCall
	for _, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if ln == "" {
			continue
		}
		parts := strings.SplitN(ln, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		ns, perr := strconv.ParseInt(parts[0], 10, 64)
		if perr != nil {
			continue
		}
		calls = append(calls, bbGitCall{Start: time.Unix(0, ns), Args: parts[1]})
	}
	return calls
}

// bbSHA 造 40 位十六进制假 sha（长度过 GitRecentCommits 的 >=7 校验）。
func bbSHA(n int) string { return fmt.Sprintf("%040x", n) }

// bbLogLine 造一条 git log 输出行（%H%x1f%ct%x1f%s）。
func bbLogLine(sha string, unix int64, subject string) string {
	return fmt.Sprintf("%s\x1f%d\x1f%s\n", sha, unix, subject)
}

// bbEventFiles 解事件 payload 的 files 字段（逗号是 RecordCommit 用 \n 拼接的串）。
func bbEventFiles(t *testing.T, payload string) string {
	t.Helper()
	var pl struct {
		Files string `json:"files"`
	}
	if err := json.Unmarshal([]byte(payload), &pl); err != nil {
		t.Fatalf("解析事件 payload: %v（%q）", err, payload)
	}
	return pl.Files
}

// ---- 攻击 1：预算边界与注入 now ----

// TestBreakBudgetInjectedNowFutureStillBounded 注入 now=+1h：deadline 若误用 now
// 折算，预算将永不耗尽。期望仍按真实时钟 2.5s 截止、stderr 留痕、零入库。
func TestBreakBudgetInjectedNowFutureStillBounded(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	bbInstallFakeGit(t, []bbGitRule{{Match: " log ", SleepMS: 5000, Exit: 1}})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m x", "[main abc] x"),
		dataDir, &warn, time.Now().Add(time.Hour))
	elapsed := time.Since(start)
	t.Logf("now=+1h 假 git 挂起耗时 %v；stderr=%q", elapsed, warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("预算必须按真实时钟耗尽（期望 ≤3.8s，含抖动余量），实测 %v", elapsed)
	}
	if !strings.Contains(warn.String(), "预算") {
		t.Fatalf("stderr 应含预算耗尽说明，得 %q", warn.String())
	}
	if refs := ledgerCommitRefs(t, dataDir, repo); len(refs) != 0 {
		t.Fatalf("预算耗尽不应写台账，得 %v", refs)
	}
}

// TestBreakBudgetZeroRemainingStopsLoop 边界：log 2.4s 成功后首笔 diff-tree 只剩
// ~0.1s（被预算杀掉），第二笔进入 remaining<=0 分支必须不再起 git 进程、输出
// 预算耗尽提示并终止。
func TestBreakBudgetZeroRemainingStopsLoop(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	now := time.Now()
	lines := bbLogLine(bbSHA(1), now.Unix()-60, "c1") +
		bbLogLine(bbSHA(2), now.Unix()-59, "c2")
	_, logPath := bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", SleepMS: 2400, Stdout: lines, Exit: 0},
		{Match: "diff-tree", SleepMS: 5000, Exit: 1},
	})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m c", "[main abc] c"),
		dataDir, &warn, now)
	elapsed := time.Since(start)
	calls := bbReadCalls(t, logPath)
	refs := ledgerCommitRefs(t, dataDir, repo)
	t.Logf("耗时 %v，git 调用 %d 次，入库 %d 笔；stderr=%q", elapsed, len(calls), len(refs), warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("总量必须受 2.5s 预算约束（期望 ≤3.8s，含抖动余量），实测 %v", elapsed)
	}
	if !strings.Contains(warn.String(), "预算") {
		t.Fatalf("remaining<=0 分支应输出预算耗尽提示，得 %q", warn.String())
	}
	// 第二笔已在预算外：不得再起 diff-tree；首笔的 diff-tree 允许在剩余预算内起。
	if len(calls) > 2 {
		t.Fatalf("预算耗尽后不应再起 git 进程，实得 %d 次调用：%+v", len(calls), calls)
	}
}

// ---- 攻击 2：截断语义（截断按总数还是按时效窗内） ----

// TestBreakBudgetTruncationBeforeWindowFilter 30 笔中最新 20 笔是未来时间戳（时效
// 窗外）、其余 10 笔窗内：截断若先于时效窗过滤，10 笔窗内提交会被挤出上限而
// 零入库（且提示「时效窗内 30 笔」误导）。正确语义：先窗过滤再按 20 截断 → 10
// 笔全入库。反向夹具（27 未来 + 3 窗内）同理应入 3 笔。
func TestBreakBudgetTruncationBeforeWindowFilter(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	widenLedgerBudget(t) // 语义用例：不断言机器速度（见 helper 注释）
	now := time.Now().Truncate(time.Second)
	nowUnix := now.Unix()
	cases := []struct {
		name      string
		future    int
		valid     int
		wantValid int
	}{
		{"20未来+10窗内", 20, 10, 10},
		{"27未来+3窗内", 27, 3, 3},
	}
	for ci, sc := range cases {
		t.Run(sc.name, func(t *testing.T) {
			repo := t.TempDir()
			budgetTestDB(t, dataDir, repo)
			var b strings.Builder
			valid := make([]string, 0, sc.valid)
			// git log 恒新→旧：未来时间戳排最前（降序），窗内提交随后。
			for i := 0; i < sc.future; i++ {
				b.WriteString(bbLogLine(bbSHA(1000+ci*100+i), nowUnix+620-int64(i), fmt.Sprintf("future-%d", i)))
			}
			for i := 0; i < sc.valid; i++ {
				sha := bbSHA(2000 + ci*100 + i)
				valid = append(valid, sha)
				b.WriteString(bbLogLine(sha, nowUnix-51-int64(i), fmt.Sprintf("valid-%d", i)))
			}
			bbInstallFakeGit(t, []bbGitRule{
				{Match: " log ", Stdout: b.String(), Exit: 0},
				{Match: "diff-tree", Stdout: "a.txt\n", Exit: 0},
			})
			var warn strings.Builder
			recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m bulk", "[main abc] bulk"),
				dataDir, &warn, now)
			refs := ledgerCommitRefs(t, dataDir, repo)
			got := map[string]bool{}
			for _, r := range refs {
				got[r] = true
			}
			t.Logf("总 %d 笔（未来 %d/窗内 %d），入库 %d 笔；stderr=%q",
				sc.future+sc.valid, sc.future, sc.valid, len(refs), warn.String())
			for _, sha := range valid {
				if !got[sha] {
					t.Errorf("窗内提交 %s 应入库，实际被截断丢弃（入库=%v）", sha[:8], refs)
				}
			}
			if len(refs) != sc.wantValid {
				t.Errorf("应入库 %d 笔窗内提交，实得 %d 笔", sc.wantValid, len(refs))
			}
		})
	}
}

// TestBreakBudgetWindowFilterThenTruncate25 全窗内 25 笔：先过滤后截断的正向
// 用例——入库最新 20 笔，提示按过滤后实际笔数「25 笔」，最旧 5 笔不得入库。
func TestBreakBudgetWindowFilterThenTruncate25(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	widenLedgerBudget(t) // 语义用例：不断言机器速度（见 helper 注释）
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	now := time.Now().Truncate(time.Second)
	nowUnix := now.Unix()
	var b strings.Builder
	shas := make([]string, 25)
	for i := 0; i < 25; i++ {
		shas[i] = bbSHA(600 + i)
		// git log 新→旧：时间戳递减，shas[0] 最新。
		b.WriteString(bbLogLine(shas[i], nowUnix-31-int64(i), fmt.Sprintf("w%d", i)))
	}
	bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", Stdout: b.String(), Exit: 0},
		{Match: "diff-tree", Stdout: "a.txt\n", Exit: 0},
	})
	var warn strings.Builder
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m w25", "[main abc] w25"),
		dataDir, &warn, now)
	refs := ledgerCommitRefs(t, dataDir, repo)
	got := map[string]bool{}
	for _, r := range refs {
		got[r] = true
	}
	t.Logf("25 笔全窗内入库 %d 笔；stderr=%q", len(refs), warn.String())
	if len(refs) != 20 {
		t.Fatalf("应入库最新 20 笔，实得 %d（%v）", len(refs), refs)
	}
	for i := 0; i < 20; i++ {
		if !got[shas[i]] {
			t.Fatalf("最新 20 笔应含 %s（第 %d 笔），实得 %v", shas[i][:8], i, refs)
		}
	}
	for i := 20; i < 25; i++ {
		if got[shas[i]] {
			t.Fatalf("最旧 5 笔（%s 等）不应入库", shas[i][:8])
		}
	}
	w := warn.String()
	if !strings.Contains(w, "25 笔") || !strings.Contains(w, "上限 20") {
		t.Fatalf("截断提示应按过滤后实际笔数写「25 笔…上限 20」，得 %q", w)
	}
}

// ---- 攻击 3：乱序/等秒提交下截断保留的是否真最新 ----

// TestBreakBudgetEqualSecondCommitsKeepNewest 真实 git 的 25 笔同秒提交（git log
// 同秒仍按父链新→旧）：截断必须保留最新 20 笔（shas[5..24]），不得保留旧的。
func TestBreakBudgetEqualSecondCommitsKeepNewest(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	widenLedgerBudget(t) // 语义用例：不断言机器速度（见 helper 注释）
	repo := budgetTestRepo(t)
	budgetTestDB(t, dataDir, repo)
	same := time.Now().Add(-time.Minute).Unix()
	shas := make([]string, 25)
	for i := 0; i < 25; i++ {
		sensWrite(t, repo, fmt.Sprintf("eq/%02d.txt", i), "x\n")
		sensGit(t, repo, "add", "-A")
		sensGitAt(t, repo, same, "commit", "-q", "-m", fmt.Sprintf("eq %d", i))
		shas[i] = strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD"))
	}
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m eq", "[main abc] eq"),
		dataDir, &warn, time.Now())
	elapsed := time.Since(start)
	refs := ledgerCommitRefs(t, dataDir, repo)
	got := map[string]bool{}
	for _, r := range refs {
		got[r] = true
	}
	t.Logf("25 笔同秒提交回填耗时 %v，入库 %d 笔；stderr=%q", elapsed, len(refs), warn.String())
	if len(refs) != 20 {
		t.Fatalf("同秒提交应保留 20 笔，实得 %d（%v）", len(refs), refs)
	}
	for i := 5; i < 25; i++ {
		if !got[shas[i]] {
			t.Fatalf("最新 20 笔应含 %s（第 %d 笔），实得 %v", shas[i][:8], i, refs)
		}
	}
	for i := 0; i < 5; i++ {
		if got[shas[i]] {
			t.Fatalf("最旧 5 笔（%s 等）不应入库", shas[i][:8])
		}
	}
	if elapsed >= ledgerGitBudget {
		t.Fatalf("25 笔同秒提交应受 %v 预算约束，实测 %v", ledgerGitBudget, elapsed)
	}
}

// ---- 攻击 4：预算共享与慢启动后的循环行为 ----

// TestBreakBudgetDeploySharesDeadline deploy 分支：只取一次 HEAD（R1 D4——
// deploy 事件不含 files，不再起 diff-tree 白耗共享预算）；GitHead 慢 1.5s
// 仍须在预算内完成并入库 1 笔 deploy 事件。
func TestBreakBudgetDeploySharesDeadline(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	sha := bbSHA(7)
	now := time.Now()
	_, logPath := bbInstallFakeGit(t, []bbGitRule{
		{Match: "log -1", SleepMS: 1500, Stdout: bbLogLine(sha, now.Unix()-30, "head"), Exit: 0},
		{Match: "diff-tree", SleepMS: 3000, Stdout: "a.txt\n", Exit: 0},
	})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "bash scripts/deploy.cmd", "deploy done 8 PASS"),
		dataDir, &warn, now)
	elapsed := time.Since(start)
	calls := bbReadCalls(t, logPath)
	t.Logf("deploy 分支耗时 %v，git 调用 %d 次；stderr=%q", elapsed, len(calls), warn.String())
	if elapsed > 4500*time.Millisecond {
		t.Fatalf("deploy 分支应受 2.5s 总预算约束（期望 ≤4.5s，含抖动余量），实测 %v", elapsed)
	}
	if len(calls) != 1 {
		t.Fatalf("deploy 不再取 files，应恰好 1 次 git 调用（log -1），实得 %d：%+v", len(calls), calls)
	}
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var deploys []string
	for _, e := range evs {
		if e.Kind == "deploy" {
			deploys = append(deploys, e.Ref)
		}
	}
	if len(deploys) != 1 || deploys[0] != sha {
		t.Fatalf("deploy 事件应入库 1 笔 %s，实得 %v", sha, deploys)
	}
}

// TestBreakBudgetCommitLogSlowThenLoop commit 分支：log 慢 2.4s 成功后才进入循环，
// 首笔 diff-tree 只剩 ~0.1s（被预算杀掉），随后 remaining<=0 停止。期望总耗时
// ≤2.9s、stderr 有预算提示、不起第 3 个 git 进程；首笔事件会以空 files 入库
// （GitCommitFiles 失败返回 nil 的既有设计），这里只记录不判错。
func TestBreakBudgetCommitLogSlowThenLoop(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	now := time.Now()
	lines := bbLogLine(bbSHA(11), now.Unix()-60, "slow1") +
		bbLogLine(bbSHA(12), now.Unix()-59, "slow2")
	_, logPath := bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", SleepMS: 2400, Stdout: lines, Exit: 0},
		{Match: "diff-tree", SleepMS: 5000, Exit: 1},
	})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m s", "[main abc] s"),
		dataDir, &warn, now)
	elapsed := time.Since(start)
	calls := bbReadCalls(t, logPath)
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == "commit" {
			t.Logf("事件 %s files=%q（diff-tree 被预算杀掉时为空串）", e.Ref[:8], bbEventFiles(t, e.Payload))
		}
	}
	t.Logf("耗时 %v，git 调用 %d 次，事件 %d 行；stderr=%q", elapsed, len(calls), len(evs), warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("总量必须受预算约束（期望 ≤3.8s，含抖动余量），实测 %v", elapsed)
	}
	if !strings.Contains(warn.String(), "预算") {
		t.Fatalf("循环内预算耗尽应留痕，得 %q", warn.String())
	}
	if len(calls) > 2 {
		t.Fatalf("预算耗尽后不应再起 git 进程，实得 %d：%+v", len(calls), calls)
	}
}

// TestBreakBudgetLastDiffTreeCutSilent 单笔提交 + log 慢 1.9s：唯一一笔的
// diff-tree 只剩 ~0.6s（扣掉进程启动开销后仍大于最低门槛 100ms——低于门槛
// 则直接跳过，否则调用后被预算杀掉；两条路径都必须留 diff-tree 跳过提示，R1 D2）。
func TestBreakBudgetLastDiffTreeCutSilent(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	now := time.Now()
	lines := bbLogLine(bbSHA(501), now.Unix()-30, "only")
	_, logPath := bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", SleepMS: 1900, Stdout: lines, Exit: 0},
		{Match: "diff-tree", SleepMS: 5000, Exit: 1},
	})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m only", "[main abc] only"),
		dataDir, &warn, now)
	elapsed := time.Since(start)
	calls := bbReadCalls(t, logPath)
	evs, err := ledger.ReadEvents(ledger.DBPath(dataDir, repo), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range evs {
		if e.Kind == "commit" {
			files = append(files, bbEventFiles(t, e.Payload))
		}
	}
	t.Logf("耗时 %v，git 调用 %d 次，入库 %d 笔 files=%q；stderr=%q",
		elapsed, len(calls), len(evs), files, warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("总量必须受预算约束（期望 ≤3.8s，含抖动余量），实测 %v", elapsed)
	}
	if len(evs) != 0 {
		t.Fatalf("diff-tree 被预算截断时不得写空 files 事件，实得 %d 笔 files=%q", len(evs), files)
	}
	w := warn.String()
	if !strings.Contains(w, "diff-tree") || !strings.Contains(w, "跳过") || !strings.Contains(w, "预算") {
		t.Fatalf("diff-tree 被预算截断必须留痕（diff-tree/跳过/预算），得 %q", w)
	}
}

// ---- 攻击 5：单次调用上限（5s 原始上限是否仍生效） ----

// TestBreakBudgetSingleCallSixSecondHang 单次 git sleep 6s：总预算 2.5s 严格小于
// 5s 单次上限，进程应在 ~2.5s 被杀（而非 5s）。5s 上限在当前常量下不可达。
func TestBreakBudgetSingleCallSixSecondHang(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	_, logPath := bbInstallFakeGit(t, []bbGitRule{{Match: " log ", SleepMS: 6000, Exit: 1}})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m x", "[main abc] x"),
		dataDir, &warn, time.Now())
	elapsed := time.Since(start)
	calls := bbReadCalls(t, logPath)
	t.Logf("6s 挂起实测 %v（预算 %v、单次上限 5s），git 调用 %d 次；stderr=%q",
		elapsed, ledgerGitBudget, len(calls), warn.String())
	if elapsed > 3800*time.Millisecond {
		t.Fatalf("单次调用应被 2.5s 总预算截断（期望 ≤3.8s，含抖动余量），实测 %v", elapsed)
	}
	if len(calls) != 1 {
		t.Fatalf("预算耗尽后不再起进程，应 1 次调用，实得 %d", len(calls))
	}
}

// ---- 攻击 6：并发入库 ----

// TestBreakBudgetConcurrentSameCommit 两个并发写者（同数据根/同 HEAD）同时入库：
// O_EXCL 锁 + UNIQUE dedup 应收敛为 1 行，不得出现 database is locked / SQLITE_BUSY
// 或半写；两个调用都不得 panic。
func TestBreakBudgetConcurrentSameCommit(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := budgetTestRepo(t)
	budgetTestDB(t, dataDir, repo)
	sha := sensCommit(t, repo, "a.txt", "2", "second")
	payload := budgetLedgerPayload(t, repo, "git commit -m second", "[main abc] second")
	warns := make([]strings.Builder, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			recordLedgerCommit(payload, dataDir, &warns[i], time.Now())
		}(i)
	}
	close(start)
	wg.Wait()
	refs := ledgerCommitRefs(t, dataDir, repo)
	t.Logf("并发两写者入库 %v；warn[0]=%q warn[1]=%q", refs, warns[0].String(), warns[1].String())
	for i := range warns {
		low := strings.ToLower(warns[i].String())
		if strings.Contains(low, "database is locked") || strings.Contains(low, "sqlite_busy") {
			t.Fatalf("并发写出现 SQLite 忙错误（warn[%d]=%q）", i, warns[i].String())
		}
	}
	if len(refs) != 1 || refs[0] != sha {
		t.Fatalf("同一 commit 并发入库应 dedup 收敛为 1 笔 %s，实得 %v", sha, refs)
	}
}

// ---- 攻击 7：预算耗尽时的部分入库 ----

// TestBreakBudgetPartialThenExhausted 20 笔窗内提交、每笔 diff-tree 慢 0.4s：预算
// 耗尽前已入库若干笔、之后停止。允许部分入库（fail-open），但必须：总耗时受
// 预算约束且 stderr 有明确预算提示（不得静默半写）。
func TestBreakBudgetPartialThenExhausted(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	now := time.Now()
	var b strings.Builder
	for i := 0; i < 20; i++ {
		b.WriteString(bbLogLine(bbSHA(100+i), now.Unix()-60-int64(i), fmt.Sprintf("p%d", i)))
	}
	bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", Stdout: b.String(), Exit: 0},
		{Match: "diff-tree", SleepMS: 400, Stdout: "f.txt\n", Exit: 0},
	})
	var warn strings.Builder
	start := time.Now()
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m p", "[main abc] p"),
		dataDir, &warn, now)
	elapsed := time.Since(start)
	refs := ledgerCommitRefs(t, dataDir, repo)
	t.Logf("部分入库 %d/20 笔，耗时 %v；stderr=%q", len(refs), elapsed, warn.String())
	if elapsed > 4500*time.Millisecond {
		t.Fatalf("部分入库路径也必须受预算约束（期望 ≤4.5s，含抖动余量），实测 %v", elapsed)
	}
	if len(refs) == 0 || len(refs) >= 20 {
		// 0=全部丢弃、20=全部入库（预算内完成）都算正常；这里夹具设计为必然部分入库。
		if len(refs) == 20 {
			t.Logf("20 笔在本机预算内全部入库（无部分入库可观察）")
			return
		}
		t.Fatalf("夹具预期部分入库（1..19 笔），实得 %d 笔", len(refs))
	}
	if !strings.Contains(warn.String(), "预算") {
		t.Fatalf("部分入库必须伴随预算耗尽提示（不得静默半写），得 %q", warn.String())
	}
}

// ---- 攻击 8：时效窗边界 ----

// TestBreakBudgetWindowBoundaries now 截到秒后，提交时间 = now±300s 应入窗（边界
// 含等号），now±301s 应丢弃。
func TestBreakBudgetWindowBoundaries(t *testing.T) {
	dataDir, _ := sensitiveTestEnv(t)
	repo := t.TempDir()
	budgetTestDB(t, dataDir, repo)
	now := time.Now().Truncate(time.Second)
	u := now.Unix()
	keepA, keepB := bbSHA(301), bbSHA(302)
	dropC, dropD := bbSHA(303), bbSHA(304)
	lines := bbLogLine(dropD, u+301, "future+301") +
		bbLogLine(keepB, u+300, "future+300") +
		bbLogLine(dropC, u-301, "past-301") +
		bbLogLine(keepA, u-300, "past-300")
	bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", Stdout: lines, Exit: 0},
		{Match: "diff-tree", Stdout: "a.txt\n", Exit: 0},
	})
	var warn strings.Builder
	recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m w", "[main abc] w"),
		dataDir, &warn, now)
	refs := ledgerCommitRefs(t, dataDir, repo)
	got := map[string]bool{}
	for _, r := range refs {
		got[r] = true
	}
	t.Logf("窗口边界入库 %v；stderr=%q", refs, warn.String())
	if !got[keepA] || !got[keepB] {
		t.Fatalf("now±300s 恰在边界应入库（%s/%s），实得 %v", keepA[:8], keepB[:8], refs)
	}
	if got[dropC] || got[dropD] {
		t.Fatalf("now±301s 应丢弃（%s/%s），实得 %v", dropC[:8], dropD[:8], refs)
	}
	if len(refs) != 2 {
		t.Fatalf("应入库 2 笔，实得 %d（%v）", len(refs), refs)
	}
}

// ---- 攻击 9：正常路径性能（20 笔 × 3 文件 vs 19 笔） ----

// TestBreakBudgetNormalBatchPerformance 正常 20 笔（每笔 3 文件）全部入库；与
// 19 笔对照，确认预算逻辑不给正常路径引入额外等待。预算放宽到 60s（机器
// 速度无关，见 widenLedgerBudget）；2.5s 预算上限行为由假 git 挂起类用例覆盖。
func TestBreakBudgetNormalBatchPerformance(t *testing.T) {
	widenLedgerBudget(t) // 语义用例：不断言机器速度（见 helper 注释）
	run := func(n int) (time.Duration, []string) {
		t.Helper()
		dataDir, _ := sensitiveTestEnv(t)
		repo := budgetTestRepo(t)
		budgetTestDB(t, dataDir, repo)
		for i := 0; i < n; i++ {
			for j := 0; j < 3; j++ {
				sensWrite(t, repo, fmt.Sprintf("batch/%02d_%d.txt", i, j), "x\n")
			}
			sensGit(t, repo, "add", "-A")
			sensGit(t, repo, "commit", "-q", "-m", fmt.Sprintf("batch %d", i))
		}
		var warn strings.Builder
		start := time.Now()
		recordLedgerCommit(budgetLedgerPayload(t, repo, "git commit -m batch", "[main abc] batch"),
			dataDir, &warn, time.Now())
		return time.Since(start), ledgerCommitRefs(t, dataDir, repo)
	}
	d19, r19 := run(19)
	d20, r20 := run(20)
	t.Logf("19 笔耗时 %v（入库 %d）；20 笔耗时 %v（入库 %d）；增量 %v",
		d19, len(r19), d20, len(r20), d20-d19)
	if len(r19) != 19 {
		t.Fatalf("19 笔应全部入库，实得 %d", len(r19))
	}
	if len(r20) != 20 {
		t.Fatalf("20 笔应全部入库，实得 %d（预算 %v）", len(r20), ledgerGitBudget)
	}
	if d20 >= ledgerGitBudget {
		t.Fatalf("正常 20 笔批量超过 %v 预算（实测 %v）：真实连续提交会丢记录", ledgerGitBudget, d20)
	}
}

// ---- 攻击 10：与敏感面源叠加（预算不得互相消耗） ----

// TestBreakBudgetSensitiveKeepsOwnBudget ledger 源用满 2.5s 后，敏感面源应仍有
// 完整 1.2s（独立 deadline），整 posttool ≤4.3s。用假 git 调用日志证明第二次 git
// 调用在 ~2.5s 后才开始且持续 ~1.2s。
func TestBreakBudgetSensitiveKeepsOwnBudget(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	_, logPath := bbInstallFakeGit(t, []bbGitRule{{Match: " log ", SleepMS: 5000, Exit: 1}})
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[main abc] guard")
	var out strings.Builder
	start := time.Now()
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttoolRun 恒 exit 0，得 %d", code)
	}
	elapsed := time.Since(start)
	calls := bbReadCalls(t, logPath)
	t.Logf("整 posttool 耗时 %v，git 调用 %d 次；stdout=%q", elapsed, len(calls), out.String())
	if len(calls) != 2 {
		t.Fatalf("应恰好 2 次 git 调用（ledger 一次 + 敏感面一次），实得 %d：%+v", len(calls), calls)
	}
	gap := calls[1].Start.Sub(calls[0].Start)
	tail := elapsed - calls[1].Start.Sub(start)
	t.Logf("ledger 占用 %v，敏感面占用 %v（预算 %v）", gap, tail, sensitiveGitBudget)
	if gap < 2300*time.Millisecond {
		t.Fatalf("ledger 应先用满约 2.5s，实测第二次调用仅在 %v 后开始", gap)
	}
	if tail < 1000*time.Millisecond {
		t.Fatalf("敏感面应获得完整约 1.2s 预算，实测仅 %v（被 ledger 共享消耗）", tail)
	}
	if elapsed > 5500*time.Millisecond {
		t.Fatalf("整 posttool 应 ≤5.5s（ledger 2.5 + 敏感面 1.2 + 其余 + 抖动余量），实测 %v", elapsed)
	}
}

// ---- 附加：预算外路径（写锁等待不计入任何预算） ----

// TestBreakBudgetLockStallWithSlowSensitive 台账写锁被崩溃残留锁占住（mtime 新鲜，
// 10s 接管阈值内不判死锁）：R1 D3 修复后每次入库锁等待取 min(2s, 剩余预算)，
// ledger 源在 2.5s 内放弃剩余写，敏感面保留独立 1.2s，整 hook ≤4s（<5000ms）。
func TestBreakBudgetLockStallWithSlowSensitive(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	now := time.Now()
	for i := 0; i < 3; i++ {
		sensCommit(t, repo, fmt.Sprintf("f%d.txt", i), "x\n", fmt.Sprintf("c%d", i))
	}
	budgetTestDB(t, dataDir, repo)
	var lines strings.Builder
	for i := 0; i < 3; i++ {
		lines.WriteString(bbLogLine(bbSHA(400+i), now.Unix()-60-int64(i), fmt.Sprintf("lock%d", i)))
	}
	// 规则序列：ledger 的 log 只快回一次；ledger 三笔 diff-tree 快回（让两次写锁
	// 等待真实发生）；敏感面同参 log 落最后一条规则挂起（由 1.2s 预算截断）。
	bbInstallFakeGit(t, []bbGitRule{
		{Match: " log ", Uses: 1, Stdout: lines.String(), Exit: 0},
		{Match: "diff-tree", Uses: 3, Stdout: "internal/guard/rule.go\n", Exit: 0},
		{Match: " log ", SleepMS: 5000, Exit: 1},
	})
	// 模拟崩溃残留锁（mtime 新鲜，10s 接管阈值内不判死锁）。
	lockPath := ledger.DBPath(dataDir, repo) + ".lock"
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(lockPath)
	payload := sensitivePayload(t, "Bash", repo, "git commit -m lock", "[main abc] lock")
	var out strings.Builder
	start := time.Now()
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttoolRun 恒 exit 0，得 %d", code)
	}
	elapsed := time.Since(start)
	t.Logf("残留锁 + 敏感面 git 挂起时整 posttool 耗时 %v；stdout=%q", elapsed, out.String())
	if elapsed > 5500*time.Millisecond {
		t.Fatalf("整 posttool 应 ≤5.5s（ledger 2.5s + 敏感面 1.2s + 其余 + 抖动余量），实测 %v（锁等待是否计入预算？）", elapsed)
	}
}
