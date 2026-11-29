//go:build !windows

package main

// 实验循环执行通道平台面（Unix）：子进程自建进程组（Setpgid），超时用负
// pid 发 SIGKILL 杀整组（含 sh -c 派生的孙进程）。

import (
	"os/exec"
	"syscall"
)

// expShellCommand Unix 执行面：sh -c 直接收完整命令串（无 Windows 的
// 命令行转义层）。
func expShellCommand(cmdStr string) *exec.Cmd {
	return exec.Command("sh", "-c", cmdStr)
}

// expConfigureProc 子进程独立进程组（负 pid 信号覆盖全树）。
func expConfigureProc(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// expKillTree 杀整组；失败回落直接 Kill 父进程。
func expKillTree(c *exec.Cmd) error {
	if c.Process == nil {
		return nil
	}
	if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); err == nil {
		return nil
	}
	if err := c.Process.Kill(); err != nil {
		return err
	}
	return nil
}
