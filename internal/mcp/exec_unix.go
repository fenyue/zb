//go:build !windows

package mcp

// exec_unix.go：结构化执行通道的 Unix/macOS 平台层。

import (
	"os/exec"
	"syscall"
)

// platformSetup：自成进程组，超时可整组收割（kill -pgid 不留孤儿子进程）。
func platformSetup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// procTree：Unix 无 Job Object 等价物（进程组即整树收割载体），attach 恒
// nil——与 Windows 侧同签名同方法面，exec.go 零平台分支。
type procTree struct{}

func attachProcessTree(*exec.Cmd) *procTree { return nil }

// close 无句柄资源，no-op（与 Windows 版 RAII 语义对称）。
func (*procTree) close() {}

// killTree 杀进程组（Setpgid 后组 id=pid，负号即整组）。
func killTree(_ *procTree, cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
