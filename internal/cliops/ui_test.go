// ui_test.go：zb ui 流程测试（不开真浏览器——Opener 注入 fake）。
// 覆盖：①serve 未活时临时拉起真 serve（helper 子进程跑 serve.Run）并 health
// 通过 → fake opener 收到 URL → Quit 退出并停子进程；②serve 已活时不拉起。
package cliops

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/serve"
	"zb/internal/store"
)

// TestHelperServeProcess 是 zb ui 测试的子进程入口：跑真 serve.Run
// （stdin EOF 退出语义与生产一致——父进程持有 stdin 写端即存活）。
func TestHelperServeProcess(t *testing.T) {
	if os.Getenv("ZB_UI_HELPER") != "1" {
		t.Skip("helper 子进程入口（由 TestUIStartsServeWhenDead 以子进程方式运行）")
	}
	s, err := store.Open(os.Getenv("ZB_UI_HELPER_DATA"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper open:", err)
		os.Exit(2)
	}
	if err := serve.Run(s, 0, os.Getenv("ZB_UI_HELPER_PORTFILE"), nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, "helper serve:", err)
		os.Exit(2)
	}
}

// startHelperServe 以 helper 子进程方式拉起真 serve（等价生产的 execSelfServe，
// 只是把 exe 换成测试二进制 + env 触发）。stdin pipe 持有不闭合。
func startHelperServe(t *testing.T) func(dataDir, portFile string) (func(), <-chan error, error) {
	t.Helper()
	return func(dataDir, portFile string) (func(), <-chan error, error) {
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperServeProcess", "-test.v")
		cmd.Env = append(os.Environ(),
			"ZB_UI_HELPER=1",
			"ZB_UI_HELPER_DATA="+dataDir,
			"ZB_UI_HELPER_PORTFILE="+portFile,
		)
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
				cmd.Process.Kill() //nolint:errcheck // 测试清理
			}
			stdin.Close() //nolint:errcheck
		}
		return stop, waitErr, nil
	}
}

func TestUIStartsServeWhenDead(t *testing.T) {
	if os.Getenv("ZB_UI_HELPER") == "1" {
		t.Skip("helper 自身不跑本用例")
	}
	tmp := t.TempDir()
	data := filepath.Join(tmp, "data")
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "1", Title: "t",
		DateRaw: "09-10", HitCount: 1, Body: "1 | 09-10 | t | r | f",
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	portFile := filepath.Join(tmp, "zb.port")

	opened := make(chan string, 1)
	quit := make(chan struct{})
	err = UI(UIOptions{
		DataDir:    data,
		PortFile:   portFile,
		StartServe: startHelperServe(t),
		Opener: func(url string) error {
			opened <- url
			// opener 返回后 UI 挂住；300ms 后模拟 Ctrl-C。
			time.AfterFunc(300*time.Millisecond, func() { close(quit) })
			return nil
		},
		Quit:   quit,
		Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	url := <-opened
	if !strings.HasPrefix(url, "http://127.0.0.1:") || !strings.HasSuffix(url, "/") {
		t.Fatalf("opener 收到意外 URL: %s", url)
	}
	// 拉起的 serve 是真进程：直接对它发一次 health 请求收尾验证
	//（Quit 时 UI 已 stop，这里只验证 URL 形态；存活已在 UI 内部 health 重试证明）。
	if _, err := os.Stat(portFile); err != nil {
		t.Fatalf("端口文件未生成: %v", err)
	}
}

func TestUIUsesRunningServe(t *testing.T) {
	tmp := t.TempDir()
	portFile := filepath.Join(tmp, "zb.port")

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "http://")
	if err := os.WriteFile(portFile, []byte(addr), 0o644); err != nil {
		t.Fatal(err)
	}

	opened := make(chan string, 1)
	quit := make(chan struct{})
	err := UI(UIOptions{
		DataDir:  filepath.Join(tmp, "data"),
		PortFile: portFile,
		StartServe: func(string, string) (func(), <-chan error, error) {
			t.Error("serve 已活时不应拉起子进程")
			return nil, nil, nil
		},
		Opener: func(url string) error {
			opened <- url
			time.AfterFunc(200*time.Millisecond, func() { close(quit) })
			return nil
		},
		Quit:   quit,
		Stderr: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	if url := <-opened; url != ts.URL+"/" {
		t.Fatalf("opener URL=%s（期望 %s/）", url, ts.URL)
	}
}
