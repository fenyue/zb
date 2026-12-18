// opensync CLI 级测试（2026-12-18）：真实入口 cmdOpensync + 假家目录/临时
// git 仓/临时配置，零真实环境与真实凭据；密钥形态串一律运行时拼接且先断言
// guard.FindSecretHits 真能命中（防夹具失效假绿）。
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
)

func opensyncTestEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ZB_OPENSYNC_CONFIG", "")
	t.Setenv("ZB_OPENSYNC_OPEN_REPO", "")
	t.Setenv("ZB_OPENSYNC_PROXY", "")
	t.Setenv("ZB_OPENSYNC_SSH_KEY", "")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func opensyncTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败: %v\n%s", args, err, out)
	}
	return string(out)
}

func opensyncTestRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, dir, "init", "-q")
	opensyncTestGit(t, dir, "config", "user.email", "t@example.com")
	opensyncTestGit(t, dir, "config", "user.name", "t")
	return dir
}

func opensyncTestWrite(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func opensyncTestWriteJSON(t *testing.T, p string, v any) {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func opensyncTestStage(t *testing.T, repo string) {
	t.Helper()
	opensyncTestGit(t, repo, "add", "-A")
}

func opensyncTestCheck(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cmdOpensync(append([]string{"check"}, args...), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func TestOpensyncCheckBlocksSecret(t *testing.T) {
	opensyncTestEnv(t)
	root := t.TempDir()
	repo := opensyncTestRepo(t, filepath.Join(root, "repo"))

	// 四类密钥形态串（运行时拼接，源码不落字面量）；先验证夹具确被守卫命中。
	secrets := []string{
		"sk-" + "ab12cd34ef56gh78ij90kl12",
		"ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5",
		"gho_" + "Ab12Cd34Ef56Gh78Ij90Kl12Mn34Op56",
		"git" + "hub_pat_" + "Ab12Cd34Ef56Gh78Ij90Kl12Mn34Op56",
	}
	for i, s := range secrets {
		if len(guard.FindSecretHits(s)) == 0 {
			t.Fatalf("夹具第 %d 条拼接串未被 guard 命中（夹具失效）", i)
		}
	}
	var content strings.Builder
	for _, s := range secrets {
		content.WriteString("token = \"" + s + "\"\n")
	}
	opensyncTestWrite(t, repo, "secrets.txt", content.String())
	opensyncTestStage(t, repo)
	opensyncTestWrite(t, root, "words.txt", "zzzneutralword\n")
	cfg := filepath.Join(root, "opensync.json")
	opensyncTestWriteJSON(t, cfg, map[string]any{
		"open_repo":   "repo",
		"words_files": []string{"words.txt"},
	})

	code, out, errOut := opensyncTestCheck(t, "--config", cfg)
	if code != 2 {
		t.Fatalf("含密钥形态应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	for i := range secrets {
		marker := fmt.Sprintf("secrets.txt:%d", i+1)
		if !strings.Contains(out, marker) {
			t.Fatalf("输出缺命中位置 %q：%q", marker, out)
		}
	}
	if !strings.Contains(out, "[secret]") {
		t.Fatalf("输出缺 secret 规则类别：%q", out)
	}
	for i, s := range secrets {
		if strings.Contains(out, s) || strings.Contains(errOut, s) {
			t.Fatalf("输出泄漏第 %d 条完整密钥串", i)
		}
	}

	jcode, jout, jerr := opensyncTestCheck(t, "--config", cfg, "--json")
	if jcode != 2 {
		t.Fatalf("--json 含密钥应 exit 2，得 %d（stderr=%q）", jcode, jerr)
	}
	var rep struct {
		OK           bool `json:"ok"`
		FilesScanned int  `json:"files_scanned"`
		Hits         []struct {
			Path    string `json:"path"`
			Line    int    `json:"line"`
			Kind    string `json:"kind"`
			Rule    string `json:"rule"`
			Snippet string `json:"snippet"`
		} `json:"hits"`
		BinarySkipped int `json:"binary_skipped"`
		Unchecked     int `json:"unchecked"`
	}
	if err := json.Unmarshal([]byte(jout), &rep); err != nil {
		t.Fatalf("--json stdout 非法 JSON: %v（%q）", err, jout)
	}
	if rep.OK || len(rep.Hits) != len(secrets) || rep.FilesScanned != 1 || rep.Unchecked != 0 {
		t.Fatalf("--json 报告字段不符：%+v", rep)
	}
	for _, s := range secrets {
		if strings.Contains(jout, s) {
			t.Fatalf("--json 输出泄漏完整密钥串")
		}
	}
}

func TestOpensyncCheckWordsAndPatterns(t *testing.T) {
	opensyncTestEnv(t)
	root := t.TempDir()
	repo := opensyncTestRepo(t, filepath.Join(root, "repo"))
	word := "zzzprivateprojectword"
	content := "# notes\n" +
		"mention " + word + " here\n" +
		"path: " + "/Users/" + "demo/work\n" +
		"host: " + "10." + "20.30.40\n"
	opensyncTestWrite(t, repo, "docs/notes.md", content)
	opensyncTestStage(t, repo)
	opensyncTestWrite(t, root, "words.txt", "# comment\n\n"+word+"\n")
	cfg := filepath.Join(root, "opensync.json")
	writeCfg := func(skipPaths []string) {
		opensyncTestWriteJSON(t, cfg, map[string]any{
			"open_repo":   "repo",
			"words_files": []string{"words.txt"},
			"extra_patterns": []map[string]string{
				{"pattern": `/(?:Users|home)/[A-Za-z0-9_]+`, "why": "个人主目录路径"},
				{"pattern": `\b10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\b`, "why": "内网地址"},
			},
			"skip_paths": skipPaths,
		})
	}
	writeCfg(nil)
	code, out, errOut := opensyncTestCheck(t, "--config", cfg)
	if code != 2 {
		t.Fatalf("词表/模式命中应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	for _, want := range []string{
		"docs/notes.md:2 [word]",
		"docs/notes.md:3 [pattern] 个人主目录路径",
		"docs/notes.md:4 [pattern] 内网地址",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺 %q：%q", want, out)
		}
	}

	// 同一文件移到 skip_paths 前缀下：不命中、干净退出 0。
	// 该文件已暂存为新文件（尚未提交），git rm 需 -f 强制移出索引。
	opensyncTestGit(t, repo, "rm", "-q", "-f", "docs/notes.md")
	opensyncTestWrite(t, repo, "skippeddir/notes.md", content)
	opensyncTestStage(t, repo)
	writeCfg([]string{"skippeddir"})
	code, out, errOut = opensyncTestCheck(t, "--config", cfg)
	if code != 0 {
		t.Fatalf("skip_paths 下应干净 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if strings.Contains(out, "notes.md") {
		t.Fatalf("skip_paths 下不应有命中输出：%q", out)
	}
}

func TestOpensyncCheckCleanPasses(t *testing.T) {
	opensyncTestEnv(t)
	root := t.TempDir()
	repo := opensyncTestRepo(t, filepath.Join(root, "repo"))
	opensyncTestWrite(t, repo, "README.md", "hello world\n")
	opensyncTestWrite(t, repo, "empty.txt", "")
	opensyncTestStage(t, repo)
	opensyncTestWrite(t, root, "words.txt", "# comment\nonlyword\n")
	cfg := filepath.Join(root, "opensync.json")
	opensyncTestWriteJSON(t, cfg, map[string]any{
		"open_repo":   "repo",
		"words_files": []string{"words.txt"},
	})

	code, out, errOut := opensyncTestCheck(t, "--config", cfg)
	if code != 0 {
		t.Fatalf("干净树应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(out, "命中 0") || !strings.Contains(out, "未能检查 0") {
		t.Fatalf("汇总行缺计数：%q", out)
	}

	jcode, jout, jerr := opensyncTestCheck(t, "--config", cfg, "--json")
	if jcode != 0 {
		t.Fatalf("--json 干净树应 exit 0，得 %d（stderr=%q）", jcode, jerr)
	}
	var rep struct {
		OK            bool  `json:"ok"`
		FilesScanned  int   `json:"files_scanned"`
		Hits          []any `json:"hits"`
		BinarySkipped int   `json:"binary_skipped"`
		Unchecked     int   `json:"unchecked"`
	}
	if err := json.Unmarshal([]byte(jout), &rep); err != nil {
		t.Fatalf("--json stdout 非法 JSON: %v（%q）", err, jout)
	}
	if !rep.OK || rep.FilesScanned != 2 || len(rep.Hits) != 0 || rep.BinarySkipped != 0 || rep.Unchecked != 0 {
		t.Fatalf("--json 干净报告不符：%+v", rep)
	}
}

func TestOpensyncCheckFailsClosed(t *testing.T) {
	t.Run("词表文件不存在", func(t *testing.T) {
		opensyncTestEnv(t)
		root := t.TempDir()
		repo := opensyncTestRepo(t, filepath.Join(root, "repo"))
		opensyncTestWrite(t, repo, "README.md", "ok\n")
		opensyncTestStage(t, repo)
		cfg := filepath.Join(root, "opensync.json")
		opensyncTestWriteJSON(t, cfg, map[string]any{
			"open_repo":   "repo",
			"words_files": []string{"missing-words.txt"},
		})
		code, _, errOut := opensyncTestCheck(t, "--config", cfg)
		if code != 1 || strings.TrimSpace(errOut) == "" {
			t.Fatalf("词表缺失应 exit 1 且有 stderr，得 code=%d stderr=%q", code, errOut)
		}
	})
	t.Run("open_repo 不存在", func(t *testing.T) {
		opensyncTestEnv(t)
		root := t.TempDir()
		opensyncTestWrite(t, root, "words.txt", "cleanword\n")
		cfg := filepath.Join(root, "opensync.json")
		opensyncTestWriteJSON(t, cfg, map[string]any{
			"open_repo":   "no-such-repo",
			"words_files": []string{"words.txt"},
		})
		code, _, errOut := opensyncTestCheck(t, "--config", cfg)
		if code != 1 || strings.TrimSpace(errOut) == "" {
			t.Fatalf("仓库不存在应 exit 1 且有 stderr，得 code=%d stderr=%q", code, errOut)
		}
	})
	t.Run("配置含盘符绝对路径", func(t *testing.T) {
		opensyncTestEnv(t)
		root := t.TempDir()
		opensyncTestWrite(t, root, "words.txt", "cleanword\n")
		drive := filepath.VolumeName(root)
		if drive == "" {
			drive = string(rune('C')) + ":"
		}
		cfg := filepath.Join(root, "opensync.json")
		opensyncTestWriteJSON(t, cfg, map[string]any{
			"open_repo":   drive + "/definitely/not/allowed/repo",
			"words_files": []string{"words.txt"},
		})
		code, _, errOut := opensyncTestCheck(t, "--config", cfg)
		if code != 1 || strings.TrimSpace(errOut) == "" {
			t.Fatalf("盘符绝对路径应 exit 1 且有 stderr，得 code=%d stderr=%q", code, errOut)
		}
	})
}

func TestOpensyncCLIUsageAndPushUsageError(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := cmdOpensync(nil, &out, &errBuf)
	if code != 2 || !strings.Contains(out.String(), "check") || !strings.Contains(out.String(), "push") {
		t.Fatalf("无参数应打印含 check/push 的用法并 exit 2，得 code=%d out=%q", code, out.String())
	}

	// --commit 缺非空 --message：用法错 exit 2（--json 时 stdout 仍是合法 JSON）。
	out.Reset()
	errBuf.Reset()
	code = cmdOpensync([]string{"push", "--commit", "--message", "   ", "--json"}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("--commit 无 --message 应 exit 2，得 %d（out=%q err=%q）", code, out.String(), errBuf.String())
	}
	var usageRep opensyncPushReportJSON
	if err := json.Unmarshal(out.Bytes(), &usageRep); err != nil {
		t.Fatalf("用法错 --json stdout 应为合法 JSON: %v（%q）", err, out.String())
	}
	if usageRep.OK || usageRep.StepStopped != "usage" {
		t.Fatalf("用法错报告字段不符：%+v", usageRep)
	}

	out.Reset()
	errBuf.Reset()
	code = cmdOpensync([]string{"push", "--bogus-flag", "--json"}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("未知参数应 exit 2，得 %d（out=%q err=%q）", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = cmdOpensync([]string{"bogus"}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("未知子命令应 exit 2，得 %d（out=%q err=%q）", code, out.String(), errBuf.String())
	}
}

// TestOpensyncUsageRealBinary 经真实构建出的 zb 二进制验证 `opensync` 无参数
// 用法（go run 会把非零退出码折算成 1，测不到 2，必须直接执行构建产物）。
func TestOpensyncUsageRealBinary(t *testing.T) {
	name := "zb"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	build := exec.Command("go", "build", "-o", bin, ".")
	buildOut, err := build.CombinedOutput()
	if err != nil {
		t.Fatalf("go build 失败（硬失败，不跳过）: %v\n%s", err, buildOut)
	}
	run := exec.Command(bin, "opensync")
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	err = run.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("执行构建产物失败: %v", err)
		}
		code = ee.ExitCode()
	}
	if code != 2 {
		t.Fatalf("opensync 无参数应 exit 2，得 %d（stdout=%q stderr=%q）", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "check") || !strings.Contains(stdout.String(), "sync") || !strings.Contains(stdout.String(), "push") {
		t.Fatalf("用法应含 check、sync 与 push：%q", stdout.String())
	}
}

// opensyncTestRuntimeSecret 运行时拼接密钥形态串（用 strings.Join 避免编译器
// 常量折叠把完整密钥字面量写进测试二进制，源码与二进制都不落完整串）。
func opensyncTestRuntimeSecret(parts ...string) string {
	return strings.Join(parts, "")
}

func TestOpensyncCheckAcceptedHits(t *testing.T) {
	opensyncTestEnv(t)
	root := t.TempDir()
	repo := opensyncTestRepo(t, filepath.Join(root, "repo"))
	word := "zzzneutralword"
	secret := opensyncTestRuntimeSecret("sk-", "qw7er8ty9ui0op1as2df3gh4")
	if len(guard.FindSecretHits(secret)) == 0 {
		t.Fatal("夹具密钥串未被 guard.FindSecretHits 命中")
	}
	opensyncTestWrite(t, repo, "alpha.txt",
		"kept line with "+word+"\n"+
			"ACCEPT-ME neutral "+word+" accepted\n")
	opensyncTestWrite(t, repo, "beta.txt", "ACCEPT-ME neutral "+word+"\n")
	opensyncTestStage(t, repo)
	opensyncTestWrite(t, root, "words.txt", word+"\n")
	cfg := filepath.Join(root, "opensync.json")
	opensyncTestWriteJSON(t, cfg, map[string]any{
		"open_repo":   "repo",
		"words_files": []string{"words.txt"},
		"accepted_hits": []map[string]string{
			{"path": "alpha.txt", "pattern": "ACCEPT-ME", "why": "既有标记行"},
		},
	})

	// 甲带标记行不计入且汇总报出已接受计数；甲不带标记行与乙带标记行照报。
	code, out, errOut := opensyncTestCheck(t, "--config", cfg)
	if code != 2 {
		t.Fatalf("存在未豁免命中应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(out, "alpha.txt:1 [word]") {
		t.Fatalf("文件甲不带标记行应照报：%q", out)
	}
	if strings.Contains(out, "alpha.txt:2 ") {
		t.Fatalf("文件甲带标记行应被豁免：%q", out)
	}
	if !strings.Contains(out, "beta.txt:1 [word]") {
		t.Fatalf("文件乙带标记行应照报：%q", out)
	}
	if !strings.Contains(out, "已接受的既有命中 1 处") {
		t.Fatalf("汇总应报出已接受计数：%q", out)
	}

	jcode, jout, jerr := opensyncTestCheck(t, "--config", cfg, "--json")
	if jcode != 2 {
		t.Fatalf("--json 应 exit 2，得 %d（stderr=%q）", jcode, jerr)
	}
	var checkRep struct {
		Accepted int `json:"accepted"`
		Hits     []struct {
			Path string `json:"path"`
			Line int    `json:"line"`
			Kind string `json:"kind"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(jout), &checkRep); err != nil {
		t.Fatalf("--json stdout 非法 JSON: %v（%q）", err, jout)
	}
	if checkRep.Accepted != 1 || len(checkRep.Hits) != 2 {
		t.Fatalf("--json 豁免计数不符：%+v", checkRep)
	}

	// 在甲带标记的那一行再加运行时拼接的密钥形态串：仍 exit 2，密钥命中照报，
	// 豁免只作用于词表/配置模式、不作用于密钥。
	opensyncTestWrite(t, repo, "alpha.txt",
		"kept line with "+word+"\n"+
			"ACCEPT-ME neutral "+word+" "+secret+"\n")
	code, out, errOut = opensyncTestCheck(t, "--config", cfg)
	if code != 2 {
		t.Fatalf("豁免行含密钥仍应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(out, "alpha.txt:2 [secret]") {
		t.Fatalf("密钥命中应照报：%q", out)
	}
	if strings.Contains(out, "alpha.txt:2 [word]") {
		t.Fatalf("豁免行上的词表命中仍应被豁免：%q", out)
	}
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("输出泄漏完整密钥串")
	}
	if !strings.Contains(out, "已接受的既有命中 1 处") {
		t.Fatalf("汇总应仍报出已接受计数：%q", out)
	}
}

// opensyncPushFixture 是 push 测试通用夹具：假家目录、开源仓（初始分支 main、
// 一条提交、仓库级 user.name/user.email）、本地裸库当 origin 远端、词表与配置路径。
type opensyncPushFixture struct {
	root    string
	home    string
	repo    string
	bare    string
	cfgPath string
}

// opensyncTestEnableCopiedShell 解决 Windows 低完整性测试进程无法启动原装
// MSYS sh.exe 的问题：go test 二进制落在带低完整性标签的系统 %TEMP%，它
// 启动原装 C:/Program Files/Git/usr/bin/sh.exe 时，原装 msys-2.0.dll 的
// 共享对象名与已在运行的 Git Bash 同名冲突，必报 NtCreateDirectoryObject
// 0xC0000022。Git for Windows 用 locate_in_PATH("sh") 选 shell，PATH 最前
// 的自带目录里只有 sh.exe 没有 msys-2.0.dll 冲突时；把 sh.exe 与
// msys-2.0.dll 复制到测试临时目录（不同路径=不同共享对象名）并前置 PATH，
// git 的本地传输/GIT_SSH_COMMAND/凭据助手即可正常经 sh 执行。非 Windows 无操作。
// 查找顺序：PATH 中同目录含两者的目录 → 从 PATH 中 sh.exe 所在目录（及
// LookPath 找到的 sh/git 所在目录）向上逐级找含 usr\bin 的目录；都找不到时
// 默认 Fatal 并写清原因与修法（把 Git 的 usr\bin 加进 PATH，或从 Git Bash
// 运行），只有显式设置 ZB_TEST_ALLOW_SHELL_SKIP=1 才 Skip。
func opensyncTestEnableCopiedShell(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		return
	}
	copyFile := func(src, dst string) {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", src, err)
		}
		if err := os.WriteFile(dst, data, 0o755); err != nil {
			t.Fatalf("写 %s 失败: %v", dst, err)
		}
	}
	hasBoth := func(dir string) (shPath, dllPath string, ok bool) {
		if dir == "" {
			return "", "", false
		}
		shPath = filepath.Join(dir, "sh.exe")
		dllPath = filepath.Join(dir, "msys-2.0.dll")
		shInfo, shErr := os.Stat(shPath)
		dllInfo, dllErr := os.Stat(dllPath)
		if shErr != nil || dllErr != nil || shInfo.IsDir() || dllInfo.IsDir() {
			return "", "", false
		}
		return shPath, dllPath, true
	}
	pathDirs := filepath.SplitList(os.Getenv("PATH"))
	var candidates []string
	// 第一组：PATH 中同目录同时有 sh.exe 与 msys-2.0.dll。
	for _, dir := range pathDirs {
		if dir != "" {
			candidates = append(candidates, dir)
		}
	}
	// 第二/三组：从 sh.exe 或 git 所在目录向上逐级找含 usr\bin 的目录。
	addUsrBinUpward := func(startDir string) {
		d := filepath.Clean(startDir)
		for {
			candidates = append(candidates, filepath.Join(d, "usr", "bin"))
			parent := filepath.Dir(d)
			if parent == d {
				break
			}
			d = parent
		}
	}
	starts := make([]string, 0)
	for _, dir := range pathDirs {
		if dir == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(dir, "sh.exe")); err == nil && !info.IsDir() {
			starts = append(starts, dir)
		}
	}
	if shPath, err := exec.LookPath("sh"); err == nil {
		starts = append(starts, filepath.Dir(shPath))
	}
	if gitPath, err := exec.LookPath("git"); err == nil {
		starts = append(starts, filepath.Dir(gitPath))
	}
	for _, dir := range starts {
		addUsrBinUpward(dir)
	}
	seen := make(map[string]bool)
	for _, dir := range candidates {
		key := strings.ToLower(filepath.Clean(dir))
		if seen[key] {
			continue
		}
		seen[key] = true
		shPath, dllPath, ok := hasBoth(dir)
		if !ok {
			continue
		}
		dest := filepath.Join(t.TempDir(), "shbin")
		if err := os.MkdirAll(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		copyFile(shPath, filepath.Join(dest, "sh.exe"))
		copyFile(dllPath, filepath.Join(dest, "msys-2.0.dll"))
		t.Setenv("PATH", dest+string(os.PathListSeparator)+os.Getenv("PATH"))
		return
	}
	msg := "找不到可用的 sh.exe 与 msys-2.0.dll（已依次尝试 PATH 同目录，以及从 sh.exe/git 所在目录向上逐级查找 usr\\bin）；" +
		"请把 Git 的 usr\\bin 目录加入 PATH（例如 C:\\Program Files\\Git\\usr\\bin），或从 Git Bash 运行测试；" +
		"确需跳过时显式设置环境变量 ZB_TEST_ALLOW_SHELL_SKIP=1"
	if os.Getenv("ZB_TEST_ALLOW_SHELL_SKIP") == "1" {
		t.Skipf("%s", msg)
	}
	t.Fatalf("%s", msg)
}

func opensyncNewPushFixture(t *testing.T) *opensyncPushFixture {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ZB_OPENSYNC_CONFIG", "")
	t.Setenv("ZB_OPENSYNC_OPEN_REPO", "")
	t.Setenv("ZB_OPENSYNC_PROXY", "")
	t.Setenv("ZB_OPENSYNC_SSH_KEY", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	// 隔离本机代理，避免本地回环 HTTP 被代理拦截。
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	opensyncTestEnableCopiedShell(t)

	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, repo, "init", "-q")
	opensyncTestGit(t, repo, "config", "user.email", "t@example.com")
	opensyncTestGit(t, repo, "config", "user.name", "t")
	opensyncTestGit(t, repo, "config", "commit.gpgsign", "false")
	// 固定初始分支 main：push 前置要求当前分支等于 open_branch。
	opensyncTestGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/main")
	opensyncTestWrite(t, repo, "README.md", "hello opensync\n")
	opensyncTestStage(t, repo)
	opensyncTestGit(t, repo, "commit", "-q", "-m", "init")

	bare := filepath.Join(root, "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	opensyncTestGit(t, bare, "init", "--bare", "-q")
	opensyncTestGit(t, repo, "remote", "add", "origin", bare)
	opensyncTestWrite(t, root, "words.txt", "zzzneutralword\n")
	return &opensyncPushFixture{
		root:    root,
		home:    home,
		repo:    repo,
		bare:    bare,
		cfgPath: filepath.Join(root, "opensync.json"),
	}
}

func (fx *opensyncPushFixture) writeConfig(t *testing.T, extra map[string]any) {
	t.Helper()
	cfg := map[string]any{
		"open_repo":   "repo",
		"open_remote": "origin",
		"open_branch": "main",
		"words_files": []string{"words.txt"},
	}
	for k, v := range extra {
		cfg[k] = v
	}
	opensyncTestWriteJSON(t, fx.cfgPath, cfg)
}

func (fx *opensyncPushFixture) commitFile(t *testing.T, rel, content, msg string) {
	t.Helper()
	opensyncTestWrite(t, fx.repo, rel, content)
	opensyncTestStage(t, fx.repo)
	opensyncTestGit(t, fx.repo, "commit", "-q", "-m", msg)
}

func opensyncTestHead(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(opensyncTestGit(t, repo, "rev-parse", "HEAD"))
}

// opensyncTestBareRef 取裸库指定引用（不存在时为空串；用 for-each-ref 避免
// show-ref 无匹配退出码 1 被测试 helper 当失败）。
func opensyncTestBareRef(t *testing.T, bare, ref string) string {
	t.Helper()
	return strings.TrimSpace(opensyncTestGit(t, bare, "for-each-ref", "--format=%(objectname) %(refname)", ref))
}

func opensyncTestPush(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cmdOpensync(append([]string{"push"}, args...), &out, &errBuf)
	return code, out.String(), errBuf.String()
}

type opensyncPushReportJSON struct {
	OK          bool   `json:"ok"`
	StepStopped string `json:"step_stopped"`
	LocalHead   string `json:"local_head"`
	RemoteHead  string `json:"remote_head"`
	Strategies  []struct {
		Name     string `json:"name"`
		Status   string `json:"status"`
		Reason   string `json:"reason"`
		NoVerify bool   `json:"no_verify"`
	} `json:"strategies"`
	UntrackedFiles []string `json:"untracked_files"`
	Tests          struct {
		Command  string `json:"command"`
		ExitCode int    `json:"exit_code"`
		TimedOut bool   `json:"timed_out"`
		Skipped  bool   `json:"skipped"`
	} `json:"tests"`
	Check *struct {
		Accepted int `json:"accepted"`
		Hits     []struct {
			Path string `json:"path"`
			Line int    `json:"line"`
			Kind string `json:"kind"`
		} `json:"hits"`
	} `json:"check"`
	Error string `json:"error"`
}

func opensyncParsePushJSON(t *testing.T, stdout string) opensyncPushReportJSON {
	t.Helper()
	var rep opensyncPushReportJSON
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("--json stdout 非法 JSON: %v（%q）", err, stdout)
	}
	return rep
}

func opensyncTestCopySelf(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 文件名必须是 ssh(.exe)：git 按 GIT_SSH_COMMAND 首词 basename 推断 ssh
	// variant，只有 basename 是 ssh/ssh.exe 才认作 ssh 并支持 ssh:// 端口参数
	// （否则报 simple 不支持设置端口或先探测再退回 simple）。
	name := "ssh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dst, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func TestOpensyncPushRefusesWhenCheckFails(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	secret := opensyncTestRuntimeSecret("sk-", "zx9kp2qw7rt4yb8nm3vc6hf5")
	if len(guard.FindSecretHits(secret)) == 0 {
		t.Fatal("夹具密钥串未被 guard.FindSecretHits 命中")
	}
	fx.writeConfig(t, nil)
	fx.commitFile(t, "secrets.txt", "token = "+secret+"\n", "add secret")
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 2 {
		t.Fatalf("check 有命中应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("检查不过时远端引用不应变化：before=%q after=%q", refsBefore, refsAfter)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("检查不过时本地不应有新提交：before=%s after=%s", headBefore, headAfter)
	}
	if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
		t.Fatalf("输出泄漏完整密钥串")
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "check" {
		t.Fatalf("报告应停在第 check 步：%+v", rep)
	}
}

func TestOpensyncPushRefusesWhenTestsFail(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, map[string]any{"test_cmd": "go vet ./zz-no-such-package/"})
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 4 {
		t.Fatalf("测试失败应 exit 4，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("测试不过时远端引用不应变化：before=%q after=%q", refsBefore, refsAfter)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("测试不过时本地不应有新提交：before=%s after=%s", headBefore, headAfter)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "tests" || rep.Tests.TimedOut || rep.Tests.ExitCode == 0 || rep.Tests.Skipped {
		t.Fatalf("测试失败报告字段不符：%+v", rep)
	}
}

func TestOpensyncPushUpdatesRemote(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, map[string]any{"test_cmd": "go version"})
	head := opensyncTestHead(t, fx.repo)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 0 {
		t.Fatalf("推送应成功 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main")
	if refs != head+" refs/heads/main" {
		t.Fatalf("远端分支应指向本地 HEAD %s，得 %q", head, refs)
	}
	rep := opensyncParsePushJSON(t, out)
	if !rep.OK || rep.StepStopped != "" || rep.LocalHead != head || rep.RemoteHead != head {
		t.Fatalf("成功报告字段不符：%+v", rep)
	}
	if rep.Tests.Command != "go version" || rep.Tests.ExitCode != 0 || rep.Tests.TimedOut || rep.Tests.Skipped {
		t.Fatalf("测试报告字段不符：%+v", rep.Tests)
	}

	// 什么都不改再跑一次仍 exit 0。
	code2, out2, errOut2 := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code2 != 0 {
		t.Fatalf("无改动重复推送应仍 exit 0，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
	if refs2 := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs2 != refs {
		t.Fatalf("重复推送后远端引用变化：%q -> %q", refs, refs2)
	}
}

func TestOpensyncPushFallsBackToNextStrategy(t *testing.T) {
	t.Run("立刻失败", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
		keyPath := filepath.Join(fx.root, "id_test_key")
		if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fx.writeConfig(t, map[string]any{
			"strategies":       []string{"ssh", "direct"},
			"ssh_push_url":     "ssh://git@example.invalid:22/x.git",
			"push_timeout_sec": 5,
			"credentials": map[string]string{
				"ssh_key":     "id_test_key",
				"ssh_program": helper,
			},
		})
		t.Setenv(fakeSSHEnv, "fail")
		t.Setenv(fakeSSHArgsEnv, filepath.Join(fx.root, "ssh-args.txt"))
		t.Setenv(fakeSSHPIDEnv, filepath.Join(fx.root, "ssh.pid"))
		t.Setenv(fakeSSHExtraStderrEnv, "")
		t.Setenv(fakeCredEnv, "")
		head := opensyncTestHead(t, fx.repo)

		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 0 {
			t.Fatalf("ssh 立刻失败后换 direct 应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
			t.Fatalf("direct 回退应把远端推到本地 HEAD %s，得 %q", head, refs)
		}
		rep := opensyncParsePushJSON(t, out)
		if !rep.OK || len(rep.Strategies) != 2 ||
			rep.Strategies[0].Name != "ssh" || rep.Strategies[0].Status != "failed" || rep.Strategies[0].Reason == "" ||
			rep.Strategies[1].Name != "direct" || rep.Strategies[1].Status != "ok" {
			t.Fatalf("回退报告策略字段不符：%+v", rep.Strategies)
		}
	})

	t.Run("挂住", func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
		keyPath := filepath.Join(fx.root, "id_test_key")
		if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fx.writeConfig(t, map[string]any{
			"strategies":       []string{"ssh", "direct"},
			"ssh_push_url":     "ssh://git@example.invalid:22/x.git",
			"push_timeout_sec": 2,
			"credentials": map[string]string{
				"ssh_key":     "id_test_key",
				"ssh_program": helper,
			},
		})
		pidFile := filepath.Join(fx.root, "ssh.pid")
		t.Setenv(fakeSSHEnv, "hang")
		t.Setenv(fakeSSHArgsEnv, filepath.Join(fx.root, "ssh-args.txt"))
		t.Setenv(fakeSSHPIDEnv, pidFile)
		t.Setenv(fakeSSHExtraStderrEnv, "")
		t.Setenv(fakeCredEnv, "")
		head := opensyncTestHead(t, fx.repo)

		start := time.Now()
		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		elapsed := time.Since(start)
		if code != 0 {
			t.Fatalf("ssh 超时后换 direct 应 exit 0，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if elapsed < 2*time.Second || elapsed > 30*time.Second {
			t.Fatalf("push 挂住路线应在 2~30 秒内返回，实际耗时 %v", elapsed)
		}
		if refs := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refs != head+" refs/heads/main" {
			t.Fatalf("direct 回退应把远端推到本地 HEAD %s，得 %q", head, refs)
		}
		pidData, err := os.ReadFile(pidFile)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidData)))
			if parseErr != nil {
				t.Fatalf("假 ssh PID 文件非法: %v（%q）", parseErr, pidData)
			}
			t.Cleanup(func() {
				if testPIDAlive(pid) {
					testKillPID(pid)
				}
			})
			if testPIDAlive(pid) {
				t.Fatalf("超时后假 ssh 进程 %d 仍存活（进程树未被整树击杀）", pid)
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("读取假 ssh PID 文件失败: %v", err)
		}
		rep := opensyncParsePushJSON(t, out)
		if !rep.OK || len(rep.Strategies) != 2 ||
			rep.Strategies[0].Status != "failed" || rep.Strategies[0].Reason == "" ||
			rep.Strategies[1].Status != "ok" {
			t.Fatalf("超时回退报告策略字段不符：%+v", rep.Strategies)
		}
	})
}

func TestOpensyncPushNoSecretInOutput(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	sshSentinel := opensyncTestRuntimeSecret("sk-", "qw7er8ty9ui0op1as2df3gh4")
	credSentinel := opensyncTestRuntimeSecret("ghp_", "b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6")
	if len(guard.FindSecretHits(sshSentinel)) == 0 || len(guard.FindSecretHits(credSentinel)) == 0 {
		t.Fatal("夹具哨兵串未被 guard.FindSecretHits 命中")
	}
	helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
	keyPath := filepath.Join(fx.root, "id_test_key")
	if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyAbs, err := filepath.Abs(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	// 本地 401 服务：git 只在 http 地址上调用凭据助手。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	opensyncTestGit(t, fx.repo, "remote", "set-url", "origin", srv.URL+"/x.git")
	// 仓库级凭据助手用正斜杠绝对路径；不能加引号——Git 把带引号的值当
	// credential-<name> 子命令名而非外部程序路径（实测 leading quote 会走
	// git credential-"..." 报非 git 命令）。
	opensyncTestGit(t, fx.repo, "config", "credential.helper", filepath.ToSlash(helper))

	fx.writeConfig(t, map[string]any{
		"strategies":       []string{"ssh", "direct"},
		"ssh_push_url":     "ssh://git@example.invalid:22/x.git",
		"push_timeout_sec": 5,
		"credentials": map[string]string{
			"ssh_key":     "id_test_key",
			"ssh_program": helper,
		},
	})
	argsFile := filepath.Join(fx.root, "ssh-args.txt")
	pidFile := filepath.Join(fx.root, "ssh.pid")
	credLog := filepath.Join(fx.root, "cred.log")
	t.Setenv(fakeSSHEnv, "fail")
	t.Setenv(fakeSSHArgsEnv, argsFile)
	t.Setenv(fakeSSHPIDEnv, pidFile)
	t.Setenv(fakeSSHExtraStderrEnv, sshSentinel)
	t.Setenv(fakeCredEnv, credSentinel)
	t.Setenv(fakeCredLogEnv, credLog)

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 5 {
		t.Fatalf("两条路线均失败应 exit 5，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if strings.Contains(out, sshSentinel) || strings.Contains(errOut, sshSentinel) ||
		strings.Contains(out, credSentinel) || strings.Contains(errOut, credSentinel) {
		t.Fatalf("stdout/stderr 泄漏哨兵串：stdout=%q stderr=%q", out, errOut)
	}

	argsData, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("假 ssh 未写参数记录: %v", err)
	}
	argsText := string(argsData)
	if !strings.Contains(argsText, filepath.ToSlash(keyAbs)) {
		t.Fatalf("假 ssh 参数记录缺私钥路径 %s：%q", filepath.ToSlash(keyAbs), argsText)
	}
	if !strings.Contains(argsText, "BatchMode=yes") {
		t.Fatalf("假 ssh 参数记录缺 BatchMode=yes：%q", argsText)
	}

	logData, err := os.ReadFile(credLog)
	if err != nil || strings.TrimSpace(string(logData)) == "" {
		t.Fatalf("假凭据助手调用记录不存在（direct 401 路径未走到凭据助手）: err=%v log=%q\nstdout=%q\nstderr=%q", err, logData, out, errOut)
	}

	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "push" || len(rep.Strategies) != 2 {
		t.Fatalf("全路线失败报告字段不符：%+v", rep)
	}
	for _, st := range rep.Strategies {
		if st.Status != "failed" || strings.TrimSpace(st.Reason) == "" {
			t.Fatalf("路线 %s 状态/原因不符：%+v", st.Name, st)
		}
	}

	// 遍历临时根目录：任何文件都不得含哨兵串。
	if err := filepath.Walk(fx.root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(sshSentinel)) || bytes.Contains(data, []byte(credSentinel)) {
			t.Errorf("临时文件 %s 含哨兵串", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("遍历临时根目录失败: %v", err)
	}
}

func TestOpensyncPushNoVerifyAddsFlag(t *testing.T) {
	runPush := func(t *testing.T, noVerify bool) []string {
		t.Helper()
		fx := opensyncNewPushFixture(t)
		extra := map[string]any{"strategies": []string{"direct"}}
		if noVerify {
			extra["push_no_verify"] = true
			// push_no_verify 与跳过测试互斥且配置要求有本地测试关卡，给个无害命令。
			extra["test_cmd"] = "go version"
		}
		fx.writeConfig(t, extra)
		record := filepath.Join(fx.root, "fake-git-record.json")
		t.Setenv(fakeGitRecordEnv, record)
		opensyncTestEnableFakeGit(t, "push-record-fail")
		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 5 {
			t.Fatalf("模拟推送失败应 exit 5，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rec := opensyncTestReadFakeGitRecord(t, record)
		return rec.Args
	}
	hasFlag := func(args []string, flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}

	t.Run("开启时带 flag", func(t *testing.T) {
		argsOn := runPush(t, true)
		if !hasFlag(argsOn, "--no-verify") {
			t.Fatalf("push_no_verify=true 时 git push 参数应带 --no-verify：%v", argsOn)
		}
	})
	t.Run("默认不带 flag", func(t *testing.T) {
		argsOff := runPush(t, false)
		if hasFlag(argsOff, "--no-verify") {
			t.Fatalf("默认（push_no_verify 未开）git push 参数不应带 --no-verify：%v", argsOff)
		}
	})
}

// TestOpensyncPushRetrySkipsHook 锁定换路重试的钩子策略：钩子只在首条路线跑，
// 重试路线（索引>0）一律 --no-verify（gofmt/test_cmd 门在循环外已单跑），
// PushReport 各路线带 no_verify 标记。假 git push-record-fail 模式每次 push
// 覆盖写记录文件：两条路线都失败（exit 5）后记录里留下的正是最后一次调用，
// 即重试路线的 push 参数；首条路线带/不带 flag 的 args 断言由单路线用例
// TestOpensyncPushNoVerifyAddsFlag 覆盖（其 strategies 恰为首条路线），不重复。
func TestOpensyncPushRetrySkipsHook(t *testing.T) {
	// runRetryPush 双路线（ssh、direct）推送：sshPushURL 非空时 ssh 可构建
	// （两条路线都被假 git 拦截失败，exit 5）；传空串时 ssh 缺 ssh_push_url 被
	// 跳过，只有 direct 实跑（也失败，exit 5）。返回报告与记录文件里的最后
	// 一次 push 参数：双路线实跑时=重试路线；ssh 被跳过时=首条实跑路线。
	runRetryPush := func(t *testing.T, noVerify bool, sshPushURL string) (opensyncPushReportJSON, []string) {
		t.Helper()
		fx := opensyncNewPushFixture(t)
		helper := opensyncTestCopySelf(t, filepath.Join(fx.root, "bin"))
		keyPath := filepath.Join(fx.root, "id_test_key")
		if err := os.WriteFile(keyPath, []byte("placeholder key bytes\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		extra := map[string]any{
			"strategies": []string{"ssh", "direct"},
			"credentials": map[string]string{
				"ssh_key":     "id_test_key",
				"ssh_program": helper,
			},
		}
		if sshPushURL != "" {
			extra["ssh_push_url"] = sshPushURL
		}
		if noVerify {
			extra["push_no_verify"] = true
			// push_no_verify 要求本地有测试关卡，给个无害命令。
			extra["test_cmd"] = "go version"
		}
		fx.writeConfig(t, extra)
		record := filepath.Join(fx.root, "fake-git-record.json")
		t.Setenv(fakeGitRecordEnv, record)
		opensyncTestEnableFakeGit(t, "push-record-fail")
		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		if code != 5 {
			t.Fatalf("推送路线均失败应 exit 5，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		rec := opensyncTestReadFakeGitRecord(t, record)
		return opensyncParsePushJSON(t, out), rec.Args
	}
	hasFlag := func(args []string, flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}

	t.Run("默认：重试路线带 flag 且标记 true、首条标记 false", func(t *testing.T) {
		rep, retryArgs := runRetryPush(t, false, "ssh://git@example.invalid:22/x.git")
		if !hasFlag(retryArgs, "--no-verify") {
			t.Fatalf("重试路线 git push 参数应带 --no-verify（钩子只在首条实跑路线跑）：%v", retryArgs)
		}
		if len(rep.Strategies) != 2 ||
			rep.Strategies[0].Name != "ssh" || rep.Strategies[0].Status != "failed" || rep.Strategies[0].NoVerify {
			t.Fatalf("首条实跑路线（push_no_verify 未开）不应带 no_verify 标记：%+v", rep.Strategies)
		}
		if rep.Strategies[1].Name != "direct" || rep.Strategies[1].Status != "failed" || !rep.Strategies[1].NoVerify {
			t.Fatalf("重试路线报告应带 no_verify=true：%+v", rep.Strategies[1])
		}
	})
	t.Run("开启：全部路线标记 true 且重试路线带 flag", func(t *testing.T) {
		rep, retryArgs := runRetryPush(t, true, "ssh://git@example.invalid:22/x.git")
		if !hasFlag(retryArgs, "--no-verify") {
			t.Fatalf("push_no_verify=true 时重试路线 git push 参数应带 --no-verify：%v", retryArgs)
		}
		for i, s := range rep.Strategies {
			if !s.NoVerify {
				t.Fatalf("push_no_verify=true 时路线 %d（%s）报告应带 no_verify=true：%+v", i, s.Name, rep.Strategies)
			}
		}
		if len(rep.Strategies) != 2 {
			t.Fatalf("双路线报告应恰 2 条：%+v", rep.Strategies)
		}
		// 首条路线 args 带 flag 由 TestOpensyncPushNoVerifyAddsFlag/开启时带_flag
		// 覆盖（其 strategies 只有一条即首条路线），此处不重复断言。
	})
	t.Run("跳过的前导路线不占首跑名额", func(t *testing.T) {
		// tester 实锤（W4）：ssh 缺 ssh_push_url 被跳过时，按下标判定会把
		// 首条实跑的 direct 误当重试加 --no-verify，整场推送钩子零执行。
		rep, firstRunArgs := runRetryPush(t, false, "")
		if hasFlag(firstRunArgs, "--no-verify") {
			t.Fatalf("首条实跑路线（ssh 被跳过、direct 实跑）git push 参数不应带 --no-verify：%v", firstRunArgs)
		}
		if len(rep.Strategies) != 2 ||
			rep.Strategies[0].Name != "ssh" || rep.Strategies[0].Status != "skipped" || rep.Strategies[0].NoVerify {
			t.Fatalf("被跳过的前导路线不应带 no_verify 标记：%+v", rep.Strategies)
		}
		if rep.Strategies[1].Name != "direct" || rep.Strategies[1].Status != "failed" || rep.Strategies[1].NoVerify {
			t.Fatalf("首条实跑路线（push_no_verify 未开）报告不应带 no_verify=true：%+v", rep.Strategies[1])
		}
	})
}

func TestOpensyncPushNoVerifyRefusesSkipTests(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, map[string]any{
		"push_no_verify": true,
		"test_cmd":       "go version",
		"strategies":     []string{"direct"},
	})
	headBefore := opensyncTestHead(t, fx.repo)
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--skip-tests", "--json")
	if code != 2 {
		t.Fatalf("push_no_verify 与 --skip-tests 同时生效应 exit 2，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	if !strings.Contains(out+errOut, "跳过钩子又跳过测试，本地将没有任何测试关卡") {
		t.Fatalf("拒绝原因应说明本地没有任何测试关卡：stdout=%q stderr=%q", out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "usage" {
		t.Fatalf("互斥拒绝报告字段不符：%+v", rep)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("互斥拒绝时远端不应变化：%q -> %q", refsBefore, refsAfter)
	}
	if headAfter := opensyncTestHead(t, fx.repo); headAfter != headBefore {
		t.Fatalf("互斥拒绝时本地 HEAD 不应变化：%s -> %s", headBefore, headAfter)
	}

	// 对照：未开 push_no_verify 时 --skip-tests 只是跳过 test_cmd，不算互斥。
	fx2 := opensyncNewPushFixture(t)
	fx2.writeConfig(t, map[string]any{"test_cmd": "exit 1", "strategies": []string{"direct"}})
	code2, out2, errOut2 := opensyncTestPush(t, "--config", fx2.cfgPath, "--skip-tests", "--json")
	if code2 != 0 {
		t.Fatalf("未开 push_no_verify 时 --skip-tests 应允许并成功 exit 0，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
}

func TestOpensyncPushGofmtGate(t *testing.T) {
	fx := opensyncNewPushFixture(t)
	fx.writeConfig(t, map[string]any{"gofmt": true})
	fx.commitFile(t, "bad.go", "package main\nfunc main(){\n}\n", "add unformatted go file")
	refsBefore := opensyncTestBareRef(t, fx.bare, "refs/heads/main")

	code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code != 4 {
		t.Fatalf("gofmt 开启且有未格式化文件应停在测试步骤 exit 4，得 %d（stdout=%q stderr=%q）", code, out, errOut)
	}
	rep := opensyncParsePushJSON(t, out)
	if rep.OK || rep.StepStopped != "tests" || rep.Tests.Skipped {
		t.Fatalf("gofmt 失败报告字段不符：%+v", rep)
	}
	if !strings.Contains(rep.Error, "bad.go") || !strings.Contains(errOut, "bad.go") {
		t.Fatalf("gofmt 失败说明应列出未格式化文件 bad.go：error=%q stderr=%q", rep.Error, errOut)
	}
	if refsAfter := opensyncTestBareRef(t, fx.bare, "refs/heads/main"); refsAfter != refsBefore {
		t.Fatalf("gofmt 失败不应推送远端：%q -> %q", refsBefore, refsAfter)
	}

	// 格式化后再推同一配置应通过。
	fx.commitFile(t, "bad.go", "package main\n\nfunc main() {\n}\n", "format go file")
	code2, out2, errOut2 := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
	if code2 != 0 {
		t.Fatalf("格式化后 gofmt 门应通过并推送成功 exit 0，得 %d（stdout=%q stderr=%q）", code2, out2, errOut2)
	}
}

func TestOpensyncPushTimeoutHintsPrePushHook(t *testing.T) {
	const hint = "仓库启用了 pre-push 钩子，它会在每次推送时运行；请调大 push_timeout_sec，或设 push_no_verify 为 true"
	outHook, errHook := runTimeoutPushPair(t, true)
	if !strings.Contains(outHook+errHook, hint) {
		t.Fatalf("有 pre-push 钩子时超时失败文本应含提示句：stdout=%q stderr=%q", outHook, errHook)
	}
	outNoHook, errNoHook := runTimeoutPushPair(t, false)
	if strings.Contains(outNoHook+errNoHook, "pre-push 钩子") {
		t.Fatalf("无 pre-push 钩子时不应出现钩子提示：stdout=%q stderr=%q", outNoHook, errNoHook)
	}
}

// runTimeoutPushPair 在独立子测试中跑一次推送超时（假 git 与 PATH 的 t.Setenv
// 需在子测试结束时还原，避免同一测试里二次启用假 git 时 PATH 残留旧副本）。
func runTimeoutPushPair(t *testing.T, withHook bool) (stdout, stderr string) {
	t.Helper()
	name := "无钩子"
	if withHook {
		name = "有钩子"
	}
	t.Run(name, func(t *testing.T) {
		fx := opensyncNewPushFixture(t)
		if withHook {
			opensyncTestGit(t, fx.repo, "config", "core.hooksPath", ".githooks")
			hookPath := filepath.Join(fx.repo, ".githooks", "pre-push")
			if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				if err := os.Chmod(hookPath, 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}
		fx.writeConfig(t, map[string]any{
			"strategies":       []string{"direct"},
			"push_timeout_sec": 1,
		})
		t.Setenv(fakeGitRecordEnv, "")
		opensyncTestEnableFakeGit(t, "push-hang")
		start := time.Now()
		code, out, errOut := opensyncTestPush(t, "--config", fx.cfgPath, "--json")
		elapsed := time.Since(start)
		if code != 5 {
			t.Fatalf("推送挂住超时应全部路线失败 exit 5，得 %d（stdout=%q stderr=%q）", code, out, errOut)
		}
		if elapsed > 20*time.Second {
			t.Fatalf("推送超时应在合理时间内返回，实际耗时 %v", elapsed)
		}
		rep := opensyncParsePushJSON(t, out)
		if rep.OK || rep.StepStopped != "push" || len(rep.Strategies) != 1 || rep.Strategies[0].Status != "failed" {
			t.Fatalf("超时报告字段不符：%+v", rep)
		}
		stdout, stderr = out, errOut
	})
	return stdout, stderr
}
