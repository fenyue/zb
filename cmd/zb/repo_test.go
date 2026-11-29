// repo_test.go：sync-push/pull 的 repo 缺省解析（git 根查找）单测。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindGitRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := findGitRoot(deep)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(got) != filepath.Clean(root) {
		t.Fatalf("git 根=%s 期望 %s", got, root)
	}

	// 无 .git 的独立树 → 报错并提示 --repo。
	lonely := filepath.Join(t.TempDir(), "x")
	if err := os.MkdirAll(lonely, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := findGitRoot(lonely); err == nil || !strings.Contains(err.Error(), "--repo") {
		t.Fatalf("无 .git 应报错并提示 --repo，得 %v", err)
	}
}

func TestResolveRepo(t *testing.T) {
	repo := t.TempDir()
	// 显式 --repo 优先（不依赖 exe 位置）。
	got, err := resolveRepo(repo, t.TempDir())
	if err != nil || filepath.Clean(got) != filepath.Clean(repo) {
		t.Fatalf("显式 repo=%s err=%v 期望 %s", got, err, repo)
	}
	// 缺省走 exe 目录向上的 git 根。
	withGit := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withGit, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(withGit, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = resolveRepo("", sub)
	if err != nil || filepath.Clean(got) != filepath.Clean(withGit) {
		t.Fatalf("缺省 repo=%s err=%v 期望 %s", got, err, withGit)
	}
}
