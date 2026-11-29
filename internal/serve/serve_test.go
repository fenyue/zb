// serve_test.go：F1/F2（leader 门控+默认端口重试）测试。
// 覆盖：①leadEligible 三分类；②leadRetryLoop 机制（先睡后试/N 失败后
// 成功恰回调一次/done 即停）；③默认口首绑成功=立即 leader；④默认口被占
// →重试抢到=迟来 leader（成功前 scheduler 未启动、成功后接管+端口文件
// 写入走生产路径）；⑤永远抢不到=MCP-only 持续服务+EOF 干净退出；⑥显式
// 非默认口被占=硬错；⑦显式口成功绑定也绝不启动 scheduler（自测隔离）。
// 端口纪律：全程禁绑真实 7900——重试路径经 bindHTTP 注入缝走 127.0.0.1
// 内核临时端口，时钟经 retrySleep 注入缝驱动（禁真等 30s）。
package serve

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zb/internal/analyze"
	"zb/internal/httpapi"
	"zb/internal/store"
)

func TestLeadEligible(t *testing.T) {
	cases := []struct {
		port   int
		want   bool
		reason string
	}{
		{0, true, "测试模式=leader（scheduler_test 全走 port=0）"},
		{httpapi.DefaultPort, true, "默认口=leader（端口 OS 互斥保证唯一）"},
		{httpapi.DefaultPort + 1, false, "显式自测口=永不 leader"},
	}
	for _, c := range cases {
		if got := leadEligible(c.port); got != c.want {
			t.Errorf("leadEligible(%d) = %v, want %v（%s）", c.port, got, c.want, c.reason)
		}
	}
}

// TestLeadRetryLoopFailsThenLeads：前 2 次失败第 3 次成功——先睡后试
// （每试必先睡：3 试 3 睡）、onLead 恰好一次且收到成功那次 listener、
// interval 原样透传给睡眠时钟。
func TestLeadRetryLoopFailsThenLeads(t *testing.T) {
	lnReal, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lnReal.Close()
	var tries, sleeps atomic.Int32
	tryListen := func() (net.Listener, error) {
		if tries.Add(1) <= 2 {
			return nil, fmt.Errorf("模拟端口被占（第 %d 次）", tries.Load())
		}
		return lnReal, nil
	}
	sleepFn := func(ctx context.Context, d time.Duration) bool {
		if d != leaderRetryInterval {
			t.Errorf("睡眠间隔应透传 %v，got %v", leaderRetryInterval, d)
		}
		sleeps.Add(1)
		return true
	}
	led := make(chan net.Listener, 1)
	loop := leadRetryLoop{tryListen: tryListen, sleepFn: sleepFn,
		interval: leaderRetryInterval, onLead: func(ln net.Listener) { led <- ln }}
	done := make(chan struct{})
	go loop.run(done)

	select {
	case ln := <-led:
		if ln != lnReal {
			t.Errorf("onLead 应收到成功那次 listener")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("成功后未回调 onLead")
	}
	// 成功即退出：计数终值确定（通道接收与回调间有 happens-before）。
	if got := tries.Load(); got != 3 {
		t.Errorf("尝试次数 = %d, want 3", got)
	}
	if got := sleeps.Load(); got != 3 {
		t.Errorf("睡眠次数 = %d, want 3（每试必先睡）", got)
	}
}

// TestLeadRetryLoopStopsOnDone：done 关闭→睡眠中即醒退出，不再尝试
// bind、onLead 永不触发（EOF 关闭链语义）。
func TestLeadRetryLoopStopsOnDone(t *testing.T) {
	tryListen := func() (net.Listener, error) {
		t.Error("done 后不应再尝试 bind")
		return nil, fmt.Errorf("unreachable")
	}
	sleepFn := func(ctx context.Context, d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second): // 兜底上限：done 必须先到
			return true
		}
	}
	led := make(chan net.Listener, 1)
	loop := leadRetryLoop{tryListen: tryListen, sleepFn: sleepFn,
		interval: leaderRetryInterval, onLead: func(ln net.Listener) { led <- ln }}
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		loop.run(done)
		close(exited)
	}()
	close(done)
	select {
	case <-exited: // 正常退出
	case <-time.After(2 * time.Second):
		t.Fatal("done 关闭后重试循环未退出")
	}
	select {
	case ln := <-led:
		t.Fatalf("done 后不应回调 onLead: %v", ln)
	default:
	}
}

// launchServe 拉起真 serve.Run（自定义端口），stdin 用 pipe（关闭写端=
// EOF 退出），返回错误通道、stdin 写端与端口文件路径。
func launchServe(t *testing.T, port int, sched *Scheduler) (<-chan error, *os.File, string) {
	t.Helper()
	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	sched.DataDir = data
	if sched.Store == nil {
		sched.Store = s
	}
	portFile := filepath.Join(data, "zb.port")
	stdinR, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = stdinR
	t.Cleanup(func() { os.Stdin = oldStdin; s.Close() })
	ch := make(chan error, 1)
	go func() { ch <- Run(s, port, portFile, sched, nil) }()
	return ch, w, portFile
}

