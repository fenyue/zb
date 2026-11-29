package httpapi

// listen_test.go：token 文件复用＋原子写（C6，2026-11-26）与空 token
// fail-closed 的回归闸。全部落临时目录——Start 会写发现文件，测试绝不指向
// 真实 ~/.zcode（教训 90b2：自测实例覆写真实 zb.port/zb.token 致 zb ui 401）。
//
// 复用语义：leader 更换（某 ZCode 会话的 serve 退出、另一个接管默认端口）后
// 已打开的后台页面仍持旧 token，token 不轮换则写接口不集体 401。合法=生成
// 规则本身（32 位小写 hex，容忍首尾 ASCII 空白）；缺失/损坏/非法一律重新生成
// 并 tmp+rename 原子写——读端永远看不到半截 token。

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testTokenGood = "0123456789abcdef0123456789abcdef"

// startOnce 起停一次实例（内核临时端口，portFile 落调用方给的临时目录），
// 返回 zb.token 内容。
func startOnce(t *testing.T, portFile string) string {
	t.Helper()
	ln, err := Start("127.0.0.1", 0, portFile)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ln.Close()
	b, err := os.ReadFile(TokenPath(portFile))
	if err != nil {
		t.Fatalf("读 token 文件: %v", err)
	}
	return string(b)
}

// assertNoTokenTempLeft 断言目录内无 token 临时文件残留（.zb.token-*）。
func assertNoTokenTempLeft(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录 %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".zb.token-") {
			t.Fatalf("残留 token 临时文件: %s", filepath.Join(dir, e.Name()))
		}
	}
}

// postConfigStatus 发一次写请求并返回状态码；withHeader=false 不带 X-ZB-Token。
func postConfigStatus(t *testing.T, url, tok string, withHeader bool) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"color":"#123456"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if withHeader {
		req.Header.Set("X-ZB-Token", tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("读响应体: %v", err)
	}
	return resp.StatusCode
}

func TestStartReusesValidToken(t *testing.T) {
	dir := t.TempDir()
	portFile := filepath.Join(dir, "zb.port")
	tok1 := startOnce(t, portFile)
	tok2 := startOnce(t, portFile)
	if !isToken([]byte(tok1)) {
		t.Fatalf("首启生成的 token 应为 32 位小写 hex: %q", tok1)
	}
	if tok1 != tok2 {
		t.Fatalf("leader 更换（连续两次 Start）应复用同一 token，got %q 与 %q", tok1, tok2)
	}
	assertNoTokenTempLeft(t, dir)
}

// TestStartReuseKeepsValidFile 合法文件原样复用：容忍的尾换行不被改写，
// 也不产生任何写入（文件内容逐字节不变）。
func TestStartReuseKeepsValidFile(t *testing.T) {
	dir := t.TempDir()
	portFile := filepath.Join(dir, "zb.port")
	want := testTokenGood + "\n"
	if err := os.WriteFile(TokenPath(portFile), []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	startOnce(t, portFile)
	got, err := os.ReadFile(TokenPath(portFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("合法 token 文件应原样复用: got %q, want %q", got, want)
	}
	assertNoTokenTempLeft(t, dir)
}

// TestStartReplacesInvalidToken 损坏/非法文件一律被替换为合法 token。
func TestStartReplacesInvalidToken(t *testing.T) {
	for name, bad := range map[string]string{
		"空文件":    "",
		"仅空白":    " \t\r\n",
		"非 hex":  "z" + strings.Repeat("a", 31),
		"31 位":   strings.Repeat("a", 31),
		"33 位":   strings.Repeat("a", 33),
		"大写 hex": strings.ToUpper(strings.Repeat("ab", 16)),
		"合法串带尾巴": strings.Repeat("a", 32) + "junk",
		"换行夹中间":  strings.Repeat("a", 16) + "\n" + strings.Repeat("a", 16),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			portFile := filepath.Join(dir, "zb.port")
			if err := os.WriteFile(TokenPath(portFile), []byte(bad), 0o600); err != nil {
				t.Fatal(err)
			}
			got := startOnce(t, portFile)
			if !isToken([]byte(got)) {
				t.Fatalf("损坏文件 %q 应被替换为合法 token，got %q", bad, got)
			}
			assertNoTokenTempLeft(t, dir)
		})
	}
}

