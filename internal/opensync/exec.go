package opensync

// exec.go：opensync 的统一子进程执行器。逻辑对照 cmd/zb/exp_exec.go 的
// expRunCmd：Start 前 proctree.Configure、Start 后 proctree.Attach、Wait 与
// 超时竞速，超时/取消走 proctree.Tree.Kill 整树击杀，WaitDelay 兜住后台
// 后代握着输出管道的情况，杀树后最多等 cmdKillGrace 回收。
//
// 为什么必须整树击杀（2026-12-18 实测）：Windows 上 git.exe 是包装器，
// 只杀直接子进程时真 git 与 ssh 仍活着并握着输出管道，命令要等它们自己
// 结束才返回；Job Object 让后代由内核自动归属，一次杀掉整棵树。

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"zb/internal/proctree"
)

const (
	// cmdPipeWaitDelay 主进程已退出、但后台后代仍握着输出管道时 Wait 等
	// 管道 EOF 的上限：到期后关掉本端管道并按主进程退出码归一，随后
	// defer tree.Close()（Windows）结束后台后代。为 0 会一直卡到超时。
	cmdPipeWaitDelay = 500 * time.Millisecond
	// cmdKillGrace 杀进程树后等待 Wait 返回的上限（超出=有孤儿持有输出管道）。
	cmdKillGrace = 10 * time.Second
	// cmdOutputLimit 单条输出流保留的字节上限（超出丢弃头部，防无界输出
	// 吃满内存；诊断关心尾部报错）。测试命令输出转发同样受此上限约束。
	cmdOutputLimit = 8 << 20
)

// CmdResult 是 RunCmd / RunShell 的执行结果。Started=false 且 StartErr
// 非 nil 表示进程未能启动；TimedOut/Canceled 表示因超时或 ctx 取消被杀树；
// StartErr 非 nil 还可能是杀树失败或宽限内 Wait 未返回（调用方必须视为失败）。
type CmdResult struct {
	Stdout          string
	Stderr          string
	ExitCode        int
	TimedOut        bool
	Canceled        bool
	Started         bool
	OutputTruncated bool
	Duration        time.Duration
	StartErr        error
}

// tailWriter 保留末 limit 字节的 io.Writer（环形丢弃头部，写侧恒成功）。
type tailWriter struct {
	buf       []byte
	limit     int
	truncated bool
}

// Write 追加 p；超过 limit 时从头部丢弃并把 truncated 置真（返回 len(p), nil
// ——截断由调用方读 Truncated 感知，不让子进程因写失败中断）。
func (w *tailWriter) Write(p []byte) (int, error) {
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
func (w *tailWriter) String() string { return string(w.buf) }

// RunCmd 执行已构造好的 cmd（Stdout/Stderr 会被覆盖为有界缓冲）并计时；
// 超时或 ctx 取消时整树击杀。成功返回时 ExitCode=0 且 StartErr=nil。
func RunCmd(ctx context.Context, c *exec.Cmd, timeout time.Duration) CmdResult {
	if ctx == nil {
		ctx = context.Background()
	}
	out := &tailWriter{limit: cmdOutputLimit}
	errw := &tailWriter{limit: cmdOutputLimit}
	c.Stdout, c.Stderr = out, errw
	c.WaitDelay = cmdPipeWaitDelay
	proctree.Configure(c)
	start := time.Now()
	res := CmdResult{}
	if err := c.Start(); err != nil {
		res.StartErr = fmt.Errorf("启动进程: %w", err)
		res.Duration = time.Since(start)
		return res
	}
	res.Started = true
	tree := proctree.Attach(c)
	defer tree.Close()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case werr := <-done:
		res.Stdout, res.Stderr = out.String(), errw.String()
		res.OutputTruncated = out.truncated || errw.truncated
		res.Duration = time.Since(start)
		res.ExitCode = exitCodeFromWait(werr)
		if errors.Is(werr, exec.ErrWaitDelay) && c.ProcessState != nil {
			// 主进程已正常退出，只是后台后代还握着输出管道：Wait 已关本端
			// 管道并返回 ErrWaitDelay，按主进程真实退出码归一。
			res.ExitCode = c.ProcessState.ExitCode()
			werr = nil
		}
		if werr != nil && res.ExitCode == 0 {
			// 非 ExitError 的 Wait 错误（I/O 等）不吞。
			res.StartErr = fmt.Errorf("等待进程: %w", werr)
		}
		return res
	case <-timer.C:
		res.TimedOut = true
	case <-ctx.Done():
		res.Canceled = true
	}
	res.Duration = time.Since(start)
	killErr := tree.Kill(c)
	select {
	case werr := <-done:
		res.Stdout, res.Stderr = out.String(), errw.String()
		res.OutputTruncated = out.truncated || errw.truncated
		res.ExitCode = exitCodeFromWait(werr)
	case <-time.After(cmdKillGrace):
		// 不再读缓冲区：Wait 未返回时 copy goroutine 仍在写（数据竞争）。
		res.StartErr = errors.New("杀进程树后仍未退出（可能有孤儿进程持有输出管道）")
		return res
	}
	if killErr != nil {
		res.StartErr = fmt.Errorf("杀进程树失败: %w", killErr)
	}
	return res
}

// exitCodeFromWait Wait 错误→退出码（正常退出=0；信号=-1）。
func exitCodeFromWait(werr error) int {
	if werr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// RunShell 用平台 shell（Proctree.ShellCommand：windows cmd.exe 原始命令行，
// 其余 sh -c）在 dir 下执行 cmdStr，受 timeout 约束。
func RunShell(ctx context.Context, dir, cmdStr string, timeout time.Duration) CmdResult {
	c := proctree.ShellCommand(cmdStr)
	c.Dir = dir
	return RunCmd(ctx, c, timeout)
}

// RunGofmtL 在 dir 下运行 `gofmt -l .` 列出未格式化的 Go 源文件，受 timeout
// 约束（超时/取消整树击杀）。
func RunGofmtL(ctx context.Context, dir string, timeout time.Duration) CmdResult {
	c := exec.Command("gofmt", "-l", ".")
	c.Dir = dir
	return RunCmd(ctx, c, timeout)
}
