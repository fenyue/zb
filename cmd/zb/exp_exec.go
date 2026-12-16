package main

// 实验循环命令执行（zb exp run，M3）：跨平台 shell（windows cmd.exe /d /s /c
// 原始命令行直传，其余 sh -c）+ 计时 + 超时杀进程树 + METRIC 行解析 + repeat
// 中位数。
//
// 不变量：
//   - 超时恒杀整棵进程树（internal/proctree：Windows Job Object 整树击杀，
//     失败回落 taskkill /T /F → Process.Kill；Unix Setpgid+负 pid SIGKILL），
//     杀后最多再等 10s 回收；绝不把孤儿进程留在后台。
//   - 命令正常结束后，它在 Windows 上留下的后台进程会随 job 关闭一并结束
//     （每条命令的后代生命周期=这条命令本身）。
//   - METRIC 解析契约：按行整行匹配
//     ^METRIC\s+(\w+)=(-?[\d.]+(?:[eE][-+]?\d+)?)$；同名重复取最后一次；
//     NaN/±Inf 一律拒绝（非有限值会毒化 best 比较并让导出出现 NaN）。
//   - 单流输出只保留末 8MB（expTailLimit，超出丢弃头部并置截断标记）——
//     benchmark 输出无界不能吃满内存。
//   - 平台差异隔离在 exp_proc_*.go（build tag：仅 shell 选择）与
//     internal/proctree（进程树生命周期），本文件只留平台无关逻辑。

import (
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"zb/internal/proctree"
)

// expMetricRe 机械指标行（计划契约，勿改）。
var expMetricRe = regexp.MustCompile(`^METRIC\s+(\w+)=(-?[\d.]+(?:[eE][-+]?\d+)?)$`)

// expKillGrace 杀进程树后等待回收的上限（超出=有孤儿持有输出管道）。
const expKillGrace = 10 * time.Second

// expPipeWaitDelay 主进程已退出、但后台进程仍握着输出管道时，Wait 等管道
// EOF 的上限：到期后 Go 关掉本端管道并按主进程退出码归一，随后 defer
// tree.Close()（Windows）结束后台后代。为 0 会一直卡到命令超时/宽限。
const expPipeWaitDelay = 500 * time.Millisecond

// expTailLimit 单条流保留的输出字节上限（超出丢弃头部——benchmark 输出
// 无界会吃满内存；诊断只关心尾部报错）。
const expTailLimit = 8 << 20

// expTailWriter 保留末 limit 字节的 io.Writer（环形丢弃头部，写侧恒成功）。
type expTailWriter struct {
	buf       []byte
	limit     int
	truncated bool
}

// Write 追加 p；超过 limit 时从头部丢弃并把 truncated 置真（返回 len(p), nil
// ——截断由调用方读 Truncated 感知，不让子进程因写失败中断）。
func (w *expTailWriter) Write(p []byte) (int, error) {
	if w.limit <= 0 {
		return len(p), nil
	}
	if len(p) >= w.limit {
		w.buf = append(w.buf[:0], p[len(p)-w.limit:]...)
		w.truncated = true
		return len(p), nil
	}
	if over := len(w.buf) + len(p) - w.limit; over > 0 {
		copy(w.buf, w.buf[over:])
		w.buf = w.buf[:len(w.buf)-over]
		w.truncated = true
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

// String 已保留的输出（截断时=尾部 limit 字节）。
func (w *expTailWriter) String() string { return string(w.buf) }

// expExecResult 单次命令执行结果。
type expExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	TimedOut bool
	// OutputTruncated 任一输出流超过 expTailLimit（头部已丢弃）。
	OutputTruncated bool
	Duration        time.Duration
	// StartErr 非 nil=进程未能启动，或杀进程树失败/超时后未退出；调用方
	// 必须视为失败（不吞错）。
	StartErr error
}

// expShellCommand 按平台选 shell（windows cmd.exe 原始命令行直传，其余
// sh -c；实现见 exp_proc_<os>.go，本文件零平台分支）。

// expRunShell 在 dir 下执行 cmdStr 并计时；超时杀进程树。
func expRunShell(dir, cmdStr string, timeout time.Duration) expExecResult {
	c := expShellCommand(cmdStr)
	c.Dir = dir
	return expRunCmd(c, timeout)
}

// expRunScript 以脚本自身解释器执行（checks.sh：windows 优先 bash，其余 sh）。
func expRunScript(dir, scriptPath string, timeout time.Duration) (expExecResult, error) {
	var c *exec.Cmd
	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("bash"); err != nil {
			return expExecResult{}, fmt.Errorf("windows 执行 %s 需 bash 在 PATH（Git Bash 安装后重试）: %w", scriptPath, err)
		}
		c = exec.Command("bash", scriptPath)
	} else {
		c = exec.Command("sh", scriptPath)
	}
	c.Dir = dir
	return expRunCmd(c, timeout), nil
}

