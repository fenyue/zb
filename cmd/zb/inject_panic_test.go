// inject_panic_test.go：inject 进程级 panic 兜底（2026-11-26）。inject 曾是
// hook 家族唯一没有 recover 的入口：panic 时 Go 运行时 exit 2，而 ZCode 把
// exit 2 定义为阻断（zcode.cjs：exitCode===2 → createExitCodeBlockOutput，非
// PreToolUse/PermissionRequest/Stop 事件落 {continue:false}）。两层验证：
//   - 进程内：注入 panic 实现 → 正常返回 + stdout 单行空 JSON + stderr 首行
//     degraded、其后跟截断到 2KB 的堆栈（hook 的 stderr 平时不可见，堆栈是
//     线上定根因的唯一线索）；
//   - 跨进程：helper 测试在子进程内经 runInjectSafeWith 触发 panic，父进程断
//     言 exit 0 与 stdout 契约；对照组裸 panic（不经壳）exit 2——证明该手段
//     确能产生 exit 2，壳把它兜成 0。
package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// injectPanicHelperEnv 子进程入口开关：shielded=经被测壳；raw=裸 panic 对照。
const injectPanicHelperEnv = "ZB_TEST_INJECT_PANIC_HELPER"

// TestInjectPanicHelperProcess 子进程入口（父测试 exec 测试二进制自身，
// -test.run 只选本函数）。父进程内开关为空，空跑即过。
func TestInjectPanicHelperProcess(t *testing.T) {
	switch os.Getenv(injectPanicHelperEnv) {
	case "":
		return
	case "shielded":
		runInjectSafeWith(nil, func([]string) error { panic("boom\nsecond line") })
	case "raw":
		panic("boom")
	default:
		t.Fatalf("unknown helper mode %q", os.Getenv(injectPanicHelperEnv))
	}
}

// runInjectPanicHelper exec 测试二进制自身跑 helper，返回退出码与两路输出。
func runInjectPanicHelper(t *testing.T, mode string) (code int, stdout, stderr string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^TestInjectPanicHelperProcess$")
	cmd.Env = append(os.Environ(), injectPanicHelperEnv+"="+mode)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	rerr := cmd.Run()
	code = 0
	var ee *exec.ExitError
	if rerr != nil && !errors.As(rerr, &ee) {
		t.Fatalf("run helper(%s): %v", mode, rerr)
	} else if rerr != nil {
		code = ee.ExitCode()
	}
	return code, outBuf.String(), errBuf.String()
}

// TestInjectPanicRecoveredInProcess 进程内：panic 被 runInjectSafeWith 兜住，
// 函数正常返回（无 panic 逃逸——逃逸则本测试直接崩），stdout 恰为单行空
// JSON；stderr 首行为 degraded 行（panic 值内的换行被压平），其后跟堆栈。
func TestInjectPanicRecoveredInProcess(t *testing.T) {
	var stderr string
	out := captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			runInjectSafeWith(nil, func([]string) error { panic("boom\nsecond line") })
		})
	})
	if want := "{\"additionalContext\":\"\"}\n"; out != want {
		t.Fatalf("panic 路径 stdout 应恰为单行空 JSON %q，得 %q", want, out)
	}
	assertPanicStderr(t, stderr)
}

// assertPanicStderr 断言 panic 兜底的 stderr 形态：首行为 degraded 行（panic
// 值单行压平），其后是截到 ≤injectPanicStackMax 的调试栈（含栈帧特征
// .go:），被截断时以标记行收尾（标记行不计入上限）。
func assertPanicStderr(t *testing.T, stderr string) {
	t.Helper()
	head, stack, _ := strings.Cut(stderr, "\n")
	if !strings.HasPrefix(head, "zb inject degraded: panic: boom second line") {
		t.Fatalf("stderr 首行应为 degraded（换行压平），得 %q", stderr)
	}
	if !strings.Contains(stack, "runInjectSafeWith") || !strings.Contains(stack, ".go:") {
		t.Fatalf("stderr 应在 degraded 行后带 panic 堆栈（含栈帧 .go:），得:\n%s", stderr)
	}
	if strings.HasSuffix(stack, injectPanicStackTruncated) {
		stack = strings.TrimSuffix(stack, injectPanicStackTruncated)
	}
	if len(stack) > injectPanicStackMax {
		t.Fatalf("堆栈应截到 ≤%d 字节，得 %d:\n%s", injectPanicStackMax, len(stack), stderr)
	}
}

