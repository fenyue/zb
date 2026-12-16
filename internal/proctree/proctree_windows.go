//go:build windows

package proctree

// proctree_windows.go：Windows 平台层。
//
// 树杀机制：spawn 后立即建 Job Object 并 assign 子进程——此后子进程派生的
// 全部后代自动入 job，TerminateJobObject 一次整树击杀。原 taskkill /T 靠
// 父快照遍历，快照与活跃 spawn 竞态时孙进程逃逸（审计 F14）；且 Git Bash
// 子进程的 Windows 父进程常是已退出的中转进程，taskkill /T 根本找不到
// 它们。Job 语义不存在这些窗口（后代入 job 是内核侧保证）。taskkill 仅作
// Job 路径失败时的兜底保留。x/sys/windows 已在 go.mod（direct，零新增依赖）。

import (
	"fmt"
	"os/exec"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Configure 在 cmd.Start 之前调用：Windows 无进程组概念，无操作（杀树走 Job Object）。
func Configure(*exec.Cmd) {}

// Tree 承载 Job Object 句柄（RAII：Close 释放；nil 接收者全方法安全）。
type Tree struct{ job windows.Handle }

// Attach 在 cmd.Start 成功后、等待前调用：建 Job（KILL_ON_JOB_CLOSE——宿主
// 进程异常退出未及 terminate 时，句柄随进程消亡触发整树击杀，兜孤儿树）
// 并 assign 子进程。任一步失败返回 nil（fail-open），Kill 回退 taskkill
// 兜底路径，调用方无感知。
//
// 残余竞态窗口：os/exec 无法延迟 resume（StartProcess 内部已 ResumeThread），
// 「spawn→assign」间子进程若抢先生出孙进程则孙逃逸 job——窗口为微秒级且
// attach 是 Start 后第一条语句；彻底关窗需自管 CREATE_SUSPENDED +
// CreateProcess（接管 stdio/env 全套，超本层收益）。
func Attach(cmd *exec.Cmd) *Tree {
	if cmd == nil || cmd.Process == nil {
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
	return &Tree{job: h}
}

// Kill 整树击杀：TerminateJobObject；失败回落 taskkill /PID /T /F（原生进程
// argv 直传单斜杠，不经 MSYS——本包正是为消灭那层转换而存在；按 PID 定点，
// 绝不按镜像名通杀）；再失败回落 c.Process.Kill()。t=nil（attach 失败）走
// 同一兜底路径。返回 nil=击杀已发出；c.Process 为 nil 返回 nil。
func (t *Tree) Kill(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	var termErr error
	if t != nil && t.job != 0 {
		if err := windows.TerminateJobObject(t.job, 1); err == nil {
			return nil
		} else {
			termErr = err
		}
	}
	taskErr := exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run()
	if taskErr == nil {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil {
		if termErr != nil {
			return fmt.Errorf("TerminateJobObject 失败(%v)，taskkill 回落失败(%v)，Process.Kill 失败: %w",
				termErr, taskErr, err)
		}
		return fmt.Errorf("taskkill 回落失败(%v)，Process.Kill 失败: %w", taskErr, err)
	}
	return nil
}

// Close 释放：关 job 句柄（建 job 时带 KILL_ON_JOB_CLOSE，关句柄会顺带结束
// job 内仍存活的后代）。nil 接收者安全；重复调用幂等。
func (t *Tree) Close() {
	if t == nil || t.job == 0 {
		return
	}
	_ = windows.CloseHandle(t.job)
	t.job = 0
}
