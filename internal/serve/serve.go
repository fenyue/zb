// Package serve 组合 zb serve：MCP stdio 端（stdin/stdout）+ 同进程 HTTP 端
// （127.0.0.1，默认端口固定 7900+端口/token 文件；读接口免鉴权、写接口
// X-ZB-Token）。stdin EOF = 客户端关闭 → MCP 退出并关 HTTP listener（优雅
// 退出）。stdout 只走 MCP 协议，日志全在 stderr。
package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"zb/internal/httpapi"
	"zb/internal/mcp"
	"zb/internal/store"
)

// Version 是 MCP serverInfo 与 /api/health 共用的服务版本，
// 也是 CLI usage 标题显示版本的唯一来源（禁止在 cmd 包手写版本号）。
// 发布构建经 -ldflags -X 注入（ZB_VERSION 环境变量，见 scripts/build.sh|cmd）；
// 此处默认值与最新 release 同步，仅作未注入构建的兜底。
// 0.4.4（2026-11-30）：版本自报与 release tag 对齐（0.4.0~0.4.3 恒报 0.4.0）。
// 0.4.5（2026-12-02）：执行面 wait/log/batch + 工具描述中文化 + 双派开关。
var Version = "0.4.5"

// leaderRetryInterval 默认口被占时的后台重试间隔。5s（2026-10-19 由 30s
// 调低）：leader 随宿主 ZCode 会话退出后，接管方最多等一个 interval——
// 30s 空窗内浏览器访问 7900 直接拒绝连接，用户可感知（"偶尔拒绝访问、
// 多刷几次恢复"实测根因）；本地 bind 探测微秒级，5s 轮询对 CPU 零负担。
// ops 任务不漏仍由分钟级 tick+按日防重（HasRunOnDate）兜底。
const leaderRetryInterval = 5 * time.Second

// leadEligible 端口是否具备 leader 资格（是否可启动 scheduler）：
//   - 0=测试模式：内核临时端口无跨进程竞争面，视为 leader（scheduler_test
//     全走 port=0，门控只认 DefaultPort 会让调度测试全量哑火）；
//   - DefaultPort=默认模式：端口 OS 级原子 bind=leader 唯一性保证（禁引入
//     文件锁等第二套机制制造双 leader），无双 leader 窗口；
//   - 其余显式自测端口永不 leader：自测实例绝不能跑真实定时任务（教训 190）。
func leadEligible(port int) bool {
	return port == 0 || port == httpapi.DefaultPort
}

// sleepCtx 生产睡眠时钟：睡满 d 返回 true；ctx 先取消返回 false（重试
// 循环收到退出信号后立即醒来、不再尝试）。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// leadRetryLoop 默认口被占降级 MCP-only 后的后台抢端口循环：每隔 interval
// 调一次 tryListen，成功即回调 onLead（起 HTTP+scheduler，此时才成为
// leader）后退出；done 关闭即退出（未成功则 onLead 永不触发）。依赖全部
// 注入——测试用假 bind+假时钟驱动「被占→释放→成功」序列，禁绑真实
// 7900、禁真等 interval。
type leadRetryLoop struct {
	tryListen func() (net.Listener, error)
	sleepFn   func(ctx context.Context, d time.Duration) bool
	interval  time.Duration
	onLead    func(net.Listener)
}

// run 阻塞至重试成功或 done 关闭。先睡后试：首次 bind 已在 Run 失败，
// 立即重试无意义；迟来成功与关闭链的竞态由 onLead 内部的 closing 门槛兜底。
func (r leadRetryLoop) run(done <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-done:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		if !r.sleepFn(ctx, r.interval) {
			return
		}
		ln, err := r.tryListen()
		if err != nil {
			continue
		}
		r.onLead(ln)
		return
	}
}

// bindHTTP/retrySleep 是测试注入缝（生产恒为真实现，仅本包测试替换）：
// bindHTTP 首绑与重试共用——测试闭包先失败、后转真实 httpapi.Start 绑内核
// 临时端口（端口/token 文件写入仍走生产路径）；retrySleep 只用于重试循环
// 时钟注入（可控阻塞/步进，禁真等 30s）。
var (
	bindHTTP   = httpapi.Start
	retrySleep = sleepCtx
)

