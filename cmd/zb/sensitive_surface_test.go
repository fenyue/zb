// 敏感面提醒源测试（2026-12-10）：纯函数表驱动（清单解析/归一/匹配/上限）
// + hook 级（posttoolRun 真 git 临时仓 + 假 HOME/假数据根，零真实环境）。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
	"zb/internal/paths"
)

// ---- 纯函数 ----

func TestSensitiveParsePaths(t *testing.T) {
	content := strings.Join([]string{
		"# 整行注释",
		"",
		"   ",
		"internal/guard/",
		"./cmd/zb/main.go",
		"../escape",
		"docs/../secret",
		`C:\Windows\System32`,
		`\\server\share`,
		"/abs/path",
		"docs/Guide.md",
	}, "\r\n")
	got := parseSensitivePaths([]byte(content))
	want := []string{"internal/guard", "cmd/zb/main.go", "docs/guide.md"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("条目解析应 %v，得 %v", want, got)
	}
}

func TestSensitiveMatch(t *testing.T) {
	entries := parseSensitivePaths([]byte("internal/guard/\ncmd/zb/main.go\n"))
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"目录前缀命中", "internal/guard/x.go", true},
		{"目录自身命中", "internal/guard", true},
		{"同前缀不同目录不误命中", "internal/guardx/x.go", false},
		{"文件全等命中", "cmd/zb/main.go", true},
		{"文件前缀不误命中", "cmd/zb/main.go.bak", false},
		{"大小写不敏感", "CMD/ZB/Main.Go", true},
		{"反斜杠路径归一", `internal\guard\y.go`, true},
		{"仓库根之外路径不参与", "../outside/x.go", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := len(matchSensitiveFiles([]string{c.path}, entries)) > 0
			if got != c.want {
				t.Fatalf("%q 匹配结果应 %v，得 %v", c.path, c.want, got)
			}
		})
	}
}

func TestSensitiveLoadPathsMissingAndOversize(t *testing.T) {
	root := t.TempDir()
	if got := loadSensitivePaths(root); got != nil {
		t.Fatalf("清单不存在应关闭功能（nil），得 %v", got)
	}
	// 超 64KiB 整体忽略（不截断半份清单）。
	var b strings.Builder
	for b.Len() <= sensitiveListMaxBytes {
		b.WriteString("# padding padding padding padding\n")
	}
	if err := os.MkdirAll(filepath.Join(root, sensitiveListDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, sensitiveListDir, sensitiveListName),
		[]byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadSensitivePaths(root); got != nil {
		t.Fatalf("清单超限应整体忽略，得 %v", got)
	}
}

func TestSensitiveParseBOM(t *testing.T) {
	got := parseSensitivePaths([]byte("\xef\xbb\xbfinternal/guard/\n"))
	if len(got) != 1 || got[0] != "internal/guard" {
		t.Fatalf("带 BOM 清单首行应解析出 internal/guard，得 %v", got)
	}
}

func TestSensitiveLoadPathsBOM(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, sensitiveListDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, sensitiveListDir, sensitiveListName),
		[]byte("\xef\xbb\xbfinternal/guard/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := loadSensitivePaths(root)
	if len(got) != 1 || got[0] != "internal/guard" {
		t.Fatalf("带 BOM 文件加载应得 internal/guard，得 %v", got)
	}
}

func TestSensitiveLoadHitSHAsTail(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, sensitiveHitsFile)
	// 坏行 + 正常行：只收合法行的 sha。
	if err := os.WriteFile(path, []byte("not json\n{\"commit\":\"abc123\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadSensitiveHitSHAs(root); len(got) != 1 || !got["abc123"] {
		t.Fatalf("应只收合法行 sha，得 %v", got)
	}
	// 超 64KiB 填充 + 末尾合法行：截断起点落在填充中间，仍应解析到末尾行。
	var b bytes.Buffer
	for b.Len() <= sensitiveHitsTailBytes {
		b.WriteString("xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
	}
	b.WriteString("\n{\"commit\":\"def456\"}\n")
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadSensitiveHitSHAs(root); len(got) != 1 || !got["def456"] {
		t.Fatalf("尾读应解析到末尾 sha，得 %v", got)
	}
}

// ---- hook 级（真 git 临时仓；git 不可用则 skip） ----

func sensGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func sensWrite(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// isolateSensitiveGit 隔离全局 git 配置：GIT_CONFIG_GLOBAL 指空文件（不存在
// 即空配置）、禁系统配置，防机器级 gpgsign/hooks 让提交硬失败。
func isolateSensitiveGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// sensGitAt 指定提交时间跑 git（造「窗口外的历史提交」夹具）。
func sensGitAt(t *testing.T, dir string, unix int64, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("GIT_AUTHOR_DATE=%d +0000", unix),
		fmt.Sprintf("GIT_COMMITTER_DATE=%d +0000", unix))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newSensitiveRepo 建临时 git 仓并落一笔基线提交（敏感面提交必须是第二笔起）。
func newSensitiveRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过 hook 级用例")
	}
	isolateSensitiveGit(t)
	repo := t.TempDir()
	sensGit(t, repo, "init", "-q")
	sensGit(t, repo, "config", "user.email", "t@example.com")
	sensGit(t, repo, "config", "user.name", "t")
	sensWrite(t, repo, "README.md", "base")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "init")
	return repo
}

