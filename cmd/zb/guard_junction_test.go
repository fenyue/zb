package main

// guard_junction_test.go：批次 D junction 写穿 guardRun 壳层端到端（真实
// mklink /J + 真实 guardRun 进程核）——写穿 deny（exit 2+文案）、junction
// 指向项目内放行（exit 0 空 stdout）、项目内新建文件放行（零回归）。
// 非 Windows/建联失败环境 skip 并注明（junction 为 Windows 特性）。

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"zb/internal/guard"
)

func mklinkJCmd(t *testing.T, link, target string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junction 为 Windows 特性，非 Windows 环境跳过")
	}
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J 建联接失败（环境不支持），跳过：%v：%s", err, string(out))
	}
}

func guardStdin(t *testing.T, tool, filePath string, proj string) (code int, stdout, stderr string) {
	t.Helper()
	in, err := json.Marshal(map[string]any{
		"tool_name": tool,
		"tool_input": map[string]any{
			"file_path": filePath,
			"content":   "x",
		},
		"cwd": proj,
	})
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	var outBuf, errBuf strings.Builder
	code = guardRun([]string{"--dir", proj}, strings.NewReader(string(in)), &outBuf, &errBuf, guard.AnalyzeSession)
	return code, outBuf.String(), errBuf.String()
}

func TestGuardRunJunctionWriteThroughE2E(t *testing.T) {
	base := t.TempDir()
	proj := filepath.Join(base, "proj")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{proj, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("建夹具目录: %v", err)
		}
	}
	jOut := filepath.Join(proj, "jout")
	mklinkJCmd(t, jOut, outside)

	// 写穿：文本上项目内、物理上项目外 → exit 2 + 写穿文案。
	code, stdout, stderr := guardStdin(t, "Write", jOut+`\x.txt`, proj)
	if code != 2 || !strings.Contains(stderr, "目录联接") {
		t.Fatalf("junction 写穿应 exit 2+写穿文案: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout != "" {
		t.Fatalf("deny 出口不得走 stdout ask 通道: %q", stdout)
	}

	// 正常项目内新建文件：零回归（exit 0 + allowOut JSON，三策第二条契约）。
	code, stdout, stderr = guardStdin(t, "Write", filepath.Join(proj, "ok.txt"), proj)
	if code != 0 || !strings.Contains(stdout, `"permissionDecision":"allow"`) {
		t.Fatalf("项目内写应放行+allow JSON: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