// catchupSched 构造「启动即补跑」的 scheduler：Spec=00:00（今天零点必在
// 过去）+空库无今日日报 → Start() 后立即触发 runner。scheduler 是否被
// 启动因此可直接观测（fired 通道），无需等真实定时点。
func catchupSched(s *store.Store, fired chan analyze.Options) *Scheduler {
	return &Scheduler{Spec: "00:00", ZCodeDB: "test-unused",
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			select {
			case fired <- o:
			default:
			}
			return &analyze.Result{}, nil
		}}
}

// midnightGuard 唯一例外=恰好整点午夜瞬时 Spec "00:00" 判定失效，越过
// 再开测（沿用 TestSchedulerCatchupAtStart 手法）。
func midnightGuard(t *testing.T) {
	t.Helper()
	if n := time.Now(); n.Hour() == 0 && n.Minute() == 0 && n.Second() == 0 {
		time.Sleep(1100 * time.Millisecond)
	}
}

// TestServeDefaultPortImmediateLead：默认口首绑成功=立即 leader——
// scheduler 即刻启动（补跑立即触发）、端口文件已写、无重试（恰一次 bind）。
func TestServeDefaultPortImmediateLead(t *testing.T) {
	midnightGuard(t)
	real := bindHTTP
	defer func() { bindHTTP = real }()
	var binds atomic.Int32
	bindHTTP = func(host string, wanted int, pf string) (net.Listener, error) {
		binds.Add(1)
		return real(host, 0, pf) // 默认口成功的替身：临时端口（禁绑 7900）
	}

	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fired := make(chan analyze.Options, 1)
	errC, stdinW, portFile := launchServe(t, httpapi.DefaultPort, catchupSched(s, fired))

	select {
	case <-fired: // 首绑成功即 leader：补跑立即触发
	case <-time.After(10 * time.Second):
		t.Fatal("默认口首绑成功后 scheduler 未启动（10s）")
	}
	if got := binds.Load(); got != 1 {
		t.Errorf("首绑成功不应有重试 bind，binds = %d, want 1", got)
	}
	if b, err := os.ReadFile(portFile); err != nil || !strings.HasPrefix(string(b), "127.0.0.1:") {
		t.Errorf("端口文件未写或内容不符: %q, err=%v", b, err)
	}
	stdinW.Close()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("serve 退出应干净: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未随 stdin EOF 退出")
	}
}

// TestServeDefaultPortRetryTakesOver：首绑失败（默认口被占）→重试第 2 次
// 仍失败→第 3 次成功（真实 httpapi.Start 绑临时端口，端口文件走生产
// 路径）——迟来 leader 接管：成功前 scheduler 未启动，成功后恰好一次
// 启动；重试节奏由注入时钟驱动（禁真等 30s）。
func TestServeDefaultPortRetryTakesOver(t *testing.T) {
	midnightGuard(t)
	realBind, realSleep := bindHTTP, retrySleep
	defer func() { bindHTTP, retrySleep = realBind, realSleep }()
	var binds, sleeps atomic.Int32
	bindHTTP = func(host string, wanted int, pf string) (net.Listener, error) {
		switch binds.Add(1) {
		case 1, 2: // 首绑+第 1 次重试=模拟被占
			return nil, fmt.Errorf("监听 127.0.0.1:%d 失败（模拟被占）", wanted)
		default: // 第 2 次重试=旧 leader 已死，走真实路径抢临时端口替身
			return realBind(host, 0, pf)
		}
	}
	gate := make(chan struct{}) // 步进时钟：测试放行一次才睡完一次
	retrySleep = func(ctx context.Context, d time.Duration) bool {
		if d != leaderRetryInterval {
			t.Errorf("重试间隔应透传 %v，got %v", leaderRetryInterval, d)
		}
		if sleeps.Add(1) > 5 {
			return false
		}
		select {
		case <-gate:
			return true
		case <-ctx.Done():
			return false
		}
	}

	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fired := make(chan analyze.Options, 2)
	errC, stdinW, portFile := launchServe(t, httpapi.DefaultPort, catchupSched(s, fired))

	// 放行前（gate 未开）：首绑已败、重试在睡——scheduler 绝不能启动。
	time.Sleep(300 * time.Millisecond)
	select {
	case o := <-fired:
		t.Fatalf("抢占成功前 scheduler 不应启动: %+v", o)
	default:
	}
	close(gate) // 放行全部重试：失败→失败→成功→接管

	select {
	case <-fired: // 迟来 leader：接管后补跑立即触发
	case <-time.After(10 * time.Second):
		t.Fatal("抢占成功后 scheduler 未接管（10s）")
	}
	if got := binds.Load(); got != 3 {
		t.Errorf("bind 次数 = %d, want 3（首绑+2 次重试）", got)
	}
	if got := sleeps.Load(); got != 2 {
		t.Errorf("重试睡眠次数 = %d, want 2", got)
	}
	if b, err := os.ReadFile(portFile); err != nil || !strings.HasPrefix(string(b), "127.0.0.1:") {
		t.Errorf("抢占成功后端口文件未写或内容不符: %q, err=%v", b, err)
	}
	// 恰好一次启动：无第二次触发（下次真实触发点在明日 00:00）。
	select {
	case o := <-fired:
		t.Fatalf("scheduler 不应重复启动: %+v", o)
	default:
	}
	stdinW.Close()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("迟来 leader 的 serve 退出应干净: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未随 stdin EOF 退出")
	}
}

