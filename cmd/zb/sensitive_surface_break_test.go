// 敏感面提醒源找茬测试（2026-12-10，tester）：攻击路径形态/时间窗/去重留痕/
// 清单怪输入/payload 怪形态/大提交/预算。断言对象一律是「正确行为」，因此
// 失败=暴露问题。已确认的产品缺陷（D1~D5）在 R2 修复后直接执行断言；平台
// 无法构造的用例（CRLF 文件名/符号链接权限）仍以 t.Skip 记录覆盖缺口。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// sensBreakFakeGitSrc 假 git 源码骨架：diff-tree 恒睡 5s 后失败；log 分支由
// __LOG_BRANCH__ 替换（hang=睡 5s 失败，logOK=立即输出 5 笔伪提交）。
const sensBreakFakeGitSrc = `package main

import (
	"os"
	"strings"
	"time"
)

func main() {
	args := strings.Join(os.Args[1:], " ")
	if strings.Contains(args, "diff-tree") {
		time.Sleep(5 * time.Second)
		os.Exit(1)
	}
	if strings.Contains(args, " log ") {
		__LOG_BRANCH__
	}
	os.Exit(1)
}
`

// newSensitiveRepoAt 指定目录建临时 git 仓（基线提交）：中文仓库路径用例用。
func newSensitiveRepoAt(t *testing.T, repo string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过 hook 级用例")
	}
	isolateSensitiveGit(t)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	sensGit(t, repo, "init", "-q")
	sensGit(t, repo, "config", "user.email", "t@example.com")
	sensGit(t, repo, "config", "user.name", "t")
	sensWrite(t, repo, "README.md", "base")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "init")
}

// sensBreakFakeGit 编译假 git 并预热（Defender 首扫可能拖过源内 800ms 超时）。
func sensBreakFakeGit(t *testing.T, mode string) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go 不在 PATH：跳过假 git 预算用例")
	}
	logBranch := "\t\ttime.Sleep(5 * time.Second)\n\t\tos.Exit(1)"
	if mode == "logOK" {
		logBranch = "\t\tfor i := 0; i < 5; i++ {\n" +
			"\t\t\tos.Stdout.WriteString(\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\\x1f1700000000\\x1fmsg\\n\")\n" +
			"\t\t}\n\t\tos.Exit(0)"
	}
	src := strings.Replace(sensBreakFakeGitSrc, "__LOG_BRANCH__", logBranch, 1)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fakegit.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	cmd := exec.Command(goBin, "build", "-o", filepath.Join(dir, name), "fakegit.go")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("编译假 git 失败（跳过）：%v\n%s", err, out)
	}
	// 预热：--version 走快速分支，避免首次扫描占用源内超时。
	_ = exec.Command(filepath.Join(dir, name), "--version").Run()
	return dir
}

// sensBreakUseFakeGit 把假 git 前置到 PATH 并核实 LookPath 真指向它。
func sensBreakUseFakeGit(t *testing.T, fakeDir string) {
	t.Helper()
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p, err := exec.LookPath("git")
	if err != nil || !strings.EqualFold(filepath.Dir(p), fakeDir) {
		t.Fatalf("假 git 未生效：LookPath=%q err=%v fakeDir=%q", p, err, fakeDir)
	}
}

// sensBreakMSYSPath Windows 原生路径转 MSYS 形态（C:\x → /c/x）。
func sensBreakMSYSPath(p string) string {
	p = filepath.ToSlash(p)
	if len(p) >= 2 && p[1] == ':' {
		p = "/" + strings.ToLower(p[:1]) + p[2:]
	}
	return p
}

// ---- 路径形态（*1） ----

