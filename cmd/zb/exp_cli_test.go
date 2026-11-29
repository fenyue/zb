package main

// zb exp 命令级测试（端到端）：临时 git 仓库 + 临时数据根，走真实 flag 解析
// 与 ledger 写路径。覆盖计划验收 4/5/6/7 与状态机/超时/漂移拒绝。

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// expTestGit 在临时仓库执行 git（失败即 Fatal）。
func expTestGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// expNewRepo 临时 git 仓库：局部 user.name/email，初始提交 work.txt。
func expNewRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不在 PATH，跳过端到端")
	}
	repo := t.TempDir()
	expTestGit(t, repo, "init", "-q")
	expTestGit(t, repo, "config", "user.email", "exp-test@example.com")
	expTestGit(t, repo, "config", "user.name", "exp-test")
	expTestGit(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expTestGit(t, repo, "add", "-A")
	expTestGit(t, repo, "commit", "-q", "-m", "init")
	return repo
}

// expBenchCmd 跨平台 benchmark：打印 METRIC 行并改写 work.txt（模拟改动）。
func expBenchCmd(value int) string {
	return fmt.Sprintf("echo METRIC latency=%d && echo %d > work.txt", value, value)
}

// expFileText 读取文件并去空白（断言工作树恢复用）。
func expFileText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return strings.TrimSpace(string(b))
}