// sensitiveTestEnv 假 HOME+假数据根（--data 指 <root>/db，数据根=<root>），
// 并清空盘符探测防其他源触真实盘。
func sensitiveTestEnv(t *testing.T) (dataDir, dataRoot string) {
	t.Helper()
	isolateSensitiveGit(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	orig := paths.DefaultDriveRoots
	paths.DefaultDriveRoots = nil
	t.Cleanup(func() { paths.DefaultDriveRoots = orig })
	dataRoot = t.TempDir()
	return filepath.Join(dataRoot, "db"), dataRoot
}

func sensitivePayload(t *testing.T, tool, cwd, command, response string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUse",
		"tool_name":       tool,
		"cwd":             cwd,
		"tool_input":      map[string]any{"command": command},
		"tool_response":   response,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func runSensitiveHook(t *testing.T, dataDir, payload string) string {
	t.Helper()
	var out bytes.Buffer
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttoolRun 恒 exit 0，得 %d", code)
	}
	return out.String()
}

// assertSensitiveContext 断言 stdout 为单行 JSON 且仅 additionalContext 键。
func assertSensitiveContext(t *testing.T, out string) string {
	t.Helper()
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		t.Fatal("应输出提醒，得空")
	}
	if strings.Contains(trimmed, "\n") {
		t.Fatalf("stdout 须单行 JSON，得 %q", trimmed)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		t.Fatalf("stdout 非法 JSON: %v（%q）", err, trimmed)
	}
	if len(m) != 1 {
		t.Fatalf("键集合应仅 additionalContext，得 %v", m)
	}
	ctx, ok := m["additionalContext"].(string)
	if !ok || ctx == "" {
		t.Fatalf("additionalContext 应非空字符串，得 %v", m)
	}
	return ctx
}

func TestPosttoolSensitiveCommitHit(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "# 敏感面\ninternal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "touch guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m touch", "[master abc1234] touch guard\n 1 file changed"))

	ctx := assertSensitiveContext(t, out)
	if !strings.Contains(ctx, "tester") {
		t.Fatalf("提醒文案应含 tester，得 %q", ctx)
	}
	if !strings.Contains(ctx, "internal/guard/rule.go") {
		t.Fatalf("提醒文案应列出命中文件，得 %q", ctx)
	}

	// 留痕：<数据根>/sensitive-hits.jsonl 一行合法 JSON。
	raw, err := os.ReadFile(filepath.Join(dataRoot, sensitiveHitsFile))
	if err != nil {
		t.Fatalf("命中应写留痕: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("应恰一行留痕，得 %d 行：%q", len(lines), string(raw))
	}
	var rec struct {
		Time   string   `json:"time"`
		Root   string   `json:"root"`
		Commit string   `json:"commit"`
		Files  []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("留痕非法 JSON: %v（%q）", err, lines[0])
	}
	if rec.Root != filepath.Clean(repo) && normalizeSurfacePath(rec.Root) != normalizeSurfacePath(repo) {
		t.Fatalf("留痕 root 应 %q，得 %q", repo, rec.Root)
	}
	if len(rec.Commit) != 40 {
		t.Fatalf("留痕 commit 应为 40 位 HEAD sha，得 %q", rec.Commit)
	}
	if len(rec.Files) != 1 || rec.Files[0] != "internal/guard/rule.go" {
		t.Fatalf("留痕 files 应含命中文件，得 %v", rec.Files)
	}
}

func TestPosttoolSensitiveCommitMiss(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "docs/note.md", "note\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "doc")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m doc", "[master abc] doc"))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("未命中敏感面应零输出，得 %q", out)
	}
}

