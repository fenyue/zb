// serve_d2_test.go：D2 回归闸——显式非默认端口 + portFile 空串 = 自测隔离。
// 历史事故：显式 --port 自测 serve 曾无条件回退默认发现文件，覆写真实
// ~/.zcode/zb.port/zb.token（zb ui 401 直到重启）。本测试锁死两层：
// 写面（绝不产生发现文件）与读面（空 tokenFile=确定语义，不读 CWD 相对
// zb.token）。
package serve

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

func TestServeExplicitPortNoDiscoveryWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	real := bindHTTP
	defer func() { bindHTTP = real }()
	lnC := make(chan net.Listener, 1)
	bindHTTP = func(host string, wanted int, pf string) (net.Listener, error) {
		ln, err := real(host, 0, pf) // 内核临时端口替身（禁绑真实 7901，防并行冲突）
		if err == nil {
			lnC <- ln
		}
		return ln, err
	}
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stdinR, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = stdinR
	t.Cleanup(func() { os.Stdin = oldStdin })
	ch := make(chan error, 1)
	go func() { ch <- Run(s, 7901, "", &Scheduler{}, nil) }()

	var ln net.Listener
	select {
	case ln = <-lnC:
	case <-time.After(10 * time.Second):
		t.Fatal("serve 未在 10s 内完成绑定")
	}
	// GET /api/health 免鉴权可探活（注册写已跳过、tokenFile 空）。
	resp, err := http.Get("http://" + ln.Addr().String() + "/api/health")
	if err != nil {
		t.Fatalf("health 探活: %v", err)
	}
	resp.Body.Close()
	// 核心断言：假 HOME .zcode 内两发现文件均未产生。
	for _, name := range []string{"zb.port", "zb.token"} {
		if _, err := os.Stat(filepath.Join(home, ".zcode", name)); !os.IsNotExist(err) {
			t.Fatalf("发现文件 %s 被写入（D2 回归）", name)
		}
	}
	// 写接口不开放：无 tokenFile → 非 200（空串=确定语义，禁读 CWD zb.token）。
	wresp, err := http.Post("http://"+ln.Addr().String()+"/api/candidates/none/promote",
		"application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("写接口探活: %v", err)
	}
	wresp.Body.Close()
	if wresp.StatusCode == http.StatusOK {
		t.Fatal("无 tokenFile 的自测实例写接口不应 200")
	}
	if err := w.Close(); err != nil { // stdin EOF → Run 收敛
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("stdin EOF 后 serve 未退出")
	}
}
