package opensync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestConfigNewFieldsValidationAndDefaults(t *testing.T) {
	t.Run("默认值与路径归一化", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\n")
		syncTestWrite(t, root, "opensync.json",
			`{"open_repo":"repo","words_files":["words.txt"],"accepted_hits":[{"path":"docs\\a.txt","pattern":"keep","why":"why"}]}`)
		cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.TestTimeoutSec != defaultTestTimeoutSec {
			t.Fatalf("test_timeout_sec 默认应为 %d，得 %d", defaultTestTimeoutSec, cfg.TestTimeoutSec)
		}
		if cfg.Credentials.SSHProgram != defaultSSHProgram {
			t.Fatalf("credentials.ssh_program 默认应为 %q，得 %q", defaultSSHProgram, cfg.Credentials.SSHProgram)
		}
		if len(cfg.AcceptedHits) != 1 || cfg.AcceptedHits[0].Path != "docs/a.txt" {
			t.Fatalf("accepted_hits 路径归一化不符：%+v", cfg.AcceptedHits)
		}
		if len(cfg.acceptedHits) != 1 {
			t.Fatalf("accepted_hits 未编译：%d", len(cfg.acceptedHits))
		}
	})

	t.Run("非法配置", func(t *testing.T) {
		syncTestEnv(t)
		root := t.TempDir()
		syncTestGitRepo(t, filepath.Join(root, "repo"))
		syncTestWrite(t, root, "words.txt", "validword\n")
		cases := []struct {
			name  string
			extra string
		}{
			{"accepted path 绝对路径", `"accepted_hits":[{"path":"/tmp/a.txt","pattern":"x"}]`},
			{"accepted path 盘符", `"accepted_hits":[{"path":"C:/a.txt","pattern":"x"}]`},
			{"accepted path 含 ..", `"accepted_hits":[{"path":"a/../b.txt","pattern":"x"}]`},
			{"accepted pattern 非法", `"accepted_hits":[{"path":"a.txt","pattern":"("}]`},
			{"accepted pattern 为空", `"accepted_hits":[{"path":"a.txt","pattern":"   "}]`},
			{"test_timeout_sec 为负", `"test_timeout_sec":-1`},
			{"ssh_program 含引号", `"credentials":{"ssh_program":"ssh\"bad"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				syncTestWrite(t, root, "opensync.json",
					fmt.Sprintf(`{"open_repo":"repo","words_files":["words.txt"],%s}`, tc.extra))
				if cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json")); err == nil {
					t.Fatalf("应校验失败但 LoadConfig 成功：%+v", cfg)
				}
			})
		}
	})
}

func TestAcceptedHitExemptsConfigPattern(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestWrite(t, repo, "p.txt", "KEEP TOKEN123\nother TOKEN456\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestWrite(t, root, "words.txt", "validword\n")
	syncTestWrite(t, root, "opensync.json",
		`{"open_repo":"repo","words_files":["words.txt"],`+
			`"extra_patterns":[{"pattern":"TOKEN[0-9]+","why":"令牌"}],`+
			`"accepted_hits":[{"path":"p.txt","pattern":"KEEP","why":"既有"}]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res.Accepted != 1 || len(res.Hits) != 1 {
		t.Fatalf("配置模式豁免结果不符：accepted=%d hits=%+v", res.Accepted, res.Hits)
	}
	if res.Hits[0].Line != 2 || res.Hits[0].Kind != KindPattern {
		t.Fatalf("未豁免行应照报：%+v", res.Hits[0])
	}
}

func TestStrategyOrderStateAndCorruptState(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{
		ConfigDir:  dir,
		Strategies: []string{StrategyDirect, StrategyProxy, StrategySSH},
	}
	if got := strategyOrder(cfg); !reflect.DeepEqual(got, []string{StrategyDirect, StrategyProxy, StrategySSH}) {
		t.Fatalf("无 state 时应按配置顺序：%v", got)
	}
	writeState(cfg, StrategySSH)
	raw, err := os.ReadFile(statePath(cfg))
	if err != nil {
		t.Fatalf("读 state: %v", err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("state 非法 JSON: %v", err)
	}
	if st.LastOKStrategy != StrategySSH || st.At == "" {
		t.Fatalf("state 内容不符：%+v", st)
	}
	if got := strategyOrder(cfg); !reflect.DeepEqual(got, []string{StrategySSH, StrategyDirect, StrategyProxy}) {
		t.Fatalf("上次成功路线应排第一：%v", got)
	}
	if err := os.WriteFile(statePath(cfg), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := strategyOrder(cfg); !reflect.DeepEqual(got, []string{StrategyDirect, StrategyProxy, StrategySSH}) {
		t.Fatalf("state 损坏应被忽略：%v", got)
	}
	if err := os.WriteFile(statePath(cfg), []byte(`{"last_ok_strategy":"ftp","at":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := strategyOrder(cfg); !reflect.DeepEqual(got, []string{StrategyDirect, StrategyProxy, StrategySSH}) {
		t.Fatalf("state 中未知路线应被忽略：%v", got)
	}
}

func TestPushRejectsWhitespaceMessageWithoutCommit(t *testing.T) {
	rep, code := Push(context.Background(), &Config{}, PushOptions{Message: "   "}, PushHooks{})
	if code != 2 || rep.OK || rep.StepStopped != StepUsage {
		t.Fatalf("空白 --message 不给 --commit 库层也应拒绝 exit 2：code=%d rep=%+v", code, rep)
	}
}

func TestPushDryRunReportsCheckWithoutMutating(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestWrite(t, repo, "README.md", "hello\n")
	syncTestGit(t, repo, "add", "-A")
	syncTestWrite(t, root, "words.txt", "validword\n")
	syncTestWrite(t, root, "opensync.json",
		`{"open_repo":"repo","words_files":["words.txt"],`+
			`"test_cmd":"echo should-not-run > should-not-exist.txt",`+
			`"strategies":["proxy","direct"]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	var lines []string
	collect := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	rep, code := Push(context.Background(), cfg, PushOptions{DryRun: true}, PushHooks{Progress: collect})
	if code != 0 || !rep.OK || !rep.DryRun || rep.Check == nil || len(rep.Check.Hits) != 0 {
		t.Fatalf("dry-run 干净仓库应 exit 0：code=%d rep=%+v", code, rep)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"[dry-run] 开源仓:", "[dry-run] 远端:", "[dry-run] 分支:", "[dry-run] 路线顺序:",
		"[dry-run] 测试命令:", "[dry-run] 私钥路径:", "[dry-run] 代理地址:",
		"[dry-run] 跳过路线 proxy: 未配置 proxy",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("dry-run 输出缺 %q：%q", want, joined)
		}
	}
	if _, err := os.Stat(statePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不应写 state：%v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "should-not-exist.txt")); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不应运行 test_cmd：%v", err)
	}

	// 让已跟踪文件命中词表：dry-run 退出码应跟 check 一致为 2，且仍不写 state。
	syncTestWrite(t, repo, "README.md", "validword\n")
	rep2, code2 := Push(context.Background(), cfg, PushOptions{DryRun: true}, PushHooks{Progress: collect})
	if code2 != 2 || rep2.OK || rep2.Check == nil || len(rep2.Check.Hits) == 0 {
		t.Fatalf("dry-run 有命中应 exit 2：code=%d rep=%+v", code2, rep2)
	}
	if _, err := os.Stat(statePath(cfg)); !os.IsNotExist(err) {
		t.Fatalf("dry-run 有命中时也不应写 state：%v", err)
	}
}
