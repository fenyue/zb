package opensync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func syncTestHead(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD 失败: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestOpensyncConfigNoVerifyAndGofmt(t *testing.T) {
	t.Run("默认值与开启", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\n")

		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"]}`)
		cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.PushNoVerify || cfg.Gofmt {
			t.Fatalf("push_no_verify/gofmt 默认应为 false：%+v", cfg)
		}

		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"test_cmd":"go version","push_no_verify":true}`)
		cfg, err = LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig(push_no_verify): %v", err)
		}
		if !cfg.PushNoVerify || cfg.Gofmt {
			t.Fatalf("push_no_verify 应为 true、gofmt 应为 false：%+v", cfg)
		}

		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"gofmt":true}`)
		cfg, err = LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig(gofmt): %v", err)
		}
		if cfg.PushNoVerify || !cfg.Gofmt {
			t.Fatalf("gofmt 应为 true、push_no_verify 应为 false：%+v", cfg)
		}

		// 本地覆盖配置可逐字段覆盖。
		syncTestWrite(t, root, "opensync.local.json", `{"push_no_verify":false,"gofmt":true}`)
		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"test_cmd":"go version","push_no_verify":true}`)
		cfg, err = LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig(local 覆盖): %v", err)
		}
		if cfg.PushNoVerify || !cfg.Gofmt {
			t.Fatalf("本地覆盖应把 push_no_verify 关掉并打开 gofmt：%+v", cfg)
		}
	})

	t.Run("非法组合与非布尔拒绝", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\n")
		bad := []struct {
			name string
			body string
		}{
			{"跳过钩子却没有本地测试关卡", `{"open_repo":"repo","words_files":["words.txt"],"push_no_verify":true}`},
			{"push_no_verify 非布尔", `{"open_repo":"repo","words_files":["words.txt"],"push_no_verify":"yes"}`},
			{"gofmt 非布尔", `{"open_repo":"repo","words_files":["words.txt"],"gofmt":1}`},
		}
		for _, tc := range bad {
			t.Run(tc.name, func(t *testing.T) {
				syncTestWrite(t, root, "opensync.json", tc.body)
				if cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json")); err == nil {
					t.Fatalf("应校验失败但 LoadConfig 成功：%+v", cfg)
				}
			})
		}
		// gofmt 开启时即使 test_cmd 为空也允许（gofmt 是独立测试关卡）。
		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"push_no_verify":true,"gofmt":true}`)
		if _, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json")); err != nil {
			t.Fatalf("push_no_verify+gofmt 应允许：%v", err)
		}
	})
}

