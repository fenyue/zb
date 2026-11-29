// hookstop_budget_registered_test.go：Stop 链内部预算由注册超时推导（2026-11-26）
// 的断言与行为测试——预算不等式、install 写入的注册超时取值闭环、机械态
// 进入门与等待硬封顶、GapNote 等待封顶。全假根，零真实环境。
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"zb/internal/cliops"
)

// TestStopBudgetBelowRegisteredTimeout 预算断言：链内总预算 < 注册超时，且
// 余量 = stopOutputReserve ≥500ms（留给输出与进程退出）。
func TestStopBudgetBelowRegisteredTimeout(t *testing.T) {
	reg := cliops.HookTimeout()
	gap := reg - stopProbeBudget
	t.Logf("注册超时=%v 链内总预算=%v 余量=%v（旧硬编码 6s）；GapNote≤%v 单步探测≤%v 写窗预留=%v",
		reg, stopProbeBudget, gap, stopGapNoteCap, cpHookPlanTimeout, cpWriteReserve)
	if stopProbeBudget >= reg {
		t.Fatalf("链内总预算 %v 必须 < 注册超时 %v", stopProbeBudget, reg)
	}
	if gap != stopOutputReserve {
		t.Fatalf("余量 %v 应恰为 stopOutputReserve %v", gap, stopOutputReserve)
	}
	if gap < 500*time.Millisecond {
		t.Fatalf("余量 %v 必须 ≥500ms（输出与进程退出）", gap)
	}
	// 各段上限都落在总预算内（超了等于没约束）。
	for name, v := range map[string]time.Duration{
		"stopGapNoteCap": stopGapNoteCap, "cpHookPlanTimeout": cpHookPlanTimeout, "cpWriteReserve": cpWriteReserve,
	} {
		if v <= 0 || v >= stopProbeBudget {
			t.Fatalf("%s=%v 应落在 (0, %v) 内", name, v, stopProbeBudget)
		}
	}
}

// TestStopRegisteredTimeoutClosedLoop 取值闭环：预算推导依据的注册超时 =
// install 实际写进 config.json 的 Stop 条目 timeoutMs（条目值在 ZCode 侧
// 优先于 hooks.timeoutMs，后者是条目缺省时才生效的兜底）。
func TestStopRegisteredTimeoutClosedLoop(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-budget")
	exe := filepath.Join(t.TempDir(), "zb.exe")
	data := filepath.Join(t.TempDir(), "db")
	if _, err := cliops.Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cliops.ConfigPath(home))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Hooks struct {
			TimeoutMs float64 `json:"timeoutMs"`
			Events    map[string][]struct {
				Hooks []struct {
					TimeoutMs float64 `json:"timeoutMs"`
				} `json:"hooks"`
			} `json:"events"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	stop := cfg.Hooks.Events["Stop"]
	if len(stop) != 1 || len(stop[0].Hooks) != 1 {
		t.Fatalf("Stop 应恰 1 组 1 条，得 %v", stop)
	}
	got := time.Duration(stop[0].Hooks[0].TimeoutMs) * time.Millisecond
	t.Logf("config.json：hooks.timeoutMs=%v（条目缺省才生效），Stop 条目 timeoutMs=%v",
		cfg.Hooks.TimeoutMs, stop[0].Hooks[0].TimeoutMs)
	if got != cliops.HookTimeout() {
		t.Fatalf("Stop 条目注册超时 %v 应 = cliops.HookTimeout() %v", got, cliops.HookTimeout())
	}
}

// TestWaitStopCheckpointGates 机械态进入门与等待硬封顶：
//   - 剩余不足写窗 → 不开库、不探测（head 未被调）、零新增、即时返回；
//   - 后台探测超时 → 主链到点即返回（不等探测），后台跑完后 checkpoint
//     仍正确落库（放弃等待只丢及时性，不破坏库）。
func TestWaitStopCheckpointGates(t *testing.T) {
	dataDir, repo := newCPEnv(t, false)

	// ① 进入门：回拨时钟使剩余 < 写窗预留。
	var headCalls int32
	gated := &cpDeps{
		head:  func(string) (string, bool) { atomic.AddInt32(&headCalls, 1); return cpSHA1, true },
		dirty: func(string) int { return 1 },
		plan:  func(string) (string, bool) { return "", false },
	}
	bud := &cpBudget{t0: time.Now().Add(-(stopProbeBudget - cpWriteReserve + time.Second))}
	t0 := time.Now()
	waitStopCheckpoint(dataDir, repo, "sess-gate", gated, os.Stderr, bud, time.Hour)
	if el := time.Since(t0); el >= 500*time.Millisecond {
		t.Fatalf("进入门应即时返回，实耗 %v", el)
	}
	if atomic.LoadInt32(&headCalls) != 0 {
		t.Fatal("进入门未过不应探测")
	}
	if got := cpCount(t, dataDir, repo); got != 0 {
		t.Fatalf("进入门未过应零新增，实得 %d", got)
	}

	// ② 等待硬封顶：head 阻塞到 release 才返回，等待上限 150ms。
	release := make(chan struct{})
	deps := &cpDeps{
		head:  func(string) (string, bool) { <-release; return cpSHA1, true },
		dirty: func(string) int { return 3 },
		plan:  func(string) (string, bool) { return "", false },
	}
	var warn bytes.Buffer
	t0 = time.Now()
	done := waitStopCheckpoint(dataDir, repo, "sess-cap", deps, &warn, newCPBudget(), 150*time.Millisecond)
	if el := time.Since(t0); el >= time.Second {
		t.Fatalf("等待应被 %v 硬封顶，实耗 %v", 150*time.Millisecond, el)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("后台机械态未收尾")
	}
	// 收尾后连接已关，再读库（Windows 下句柄未关时 TempDir 清理会失败）。
	if got := cpCount(t, dataDir, repo); got != 1 {
		t.Fatalf("放弃等待后后台机械态仍应落库 1 条，实得 %d（warn=%q）", got, warn.String())
	}
	if gotWarn := warn.String(); gotWarn != "" {
		t.Fatalf("后台落库成功不应有降级 warn: %q", gotWarn)
	}
}

// TestGapNoteCappedUnderSlowGit GapNote 等待封顶：源内 git 硬限 2s 硬编码在
// internal/ledger，病态 repo 下 gapNoteCapped 按 limit 放弃等待返回空。
func TestGapNoteCappedUnderSlowGit(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-gapcap")
	// 先用真 git 造缺口（第二笔不入账），再前置慢 git。
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", ".")
	gitIn(t, repo, nil, "commit", "-q", "-m", "second")
	if note := gapNoteCapped(dataDir, repo, "sess-gapcap", 10*time.Second); note == "" {
		t.Fatal("前置：真 git 下应有缺口提醒（夹具失效）")
	}
	t.Setenv("PATH", fakeSlowGitDir(t)+string(os.PathListSeparator)+os.Getenv("PATH"))

	t0 := time.Now()
	note := gapNoteCapped(dataDir, repo, "sess-gapcap", 200*time.Millisecond)
	el := time.Since(t0)
	if note != "" {
		t.Fatalf("慢 git 下封顶放弃应返回空，得 %q", note)
	}
	if el >= time.Second {
		t.Fatalf("等待应被 200ms 封顶（远小于源内 2s 硬限），实耗 %v", el)
	}
	// 同步再跑一次：其结束必晚于上一轮放任 goroutine 的内部硬限，此后无
	// 后台探测再碰 TempDir（Windows 下只读句柄未关会让清理失败）。
	gapNoteCapped(dataDir, repo, "sess-gapcap", 10*time.Second)
}
