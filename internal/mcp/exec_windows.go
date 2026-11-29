package mcp

// exec_windows.go：结构化执行通道的 Windows 平台层。
//
// 树杀机制（2026-11-11 T5）：spawn 后立即建 Job Object 并 assign 子进程——
// 此后子进程派生的全部后代自动入 job，TerminateJobObject 一次整树击杀。
// 原 taskkill /T 靠父快照遍历，快照与活跃 spawn 竞态时孙进程逃逸（审计
// F14）；Job 语义不存在该窗口（后代入 job 是内核侧保证）。taskkill 仅作
// Job 路径失败时的兜底保留。x/sys/windows 已在 go.mod（indirect→direct，
// 零新增依赖）。

import (
	"fmt"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// platformSetup：Windows 无进程组概念，无需预处理（杀树走 Job Object）。
func platformSetup(*exec.Cmd) {}

// procTree 承载 Job Object 句柄（RAII：close 释放；nil 接收者全方法安全）。
type procTree struct{ job windows.Handle }

// attachProcessTree 在 cmd.Start 成功后、等待前调用：建 Job（KILL_ON_JOB_
// CLOSE——宿主进程异常退出未及 terminate 时，句柄随进程消亡触发整树击杀，
// 兜孤儿树）并 assign 子进程。任一步失败返回 nil（fail-open），killTree
// 回退 taskkill 兜底路径，调用方无感知。
//
// 残余竞态窗口：os/exec 无法延迟 resume（StartProcess 内部已 ResumeThread），
// 「spawn→assign」间子进程若抢先生出孙进程则孙逃逸 job——窗口为微秒级且
// attach 是 Start 后第一条语句；彻底关窗需自管 CREATE_SUSPENDED +
// CreateProcess（接管 stdio/env 全套，超本层收益）。
func attachProcessTree(cmd *exec.Cmd) *procTree {
	if cmd.Process == nil {
		return nil
	}
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(h)
		return nil
	}
	// spawn 即 assign（领域致命项 4）。os.Process 不暴露原生句柄：按 PID
	// 重开 AssignProcessToJobObject 最低权限（SET_QUOTA|TERMINATE）句柄，
	// 用毕即关（同 token 子进程必然可开，失败即 fail-open 走兜底）。
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil
	}
	defer windows.CloseHandle(ph)
	if err := windows.AssignProcessToJobObject(h, ph); err != nil {
		_ = windows.CloseHandle(h)
		return nil
	}
	return &procTree{job: h}
}

// terminate 整树击杀；false=无 job 或调用失败，调用方走兜底。
func (t *procTree) terminate() bool {
	if t == nil || t.job == 0 {
		return false
	}
	return windows.TerminateJobObject(t.job, 1) == nil
}

func (t *procTree) close() {
	if t == nil || t.job == 0 {
		return
	}
	_ = windows.CloseHandle(t.job)
	t.job = 0
}

// killTree 杀进程及其子树：Job Object 整树击杀（孙进程同在 job 内）；attach
// 失败或 terminate 失败回退 taskkill /PID /T /F（原生进程 argv 直传单斜杠，
// 不经 MSYS——本工具正是为消灭那层转换而存在；按 PID 定点，绝不按镜像名通杀）。
func killTree(t *procTree, cmd *exec.Cmd) {
	if t.terminate() {
		return
	}
	if cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/PID", fmt.Sprint(cmd.Process.Pid), "/T", "/F").Run()
}