// TestBreakSensitiveQuotedFilenames git 默认 core.quotepath=true：非 ASCII/
// 引号路径输出为带引号的八进制转义（"internal/guard/\346..."），逐字前缀
// 匹配必须能处理；否则敏感目录里的中文名文件永久漏报。
func TestBreakSensitiveQuotedFilenames(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	// Windows 文件名禁用 ASCII 双引号/控制字符，中文名是默认 core.quotepath
	// 转义路径在本平台的代表（引号/反斜杠/控制字符同属一类漏报）。
	sensWrite(t, repo, "internal/guard/测试.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "quoted names")
	rawDiff := sensGit(t, repo, "diff-tree", "--root", "-m", "--no-commit-id", "--name-only", "-r", "HEAD", "--")
	t.Logf("git diff-tree 原始输出=%q（隔离全局配置后 core.quotepath 为默认 true）", rawDiff)
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m quoted", "[master abc] quoted names"))
	t.Logf("实际 stdout=%q", out)
	ctx := assertSensitiveContext(t, out)
	for _, want := range []string{"internal/guard/测试.go"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("提醒应列出 %q，得 %q", want, ctx)
		}
	}
}

// TestBreakSensitiveCRLFFilename 文件名含 CR 的提交：git 对控制字符加引号
// 转义，匹配链必须能还原；Windows 文件名禁用控制字符，仅非 Windows 覆盖。
func TestBreakSensitiveCRLFFilename(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 文件名禁控制字符，无法构造含 CR/LF 的文件名（覆盖缺口已记录）")
	}
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/a\rb.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "crlf name")
	payload := sensitivePayload(t, "Bash", repo, "git commit -m crlf", "[master abc] crlf")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	t.Logf("实际 stdout=%q", out.String())
	if !strings.Contains(assertSensitiveContext(t, out.String()), "guard") {
		t.Fatalf("CR 文件名提交应命中，得 %q", out.String())
	}
}

// TestBreakSensitiveRenameOutOfSensitive 把敏感文件改名到非敏感路径并提交：
// 删除侧也是敏感改动，应当提醒（diff-tree 默认不做重命名检测，旧路径以 D 行
// 列出；实测即使 diff.renames=true 亦如此）。
func TestBreakSensitiveRenameOutOfSensitive(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	// 加入敏感文件的那笔放到窗外，确保提醒只能来自改名提交本身。
	sensGitAt(t, repo, time.Now().Add(-10*time.Minute).Unix(), "commit", "-q", "-m", "add guard")
	sensGit(t, repo, "mv", "internal/guard/rule.go", "moved.go")
	sensGit(t, repo, "commit", "-q", "-m", "move out")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m move", "[master abc] move out"))
	ctx := assertSensitiveContext(t, out)
	if !strings.Contains(ctx, "internal/guard/rule.go") {
		t.Fatalf("敏感目录改名离开应列出旧路径，得 %q", ctx)
	}
}

// ---- 时间窗（*2） ----

// TestBreakSensitiveBackdatedCommit 提交时间被回填到 6 分钟前：超出 300s 窗
// 不提醒（契约口径，记录为可接受边界：时钟偏移/补记提交会静默漏报）。
func TestBreakSensitiveBackdatedCommit(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGitAt(t, repo, time.Now().Add(-6*time.Minute).Unix(), "commit", "-q", "-m", "backdated guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m backdated", "[master abc] backdated guard"))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("300s 窗外的提交不应提醒（现状=契约口径），得 %q", out)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, sensitiveHitsFile)); !os.IsNotExist(err) {
		t.Fatalf("窗外提交不应留痕（err=%v）", err)
	}
}

// TestBreakSensitiveFutureCommit 提交时间在 2 分钟后（时钟回拨/时区怪值）：
// --since 过滤仍应包含它并提醒。
func TestBreakSensitiveFutureCommit(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGitAt(t, repo, time.Now().Add(2*time.Minute).Unix(), "commit", "-q", "-m", "future guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m future", "[master abc] future guard"))
	if !strings.Contains(assertSensitiveContext(t, out), "internal/guard/rule.go") {
		t.Fatalf("未来时间戳提交应命中，得 %q", out)
	}
}

