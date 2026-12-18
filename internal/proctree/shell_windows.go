//go:build windows

package proctree

// shell_windows.go：Windows 上按原始命令行构造 shell 子进程。
//
// 环境约定（2026-12-16 实测）：Windows 上 Git Bash（MSYS）起的子进程，其
// Windows 父进程指向一个已退出的中转进程；taskkill /T 按父进程快照遍历，
// 找不到这些子进程，只杀掉最外层 bash/cmd。进程树生命周期由本包的 Job
// Object 接管（Attach/Kill/Close），本文件只负责 shell 命令构造。

import (
	"os/exec"
	"syscall"
)

// ShellCommand Windows 执行面：cmd.exe 用 SysProcAttr.CmdLine 直传原始
// 命令行。exec.Command("cmd","/c",s) 会让 Go 按 CreateProcess 规则转义 s，
// 双引号被改写成 \"（cmd.exe 不认）——含双引号的 --cmd 全部不可用。
// /d 跳过 AutoRun 注册表命令、/s 强制「见首字符为引号则剥首尾引号后原样
// 执行」规则，载荷内的引号因此逐字到达目标进程（四例实测：双引号嵌套、
// &&、|、%VAR%）。
func ShellCommand(cmdStr string) *exec.Cmd {
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + cmdStr + `"`}
	return c
}