func TestPosttoolSensitiveNonCommit(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "touch guard")

	payload := sensitivePayload(t, "Bash", repo, "ls", "README.md")
	// 零 IO 证据：候选判定为假，源不会起任何 git 进程。
	if isSensitiveSurfaceCandidate([]byte(payload)) {
		t.Fatal("非 commit 命令不应进入敏感面源")
	}
	if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
		t.Fatalf("非 commit 命令应零输出，得 %q", out)
	}
}

// sensCommit 写文件并提交，返回完整 sha（造「一次 Bash 连打多笔」素材）。
func sensCommit(t *testing.T, repo, name, content, msg string) string {
	t.Helper()
	sensWrite(t, repo, name, content)
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", msg)
	return strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD"))
}

func sensShort(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// sensHitRecord 留痕行形态（测试断言面）。
type sensHitRecord struct {
	Time   string   `json:"time"`
	Root   string   `json:"root"`
	Commit string   `json:"commit"`
	Files  []string `json:"files"`
}

func readSensitiveHits(t *testing.T, dataRoot string) []sensHitRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataRoot, sensitiveHitsFile))
	if err != nil {
		t.Fatalf("读留痕: %v", err)
	}
	var recs []sensHitRecord
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var rec sensHitRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("留痕非法 JSON: %v（%q）", err, line)
		}
		recs = append(recs, rec)
	}
	return recs
}

// TestPosttoolSensitiveDryRun 预演口径（D3 删除预演识别后）：--dry-run 不
// 产生提交，时效窗内没有未留痕的敏感提交 → 静默且零留痕；随后真实提交
// 同一改动仍会提醒（证明夹具不是空转）。
func TestPosttoolSensitiveDryRun(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A") // 只暂存不提交：--dry-run 不产生新提交
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit --dry-run", "On branch master\nChanges to be committed:\n  new file: internal/guard/rule.go"))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("--dry-run 未产生提交，窗口内无未留痕敏感提交，应零输出，得 %q", out)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, sensitiveHitsFile)); !os.IsNotExist(err) {
		t.Fatalf("--dry-run 不应写留痕（err=%v）", err)
	}
	// 同一改动真实提交后应提醒。
	sensGit(t, repo, "commit", "-q", "-m", "guard")
	if !strings.Contains(assertSensitiveContext(t, runSensitiveHook(t, dataDir,
		sensitivePayload(t, "Bash", repo, "git commit -m guard", "[master abc] guard"))), "tester") {
		t.Fatal("真实提交同一改动应提醒")
	}
}

func TestPosttoolSensitiveCommitThenStatus(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "touch guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m touch && git status",
		"[master abc] touch guard\nOn branch master\nnothing to commit, working tree clean"))
	if !strings.Contains(assertSensitiveContext(t, out), "tester") {
		t.Fatalf("提交后跟 git status 仍应提醒，得 %q", out)
	}
}

func TestPosttoolSensitiveChainedCommits(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sha1 := sensCommit(t, repo, "internal/guard/a.go", "package guard\n", "touch guard")
	sensCommit(t, repo, "docs/note.md", "note\n", "doc")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m doc", "[master def] doc"))
	ctx := assertSensitiveContext(t, out)
	if !strings.Contains(ctx, sensShort(sha1)) {
		t.Fatalf("应报出第一笔敏感提交 %s（不只查 HEAD），得 %q", sensShort(sha1), ctx)
	}
	if strings.Contains(ctx, "docs/note.md") {
		t.Fatalf("第二笔非敏感提交不应列出文件，得 %q", ctx)
	}
	recs := readSensitiveHits(t, dataRoot)
	if len(recs) != 1 || recs[0].Commit != sha1 {
		t.Fatalf("留痕应只有第一笔 %s，得 %+v", sha1, recs)
	}
}