// TestBreakSensitiveOtherTerminalCommit 窗口内混入别的终端直接提交（不经
// hook）+ 本次命令实际没产生提交（git 失败但 shell || true 成功）：会提醒
// 别人的提交。提醒目标真实且未提醒过，但文案「本次提交」归因不精确。
func TestBreakSensitiveOtherTerminalCommit(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sha := sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "direct guard")
	headBefore := strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD"))

	// 证明确实没产生新提交：无暂存内容时 git commit 必失败。
	p := exec.Command("git", "-C", repo, "-c", "commit.gpgsign=false", "commit", "-m", "noop")
	if out, err := p.CombinedOutput(); err == nil {
		t.Fatalf("夹具错误：工作区应无可提交内容，git 却成功：%s", out)
	}
	if headAfter := strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD")); headAfter != headBefore {
		t.Fatalf("夹具错误：HEAD 被移动 %s → %s", headBefore, headAfter)
	}

	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m noop || true", "nothing to commit, working tree clean"))
	ctx := assertSensitiveContext(t, out)
	if !strings.Contains(ctx, sensShort(sha)) {
		t.Fatalf("应提醒窗口内未提醒过的敏感提交 %s，得 %q", sensShort(sha), ctx)
	}
	t.Logf("可接受边界：提醒归属到本次未产出提交的命令，实际命中 %s", sensShort(sha))
}

// TestBreakSensitiveWindowCommitCap 一次连打 6 笔业务提交、最早一笔触敏：
// 契约明示最多核对最近 5 笔 → 最早敏感笔漏报，且窗口过后永久漏报。
func TestBreakSensitiveWindowCommitCap(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/a.go", "package guard\n", "oldest sensitive")
	for i := 0; i < 5; i++ {
		sensCommit(t, repo, fmt.Sprintf("docs/n%d.md", i), "note\n", fmt.Sprintf("doc %d", i))
	}
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m doc4", "[master abc] doc 4"))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("按契约最多 5 笔，最早敏感笔应漏报（现状），但出现了提醒 %q", out)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, sensitiveHitsFile)); !os.IsNotExist(err) {
		t.Fatalf("漏报不应留痕（err=%v）", err)
	}
	t.Logf("可接受边界（代码注释明示）：窗内超过 %d 笔时更早提交永久漏报", sensitiveMaxCommits)
}

// ---- 去重留痕 ----

// TestBreakSensitiveTruncatedHitsTail 留痕末行被截断（无换行）后追加新记录：
// 新行会与残行粘连成非法 JSON → 去重失效（同提交每次重复提醒）+ 留痕污染。
func TestBreakSensitiveTruncatedHitsTail(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sha := sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	hitsPath := filepath.Join(dataRoot, sensitiveHitsFile)
	if err := os.WriteFile(hitsPath, []byte(`{"commit":"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef`), 0o644); err != nil {
		t.Fatal(err)
	}
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	out1 := runSensitiveHook(t, dataDir, payload)
	ctx := assertSensitiveContext(t, out1)
	_ = ctx // 提醒本身必须照发（fail-open 的一部分）

	raw, err := os.ReadFile(hitsPath)
	if err != nil {
		t.Fatal(err)
	}
	var badLines []string
	lastCommit := ""
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var rec sensHitRecord
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			badLines = append(badLines, ln)
			continue
		}
		lastCommit = rec.Commit
	}
	out2 := runSensitiveHook(t, dataDir, payload)
	t.Logf("留痕原文=%q；第二次 stdout=%q", string(raw), out2)
	if len(badLines) != 0 {
		t.Errorf("留痕含非法行（新记录被残行熔断）：%q", badLines[0])
	}
	if lastCommit != sha {
		t.Errorf("末行记录应为本笔 %s，得 %q（原文 %q）", sha, lastCommit, string(raw))
	}
	if strings.TrimSpace(out2) != "" {
		t.Errorf("同 sha 第二次应去重零输出，得 %q", out2)
	}
}