func TestOpensyncConfigSyncExclude(t *testing.T) {
	t.Run("默认表覆盖导出边界", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\n")
		syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
		cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		wantExcluded := []string{
			"task/x.md",
			"docs/HISTORY.md",
			"docs/OPENSOURCE-SYNC.md",
			"AGENTS.md",
			"README.md",
			"LEDGER.md",
			"MEMORY.md",
			"ops/opensync.json",
			"ops/audit/a.sh",
			"data/a.json",
			"secret/key.txt",
			"tmp/a.log",
			".zcode/a",
			".agents/skills/x/SKILL.md",
			".github/workflows/ci.yml",
			".gitignore",
			"scripts/portable_pack.py",
			"scripts/portable-template/a",
			"tools/vmagent/server.go",
		}
		for _, rel := range wantExcluded {
			if !syncExcluded(rel, cfg.Sync.Exclude) {
				t.Fatalf("默认排除表应排除 %q：%v", rel, cfg.Sync.Exclude)
			}
		}
		for _, rel := range []string{
			"main.go", "internal/opensync/sync.go", "docs2/a.md",
			"mytask/x.md", "scripts/other.py", "scripts/portable_pack.pyx",
			"tools/vmagent2/a.go",
		} {
			if syncExcluded(rel, cfg.Sync.Exclude) {
				t.Fatalf("默认排除表不应排除 %q：%v", rel, cfg.Sync.Exclude)
			}
		}
	})

	t.Run("配置整体替换与校验", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\n")
		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"sync":{"exclude":["custom\\","only.txt"]}}`)
		cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if !reflect.DeepEqual(cfg.Sync.Exclude, []string{"custom/", "only.txt"}) {
			t.Fatalf("sync.exclude 归一化不符：%v", cfg.Sync.Exclude)
		}
		if syncExcluded("task/x.md", cfg.Sync.Exclude) {
			t.Fatalf("配置给定后应整体替换默认表，不该再排除 task/")
		}
		if !syncExcluded("custom/a", cfg.Sync.Exclude) || !syncExcluded("only.txt", cfg.Sync.Exclude) {
			t.Fatalf("自定义排除表未生效：%v", cfg.Sync.Exclude)
		}
		if syncExcluded("only.txt/sub", cfg.Sync.Exclude) || syncExcluded("customx/a", cfg.Sync.Exclude) {
			t.Fatalf("自定义排除边界应精确：%v", cfg.Sync.Exclude)
		}

		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"sync":{"exclude":[]}}`)
		cfg, err = LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("空 exclude 应可加载：%v", err)
		}
		if len(cfg.Sync.Exclude) != 0 || syncExcluded("task/x.md", cfg.Sync.Exclude) {
			t.Fatalf("空 exclude 应整体替换为空表：%v", cfg.Sync.Exclude)
		}

		bad := []string{
			`"sync":{"exclude":["/tmp/x"]}`,
			`"sync":{"exclude":["C:/x"]}`,
			`"sync":{"exclude":["a/../b"]}`,
			`"sync":{"exclude":["  "]}`,
			`"sync":{"exclude":["."]}`,
			`"sync":{"bogus":[]}`,
		}
		for _, extra := range bad {
			t.Run(extra, func(t *testing.T) {
				syncTestWrite(t, root, "opensync.json",
					`{"open_repo":"repo","words_files":["words.txt"],`+extra+`}`)
				if cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json")); err == nil {
					t.Fatalf("应校验失败但 LoadConfig 成功：%+v", cfg)
				}
			})
		}
	})
}

func TestSyncDecideModify(t *testing.T) {
	ctx := context.Background()
	t.Run("直接替换", func(t *testing.T) {
		dec, err := decideModify(ctx, []byte("a\nb\n"), []byte("a\nb\n"), []byte("a\nc\n"))
		if err != nil {
			t.Fatal(err)
		}
		if dec.action != SyncActionApply || string(dec.content) != "a\nc\n" {
			t.Fatalf("ours 与 base 相同应直接替换 theirs：%+v", dec)
		}
	})
	t.Run("CRLF差异不误判冲突", func(t *testing.T) {
		// ours 仅行尾是 CRLF，统一成 LF 后与 base 相同：应直接替换而不是当改动。
		dec, err := decideModify(ctx, []byte("a\nb\n"), []byte("a\r\nb\r\n"), []byte("a\nc\n"))
		if err != nil {
			t.Fatal(err)
		}
		if dec.action != SyncActionApply || string(dec.content) != "a\nc\n" {
			t.Fatalf("仅行尾不同应视为未改动并直接替换：%+v", dec)
		}
	})
	t.Run("可合并", func(t *testing.T) {
		base := []byte("line1\nline2\nline3\n")
		ours := []byte("line1-open\r\nline2\nline3\n")
		theirs := []byte("line1\nline2\nline3-theirs\n")
		dec, err := decideModify(ctx, base, ours, theirs)
		if err != nil {
			t.Fatal(err)
		}
		if dec.action != SyncActionApply {
			t.Fatalf("无冲突三方合并应可自动处理：%+v", dec)
		}
		got := string(dec.content)
		if !strings.Contains(got, "line1-open\n") || !strings.Contains(got, "line3-theirs\n") {
			t.Fatalf("合并结果应含双方改动：%q", got)
		}
		if strings.Contains(got, "\r\n") || strings.Contains(got, "<<<<<<<") {
			t.Fatalf("合并结果应为 LF 且无冲突标记：%q", got)
		}
	})
	t.Run("冲突交人工", func(t *testing.T) {
		dec, err := decideModify(ctx, []byte("x\n"), []byte("ours\n"), []byte("theirs\n"))
		if err != nil {
			t.Fatal(err)
		}
		if dec.action != SyncActionManual || !strings.Contains(dec.reason, "冲突") {
			t.Fatalf("同区域改动应判冲突交人工：%+v", dec)
		}
	})
	t.Run("二进制交人工", func(t *testing.T) {
		base := []byte{0x00, 0x01, 0x02}
		ours := []byte{0x00, 0x01, 0x03}
		theirs := []byte{0x00, 0x02, 0x02}
		dec, err := decideModify(ctx, base, ours, theirs)
		if err != nil {
			t.Fatal(err)
		}
		if dec.action != SyncActionManual {
			t.Fatalf("开源仓改过的二进制应交人工：%+v", dec)
		}
		dec, err = decideModify(ctx, base, base, theirs)
		if err != nil {
			t.Fatal(err)
		}
		if dec.action != SyncActionApply || !bytes.Equal(dec.content, theirs) {
			t.Fatalf("开源仓未改的二进制应直接替换：%+v", dec)
		}
	})
}