func TestPosttoolSensitiveAmend(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "touch guard")
	sensGit(t, repo, "commit", "--amend", "-q", "-m", "amended")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit --amend -m amended", "[master abc] amended"))
	if !strings.Contains(assertSensitiveContext(t, out), "tester") {
		t.Fatalf("--amend 后应命中并提醒，得 %q", out)
	}
}

func TestPosttoolSensitiveSameShaDedup(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "touch guard")
	payload := sensitivePayload(t, "Bash", repo, "git commit -m touch", "[master abc] touch guard")
	if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) == "" {
		t.Fatal("首次应提醒")
	}
	if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
		t.Fatalf("同一 sha 第二次应零输出，得 %q", out)
	}
	if recs := readSensitiveHits(t, dataRoot); len(recs) != 1 {
		t.Fatalf("同一 sha 只应留痕一行，得 %d", len(recs))
	}
}

// TestPosttoolSensitiveRootCommit 仓库首笔提交（无父）：--root 必须取到文件
// 清单，否则首提敏感面漏报。
func TestPosttoolSensitiveRootCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过 hook 级用例")
	}
	isolateSensitiveGit(t)
	repo := t.TempDir()
	sensGit(t, repo, "init", "-q")
	sensGit(t, repo, "config", "user.email", "t@example.com")
	sensGit(t, repo, "config", "user.name", "t")
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "root guard")
	// 根提交 diff-tree 默认无输出；用 --root 后应命中。
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m root", "[master (root-commit) abc] root guard"))
	if !strings.Contains(assertSensitiveContext(t, out), "internal/guard/rule.go") {
		t.Fatalf("仓库首笔提交应命中并列出文件，得 %q", out)
	}
}

// TestPosttoolSensitiveMergeCommit merge 提交：--root -m 下清单取逐父 diff
// 并集；侧分支提交用窗口外时间，确保命中只能来自 merge 本身。
func TestPosttoolSensitiveMergeCommit(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "list")
	sensGit(t, repo, "checkout", "-q", "-b", "side")
	sensWrite(t, repo, "internal/guard/a.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGitAt(t, repo, time.Now().Add(-time.Hour).Unix(), "commit", "-q", "-m", "old side guard")
	sensGit(t, repo, "checkout", "-q", "-")
	sensWrite(t, repo, "docs/note.md", "note\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "doc")
	// 用 git commit 落 merge 提交（--no-commit 停住后由 commit 完成），
	// 与实际 hook 触发面（git commit）一致。
	sensGit(t, repo, "merge", "-q", "--no-commit", "--no-ff", "side")
	sensGit(t, repo, "commit", "-q", "-m", "merge side")
	mergeSHA := strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD"))
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m merge side", "[master abc] Merge branch 'side'"))
	ctx := assertSensitiveContext(t, out)
	if !strings.Contains(ctx, "internal/guard/a.go") {
		t.Fatalf("merge 提交应取到逐父 diff 并集并命中 a.go，得 %q", ctx)
	}
	if !strings.Contains(ctx, sensShort(mergeSHA)) {
		t.Fatalf("命中提交应为 merge 本身 %s，得 %q", sensShort(mergeSHA), ctx)
	}
	recs := readSensitiveHits(t, dataRoot)
	if len(recs) != 1 || recs[0].Commit != mergeSHA {
		t.Fatalf("留痕应只有 merge 提交 %s，得 %+v", mergeSHA, recs)
	}
}

func TestPosttoolSensitiveGitDashC(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "touch guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", sub,
		"git -C .. commit -m touch", "[master abc] touch guard"))
	if !strings.Contains(assertSensitiveContext(t, out), "tester") {
		t.Fatalf("git -C 形态应命中并提醒，得 %q", out)
	}
}

