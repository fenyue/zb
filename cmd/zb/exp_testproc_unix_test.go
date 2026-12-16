//go:build !windows

package main

// exp_testproc_unix_test.go：进程树回归用例的 Unix 进程存活判断与清理。

import "syscall"

// testPIDAlive 用 signal 0 探测 pid 是否存在（EPERM 也说明进程还在）。
func testPIDAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// testKillPID 按 PID 清理测试起的残留 helper 进程（进程可能已退出）。
func testKillPID(pid int) {
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		return
	}
}