// bindCause 取 bind 错误的底层成因供警告输出：httpapi.listen 的包装文案带
// 「可用 --port 指定其他端口」建议，对默认口被占场景是误导（见
// portOccupiedWarning）——有包装层时只打印成因，非包装错误原样返回。
func bindCause(err error) error {
	if u := errors.Unwrap(err); u != nil {
		return u
	}
	return err
}

// portOwnerHint 返回排查端口占用进程的命令（goos 取值同 runtime.GOOS；
// 非 Windows/macOS 两者并列）。
func portOwnerHint(goos string) string {
	port := strconv.Itoa(httpapi.DefaultPort)
	switch goos {
	case "windows":
		return "netstat -ano | findstr " + port
	case "darwin":
		return "lsof -i :" + port
	}
	return fmt.Sprintf("Windows: netstat -ano | findstr %s；macOS: lsof -i :%s", port, port)
}

// portOccupiedWarning 生成默认口被占降级 MCP-only 的 stderr 警告（每行
// 「zb serve 警告: 」前缀；cause 为 bind 成因）。如实陈述后果：本实例只
// 提供 MCP——Web UI/状态条/定时调度在本实例上均不可用；占用者常是另一个
// zb serve（多会话常态，UI/调度由它提供），否则给出排查命令；后台重试、
// 端口释放后自动恢复的语义不变。不再建议「用 --port 指定其他端口后重启」：
// 显式非默认端口的实例永不调度、不写端口文件，照做也换不回状态条/调度。
func portOccupiedWarning(goos string, cause error) string {
	port := strconv.Itoa(httpapi.DefaultPort)
	lines := []string{
		fmt.Sprintf("默认端口 %s 绑定失败: %v", port, cause),
		fmt.Sprintf("端口 %s 已被其他进程占用，本实例只提供 MCP 服务（Web UI、状态条、定时调度在本实例上均不可用）。", port),
		fmt.Sprintf("占用者若是另一个 zb serve（多会话时的常态），UI/状态条/调度由它提供，无需处理；否则排查占用进程：%s", portOwnerHint(goos)),
		fmt.Sprintf("本实例后台每 %s 自动重试，端口释放后自动恢复 UI 与调度，无需重启。注意：改用 --port 指定其他端口换不回状态条/调度（显式非默认端口的实例永不调度、不写端口文件）。", leaderRetryInterval),
	}
	for i := range lines {
		lines[i] = "zb serve 警告: " + lines[i]
	}
	return strings.Join(lines, "\n") + "\n"
}

