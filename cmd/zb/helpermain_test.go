package main

// helpermain_test.go：cmd/zb 的 TestMain 与进程树回归用自启 helper。
//
// 为什么用「测试程序自己再启动自己」：测试二进制落在带低完整性标签的系统
// 临时目录，起 Git Bash 会报 0xC0000022，不能在回归用例里依赖 bash/cmd。
// 父进程（go test 原进程）不设 ZB_TREE_HELPER，只在子进程 Env 里写入；
// TestMain 开头（m.Run 与 flag 解析之前）看到该变量非空即按
// `<测试程序> -c <角色> [参数]` 走 helper 分支后退出，不跑任何测试用例。

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

const treeHelperEnv = "ZB_TREE_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(treeHelperEnv) != "" {
		os.Exit(runTreeHelper(os.Args))
	}
	os.Exit(m.Run())
}

// runTreeHelper 按角色执行进程树回归 helper；返回进程退出码。
func runTreeHelper(args []string) int {
	if len(args) < 3 || args[1] != "-c" {
		fmt.Fprintf(os.Stderr, "helper 用法: %s -c <角色> [参数]\n", args[0])
		return 2
	}
	role := args[2]
	roleArgs := args[3:]
	switch role {
	case "sleeper":
		if len(roleArgs) != 1 {
			return 2
		}
		sec, err := strconv.Atoi(roleArgs[0])
		if err != nil || sec < 0 {
			return 2
		}
		time.Sleep(time.Duration(sec) * time.Second)
		return 0
	case "mid", "bg":
		if len(roleArgs) != 1 {
			return 2
		}
		return spawnSleeperAndExit(roleArgs[0])
	case "top":
		if len(roleArgs) != 1 {
			return 2
		}
		mid := treeHelperProcess("mid", roleArgs[0])
		mid.Stdout, mid.Stderr = os.Stdout, os.Stderr
		if err := mid.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "top 启动 mid 失败: %v\n", err)
			return 2
		}
		if err := mid.Wait(); err != nil {
			fmt.Fprintf(os.Stderr, "top 等 mid 退出失败: %v\n", err)
			return 2
		}
		time.Sleep(60 * time.Second)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知 helper 角色: %q\n", role)
		return 2
	}
}

// spawnSleeperAndExit 起一个 sleeper 60、把它的 PID 写进 pidfile，自己立即
// 退出（mid=被 top 等其退出后留下孤儿孙；bg=正常结束但留下后台子进程）。
func spawnSleeperAndExit(pidfile string) int {
	child := treeHelperProcess("sleeper", "60")
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "启动 sleeper 失败: %v\n", err)
		return 2
	}
	if err := os.WriteFile(pidfile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "写 pidfile %s 失败: %v\n", pidfile, err)
		return 2
	}
	return 0
}

// treeHelperProcess 构造 helper 子进程：只往子进程 Env 写标记（父进程环境
// 不变），命令行固定为 `<测试程序> -c <角色> [参数]`。
func treeHelperProcess(role string, args ...string) *exec.Cmd {
	argv := append([]string{"-c", role}, args...)
	c := exec.Command(os.Args[0], argv...)
	c.Env = os.Environ()
	if os.Getenv(treeHelperEnv) == "" {
		c.Env = append(c.Env, treeHelperEnv+"=1")
	}
	return c
}