// TestBreakSensitiveHitsFileIsDirectory 留痕路径是目录：读/写均失败但提醒
// 照发（fail-open；无去重=宁多提醒）。
func TestBreakSensitiveHitsFileIsDirectory(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	if err := os.MkdirAll(filepath.Join(dataRoot, sensitiveHitsFile), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	if !strings.Contains(assertSensitiveContext(t, runSensitiveHook(t, dataDir, payload)), "tester") {
		t.Fatal("留痕不可写时提醒仍须发出")
	}
	// 第二次仍提醒（读不到留痕=无去重，宁多提醒）。
	if strings.TrimSpace(runSensitiveHook(t, dataDir, payload)) == "" {
		t.Fatal("留痕不可读时应按无去重继续提醒（fail-open 口径）")
	}
}

// TestBreakSensitiveHitsFileReadOnly 留痕只读：写失败静默，提醒照发。
func TestBreakSensitiveHitsFileReadOnly(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	hitsPath := filepath.Join(dataRoot, sensitiveHitsFile)
	if err := os.WriteFile(hitsPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hitsPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hitsPath, 0o666) })
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m guard", "[master abc] guard"))
	if !strings.Contains(assertSensitiveContext(t, out), "tester") {
		t.Fatalf("留痕只读不应挡提醒，得 %q", out)
	}
}

// TestBreakSensitiveHitsOversizeTail 留痕超 64KiB：尾读仍应解析出末尾记录，
// 新 sha 去重照常生效。
func TestBreakSensitiveHitsOversizeTail(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	var b strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&b, "{\"commit\":\"%040d\",\"time\":\"t\",\"root\":\"r\",\"files\":[]}\n", i)
	}
	if b.Len() <= sensitiveHitsTailBytes {
		t.Fatalf("夹具未超尾读上限：%d", b.Len())
	}
	if err := os.WriteFile(filepath.Join(dataRoot, sensitiveHitsFile), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	if !strings.Contains(assertSensitiveContext(t, runSensitiveHook(t, dataDir, payload)), "tester") {
		t.Fatal("超大留痕不应挡提醒")
	}
	if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
		t.Fatalf("新 sha 应写入末尾并被尾读去重，第二次零输出，得 %q", out)
	}
}

// TestBreakSensitiveHugeHitRecordDedup 单条留痕记录自身超 64KiB（一次提交
// 命中数千文件时生产代码就会写出这种行）：尾读丢首个残行会把整条记录丢掉，
// 同 sha 去重失效→每次提交重复提醒。
func TestBreakSensitiveHugeHitRecordDedup(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sha := sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	files := make([]string, 0, 3000)
	for i := 0; i < 3000; i++ {
		files = append(files, fmt.Sprintf("internal/guard/generated/f%05d.go", i))
	}
	if err := appendSensitiveHit(dataRoot, repo, sha, files); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dataRoot, sensitiveHitsFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= sensitiveHitsTailBytes {
		t.Fatalf("夹具未超尾读上限：%d", len(raw))
	}
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m guard", "[master abc] guard"))
	t.Logf("留痕大小=%d；同 sha 已留痕时 stdout=%q", len(raw), out)
	if strings.TrimSpace(out) != "" {
		t.Fatalf("同 sha 已有合法留痕（>64KiB）应去重零输出，得 %q", out)
	}
}