// deepPanic 递归到 n=0 才 panic：制造远超 2KB 的调试栈（递归不可内联，
// 每层一个栈帧）。
func deepPanic(n int) {
	if n == 0 {
		panic("boom\nsecond line")
	}
	deepPanic(n - 1)
}

// TestInjectPanicStackTruncatedOnDeepStack 深栈实弹：堆栈超 2KB 时被截断并
// 带标记行收尾；stdout 契约不变。
func TestInjectPanicStackTruncatedOnDeepStack(t *testing.T) {
	var stderr string
	out := captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			runInjectSafeWith(nil, func([]string) error { deepPanic(200); return nil })
		})
	})
	if want := "{\"additionalContext\":\"\"}\n"; out != want {
		t.Fatalf("panic 路径 stdout 应恰为单行空 JSON %q，得 %q", want, out)
	}
	assertPanicStderr(t, stderr)
	if !strings.HasSuffix(stderr, injectPanicStackTruncated) {
		t.Fatalf("深栈应被截断并以标记行收尾，得:\n%s", stderr)
	}
}

// TestTruncateStack 截断规则：短栈原样；长栈在换行处断开并补标记行；无
// 换行可依时按 UTF-8 边界截（不切半个多字节字符）。
func TestTruncateStack(t *testing.T) {
	const max = 64
	short := []byte("goroutine 1 [running]:\nmain.f()\n\t/a/b.go:1\n")
	if got := truncateStack(short, max); got != string(short) {
		t.Fatalf("短栈应原样返回，得 %q", got)
	}
	line := "main.frameN()\n"
	long := []byte(strings.Repeat(line, 20))
	got := truncateStack(long, max)
	body := strings.TrimSuffix(got, injectPanicStackTruncated)
	if !strings.HasSuffix(got, injectPanicStackTruncated) || len(body) > max || len(body)%len(line) != 0 {
		t.Fatalf("长栈应断在换行处、不超限并带标记行: 体 %d 字节（上限 %d，行长 %d）", len(body), max, len(line))
	}
	single := []byte(strings.Repeat("a", max-1) + "é" + strings.Repeat("b", 40))
	if got := truncateStack(single, max); got != strings.Repeat("a", max-1)+injectPanicStackTruncated {
		t.Fatalf("多字节字符跨截点时应退到 UTF-8 边界，得 %q", got)
	}
}

// TestInjectPanicExitCodeShieldedVsRaw 跨进程：经壳 → exit 0、stdout 首行
// 为契约 JSON（testing 框架在其后追加 PASS 行，不在契约面内）、stderr 带
// 截断堆栈且堆栈不混入 stdout；裸 panic 对照 → exit 2（Go 运行时 panic 退出
// 码=ZCode 的阻断码），其 stderr 以运行时自己的 panic: 行起头——壳的输出
// 以 degraded 行起头，两者可辨。
func TestInjectPanicExitCodeShieldedVsRaw(t *testing.T) {
	code, stdout, stderr := runInjectPanicHelper(t, "shielded")
	if code != 0 {
		t.Fatalf("经壳 panic 应 exit 0，得 %d\nstderr:\n%s", code, stderr)
	}
	first := stdout
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	}
	if first != `{"additionalContext":""}` {
		t.Fatalf("stdout 首行应为契约空 JSON，得 %q（全量 %q）", first, stdout)
	}
	if strings.Contains(stdout, "goroutine ") || strings.Contains(stdout, ".go:") {
		t.Fatalf("堆栈只走 stderr，stdout 不得混入，得 %q", stdout)
	}
	assertPanicStderr(t, stderr)

	rawCode, _, rawStderr := runInjectPanicHelper(t, "raw")
	if rawCode != 2 {
		t.Fatalf("裸 panic 对照应 exit 2（Go panic 退出码），得 %d\nstderr:\n%s", rawCode, rawStderr)
	}
	if !strings.HasPrefix(rawStderr, "panic: boom") {
		t.Fatalf("对照组 stderr 应以运行时 panic: 行起头，得:\n%s", rawStderr)
	}
}
