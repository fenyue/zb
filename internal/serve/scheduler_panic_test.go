// scheduler_panic_test.go：调度任务 panic 兜底——任务体 panic 只记日志（任务
// 名+堆栈）不外抛、所在 loop 的后续任务照常执行；goroutine 入口兜底保证
// loop 基础设施 panic 不终结进程（测试进程存活=serve 进程存活）且 stop()
// join 不挂死。零真实环境。
package serve

import (
	"bytes"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zb/internal/analyze"
)

// syncBuf 是并发安全的日志缓冲（调度 goroutine 写、测试 goroutine 读）。
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitLogContains 轮询等待日志出现 want（5s 超时失败）。
func waitLogContains(t *testing.T, buf *syncBuf, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("日志 5s 内未出现 %q，实得:\n%s", want, buf.String())
}

// TestSchedulerGuardedRecoversPanic：guarded 直测——panic 不外抛、日志带
// 任务名/panic 值/堆栈；冷却期内同 lane 跳过、其他 lane 不受影响、冷却期满
// 恢复执行、成功后清除冷却。
func TestSchedulerGuardedRecoversPanic(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	var buf bytes.Buffer
	sched := &Scheduler{Now: func() time.Time { return now }, Log: log.New(&buf, "", 0)}
	calls := 0

	sched.guarded("unit", func() { calls++; panic("boom-unit") }) // 无兜底=测试进程整个崩掉
	if calls != 1 {
		t.Fatalf("panic 前任务体应已进入一次，calls=%d", calls)
	}
	for _, must := range []string{"unit", "boom-unit", "guarded"} { // 第三项=堆栈里的兜底帧名
		if !strings.Contains(buf.String(), must) {
			t.Fatalf("panic 日志应含 %q，实得:\n%s", must, buf.String())
		}
	}
	if !sched.cooling("unit") {
		t.Fatal("panic 后该 lane 应进入冷却")
	}
	// 冷却期内：同 lane 跳过（不执行）。
	sched.guarded("unit", func() { calls++ })
	if calls != 1 {
		t.Fatalf("冷却期内同 lane 不应执行，calls=%d", calls)
	}
	// 其他 lane 不受牵连。
	sched.guarded("other", func() { calls++ })
	if calls != 2 {
		t.Fatalf("其他 lane 应照常执行，calls=%d", calls)
	}
	// 冷却期满：恢复执行；成功后冷却清除。
	now = now.Add(panicCooldown + time.Minute)
	sched.guarded("unit", func() { calls++ })
	if calls != 3 || sched.cooling("unit") {
		t.Fatalf("冷却期满应执行并清除冷却，calls=%d cooling=%v", calls, sched.cooling("unit"))
	}
}

// TestSchedulerIncrPanicThenContinues：incr 任务体 panic（注入会炸的
// IncrRunner）→ incrTick 正常返回、游标不置位、日志带堆栈；冷却期满后
// 后续 tick 照常执行任务体（「后续任务继续执行」）。
func TestSchedulerIncrPanicThenContinues(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	dbPath := buildMiniZCodeDB(t)
	insertModelUsage(t, dbPath, "m1", now.Add(-time.Hour).UnixMilli())
	var buf bytes.Buffer
	sched := &Scheduler{
		ZCodeDB: dbPath, DataDir: t.TempDir(),
		Now: func() time.Time { return now },
		Log: log.New(&buf, "", 0),
		IncrRunner: func(o analyze.Options) (*analyze.Result, error) {
			panic("incr boom")
		},
	}
	t.Cleanup(sched.CloseLatency)

	sched.incrTick() // 无兜底=测试进程整个崩掉
	out := buf.String()
	for _, must := range []string{"incr boom", "incrRun"} { // 第二项=堆栈里的任务体帧名
		if !strings.Contains(out, must) {
			t.Fatalf("panic 日志应含 %q，实得:\n%s", must, out)
		}
	}
	if sched.lastMaxStarted != 0 {
		t.Fatalf("任务体 panic 时游标不应置位，lastMaxStarted=%d", sched.lastMaxStarted)
	}
	if sched.latStore != nil {
		t.Fatal("任务体在 analyze 处 panic 时不应打开耗时明细库")
	}
	// 冷却期内：换成正常 Runner 也不执行（防确定性 panic 逐 tick 刷屏）。
	fired := 0
	sched.IncrRunner = func(o analyze.Options) (*analyze.Result, error) {
		fired++
		return &analyze.Result{}, nil
	}
	sched.incrTick()
	if fired != 0 {
		t.Fatalf("冷却期内不应执行任务体，fired=%d", fired)
	}
	// 冷却期满：下一 tick 照常执行（游标推进、后续无变化不重跑）。
	now = now.Add(panicCooldown + time.Minute)
	sched.incrTick()
	if fired != 1 {
		t.Fatalf("冷却期满后后续 tick 应执行任务体，fired=%d", fired)
	}
	sched.incrTick()
	if fired != 1 {
		t.Fatalf("无新请求不应重跑，fired=%d", fired)
	}
}

