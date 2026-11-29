package main

// progress CLI 端到端测试（2026-11-28 M2/M3）：真实 flag 解析 + 临时 git
// 仓库/数据根，覆盖证据门退出码、list/show JSON、sync 幂等与 inject 注入
// fail-open。复用 exp_cli_test.go 的临时仓库助手（同包）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/ledger"
)

// progressCLIJSON 解析 list/show 的 JSON 输出。
func progressCLIJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &v); err != nil {
		t.Fatalf("JSON 解析失败: %v\n%s", err, out)
	}
	return v
}

// TestProgressCLIEndToEnd 证据门退出码 + list/show JSON。
func TestProgressCLIEndToEnd(t *testing.T) {
	repo := expNewRepo(t)
	head := strings.TrimSpace(expTestGit(t, repo, "rev-parse", "HEAD"))
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	addArgs := func(extra ...string) []string {
		return append(append([]string{"add"}, extra...), base...)
	}

	// doing 无证据通过。
	var rc int
	_ = captureStdout(t, func() {
		rc = cmdProgress(addArgs("--slug", "cli-doing", "--status", "doing", "--summary", "进行中"))
	})
	if rc != 0 {
		t.Fatalf("doing 应成功，rc=%d", rc)
	}

	// done 无 commit → exit 2 + 文案。
	var stderr string
	rc = -1
	_ = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			rc = cmdProgress(addArgs("--slug", "cli-done", "--status", "done"))
		})
	})
	if rc != 2 || !strings.Contains(stderr, "done 必须提供 --commit") {
		t.Fatalf("done 无 commit 应 exit 2 且提示，rc=%d stderr=%q", rc, stderr)
	}

	// 假 commit → exit 2 + 文案。
	rc = -1
	stderr = ""
	_ = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			rc = cmdProgress(addArgs("--slug", "cli-done", "--status", "done", "--commit", "deadbeef"))
		})
	})
	if rc != 2 || !strings.Contains(stderr, "不是真实 commit") {
		t.Fatalf("假 commit 应 exit 2 且提示，rc=%d stderr=%q", rc, stderr)
	}

	// task 不存在 → exit 2。
	rc = -1
	stderr = ""
	_ = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			rc = cmdProgress(addArgs("--slug", "cli-task", "--status", "doing", "--task", "task/nope.md"))
		})
	})
	if rc != 2 || !strings.Contains(stderr, "task 文件不存在") {
		t.Fatalf("task 不存在应 exit 2 且提示，rc=%d stderr=%q", rc, stderr)
	}

	// 真 commit + 真 task → 0。
	if err := os.MkdirAll(filepath.Join(repo, "task"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "task", "2026-11-28-plan.md"), []byte("# plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc = -1
	_ = captureStdout(t, func() {
		rc = cmdProgress(addArgs("--slug", "cli-done", "--status", "done",
			"--commit", head, "--task", "task/2026-11-28-plan.md", "--summary", "已完成"))
	})
	if rc != 0 {
		t.Fatalf("真实证据应成功，rc=%d", rc)
	}

	// list --json：合法 JSON 数组，同 slug 只留最新（2 条）。
	out := captureStdout(t, func() {
		if code := cmdProgress(append([]string{"list", "--json"}, base...)); code != 0 {
			t.Fatalf("list 应成功，rc=%d", code)
		}
	})
	entries := progressCLIJSON[[]ledger.ProgressEntry](t, out)
	if len(entries) != 2 {
		t.Fatalf("应有 2 条当前状态，得 %+v", entries)
	}
	bySlug := map[string]ledger.ProgressEntry{}
	for _, e := range entries {
		bySlug[e.Slug] = e
	}
	if e := bySlug["cli-done"]; e.Status != ledger.ProgressDone || e.Commit != head || e.Task != "task/2026-11-28-plan.md" {
		t.Fatalf("cli-done 字段不符: %+v head=%q", e, head)
	}

	// list --status done 只命中 done（不含 doing）。
	out = captureStdout(t, func() {
		if code := cmdProgress(append([]string{"list", "--status", "done", "--json"}, base...)); code != 0 {
			t.Fatalf("list --status done 应成功")
		}
	})
	doneOnly := progressCLIJSON[[]ledger.ProgressEntry](t, out)
	if len(doneOnly) != 1 || doneOnly[0].Slug != "cli-done" {
		t.Fatalf("--status done 结果不符: %+v", doneOnly)
	}

	// show --json（flag 在位置参数之后也必须解析）。
	out = captureStdout(t, func() {
		if code := cmdProgress(append([]string{"show", "cli-done", "--json"}, base...)); code != 0 {
			t.Fatalf("show 应成功")
		}
	})
	one := progressCLIJSON[ledger.ProgressEntry](t, out)
	if one.Slug != "cli-done" || one.Status != ledger.ProgressDone {
		t.Fatalf("show 结果不符: %+v", one)
	}

	// show 不存在 → exit 2。
	rc = cmdProgress(append([]string{"show", "no-such"}, base...))
	if rc != 2 {
		t.Fatalf("show 不存在应 exit 2，得 %d", rc)
	}
}

// TestProgressCLIListEmptyJSON 空库输出合法 JSON 数组（[] 而非 null）。
func TestProgressCLIListEmptyJSON(t *testing.T) {
	repo := t.TempDir()
	data := filepath.Join(t.TempDir(), "data")
	out := captureStdout(t, func() {
		if code := cmdProgress([]string{"list", "--json", "--dir", repo, "--data", data}); code != 0 {
			t.Fatalf("空库 list 应成功")
		}
	})
	entries := progressCLIJSON[[]ledger.ProgressEntry](t, out)
	if len(entries) != 0 {
		t.Fatalf("空库应返回空数组，得 %+v", entries)
	}
}

// TestProgressCLISyncIdempotent 真实 AGENTS.md：dry-run 不写、两次 sync 逐字节
// 相等且只动标记块。
func TestProgressCLISyncIdempotent(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	base := []string{"--dir", repo, "--data", data}
	if rc := cmdProgress(append([]string{"add", "--slug", "sync-a", "--status", "doing", "--summary", "同步任务"}, base...)); rc != 0 {
		t.Fatalf("add 失败 rc=%d", rc)
	}
	agents := filepath.Join(repo, "AGENTS.md")
	src := "# 项目\n\n## 进度指针\n\n（说明段）\n\n历史批次（一行一段）：\n- old\n\n## 其他\nkeep\n"
	if err := os.WriteFile(agents, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	// dry-run：打印块，不写盘。
	out := captureStdout(t, func() {
		if rc := cmdProgress(append([]string{"sync", "--dry-run"}, base...)); rc != 0 {
			t.Fatalf("sync --dry-run 应成功")
		}
	})
	if !strings.Contains(out, ledger.ProgressBeginMarker) || !strings.Contains(out, "同步任务") {
		t.Fatalf("dry-run 应打印标记块: %q", out)
	}
	if data, err := os.ReadFile(agents); err != nil || string(data) != src {
		t.Fatalf("dry-run 不得写盘: err=%v", err)
	}

	// 真实 sync ×2：第二次无变化且逐字节相等。
	if rc := cmdProgress(append([]string{"sync"}, base...)); rc != 0 {
		t.Fatalf("sync 应成功")
	}
	first, err := os.ReadFile(agents)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(first), ledger.ProgressBeginMarker) || !strings.Contains(string(first), "同步任务") {
		t.Fatalf("sync 后标记块缺失:\n%s", string(first))
	}
	if !strings.Contains(string(first), "## 其他\nkeep") || !strings.Contains(string(first), "- old") {
		t.Fatalf("标记块外内容应保留:\n%s", string(first))
	}
	out = captureStdout(t, func() {
		if rc := cmdProgress(append([]string{"sync"}, base...)); rc != 0 {
			t.Fatalf("第二次 sync 应成功")
		}
	})
	if !strings.Contains(out, "无变更") {
		t.Fatalf("第二次 sync 应报告无变更: %q", out)
	}
	second, err := os.ReadFile(agents)
	if err != nil {
		t.Fatal(err)
	}
	if string(second) != string(first) {
		t.Fatalf("两次 sync 应逐字节相等")
	}
}

// TestInjectProgressBlockFailOpen：注入含进度表；删库后同命令 rc 不变且无进度块；
// stdout 严格单行 JSON。
func TestInjectProgressBlockFailOpen(t *testing.T) {
	repo := expNewRepo(t)
	data := filepath.Join(t.TempDir(), "data")
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddProgressChecked(repo, ledger.ProgressEntry{
		Slug: "inject-a", Status: ledger.ProgressDoing, Summary: "注入进度",
	}, ""); err != nil {
		st.Close()
		t.Fatalf("预置进度失败: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	injectOnce := func() string {
		out := captureStdout(t, func() {
			runInjectSafe([]string{"--data", data, "--dir", repo})
		})
		if n := strings.Count(strings.TrimRight(out, "\n"), "\n"); n != 0 {
			t.Fatalf("stdout 应严格单行 JSON，得 %d 换行: %q", n, out)
		}
		var decoded struct {
			AdditionalContext string `json:"additionalContext"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &decoded); err != nil {
			t.Fatalf("stdout 不是合法 JSON: %v\n%s", err, out)
		}
		return decoded.AdditionalContext
	}

	ctx := injectOnce()
	if !strings.Contains(ctx, "进度台账") || !strings.Contains(ctx, "注入进度") {
		t.Fatalf("注入应含进度表: %q", ctx)
	}

	// 删库：同命令成功（fail-open）且无进度块。
	dbPath := ledger.DBPath(data, repo)
	if err := os.Remove(dbPath); err != nil {
		t.Fatal(err)
	}
	ctx = injectOnce()
	if strings.Contains(ctx, "进度台账") || strings.Contains(ctx, "注入进度") {
		t.Fatalf("db 缺失时不得注入进度块: %q", ctx)
	}
}
