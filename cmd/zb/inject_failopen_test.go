// inject_failopen_test.go：inject 进程级 fail-open（修复 1）——Store 打不开
// 等一切 cmdInject 内部错误，经 runInjectSafe 兜底后 stdout 仍是与成功路径
// 同构的单行空 JSON、stderr 一行 degraded 短注、函数正常返回（main 落到
// exit 0，绝不 exit 1 干扰 ZCode 启动）。
package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureStderr 捕获 fn 期间的 stderr 输出（同 captureStdout 形态）。
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = old
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInjectFailOpenDegraded(t *testing.T) {
	// 可达错误点：--data 指向普通文件（非目录）→ store.Open 必败（跨平台
	// ENOTDIR 语义：在文件下建库文件恒失败）。
	bad := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(bad, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr string
	out := captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			// 正常返回=exit 0 语义；panic/死循环在此直接暴露。
			runInjectSafe([]string{"--data", bad, "--dir", t.TempDir()})
		})
	})
	if n := strings.Count(strings.TrimRight(out, "\n"), "\n"); n != 0 {
		t.Fatalf("降级输出应严格单行 JSON，得 %d 个换行: %q", n, out)
	}
	var decoded struct {
		AdditionalContext string `json:"additionalContext"`
	}
	if err := json.Unmarshal([]byte(strings.TrimRight(out, "\n")), &decoded); err != nil || decoded.AdditionalContext != "" {
		t.Fatalf("降级输出应同构空 JSON: %q err=%v", out, err)
	}
	if !strings.HasPrefix(stderr, "zb inject degraded: ") || strings.Count(strings.TrimRight(stderr, "\n"), "\n") != 0 {
		t.Fatalf("stderr 应为一行 degraded 短注: %q", stderr)
	}
}