// TestSchedulerAnalyzePanicThenContinues：每日 analyze 任务体（runOnce）
// panic → 不外抛、有日志；冷却期满后下一次 runOnce 照常执行。
func TestSchedulerAnalyzePanicThenContinues(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.Local)
	var buf bytes.Buffer
	sched := &Scheduler{
		Now: func() time.Time { return now },
		Log: log.New(&buf, "", 0),
		Runner: func(o analyze.Options) (*analyze.Result, error) {
			panic("analyze boom")
		},
	}
	sched.runOnce(now) // 无兜底=测试进程整个崩掉
	if out := buf.String(); !strings.Contains(out, "analyze boom") || !strings.Contains(out, "runAnalyze") {
		t.Fatalf("panic 日志应含 panic 值与任务体堆栈帧，实得:\n%s", out)
	}
	fired := 0
	sched.Runner = func(o analyze.Options) (*analyze.Result, error) {
		fired++
		return &analyze.Result{}, nil
	}
	sched.runOnce(now) // 冷却期内：跳过
	if fired != 0 {
		t.Fatalf("冷却期内不应执行，fired=%d", fired)
	}
	now = now.Add(panicCooldown + time.Minute)
	sched.runOnce(now)
	if fired != 1 {
		t.Fatalf("冷却期满后下一次 runOnce 应照常执行，fired=%d", fired)
	}
}

// TestSchedulerLaneGoroutinePanicNet：goroutine 入口兜底——loop 基础设施
// 自身 panic（注入首调即炸的时钟，发生在任务体 guarded 之外）→ 进程不
// 退出、stop() join 不挂死、日志带 lane 名与堆栈；调度器对象其余部分仍
// 可用。
func TestSchedulerLaneGoroutinePanicNet(t *testing.T) {
	var buf syncBuf
	var clockCalls atomic.Int32
	sched := &Scheduler{
		Spec: "00:00",
		Now: func() time.Time {
			if clockCalls.Add(1) == 1 {
				panic("clock boom")
			}
			return time.Now()
		},
		Runner: func(o analyze.Options) (*analyze.Result, error) { return &analyze.Result{}, nil },
		Log:    log.New(&buf, "", 0),
	}
	stop := sched.Start()
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("goroutine panic 兜底后 stop() 应能 join 返回")
	}
	waitLogContains(t, &buf, "clock boom")
	for _, must := range []string{"analyze", "goroutine"} {
		if out := buf.String(); !strings.Contains(out, must) {
			t.Fatalf("兜底日志应含 lane 名/堆栈 %q，实得:\n%s", must, out)
		}
	}
	// 该 lane 已停止，但调度器对象仍可用：任务体照常执行。
	fired := 0
	sched.Runner = func(o analyze.Options) (*analyze.Result, error) {
		fired++
		return &analyze.Result{}, nil
	}
	sched.runOnce(time.Now())
	if fired != 1 {
		t.Fatalf("lane 停止后调度器任务体应仍可用，fired=%d", fired)
	}
}
