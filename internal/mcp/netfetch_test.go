package mcp

// netfetch_test.go：回退链纯逻辑测试（fetchWithFallback 注入 config+httptest
// 服务器，零真实网络依赖；梯子段用「无监听端口」覆盖连接拒绝路径）。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewriteMirrorURL(t *testing.T) {
	cases := []struct {
		url, want string
		rule      MirrorRule
	}{
		{"https://github.com/o/r/releases/download/v1/a.zip",
			"https://gh-proxy.com/https://github.com/o/r/releases/download/v1/a.zip",
			MirrorRule{MatchHost: "github.com", Type: "prefix", Target: "https://gh-proxy.com/"}},
		{"https://pypi.org/simple/requests/", "https://mirrors.aliyun.com/pypi/simple/requests/",
			MirrorRule{MatchHost: "pypi.org", Type: "host", Target: "mirrors.aliyun.com/pypi"}},
		{"https://proxy.golang.org/x/y/@v/list", "https://goproxy.cn/x/y/@v/list",
			MirrorRule{MatchHost: "proxy.golang.org", Type: "host", Target: "goproxy.cn"}},
		// host 不匹配：原样
		{"https://other.com/x", "https://other.com/x",
			MirrorRule{MatchHost: "github.com", Type: "prefix", Target: "https://gh-proxy.com/"}},
		// 端口不影响 hostname 匹配
		{"https://github.com:8443/x", "https://gh-proxy.com/https://github.com:8443/x",
			MirrorRule{MatchHost: "github.com", Type: "prefix", Target: "https://gh-proxy.com/"}},
	}
	for _, c := range cases {
		if got := rewriteMirrorURL(c.url, c.rule); got != c.want {
			t.Errorf("rewrite(%s)=%s 期望 %s", c.url, got, c.want)
		}
	}
}

func TestFetchDirectOK(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("hello-zb"))
	}))
	defer ts.Close()
	o := fetchWithFallback(netMirrorConfig{}, netFetchArgs{URL: ts.URL})
	if !o.OK || o.Via != "direct" || o.StatusCode != 200 {
		t.Fatalf("direct 应成功: %+v", o)
	}
	if !strings.Contains(o.Preview, "hello-zb") || o.SHA256 == "" || o.Bytes != 8 {
		t.Errorf("preview/sha/bytes 异常: %+v", o)
	}
}

func TestFetch404NoFallback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer ts.Close()
	// 配了镜像也必须不走（4xx=资源不存在）
	o := fetchWithFallback(netMirrorConfig{
		Mirrors: []MirrorRule{{MatchHost: "127.0.0.1", Type: "prefix", Target: ts.URL}},
	}, netFetchArgs{URL: ts.URL + "/nope"})
	if o.OK || o.StatusCode != 404 || len(o.Tried) != 1 {
		t.Fatalf("404 应停回退: %+v", o)
	}
	if !strings.Contains(o.Err, "不走镜像回退") {
		t.Errorf("err 应说明不回退: %s", o.Err)
	}
}

func TestFetchMirrorFallback(t *testing.T) {
	// 源站永远 500；镜像站返回内容 → via=mirror:
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer src.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":1}`))
	}))
	defer mirror.Close()
	srcURL := strings.Split(strings.TrimPrefix(src.URL, "http://"), ":")[0]
	cfg := netMirrorConfig{
		Mirrors: []MirrorRule{{MatchHost: srcURL, Type: "host", Target: strings.TrimPrefix(mirror.URL, "http://")}},
	}
	o := fetchWithFallback(cfg, netFetchArgs{URL: src.URL + "/pkg"})
	if !o.OK || !strings.HasPrefix(o.Via, "mirror:") {
		t.Fatalf("应走镜像: via=%s tried=%+v", o.Via, o.Tried)
	}
	if len(o.Tried) < 2 { // direct 失败段 + mirror 成功段
		t.Errorf("tried 应含失败段: %+v", o.Tried)
	}
	if !strings.Contains(o.Preview, `"ok":1`) {
		t.Errorf("镜像内容异常: %+v", o)
	}
}

