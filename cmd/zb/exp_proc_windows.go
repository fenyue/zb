//go:build windows

package main

// 实验循环执行通道平台面（Windows）：只负责 shell 命令构造。进程树生命周期
// （Job Object）在 internal/proctree，超时由 proctree.Tree.Kill 整树击杀。
//
// 为什么必须用 Job Object 而不是 taskkill /T /F（2026-12-16 实测）：
// Git Bash（MSYS）起的子进程，其 Windows 父进程指向一个已退出的中转进程；
// taskkill /T 按父进程快照遍历，找不到这些子进程，只杀掉最外层 bash/cmd：
//   - `sleep 59; echo done`                  → 残留 sleep.exe
//   - `sleep 60 | cat; echo done`            → 残留 cat.exe + sleep.exe
//   - `bash -c "sleep 53; echo x"; echo done` → 残留 bash.exe + sleep.exe
// 三种都因孤儿进程握着输出管道，要等满 10 秒宽限才返回。Job Object 让后代
// 由内核自动归属，TerminateJobObject 一次整树击杀，不依赖父链快照。
// （教训 #155/#175：按镜像名通杀会误杀同名进程，必须按 PID 定点。）

import (
	"os/exec"
	"syscall"
)

// expShellCommand Windows 执行面：cmd.exe 用 SysProcAttr.CmdLine 直传原始
// 命令行。exec.Command("cmd","/c",s) 会让 Go 按 CreateProcess 规则转义 s，
// 双引号被改写成 \"（cmd.exe 不认）——含双引号的 --cmd 全部不可用。
// /d 跳过 AutoRun 注册表命令、/s 强制「见首字符为引号则剥首尾引号后原样
// 执行」规则，载荷内的引号因此逐字到达目标进程（四例实测：双引号嵌套、
// &&、|、%VAR%）。
func expShellCommand(cmdStr string) *exec.Cmd {
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + cmdStr + `"`}
	return c
}