// TestBreakSensitiveDedupUsesFullSHA 去重按完整 sha 比较（非短前缀）：共享
// 12 位前缀的两笔不应互相吞掉。
func TestBreakSensitiveDedupUsesFullSHA(t *testing.T) {
	root := t.TempDir()
	a := "abcdef123456" + strings.Repeat("a", 28)
	b := "abcdef123456" + strings.Repeat("b", 28)
	content := fmt.Sprintf("{\"commit\":%q}\n{\"commit\":%q}\n", a, b)
	if err := os.WriteFile(filepath.Join(root, sensitiveHitsFile), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	shas := loadSensitiveHitSHAs(root)
	if len(shas) != 2 || !shas[a] || !shas[b] {
		t.Fatalf("应保留两个完整 sha，得 %v", shas)
	}
	if shas["abcdef123456"] {
		t.Fatal("12 位前缀不应成为去重键（代码按完整 40 位比较）")
	}
}

// ---- 清单怪输入（*7） ----

// TestBreakSensitiveManifestWeirdEntries 清单怪条目：尾斜杠/大写/通配符/
// 绝对路径/行内注释/空串/`.`/`*` 的解析与匹配口径。
func TestBreakSensitiveManifestWeirdEntries(t *testing.T) {
	content := strings.Join([]string{
		"internal/guard/",
		"INTERNAL/GUARD",
		"internal/guard/*",
		"/internal/guard",
		"internal/guard # 核心",
		"//",
		".",
		"*",
		"../escape",
	}, "\n")
	got := parseSensitivePaths([]byte(content))
	want := []string{"internal/guard", "internal/guard", "internal/guard/*", "internal/guard # 核心", ".", "*"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("解析结果应 %v，得 %v", want, got)
	}
	cases := []struct {
		name    string
		files   []string
		entries []string
		want    int
	}{
		{"目录前缀命中", []string{"internal/guard/x.go"}, []string{"internal/guard"}, 1},
		{"大写条目归一后命中", []string{"internal/guard/x.go"}, []string{"internal/guard"}, 1},
		{"通配符是字面量不展开", []string{"internal/guard/x.go"}, []string{"internal/guard/*"}, 0},
		{"行内注释是字面量不剥离", []string{"internal/guard/x.go"}, []string{"internal/guard # 核心"}, 0},
		{"点号不是全命中", []string{"internal/guard/x.go", "README.md"}, []string{"."}, 0},
		{"星号不是全命中", []string{"internal/guard/x.go", "README.md"}, []string{"*"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if n := len(matchSensitiveFiles(c.files, c.entries)); n != c.want {
				t.Fatalf("命中数应 %d，得 %d", c.want, n)
			}
		})
	}
}

// TestBreakSensitiveManifestIsDirectory 清单路径是目录：读失败=功能关闭
// （fail-open），不得 panic、不得起 git。
func TestBreakSensitiveManifestIsDirectory(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, sensitiveListDir, sensitiveListName), 0o755); err != nil {
		t.Fatal(err)
	}
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	if !isSensitiveSurfaceCandidate([]byte(payload)) {
		t.Fatal("候选判定应为真（源会进入后因清单不可读退出）")
	}
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot); code != 0 || out.Len() != 0 {
		t.Fatalf("清单为目录应静默关闭（code=%d out=%q）", code, out.String())
	}
}

