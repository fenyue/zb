// ui.go：zb ui——读端口文件 → health 探测 → 活着直接开浏览器；没活则临时
// 拉起 `zb serve` 子进程（serve 遇 stdin EOF 即退出，故父进程必须持有
// stdin 写端不闭合，直到 zb ui 自身退出；Ctrl-C 时杀子进程+关管道双保险）。
// 浏览器打开抽成可注入 Opener（单测注入 fake，绝不真开浏览器）。
package cliops

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// UIOptions 是 zb ui 的全部可注入依赖。
type UIOptions struct {
	DataDir  string // 传给临时 serve 的 --data（绝对路径）
	PortFile string // 端口文件；空=默认 ~/.zcode/zb.port
	Home     string // PortFile 为空时用它解析缺省路径；空=os.UserHomeDir
	// Opener 打开浏览器；nil=平台默认实现（单测必须注入 fake）。
	Opener func(url string) error
	// StartServe 拉起临时 serve；nil=exec 本 exe（测试可注入假实现）。
	// 返回 stop=杀子进程并关其 stdin，waitErr=子进程退出信号。
	StartServe func(dataDir, portFile string) (stop func(), waitErr <-chan error, err error)
	// Quit 关闭即退出 zb ui（main 侧由 SIGINT/SIGTERM 触发；测试直接 close）。
	Quit <-chan struct{}
	// Stderr 日志出口；nil=os.Stderr。
	Stderr io.Writer
}

// UI 执行主流程。health 探测重试 ≤10s；子进程 stdout/stderr 丢弃
// （stdout 承载 MCP 协议，绝不可混入本进程输出）。
func UI(o UIOptions) error {
	stderr := o.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	portFile := o.PortFile
	if portFile == "" {
		home := o.Home
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("解析用户主目录: %w", err)
			}
		}
		portFile = PortFilePath(home)
	}

	var stop func()          // 非 nil=我们拉起的临时 serve（退出前必须清理）
	var waitErr <-chan error // 临时 serve 退出信号
	if addr, err := readPortFileAddr(portFile); err == nil && healthOK(addr, 2*time.Second) {
		fmt.Fprintf(stderr, "zb ui: serve 已运行（%s），直接打开 UI\n", addr)
	} else {
		start := o.StartServe
		if start == nil {
			start = execSelfServe
		}
		var err error
		stop, waitErr, err = start(o.DataDir, portFile)
		if err != nil {
			return fmt.Errorf("临时拉起 serve 失败: %w", err)
		}
		fmt.Fprintf(stderr, "zb ui: serve 未运行，已临时拉起（数据 %s）\n", o.DataDir)
		// 重试 health ≤10s（子进程起 listener 需要毫秒级，留足余量）。
		ok := false
		for i := 0; i < 50; i++ {
			time.Sleep(200 * time.Millisecond)
			if addr, err := readPortFileAddr(portFile); err == nil && healthOK(addr, 500*time.Millisecond) {
				ok = true
				break
			}
		}
		if !ok {
			stop()
			return fmt.Errorf("临时 serve 10s 内未通过 health 探测（端口文件 %s）", portFile)
		}
	}

	addr, err := readPortFileAddr(portFile)
	if err != nil {
		if stop != nil {
			stop()
		}
		return fmt.Errorf("读端口文件: %w", err)
	}
	url := "http://" + addr + "/"
	open := o.Opener
	if open == nil {
		open = DefaultOpener
	}
	if err := open(url); err != nil {
		if stop != nil {
			stop()
		}
		return fmt.Errorf("打开浏览器 %s: %w", url, err)
	}
	fmt.Fprintf(stderr, "zb ui: %s 已在浏览器打开；Ctrl-C 退出（临时 serve 一并停止）\n", url)

	// 前台挂住：Quit 关闭（Ctrl-C）或临时 serve 自行退出。
	// waitErr 为 nil（serve 本就活着，无子进程）时该 case 永久阻塞——
	// 只剩 Quit 一个退出路径，即 zb ui 的前台挂住语义。
	select {
	case <-o.Quit:
		fmt.Fprintln(stderr, "zb ui: 收到退出信号")
		if stop != nil {
			stop() // 杀子进程；其 stdin EOF 亦是兜底退出路径
		}
	case err := <-waitErr:
		if err != nil {
			return fmt.Errorf("临时 serve 异常退出: %w", err)
		}
		fmt.Fprintln(stderr, "zb ui: 临时 serve 已退出")
	}
	return nil
}

// execSelfServe 拉起本 exe 的 serve 子进程：`<exe> serve --data <dir>
// --port-file <file> --schedule ""`。stdin 用 pipe 且父进程持有写端不闭合
// （serve 的 stdin EOF 退出机制依赖此约定）；stdout/stderr 丢弃。
// --schedule "" 显式禁用每日调度——临时 serve 只为看 UI，不应顺带跑 analyze。
func execSelfServe(dataDir, portFile string) (func(), <-chan error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.Command(exe, "serve", "--data", dataDir, "--port-file", portFile, "--schedule", "")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	stop := func() {
		if cmd.Process != nil {
			cmd.Process.Kill() //nolint:errcheck // 退出清理，错误无处投递
		}
		stdin.Close() //nolint:errcheck // 同上
	}
	return stop, waitErr, nil
}

// DefaultOpener 按平台打开浏览器（异步 Start 即返回，不阻塞 UI 主流程）。
func DefaultOpener(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		// rundll32 FileProtocolHandler：无控制台闪窗、无引号解析歧义。
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
