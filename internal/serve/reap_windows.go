//go:build windows

package serve

// 僵尸 leader 清理（2026-12-24 REQ-017）：ZCode 重启/崩溃后旧 serve 进程可能
// 残留并继续占着默认端口 7900，导致新部署的 serve 只能降级 MCP-only、页面
// 一直是旧版本。新 serve 抢端口失败时，若占口者是 zb serve 且其父进程已死，
// 直接结束该僵尸进程后立即重试绑定。只杀「父进程已不存在」的 zb serve，
// 不碰仍被活着的 ZCode 窗口持有的实例。

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// reapStaleLeader 尝试结束占着 port 的僵尸 zb serve；返回是否执行了清理。
func reapStaleLeader(port int) bool {
	pid := listenPIDWindows(port)
	if pid <= 0 {
		return false
	}
	script := fmt.Sprintf(
		`$p = Get-CimInstance Win32_Process -Filter "ProcessId=%d"; `+
			`if ($p -and $p.Name -eq 'zb.exe' -and $p.CommandLine -match 'serve') { `+
			`$par = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $p.ParentProcessId); `+
			`if (-not $par) { Stop-Process -Id %d -Force -ErrorAction SilentlyContinue; exit 0 } }; exit 1`,
		pid, pid)
	if err := exec.Command("powershell", "-NoProfile", "-Command", script).Run(); err != nil {
		return false
	}
	return true
}

// listenPIDWindows 从 netstat 输出找 127.0.0.1:port 的 LISTENING 进程号。
func listenPIDWindows(port int) int {
	out, err := exec.Command("netstat", "-ano", "-p", "tcp").Output()
	if err != nil {
		return 0
	}
	want := "127.0.0.1:" + strconv.Itoa(port)
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		if f[1] == want && strings.EqualFold(f[3], "LISTENING") {
			if pid, err := strconv.Atoi(f[4]); err == nil {
				return pid
			}
		}
	}
	return 0
}
