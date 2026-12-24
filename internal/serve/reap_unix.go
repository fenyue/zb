//go:build !windows

package serve

// 僵尸 leader 清理（2026-12-24 REQ-017，Unix 版）：占口者是 zb serve 且其
// 父进程已不存在（被 init 收养 ppid<=1）时结束它，让新部署的 serve 接管默认端口。

import (
	"os/exec"
	"strconv"
	"strings"
)

// reapStaleLeader 尝试结束占着 port 的僵尸 zb serve；返回是否执行了清理。
func reapStaleLeader(port int) bool {
	out, err := exec.Command("lsof", "-nP", "-iTCP:"+strconv.Itoa(port), "-sTCP:LISTEN", "-t").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || pid <= 0 {
			continue
		}
		comm, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
		if err != nil || !strings.Contains(strings.ToLower(string(comm)), "zb") {
			continue
		}
		pp, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "ppid=").Output()
		if err != nil {
			continue
		}
		ppid, err := strconv.Atoi(strings.TrimSpace(string(pp)))
		if err != nil || ppid > 1 {
			continue // 父进程还在（活着的 ZCode 窗口持有），不碰
		}
		if exec.Command("kill", "-TERM", strconv.Itoa(pid)).Run() == nil {
			return true
		}
	}
	return false
}
