// batch 工具测试：并发执行/顺序稳定/超时杀进程/退出码/输出截断/参数校验。
// 执行体用测试二进制自身作辅助进程（跨平台，不依赖 echo/cmd），全部走
// t.TempDir() 绝对 cwd。
package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const batchHelperEnv = "ZB_BATCH_HELPER"

// TestBatchHelperProcess 是 batch 用例的子进程执行体：由父测试经
// ZB_BATCH_HELPER 选择行为；正常全量测试（未设该变量）直接返回通过。
func TestBatchHelperProcess(t *testing.T) {
	switch os.Getenv(batchHelperEnv) {
	case "sleep":
		time.Sleep(2 * time.Second)
	case "sleep-short":
		time.Sleep(500 * time.Millisecond)
	case "fail":
		os.Exit(3)
	case "echo":
		fmt.Fprintln(os.Stdout, "out-line")
		fmt.Fprintln(os.Stderr, "err-line")
	case "big":
		_, _ = os.Stdout.Write(make([]byte, 200<<10))
	}
}

func batchHelperExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func batchHelperArgs() []string {
	return []string{"-test.run=^TestBatchHelperProcess$", "-test.timeout=120s"}
}

func TestBatchSuccess(t *testing.T) {
	t.Setenv(batchHelperEnv, "echo")
	exe := batchHelperExe(t)
	cwd := t.TempDir()
	out, err := waitServer().handleBatch(batchArgs{
		Commands: []batchCommand{
			{Exe: exe, Args: batchHelperArgs(), Cwd: cwd},
			{Exe: exe, Args: batchHelperArgs(), Cwd: cwd},
		},
		Jobs: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.Total != 2 || out.OKCount != 2 || len(out.Results) != 2 {
		t.Fatalf("批量成功结果异常: %+v", out)
	}
	for i, r := range out.Results {
		if r.Index != i || r.ExitCode != 0 || r.TimedOut || !strings.Contains(r.Stdout, "out-line") || !strings.Contains(r.Stderr, "err-line") {
			t.Fatalf("第 %d 条结果异常: %+v", i, r)
		}
	}
}

func TestBatchOrderStable(t *testing.T) {
	t.Setenv(batchHelperEnv, "sleep-short")
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Skip("PATH 无 go，跳过顺序稳定性用例（未执行≠通过）")
	}
	exe := batchHelperExe(t)
	out, err := waitServer().handleBatch(batchArgs{
		Commands: []batchCommand{
			{Exe: exe, Args: batchHelperArgs(), Cwd: t.TempDir()},
			{Exe: goExe, Args: []string{"version"}, Cwd: t.TempDir()},
		},
		Jobs: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 2 || out.Results[0].Index != 0 || out.Results[1].Index != 1 {
		t.Fatalf("结果未按 index 排序: %+v", out.Results)
	}
	if out.Results[0].DurMS <= out.Results[1].DurMS {
		t.Fatalf("慢命令应与快命令并发完成（dur %d vs %d）", out.Results[0].DurMS, out.Results[1].DurMS)
	}
}

func TestBatchConcurrency(t *testing.T) {
	t.Setenv(batchHelperEnv, "sleep-short")
	exe := batchHelperExe(t)
	cwd := t.TempDir()
	cmds := make([]batchCommand, 4)
	for i := range cmds {
		cmds[i] = batchCommand{Exe: exe, Args: batchHelperArgs(), Cwd: cwd}
	}
	start := time.Now()
	out, err := waitServer().handleBatch(batchArgs{Commands: cmds, Jobs: 4})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if out.OKCount != 4 {
		t.Fatalf("并发执行应全部成功: %+v", out)
	}
	// 串行下限 4×500ms=2s；并发应显著低于此（预留 CI 抖动余量）。
	if elapsed > 1600*time.Millisecond {
		t.Fatalf("4 条 500ms 命令并发耗时 %v，未体现并发", elapsed)
	}
}

func TestBatchTimeout(t *testing.T) {
	t.Setenv(batchHelperEnv, "sleep")
	exe := batchHelperExe(t)
	start := time.Now()
	out, err := waitServer().handleBatch(batchArgs{
		Commands: []batchCommand{{Exe: exe, Args: batchHelperArgs(), Cwd: t.TempDir(), TimeoutMS: 300}},
		Jobs:     1,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 {
		t.Fatalf("结果数异常: %+v", out)
	}
	r := out.Results[0]
	if !r.TimedOut || r.ExitCode != -1 || !strings.Contains(r.SpawnError, "超时") {
		t.Fatalf("超时结果异常: %+v", r)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("超时杀进程未生效，耗时 %v", elapsed)
	}
	if out.OK {
		t.Fatalf("含超时命令的整批不应为 ok: %+v", out)
	}
}

func TestBatchExitCode(t *testing.T) {
	t.Setenv(batchHelperEnv, "fail")
	out, err := waitServer().handleBatch(batchArgs{
		Commands: []batchCommand{{Exe: batchHelperExe(t), Args: batchHelperArgs(), Cwd: t.TempDir()}},
		Jobs:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := out.Results[0]
	if r.ExitCode != 3 || r.TimedOut || out.OK || out.OKCount != 0 {
		t.Fatalf("非零退出码结果异常: %+v / %+v", r, out)
	}
}

func TestBatchOutputTruncated(t *testing.T) {
	t.Setenv(batchHelperEnv, "big")
	out, err := waitServer().handleBatch(batchArgs{
		Commands: []batchCommand{{Exe: batchHelperExe(t), Args: batchHelperArgs(), Cwd: t.TempDir()}},
		Jobs:     1,
		MaxBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := out.Results[0]
	if !r.Truncated || len(r.Stdout) != 1024 {
		t.Fatalf("输出截断异常: truncated=%v len=%d", r.Truncated, len(r.Stdout))
	}
}

func TestBatchValidation(t *testing.T) {
	sv := waitServer()
	if _, err := sv.handleBatch(batchArgs{}); err == nil || !strings.Contains(err.Error(), "commands 必填") {
		t.Fatalf("空 commands 应报错，实得 %v", err)
	}
	t.Setenv(batchHelperEnv, "echo")
	out, err := sv.handleBatch(batchArgs{
		Commands: []batchCommand{
			{Exe: "zb-definitely-missing-exe-xyz", Cwd: t.TempDir()},
			{Exe: batchHelperExe(t), Args: batchHelperArgs(), Cwd: "relative-dir"},
			{Exe: "", Cwd: t.TempDir()},
		},
		Jobs: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.OK || out.OKCount != 0 {
		t.Fatalf("全部失败时 ok 应为 false: %+v", out)
	}
	if !strings.Contains(out.Results[0].SpawnError, "PATH") {
		t.Fatalf("缺 exe 错误异常: %+v", out.Results[0])
	}
	if !strings.Contains(out.Results[1].SpawnError, "绝对路径") {
		t.Fatalf("相对 cwd 应拒绝: %+v", out.Results[1])
	}
	if !strings.Contains(out.Results[2].SpawnError, "exe 必填") {
		t.Fatalf("空 exe 错误异常: %+v", out.Results[2])
	}
}

func TestBatchJobsClamp(t *testing.T) {
	t.Setenv(batchHelperEnv, "echo")
	out, err := waitServer().handleBatch(batchArgs{
		Commands: []batchCommand{{Exe: batchHelperExe(t), Args: batchHelperArgs(), Cwd: t.TempDir()}},
		Jobs:     99,
		MaxBytes: 1 << 30, // 超上限钳到 128KiB，不报错
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.OK {
		t.Fatalf("jobs/max_bytes 钳制后应正常执行: %+v", out)
	}
}

func TestBatchDispatch(t *testing.T) {
	t.Setenv(batchHelperEnv, "echo")
	exe := batchHelperExe(t)
	args := fmt.Sprintf(`{"commands":[{"exe":%s,"args":[%s,%s],"cwd":%s}],"jobs":1}`,
		jsonStr(exe), jsonStr(batchHelperArgs()[0]), jsonStr(batchHelperArgs()[1]), jsonStr(t.TempDir()))
	text, isErr := callPooledTool(t, "batch", args)
	if isErr {
		t.Fatalf("batch 不应走 isError: %s", text)
	}
	var out batchOutcome
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("batch 返回非 JSON: %v (%s)", err, text)
	}
	if !out.OK || out.Total != 1 || len(out.Results) != 1 || !strings.Contains(out.Results[0].Stdout, "out-line") {
		t.Fatalf("batch 返回字段异常: %+v", out)
	}
}
