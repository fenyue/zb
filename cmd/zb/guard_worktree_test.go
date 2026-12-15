// guard_worktree_test.go：子代理 worktree 拦截器单测（第二轮加固回归）。
// 覆盖：工作根统一解析（去壳/注释/中文括号/下一行/多标记/主仓库精确判定）、
// coder 判定、sha1 slug、realpath 路径包含（junction 写穿/verbatim）、
// 子代理写越界与 ApplyPatch/MultiEdit、Bash 主仓库/危险 git 规则、
// 建树幂等复用/分支残留复用/状态破坏 fail-closed/invalid 熔断。
package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"zb/internal/guard"

	_ "modernc.org/sqlite"
)

func TestWorktreeIsCoderSubagent(t *testing.T) {
	for _, s := range []string{"coder", " CODER ", "Coder53", "coder 53"} {
		if !isCoderSubagent(s) {
			t.Fatalf("%q 应判 coder 系", s)
		}
	}
	for _, s := range []string{"", "scout", "reviewer", "coder-ds", "coderx", "coder5"} {
		if isCoderSubagent(s) {
			t.Fatalf("%q 不应判 coder 系", s)
		}
	}
}

func TestWorktreeSlug(t *testing.T) {
	// sha1("sess01-abcdef")[:8]=bf2aa299；sha1("hello")[:8]=aaf4c61d。
	if got := worktreeSlug("sess01-abcdef", "hello"); got != "wt-bf2aa299-aaf4c61d" {
		t.Fatalf("slug=%q，期望 wt-bf2aa299-aaf4c61d", got)
	}
	// 空 session 不再用 nosess 前缀（sha1("")[:8]=da39a3ee）。
	if got := worktreeSlug("", "hello"); got != "wt-da39a3ee-aaf4c61d" {
		t.Fatalf("空 session slug=%q，期望 wt-da39a3ee-aaf4c61d", got)
	}
	// P1：跨会话短码碰撞（旧实现取 sess_ 前缀 6 字符时 sess_aa.. 系列同码）。
	if worktreeSlug("sess_aa1111", "p") == worktreeSlug("sess_aa2222", "p") {
		t.Fatalf("不同 session 同 prompt 不得复用同一 slug")
	}
	if worktreeSlug("s1", "a") == worktreeSlug("s1", "b") {
		t.Fatalf("不同 prompt 必须不同 slug")
	}
	firstSlug := worktreeSlug("s1", "a")
	secondSlug := worktreeSlug("s1", "a")
	if firstSlug != secondSlug {
		t.Fatalf("同 prompt 必须稳定同 slug")
	}
}