// TestBreakSensitiveManifestOversizeSingleLine 单条超长行使整份清单超 64KiB：
// 整体忽略（fail-closed，静默）。
func TestBreakSensitiveManifestOversizeSingleLine(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, sensitiveListDir), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "internal/guard/\n" + strings.Repeat("x", sensitiveListMaxBytes) + "\n"
	if err := os.WriteFile(filepath.Join(repo, sensitiveListDir, sensitiveListName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadSensitivePaths(repo); got != nil {
		t.Fatalf("超限清单应整体忽略（含合法首行），得 %v", got)
	}
}

// TestBreakSensitiveManifestSymlinkOutside 清单是指向仓库外的符号链接：会被
// 跟随读取。只影响提醒面（匹配对象仍在仓库内），无内容外泄。
func TestBreakSensitiveManifestSymlinkOutside(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside-list.txt")
	if err := os.WriteFile(outside, []byte("internal/guard/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := newSensitiveRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, sensitiveListDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, sensitiveListDir, sensitiveListName)); err != nil {
		t.Skipf("无法创建符号链接（权限不足，跳过）：%v", err)
	}
	if got := loadSensitivePaths(repo); len(got) != 1 || got[0] != "internal/guard" {
		t.Fatalf("应跟随符号链接读到条目，得 %v", got)
	}
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, t.TempDir()); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if !strings.Contains(assertSensitiveContext(t, out.String()), "tester") {
		t.Fatalf("符号链接清单应生效，得 %q", out.String())
	}
}

// ---- 文案注入与截断（*8） ----

// TestBreakSensitiveMessageInjectionChars 命中文件名含 `}`/反引号/超长名：
// 输出仍须是合法单行 JSON 且仅 additionalContext 键。
func TestBreakSensitiveMessageInjectionChars(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	// 60 字符名：足够验证长名不被截断，又不触发 Windows MAX_PATH（git add 会拒）。
	longName := "internal/guard/" + strings.Repeat("long", 15) + ".go"
	for _, name := range []string{"internal/guard/brace}.go", "internal/guard/tick`x.go", longName} {
		sensWrite(t, repo, name, "package guard\n")
	}
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "inject chars")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m inject", "[master abc] inject"))
	ctx := assertSensitiveContext(t, out) // 单行 + 单键校验
	for _, want := range []string{"brace}.go", "tick`x.go", filepath.Base(longName)} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("文案应含 %q，得 %q", want, ctx)
		}
	}
}

// TestBreakSensitiveTruncateListedTwenty 命中 25 个文件：文案最多列 20 条，
// 其余以「…等 25 个」截断，总数不得错。
func TestBreakSensitiveTruncateListedTwenty(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	for i := 1; i <= 25; i++ {
		sensWrite(t, repo, fmt.Sprintf("internal/guard/f%02d.go", i), "package guard\n")
	}
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "many files")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m many", "[master abc] many"))
	ctx := assertSensitiveContext(t, out)
	listed := 0
	for _, ln := range strings.Split(ctx, "\n") {
		if strings.HasPrefix(ln, "- ") {
			listed++
		}
	}
	if listed != sensitiveMaxListed {
		t.Fatalf("应只列 %d 条，得 %d（文案 %q）", sensitiveMaxListed, listed, ctx)
	}
	if !strings.Contains(ctx, "…等 25 个") || !strings.Contains(ctx, "25 个文件") {
		t.Fatalf("截断与总数文案不对，得 %q", ctx)
	}
}

// ---- payload 怪输入（*9） ----

// TestBreakSensitivePayloadMissingCwd 缺 cwd：零 IO 早退、零输出、零留痕。
func TestBreakSensitivePayloadMissingCwd(t *testing.T) {
	dataRoot := t.TempDir()
	raw := `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"git commit -m x"}}`
	if isSensitiveSurfaceCandidate([]byte(raw)) {
		t.Fatal("缺 cwd 不应进入敏感面源")
	}
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(raw), &out, dataRoot); code != 0 || out.Len() != 0 {
		t.Fatalf("缺 cwd 应零输出（code=%d out=%q）", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(dataRoot, sensitiveHitsFile)); !os.IsNotExist(err) {
		t.Fatalf("不应留痕（err=%v）", err)
	}
}

// TestBreakSensitivePayloadSubdirCwd cwd 是仓库子目录：根上探应仍命中。
func TestBreakSensitivePayloadSubdirCwd(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := sensitivePayload(t, "Bash", sub, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if !strings.Contains(assertSensitiveContext(t, out.String()), "internal/guard/rule.go") {
		t.Fatalf("子目录 cwd 应上探仓库根并命中，得 %q", out.String())
	}
}

// TestBreakSensitivePayloadCamelCaseKeys toolInput（camelCase）不是契约键：
// 不触发（ZCode 传 tool_input；记录为可接受边界）。
func TestBreakSensitivePayloadCamelCaseKeys(t *testing.T) {
	repo := t.TempDir()
	raw := fmt.Sprintf(`{"hook_event_name":"PostToolUse","tool_name":"Bash","cwd":%q,"toolInput":{"command":"git commit -m x"}}`, repo)
	if isSensitiveSurfaceCandidate([]byte(raw)) {
		t.Fatal("camelCase 键不应进入敏感面源")
	}
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(raw), &out, t.TempDir()); code != 0 || out.Len() != 0 {
		t.Fatalf("应零输出（code=%d out=%q）", code, out.String())
	}
}

