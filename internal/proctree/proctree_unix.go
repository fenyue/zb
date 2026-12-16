//go:build !windows

package proctree

// proctree_unix.go：Unix/macOS 平台层。
//
// 树杀机制：Configure 让子进程自成进程组（Setpgid），超时用负 pid 发
// SIGKILL 杀整组（含 sh -c 派生的孙进程）；失败回落 Process.Kill()。

import (
	"fmt"
	"os/exec"
	"syscall"
)

// Configure 在 cmd.Start 之前调用：子进程自成进程组，超时可整组收割
// （kill -pgid 不留孤儿子进程）。
func Configure(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// Tree：Unix 无 Job Object 等价物（进程组即整树收割载体），Attach 恒
// nil——与 Windows 侧同方法面，调用方零平台分支。
type Tree struct{}

// Attach 恒返回 nil：进程组在 Configure 阶段建立，无需 spawn 后附加。
func Attach(*exec.Cmd) *Tree { return nil }

// Kill 杀进程组（Setpgid 后组 id=pid，负号即整组）；失败回落
// c.Process.Kill()。返回 nil=击杀已发出；c.Process 为 nil 返回 nil；
// nil 接收者安全（Unix 的树杀不依赖 Tree 状态）。
func (*Tree) Kill(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		if killErr := cmd.Process.Kill(); killErr != nil {
			return fmt.Errorf("杀进程组失败(%v)，Process.Kill 回落失败: %w", err, killErr)
		}
	}
	return nil
}

// Close 无句柄资源，no-op（与 Windows 版 RAII 语义对称）；nil 接收者安全。
func (*Tree) Close() {}
