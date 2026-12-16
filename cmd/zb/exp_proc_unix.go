//go:build !windows

package main

// 实验循环执行通道平台面（Unix）：只负责 shell 命令构造。进程树生命周期
// （子进程自建进程组 Setpgid，超时负 pid 发 SIGKILL 杀整组）在
// internal/proctree，本文件不再挂平台钩子。

import "os/exec"

// expShellCommand Unix 执行面：sh -c 直接收完整命令串（无 Windows 的
// 命令行转义层）。
func expShellCommand(cmdStr string) *exec.Cmd {
	return exec.Command("sh", "-c", cmdStr)
}