func TestPosttoolSensitiveListMissing(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "touch guard")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git commit -m touch", "[master abc] touch guard"))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("清单不存在应关闭功能、零输出，得 %q", out)
	}
	if _, err := os.Stat(filepath.Join(dataRoot, sensitiveHitsFile)); !os.IsNotExist(err) {
		t.Fatalf("未命中不应产生留痕文件（err=%v）", err)
	}
}

// TestPosttoolSensitiveNonGitDir 非 git 目录：有清单但 git 失败须静默
// （fail-open，exit 0、零输出、不 panic）。
func TestPosttoolSensitiveNonGitDir(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过 hook 级用例")
	}
	dir := t.TempDir()
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, dir, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensWrite(t, dir, "internal/guard/rule.go", "package guard\n")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", dir,
		"git commit -m x", "[master abc] x"))
	if strings.TrimSpace(out) != "" {
		t.Fatalf("非 git 目录应静默零输出，得 %q", out)
	}
}

// TestPosttoolSensitiveWorktree worktree 的 .git 是文件形态：根定位与 diff-tree
// 须照常工作（gitRootUpward stat .git 兼容文件）。
func TestPosttoolSensitiveWorktree(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "list")
	wt := filepath.Join(t.TempDir(), "wt")
	sensGit(t, repo, "worktree", "add", "-q", "-b", "wt-branch", wt)
	sensWrite(t, wt, "internal/guard/rule.go", "package guard\n")
	sensGit(t, wt, "add", "-A")
	sensGit(t, wt, "commit", "-q", "-m", "touch guard in worktree")
	out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", wt,
		"git commit -m touch", "[wt-branch abc] touch guard"))
	if !strings.Contains(assertSensitiveContext(t, out), "tester") {
		t.Fatalf("worktree 提交应命中并提醒，得 %q", out)
	}
}

// buildFakeGit 编译一个假 git：被调用即在自己目录写 called.txt 并 exit 1。
// 用于证明「清单缺失时本源不调用 git」——断言对象是标记文件而非副作用。
func buildFakeGit(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go 不在 PATH：跳过假 git 包装器证明")
	}
	dir := t.TempDir()
	src := `package main

import (
	"os"
	"path/filepath"
)

func main() {
	if exe, err := os.Executable(); err == nil {
		_ = os.WriteFile(filepath.Join(filepath.Dir(exe), "called.txt"), []byte("called\n"), 0o644)
	}
	os.Exit(1)
}
`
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
	// 预热：新编译 exe 首次启动可能被 Defender 扫描拖过源内 800ms 超时，
	// 先跑一次（预期 exit 1）并确认标记文件可写，避免阴性/阳性用例假失败。
	marker := filepath.Join(dir, "called.txt")
	if err := exec.Command(filepath.Join(dir, name), "--version").Run(); err == nil {
		t.Fatalf("假 git 应非零退出")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Skipf("假 git 预热未写标记（跳过）：%v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestSensitiveSurfaceMissingListNoGitProcess 清单缺失时源内首退，绝不调用
// git；阳性对照=补上清单后同一包装器必被调用，证明断言非空转。
func TestSensitiveSurfaceMissingListNoGitProcess(t *testing.T) {
	fakeDir := buildFakeGit(t)
	t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if p, err := exec.LookPath("git"); err != nil || !strings.EqualFold(filepath.Dir(p), fakeDir) {
		t.Fatalf("假 git 未生效：LookPath=%q err=%v fakeDir=%q", p, err, fakeDir)
	}
	dir := t.TempDir()
	payload := sensitivePayload(t, "Bash", dir, "git commit -m x", "[master abc] x")
	marker := filepath.Join(fakeDir, "called.txt")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, t.TempDir()); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("清单缺失不应调用 git（marker err=%v）", err)
	}
	sensWrite(t, dir, ".zb/sensitive-paths.txt", "internal/guard/\n")
	if got := loadSensitivePaths(dir); len(got) != 1 {
		t.Fatalf("清单未加载：%v", got)
	}
	out.Reset()
	if code := sensitiveSurfaceRun([]byte(payload), &out, t.TempDir()); code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("清单存在时应调用 git（假包装器未生效）：%v", err)
	}
}

