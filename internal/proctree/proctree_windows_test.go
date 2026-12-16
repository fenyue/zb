//go:build windows

package proctree

// proctree_windows_test.go：Windows 下 Configure/Attach/Kill/Close 的
// Job Object 基本行为（真实一次性子进程，按 PID/job 定点，不清真实环境）。

import (
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func winProcessAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

func TestWindowsAttachKillClose(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "ping -n 30 127.0.0.1")
	Configure(cmd)
	if cmd.SysProcAttr != nil {
		t.Fatalf("Windows Configure 应无操作，SysProcAttr=%+v", cmd.SysProcAttr)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 cmd: %v", err)
	}
	tree := Attach(cmd)
	if tree == nil {
		_ = cmd.Process.Kill()
		t.Fatal("Attach 返回 nil——Job Object 未建立")
	}
	if err := tree.Kill(cmd); err != nil {
		t.Fatalf("Kill 返回错误: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("Kill 后 Wait 应返回非 nil")
	}
	// Close 幂等；nil 接收者安全。
	tree.Close()
	tree.Close()
	var nilTree *Tree
	nilTree.Close()
}

func TestWindowsNilTreeKillFallback(t *testing.T) {
	// nil 接收者=没有 job，走 taskkill 兜底路径。
	cmd := exec.Command("cmd", "/c", "ping -n 30 127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 cmd: %v", err)
	}
	var nilTree *Tree
	if err := nilTree.Kill(cmd); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("nil Tree Kill 兜底失败: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("Kill 后 Wait 应返回非 nil")
	}
}

func TestWindowsCloseKillsJobOnClose(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "ping -n 30 127.0.0.1")
	Configure(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 cmd: %v", err)
	}
	tree := Attach(cmd)
	if tree == nil {
		_ = cmd.Process.Kill()
		t.Fatal("Attach 返回 nil——Job Object 未建立")
	}
	start := time.Now()
	tree.Close()
	waitErr := cmd.Wait() // KILL_ON_JOB_CLOSE 终止的退出码不保证非 0，按存活判定
	if time.Since(start) > 5*time.Second {
		t.Fatalf("关 job 句柄后 Wait 耗时 %s，进程未被顺带终止（waitErr=%v）", time.Since(start), waitErr)
	}
	if winProcessAlive(cmd.Process.Pid) {
		t.Fatalf("关 job 句柄后进程 %d 仍存活", cmd.Process.Pid)
	}
}
