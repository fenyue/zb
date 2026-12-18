package opensync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"zb/internal/guard"
)

func syncTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(EnvConfigPath, "")
	t.Setenv(EnvOpenRepo, "")
	t.Setenv(EnvProxy, "")
	t.Setenv(EnvSSHKey, "")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return home
}

func syncTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, out)
	}
}

func syncTestGitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	syncTestGit(t, dir, "init", "-q")
	syncTestGit(t, dir, "config", "user.email", "t@example.com")
	syncTestGit(t, dir, "config", "user.name", "t")
	return dir
}

func syncTestWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func syncTestSecret(t *testing.T) string {
	t.Helper()
	s := "sk-" + "ab12cd34ef56gh78ij90kl12"
	if len(guard.FindSecretHits(s)) == 0 {
		t.Fatal("夹具密钥串未被 guard.FindSecretHits 命中")
	}
	return s
}

func syncTestDrive(t *testing.T) string {
	t.Helper()
	drive := filepath.VolumeName(t.TempDir())
	if drive == "" {
		drive = string(rune('C')) + ":"
	}
	return drive
}

func TestConfigDiscoveryLayersAndPaths(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestGitRepo(t, filepath.Join(root, "repo2"))
	syncTestWrite(t, root, "words.txt", "sampleword\n")
	opsDir := filepath.Join(root, "ops")
	syncTestWrite(t, opsDir, "opensync.json", `{
  "open_repo": "../repo",
  "open_branch": "base-branch",
  "words_files": ["../words.txt"],
  "proxy": "http://base-proxy",
  "push_timeout_sec": 30
}`)
	syncTestWrite(t, opsDir, "opensync.local.json", `{
  "open_branch": "local-branch",
  "credentials": {"ssh_key": "../id_local"}
}`)
	t.Setenv(EnvOpenRepo, "../repo2")
	t.Setenv(EnvProxy, "http://env-proxy")
	t.Setenv(EnvSSHKey, "../id_env")
	deep := filepath.Join(root, "sub", "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(deep)

	cfg, err := LoadConfig(context.Background(), "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ConfigPath != filepath.Clean(filepath.Join(opsDir, "opensync.json")) {
		t.Fatalf("配置发现路径不符：%s", cfg.ConfigPath)
	}
	if cfg.OpenRepo != filepath.Clean(filepath.Join(root, "repo2")) {
		t.Fatalf("环境变量 open_repo 覆盖不符：%s", cfg.OpenRepo)
	}
	if cfg.OpenRemote != "origin" || cfg.OpenBranch != "local-branch" {
		t.Fatalf("open_remote/open_branch 不符：%q/%q", cfg.OpenRemote, cfg.OpenBranch)
	}
	if cfg.Proxy != "http://env-proxy" {
		t.Fatalf("proxy 环境变量覆盖不符：%q", cfg.Proxy)
	}
	if cfg.PushTimeoutSec != 30 {
		t.Fatalf("push_timeout_sec 应保留底配置 30，得 %d", cfg.PushTimeoutSec)
	}
	if len(cfg.Strategies) != 3 || cfg.Strategies[0] != "direct" || cfg.Strategies[1] != "proxy" || cfg.Strategies[2] != "ssh" {
		t.Fatalf("strategies 缺省不符：%v", cfg.Strategies)
	}
	if cfg.Credentials.SSHKey != filepath.Clean(filepath.Join(root, "id_env")) {
		t.Fatalf("ssh_key 环境变量覆盖不符：%s", cfg.Credentials.SSHKey)
	}
	if len(cfg.WordsFiles) != 1 || cfg.WordsFiles[0] != filepath.Clean(filepath.Join(root, "words.txt")) {
		t.Fatalf("words_files 相对配置目录解析不符：%v", cfg.WordsFiles)
	}
	if len(cfg.words) != 1 || cfg.words[0].Display != "sampleword" {
		t.Fatalf("词表未加载：%+v", cfg.words)
	}
}

func TestConfigExplicitArbitraryNameAndTilde(t *testing.T) {
	syncTestEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	syncTestGitRepo(t, filepath.Join(root, "repo"))
	syncTestWrite(t, home, "homewords.txt", "homeword\n")
	confDir := filepath.Join(root, "conf")
	syncTestWrite(t, confDir, "custom-config.json",
		`{"open_repo":"../repo","words_files":["~/homewords.txt"],"open_branch":"base"}`)
	syncTestWrite(t, confDir, "opensync.local.json", `{"open_branch":"from-local"}`)
	cfgPath := filepath.Join(confDir, "custom-config.json")

	cfg, err := LoadConfig(context.Background(), cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ConfigPath != filepath.Clean(cfgPath) {
		t.Fatalf("--config 任意文件名应作为底配置：%s", cfg.ConfigPath)
	}
	if cfg.OpenBranch != "from-local" {
		t.Fatalf("同目录 opensync.local.json 应覆盖底配置：%q", cfg.OpenBranch)
	}
	if cfg.OpenRepo != filepath.Clean(filepath.Join(root, "repo")) {
		t.Fatalf("open_repo 相对配置目录解析不符：%s", cfg.OpenRepo)
	}
	wantWords := filepath.Clean(filepath.Join(home, "homewords.txt"))
	if len(cfg.WordsFiles) != 1 || cfg.WordsFiles[0] != wantWords {
		t.Fatalf("~/ 词表路径展开不符：want %s got %v", wantWords, cfg.WordsFiles)
	}
}

func TestConfigValidationErrors(t *testing.T) {
	cases := []struct {
		name  string
		valid bool
		write func(t *testing.T, root string)
	}{
		{
			name:  "基线有效",
			valid: true,
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
			},
		},
		{
			name: "JSON 解析失败",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":`)
			},
		},
		{
			name: "尾部多余 JSON",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]} {}`)
			},
		},
		{
			name: "未知字段",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"typo_key":1}`)
			},
		},
		{
			name: "嵌套未知字段",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"extra_patterns":[{"pattern":"x","why":"y","bogus":1}]}`)
			},
		},
		{
			name: "本地覆盖含未知字段",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
				syncTestWrite(t, root, "opensync.local.json", `{"bogus":1}`)
			},
		},
		{
			name: "本地覆盖损坏 JSON",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
				syncTestWrite(t, root, "opensync.local.json", `{`)
			},
		},
		{
			name: "extra_patterns 正则非法",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"extra_patterns":[{"pattern":"(","why":"bad"}]}`)
			},
		},
		{
			name: "strategies 未知值",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"strategies":["direct","ftp"]}`)
			},
		},
		{
			name: "strategies 重复",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"strategies":["direct","direct"]}`)
			},
		},
		{
			name: "push_timeout_sec 为负",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"push_timeout_sec":-1}`)
			},
		},
		{
			name: "缺少 open_repo",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"words_files":["words.txt"]}`)
			},
		},
		{
			name: "words_files 为空",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":[]}`)
			},
		},
		{
			name: "words_files 缺失",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo"}`)
			},
		},
		{
			name: "词表仅注释与空行",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "words.txt", "# only comment\n\n   \n")
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
			},
		},
		{
			name: "词表正则非法",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "words.txt", "re:(\n")
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"]}`)
			},
		},
		{
			name: "词表文件不存在",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["missing.txt"]}`)
			},
		},
		{
			name: "open_repo 目录不存在",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"no-such-repo","words_files":["words.txt"]}`)
			},
		},
		{
			name: "open_repo 不是 git 仓库",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"notrepo","words_files":["words.txt"]}`)
			},
		},
		{
			name: "open_repo 是仓库子目录",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo/sub","words_files":["words.txt"]}`)
			},
		},
		{
			name: "open_repo 绝对路径",
			write: func(t *testing.T, root string) {
				cfg := fmt.Sprintf(`{"open_repo":%q,"words_files":["words.txt"]}`,
					filepath.ToSlash(filepath.Join(root, "repo")))
				syncTestWrite(t, root, "opensync.json", cfg)
			},
		},
		{
			name: "open_repo 盘符路径",
			write: func(t *testing.T, root string) {
				cfg := fmt.Sprintf(`{"open_repo":%q,"words_files":["words.txt"]}`,
					syncTestDrive(t)+"/repo")
				syncTestWrite(t, root, "opensync.json", cfg)
			},
		},
		{
			name: "words_files 绝对路径",
			write: func(t *testing.T, root string) {
				cfg := fmt.Sprintf(`{"open_repo":"repo","words_files":[%q]}`,
					filepath.ToSlash(filepath.Join(root, "words.txt")))
				syncTestWrite(t, root, "opensync.json", cfg)
			},
		},
		{
			name: "words_files 盘符路径",
			write: func(t *testing.T, root string) {
				cfg := fmt.Sprintf(`{"open_repo":"repo","words_files":[%q]}`,
					syncTestDrive(t)+"/words.txt")
				syncTestWrite(t, root, "opensync.json", cfg)
			},
		},
		{
			name: "skip_paths 绝对路径",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"skip_paths":["/tmp"]}`)
			},
		},
		{
			name: "skip_paths 含 ..",
			write: func(t *testing.T, root string) {
				syncTestWrite(t, root, "opensync.json", `{"open_repo":"repo","words_files":["words.txt"],"skip_paths":["a/../b"]}`)
			},
		},
		{
			name: "skip_paths 盘符路径",
			write: func(t *testing.T, root string) {
				cfg := fmt.Sprintf(`{"open_repo":"repo","words_files":["words.txt"],"skip_paths":[%q]}`,
					syncTestDrive(t)+"/tmp")
				syncTestWrite(t, root, "opensync.json", cfg)
			},
		},
		{
			name: "credentials.ssh_key 盘符路径",
			write: func(t *testing.T, root string) {
				cfg := fmt.Sprintf(`{"open_repo":"repo","words_files":["words.txt"],"credentials":{"ssh_key":%q}}`,
					syncTestDrive(t)+"/id")
				syncTestWrite(t, root, "opensync.json", cfg)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			syncTestEnv(t)
			root := t.TempDir()
			syncTestGitRepo(t, filepath.Join(root, "repo"))
			syncTestWrite(t, root, "words.txt", "validword\n")
			if err := os.MkdirAll(filepath.Join(root, "notrepo"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "repo", "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			tc.write(t, root)
			cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
			if tc.valid {
				if err != nil || cfg == nil {
					t.Fatalf("基线应加载成功，得 err=%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应校验失败但 LoadConfig 成功：%+v", cfg)
			}
		})
	}
}

func TestWordsParseSemantics(t *testing.T) {
	dir := t.TempDir()
	syncTestWrite(t, dir, "words.txt", "# comment\r\n  # indented\r\n\r\nAlphaWord\r\nre:Token[0-9]+\r\n")
	rules, err := LoadWords([]string{filepath.Join(dir, "words.txt")})
	if err != nil {
		t.Fatalf("LoadWords: %v", err)
	}
	if len(rules) != 2 || rules[0].Display != "AlphaWord" || rules[1].Display != "re:Token[0-9]+" {
		t.Fatalf("词表解析不符：%+v", rules)
	}
	if len(rules[0].FindAllIndex("xx alphaword yy")) != 1 {
		t.Fatalf("普通词应大小写不敏感子串匹配")
	}
	if len(rules[0].FindAllIndex("ALPHAWORD")) != 1 {
		t.Fatalf("普通词应全大写命中")
	}
	if len(rules[1].FindAllIndex("token123")) != 1 {
		t.Fatalf("re: 规则应忽略大小写命中")
	}
	if len(rules[1].FindAllIndex("tokenabd")) != 0 {
		t.Fatalf("re: 规则不应误命中")
	}
	if _, err := LoadWords(nil); err == nil {
		t.Fatalf("空词表列表应报错")
	}
	if _, err := LoadWords([]string{filepath.Join(dir, "missing.txt")}); err == nil {
		t.Fatalf("词表不存在应报错")
	}
	syncTestWrite(t, dir, "empty.txt", "# only\n\n  \n")
	if _, err := LoadWords([]string{filepath.Join(dir, "empty.txt")}); err == nil {
		t.Fatalf("仅注释与空行的词表应报错")
	}
	syncTestWrite(t, dir, "bad.txt", "re:(\n")
	if _, err := LoadWords([]string{filepath.Join(dir, "bad.txt")}); err == nil {
		t.Fatalf("非法正则词表应报错")
	}
}

func TestScanBehavior(t *testing.T) {
	syncTestEnv(t)
	root := t.TempDir()
	repo := syncTestGitRepo(t, filepath.Join(root, "repo"))
	secret := syncTestSecret(t)
	syncTestWrite(t, root, "words.txt", "secretword\n")

	syncTestWrite(t, repo, "crlf.txt", "first\r\nsecretword on line2\r\nthird "+secret+"\r\n")
	syncTestWrite(t, repo, "empty.txt", "")
	if err := os.WriteFile(filepath.Join(repo, "bin.dat"), []byte{0x00, 0x41}, 0o644); err != nil {
		t.Fatal(err)
	}
	syncTestWrite(t, repo, "skipdir/x.txt", "secretword\n")
	syncTestWrite(t, repo, "skipdir2/x.txt", "secretword\n")
	syncTestWrite(t, repo, "deleted.txt", "secretword\n")
	syncTestWrite(t, repo, "weird.txt", "secretword\n")
	syncTestGit(t, repo, "add", "-A")
	if err := os.Remove(filepath.Join(repo, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "weird.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "weird.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	syncTestWrite(t, root, "opensync.json",
		`{"open_repo":"repo","words_files":["words.txt"],"skip_paths":["skipdir"]}`)
	cfg, err := LoadConfig(context.Background(), filepath.Join(root, "opensync.json"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	res, err := Check(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if res.FilesScanned != 4 || res.BinarySkipped != 1 || len(res.Unchecked) != 1 || len(res.Hits) != 4 {
		t.Fatalf("扫描统计不符：scanned=%d bin=%d unchecked=%v hits=%v",
			res.FilesScanned, res.BinarySkipped, res.Unchecked, res.Hits)
	}
	if !reflect.DeepEqual(res.BinarySkippedFiles, []string{"bin.dat"}) {
		t.Fatalf("二进制未扫文件清单应恰为 [bin.dat]，得 %v", res.BinarySkippedFiles)
	}
	if res.Unchecked[0].Path != "weird.txt" {
		t.Fatalf("未能检查文件应为 weird.txt，得 %+v", res.Unchecked[0])
	}
	type wantHit struct {
		path   string
		line   int
		kind   string
		rule   string
		source string
	}
	wants := []wantHit{
		{"crlf.txt", 2, KindWord, "secretword", ""},
		{"crlf.txt", 3, KindSecret, "sk-key", ""},
		{"deleted.txt", 1, KindWord, "secretword", StagedSource},
		{"skipdir2/x.txt", 1, KindWord, "secretword", ""},
	}
	for i, w := range wants {
		h := res.Hits[i]
		if h.Path != w.path || h.Line != w.line || h.Kind != w.kind || h.Rule != w.rule || h.Source != w.source {
			t.Fatalf("第 %d 条命中不符：want %+v got %+v", i, w, h)
		}
	}
	secretHit := res.Hits[1]
	if strings.Contains(secretHit.Snippet, secret) || secretHit.Snippet != "sk-a..." {
		t.Fatalf("密钥命中片段打码不符：%q", secretHit.Snippet)
	}
	if res.Hits[0].Snippet != "secr..." {
		t.Fatalf("词表命中片段打码不符：%q", res.Hits[0].Snippet)
	}
	rep := res.Report()
	if rep.OK || rep.Unchecked != 1 || rep.FilesScanned != 4 || rep.BinarySkipped != 1 || len(rep.Hits) != 4 {
		t.Fatalf("报告字段不符：%+v", rep)
	}
	if !reflect.DeepEqual(rep.BinarySkippedFiles, []string{"bin.dat"}) {
		t.Fatalf("报告二进制未扫文件清单应恰为 [bin.dat]，得 %v", rep.BinarySkippedFiles)
	}
	if len(rep.UncheckedFiles) != 1 || rep.UncheckedFiles[0].Error == "" {
		t.Fatalf("报告缺未能检查明细：%+v", rep.UncheckedFiles)
	}
}

func TestMaskAndRedact(t *testing.T) {
	if got := MaskSnippet("abcdefgh"); got != "abcd..." {
		t.Fatalf("长命中打码应为前 4 字符+省略号，得 %q", got)
	}
	if got := MaskSnippet("abc"); got != "***..." {
		t.Fatalf("短命中应全遮掩+省略号，得 %q", got)
	}
	if got := MaskSnippet(""); got != "..." {
		t.Fatalf("空命中应为省略号，得 %q", got)
	}
	secret := syncTestSecret(t)
	msg := "prefix " + secret + " suffix"
	got := RedactSecrets(msg)
	if strings.Contains(got, secret) || got != "prefix [REDACTED] suffix" {
		t.Fatalf("错误脱敏结果不符：%q", got)
	}
	if RedactSecrets("plain text") != "plain text" {
		t.Fatalf("无密钥文本不应改动")
	}
	// 网址凭据：http/https 用户与口令整体打码；ssh/git 地址不动。
	urlCred := RedactSecrets("https://user:pass@127.0.0.1:1/x.git")
	if urlCred != "https://[REDACTED]@127.0.0.1:1/x.git" {
		t.Fatalf("https 网址凭据脱敏结果不符：%q", urlCred)
	}
	if got := RedactSecrets("http://a:b@host/p"); got != "http://[REDACTED]@host/p" {
		t.Fatalf("http 网址凭据脱敏结果不符：%q", got)
	}
	// 口令含未编码 @：从 :// 到边界前最后一个 @ 之间的用户与口令整体打码。
	atCases := []struct{ input, want string }{
		{"https://user:p@ss@host.example/x.git", "https://[REDACTED]@host.example/x.git"},
		{"http://a@b@c@host/p", "http://[REDACTED]@host/p"},
		{
			`fatal: unable to access 'https://u:p@ss@127.0.0.1:1/x': boom`,
			`fatal: unable to access 'https://[REDACTED]@127.0.0.1:1/x': boom`,
		},
		{"prefix https://u:p@ss@host/x> suffix", "prefix https://[REDACTED]@host/x> suffix"},
	}
	for _, tc := range atCases {
		if got := RedactSecrets(tc.input); got != tc.want {
			t.Fatalf("口令含 @ 的网址凭据应整体打码到最后一个 @：input %q want %q got %q",
				tc.input, tc.want, got)
		}
	}
	for _, unchanged := range []string{
		"ssh://git@host/x.git",
		"ssh://user:p@ss@host/x.git",
		"git://host/x.git",
		"https://host/x.git",
		"http://host/x.git",
		"https://host/repo@v1.git", // 斜杠边界之后的 @ 不是用户信息
	} {
		if got := RedactSecrets(unchanged); got != unchanged {
			t.Fatalf("不应改动 %q，得 %q", unchanged, got)
		}
	}
}

func TestGitErrorSanitized(t *testing.T) {
	syncTestEnv(t)
	repo := syncTestGitRepo(t, filepath.Join(t.TempDir(), "repo"))
	secret := syncTestSecret(t)
	g := NewGit(repo)
	_, err := g.Run(context.Background(), "rev-parse", "--verify", secret+"^{commit}")
	if err == nil {
		t.Fatalf("非法 revision 应报错")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("git 错误泄漏完整密钥串：%q", err.Error())
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("git 错误应含脱敏占位符：%q", err.Error())
	}
}

func TestSampleConfigLayerDecode(t *testing.T) {
	layer, err := readConfigLayer(filepath.Join("testdata", "opensync.sample.json"))
	if err != nil {
		t.Fatalf("样例配置应可解析：%v", err)
	}
	if layer.OpenRepo == nil || *layer.OpenRepo == "" {
		t.Fatalf("样例配置缺 open_repo")
	}
	if layer.WordsFiles == nil || len(*layer.WordsFiles) == 0 {
		t.Fatalf("样例配置缺 words_files")
	}
	if layer.ExtraPatterns == nil || len(*layer.ExtraPatterns) != 2 {
		t.Fatalf("样例配置 extra_patterns 数量不符")
	}
	for i, p := range *layer.ExtraPatterns {
		if _, err := regexp.Compile(p.Pattern); err != nil {
			t.Fatalf("样例 extra_patterns[%d] 正则非法：%v", i, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "opensync.sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("样例配置应为合法 JSON：%v", err)
	}
}