// TestSensitiveSurfaceTiming 计时探针（默认跳过）：设 ZB_SENSITIVE_TIMING=1
// 时实测常见路径（1 笔命中提交）本源耗时，供文档口径引用。
func TestSensitiveSurfaceTiming(t *testing.T) {
	if os.Getenv("ZB_SENSITIVE_TIMING") != "1" {
		t.Skip("计时探针：设 ZB_SENSITIVE_TIMING=1 运行")
	}
	repo := newSensitiveRepo(t)
	_, dataRoot := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "touch guard")
	payload := sensitivePayload(t, "Bash", repo, "git commit -m touch", "[master abc] touch guard")
	var out bytes.Buffer
	if code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot); code != 0 || out.Len() == 0 {
		t.Fatalf("预热运行失败：code=%d out=%q", code, out.String())
	}
	if err := os.Remove(filepath.Join(dataRoot, sensitiveHitsFile)); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	start := time.Now()
	code := sensitiveSurfaceRun([]byte(payload), &out, dataRoot)
	elapsed := time.Since(start)
	if code != 0 || out.Len() == 0 {
		t.Fatalf("计时运行失败：code=%d out=%q", code, out.String())
	}
	t.Logf("sensitive 源常见路径（1 笔命中提交）耗时: %v", elapsed)
}

// ---- 2026-12-10 A：清单排除语法 ----

// TestSensitiveParseExclusions 清单排除语法（A）：`!<目录>/` 与 `!*<后缀>`
// 归一进 Excludes（后缀小写），正向条目不受影响。
func TestSensitiveParseExclusions(t *testing.T) {
	list := parseSensitiveList([]byte(strings.Join([]string{
		"internal/guard/",
		"!*_test.go",
		"!*.MD",
		"!cmd/zb/tmp/",
	}, "\n")))
	if len(list.Includes) != 1 || list.Includes[0] != "internal/guard" {
		t.Fatalf("正向条目应只解析出 internal/guard，得 %v", list.Includes)
	}
	if len(list.Warnings) != 0 {
		t.Fatalf("合法排除条目不应告警，得 %v", list.Warnings)
	}
	if len(list.Excludes) != 3 {
		t.Fatalf("应解析出 3 条排除，得 %+v", list.Excludes)
	}
	if !list.Excludes[0].IsSuffix || list.Excludes[0].Suffix != "_test.go" {
		t.Fatalf("首条应为后缀排除 _test.go，得 %+v", list.Excludes[0])
	}
	if !list.Excludes[1].IsSuffix || list.Excludes[1].Suffix != ".md" {
		t.Fatalf("后缀排除应归一为小写 .md，得 %+v", list.Excludes[1])
	}
	if list.Excludes[2].IsSuffix || list.Excludes[2].Dir != "cmd/zb/tmp" {
		t.Fatalf("末条应为目录排除 cmd/zb/tmp，得 %+v", list.Excludes[2])
	}
}

