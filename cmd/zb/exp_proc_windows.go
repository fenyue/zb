//go:build windows

package main

// 实验循环执行通道平台面（Windows）：shell 命令构造委托给
// internal/proctree.ShellCommand（原始命令行直传细节见该包）。进程树生命
// 周期（Job Object）在 internal/proctree，超时由 proctree.Tree.Kill 整树击杀。

import (
	"os/exec"

	"zb/internal/proctree"
)

// expShellCommand Windows 执行面：委托 proctree.ShellCommand，行为不变。
func expShellCommand(cmdStr string) *exec.Cmd {
	return proctree.ShellCommand(cmdStr)
}