// TestExpCLIEndToEnd 计划验收 4/5/6/7 主链：init→run×2→keep→run→discard→
// 假 keep 拒绝→status --json→export→reset。
func TestExpCLIEndToEnd(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--data", data, "--dir", repo}
	run := func(rcWant int, args ...string) string {
		t.Helper()
		code := 0
		out := captureStdout(t, func() { code = cmdExp(append(args, base...)) })
		if code != rcWant {
			t.Fatalf("zb exp %v rc=%d want %d\nout=%s", args, code, rcWant, out)
		}
		return out
	}

	// init：无 metric 应 exit 2；正常 init 记录会话。
	{
		code := 0
		captureStderr(t, func() { code = cmdExp(append([]string{"init", "bad"}, base...)) })
		if code != 2 {
			t.Fatalf("init 缺 --metric 应 exit 2，得 %d", code)
		}
	}
	out := run(0, "init", "latency-loop", "--metric", "latency", "--unit", "ms")
	if !strings.Contains(out, "latency-loop") || !strings.Contains(out, "latency") {
		t.Fatalf("init 输出缺会话/指标: %s", out)
	}

	// run 100 → run 90（后者取代前者 pending；baseline=100）。第二次 run 时
	// 工作树已被 benchmark 改脏（work.txt=100），须 --allow-dirty。
	run(0, "run", "--cmd", expBenchCmd(100))
	run(0, "run", "--cmd", expBenchCmd(90), "--allow-dirty")

	// log keep：提交 experiment: 前缀；best=90。
	out = run(0, "log", "--status", "keep", "--desc", "copy 减半",
		"--asi", `{"hypothesis":"copy 是热点"}`)
	if !strings.Contains(out, "experiment:") {
		t.Fatalf("keep 输出缺提交信息: %s", out)
	}
	subject := strings.TrimSpace(expTestGit(t, repo, "log", "-1", "--format=%s"))
	if !strings.Contains(subject, "experiment:") {
		t.Fatalf("git log -1 缺 experiment: 前缀: %q", subject)
	}
	if got := expFileText(t, filepath.Join(repo, "work.txt")); got != "90" {
		t.Fatalf("keep 后 work.txt 应为 90: %q", got)
	}
	commits := strings.TrimSpace(expTestGit(t, repo, "rev-list", "--count", "HEAD"))

	// run 95 → log discard：工作树恢复 90 且无新提交。
	run(0, "run", "--cmd", expBenchCmd(95))
	if got := expFileText(t, filepath.Join(repo, "work.txt")); got != "95" {
		t.Fatalf("run 后 work.txt 应为 95: %q", got)
	}
	run(0, "log", "--status", "discard", "--desc", "95 变慢")
	if got := expFileText(t, filepath.Join(repo, "work.txt")); got != "90" {
		t.Fatalf("discard 应恢复 tracked 文件到 90: %q", got)
	}
	if after := strings.TrimSpace(expTestGit(t, repo, "rev-list", "--count", "HEAD")); after != commits {
		t.Fatalf("discard 不应产生提交: %s → %s", commits, after)
	}

	// 状态机：无 pending 再 log 应 exit 2。
	{
		code := 0
		errOut := captureStderr(t, func() { code = cmdExp(append([]string{"log", "--status", "discard"}, base...)) })
		if code != 2 || !strings.Contains(errOut, "无待定 run") {
			t.Fatalf("无 pending 时 log 应 exit 2 且提示无待定 run: rc=%d stderr=%s", code, errOut)
		}
	}

	// P0（2026-11-28）：run 已有实测 95 时 --metric 不可覆写（用不同的 90
	// 也一样拒绝）→ exit 2；非有限值（-Inf/NaN）任何 run 都拒绝 → exit 2。
	run(0, "run", "--cmd", expBenchCmd(95))
	{
		code := 0
		errOut := captureStderr(t, func() {
			code = cmdExp(append([]string{"log", "--status", "keep", "--desc", "覆写实测值",
				"--metric", "90"}, base...))
		})
		if code != 2 || !strings.Contains(errOut, "已有实测指标") {
			t.Fatalf("实测指标不可被 --metric 覆写（rc=%d stderr=%s）", code, errOut)
		}
	}
	{
		code := 0
		errOut := captureStderr(t, func() {
			code = cmdExp(append([]string{"log", "--status", "keep", "--desc", "Inf",
				"--metric", "-Inf"}, base...))
		})
		if code != 2 || !strings.Contains(errOut, "非有限值") {
			t.Fatalf("--metric -Inf 应 exit 2（rc=%d stderr=%s）", code, errOut)
		}
	}
	{
		code := 0
		errOut := captureStderr(t, func() {
			code = cmdExp(append([]string{"log", "--status", "keep", "--desc", "NaN",
				"--metric", "NaN"}, base...))
		})
		if code != 2 || !strings.Contains(errOut, "非有限值") {
			t.Fatalf("--metric NaN 应 exit 2（rc=%d stderr=%s）", code, errOut)
		}
	}
	// 假 keep：run 无 METRIC 行（主指标为空）时 --metric 95 补录 → 假 keep
	// exit 2，stderr 含 baseline/best/本次值。
	run(0, "run", "--cmd", "echo no-metric-line", "--allow-dirty")
	{
		code := 0
		errOut := captureStderr(t, func() {
			code = cmdExp(append([]string{"log", "--status", "keep", "--desc", "想硬 keep",
				"--metric", "95"}, base...))
		})
		if code != 2 {
			t.Fatalf("假 keep 应 exit 2，得 %d（stderr=%s）", code, errOut)
		}
		for _, want := range []string{"baseline=100", "best=90", "95"} {
			if !strings.Contains(errOut, want) {
				t.Fatalf("假 keep stderr 缺 %q: %s", want, errOut)
			}
		}
	}
	// 清理 pending（discard）供后续状态统计。
	run(0, "log", "--status", "discard", "--desc", "收尾")

	// status --json：合法 JSON 且含 session/baseline/best/runs。
	statusOut := run(0, "status", "--json")
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(statusOut), &parsed); err != nil {
		t.Fatalf("status --json 非法 JSON: %v\n%s", err, statusOut)
	}
	for _, key := range []string{"session", "baseline", "best", "runs"} {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("status JSON 缺键 %q: %s", key, statusOut)
		}
	}
	var best, baseline float64
	if err := json.Unmarshal(parsed["best"], &best); err != nil || best != 90 {
		t.Fatalf("best 应为 90: %v (%s)", err, parsed["best"])
	}
	if err := json.Unmarshal(parsed["baseline"], &baseline); err != nil || baseline != 100 {
		t.Fatalf("baseline 应为 100: %v (%s)", err, parsed["baseline"])
	}
	var runs []map[string]any
	if err := json.Unmarshal(parsed["runs"], &runs); err != nil || len(runs) == 0 {
		t.Fatalf("runs 应非空: %v\n%s", err, parsed["runs"])
	}

	// export：文件存在且含会话名与指标名。
	htmlPath := filepath.Join(t.TempDir(), "exp.html")
	run(0, "export", "--out", htmlPath)
	page, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatalf("export 文件缺失: %v", err)
	}
	for _, want := range []string{"latency-loop", "latency"} {
		if !strings.Contains(string(page), want) {
			t.Fatalf("export HTML 缺 %q", want)
		}
	}
	if strings.Contains(string(page), "<script") {
		t.Fatal("export 不应依赖 JS")
	}
	if strings.Contains(string(page), "NaN") || strings.Contains(string(page), "+Inf") {
		t.Fatal("export 不应出现 NaN/Inf（非有限指标必须已在写入前拒绝）")
	}

	// reset --yes：会话与 runs 删除。
	run(0, "reset", "--yes")
	statusOut = run(0, "status", "--json")
	if err := json.Unmarshal([]byte(statusOut), &parsed); err != nil {
		t.Fatalf("reset 后 status JSON 非法: %v", err)
	}
	if string(parsed["session"]) != "null" || string(parsed["runs"]) != "[]" {
		t.Fatalf("reset 后会话应消失: session=%s runs=%s", parsed["session"], parsed["runs"])
	}
}