// TestSensitiveInvalidExclusions 非法排除条目（! 后为空、含 ..、绝对路径、
// 无定界形态、裸 !*、带 * 又带尾分隔符、契约外的反斜杠目录）逐条忽略并
// 告警，不崩溃、不误当正向条目、不让功能失效。
func TestSensitiveInvalidExclusions(t *testing.T) {
	list := parseSensitiveList([]byte(strings.Join([]string{
		"internal/guard/",
		"!",
		"!   ",
		"!..",
		"!../escape/",
		"!/abs/path/",
		"!C:/Windows/",
		"!*../bad",
		"!*",
		`!*.go\`,
		`!cmd\zb\`,
		"!plain-file-no-delim",
	}, "\n")))
	if len(list.Includes) != 1 || list.Includes[0] != "internal/guard" {
		t.Fatalf("正向条目应只解析出 internal/guard，得 %v", list.Includes)
	}
	if len(list.Excludes) != 0 {
		t.Fatalf("非法排除条目不得生效，得 %+v", list.Excludes)
	}
	if len(list.Warnings) != 11 {
		t.Fatalf("11 条非法排除应逐条告警，得 %d 条：%v", len(list.Warnings), list.Warnings)
	}
	for _, w := range list.Warnings {
		if !strings.Contains(w, "忽略非法排除条目") {
			t.Fatalf("告警文案应可辨识，得 %q", w)
		}
	}
}

// TestSensitiveExclusionMatch 排除优先于正向：目录命中 + 测试文件后缀排除
// （internal/guard/foo_test.go 不提醒、guard.go 仍提醒）、文档后缀排除、
// 目录前缀排除、后缀大小写不敏感、排除赢过文件全等正向。
func TestSensitiveExclusionMatch(t *testing.T) {
	list := parseSensitiveList([]byte(strings.Join([]string{
		"internal/guard/",
		"cmd/zb/",
		"docs/guide.md",
		"!*_test.go",
		"!*.md",
		"!cmd/zb/tmp/",
	}, "\n")))
	match := func(path string) bool {
		return len(matchSensitiveFilesWithExcludes([]string{path}, list.Includes, list.Excludes)) > 0
	}
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"目录命中被测试后缀排除", "internal/guard/foo_test.go", false},
		{"目录普通文件仍命中", "internal/guard/guard.go", true},
		{"markdown 后缀排除", "docs/guide.md", false},
		{"目录前缀排除", "cmd/zb/tmp/x.go", false},
		{"目录前缀不误伤同级", "cmd/zb/main.go", true},
		{"后缀大小写不敏感", "internal/guard/FOO_TEST.GO", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := match(c.path); got != c.want {
				t.Fatalf("%q 命中应 %v，得 %v", c.path, c.want, got)
			}
		})
	}
}

// ---- 2026-12-10 B：候选触发判定放宽 ----

// TestSensitiveSurfaceCandidateGitWords 候选判定：git 执行词的 bash -c/
// 引号/git.exe/绝对路径/cd 链形态全部命中；digital/legit/gitignore 等包含词
// 与空命令不命中；非 Bash 工具不命中。
func TestSensitiveSurfaceCandidateGitWords(t *testing.T) {
	cwd := t.TempDir()
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"plain commit", "git commit -m x", true},
		{"bash -c 引号形态", `bash -c "git commit -m x"`, true},
		{"git.exe", "git.exe commit -m x", true},
		{"绝对路径", "/usr/bin/git commit -m x", true},
		{"Windows 绝对路径引号", `"C:\Program Files\Git\cmd\git.exe" commit -m x`, true},
		{"cd 链", "cd x && git commit -m x", true},
		{"大写", "GIT COMMIT", true},
		{"git status 也进源", "git status", true},
		{"digital 不命中", "echo digital", false},
		{"legit 不命中", "echo legit", false},
		{"gitignore 不命中", "cat .gitignore", false},
		{"gitleaks 不命中", "gitleaks detect --source .", false},
		{"空命令", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			payload := sensitivePayload(t, "Bash", cwd, c.cmd, "")
			if got := isSensitiveSurfaceCandidate([]byte(payload)); got != c.want {
				t.Fatalf("命令 %q 候选应 %v，得 %v", c.cmd, c.want, got)
			}
		})
	}
	if isSensitiveSurfaceCandidate([]byte(sensitivePayload(t, "Read", cwd, "git commit -m x", ""))) {
		t.Fatal("非 Bash 工具不应进入敏感面源")
	}
}

// TestPosttoolSensitiveStatusWindow B：宽判定下 git status 也进源——窗口内
// 无未留痕敏感提交时静默；窗口内存在未留痕敏感提交时同一命令仍提醒
// （进源放宽不是误报：提醒仍由提交 + sha 去重决定）。
func TestPosttoolSensitiveStatusWindow(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	payload := sensitivePayload(t, "Bash", repo, "git status",
		"On branch master\nnothing to commit, working tree clean")
	if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
		t.Fatalf("窗口内无敏感提交时 git status 应零输出，得 %q", out)
	}
	sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "touch guard")
	ctx := assertSensitiveContext(t, runSensitiveHook(t, dataDir, payload))
	if !strings.Contains(ctx, "internal/guard/rule.go") || !strings.Contains(ctx, "tester") {
		t.Fatalf("窗口内存在未留痕敏感提交时 git status 应提醒，得 %q", ctx)
	}
}

// TestSensitiveSurfaceStatusTiming 计时探针（默认跳过）：设
// ZB_SENSITIVE_STATUS_TIMING=1 时实测三条口径供文档引用：
//  1. 临时仓窗口内仅 1 笔无关基线提交：整条 posttool 链（hint/stale/
//     delivery 等源全含，只代表临时仓口径；源内仍会为这笔未留痕
//     的非命中提交跑一次 diff-tree）；
//  2. 临时仓窗口内 5 笔无关提交：最坏路径（1 次 git log + 5 次 diff-tree；
//     非命中提交不写留痕，每次含 git 的 Bash 都会重复付这份成本）；
//  3. 当前仓库单 git 进程：git log --since 与 diff-tree HEAD（真实仓历史
//     大，单进程成本才是真实口径）。
//
// 每项 5 次取中位数；不设阈值断言（性能属观测口径，超 600ms 仅日志提示，
// 按评审要求不自行加负缓存）。
func TestSensitiveSurfaceStatusTiming(t *testing.T) {
	if os.Getenv("ZB_SENSITIVE_STATUS_TIMING") != "1" {
		t.Skip("计时探针：设 ZB_SENSITIVE_STATUS_TIMING=1 运行")
	}
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n")
	payload := sensitivePayload(t, "Bash", repo, "git status",
		"On branch master\nnothing to commit, working tree clean")

	medianChain := func(label string) time.Duration {
		runSensitiveHook(t, dataDir, payload) // 预热：排除首次进程/文件缓存冷启动
		var ds []time.Duration
		for i := 0; i < 5; i++ {
			start := time.Now()
			out := runSensitiveHook(t, dataDir, payload)
			ds = append(ds, time.Since(start))
			if strings.TrimSpace(out) != "" {
				t.Fatalf("%s 第 %d 次应零输出，得 %q", label, i+1, out)
			}
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		med := ds[len(ds)/2]
		t.Logf("%s：%v，中位 %v", label, ds, med)
		return med
	}

	medianChain("临时仓单提交整链 posttool 5 次")
	for i := 0; i < 5; i++ { // 最新 5 笔全为无关提交 → 1 log + 5 diff-tree
		sensCommit(t, repo, fmt.Sprintf("docs/note-%d.md", i), "note\n", fmt.Sprintf("doc %d", i))
	}
	if med := medianChain("窗口内 5 笔无关提交（1 log + 5 diff-tree）整链 posttool 5 次"); med > 600*time.Millisecond {
		t.Logf("注意：最坏路径中位 %v > 600ms（按评审要求仅报数字，不加负缓存）", med)
	}

	// 真实仓单 git 进程口径（当前包目录在 git 仓内时；只读 git 调用）。
	cwd, err := os.Getwd()
	if err != nil {
		t.Logf("跳过真实仓口径：取 cwd 失败 %v", err)
		return
	}
	root := gitRootUpward(cwd)
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Logf("跳过真实仓口径：%s 不是 git 仓", root)
		return
	}
	head := strings.TrimSpace(sensitiveGitOutput(root, 5*time.Second, "rev-parse", "HEAD"))
	if head == "" {
		t.Logf("跳过真实仓口径：取 HEAD 失败")
		return
	}
	var logs, diffs []time.Duration
	for i := 0; i < 5; i++ {
		start := time.Now()
		if _, err := ledger.GitRecentCommits(root, time.Now().Add(-ledger.FreshWindow), 5*time.Second); err != nil {
			t.Logf("跳过真实仓口径：git log 失败 %v", err)
			return
		}
		logs = append(logs, time.Since(start))
		start = time.Now()
		_ = gitCommitFiles(root, head, 5*time.Second)
		diffs = append(diffs, time.Since(start))
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i] < logs[j] })
	sort.Slice(diffs, func(i, j int) bool { return diffs[i] < diffs[j] })
	t.Logf("本仓单 git 进程 5 次：git log --since 中位 %v（%v）；diff-tree HEAD 中位 %v（%v）",
		logs[len(logs)/2], logs, diffs[len(diffs)/2], diffs)
}
