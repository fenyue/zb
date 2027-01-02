// hookstop_budget_test.go：Stop 链 git 探测总预算（2026-11-18，audit P1）。
// 慢仓封顶（PATH 前置假 git sleep 3，零真实环境）+ 预算耗尽跳过降级。核心
// 不变量：恒 exit 0、stdout 空（注入通道禁用）、降级仍产出合法零值
// checkpoint、总耗时 <8s（旧形态病态 repo 最坏 ~16.5s）。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// fakeSlowGitDir PATH 前置目录：git.bat 慢 ~3s 空输出（args 全忽略——探测
// 面命中 2s 硬限 kill 或空输出两类形态，都落到同款零值降级）。
func fakeSlowGitDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bat := "@echo off\r\nping -n 4 127.0.0.1 >nul 2>&1\r\nexit /b 0\r\n"
	if err := os.WriteFile(filepath.Join(dir, "git.bat"), []byte(bat), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestHookStopProbeBudgetSlowGit 慢仓封顶：假 git 下两探测各被单步硬限
// （cpHookPlanTimeout）收口，探测+短锁总耗时落在链内总预算内（< 注册超时
// −余量）；降级产出合法零值 checkpoint（HEAD 缺省/Dirty 0），恒 exit 0、
// stdout 空（fail-open 红线）。stderr 一并重定向：硬限 kill 掉 cmd.exe 后
// 孤儿 ping 不再持有输出管道，CombinedOutput 立即返回。
func TestHookStopProbeBudgetSlowGit(t *testing.T) {
	t.Setenv("PATH", fakeSlowGitDir(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	dataDir, repo := newCPEnv(t, false)
	var out bytes.Buffer
	t0 := time.Now()
	code := hookStopRun(cpArgs(dataDir), strings.NewReader(cpStdin(repo, "sess-slow")), &out, nil)
	el := time.Since(t0)
	if code != 0 {
		t.Fatalf("慢仓恒 exit 0，得 %d", code)
	}
	if out.Len() != 0 {
		t.Fatalf("降级路径 stdout 必须为空，得 %q", out.String())
	}
	if floor := 2*cpHookPlanTimeout - 300*time.Millisecond; el < floor {
		t.Fatalf("假 git 未生效（两探测各受 %v 单步硬限应 ≥%v），实耗 %v——夹具失效",
			cpHookPlanTimeout, floor, el)
	}
	if el >= stopProbeBudget+stopOutputReserve {
		// 内部预算 7.2s 由 hookStopRun 内 t0 起表；本断言 t0 在壳外（stdin 解析
		// 与调度抖动计入），紧贴 stopProbeBudget 的边沿在负载下会假红（实测
		// 7.228s vs 7.2s）。按注册超时 8s（内部预算+输出余量）作红线。
		t.Fatalf("链总耗时应 < 注册超时 %v（内部预算 %v + 输出余量），实耗 %v",
			stopProbeBudget+stopOutputReserve, stopProbeBudget, el)
	}
	// 机械态是否落库取决于进入时的剩余预算（开库耗时随机器负载浮动）：
	// 预算不足=设计内降级（零新增）；落库则字段必须零值（探测被硬限收口）。
	// 两种结局都不得碰 stdout、不得超时（上方已断言）。
	st, err := ledger.OpenExisting(dataDir, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	row, err := st.LatestCheckpoint("sess-slow")
	if err != nil || (row != nil && row.Parsed == nil) {
		t.Fatalf("checkpoint 读取异常: row=%v err=%v", row, err)
	}
	if row == nil {
		t.Logf("慢仓下机械态按预算降级未落库（设计内）")
		return
	}
	p := row.Parsed
	if p.Kind != "stop" || p.GitHead != "" || p.Dirty != 0 || p.SessionID != "sess-slow" {
		t.Fatalf("降级字段应零值: %+v", p)
	}
	if p.Ts.IsZero() {
		t.Fatal("ts 不应为零值")
	}
}

// TestHookStopProbeBudgetSkipAndDegrade 探测/写窗两道预算门（回拨时钟构造
// 剩余预算，零等待）：
//   - 剩余 ≤ 写窗预留：head/dirty 均跳过（标记值 99 不落库）、不抢锁零新增，
//     warn 通道落两行降级标记（stdout 是注入通道禁用）；
//   - 探测余量仅 300ms：head 吃掉后 dirty 被跳过，写窗不足放弃落库；
//   - 剩余充裕：探测与落库照常（标记值 99 落库、零降级标记）。
func TestHookStopProbeBudgetSkipAndDegrade(t *testing.T) {
	markerDeps := func(sleep time.Duration) *cpDeps {
		return &cpDeps{
			head: func(string) (string, bool) {
				time.Sleep(sleep)
				return cpSHA1, true
			},
			dirty: func(string) int { return 99 }, // 标记值：仅未被跳过才可能落库
			plan:  func(string) (string, bool) { return "", false },
		}
	}
	// budAt 构造「已用去 spent」的时钟。
	budAt := func(spent time.Duration) *cpBudget { return &cpBudget{t0: time.Now().Add(-spent)} }

	// ① 剩余恰为写窗预留：探测全跳过、不抢锁。
	dataDir, repo := newCPEnv(t, false)
	var warn bytes.Buffer
	t0 := time.Now()
	recordStopCheckpoint(dataDir, repo, "sess-skip", markerDeps(0), &warn,
		budAt(stopProbeBudget-cpWriteReserve))
	if el := time.Since(t0); el >= time.Second {
		t.Fatalf("预算不足应即时降级，实耗 %v", el)
	}
	for _, want := range []string{
		"Stop 探测降级: GitHead 预算耗尽",
		"Stop 探测降级: GitDirtyCount 预算耗尽",
		"Stop 探测降级: 写窗预算不足",
	} {
		if !strings.Contains(warn.String(), want) {
			t.Fatalf("应有降级标记 %q（warn/stderr 通道）: %q", want, warn.String())
		}
	}
	if got := cpCount(t, dataDir, repo); got != 0 {
		t.Fatalf("写窗预算不足应零新增，实得 %d", got)
	}

	// ② 探测余量 300ms：head 睡 400ms 吃掉后 dirty 被跳过，写窗不足放弃落库。
	dataDir2, repo2 := newCPEnv(t, false)
	warn.Reset()
	recordStopCheckpoint(dataDir2, repo2, "sess-skip2", markerDeps(400*time.Millisecond), &warn,
		budAt(stopProbeBudget-cpWriteReserve-300*time.Millisecond))
	if !strings.Contains(warn.String(), "Stop 探测降级: GitDirtyCount 预算耗尽") ||
		!strings.Contains(warn.String(), "写窗预算不足") {
		t.Fatalf("head 吃掉探测余量后 dirty 应跳过且写窗不足放弃: %q", warn.String())
	}
	if got := cpCount(t, dataDir2, repo2); got != 0 {
		t.Fatalf("写窗不足应零新增，实得 %d", got)
	}

	// ③ 剩余充裕：探测与落库照常（标记值 99 落库、零降级标记）。
	dataDir3, repo3 := newCPEnv(t, false)
	warn.Reset()
	recordStopCheckpoint(dataDir3, repo3, "sess-skip3", markerDeps(0), &warn, budAt(time.Second))
	if warn.Len() != 0 {
		t.Fatalf("预算充裕不应有降级标记: %q", warn.String())
	}
	st, err := ledger.OpenExisting(dataDir3, repo3)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	row, err := st.LatestCheckpoint("sess-skip3")
	if err != nil || row == nil || row.Parsed == nil {
		t.Fatalf("预算充裕应落库: row=%v err=%v", row, err)
	}
	if p := row.Parsed; p.GitHead != cpSHA1 || p.Dirty != 99 {
		t.Fatalf("预算充裕探测值应落库: %+v", p)
	}
}

// TestCPBudgetNilAndZero 预算时钟零值/nil 语义：满额放行（直调/既有测试
// 零行为差异），fresh 表满额不减。
func TestCPBudgetNilAndZero(t *testing.T) {
	if got := (*cpBudget)(nil).left(); got != stopProbeBudget {
		t.Fatalf("nil 表应满额，得 %v", got)
	}
	var zero cpBudget
	if got := zero.left(); got != stopProbeBudget {
		t.Fatalf("零值表应满额，得 %v", got)
	}
	if got := newCPBudget().left(); got <= 0 || got > stopProbeBudget {
		t.Fatalf("fresh 表应在 (0,%v] 内，得 %v", stopProbeBudget, got)
	}
}