// Run 阻塞运行直到 stdin EOF。portFile 空串仅当 port==DefaultPort 时
// 回退默认 ~/.zcode/zb.port（发现文件只归默认口 leader 注册——D2 教训：
// 显式 --port 自测曾覆写真实 zb.port/zb.token 致 ui 401 到重启）；
// 其余端口空串=不写发现文件（bindHTTP 跳过注册，token 校验同不可用）。
// 端口语义三分类（F1/F2 leader 机制）：
//   - port==0：测试模式——绑内核临时端口，视为 leader（scheduler 照旧）；
//   - port==DefaultPort：默认模式——bind 成功即 leader（HTTP+写端口文件+
//     scheduler）；被占则降级 MCP-only+警告，后台每 leaderRetryInterval
//     重试抢端口，抢到才起 HTTP+scheduler（迟来 leader）；
//   - 其余：显式自测模式——被占硬错退出，永不重试、永不启动 scheduler。
//
// sched 为 nil 或 Spec 空串 = 不启用每日 analyze 兜底调度（ops 调度由
// sched.OpsRunner 决定，独立于 Spec）。apiOpts 透传 httpapi.New（ops
// 目录布局与 runner 注入）。
//
// enabledTools 为 MCP 工具白名单；nil=全量（ZCode 侧零变更），非 nil 时
// tools/list 与 tools/call 双门过滤。
func Run(s *store.Store, port int, portFile string, sched *Scheduler, enabledTools []string, apiOpts ...httpapi.Option) error {
	if portFile == "" && port == httpapi.DefaultPort {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("解析用户主目录: %w", err)
		}
		portFile = filepath.Join(home, ".zcode", "zb.port")
	}

	// leader 生命周期：srv/serveErrC/stopSchedFn 仅在成为 leader 时写入
	// （首绑成功，或迟来重试成功）；closing 门槛+互斥保证关闭链启动后不再
	// 有迟来组件启动（stdin EOF 与重试成功并发的竞态窗口由此收敛）。
	var mu sync.Mutex
	var closing bool
	var srv *http.Server
	var serveErrC chan error
	var stopSchedFn func()

	// startCtx 先于一切 scheduler 启动创建：迟来 leader（重试成功）也要
	// 绑定同一生命周期 ctx。退出链显式先 cancel（杀进行中 ops Run 的
	// exec）再 join scheduler，join 才不会卡满 exec 超时。
	startCtx, cancelStart := context.WithCancel(context.Background())
	defer cancelStart() // 兜底（早退路径用）；关闭链已显式调用，幂等无害

	// startHTTP 在已绑定 listener 上起 HTTP 服务，返回是否真的启动：
	// closing 中/已启动（幂等）时关闭迟到 listener 并返回 false。
	startHTTP := func(ln net.Listener) bool {
		mu.Lock()
		defer mu.Unlock()
		if closing || srv != nil {
			ln.Close()
			return false
		}
		// O6：全接口显式超时（本机 UI/MCP 伴生端口，无 SSE/长轮询；ops run
		// 是异步触发立即返回、报告下载为本地文件回写，120s 写超时均安全），
		// 防慢连接/半开连接长期占住句柄。
		// token 读面与注册写面同源：portFile==""（不注册发现文件）时传空
		// tokenFile=httpapi「写接口 503」确定语义，禁读 CWD 相对 zb.token
		// （TokenPath("") 会产出随 CWD 漂移的相对路径，reviewer P2）。
		tokenFile := ""
		if portFile != "" {
			tokenFile = httpapi.TokenPath(portFile)
		}
		h := &http.Server{
			Handler:           httpapi.New(s, Version, tokenFile, apiOpts...).Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       60 * time.Second,
			WriteTimeout:      120 * time.Second,
			IdleTimeout:       300 * time.Second,
		}
		errC := make(chan error, 1)
		go func() { errC <- h.Serve(ln) }()
		srv, serveErrC = h, errC
		regLine := "（无发现文件）"
		if portFile != "" {
			regLine = "（端口文件 " + portFile + "）"
		}
		fmt.Fprintf(os.Stderr, "zb serve %s: http://%s%s\n", Version, ln.Addr(), regLine)
		return true
	}

	// startSched 启动调度 goroutine（幂等；sched nil=调用方不启用）。
	// 门控点（F1）：只有 leadEligible 端口的实例可启动——MCP-only（未抢到
	// 默认口）与显式自测端口实例绝不调度，多 serve 各带 scheduler 的
	// TOCTOU 同日双跑从根消除。Spec 空串=analyze 禁用不受影响（Start 内
	// 各自判空；曾用 sched.Spec != "" 会让 --schedule "" 时 ops 定时哑火）。
	startSched := func() bool {
		mu.Lock()
		defer mu.Unlock()
		if closing || stopSchedFn != nil || sched == nil {
			return false
		}
		if sched.OpsRunner != nil {
			sched.OpsRunner.SetStartCtx(startCtx)
		}
		stop := sched.Start() // join 语义：正在跑的 analyze/ops 做完才返回
		stopSchedFn = stop
		if sched.Spec != "" {
			fmt.Fprintf(os.Stderr, "zb serve: 每日 analyze 调度已启动（--schedule %s，本地时区）\n", sched.Spec)
		}
		return true
	}

	var retryDone chan struct{}
	var retryWG sync.WaitGroup
	ln, err := bindHTTP("127.0.0.1", port, portFile)
	switch {
	case err == nil:
		startHTTP(ln)
		if leadEligible(port) {
			startSched()
		}
	case port != httpapi.DefaultPort:
		// 显式 --port 被占：用户指定失败应 fail-fast 退出（含 port==0 临时
		// 端口 bind 失败的罕见路径——内核分配端口无重试意义），现行为不变。
		return fmt.Errorf("HTTP UI 启动失败: %w", err)
	default:
		// 默认口被占：MCP 死则断 lessons 注入（SessionStart hook），比 UI
		// 缺失严重得多，故 MCP stdio 照常立即服务；后台每 interval 重试抢
		// 端口——旧 leader 持 7900 时重试必败，其死亡后必有一家抢到（端口
		// OS 互斥=leader 唯一性保证），UI/API 不再静默失联（F2）。
		// 文案如实陈述降级后果与排查命令，不再建议 --port 另起端口（见
		// portOccupiedWarning）；后台重试恢复行为不变。
		fmt.Fprint(os.Stderr, portOccupiedWarning(runtime.GOOS, bindCause(err)))
		retryDone = make(chan struct{})
		reapTries := 0
		loop := leadRetryLoop{
			tryListen: func() (net.Listener, error) {
				ln, err := bindHTTP("127.0.0.1", httpapi.DefaultPort, portFile)
				// 僵尸 leader 清理（REQ-017）：旧 ZCode 窗口遗留的 serve 占着
				// 默认口会让新部署的页面一直是旧版；占口者父进程已死才清理。
				if err != nil && reapTries < 3 && addrInUseErr(err) {
					reapTries++
					if reapStaleLeader(httpapi.DefaultPort) {
						fmt.Fprintf(os.Stderr, "zb serve: 发现占口僵尸 serve 并已清理，重试绑定 %d\n", httpapi.DefaultPort)
						ln, err = bindHTTP("127.0.0.1", httpapi.DefaultPort, portFile)
					}
				}
				return ln, err
			},
			sleepFn:  retrySleep,
			interval: leaderRetryInterval,
			onLead: func(ln net.Listener) {
				// 迟来 leader：此时才起 HTTP+接管调度；closing 中则两者
				// 自行丢弃迟到 listener，也不打印成功误导用户。
				if started := startHTTP(ln); started {
					startSched()
					fmt.Fprintf(os.Stderr, "zb serve: 端口 %d 抢占成功，恢复 HTTP UI 并接管定时调度（leader）\n",
						httpapi.DefaultPort)
				}
			},
		}
		retryWG.Add(1)
		go func() {
			defer retryWG.Done()
			loop.run(retryDone)
		}()
	}

	// MCP stdio 绝不因 HTTP/leader 状态变化中断或延迟（阻塞主流程，
	// stdin EOF 退出语义不变）。
	mcpErr := mcp.NewWithTools(s, Version, enabledTools).Serve(os.Stdin, os.Stdout, os.Stderr)

	// 关闭链（顺序敏感）：closing 门槛先行（重试循环此后不再启动新组件）→
	// 停重试并 join（防迟来回调与退出后环境竞态）→ cancel 杀进行中 ops
	// Run exec → join scheduler → 关 HTTP。
	mu.Lock()
	closing = true
	stopSchedSnap, srvSnap, errCSnap := stopSchedFn, srv, serveErrC
	mu.Unlock()
	if retryDone != nil {
		close(retryDone)
	}
	retryWG.Wait()
	cancelStart()
	if stopSchedSnap != nil {
		stopSchedSnap()
	}
	if srvSnap != nil {
		// 优雅停机：2s 内排空进行中请求再关 listener，Shutdown 失败才
		// 回退 Close 硬切（Close 直接断连进行中请求）。
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := srvSnap.Shutdown(shutCtx)
		shutCancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "zb serve: 优雅关闭 HTTP 失败，回退硬切: %v\n", err)
			if cerr := srvSnap.Close(); cerr != nil {
				fmt.Fprintf(os.Stderr, "zb serve: 关闭 HTTP: %v\n", cerr)
			}
		}
	}
	if mcpErr != nil {
		return fmt.Errorf("MCP stdio: %w", mcpErr)
	}
	if errCSnap != nil {
		if err := <-errCSnap; err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("HTTP serve: %w", err)
		}
	}
	fmt.Fprintln(os.Stderr, "zb serve: stdin EOF，已退出")
	return nil
}