// TestServeDefaultPortRetryNeverWinsEOF：默认口永远被占——重试循环不熄
// 火、scheduler 永不启动、端口文件永不写；stdin EOF → 关闭链停掉重试
// 循环后干净退出（Run 返回即重试 goroutine 已 join）。
func TestServeDefaultPortRetryNeverWinsEOF(t *testing.T) {
	midnightGuard(t)
	realBind, realSleep := bindHTTP, retrySleep
	defer func() { bindHTTP, retrySleep = realBind, realSleep }()
	var binds atomic.Int32
	bindHTTP = func(host string, wanted int, pf string) (net.Listener, error) {
		binds.Add(1)
		return nil, fmt.Errorf("监听 127.0.0.1:%d 失败（持续被占）", wanted)
	}
	retrySleep = func(ctx context.Context, d time.Duration) bool {
		select { // 5ms 微睡限频：测试期内多轮重试，EOF 后 ctx 立即唤醒
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Millisecond):
			return true
		}
	}

	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fired := make(chan analyze.Options, 1)
	errC, stdinW, portFile := launchServe(t, httpapi.DefaultPort, catchupSched(s, fired))

	time.Sleep(300 * time.Millisecond) // 足够跑 2+ 轮失败重试
	select {
	case o := <-fired:
		t.Fatalf("永远未抢到端口，scheduler 不应启动: %+v", o)
	default:
	}
	if got := binds.Load(); got < 3 {
		t.Errorf("重试循环应在持续尝试，binds = %d, want ≥3", got)
	}
	if _, err := os.Stat(portFile); !os.IsNotExist(err) {
		t.Errorf("未抢到端口不应写端口文件: stat err=%v", err)
	}
	stdinW.Close()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("MCP-only serve 退出应干净: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("MCP-only serve 未随 stdin EOF 退出（重试循环未停）")
	}
	select {
	case o := <-fired:
		t.Fatalf("退出后不应有迟来触发: %+v", o)
	default:
	}
}

// TestServeExplicitPortOccupiedHardError：显式非默认口被占=硬错返回
// （现行为不变），不重试、不进 MCP 循环。
func TestServeExplicitPortOccupiedHardError(t *testing.T) {
	occ, err := net.Listen("tcp", "127.0.0.1:0") // 占一个临时口（禁 7900）
	if err != nil {
		t.Fatal(err)
	}
	defer occ.Close()
	port := occ.Addr().(*net.TCPAddr).Port

	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	portFile := filepath.Join(data, "zb.port")
	err = Run(s, port, portFile, nil, nil) // 直接调用：硬错路径不达 mcp.Serve，无需 stdin
	if err == nil || !strings.Contains(err.Error(), "HTTP UI 启动失败") {
		t.Fatalf("显式口被占应硬错，got: %v", err)
	}
}

// TestServeExplicitPortNeverSchedules：显式自测口成功绑定=HTTP 正常起，
// 但 scheduler 绝不启动（自测隔离，教训 190）——Spec=00:00+空库若误启动
// 必立即补跑，用「不触发」反证。
func TestServeExplicitPortNeverSchedules(t *testing.T) {
	midnightGuard(t)
	// 找一个空闲临时口（先占后放，Run 内精确绑定）。
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fired := make(chan analyze.Options, 1)
	errC, stdinW, portFile := launchServe(t, port, catchupSched(s, fired))

	// 等 HTTP 真起来（端口文件由真实 httpapi.Start 写出）。
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(portFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("显式口 HTTP 未启动（端口文件未写，5s）")
		}
		time.Sleep(20 * time.Millisecond)
	}
	select { // HTTP 已起而 scheduler 未启动=门控正确
	case o := <-fired:
		t.Fatalf("显式自测口实例不应启动 scheduler: %+v", o)
	case <-time.After(800 * time.Millisecond):
	}
	stdinW.Close()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("serve 退出应干净: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未随 stdin EOF 退出")
	}
	select {
	case o := <-fired:
		t.Fatalf("退出全程 scheduler 不应触发: %+v", o)
	default:
	}
}