func TestFetchBadURLAndSaveTo(t *testing.T) {
	if o := fetchWithFallback(netMirrorConfig{}, netFetchArgs{URL: "ftp://x"}); o.OK || o.Err == "" {
		t.Errorf("非法 scheme 应拒绝: %+v", o)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) }))
	defer ts.Close()
	if o := fetchWithFallback(netMirrorConfig{}, netFetchArgs{URL: ts.URL, SaveTo: "rel/path.bin"}); o.OK || !strings.Contains(o.Err, "绝对路径") {
		t.Errorf("相对 save_to 应拒绝: %+v", o)
	}
	out := filepath.Join(t.TempDir(), "a.bin")
	if o := fetchWithFallback(netMirrorConfig{}, netFetchArgs{URL: ts.URL, SaveTo: out}); !o.OK || o.SavedPath != out {
		t.Fatalf("save_to 失败: %+v", o)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "x" {
		t.Errorf("落盘内容异常: %q %v", b, err)
	}
}

func TestFetchMaxBytes(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 100))
	}))
	defer ts.Close()
	if o := fetchWithFallback(netMirrorConfig{}, netFetchArgs{URL: ts.URL, MaxBytes: 50}); o.OK || !strings.Contains(o.Err, "上限") {
		t.Errorf("超限应报错: %+v", o)
	}
}

func TestLoadNetMirrorConfigFailOpen(t *testing.T) {
	dir := t.TempDir()
	// 无文件 → 内置表
	if c := loadNetMirrorConfig(dir); c.Proxy != nfBuiltinConfig.Proxy || len(c.Mirrors) != len(nfBuiltinConfig.Mirrors) {
		t.Errorf("缺文件应回内置表: %+v", c)
	}
	// 坏 JSON → 内置表
	os.WriteFile(filepath.Join(dir, "net-mirror.json"), []byte("{broken"), 0o600)
	if c := loadNetMirrorConfig(dir); len(c.Mirrors) != len(nfBuiltinConfig.Mirrors) {
		t.Errorf("坏文件应回内置表: %+v", c)
	}
	// 合法覆盖 → 用户值
	os.WriteFile(filepath.Join(dir, "net-mirror.json"),
		[]byte(`{"proxy":"http://127.0.0.1:7891","mirrors":[{"match_host":"x.com","type":"host","target":"y.cn"}]}`), 0o600)
	c := loadNetMirrorConfig(dir)
	if c.Proxy != "http://127.0.0.1:7891" || len(c.Mirrors) != 1 || c.Mirrors[0].MatchHost != "x.com" {
		t.Errorf("覆盖配置未生效: %+v", c)
	}
}

func TestFetchProxyRefusedFallsToMirror(t *testing.T) {
	// proxy 指向无监听端口（连接拒绝立即错）→ 镜像段照常
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer src.Close()
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("via-mirror"))
	}))
	defer mirror.Close()
	srcURL := strings.Split(strings.TrimPrefix(src.URL, "http://"), ":")[0]
	cfg := netMirrorConfig{
		Proxy:   "http://127.0.0.1:1", // 端口 1 无监听：立即 refused 不拖满超时
		Mirrors: []MirrorRule{{MatchHost: srcURL, Type: "host", Target: strings.TrimPrefix(mirror.URL, "http://")}},
	}
	o := fetchWithFallback(cfg, netFetchArgs{URL: src.URL, TimeoutMS: 3000})
	if !o.OK || !strings.HasPrefix(o.Via, "mirror:") {
		t.Fatalf("代理拒绝应快速落到镜像: via=%s tried=%+v", o.Via, o.Tried)
	}
	if len(o.Tried) != 3 { // direct(503) + proxy(refused) + mirror(200)
		t.Errorf("tried 应三段: %+v", o.Tried)
	}
}
