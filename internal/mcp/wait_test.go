// wait 工具测试：六类条件命中/超时结构化返回/参数校验/tail 附加/JSON-RPC 分派。
// 全部用 t.TempDir() 与本地监听器，不碰真实环境。
package mcp

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func waitServer() *Server { return New(nil, "t") }

// callPooledTool 经完整 JSON-RPC 通道调用池化工具（wait/log/batch）：stdin
// 保持打开到响应到达再关——runFeedWith 喂完即 EOF，closing 置位会丢弃排队
// 中的池任务（回 codeServerBusy），不适合执行类工具。
func callPooledTool(t *testing.T, name, argsJSON string) (string, bool) {
	t.Helper()
	pw, out, errCh := pipeServe(t, nil)
	if _, err := pw.Write([]byte(reqLine(1, name, argsJSON))); err != nil {
		t.Fatal(err)
	}
	var line string
	select {
	case line = <-out.ch:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s 响应超时", name)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, line)
	}
	if len(resp.Result.Content) == 0 {
		t.Fatalf("响应无 content: %s", line)
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestWaitFileExists(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ready.txt")
	if err := os.WriteFile(p, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := waitServer().handleWait(waitArgs{Type: "file-exists", Path: p, TimeoutMS: 1000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("已存在文件应命中: %+v", out)
	}
	if out.WaitedMS < 0 || out.WaitedMS > 1000 {
		t.Fatalf("waited_ms 异常: %d", out.WaitedMS)
	}
}

func TestWaitFileExistsTimeout(t *testing.T) {
	p := filepath.Join(t.TempDir(), "never.txt")
	start := time.Now()
	out := waitServer().handleWait(waitArgs{Type: "file-exists", Path: p, TimeoutMS: 300, PollMS: 20})
	if out.OK || out.Matched {
		t.Fatalf("不存在文件不应命中: %+v", out)
	}
	if !strings.Contains(out.Detail, "超时") {
		t.Fatalf("超时 detail 缺失: %q", out.Detail)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("等待时长异常: %v", elapsed)
	}
}

func TestWaitFileContains(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(p, []byte("line1\nServer READY on port\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := waitServer().handleWait(waitArgs{Type: "file-contains", Path: p, Pattern: "ready", TimeoutMS: 1000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("忽略大小写子串应命中: %+v", out)
	}
	if !strings.Contains(out.Snippet, "READY") {
		t.Fatalf("snippet 应含命中行: %q", out.Snippet)
	}
}

func TestWaitFileContainsAppended(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(p, []byte("boot\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(120 * time.Millisecond)
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		_, _ = f.WriteString("done: OK\n")
		_ = f.Close()
	}()
	out := waitServer().handleWait(waitArgs{Type: "file-contains", Path: p, Pattern: "done: ok", TimeoutMS: 5000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("追加后应命中: %+v", out)
	}
}

func TestWaitFileChanged(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.WriteFile(p, []byte(`{"done":true}`), 0o600)
	}()
	out := waitServer().handleWait(waitArgs{Type: "file-changed", Path: p, TimeoutMS: 5000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("文件变化应命中: %+v", out)
	}
}

func TestWaitPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	out := waitServer().handleWait(waitArgs{Type: "port", Address: ln.Addr().String(), TimeoutMS: 1000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("已监听端口应命中: %+v", out)
	}
}

func TestWaitProcess(t *testing.T) {
	out := waitServer().handleWait(waitArgs{Type: "process", PID: os.Getpid(), TimeoutMS: 1000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("当前进程应存活: %+v", out)
	}
}

func TestWaitHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	out := waitServer().handleWait(waitArgs{Type: "http", URL: srv.URL, TimeoutMS: 2000, PollMS: 50})
	if !out.OK || !out.Matched || !strings.Contains(out.Detail, "200") {
		t.Fatalf("2xx 应命中: %+v", out)
	}
}

func TestWaitHTTPNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	out := waitServer().handleWait(waitArgs{Type: "http", URL: srv.URL, TimeoutMS: 250, PollMS: 20})
	if out.OK || out.Matched {
		t.Fatalf("5xx 不应命中: %+v", out)
	}
	if !strings.Contains(out.Detail, "500") {
		t.Fatalf("detail 应含最后状态码: %q", out.Detail)
	}
}

func TestWaitParamValidation(t *testing.T) {
	sv := waitServer()
	cases := []struct {
		args waitArgs
		want string
	}{
		{waitArgs{Type: "bogus", TimeoutMS: 50}, "type 仅支持"},
		{waitArgs{Type: "file-exists", TimeoutMS: 50}, "path"},
		{waitArgs{Type: "file-contains", Path: "x", TimeoutMS: 50}, "pattern"},
		{waitArgs{Type: "file-changed", TimeoutMS: 50}, "path"},
		{waitArgs{Type: "port", TimeoutMS: 50}, "address"},
		{waitArgs{Type: "process", TimeoutMS: 50}, "pid"},
		{waitArgs{Type: "http", TimeoutMS: 50}, "url"},
		{waitArgs{Type: "cmd", TimeoutMS: 50}, "cmd 需 cmd 或 argv"},
		{waitArgs{Type: "cmd", Cmd: "exit 0", Cwd: "relative-dir", TimeoutMS: 50}, "cwd"},
	}
	for _, c := range cases {
		out := sv.handleWait(c.args)
		if out.OK || out.Matched || !strings.Contains(out.Detail, c.want) {
			t.Fatalf("%+v 期望参数错误含 %q，实得 %+v", c.args, c.want, out)
		}
	}
}

func TestWaitTailLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.log")
	if err := os.WriteFile(p, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := waitServer().handleWait(waitArgs{Type: "file-exists", Path: p, TailLines: 2, TimeoutMS: 1000, PollMS: 20})
	if !out.OK || len(out.Tail) != 2 || out.Tail[0] != "b" || out.Tail[1] != "c" {
		t.Fatalf("tail_lines 附加异常: %+v", out)
	}
}

func TestWaitDispatch(t *testing.T) {
	args := `{"type":"process","pid":` + strconv.Itoa(os.Getpid()) + `,"timeout_ms":2000}`
	text, isErr := callPooledTool(t, "wait", args)
	if isErr {
		t.Fatalf("wait 不应走 isError: %s", text)
	}
	var out waitOutcome
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("wait 返回非 JSON: %v (%s)", err, text)
	}
	if !out.OK || !out.Matched || out.Type != "process" || out.WaitedMS < 0 {
		t.Fatalf("wait 返回字段异常: %+v", out)
	}
}

// ---- type=cmd：通用条件（shell 串 / 精确 argv / 探测超时的三态语义）----

const (
	waitCmdHelperEnv  = "ZB_WAIT_CMD_HELPER"
	waitCmdCounterEnv = "ZB_WAIT_CMD_COUNTER"
)

// TestWaitCmdHelperProcess 是 cmd 用例的子进程执行体：仅当父测试设置了
// ZB_WAIT_CMD_HELPER 且以 helper 选择器启动本进程时才执行辅助逻辑（双闸
// 防外部环境恰设同名变量导致全量测试空睡）；正常全量测试直接返回通过。
func TestWaitCmdHelperProcess(t *testing.T) {
	if os.Getenv(waitCmdHelperEnv) == "" || !waitCmdHelperSelected() {
		return
	}
	switch os.Getenv(waitCmdHelperEnv) {
	case "cwd":
		wd, err := os.Getwd()
		if err != nil {
			os.Exit(4)
		}
		fmt.Println("cwd:" + wd)
	case "args":
		for _, a := range os.Args[1:] {
			fmt.Println("arg:" + a)
		}
	case "count":
		// 计数模式：每轮探测把计数器 +1；第 1 次 rc=1，第 2 次起 rc=0，
		// 用于证明 wait 真的在逐轮询（而非首次探测后纯睡到 deadline）。
		counter := os.Getenv(waitCmdCounterEnv)
		n := 0
		if b, err := os.ReadFile(counter); err == nil {
			if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				n = v
			}
		}
		n++
		if err := os.WriteFile(counter, []byte(strconv.Itoa(n)), 0o600); err != nil {
			os.Exit(5)
		}
		if n < 2 {
			os.Exit(1)
		}
	case "sleep":
		time.Sleep(10 * time.Second)
	}
}

// waitCmdHelperSelected 判定本进程是否是父测试以 helper 选择器启动的子进程。
func waitCmdHelperSelected() bool {
	for _, a := range os.Args[1:] {
		if a == "-test.run=^TestWaitCmdHelperProcess$" {
			return true
		}
	}
	return false
}

func waitCmdHelperExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func waitCmdHelperArgs() []string {
	return []string{"-test.run=^TestWaitCmdHelperProcess$", "-test.timeout=120s"}
}

// 退出码 0=条件成立，首轮探测即返回。
func TestWaitCmdMatched(t *testing.T) {
	out := waitServer().handleWait(waitArgs{Type: "cmd", Cmd: "exit 0", TimeoutMS: 5000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("退出码 0 应立即命中: %+v", out)
	}
	if out.WaitedMS > 1000 {
		t.Fatalf("成立条件不应等待过久: %dms", out.WaitedMS)
	}
	if !strings.Contains(out.Detail, "退出码 0") {
		t.Fatalf("detail 应含退出码语义: %q", out.Detail)
	}
}

// 退出码非 0=未满足，继续轮询到总超时，返回最后状态。
func TestWaitCmdExitNonZeroTimeout(t *testing.T) {
	start := time.Now()
	out := waitServer().handleWait(waitArgs{Type: "cmd", Cmd: "exit 1", TimeoutMS: 1000, PollMS: 50})
	if out.OK || out.Matched {
		t.Fatalf("退出码 1 不应命中: %+v", out)
	}
	if !strings.Contains(out.Detail, "退出码 1") || !strings.Contains(out.Detail, "超时") {
		t.Fatalf("detail 应含最后退出码: %q", out.Detail)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("等待时长异常: %v", elapsed)
	}
}

// 启动失败=未判定：不能当命中，也不能首次即退，须等满窗口。
func TestWaitCmdUndeterminedKeepsWaiting(t *testing.T) {
	out := waitServer().handleWait(waitArgs{
		Type: "cmd", Argv: []string{"zb-definitely-missing-cmd-xyz"}, TimeoutMS: 1000, PollMS: 50,
	})
	if out.OK || out.Matched {
		t.Fatalf("启动失败不应命中: %+v", out)
	}
	if !strings.Contains(out.Detail, "未判定") {
		t.Fatalf("detail 应含未判定: %q", out.Detail)
	}
	if out.WaitedMS < 250 {
		t.Fatalf("未判定应继续轮询到超时而非首次即退: %dms", out.WaitedMS)
	}
}

// 单次探测超时=未判定：hang 的命令被 ctx 杀掉，不占用整个等待窗口。
func TestWaitCmdProbeTimeoutKeepsWaiting(t *testing.T) {
	t.Setenv(waitCmdHelperEnv, "sleep")
	out := waitServer().handleWait(waitArgs{
		Type: "cmd", Argv: append([]string{waitCmdHelperExe(t)}, waitCmdHelperArgs()...),
		TimeoutMS: 300, PollMS: 20,
	})
	if out.OK || out.Matched {
		t.Fatalf("探测超时不应命中: %+v", out)
	}
	if !strings.Contains(out.Detail, "未判定") || !strings.Contains(out.Detail, "探测超时") {
		t.Fatalf("detail 应含未判定/探测超时: %q", out.Detail)
	}
	if out.WaitedMS < 250 || out.WaitedMS > 3000 {
		t.Fatalf("探测应在上限内被杀且等满窗口: %dms", out.WaitedMS)
	}
}

// argv 精确执行：含空格与 shell 元字符的参数原样到达；argv 优先于 cmd。
func TestWaitCmdArgvExact(t *testing.T) {
	t.Setenv(waitCmdHelperEnv, "args")
	needle := "zb-arg:空格 a&b|c > d"
	argv := append([]string{waitCmdHelperExe(t)}, waitCmdHelperArgs()...)
	argv = append(argv, needle)
	out := waitServer().handleWait(waitArgs{Type: "cmd", Cmd: "exit 1", Argv: argv, TimeoutMS: 5000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("argv 应精确执行且优先于 cmd: %+v", out)
	}
	if !strings.Contains(out.Snippet, "arg:"+needle) {
		t.Fatalf("含空格/元字符的参数应原样到达 argv: %q", out.Snippet)
	}
}

// 合法绝对 cwd 生效（子进程 os.Getwd 与期望目录 SameFile）。
func TestWaitCmdCwd(t *testing.T) {
	t.Setenv(waitCmdHelperEnv, "cwd")
	dir := t.TempDir()
	out := waitServer().handleWait(waitArgs{
		Type: "cmd", Argv: append([]string{waitCmdHelperExe(t)}, waitCmdHelperArgs()...),
		Cwd: dir, TimeoutMS: 5000, PollMS: 20,
	})
	if !out.OK || !out.Matched {
		t.Fatalf("合法绝对 cwd 应命中: %+v", out)
	}
	var got string
	for _, line := range strings.Split(out.Snippet, "\n") {
		if strings.HasPrefix(line, "cwd:") {
			got = strings.TrimPrefix(line, "cwd:")
		}
	}
	if got == "" {
		t.Fatalf("子进程未输出 cwd: %q", out.Snippet)
	}
	want, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := os.Stat(got)
	if err != nil {
		t.Fatalf("子进程 cwd 不可解析 %q: %v", got, err)
	}
	if !os.SameFile(want, actual) {
		t.Fatalf("cwd 未生效: 期望 %q 实得 %q", dir, got)
	}
}

// 计数 helper：第 1 次探测 rc=1、第 2 次起 rc=0，证明匹配发生在第 2 次
// 探测（删掉循环、首次后纯睡到 deadline 的实现在此用例下必挂）。
func TestWaitCmdPollsUntilMatch(t *testing.T) {
	t.Setenv(waitCmdHelperEnv, "count")
	counter := filepath.Join(t.TempDir(), "probe-count.txt")
	t.Setenv(waitCmdCounterEnv, counter)
	out := waitServer().handleWait(waitArgs{
		Type: "cmd", Argv: append([]string{waitCmdHelperExe(t)}, waitCmdHelperArgs()...),
		TimeoutMS: 5000, PollMS: 100,
	})
	if !out.OK || !out.Matched {
		t.Fatalf("第 2 次探测应命中: %+v", out)
	}
	if out.WaitedMS < 100 {
		t.Fatalf("命中应至少跨过一个 poll 周期: %dms", out.WaitedMS)
	}
	b, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("读计数文件: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 2 {
		t.Fatalf("应至少执行两次探测，计数=%q err=%v", b, err)
	}
}

// effectivePoll：cmd 类型轮询下限 500ms（显式更小也钳），其它 type 原值。
func TestWaitEffectivePoll(t *testing.T) {
	cases := []struct {
		typ  string
		in   time.Duration
		want time.Duration
	}{
		{"cmd", 200 * time.Millisecond, 500 * time.Millisecond},
		{"cmd", 20 * time.Millisecond, 500 * time.Millisecond},
		{"cmd", 500 * time.Millisecond, 500 * time.Millisecond},
		{"cmd", 1000 * time.Millisecond, 1000 * time.Millisecond},
		{" cmd ", 200 * time.Millisecond, 500 * time.Millisecond},
		{"file-exists", 200 * time.Millisecond, 200 * time.Millisecond},
		{"http", 20 * time.Millisecond, 20 * time.Millisecond},
	}
	for _, c := range cases {
		if got := effectivePoll(c.typ, c.in); got != c.want {
			t.Fatalf("effectivePoll(%q,%v)=%v want %v", c.typ, c.in, got, c.want)
		}
	}
}

// cmd 轮询下限行为断言：显式 poll_ms=20 被钳到 500ms——第二次探测在开始
// 后至少 500ms 才发生（防每秒多次孵化子进程）。
func TestWaitCmdPollFloor(t *testing.T) {
	t.Setenv(waitCmdHelperEnv, "count")
	counter := filepath.Join(t.TempDir(), "probe-count.txt")
	t.Setenv(waitCmdCounterEnv, counter)
	start := time.Now()
	out := waitServer().handleWait(waitArgs{
		Type: "cmd", Argv: append([]string{waitCmdHelperExe(t)}, waitCmdHelperArgs()...),
		TimeoutMS: 5000, PollMS: 20,
	})
	if !out.OK || !out.Matched {
		t.Fatalf("第 2 次探测应命中: %+v", out)
	}
	if elapsed := time.Since(start); elapsed < 500*time.Millisecond {
		t.Fatalf("cmd 轮询下限应钳到 500ms，实测 %v", elapsed)
	}
	b, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("读计数文件: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 2 {
		t.Fatalf("应至少执行两次探测，计数=%q err=%v", b, err)
	}
}

// cmd 字符串按平台 shell 解释：空格/&/引号走 shell 语法（非 argv 路径）。
func TestWaitCmdShellString(t *testing.T) {
	out := waitServer().handleWait(waitArgs{Type: "cmd", Cmd: `echo "a & b"`, TimeoutMS: 5000, PollMS: 20})
	if !out.OK || !out.Matched {
		t.Fatalf("shell 串应命中: %+v", out)
	}
	if !strings.Contains(out.Snippet, "a & b") {
		t.Fatalf("输出应含 a & b（shell 解释）: %q", out.Snippet)
	}
}

// 绝对但不存在 cwd=未判定继续（不是参数错误，也不命中）。
func TestWaitCmdNonexistentCwdUndetermined(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "no-such-dir-zb")
	out := waitServer().handleWait(waitArgs{
		Type: "cmd", Cmd: "exit 0", Cwd: dir, TimeoutMS: 1000, PollMS: 50,
	})
	if out.OK || out.Matched {
		t.Fatalf("cwd 不存在不应命中: %+v", out)
	}
	if !strings.Contains(out.Detail, "未判定") {
		t.Fatalf("detail 应含未判定: %q", out.Detail)
	}
}
