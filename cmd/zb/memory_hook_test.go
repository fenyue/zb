// memory_hook_test.go：inject 侧 MEMORY 自动压缩的 fail-open 契约（2026-11-28
// 记忆治理 B3）。全部假 HOME：超阈值文件在注入前被压缩且 stdout 仍严格单行
// 合法 JSON；压缩出错时注入输出不变（错误只落 stderr）。

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"zb/internal/memory"
)

// writeHookMemory 在假 HOME 下为 projectDir 建记忆索引并返回路径。
func writeHookMemory(t *testing.T, home, projectDir, content string) string {
	t.Helper()
	pid := memory.ProjectID(projectDir)
	if pid == "" {
		t.Fatalf("ProjectID(%s) 为空", projectDir)
	}
	dir := filepath.Join(home, ".zcode", "cli", "memories", "projects", pid, "memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建假记忆目录: %v", err)
	}
	path := filepath.Join(dir, "MEMORY.md")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写假记忆索引: %v", err)
	}
	return path
}

// decodeInjectSingleLine 断言 stdout 严格单行合法 JSON 并返回 additionalContext。
func decodeInjectSingleLine(t *testing.T, out string) string {
	t.Helper()
	line := strings.TrimRight(out, "\n")
	if strings.Contains(line, "\n") {
		t.Fatalf("inject 输出应严格单行 JSON: %.200q", out)
	}
	var decoded struct {
		AdditionalContext string `json:"additionalContext"`
	}
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatalf("inject 输出非合法 JSON: %v（%.200q）", err, out)
	}
	return decoded.AdditionalContext
}

// TestInjectCompactsProjectMemory 假 HOME 超阈值：注入输出仍为单行 JSON，
// 文件被压缩到目标以内并留备份。
func TestInjectCompactsProjectMemory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	proj := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatalf("建项目目录: %v", err)
	}
	path := writeHookMemory(t, home, proj, memoryCLIFixture(t))
	data := filepath.Join(t.TempDir(), "data")

	var injectErr error
	out := captureStdout(t, func() {
		injectErr = cmdInject([]string{"--data", data, "--dir", proj})
	})
	if injectErr != nil {
		t.Fatalf("inject 不应返回错误: %v", injectErr)
	}
	decodeInjectSingleLine(t, out)

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读压缩后记忆索引: %v", err)
	}
	if n := utf8.RuneCountInString(string(got)); n > memory.DefaultTargetChars {
		t.Fatalf("inject 未压缩到目标以内: %d 字符", n)
	}
	if baks, _ := filepath.Glob(path + ".bak-*"); len(baks) != 1 {
		t.Fatalf("压缩应留 1 个备份，实际 %d", len(baks))
	}
}

// TestInjectMemoryCompactErrorKeepsOutput 压缩出错（MEMORY.md 为目录，
// ReadFile 跨平台必败）：inject 输出与无此文件时逐字节一致，不报错、不退出
// 非零，错误只落 stderr 一行。
func TestInjectMemoryCompactErrorKeepsOutput(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	proj := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatalf("建项目目录: %v", err)
	}
	data := filepath.Join(t.TempDir(), "data")

	// 基线：该目录还没有记忆索引时的注入输出。
	baseline := captureStdout(t, func() {
		if err := cmdInject([]string{"--data", data, "--dir", proj}); err != nil {
			t.Fatalf("基线 inject: %v", err)
		}
	})

	pid := memory.ProjectID(proj)
	memPath := filepath.Join(home, ".zcode", "cli", "memories", "projects", pid, "memory", "MEMORY.md")
	if err := os.MkdirAll(memPath, 0o755); err != nil {
		t.Fatalf("目录占位 MEMORY.md: %v", err)
	}

	var injectErr error
	var stderr string
	out := captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			injectErr = cmdInject([]string{"--data", data, "--dir", proj})
		})
	})
	if injectErr != nil {
		t.Fatalf("压缩错误不得冒泡为 inject 错误: %v", injectErr)
	}
	decodeInjectSingleLine(t, out)
	if out != baseline {
		t.Fatalf("压缩错误改变了注入输出:\n baseline=%q\n actual  =%q", baseline, out)
	}
	if !strings.Contains(stderr, "zb inject memory compact: ") {
		t.Fatalf("压缩错误应在 stderr 留一行短注: %q", stderr)
	}
	if n := strings.Count(strings.TrimRight(stderr, "\n"), "\n"); n != 0 {
		t.Fatalf("stderr 短注应严格单行: %q", stderr)
	}
	if fi, err := os.Stat(memPath); err != nil || !fi.IsDir() {
		t.Fatalf("出错路径不得被改写（应仍是目录）: err=%v", err)
	}
}
