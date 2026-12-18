//go:build !windows

package main

// 实验循环执行通道平台面（Unix）：shell 命令构造委托给
// internal/proctree.ShellCommand。进程树生命周期（子进程自建进程组
// Setpgid，超时负 pid 发 SIGKILL 杀整组）在 internal/proctree。

import (
	"os/exec"

	"zb/internal/proctree"
)

// expShellCommand Unix 执行面：委托 proctree.ShellCommand，行为不变。
func expShellCommand(cmdStr string) *exec.Cmd {
	return proctree.ShellCommand(cmdStr)
}