// TestBreakSensitivePayloadLowercaseBash tool_name 小写 bash：契约要求精确
// "Bash"，不触发（记录为可接受边界）。
func TestBreakSensitivePayloadLowercaseBash(t *testing.T) {
	repo := t.TempDir()
	raw := sensitivePayload(t, "bash", repo, "git commit -m x", "x")
	if isSensitiveSurfaceCandidate([]byte(raw)) {
		t.Fatal("小写 bash 不应进入敏感面源（契约精确匹配 Bash）")
	}
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(raw), &out, t.TempDir()); code != 0 || out.Len() != 0 {
		t.Fatalf("应零输出（code=%d out=%q）", code, out.String())
	}
}

// TestBreakSensitivePayloadMSYSCwd cwd 为 MSYS 形态 /c/...：原生 Go 路径语义
// 解析不到仓库 → 静默漏报（ZCode 实际传原生路径，记录为可接受边界）。
func TestBreakSensitivePayloadMSYSCwd(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("MSYS 形态仅 Windows 适用")
	}
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	msys := sensBreakMSYSPath(repo)
	if msys == repo {
		t.Fatalf("夹具错误：MSYS 转换未生效（%q）", msys)
	}
	payload := sensitivePayload(t, "Bash", msys, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot); code != 0 || out.Len() != 0 {
		t.Fatalf("MSYS cwd 现状=静默漏报（可接受边界，ZCode 传原生路径）：code=%d out=%q", code, out.String())
	}
}

