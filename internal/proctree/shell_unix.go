//go:build !windows

package proctree

// shell_unix.go：Unix 上构造 shell 子进程。进程树生命周期由本包的进程组
// 机制（Configure 设 Setpgid，超时负 pid 发 SIGKILL 杀整组）接管，本文件
// 只负责 shell 命令构造。

import "os/exec"

// ShellCommand Unix 执行面：sh -c 直接收完整命令串（无 Windows 的
// 命令行转义层）。
func ShellCommand(cmdStr string) *exec.Cmd {
	return exec.Command("sh", "-c", cmdStr)
}
