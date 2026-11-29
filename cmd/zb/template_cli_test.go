// template CLI 端到端测试（2026-11-29 M2）：真实 flag 解析 + 临时目录落盘。
// 覆盖 init 内容一致/幂等拒写/--force 覆盖/未知名/--dir 缺省 cwd/probe 文件名。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"zb/internal/templates"
)

// probeFileRe 探针默认落位命名契约（时间戳防同名互撞）。
var probeFileRe = regexp.MustCompile(`^probe-\d{8}-\d{6}\.py$`)

func runTemplateCLI(t *testing.T, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			rc = cmdTemplate(args)
		})
	})
	return rc, stdout, stderr
}

func TestTemplateCLIListShow(t *testing.T) {
	rc, out, errOut := runTemplateCLI(t, "list")
	if rc != 0 {
		t.Fatalf("list rc=%d stderr=%q", rc, errOut)
	}
	for _, name := range []string{"plan", "probe", "knowledge", "memory"} {
		if !strings.Contains(out, name) {
			t.Fatalf("list 输出缺 %q：%q", name, out)
		}
	}

	rc, out, errOut = runTemplateCLI(t, "show", "plan")
	if rc != 0 {
		t.Fatalf("show plan rc=%d stderr=%q", rc, errOut)
	}
	if out != string(templates.MustGet("plan")) {
		t.Fatal("show 输出应与 embed 正文逐字节一致")
	}
}

func TestTemplateCLIInitPlan(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "task", "_TEMPLATE.md")

	rc, out, errOut := runTemplateCLI(t, "init", "plan", "--dir", dir)
	if rc != 0 {
		t.Fatalf("init plan rc=%d stderr=%q", rc, errOut)
	}
	if !strings.Contains(out, target) {
		t.Fatalf("init 输出应含落盘路径 %q：%q", target, out)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("落盘文件不可读: %v", err)
	}
	if !bytes.Equal(got, templates.MustGet("plan")) {
		t.Fatal("落盘内容与 embed plan 不一致")
	}

	// 二次 init：exit 2 且不覆盖（先改内容证明未被写回）。
	junk := []byte("# 用户自填模板\n")
	if err := os.WriteFile(target, junk, 0o644); err != nil {
		t.Fatal(err)
	}
	rc, _, errOut = runTemplateCLI(t, "init", "plan", "--dir", dir)
	if rc != 2 {
		t.Fatalf("二次 init rc=%d want 2（stderr=%q）", rc, errOut)
	}
	if !strings.Contains(errOut, "目标已存在") || !strings.Contains(errOut, target) {
		t.Fatalf("二次 init stderr 应提示既有路径：%q", errOut)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, junk) {
		t.Fatal("未加 --force 不得覆盖既有文件")
	}

	// --force 覆盖回内置内容。
	rc, _, errOut = runTemplateCLI(t, "init", "plan", "--dir", dir, "--force")
	if rc != 0 {
		t.Fatalf("--force init rc=%d stderr=%q", rc, errOut)
	}
	after, err = os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, templates.MustGet("plan")) {
		t.Fatal("--force 应覆盖为内置 plan 内容")
	}
}

func TestTemplateCLIInitProbe(t *testing.T) {
	dir := t.TempDir()
	rc, _, errOut := runTemplateCLI(t, "init", "probe", "--dir", dir)
	if rc != 0 {
		t.Fatalf("init probe rc=%d stderr=%q", rc, errOut)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "tmp"))
	if err != nil {
		t.Fatalf("tmp 目录未创建: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("tmp 下应恰有 1 个探针文件，得 %d", len(entries))
	}
	name := entries[0].Name()
	if !probeFileRe.MatchString(name) {
		t.Fatalf("探针文件名 %q 不符合 probe-<yyyymmdd-HHMMSS>.py 契约", name)
	}
	got, err := os.ReadFile(filepath.Join(dir, "tmp", name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, templates.MustGet("probe")) {
		t.Fatal("探针落盘内容与 embed 不一致")
	}
}

// TestTemplateCLIInitDefaultsToCwd --dir 缺省当前工作目录。
func TestTemplateCLIInitDefaultsToCwd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	rc, _, errOut := runTemplateCLI(t, "init", "knowledge")
	if rc != 0 {
		t.Fatalf("init knowledge rc=%d stderr=%q", rc, errOut)
	}
	got, err := os.ReadFile(filepath.Join(dir, "knowledge", "_TEMPLATE.md"))
	if err != nil {
		t.Fatalf("缺省 cwd 落位错误: %v", err)
	}
	if !bytes.Equal(got, templates.MustGet("knowledge")) {
		t.Fatal("knowledge 落盘内容与 embed 不一致")
	}
}

func TestTemplateCLIUnknownName(t *testing.T) {
	for _, args := range [][]string{
		{"init", "no-such", "--dir", t.TempDir()},
		{"show", "no-such"},
	} {
		rc, out, errOut := runTemplateCLI(t, args...)
		if rc != 2 {
			t.Fatalf("%v rc=%d want 2（stdout=%q stderr=%q）", args, rc, out, errOut)
		}
		for _, name := range []string{"plan", "probe", "knowledge", "memory"} {
			if !strings.Contains(errOut, name) {
				t.Fatalf("%v stderr 应列合法名 %q：%q", args, name, errOut)
			}
		}
	}
}
