//go:build windows

package main

// 实验循环执行通道平台面（Windows）：cmd /c 不建进程组，超时用
// taskkill /T /F 按 PID 杀整棵进程树（教训 #155/#175：按镜像名通杀会误杀
// 同名进程，必须 //PID 定点）。

import (
	"os/exec"
	"strconv"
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

// expConfigureProc Windows 无需额外进程属性。
func expConfigureProc(_ *exec.Cmd) {}

// expKillTree 杀整棵进程树；taskkill 失败回落直接 Kill 父进程。
func expKillTree(c *exec.Cmd) error {
	if c.Process == nil {
		return nil
	}
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(c.Process.Pid)).Run(); err == nil {
		return nil
	}
	if err := c.Process.Kill(); err != nil {
		return err
	}
	return nil
}
