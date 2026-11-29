// retired_hook_test.go：已退役 hook 子命令（stale 缓存提醒 / ctxguard 上下文
// 守卫，2026-11-26）的兼容空壳——跨进程经真实 main 分发验证。exe 原位替换
// 后、用户重启 ZCode 前，config 里的旧注册仍会孵化 `zb stale …`／`zb ctxguard
// …`：一旦落到 default「未知子命令」就是 exit 2，而 UserPromptSubmit 上的
// exit 2 = 直接拦下用户这一轮（零模型请求）。故线上实况的四种调用形态必须
// 恒 exit 0 且 stdout 零字节，stderr 仅一行退役说明。
package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// retiredHookHelperEnv 子进程入口开关（值=子命令实参，空白分隔；实参不含
// 空白）。
const retiredHookHelperEnv = "ZB_TEST_RETIRED_HOOK_HELPER"

// TestRetiredHookHelperProcess 子进程入口：父测试 exec 测试二进制自身
// （-test.run 只选本函数），在此把 os.Args 换成 `zb <args…>` 后调真实 main
// （空壳分支内部 os.Exit）。父进程内开关为空，空跑即过。
func TestRetiredHookHelperProcess(t *testing.T) {
	if os.Getenv(retiredHookHelperEnv) == "" {
		return
	}
	os.Args = append([]string{"zb"}, strings.Fields(os.Getenv(retiredHookHelperEnv))...)
	main()
}

// TestRetiredHookSubcommandShell 四种线上实况调用形态（stale 缺省／带
// --data、ctxguard 缺省／带 --threshold 0），hook stdin 照常给 UserPromptSubmit
// 载荷：exit 0、stdout 零字节、stderr 恰一行退役说明。
func TestRetiredHookSubcommandShell(t *testing.T) {
	// 旧注册带的 --data 指向假根：空壳不读不写，不得触碰真实数据根。
	fakeData := t.TempDir()
	for _, args := range [][]string{
		{"stale"},
		{"stale", "--data", fakeData},
		{"ctxguard"},
		{"ctxguard", "--threshold", "0"},
	} {
		code, stdout, stderr := runRetiredHookHelper(t, args)
		if code != 0 {
			t.Fatalf("%v: exit=%d，期望 0（UserPromptSubmit 上非 0 会拦下用户回合；stderr=%q）", args, code, stderr)
		}
		if stdout != "" {
			t.Fatalf("%v: stdout 应零字节，得 %q", args, stdout)
		}
		want := "zb: " + args[0] + " 已退役，重启 ZCode 后自动清理注册\n"
		if stderr != want {
			t.Fatalf("%v: stderr 应恰为 %q，得 %q", args, want, stderr)
		}
	}
}

// runRetiredHookHelper exec 测试二进制自身以 `zb <args…>` 跑真实 main 分发
// （stdin 给 UserPromptSubmit hook 载荷），返回退出码与两路输出。
func runRetiredHookHelper(t *testing.T, args []string) (code int, stdout, stderr string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^TestRetiredHookHelperProcess$")
	cmd.Env = append(os.Environ(), retiredHookHelperEnv+"="+strings.Join(args, " "))
	cmd.Stdin = strings.NewReader(`{"session_id":"sess_x","prompt":"hi"}`)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	rerr := cmd.Run()
	code = 0
	var ee *exec.ExitError
	if rerr != nil && !errors.As(rerr, &ee) {
		t.Fatalf("run helper(%v): %v", args, rerr)
	} else if rerr != nil {
		code = ee.ExitCode()
	}
	return code, outBuf.String(), errBuf.String()
}