func TestSyncDecideAddAndDelete(t *testing.T) {
	t.Run("新增目标已存在交人工", func(t *testing.T) {
		dec := decideAdd([]byte("new\n"), true)
		if dec.action != SyncActionManual {
			t.Fatalf("目标路径已存在应交人工：%+v", dec)
		}
	})
	t.Run("新增文本统一LF且二进制原样", func(t *testing.T) {
		dec := decideAdd([]byte("a\r\nb\r\n"), false)
		if dec.action != SyncActionApply || string(dec.content) != "a\nb\n" {
			t.Fatalf("新增文本应写 LF：%+v", dec)
		}
		bin := []byte{0x00, '\r', '\n'}
		dec = decideAdd(bin, false)
		if dec.action != SyncActionApply || !bytes.Equal(dec.content, bin) {
			t.Fatalf("新增二进制应原样保留：%+v", dec)
		}
	})
	t.Run("删除遇到本地改过交人工", func(t *testing.T) {
		dec := decideDelete([]byte("base\n"), []byte("local change\n"), true)
		if dec.action != SyncActionManual || dec.delete {
			t.Fatalf("开源仓改过的删除应交人工：%+v", dec)
		}
		// 仅 CRLF 差异不算本地改动。
		dec = decideDelete([]byte("base\n"), []byte("base\r\n"), true)
		if dec.action != SyncActionApply || !dec.delete {
			t.Fatalf("仅行尾不同的删除应可自动执行：%+v", dec)
		}
		dec = decideDelete([]byte("base\n"), nil, false)
		if dec.action != SyncActionManual {
			t.Fatalf("开源仓不存在的删除应交人工：%+v", dec)
		}
	})
}

