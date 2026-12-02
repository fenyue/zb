// wait 工具测试：六类条件命中/超时结构化返回/参数校验/tail 附加/JSON-RPC 分派。
// 全部用 t.TempDir() 与本地监听器，不碰真实环境。
package mcp

import (
	"encoding/json"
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
