package main

// exp_exec_test.go：expRunCmd 进程树生命周期回归（不依赖 Git Bash）。
// 用测试二进制自启 helper（见 helpermain_test.go）：
//   - top 复现「孙进程的父进程已退出」的逃逸形态（taskkill /T 找不到）；
//   - bg 复现「命令正常结束但留下后台子进程持有输出管道」形态。

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// expTreeHelperCmd 为用例构造 helper 命令（只写子进程 Env，父进程环境不变）。
func expTreeHelperCmd(role string, args ...string) *exec.Cmd {
	argv := append([]string{"-c", role}, args...)
	c := exec.Command(os.Args[0], argv...)
	c.Env = append(os.Environ(), treeHelperEnv+"=1")
	return c
}

// readPIDFile 读取 helper 写下的 sleeper PID。
func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 pidfile %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("pidfile %s 内容非法: %q", path, b)
	}
	return pid
}

// waitPIDGone 轮询等待 pid 消失（终止传播是异步的，给 3s 容忍窗）。
func waitPIDGone(t *testing.T, pid int, grace time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(grace)
	for {
		if !testPIDAlive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestExpRunCmdTimeoutKillsTree 用例 1：top→mid(已退出)→sleeper 的逃逸树，
// timeout 2s 必须整树击杀、快速返回（远小于 10s 宽限）且无残留。
func TestExpRunCmdTimeoutKillsTree(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "sleeper.pid")
	c := expTreeHelperCmd("top", pidfile)
	start := time.Now()
	res := expRunCmd(c, 2*time.Second)
	elapsed := time.Since(start)
	pid := readPIDFile(t, pidfile)
	t.Cleanup(func() { testKillPID(pid) })
	t.Logf("timeout 用例: timedOut=%v exit=%d startErr=%v elapsed=%s pid=%d",
		res.TimedOut, res.ExitCode, res.StartErr, elapsed, pid)

	if !res.TimedOut {
		t.Errorf("TimedOut 应 true，实际 %+v", res)
	}
	if res.StartErr != nil {
		t.Errorf("StartErr 应 nil，实际: %v", res.StartErr)
	}
	if elapsed >= 5*time.Second {
		t.Errorf("耗时 %s：接近/达到 10s 宽限（进程树未整树击杀，孤儿握着输出管道）", elapsed)
	}
	if !waitPIDGone(t, pid, 3*time.Second) {
		t.Errorf("pidfile 里的子进程 %d 仍存活（未随进程树终止）", pid)
	}
}

// TestExpRunCmdNormalExitCleansBackground 用例 2：bg 正常退出 0 但留下后台
// sleeper（持有输出管道）。Windows 上 job 关闭顺带结束后台进程；Unix 无
// job 清理机制，跳过「进程已不存在」断言。
func TestExpRunCmdNormalExitCleansBackground(t *testing.T) {
	pidfile := filepath.Join(t.TempDir(), "sleeper.pid")
	c := expTreeHelperCmd("bg", pidfile)
	start := time.Now()
	res := expRunCmd(c, 30*time.Second)
	elapsed := time.Since(start)
	pid := readPIDFile(t, pidfile)
	t.Cleanup(func() { testKillPID(pid) })
	t.Logf("normal 用例: timedOut=%v exit=%d startErr=%v elapsed=%s pid=%d",
		res.TimedOut, res.ExitCode, res.StartErr, elapsed, pid)

	if res.TimedOut {
		t.Errorf("不应超时")
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode 应 0，实际 %d", res.ExitCode)
	}
	if res.StartErr != nil {
		t.Errorf("StartErr 应 nil，实际: %v", res.StartErr)
	}
	if runtime.GOOS == "windows" {
		if !waitPIDGone(t, pid, 3*time.Second) {
			t.Errorf("Windows 正常结束后后台进程 %d 仍存活（job 未随 Close 结束后代）", pid)
		}
	} else {
		t.Logf("Unix 跳过后台进程存活断言（pid=%d）", pid)
	}
}