// expRunCmd 执行公共体：Start→Wait 与超时竞速；超时走 proctree.Tree.Kill
// 整树击杀。命令正常结束后，它在 Windows 上留下的后台进程会随 job 关闭
// 一并结束（每条命令的后代生命周期=这条命令本身）；后台进程若仍握着输出
// 管道，Wait 在 expPipeWaitDelay 后按主进程退出码归一，再由 defer Close
// 结束后代。
func expRunCmd(c *exec.Cmd, timeout time.Duration) expExecResult {
	out := &expTailWriter{limit: expTailLimit}
	errw := &expTailWriter{limit: expTailLimit}
	c.Stdout, c.Stderr = out, errw
	c.WaitDelay = expPipeWaitDelay
	proctree.Configure(c)
	start := time.Now()
	res := expExecResult{}
	if err := c.Start(); err != nil {
		res.StartErr = fmt.Errorf("启动进程: %w", err)
		res.Duration = time.Since(start)
		return res
	}
	tree := proctree.Attach(c)
	defer tree.Close()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case werr := <-done:
		res.Stdout, res.Stderr = out.String(), errw.String()
		res.OutputTruncated = out.truncated || errw.truncated
		res.Duration = time.Since(start)
		res.ExitCode = expExitCode(werr)
		if errors.Is(werr, exec.ErrWaitDelay) && c.ProcessState != nil {
			// 主进程已正常退出，只是后台进程还握着输出管道：Wait 已关
			// 本端管道并返回 ErrWaitDelay，按主进程真实退出码归一。
			res.ExitCode = c.ProcessState.ExitCode()
			werr = nil
		}
		if werr != nil && res.ExitCode == 0 {
			// 非 ExitError 的 Wait 错误（I/O 等）不吞。
			res.StartErr = fmt.Errorf("等待进程: %w", werr)
		}
	case <-time.After(timeout):
		// 击杀后主进程以非零码退出，Wait 直接返回 ExitError——即使有进程仍握着
		// 输出管道也不会报 ErrWaitDelay（标准库只在进程正常退出时才采用复制协程
		// 的结果）。所以这条分支判断不了 job 之外有没有漏网的后代；「未能确认」
		// 只由杀树失败和宽限内等不到 Wait 两处触发。
		res.TimedOut = true
		res.Duration = time.Since(start)
		killErr := tree.Kill(c)
		select {
		case werr := <-done:
			res.Stdout, res.Stderr = out.String(), errw.String()
			res.OutputTruncated = out.truncated || errw.truncated
			res.ExitCode = expExitCode(werr)
		case <-time.After(expKillGrace):
			// 不再读缓冲区：Wait 未返回时 copy goroutine 仍在写（数据竞争）。
			// 文案不带超时时长：重跑引擎会拼成「超时(2s)，未能确认进程树已终止：<本文>」。
			res.StartErr = errors.New("杀进程树后仍未退出（可能有孤儿进程持有输出管道）")
			return res
		}
		if killErr != nil {
			res.StartErr = fmt.Errorf("杀进程树失败: %w", killErr)
		}
	}
	return res
}

// expExitCode Wait 错误→退出码（正常退出=0；信号=-1）。
func expExitCode(werr error) int {
	if werr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// expParseMetrics 解析 stdout+stderr 中的 METRIC 行（同名重复取最后一次）。
func expParseMetrics(chunks ...string) (map[string]float64, error) {
	out := map[string]float64{}
	for _, chunk := range chunks {
		for _, line := range strings.Split(chunk, "\n") {
			// cmd 的输出带 CRLF，且 `echo X && ...` 的行尾会留一个空格——
			// 只去尾部空白（行首空格仍按契约拒绝）。
			line = strings.TrimRight(line, " \t\r")
			m := expMetricRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			v, err := strconv.ParseFloat(m[2], 64)
			if err != nil {
				return nil, fmt.Errorf("METRIC %s=%s 数值非法: %w", m[1], m[2], err)
			}
			if !expFinite(v) {
				return nil, fmt.Errorf("METRIC %s=%s 非有限值（拒绝 NaN/Inf）", m[1], m[2])
			}
			out[m[1]] = v
		}
	}
	return out, nil
}

// expFinite 指标值有限性判据（与 ledger.ExpFinite 同语义；本包只依赖
// ledger 的公开契约，解析路径不重复 import 其内部实现——两处同式断言）。
func expFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// expMedian 中位数（偶数取两中平均）；调用方保证非空。
func expMedian(values []float64) float64 {
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// expTail 截取输出尾部（诊断打印用，防整段日志倾泻）。
func expTail(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return "…" + s[len(s)-max:]
}