// TestExpCLIRunTimeout 超时杀进程树：run --timeout 1 对 10s 命令应快速失败
// （exit 1，全程 <8s），且 run 记为 pending 可 log crash。
func TestExpCLIRunTimeout(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--data", data, "--dir", repo}
	cmdExp(append([]string{"init", "timeout-loop", "--metric", "latency"}, base...))

	longCmd := "sleep 10"
	if runtime.GOOS == "windows" {
		longCmd = "ping -n 10 127.0.0.1"
	}
	start := time.Now()
	code := 0
	captureStdout(t, func() {
		code = cmdExp(append([]string{"run", "--cmd", longCmd, "--timeout", "1"}, base...))
	})
	elapsed := time.Since(start)
	if code != 1 {
		t.Fatalf("超时 run 应 exit 1（全部失败），得 %d", code)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("超时 1s 的命令耗时 %v，进程树未被及时杀死", elapsed)
	}
	// 记了 pending 才能 crash 定案。
	code = 0
	captureStdout(t, func() {
		code = cmdExp(append([]string{"log", "--status", "crash", "--desc", "超时"}, base...))
	})
	if code != 0 {
		t.Fatalf("超时后 log crash 应成功，得 %d", code)
	}
}

// TestExpCLIDriftRefusesKeep 冻结指纹变更 → run 输出 benchmark_drift: true，
// keep 被拒 exit 2。
func TestExpCLIDriftRefusesKeep(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--data", data, "--dir", repo}
	autoDir := filepath.Join(repo, ".auto")
	if err := os.MkdirAll(autoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	measure := filepath.Join(autoDir, "measure.sh")
	if err := os.WriteFile(measure, []byte("#!/bin/sh\necho METRIC latency=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code := 0
	captureStdout(t, func() {
		code = cmdExp(append([]string{"init", "drift-loop", "--metric", "latency"}, base...))
	})
	if code != 0 {
		t.Fatalf("init rc=%d", code)
	}
	// 变更冻结脚本后再跑（.auto/ 未跟踪=工作树脏，须 --allow-dirty）。
	if err := os.WriteFile(measure, []byte("#!/bin/sh\necho METRIC latency=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		code = cmdExp(append([]string{"run", "--cmd", expBenchCmd(100), "--allow-dirty"}, base...))
	})
	if code != 0 || !strings.Contains(out, "benchmark_drift: true") {
		t.Fatalf("drift 应输出 benchmark_drift: true（rc=%d）: %s", code, out)
	}
	errOut := captureStderr(t, func() {
		code = cmdExp(append([]string{"log", "--status", "keep", "--desc", "漂移 keep"}, base...))
	})
	if code != 2 || !strings.Contains(errOut, "冻结指纹") {
		t.Fatalf("drift 后 keep 应 exit 2 并提示冻结指纹: rc=%d stderr=%s", code, errOut)
	}
}

// TestExpParseMetricsAndMedian 指标解析契约（同名取最后/CRLF/科学计数）+
// 中位数偶数取两中平均。
func TestExpParseMetricsAndMedian(t *testing.T) {
	m, err := expParseMetrics("noise\nMETRIC latency=100\nMETRIC latency=90\r\nMETRIC mem=1.5e3\n", "METRIC x=-2.5\n")
	if err != nil {
		t.Fatal(err)
	}
	if m["latency"] != 90 || m["mem"] != 1500 || m["x"] != -2.5 {
		t.Fatalf("解析失配: %+v", m)
	}
	if _, err := expParseMetrics("METRIC bad\nMETRIC y=abc\n"); err != nil {
		t.Fatalf("非法行应忽略而非报错: %v", err)
	}
	// P0：数值溢出为 ±Inf 必须拒绝（ParseFloat 返回 ErrRange+Inf）。
	if _, err := expParseMetrics("METRIC x=1e999\n"); err == nil {
		t.Fatal("METRIC x=1e999 应拒绝（非有限值）")
	}
	if got := expMedian([]float64{3, 1, 2}); got != 2 {
		t.Fatalf("奇数中位数应为 2: %v", got)
	}
	if got := expMedian([]float64{4, 1, 3, 2}); got != 2.5 {
		t.Fatalf("偶数中位数应为 2.5: %v", got)
	}
}

// TestExpCLIDirtyWorktree P1-3：run 前脏树拒绝（tracked 与 untracked 均算），
// --allow-dirty 放行并把 dirty_worktree=1 记入 metrics_json。
func TestExpCLIDirtyWorktree(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--data", data, "--dir", repo}
	if code := cmdExp(append([]string{"init", "dirty-loop", "--metric", "latency"}, base...)); code != 0 {
		t.Fatalf("init rc=%d", code)
	}
	// untracked 文件也算脏（git status --porcelain 有输出即拒）。
	untracked := filepath.Join(repo, "scratch.txt")
	if err := os.WriteFile(untracked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	code := 0
	errOut := captureStderr(t, func() {
		code = cmdExp(append([]string{"run", "--cmd", expBenchCmd(100)}, base...))
	})
	if code != 2 || !strings.Contains(errOut, "--allow-dirty") || !strings.Contains(errOut, "scratch.txt") {
		t.Fatalf("untracked 脏树应 exit 2 并提示 --allow-dirty（rc=%d stderr=%s）", code, errOut)
	}
	if err := os.Remove(untracked); err != nil {
		t.Fatal(err)
	}
	// tracked 修改同样拒绝。
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	errOut = captureStderr(t, func() {
		code = cmdExp(append([]string{"run", "--cmd", expBenchCmd(100)}, base...))
	})
	if code != 2 || !strings.Contains(errOut, "未提交改动") {
		t.Fatalf("tracked 脏树应 exit 2（rc=%d stderr=%s）", code, errOut)
	}
	// --allow-dirty 放行 + 落库标记。
	out := captureStdout(t, func() {
		code = cmdExp(append([]string{"run", "--cmd", expBenchCmd(100), "--allow-dirty", "--json"}, base...))
	})
	if code != 0 {
		t.Fatalf("--allow-dirty 应放行，得 rc=%d（out=%s）", code, out)
	}
	var rep struct {
		Metrics map[string]float64 `json:"metrics"`
		Metric  *float64           `json:"metric"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("run --json 非法: %v\n%s", err, out)
	}
	if rep.Metrics["dirty_worktree"] != 1 {
		t.Fatalf("--allow-dirty 应落库标记 dirty_worktree=1: %+v", rep.Metrics)
	}
	if rep.Metric == nil || *rep.Metric != 100 {
		t.Fatalf("主指标应仍为 100: %v", rep.Metric)
	}
	// status --json 的 metrics_json 里可见标记。
	statusOut := captureStdout(t, func() {
		code = cmdExp(append([]string{"status", "--json"}, base...))
	})
	if code != 0 || !strings.Contains(statusOut, "dirty_worktree") {
		t.Fatalf("status --json 应透出 dirty_worktree 标记（rc=%d）: %s", code, statusOut)
	}
	// 清理 pending。
	captureStdout(t, func() {
		code = cmdExp(append([]string{"log", "--status", "discard", "--desc", "收尾"}, base...))
	})
	if code != 0 {
		t.Fatalf("discard rc=%d", code)
	}
}

// TestExpCLICommitFailureResetsIndex P1-3：keep 的 commit 失败后 git reset
// 撤销本次暂存（工作树改动保留），exit 2。
func TestExpCLICommitFailureResetsIndex(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--data", data, "--dir", repo}
	if code := cmdExp(append([]string{"init", "commit-fail", "--metric", "latency"}, base...)); code != 0 {
		t.Fatalf("init rc=%d", code)
	}
	// run 100 定 baseline，run 50 优于 baseline（keep 能过假 keep 校验，才
	// 会走到 commit 副作用）；第二次 run 时工作树已被 benchmark 改脏。
	if code := cmdExp(append([]string{"run", "--cmd", expBenchCmd(100)}, base...)); code != 0 {
		t.Fatalf("run#1 rc=%d", code)
	}
	if code := cmdExp(append([]string{"run", "--cmd", expBenchCmd(50), "--allow-dirty"}, base...)); code != 0 {
		t.Fatalf("run#2 rc=%d", code)
	}
	// failing pre-commit hook：commit 必然失败。
	hook := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code := 0
	errOut := captureStderr(t, func() {
		code = cmdExp(append([]string{"log", "--status", "keep", "--desc", "提交失败"}, base...))
	})
	if code != 2 {
		t.Fatalf("commit 失败应 exit 2，得 %d（stderr=%s）", code, errOut)
	}
	if !strings.Contains(errOut, "git reset") {
		t.Fatalf("commit 失败 stderr 应说明已 git reset: %s", errOut)
	}
	// 暂存区已清空（本次 add 被撤销）。
	if staged := strings.TrimSpace(expTestGit(t, repo, "diff", "--cached", "--name-only")); staged != "" {
		t.Fatalf("commit 失败后暂存区应被 reset，实有: %q", staged)
	}
	// 工作树改动保留（未被 reset --hard 抹掉）。
	if got := expFileText(t, filepath.Join(repo, "work.txt")); got != "50" {
		t.Fatalf("reset 不应删工作树改动，work.txt=%q", got)
	}
	// 清 pending（discard 会打印将恢复的 tracked 路径）。
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, func() {
		code = cmdExp(append([]string{"log", "--status", "discard", "--desc", "收尾"}, base...))
	})
	if code != 0 {
		t.Fatalf("discard rc=%d", code)
	}
	if !strings.Contains(out, "将恢复以下 tracked 路径") || !strings.Contains(out, "work.txt") {
		t.Fatalf("discard 应打印将恢复的 tracked 路径: %s", out)
	}
	if got := expFileText(t, filepath.Join(repo, "work.txt")); got != "0" {
		t.Fatalf("discard 应恢复 work.txt 到 0: %q", got)
	}
}

// TestExpRunCmdQuoting P1-1（Windows）：--cmd 经 SysProcAttr.CmdLine 直传，
// 双引号嵌套/&&/|/%VAR% 全部可用；python 在 PATH 时验证 METRIC 行解析。
func TestExpRunCmdQuoting(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows cmd.exe 引号面专项")
	}
	dir := t.TempDir()
	cases := []struct {
		name         string
		cmd          string
		wantContains []string
		wantAbsent   []string
	}{
		{"双引号嵌套", `echo "x y" && echo z`, []string{`"x y"`, "z"}, nil},
		{"管道", `echo a | findstr a`, []string{"a"}, nil},
		{"变量展开", `echo %COMSPEC%`, []string{"cmd"}, []string{"%COMSPEC%"}},
		{"&& 串联", `echo a && echo b`, []string{"a", "b"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := expRunShell(dir, tc.cmd, 60*time.Second)
			if r.StartErr != nil || r.TimedOut || r.ExitCode != 0 {
				t.Fatalf("cmd=%q 执行失败: rc=%d timeout=%v err=%v stderr=%s",
					tc.cmd, r.ExitCode, r.TimedOut, r.StartErr, r.Stderr)
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(r.Stdout, want) {
					t.Fatalf("cmd=%q stdout 缺 %q: %q", tc.cmd, want, r.Stdout)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(r.Stdout, absent) {
					t.Fatalf("cmd=%q stdout 不应含 %q: %q", tc.cmd, absent, r.Stdout)
				}
			}
		})
	}
	// python 可用时：带引号的 -c 载荷 + METRIC 解析（验收 5 的真实形态）。
	if _, err := exec.LookPath("python"); err != nil {
		t.Log("python 不在 PATH，跳过 METRIC 引号例")
		return
	}
	r := expRunShell(dir, `python -c "print('METRIC latency=7')"`, 60*time.Second)
	if r.StartErr != nil || r.TimedOut || r.ExitCode != 0 {
		t.Fatalf("python -c 执行失败: rc=%d err=%v stderr=%s", r.ExitCode, r.StartErr, r.Stderr)
	}
	m, err := expParseMetrics(r.Stdout, r.Stderr)
	if err != nil || m["latency"] != 7 {
		t.Fatalf("METRIC 解析失配: %v (%q)", err, r.Stdout)
	}
}

// TestExpTailWriter P2：输出缓冲保留末 8MB，超出丢弃头部并置截断标记。
func TestExpTailWriter(t *testing.T) {
	const chunkSize = 1 << 20 // 1MB
	w := &expTailWriter{limit: expTailLimit}
	chunk := make([]byte, chunkSize)
	for i := 0; i < 9; i++ { // 9MB > 8MB
		for j := range chunk {
			chunk[j] = byte('a' + i)
		}
		if n, err := w.Write(chunk); err != nil || n != chunkSize {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	if !w.truncated {
		t.Fatal("9MB 写入应置截断标记")
	}
	got := w.String()
	if len(got) != expTailLimit {
		t.Fatalf("应保留末 %d 字节，实得 %d", expTailLimit, len(got))
	}
	// 尾部恒为最后一块；头部只剩第 2 块起（第 1 块被丢弃）。
	if got[0] != 'b' || got[len(got)-1] != 'i' {
		t.Fatalf("截断后内容应为第 2~9 块: first=%q last=%q", got[0], got[len(got)-1])
	}
	if got[len(got)-chunkSize] != 'i' {
		t.Fatalf("末 1MB 应来自第 9 块")
	}
	// 未超限：内容原样、不置标记。
	w2 := &expTailWriter{limit: expTailLimit}
	if _, err := w2.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if w2.truncated || w2.String() != "abc" {
		t.Fatalf("小输出不应截断: truncated=%v %q", w2.truncated, w2.String())
	}
	// 一次写入超过 limit：只保尾部。
	w3 := &expTailWriter{limit: 4}
	if _, err := w3.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if w3.String() != "cdef" || !w3.truncated {
		t.Fatalf("单次超限应保留尾部: %q truncated=%v", w3.String(), w3.truncated)
	}
}