func TestWorktreeParseWorkRoots(t *testing.T) {
	abs := filepath.Clean(t.TempDir())
	abs2 := filepath.Clean(t.TempDir())
	cases := []struct {
		name       string
		prompt     string
		wantMain   bool
		wantAbs    []string
		wantAbsLen int
		wantNoAbs  bool
	}{
		{"半角等号", "任务\n工作根=" + abs, false, []string{abs}, 0, false},
		{"中文冒号", "工作根：" + abs, false, []string{abs}, 0, false},
		{"全角等号", "工作根＝" + abs, false, []string{abs}, 0, false},
		{"双引号", `工作根="` + abs + `"`, false, []string{abs}, 0, false},
		{"反引号", "工作根=`" + abs + "`", false, []string{abs}, 0, false},
		{"行尾#注释", "工作根=" + abs + " # 独立 worktree", false, []string{abs}, 0, false},
		{"中文括号说明", "工作根=" + abs + "（独立 worktree）", false, []string{abs}, 0, false},
		{"值在下一行", "工作根=\n" + abs, false, []string{abs}, 0, false},
		{"主仓库带原因", "工作根=主仓库（只读，改文档）", true, nil, 0, true},
		{"主仓库精确", "工作根=主仓库", true, nil, 0, true},
		{"主仓库镜像不算", "工作根=主仓库镜像（伪豁免）", false, nil, 0, true},
		{"单点无效", "工作根=.", false, nil, 0, true},
		{"相对路径无效", "工作根=src/wt", false, nil, 0, true},
		{"等号占位无效", "工作根==", false, nil, 0, true},
		{"单反斜杠无效", `工作根=\repo`, false, nil, 0, true},
		{"空值无效", "工作根=", false, nil, 0, true},
		{"多标记abs优先", "说明：工作根=主仓库（原因）\n实际工作根=" + abs, true, []string{abs}, 0, false},
		{"多标记同值去重", "工作根=" + abs + "\n复核：工作根=" + abs, false, []string{abs}, 0, false},
		{"多标记歧义", "工作根=" + abs + "\n工作根=" + abs2, false, nil, 2, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := resolveWorkRoots(c.prompt, false)
			if !res.HasMarker {
				t.Fatalf("应识别到工作根标记：%q", c.prompt)
			}
			if res.Main != c.wantMain {
				t.Fatalf("Main=%v，期望 %v（%+v）", res.Main, c.wantMain, res)
			}
			if c.wantAbsLen > 0 {
				if len(res.AbsRoots) != c.wantAbsLen {
					t.Fatalf("AbsRoots=%v，期望 %d 个（%+v）", res.AbsRoots, c.wantAbsLen, res)
				}
			}
			if c.wantNoAbs {
				if len(res.AbsRoots) != 0 {
					t.Fatalf("不应有有效 abs：%+v", res)
				}
				return
			}
			if len(c.wantAbs) > 0 {
				if len(res.AbsRoots) != len(c.wantAbs) {
					t.Fatalf("AbsRoots=%v，期望 %v（%+v）", res.AbsRoots, c.wantAbs, res)
				}
				for i := range c.wantAbs {
					if !pathWithinLexical(res.AbsRoots[i], c.wantAbs[i]) || !pathWithinLexical(c.wantAbs[i], res.AbsRoots[i]) {
						t.Fatalf("AbsRoots[%d]=%q，期望 %q", i, res.AbsRoots[i], c.wantAbs[i])
					}
				}
			}
		})
	}
}

func TestWorktreePathWithinLexical(t *testing.T) {
	base := filepath.Join(t.TempDir(), "proj")
	sep := string(filepath.Separator)
	cases := []struct {
		name, target, root string
		want               bool
	}{
		{"相等", base, base, true},
		{"子路径", filepath.Join(base, "sub", "a.go"), base, true},
		{"上跳越界", filepath.Join(base, "..", "x", "a.go"), base, false},
		{"前缀误配", base + "2" + sep + "a.go", base, false},
		{"根带尾分隔符", filepath.Join(base, "a.go"), base + sep, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pathWithinLexical(c.target, c.root); got != c.want {
				t.Fatalf("pathWithinLexical(%q,%q)=%v，期望 %v", c.target, c.root, got, c.want)
			}
		})
	}
}

