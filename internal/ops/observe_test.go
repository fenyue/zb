// observe_test.go：observe 任务（提案 #5，第三类 ops 任务）测试——
// helper-process 模式：测试二进制自身当子进程（Command=[os.Args[0]] 零
// 额外 argv，靠 env 走 TestMain 分支；禁写死 cmd/echo 保跨平台）。
// 覆盖：deadline 未配置 / not-due / due 成功 / 超时 / 非零退出 / 重复
// skip 六态（四态主链 + 两防御态）。零真实环境（t.TempDir 假根）。
package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain：helper 子进程分支。父进程（go test 原进程）不携带
// ZB_TEST_OBSERVE_HELPER，走 m.Run 正常测试；子进程经 t.Setenv 继承该
// env 进入分支，按 MODE 行为后退出——不跑任何测试用例。
func TestMain(m *testing.M) {
	if os.Getenv("ZB_TEST_OBSERVE_HELPER") == "1" {
		switch os.Getenv("ZB_TEST_OBSERVE_MODE") {
		case "sleep": // 超时态：睡到被杀（TimeoutSec=1 先到期）
			time.Sleep(60 * time.Second)
		case "fail": // 非零退出：stderr 留取证文本
			fmt.Fprintln(os.Stderr, "observe helper boom")
			os.Exit(3)
		default: // 成功态：stdout 留取证文本
			fmt.Println("observe helper ok")
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// newObserveRunner 组装 observe 测试环境：假根 + 固定时钟（2026-11-16
// 12:00 本地时区——与缺省触发时刻同刻，判定逻辑与时钟解耦）。
func newObserveRunner(t *testing.T) (*Runner, Dirs, time.Time) {
	t.Helper()
	root := t.TempDir()
	dirs := NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 16, 12, 0, 0, 0, time.Local)
	return &Runner{Dirs: dirs, Now: func() time.Time { return base }}, dirs, base
}

// saveObserveConfig 落盘 observe 专用配置（定时路径 enabled=true；
// RepoDir 显式假根防 DetectRepoDir 盘扫命中真实 repo——零真实环境红线）。
func saveObserveConfig(t *testing.T, dirs Dirs, oc ObserveConfig) {
	t.Helper()
	if err := SaveConfig(dirs, Config{
		Tasks:   []TaskConfig{{Name: TaskObserve, Enabled: true, Time: "12:00"}},
		Observe: oc,
		RepoDir: t.TempDir(),
	}); err != nil {
		t.Fatal(err)
	}
}

// observeReportPath 返回当日报告路径。
func observeReportPath(dirs Dirs, base time.Time) string {
	return filepath.Join(dirs.Reports, TaskObserve+"-"+base.Format("2006-01-02")+".json")
}

// readObserveReport 读回报告 JSON。
func readObserveReport(t *testing.T, path string) ObserveReport {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("报告未产出 %s: %v", path, err)
	}
	var rep ObserveReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatalf("报告非法 JSON: %v", err)
	}
	return rep
}

// TestRunObserveUnconfigured：deadline 空=skip（不产报告）；deadline 到
// 但 Command 空=failed（fail-closed：绝不空跑 exec）。
func TestRunObserveUnconfigured(t *testing.T) {
	r, dirs, base := newObserveRunner(t)
	saveObserveConfig(t, dirs, ObserveConfig{})
	rec := r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "skip" || !strings.Contains(rec.Note, "未配置 deadline") {
		t.Fatalf("deadline 空应 skip: %+v", rec)
	}
	if _, err := os.Stat(observeReportPath(dirs, base)); !os.IsNotExist(err) {
		t.Fatalf("skip 态不应产报告: %v", err)
	}

	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline: base.AddDate(0, 0, -1).Format("2006-01-02"),
	})
	rec = r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "failed" || !strings.Contains(rec.Note, "command 未配置") {
		t.Fatalf("command 空应 failed: %+v", rec)
	}
	if _, err := os.Stat(observeReportPath(dirs, base)); !os.IsNotExist(err) {
		t.Fatalf("command 空不应产报告: %v", err)
	}
}

// TestRunObserveNotDue：deadline 在未来→skip "not due yet"（不产报告）。
func TestRunObserveNotDue(t *testing.T) {
	r, dirs, base := newObserveRunner(t)
	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline: base.AddDate(0, 0, 1).Format("2006-01-02"),
		Command:  []string{os.Args[0]},
	})
	t.Setenv("ZB_TEST_OBSERVE_HELPER", "1")
	rec := r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "skip" || !strings.Contains(rec.Note, "not due yet") {
		t.Fatalf("未到期应 skip: %+v", rec)
	}
	if _, err := os.Stat(observeReportPath(dirs, base)); !os.IsNotExist(err) {
		t.Fatalf("未到期不应产报告: %v", err)
	}
}