// TestBreakSensitivePayloadExtendedPathCwd cwd 带 \\?\ 前缀：Windows 扩展
// 路径应照常命中（stat 与 git -C 均支持）。
func TestBreakSensitivePayloadExtendedPathCwd(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("扩展路径仅 Windows 适用")
	}
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	ext := `\\?\` + filepath.Clean(repo)
	payload := sensitivePayload(t, "Bash", ext, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if !strings.Contains(assertSensitiveContext(t, out.String()), "internal/guard/rule.go") {
		t.Fatalf("扩展路径 cwd 应命中，得 %q", out.String())
	}
}

// ---- 大提交与中文仓库路径 ----

// TestBreakSensitiveBigCommit5000 一次提交 5000 个文件、其中 1 个触敏：应
// 命中；记录本轮 hook 耗时（本源 1 次 log + 1 次 diff-tree）。
func TestBreakSensitiveBigCommit5000(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	bulk := filepath.Join(repo, "bulk")
	if err := os.MkdirAll(bulk, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if err := os.WriteFile(filepath.Join(bulk, fmt.Sprintf("f%05d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sensWrite(t, repo, "internal/guard/one.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "5000 files")
	payload := sensitivePayload(t, "Bash", repo, "git commit -m many", "[master abc] many")
	start := time.Now()
	out := runSensitiveHook(t, dataDir, payload)
	elapsed := time.Since(start)
	ctx := assertSensitiveContext(t, out)
	if !strings.Contains(ctx, "internal/guard/one.go") {
		t.Fatalf("5000 文件提交应命中唯一敏感文件，得 %q", ctx)
	}
	t.Logf("5000 文件提交 hook 耗时 %v", elapsed)
	if elapsed >= 5*time.Second {
		t.Fatalf("hook 耗时 %v 超过注册超时 5000ms", elapsed)
	}
}

// TestBreakSensitiveChineseRepoPath 仓库路径本身含中文：清单加载与 git -C
// 都应正常，命中必须提醒（中文路径用例必须覆盖）。
func TestBreakSensitiveChineseRepoPath(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "中文仓库")
	newSensitiveRepoAt(t, repo)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m guard", "[master abc] guard"))
	if !strings.Contains(assertSensitiveContext(t, out), "internal/guard/rule.go") {
		t.Fatalf("中文仓库路径应正常命中，得 %q", out)
	}
}

// ---- 超时与预算（*6） ----

// TestBreakSensitiveGitHangTimeoutFailOpen 假 git 每次睡 5s：源内 0.8s 超时
// 后 fail-open（exit 0、零输出），不得拖到 5s。
func TestBreakSensitiveGitHangTimeoutFailOpen(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	fake := sensBreakFakeGit(t, "hang")
	sensBreakUseFakeGit(t, fake)
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	start := time.Now()
	code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot)
	elapsed := time.Since(start)
	t.Logf("假 git 挂起时本源耗时 %v（所有 git 调用共享总预算 %v）", elapsed, sensitiveGitBudget)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("挂起应 fail-open（code=%d out=%q）", code, out.String())
	}
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("单次 git 超时后应快速返回，实测 %v", elapsed)
	}
}

// TestBreakSensitiveWorstCaseSourceTime 本源最坏路径：log 成功返回 5 笔，
// 5 次 diff-tree 全部超时（5×800ms）。记录数字供整 hook 预算核算。
func TestBreakSensitiveWorstCaseSourceTime(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataRoot := t.TempDir()
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	fake := sensBreakFakeGit(t, "logOK")
	sensBreakUseFakeGit(t, fake)
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	start := time.Now()
	code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot)
	elapsed := time.Since(start)
	t.Logf("本源最坏路径（log 快速返回 5 笔 + diff-tree 全挂起，单一总预算 %v）耗时 %v", sensitiveGitBudget, elapsed)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("全超时应 fail-open（code=%d out=%q）", code, out.String())
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("本源自身耗时 %v 已触 hook 注册超时 5000ms", elapsed)
	}
}

// TestBreakSensitiveHookBudgetExceededOnGitHang 本源总预算（R2 D5 部分修）：
// git 挂起时本源所有调用共享 1.2s 总预算，自身总耗时 ≤1.5s 且恒 exit 0；
// ledger 源既有 5s 超时不在本源处理（整 hook 仍可能超注册上限，见
// 文档已知边界）。
func TestBreakSensitiveHookBudgetExceededOnGitHang(t *testing.T) {
	repo := newSensitiveRepo(t)
	_, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	fake := sensBreakFakeGit(t, "hang")
	sensBreakUseFakeGit(t, fake)
	payload := sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard")
	var out bytes.Buffer
	start := time.Now()
	code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot)
	elapsed := time.Since(start)
	t.Logf("git 挂起时本源总耗时 %v（单一总预算 %v）；stdout=%q", elapsed, sensitiveGitBudget, out.String())
	if code != 0 || out.Len() != 0 {
		t.Fatalf("挂起应 fail-open（code=%d out=%q）", code, out.String())
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("本源自身在挂起 git 下总耗时 %v 超过 1.5s（总预算 %v）", elapsed, sensitiveGitBudget)
	}
}

// TestBreakSensitiveDryRunTokenInMessage 提交信息里出现 --dry-run 一词（真实
// 提交，引号包裹的 message）被 token 判定误当 dry-run → 漏报。
func TestBreakSensitiveDryRunTokenInMessage(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "feat: support --dry-run in docs")
	cmd := `git commit -m "feat: support --dry-run in docs"`
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo, cmd,
		"[master abc] feat: support --dry-run in docs"))
	t.Logf("实际 stdout=%q", out)
	if !strings.Contains(assertSensitiveContext(t, out), "internal/guard/rule.go") {
		t.Fatalf("信息含 --dry-run 的真实敏感提交应提醒，得 %q", out)
	}
}
