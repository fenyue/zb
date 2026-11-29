//go:build windows

package mcp

// jobobject_test.go：T5 Job Object 树杀回归（task/2026-11-11-zb-审计遗留落地）。
// 伪进程树：本测试 → cmd（父）→ cmd（子）→ ping.exe（孙，-n 30 存活约 29s），
// 杀树后按 PID 定点断言孙进程不存活（tasklist /FI，绝不按镜像名通杀）。
// 零真实环境：全部为一次性子进程，不触 HOME/数据根。

import (
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tasklistPIDs 按过滤器查 PID 集合（CSV 无表头；行含引号字段才算进程行，
// 各语言控制台的 INFO 无匹配文案行无引号天然排除；数字字段 GBK/UTF-8
// 字节恒同，无需解码）。
func tasklistPIDs(filter string) (map[int]bool, error) {
	out, err := exec.Command("tasklist", "/FI", filter, "/FO", "CSV", "/NH").Output()
	if err != nil {
		return nil, fmt.Errorf("tasklist: %v (%q)", err, out)
	}
	re := regexp.MustCompile(`"([^"]*)"`)
	pids := map[int]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := re.FindAllStringSubmatch(line, -1)
		if len(fields) < 2 {
			continue
		}
		if pid, cErr := strconv.Atoi(fields[1][1]); cErr == nil && pid > 0 {
			pids[pid] = true
		}
	}
	return pids, nil
}

// pidAlive 按 PID 定点查活（tasklist /FI "PID eq N"）。
func pidAlive(pid int) bool {
	pids, err := tasklistPIDs(fmt.Sprintf("PID eq %d", pid))
	return err == nil && len(pids) > 0
}

// TestJobObjectTreeKill 直击 attach+kill 路径（无超时窗竞态）：先断言 attach
// 成功（否则会静默退化成 taskkill 兜底，树平静期两者都能杀掉，测不出 Job），
// 孙进程出现后杀树，断言孙 PID 不存活。
func TestJobObjectTreeKill(t *testing.T) {
	pre, err := tasklistPIDs("IMAGENAME eq ping.exe")
	if err != nil {
		t.Fatalf("环境自检（tasklist 不可用）: %v", err)
	}
	// 三层树：cmd /c "cmd /c ping -n 30 127.0.0.1"（无内层引号——cmd /c
	// 对含空格参数按首尾剥引号规则处理，裸词形态确定性最高）
	cmd := exec.Command("cmd", "/c", "cmd /c ping -n 30 127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn 伪进程树: %v", err)
	}
	tree := attachProcessTree(cmd)
	if tree == nil {
		killTree(nil, cmd)
		t.Fatal("attachProcessTree 返回 nil——Job Object 未建立")
	}
	defer tree.close()
	defer killTree(tree, cmd) // t.Fatal 提前退出时兜底清理，防泄漏进程树

	// 等孙进程（ping.exe）出现：cmd→cmd→ping spawn 链毫秒级，10s 上限
	deadline := time.Now().Add(10 * time.Second)
	var fresh map[int]bool
	for {
		cur, err := tasklistPIDs("IMAGENAME eq ping.exe")
		if err == nil {
			fresh = map[int]bool{}
			for pid := range cur {
				if !pre[pid] {
					fresh[pid] = true
				}
			}
			if len(fresh) > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("10s 内未观察到孙进程 ping.exe（spawn 链异常）")
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Logf("孙进程 PID: %v", fresh)

	killTree(tree, cmd)
	if err := cmd.Wait(); err == nil {
		t.Errorf("杀树后 Wait 应返回非 nil（进程被终止）")
	}
	// 孙进程必须死：终止传播毫秒级，3s 容忍窗口
	for pid := range fresh {
		alive := false
		for i := 0; i < 20; i++ {
			if !pidAlive(pid) {
				alive = false
				break
			}
			alive = true
			time.Sleep(150 * time.Millisecond)
		}
		if alive {
			t.Errorf("孙进程 %d 杀树后 3s 仍存活（Job Object 未覆盖孙进程）", pid)
		}
	}
}

// TestRunExecTimeoutKillsTree 走真实超时路径（handleRunExec）：伪树存活约
// 29s、timeout 1.2s 触发杀树，断言超时语义+快速返回+无残留 ping（现存
// ping PID 必须全部是测试前已存在的环境噪声）。
func TestRunExecTimeoutKillsTree(t *testing.T) {
	s := New(nil, "test")
	pre, err := tasklistPIDs("IMAGENAME eq ping.exe")
	if err != nil {
		t.Fatalf("环境自检: %v", err)
	}
	out := s.handleRunExec(runExecArgs{
		Exe: "cmd", Args: []string{"/c", "cmd /c ping -n 30 127.0.0.1"},
		TimeoutMS: 1200,
	})
	if !out.TimedOut || out.OK {
		t.Fatalf("应超时: %+v", out)
	}
	if out.DurationMS > 5000 {
		t.Errorf("超时后应快速返回（杀树生效），实 %dms", out.DurationMS)
	}
	// TerminateJobObject 返回≠孙进程已从进程表消失（终止异步传播）：对齐
	// TestJobObjectTreeKill 给 3s 轮询容忍窗口，窗口过后仍见新增 ping 才判失败。
	deadline := time.Now().Add(3 * time.Second)
	for {
		cur, err := tasklistPIDs("IMAGENAME eq ping.exe")
		if err != nil {
			t.Fatalf("杀树后 tasklist: %v", err)
		}
		var fresh []int
		for pid := range cur {
			if !pre[pid] {
				fresh = append(fresh, pid)
			}
		}
		if len(fresh) == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, pid := range fresh {
				t.Errorf("孙进程 %d 超时杀树后仍存活", pid)
			}
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
}