// TestRunObserveDueSuccess：deadline 已到→exec 成功：Run success+报告
// status=ok+stdout 取证+command 回显；紧接着重复触发→skip "already ran"
// （一次性语义：runs 全局查 success，非当日）。
func TestRunObserveDueSuccess(t *testing.T) {
	r, dirs, base := newObserveRunner(t)
	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline: base.AddDate(0, 0, -1).Format("2006-01-02"),
		Command:  []string{os.Args[0]},
	})
	t.Setenv("ZB_TEST_OBSERVE_HELPER", "1")
	t.Setenv("ZB_TEST_OBSERVE_MODE", "ok")

	rec := r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "success" {
		t.Fatalf("到期应 success: %+v", rec)
	}
	rep := readObserveReport(t, observeReportPath(dirs, base))
	if rep.Status != "ok" || rep.ExitCode != 0 {
		t.Fatalf("报告应为 ok/0: %+v", rep)
	}
	if !strings.Contains(rep.StdoutTail, "observe helper ok") {
		t.Fatalf("stdout 取证缺失: %q", rep.StdoutTail)
	}
	if len(rep.Command) != 1 || rep.Command[0] != os.Args[0] {
		t.Fatalf("command 回显不符: %v", rep.Command)
	}
	if rep.DurationMS < 0 {
		t.Fatalf("duration 异常: %d", rep.DurationMS)
	}

	// 重复触发：runs 已有 observe success → skip（隔日再跑也 skip——
	// 一次性语义，验证的是全局查而非当日查）。
	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline: base.AddDate(0, 0, -2).Format("2006-01-02"),
		Command:  []string{os.Args[0]},
	})
	rec = r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "skip" || !strings.Contains(rec.Note, "already ran") {
		t.Fatalf("已跑过应 skip: %+v", rec)
	}
}

// TestRunObserveTimeout：TimeoutSec=1 + helper sleep 60s → timeout：
// Run timeout+报告 status=timeout（1s 杀进程，测试不拖时长）。
func TestRunObserveTimeout(t *testing.T) {
	r, dirs, base := newObserveRunner(t)
	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline:   base.AddDate(0, 0, -1).Format("2006-01-02"),
		Command:    []string{os.Args[0]},
		TimeoutSec: 1,
	})
	t.Setenv("ZB_TEST_OBSERVE_HELPER", "1")
	t.Setenv("ZB_TEST_OBSERVE_MODE", "sleep")

	rec := r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "timeout" {
		t.Fatalf("超时应 timeout: %+v", rec)
	}
	rep := readObserveReport(t, observeReportPath(dirs, base))
	if rep.Status != "timeout" || rep.Error == "" {
		t.Fatalf("报告应为 timeout+说明: %+v", rep)
	}
}

// TestRunObserveNonZeroExit：helper 退出码 3 → failed+报告 fail+stderr
// 取证（非零退出≠超时，两类失败分流）。
func TestRunObserveNonZeroExit(t *testing.T) {
	r, dirs, base := newObserveRunner(t)
	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline: base.AddDate(0, 0, -1).Format("2006-01-02"),
		Command:  []string{os.Args[0]},
	})
	t.Setenv("ZB_TEST_OBSERVE_HELPER", "1")
	t.Setenv("ZB_TEST_OBSERVE_MODE", "fail")

	rec := r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "failed" || !strings.Contains(rec.Note, "退出码 3") {
		t.Fatalf("非零退出应 failed: %+v", rec)
	}
	rep := readObserveReport(t, observeReportPath(dirs, base))
	if rep.Status != "fail" || rep.ExitCode != 3 {
		t.Fatalf("报告应为 fail/3: %+v", rep)
	}
	if !strings.Contains(rep.StderrTail, "observe helper boom") {
		t.Fatalf("stderr 取证缺失: %q", rep.StderrTail)
	}
}

// TestObserveDefaultOff：defaultTasks 不含 observe（默认关——配置文件
// 不存在路径 cfg.Tasks 无 observe 行，scheduler 到点不触发）。
func TestObserveDefaultOff(t *testing.T) {
	for _, tc := range defaultTasks() {
		if tc.Name == TaskObserve {
			t.Fatalf("observe 不应进 defaultTasks: %+v", tc)
		}
	}
	// knownTask/taskOrder 注册（手写 config 的 observe 行合法存活）。
	if !knownTask(TaskObserve) {
		t.Fatal("observe 应为 knownTask")
	}
	cfg := Config{Tasks: []TaskConfig{{Name: TaskObserve, Enabled: true}}}
	cfg.Normalize()
	if cfg.Task(TaskObserve) == nil || !cfg.Task(TaskObserve).Enabled {
		t.Fatalf("Normalize 应保留手写 observe 行: %+v", cfg.Tasks)
	}
	if cfg.Task(TaskObserve).Time != DefaultTimeObserve {
		t.Fatalf("observe 缺省时刻应回落 %s: %+v", DefaultTimeObserve, cfg.Task(TaskObserve))
	}
}

// TestRunObserveBadDeadline：deadline 非法格式（"2026/11/20"）→ failed
// 记 runs（字典序比较下 '/'>'-' 恒判 not-due 的静默失效回归——错误必须
// 可见，不 panic 不静默跳过）。
func TestRunObserveBadDeadline(t *testing.T) {
	r, dirs, base := newObserveRunner(t)
	saveObserveConfig(t, dirs, ObserveConfig{
		Deadline: "2026/11/20",
		Command:  []string{os.Args[0]},
	})
	t.Setenv("ZB_TEST_OBSERVE_HELPER", "1")
	rec := r.Run(context.Background(), TaskObserve, false)
	if rec.Status != "failed" || !strings.Contains(rec.Note, "deadline 格式非法") {
		t.Fatalf("非法 deadline 格式应 failed: %+v", rec)
	}
	runs, err := ListRuns(dirs)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rr := range runs {
		if runTaskOf(rr.Task) == TaskObserve && strings.Contains(rr.Note, "deadline 格式非法: 2026/11/20") {
			found = true
		}
	}
	if !found {
		t.Fatalf("runs 应含 deadline 非法记录: %+v", runs)
	}
	if _, err := os.Stat(observeReportPath(dirs, base)); !os.IsNotExist(err) {
		t.Fatalf("非法 deadline 不应产报告: %v", err)
	}
}