// TestSyncRenameSplitsDeleteAdd 在临时双仓上端到端验证：重命名拆成删除+新增、// 导出边界文件不搬入开源仓、默认从 state.last_sync_from 取起点。
func TestSyncRenameSplitsDeleteAdd(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	internal := syncTestGitRepo(t, filepath.Join(root, "internal"))
	open := syncTestGitRepo(t, filepath.Join(root, "open"))
	syncTestGit(t, internal, "config", "commit.gpgsign", "false")
	syncTestGit(t, open, "config", "commit.gpgsign", "false")
	syncTestWrite(t, internal, "old.txt", "hello\r\n")
	syncTestWrite(t, open, "old.txt", "hello\n")
	syncTestWrite(t, internal, "docs/note.md", "v1\n")
	syncTestGit(t, internal, "add", "-A")
	syncTestGit(t, internal, "commit", "-q", "-m", "init")
	syncTestGit(t, open, "add", "-A")
	syncTestGit(t, open, "commit", "-q", "-m", "init")
	from := syncTestHead(t, internal)

	syncTestGit(t, internal, "mv", "old.txt", "new.txt")
	syncTestWrite(t, internal, "docs/note.md", "v2\n")
	syncTestGit(t, internal, "add", "-A")
	syncTestGit(t, internal, "commit", "-q", "-m", "rename and docs")
	to := syncTestHead(t, internal)

	syncTestWrite(t, internal, "ops/words.txt", "zzzneutralword\n")
	syncTestWrite(t, internal, "ops/opensync.json",
		`{"open_repo":"../../open","words_files":["words.txt"],"sync":{"exclude":["docs/","ops/"]}}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(internal, "ops", "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	var lines []string
	hooks := SyncHooks{Progress: func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}}
	rep, code := Sync(context.Background(), cfg, SyncOptions{From: from, To: to, Apply: true}, hooks)
	if code != 0 {
		t.Fatalf("rename 同步应成功 exit 0，得 %d rep=%+v lines=%q", code, rep, lines)
	}
	if !rep.Applied || rep.RolledBack {
		t.Fatalf("落地成功后 applied 应为 true、rolled_back 应为 false：%+v", rep)
	}
	var sawOld, sawNew bool
	for _, e := range rep.Entries {
		switch e.Path {
		case "old.txt":
			sawOld = e.Status == "D" && e.Action == SyncActionApply
		case "new.txt":
			sawNew = e.Status == "A" && e.Action == SyncActionApply
		case "docs/note.md":
			t.Fatalf("导出边界内被排除的 docs/ 不应出现在条目：%+v", e)
		}
	}
	if !sawOld || !sawNew {
		t.Fatalf("重命名应拆成 D old.txt 与 A new.txt：%+v", rep.Entries)
	}
	if _, err := os.Stat(filepath.Join(open, "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("重命名旧路径应从开源仓删除: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(open, "new.txt"))
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("重命名新路径应写入 LF 内容: %q err=%v", data, err)
	}
	// state 应记录 last_sync_from=to；把开源仓落地结果提交后再跑一次，不传
	// --from 也能默认从 state 取起点并报告无需同步。
	var st State
	stateData, err := os.ReadFile(statePath(cfg))
	if err != nil || json.Unmarshal(stateData, &st) != nil || st.LastSyncFrom != to {
		t.Fatalf("state 应记录 last_sync_from=%s：file=%q err=%v", to, stateData, err)
	}
	syncTestGit(t, open, "add", "-A")
	syncTestGit(t, open, "commit", "-q", "-m", "sync")
	rep2, code2 := Sync(context.Background(), cfg, SyncOptions{}, hooks)
	if code2 != 0 || len(rep2.Entries) != 0 || !strings.Contains(strings.Join(lines, "\n"), "无需同步") {
		t.Fatalf("再次同步应默认从 last_sync_from 起且无需同步：code=%d rep=%+v", code2, rep2)
	}
}

func TestHasPrePushHookDefaultAndCoreHooksPath(t *testing.T) {
	syncTestEnv(t)
	repo := syncTestGitRepo(t, filepath.Join(t.TempDir(), "repo"))
	ctx := context.Background()
	if hasPrePushHook(ctx, repo) {
		t.Fatalf("空仓库不应检测到 pre-push 钩子")
	}
	writeHook := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	defaultHook := filepath.Join(repo, ".git", "hooks", "pre-push")
	writeHook(defaultHook)
	if !hasPrePushHook(ctx, repo) {
		t.Fatalf("默认 hooks 目录下的 pre-push 应被检测到")
	}
	if err := os.Remove(defaultHook); err != nil {
		t.Fatal(err)
	}

	syncTestGit(t, repo, "config", "core.hooksPath", ".githooks")
	if hasPrePushHook(ctx, repo) {
		t.Fatalf("core.hooksPath 下没有 pre-push 时不应误报")
	}
	writeHook(filepath.Join(repo, ".githooks", "pre-push"))
	if !hasPrePushHook(ctx, repo) {
		t.Fatalf("core.hooksPath 指向目录下的 pre-push 应被检测到")
	}
}