func TestWorktreePathWithinCaseInsensitive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows 路径大小写不敏感")
	}
	base := t.TempDir()
	if !pathWithinLexical(strings.ToUpper(base), strings.ToLower(base)) {
		t.Fatalf("Windows 下大小写不同应视为同一路径：%q vs %q", base, strings.ToLower(base))
	}
	if !pathWithinLexical(filepath.ToSlash(base)+"/a.go", base+`\`) {
		t.Fatalf("正反斜杠混用应归一匹配")
	}
}

// TestWorktreePathWithinJunction P0-3：junction 写穿必须按 realpath 判越界。
func TestWorktreePathWithinJunction(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junction 仅 Windows")
	}
	base := t.TempDir()
	main := filepath.Join(base, "main")
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	esc := filepath.Join(wt, "esc")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", esc, main).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J 不可用：%v（%s）", err, out)
	}
	// 经 worktree 内 junction 写主仓库：词法在根内但 realpath 越界。
	if pathWithin(filepath.Join(esc, "pwned.txt"), wt) {
		t.Fatalf("junction 写穿应判越界：esc=%q wt=%q", esc, wt)
	}
	// 反向：工作根是 junction 路径，目标是真实主仓库路径 → 同一位置，放行。
	if !pathWithin(filepath.Join(main, "rev.txt"), esc) {
		t.Fatalf("junction 与真实路径应视同")
	}
	// verbatim 拼写与普通拼写等价。
	if !pathWithin(`\\?\`+wt+`\a.txt`, wt) {
		t.Fatalf("verbatim 路径应归一匹配")
	}
}

func TestWorktreeCheckWriteWithinRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "wt")
	proj := filepath.Join(base, "proj")
	cases := []struct {
		name, target, cwd string
		wantOutside       bool
	}{
		{"绝对路径界内", filepath.Join(root, "a.go"), root, false},
		{"绝对路径越界", filepath.Join(proj, "a.go"), root, true},
		{"相对目标界内", "a.go", root, false},
		{"相对目标上跳越界", filepath.Join("..", "proj", "a.go"), root, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			outside, _ := checkWriteWithinRoot(root, c.target, c.cwd)
			if outside != c.wantOutside {
				t.Fatalf("checkWriteWithinRoot(%q,%q)=%v，期望 %v", c.target, c.cwd, outside, c.wantOutside)
			}
		})
	}
}

// wtGit / wtWrite / wtRepo 建临时 git 仓。
func wtGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func wtWrite(t *testing.T, root, name, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wtRepo(t *testing.T, ignoreDotZcode bool) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过 worktree 建仓用例")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "noconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := t.TempDir()
	wtGit(t, repo, "init", "-q")
	wtGit(t, repo, "config", "user.email", "t@example.com")
	wtGit(t, repo, "config", "user.name", "t")
	wtWrite(t, repo, "README.md", "base")
	if ignoreDotZcode {
		wtWrite(t, repo, ".gitignore", ".zcode/\n")
	}
	wtGit(t, repo, "add", "-A")
	wtGit(t, repo, "commit", "-q", "-m", "init")
	// 产品以 gitTopLevel 结果为仓库根；Windows 下 git 会把 8.3 短名
	// （CI 的 RUNNER~1）展开为长名。测试必须同口径返回，否则路径断言
	// 与 worktree 子命令在短名临时目录下假失败（12-14 CI 实证）。
	if top, err := gitTopLevel(repo); err == nil {
		repo = top
	}
	return repo
}

func TestWorktreeDispatchGate(t *testing.T) {
	base := t.TempDir()
	// 无效绝对路径：目录不存在 → deny 要求修正。
	missing := filepath.Join(base, "nope")
	res := worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=" + missing, SubagentType: "coder", ProjDir: base, Cwd: base,
	})
	if !res.Deny || !strings.Contains(res.Reason, missing) || !strings.Contains(res.Reason, "路径无效") {
		t.Fatalf("无效工作根应 deny 并回显路径，得 %+v", res)
	}
	// 非绝对形态：相对路径/单反斜杠/占位符 → invalid deny（P0-1）。
	for _, p := range []string{"工作根=src/wt", `工作根=\repo`, "工作根==", "工作根=."} {
		res = worktreeDispatchGate(worktreeGuardInput{
			ToolName: "Agent", Prompt: p, SubagentType: "coder", ProjDir: base, Cwd: base,
		})
		if !res.Deny || !strings.Contains(res.Reason, "无法识别") {
			t.Fatalf("%q 应 invalid deny，得 %+v", p, res)
		}
	}
	// 主仓库（带原因）→ 放行。
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=主仓库（只读调研）", SubagentType: "coder", ProjDir: base, Cwd: base,
	})
	if res.Deny || res.AllowHit {
		t.Fatalf("主仓库豁免应放行，得 %+v", res)
	}
	// `主仓库镜像` 不是豁免 → invalid deny。
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=主仓库镜像", SubagentType: "coder", ProjDir: base, Cwd: base,
	})
	if !res.Deny {
		t.Fatalf("主仓库镜像应 invalid deny，得 %+v", res)
	}
	// 反引号绝对路径（真实 git 仓）→ 放行。
	repo := wtRepo(t, true)
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=`" + repo + "`", SubagentType: "coder", ProjDir: repo, Cwd: repo,
	})
	if res.Deny || res.AllowHit {
		t.Fatalf("反引号绝对工作根应放行，得 %+v", res)
	}
	// 中文括号说明的绝对路径 → 去说明后放行。
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=" + repo + "（独立 worktree）", SubagentType: "coder", ProjDir: repo, Cwd: repo,
	})
	if res.Deny || res.AllowHit {
		t.Fatalf("括号说明绝对工作根应放行，得 %+v", res)
	}
	// 非 coder 不判定。
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "任务", SubagentType: "scout", ProjDir: base, Cwd: base,
	})
	if res.Deny || res.AllowHit {
		t.Fatalf("scout 不应进入 worktree 拦截，得 %+v", res)
	}
	// 无 session_id（测试/harness 直调形态）：不建 worktree、不 deny、不留痕。
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "任务：实现功能。", SubagentType: "coder", ProjDir: base, Cwd: base,
	})
	if res.Deny || res.AllowHit {
		t.Fatalf("无 session 应 fail-open 放行，得 %+v", res)
	}
	// 多标记多个不同有效 abs → ambiguous deny。
	repo2 := wtRepo(t, true)
	res = worktreeDispatchGate(worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=" + repo + "\n工作根=" + repo2, SubagentType: "coder", ProjDir: repo, Cwd: repo,
	})
	if !res.Deny || !strings.Contains(res.Reason, "多个不同的绝对工作根") {
		t.Fatalf("多值歧义应 deny，得 %+v", res)
	}
}

// TestWorktreeInvalidBreaker P1：无效工作根连续 5 次后熔断放行。
func TestWorktreeInvalidBreaker(t *testing.T) {
	repo := wtRepo(t, true)
	in := worktreeGuardInput{
		ToolName: "Agent", Prompt: "工作根=src/wt", SubagentType: "coder",
		ProjDir: repo, Cwd: repo, SessionID: "sess_invalid_1",
	}
	var rcs []bool
	var allowHits int
	for i := 0; i < 5; i++ {
		res := worktreeDispatchGate(in)
		rcs = append(rcs, res.Deny)
		if res.AllowHit {
			allowHits++
		}
	}
	want := []bool{true, true, true, true, false}
	for i := range want {
		if rcs[i] != want[i] {
			t.Fatalf("第 %d 次 deny=%v，期望 %v（序列 %v）", i+1, rcs[i], want[i], rcs)
		}
	}
	if allowHits != 1 {
		t.Fatalf("第 5 次应熔断 AllowHit，得 allowHits=%d", allowHits)
	}
}

func TestWorktreeEnsureWorktreeCreatesAndReuses(t *testing.T) {
	repo := wtRepo(t, true)
	in := worktreeGuardInput{
		ToolName: "Agent", Prompt: "实现一个小功能。", SubagentType: "coder",
		ProjDir: repo, Cwd: repo, SessionID: "sess_accept123456",
	}
	slug := worktreeSlug(in.SessionID, in.Prompt)
	dir := filepath.Join(repo, ".zcode", "worktrees", slug)
	branch := "wt/" + slug
	countPath := filepath.Join(dir, ".zcode", "deny-count")

	res := ensureWorktree(in)
	if !res.Deny || res.AllowHit {
		t.Fatalf("首次建 worktree 应 deny，得 %+v", res)
	}
	shown := filepath.ToSlash(dir)
	for _, want := range []string{
		shown,
		"请把『工作根=" + shown + "』写进任务书后重新派发",
		"子代理只在该路径读写/构建，完成后在 worktree 内 commit 到分支 " + branch + " 并回报 sha",
		"若本任务不需隔离（只读/小修），改写『工作根=主仓库（原因）』后重发",
	} {
		if !strings.Contains(res.Reason, want) {
			t.Fatalf("deny 文案缺 %q：%s", want, res.Reason)
		}
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("worktree 目录未创建：%v", err)
	}
	if n := readDenyCount(dir); n != 1 {
		t.Fatalf(".zcode/deny-count=%d，期望 1", n)
	}
	// L3：状态文件在 worktree 的 .zcode（被 ignore）下，worktree status 干净。
	if out := wtGit(t, dir, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Fatalf("worktree status 应干净，得 %q", out)
	}
	if out := wtGit(t, repo, "branch", "--list", branch); !strings.Contains(out, branch) {
		t.Fatalf("分支 %s 未创建：%q", branch, out)
	}
	// 同 prompt 重发：复用同一目录，计数 2/3 继续 deny。
	for want := 2; want <= worktreeDenyLimit; want++ {
		res = ensureWorktree(in)
		if !res.Deny {
			t.Fatalf("第 %d 次应继续 deny，得 %+v", want, res)
		}
		if n := readDenyCount(dir); n != want {
			t.Fatalf("第 %d 次 deny-count=%d，期望 %d（%s）", want, n, want, countPath)
		}
	}
	// 达到上限后熔断放行（AllowHit 留痕）。
	res = ensureWorktree(in)
	if res.Deny || !res.AllowHit {
		t.Fatalf("达到 %d 次应熔断放行，得 %+v", worktreeDenyLimit, res)
	}
	entries, err := os.ReadDir(filepath.Join(repo, ".zcode", "worktrees"))
	if err != nil || len(entries) != 1 || entries[0].Name() != slug {
		t.Fatalf("worktree 目录应唯一且复用，得 entries=%v err=%v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".zcode", "deny-count.lock")); !os.IsNotExist(err) {
		t.Fatalf("锁文件应已释放（err=%v）", err)
	}
}

// TestWorktreeEnsureWorktreeBranchLeftReuse P1：分支残留时去掉 -b 复用。
func TestWorktreeEnsureWorktreeBranchLeftReuse(t *testing.T) {
	repo := wtRepo(t, true)
	in := worktreeGuardInput{
		ToolName: "Agent", Prompt: "实现一个小功能。", SubagentType: "coder",
		ProjDir: repo, Cwd: repo, SessionID: "sess_branchleft",
	}
	slug := worktreeSlug(in.SessionID, in.Prompt)
	dir := filepath.Join(repo, ".zcode", "worktrees", slug)
	if res := ensureWorktree(in); !res.Deny {
		t.Fatalf("首次应 deny，得 %+v", res)
	}
	wtGit(t, repo, "worktree", "remove", "--force", dir)
	if out := wtGit(t, repo, "branch", "--list", "wt/"+slug); !strings.Contains(out, slug) {
		t.Fatalf("分支应残留：%q", out)
	}
	res := ensureWorktree(in)
	if !res.Deny || res.AllowHit {
		t.Fatalf("分支残留应复用后 deny，得 %+v", res)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("worktree 目录应被重新挂载：%v", err)
	}
	if n := readDenyCount(dir); n != 1 {
		t.Fatalf("复用后 deny-count=%d，期望 1", n)
	}
}

// TestWorktreeEnsureWorktreeStateBroken P1：计数状态被破坏 → fail-closed deny。
func TestWorktreeEnsureWorktreeStateBroken(t *testing.T) {
	repo := wtRepo(t, true)
	in := worktreeGuardInput{
		ToolName: "Agent", Prompt: "实现一个小功能。", SubagentType: "coder",
		ProjDir: repo, Cwd: repo, SessionID: "sess_statebreak",
	}
	slug := worktreeSlug(in.SessionID, in.Prompt)
	dir := filepath.Join(repo, ".zcode", "worktrees", slug)
	if res := ensureWorktree(in); !res.Deny {
		t.Fatalf("首次应 deny，得 %+v", res)
	}
	// deny-count 变成目录：写入失败 → fail-closed deny（不得放行）。
	countPath := filepath.Join(dir, ".zcode", "deny-count")
	if err := os.Remove(countPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(countPath, 0o755); err != nil {
		t.Fatal(err)
	}
	res := ensureWorktree(in)
	if !res.Deny || res.AllowHit || !strings.Contains(res.Reason, "状态不可写") {
		t.Fatalf("计数写失败应 fail-closed deny，得 %+v", res)
	}
	// .zcode 被换成普通文件 → 状态目录不可建 → fail-closed deny。
	if err := os.RemoveAll(filepath.Join(dir, ".zcode")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".zcode"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res = ensureWorktree(in)
	if !res.Deny || res.AllowHit || !strings.Contains(res.Reason, "状态不可写") {
		t.Fatalf(".zcode 非目录应 fail-closed deny，得 %+v", res)
	}
}

// TestWorktreeEnsureExistingRaceAlwaysDeny P1/H2：并发对端刚建好的目录走
// 竞态分支，同批全部 deny（不触发单会话重发熔断）；之后顺序重发才熔断。
func TestWorktreeEnsureExistingRaceAlwaysDeny(t *testing.T) {
	repo := wtRepo(t, true)
	in := worktreeGuardInput{
		ToolName: "Agent", Prompt: "任务：实现功能。", SubagentType: "coder",
		ProjDir: repo, Cwd: repo, SessionID: "sess_race",
	}
	slug := worktreeSlug(in.SessionID, in.Prompt)
	dir := filepath.Join(repo, ".zcode", "worktrees", slug)
	branch := "wt/" + slug
	if res := ensureWorktree(in); !res.Deny {
		t.Fatalf("首次应 deny，得 %+v", res)
	}
	for i := 0; i < 4; i++ {
		res := ensureExistingWorktreeMode(dir, branch, true)
		if !res.Deny || res.AllowHit {
			t.Fatalf("竞态第 %d 次应 deny（不熔断），得 %+v", i+1, res)
		}
	}
	if n := readDenyCount(dir); n != 5 {
		t.Fatalf("竞态计数应为 5，得 %d", n)
	}
	if res := ensureWorktree(in); res.Deny || !res.AllowHit {
		t.Fatalf("竞态批量后顺序重发应走熔断放行，得 %+v", res)
	}
}

// TestWorktreeIsBranchExistsError P1：-b 冲突识别（复用分支分支的前置判定）。
func TestWorktreeIsBranchExistsError(t *testing.T) {
	gitErr := fmt.Errorf("git worktree add: exit status 255: fatal: a branch named 'wt/wt-x' already exists")
	if !isBranchExistsError(gitErr) {
		t.Fatalf("分支已存在错误应命中：%v", gitErr)
	}
	if isBranchExistsError(fmt.Errorf("git worktree add: exit status 128: permission denied")) {
		t.Fatalf("非分支错误不应命中")
	}
	if isBranchExistsError(nil) {
		t.Fatalf("nil 不应命中")
	}
}

func TestWorktreeEnsureWorktreeNotIgnored(t *testing.T) {
	repo := wtRepo(t, false)
	res := ensureWorktree(worktreeGuardInput{
		ToolName: "Agent", Prompt: "实现一个小功能。", SubagentType: "coder",
		ProjDir: repo, Cwd: repo, SessionID: "sess_accept123456",
	})
	if !res.Deny || !strings.Contains(res.Reason, ".gitignore") {
		t.Fatalf("未 ignore .zcode/ 应 deny 并提示 .gitignore，得 %+v", res)
	}
	if _, err := os.Stat(filepath.Join(repo, ".zcode")); !os.IsNotExist(err) {
		t.Fatalf("deny 路径不得创建 .zcode/（err=%v）", err)
	}
}

// wtFakeChild 假 HOME + 假 ZCode db：父会话 Agent part 的任务书写 prompt；
// 同时把 IsSubagentFunc 置真（本包测试串行，Cleanup 还原）。
func wtFakeChild(t *testing.T, prompt string) (childID string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	dbDir := filepath.Join(home, ".zcode", "cli", "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dbDir, "db.sqlite")))
	if err != nil {
		t.Fatalf("打开假 db：%v", err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT)`,
		`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("建表：%v", err)
		}
	}
	childID, parentID := "sess_child_test", "sess_parent_test"
	data, _ := json.Marshal(map[string]any{
		"tool":     "Agent",
		"metadata": map[string]any{"childSessionId": childID},
		"state": map[string]any{"input": map[string]any{
			"prompt": prompt, "subagent_type": "coder",
		}},
	})
	if _, err := db.Exec(`INSERT INTO session(id,parent_id) VALUES(?,NULL)`, parentID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session(id,parent_id) VALUES(?,?)`, childID, parentID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part(session_id,data) VALUES(?,?)`, parentID, string(data)); err != nil {
		t.Fatal(err)
	}
	old := guard.IsSubagentFunc
	guard.IsSubagentFunc = func(string) bool { return true }
	t.Cleanup(func() { guard.IsSubagentFunc = old })
	return childID
}

// TestWorktreeWriteGateFakeDB 第二道写路径：Edit/Write/ApplyPatch/MultiEdit
// 与 invalid/ambiguous 工作根。
func TestWorktreeWriteGateFakeDB(t *testing.T) {
	root := filepath.Join(t.TempDir(), "wt")
	proj := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	child := wtFakeChild(t, "任务：改代码。\n工作根="+root)
	for _, tool := range []string{"Edit", "Write", "ApplyPatch", "MultiEdit"} {
		in := worktreeGuardInput{
			ToolName: tool, FilePath: filepath.Join(root, "a.go"), Cwd: root,
			ProjDir: proj, SessionID: child,
		}
		if res := worktreeWriteGate(in); res.Deny {
			t.Fatalf("%s 工作根内应放行，得 %+v", tool, res)
		}
		in.FilePath = filepath.Join(proj, "b.go")
		res := worktreeWriteGate(in)
		if !res.Deny || !strings.Contains(res.Reason, root) || !strings.Contains(res.Reason, "越界") {
			t.Fatalf("%s 工作根外应 deny 并给工作根，得 %+v", tool, res)
		}
	}
	// 无工作根 → fail-open。
	setPrompt := func(p string) {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		data, _ := json.Marshal(map[string]any{
			"tool":     "Agent",
			"metadata": map[string]any{"childSessionId": child},
			"state": map[string]any{"input": map[string]any{
				"prompt": p, "subagent_type": "coder",
			}},
		})
		if _, err := db.Exec(`UPDATE part SET data=?`, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	in := worktreeGuardInput{
		ToolName: "Edit", FilePath: filepath.Join(proj, "c.go"), Cwd: root,
		ProjDir: proj, SessionID: child,
	}
	setPrompt("任务：改代码。")
	if res := worktreeWriteGate(in); res.Deny {
		t.Fatalf("无工作根应 fail-open，得 %+v", res)
	}
	// invalid 工作根 → deny（熔断计数可能放行，前 4 次必须 deny）。
	setPrompt("任务：改代码。\n工作根=src/wt")
	for i := 0; i < 4; i++ {
		if res := worktreeWriteGate(in); !res.Deny || !strings.Contains(res.Reason, "无法识别") {
			t.Fatalf("invalid 工作根第 %d 次应 deny，得 %+v", i+1, res)
		}
	}
	// 多标记多个不同有效 abs → ambiguous deny。
	other := filepath.Join(t.TempDir(), "wt2")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	setPrompt("任务：改代码。\n工作根=" + root + "\n工作根=" + other)
	if res := worktreeWriteGate(in); !res.Deny || !strings.Contains(res.Reason, "多个不同的绝对工作根") {
		t.Fatalf("多值歧义应 deny，得 %+v", res)
	}
	// 主仓库形态：proj 内放行、proj 外 deny。
	setPrompt("任务：改代码。\n工作根=主仓库（只读）")
	in.FilePath = filepath.Join(proj, "d.go")
	if res := worktreeWriteGate(in); res.Deny {
		t.Fatalf("主仓库内应放行，得 %+v", res)
	}
	in.FilePath = filepath.Join(t.TempDir(), "e.go")
	if res := worktreeWriteGate(in); !res.Deny {
		t.Fatalf("主仓库外应 deny，得 %+v", res)
	}
}

// TestWorktreeBashGate P0-2：Bash 主仓库路径/危险 git 规则。
func TestWorktreeBashGate(t *testing.T) {
	wt := filepath.Join(t.TempDir(), "wt")
	proj := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	child := wtFakeChild(t, "任务：改代码。\n工作根="+wt)
	base := worktreeGuardInput{ToolName: "Bash", Cwd: wt, ProjDir: proj, SessionID: child}
	cases := []struct {
		name     string
		cmd      string
		wantDeny bool
	}{
		{"重定向写主仓库", "echo hi > " + proj + `\bashpwn.txt`, true},
		{"del 主仓库文件", "del " + proj + `\README.md`, true},
		{"主仓库子路径", "cat " + proj + `/README.md`, true},
		{"主仓库前缀误配不拦", "cat " + proj + `2\x.txt`, false},
		{"worktrees 路径豁免", `cd "` + proj + `/.zcode/worktrees/wt-x" && git status`, false},
		{"危险 git 无前缀", "git reset --hard", true},
		{"危险 checkout", "git checkout -- .", true},
		{"危险 clean", "git clean -fd", true},
		{"危险 restore", "git restore .", true},
		{"危险 rm", "git rm a.txt", true},
		{"cd 工作根后危险 git 放行", `cd "` + wt + `" && git reset --hard`, false},
		{"git -C 工作根放行", `git -C "` + wt + `" reset --hard`, false},
		{"只读 git status", "git status", false},
		{"只读 go test", "go test ./...", false},
		{"主仓库路径大小写/反斜杠", strings.ToUpper(proj) + `\x`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base
			in.Command = c.cmd
			res := worktreeBashGate(in)
			if res.Deny != c.wantDeny {
				t.Fatalf("cmd=%q deny=%v，期望 %v（%+v）", c.cmd, res.Deny, c.wantDeny, res)
			}
		})
	}
	// 工作根=主仓库：允许触碰主仓库，但危险 git 仍须先进入。
	childMain := wtFakeChild(t, "任务：改代码。\n工作根=主仓库")
	inMain := worktreeGuardInput{ToolName: "Bash", Cwd: proj, ProjDir: proj, SessionID: childMain}
	inMain.Command = "echo hi > " + proj + `\mainpwn.txt`
	if res := worktreeBashGate(inMain); res.Deny {
		t.Fatalf("主仓库工作根应允许触碰主仓库，得 %+v", res)
	}
	inMain.Command = "git reset --hard"
	if res := worktreeBashGate(inMain); !res.Deny {
		t.Fatalf("主仓库工作根下裸危险 git 应 deny，得 %+v", res)
	}
	inMain.Command = `cd "` + proj + `" && git reset --hard`
	if res := worktreeBashGate(inMain); res.Deny {
		t.Fatalf("先 cd 主仓库后危险 git 应放行，得 %+v", res)
	}
	// 主会话 Bash 不判定。
	old := guard.IsSubagentFunc
	guard.IsSubagentFunc = func(string) bool { return false }
	t.Cleanup(func() { guard.IsSubagentFunc = old })
	in := base
	in.SessionID = "sess_main"
	in.Command = "git reset --hard"
	if res := worktreeBashGate(in); res.Deny {
		t.Fatalf("主会话 Bash 不应判定，得 %+v", res)
	}
}

func TestWorktreeWriteGateNonSubagent(t *testing.T) {
	old := guard.IsSubagentFunc
	guard.IsSubagentFunc = func(string) bool { return false }
	t.Cleanup(func() { guard.IsSubagentFunc = old })
	res := worktreeWriteGate(worktreeGuardInput{
		ToolName: "Edit", FilePath: `C:\elsewhere\x.go`, Cwd: t.TempDir(), ProjDir: t.TempDir(),
		SessionID: "sess_main",
	})
	if res.Deny || res.AllowHit {
		t.Fatalf("主会话不检查，得 %+v", res)
	}
}
