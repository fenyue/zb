//go:build windows

package main

// exp_testproc_windows_test.go：进程树回归用例的 Windows 进程存活判断
// （OpenProcess + GetExitCodeProcess，按 PID 定点，不按镜像名通杀）与清理。

import "golang.org/x/sys/windows"

// stillActive 是 GetExitCodeProcess 对仍存活进程返回的 STILL_ACTIVE（259）。
const stillActive = 259

// testPIDAlive 查 pid 是否仍存活（打不开句柄或已取到退出码均判不在）。
func testPIDAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer func() {
		if err := windows.CloseHandle(h); err != nil {
			// 只读查询句柄，关闭失败无可补救（测试清理面）。
			return
		}
	}()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == stillActive
}

// testKillPID 按 PID 清理测试起的残留 helper 进程（进程可能已退出）。
func testKillPID(pid int) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	if err := windows.TerminateProcess(h, 1); err != nil {
		// 已被别处结束或权限变化：测试清理面无需报错。
		return
	}
}
