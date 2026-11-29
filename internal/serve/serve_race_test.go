// serve_race_test.go：tester 对抗补充（2026-09-14 复验）——锁定迟来 bind 与
// 关闭链的竞态收敛不变量：EOF 关闭链已置 closing 并 close(retryDone) 后，
// 重试循环才"醒来"且 bind 成功——此时 startHTTP 的 closing 门槛必须丢弃该
// listener（立即关闭、不启动 HTTP/scheduler、不打印成功误导），serve 干净退出。
//
// 确定性论证（非定时碰运气）：retrySleep 注入缝等待 ctx.Done 才返回 true——
// ctx 只在 close(retryDone) 后被内部 goroutine cancel，而 close(retryDone)
// 严格晚于 closing=true（同段顺序代码），故 sleep 返回 true 时 closing 必已
// 置位（happens-before 成立）；这精确复现生产 sleepCtx 的 select 双就绪
// 竞态分支中「计时器先赢」的那一支（timer 与 ctx 同时就绪时 Go select 任选，
// 该窗口真实可达）。
package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zb/internal/analyze"
	"zb/internal/httpapi"
)

func TestServeLateBindDuringCloseDiscarded(t *testing.T) {
	midnightGuard(t)
	realBind, realSleep := bindHTTP, retrySleep
	defer func() { bindHTTP, retrySleep = realBind, realSleep }()

	var binds atomic.Int32
	var lnMu sync.Mutex
	var lateLn net.Listener
	bindHTTP = func(host string, wanted int, pf string) (net.Listener, error) {
		if binds.Add(1) == 1 { // 首绑=模拟默认口被占，进 MCP-only 重试路径
			return nil, fmt.Errorf("监听 127.0.0.1:%d 失败（模拟被占）", wanted)
		}
		ln, err := realBind(host, 0, pf) // 重试=真实临时端口（禁绑 7900）
		if err == nil {
			lnMu.Lock()
			lateLn = ln
			lnMu.Unlock()
		}
		return ln, err
	}
	retrySleep = func(ctx context.Context, d time.Duration) bool {
		<-ctx.Done() // 关闭链 close(retryDone) 之后才醒：closing 必已置位
		return true  // 模拟「计时器先赢」竞态分支：醒来并继续尝试 bind
	}

	fired := make(chan analyze.Options, 1)
	errC, stdinW, _ := launchServe(t, httpapi.DefaultPort, catchupSched(nil, fired))

	time.Sleep(300 * time.Millisecond) // 首绑已败、重试在睡：scheduler 未启动
	select {
	case o := <-fired:
		t.Fatalf("抢占前 scheduler 不应启动: %+v", o)
	default:
	}
	stdinW.Close() // EOF：关闭链 closing=true → close(retryDone) → 假睡眠醒来

	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("竞态窗口 serve 退出应干净: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未退出（重试循环未 join 或 discard 卡死）")
	}
	if got := binds.Load(); got != 2 {
		t.Errorf("bind 次数 = %d, want 2（首绑失败+迟来成功一次）", got)
	}
	lnMu.Lock()
	ln := lateLn
	lnMu.Unlock()
	if ln == nil {
		t.Fatal("迟来 bind 未发生（用例失效）")
	}
	if tl, ok := ln.(*net.TCPListener); ok {
		tl.SetDeadline(time.Now().Add(time.Second)) // 防门槛失效时挂死：超时即红
	}
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("迟来 listener 应被 closing 门槛丢弃（立即关闭），Accept err=%v", err)
	}
	select {
	case o := <-fired:
		t.Fatalf("关闭后迟来回调不得启动 scheduler: %+v", o)
	default:
	}
}