// TestTokenWriteFailureLeavesNoPartialFile 写中途失败：目标文件保持原内容、
// 无临时文件残留——读端永远看不到半截 token。
func TestTokenWriteFailureLeavesNoPartialFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zb.token")
	const bad = "garbage"
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	// 注入「写到一半失败」：临时文件里留下半截内容后报错（非 Parallel：改包级 seam）。
	old := tokenTempWrite
	tokenTempWrite = func(f *os.File, tok string) error {
		if _, err := f.WriteString(tok[:8]); err != nil {
			return err
		}
		return errors.New("模拟磁盘写满")
	}
	t.Cleanup(func() { tokenTempWrite = old })
	if err := writeTokenFile(path); err == nil {
		t.Fatal("写中途失败应返回错误")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != bad {
		t.Fatalf("写失败后目标文件被改动: got %q, want %q", got, bad)
	}
	assertNoTokenTempLeft(t, dir)
}

// TestTokenRenameFailureCleansTemp 写完但 rename 被拒（目标是目录）：报错且
// 无临时文件残留。
func TestTokenRenameFailureCleansTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zb.token")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeTokenFile(path); err == nil {
		t.Fatal("目标为目录时 rename 应失败")
	}
	assertNoTokenTempLeft(t, dir)
}

// TestTokenPermTightened 文件恒 0600：复用分支（历史 0644 的合法文件）与
// 重写分支（损坏文件被替换）都要收敛。
func TestTokenPermTightened(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 由 ACL 管权限，权限位断言无意义")
	}
	for name, content := range map[string]string{
		"复用历史 0644 合法文件": testTokenGood,
		"重写损坏文件":         "garbage",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			portFile := filepath.Join(dir, "zb.port")
			if err := os.WriteFile(TokenPath(portFile), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			startOnce(t, portFile)
			fi, err := os.Stat(TokenPath(portFile))
			if err != nil {
				t.Fatal(err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("token 文件权限=%o，期望 600", perm)
			}
		})
	}
}

// TestEmptyTokenFileFailsClosed 空 token 的 fail-closed 不变量（loadToken/
// withWriteToken）：token 文件为空/仅空白时写接口恒 503——即使请求头
// X-ZB-Token 也是空（空对空不得放行）；对照：非空 token + 正确头=200、错误
// 头=401（证明 503 来自空 token 而非端点本身）。
func TestEmptyTokenFileFailsClosed(t *testing.T) {
	for name, content := range map[string]string{"空文件": "", "仅空白": " \r\n"} {
		t.Run(name, func(t *testing.T) {
			tokFile := filepath.Join(t.TempDir(), "zb.token")
			if err := os.WriteFile(tokFile, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(newTestAPITok(t, seedStore(t), tokFile, WithZCodeDB("")).Handler())
			defer ts.Close()
			for _, tc := range []struct {
				desc       string
				tok        string
				withHeader bool
			}{
				{"无 token 头", "", false},
				{"token 头为空串", "", true},
				{"token 头为空白", " ", true},
				{"token 头为任意值", "anything", true},
			} {
				code := postConfigStatus(t, ts.URL+"/api/statusbar/config", tc.tok, tc.withHeader)
				if code != http.StatusServiceUnavailable {
					t.Errorf("%s：空 token 文件下写接口应 503，got %d", tc.desc, code)
				}
			}
		})
	}
	t.Run("对照_非空 token", func(t *testing.T) {
		tokFile := filepath.Join(t.TempDir(), "zb.token")
		if err := os.WriteFile(tokFile, []byte("tok123\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(newTestAPITok(t, seedStore(t), tokFile, WithZCodeDB("")).Handler())
		defer ts.Close()
		if code := postConfigStatus(t, ts.URL+"/api/statusbar/config", "tok123", true); code != http.StatusOK {
			t.Fatalf("非空 token + 正确头应 200，got %d", code)
		}
		if code := postConfigStatus(t, ts.URL+"/api/statusbar/config", "wrong", true); code != http.StatusUnauthorized {
			t.Fatalf("非空 token + 错误头应 401，got %d", code)
		}
	})
}
