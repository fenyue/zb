// 敏感面 A/B/D 改动找茬测试（2026-12-10 第二轮，tester）。
//
// 目标：用测试打破 feb97e5 的 A（清单排除语法）/ B（触发放宽）/ D
// （zb sensitive check）改动。断言对象一律是「应当成立的行为」：测试失败
// 即暴露问题。已确认的产品缺陷用 t.Skip("待修: …") 保留失败复现体（跳过
// 的用例前会先断言现状，便于修复后翻绿）；其余用例全部启用。
//
// 复用 sensitive_surface_test.go / sensitive_cli_test.go 的夹具 helper：
// newSensitiveRepo/sensGit/sensWrite/sensCommit/sensGitAt/sensitiveTestEnv/
// runSensitiveHook/assertSensitiveContext/readSensitiveHits/runSensitiveCheck
// ——真 git 临时仓 + GIT_CONFIG_GLOBAL 隔离 + 假 HOME/假数据根，零真实环境。
package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"zb/internal/ledger"
)

// noiseManifest 写仓库清单（行间自动换行）。
func noiseManifest(t *testing.T, repo string, lines ...string) {
	t.Helper()
	sensWrite(t, repo, sensitiveListDir+"/"+sensitiveListName, strings.Join(lines, "\n")+"\n")
}

// noiseAssertNoHitsFile 断言无敏感面留痕文件（排除生效时不产生记录）。
func noiseAssertNoHitsFile(t *testing.T, dataRoot string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dataRoot, sensitiveHitsFile)); !os.IsNotExist(err) {
		t.Fatalf("不应产生留痕文件（stat err=%v）", err)
	}
}

// noiseSamePath 路径等价比较：Abs+Clean 后忽略大小写（Windows 临时目录
// 大小写形态可能不同）。
func noiseSamePath(a, b string) bool {
	ca, errA := filepath.Abs(a)
	cb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return strings.EqualFold(filepath.Clean(ca), filepath.Clean(cb))
}

// noiseMedian 跑 fn 一次预热后取 runs 个样本的中位耗时并记日志。
func noiseMedian(t *testing.T, label string, runs int, fn func()) time.Duration {
	t.Helper()
	fn()
	ds := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		fn()
		ds = append(ds, time.Since(start))
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	med := ds[len(ds)/2]
	t.Logf("耗时 %s：样本 %v，中位 %v", label, ds, med)
	return med
}

// noiseRepoRoot 当前包目录所在 git 仓库根；不在仓库内则 skip。
func noiseRepoRoot(t *testing.T) string {
	t.Helper()
	root := noiseRepoRootOrEmpty(t)
	if root == "" {
		t.Skip("当前目录不在 git 仓库内")
	}
	return root
}

// noiseRepoRootOrEmpty 同 noiseRepoRoot，但不在仓库内返回空串（计时背景用）。
func noiseRepoRootOrEmpty(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	root := gitRootUpward(cwd)
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return ""
	}
	return root
}

// ---- 攻击面 1：排除绕过（文件名形态矩阵） ----

// TestBreakNoiseExclusionFilenameMatrix 文件名后缀排除的语义矩阵：
// 真实 Go 测试文件必须被排除；生产 .go 文件不得被误排除；怪形态按
// 「保守提醒（不静默漏报）」判定。
func TestBreakNoiseExclusionFilenameMatrix(t *testing.T) {
	list := parseSensitiveList([]byte(strings.Join([]string{
		"internal/guard/",
		"cmd/zb/",
		"docs/",
		"!*_test.go",
		"!*.md",
	}, "\n")))
	if len(list.Warnings) != 0 {
		t.Fatalf("合法清单不应告警，得 %v", list.Warnings)
	}
	match := func(p string) bool {
		return len(matchSensitiveFilesWithExcludes([]string{p}, list.Includes, list.Excludes)) > 0
	}
	cases := []struct {
		name string
		path string
		want bool // true=命中（提醒），false=被排除
	}{
		{"真实测试文件被排除", "internal/guard/guard_test.go", false},
		{"测试文件大写扩展名被排除", "internal/guard/GUARD_TEST.GO", false},
		{"测试名后接.md由md后缀排除", "internal/guard/foo_test.go.md", false},
		{"md在中间的生产go仍提醒", "internal/guard/foo.md.go", true},
		{"测试文件.bak保守提醒（可接受边界）", "internal/guard/foo_test.go.bak", true},
		{"尾随空格归一后按测试文件排除", "internal/guard/foo_test.go ", false},
		{"尾随点不排除（提醒偏多，非漏报）", "internal/guard/foo_test.go.", true},
		{"前导空格归一后排除", "internal/guard/ foo_test.go", false},
		{"目录名含_test.go不排除目录内生产文件", "internal/guard/foo_test.go/x.go", true},
		{"目录自身路径按测试后缀排除", "internal/guard/foo_test.go/", false},
		{"生产go不误排除", "internal/guard/guard.go", true},
		{"生产test.go不误排除", "internal/guard/test.go", true},
		{"not_a_test.go按Go规则是测试文件", "internal/guard/not_a_test.go", false},
		{"普通md排除", "docs/guide.md", false},
		{"大写md排除", "docs/GUIDE.MD", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := match(c.path); got != c.want {
				t.Fatalf("%q 命中应 %v，得 %v", c.path, c.want, got)
			}
		})
	}

	// 阳性/阴性对照：混合清单一次性求交，证明矩阵非空转且排除只作用于命中项。
	got := matchSensitiveFilesWithExcludes(
		[]string{"README.md", "cmd/zb/main.go", "internal/guard/rules.go", "internal/guard/rules_test.go", "docs/x.md"},
		list.Includes, list.Excludes)
	want := []string{"cmd/zb/main.go", "internal/guard/rules.go"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("混合清单命中应 %v，得 %v", want, got)
	}
}

// ---- 攻击面 2：排除条目形态 ----

// TestBreakNoiseExclusionEntryForms 排除条目边界形态：带尾斜杠的后缀、
// ! 后空格、!! 前缀、裸星、glob 形态、大写后缀。
func TestBreakNoiseExclusionEntryForms(t *testing.T) {
	t.Run("后缀带尾斜杠非法告警", func(t *testing.T) {
		list := parseSensitiveList([]byte("cmd/zb/\n!*_test.go/\n"))
		if len(list.Warnings) != 1 {
			t.Fatalf("!*_test.go/ 应告警且忽略，得 Warnings=%v", list.Warnings)
		}
		if len(list.Excludes) != 0 {
			t.Fatalf("带尾斜杠后缀不得生效，得 %+v", list.Excludes)
		}
		if got := matchSensitiveFilesWithExcludes([]string{"cmd/zb/main_test.go"}, list.Includes, list.Excludes); len(got) != 1 {
			t.Fatalf("非法排除条目不得生效，main_test.go 应保持命中，得 %v", got)
		}
	})

	t.Run("! 后空格仍生效", func(t *testing.T) {
		list := parseSensitiveList([]byte("internal/guard/\n! internal/guard/\n"))
		if len(list.Warnings) != 0 || len(list.Excludes) != 1 || list.Excludes[0].Dir != "internal/guard" {
			t.Fatalf("! 后空格应解析为目录排除，得 Warnings=%v Excludes=%+v", list.Warnings, list.Excludes)
		}
		if matchSensitiveFilesWithExcludes([]string{"internal/guard/x.go"}, list.Includes, list.Excludes) != nil {
			t.Fatal("! internal/guard/ 应排除 internal/guard/x.go")
		}
	})

	t.Run("!!前缀非法告警", func(t *testing.T) {
		list := parseSensitiveList([]byte("internal/guard/\n!!*x\n"))
		if len(list.Excludes) != 0 || len(list.Warnings) != 1 {
			t.Fatalf("!!*x 应告警且不生效，得 Excludes=%+v Warnings=%v", list.Excludes, list.Warnings)
		}
	})

	t.Run("裸星非法告警", func(t *testing.T) {
		list := parseSensitiveList([]byte("internal/guard/\n!*\n"))
		if len(list.Excludes) != 0 || len(list.Warnings) != 1 {
			t.Fatalf("!* 应告警且不生效，得 Excludes=%+v Warnings=%v", list.Excludes, list.Warnings)
		}
	})

	t.Run("glob形态按字面后缀不生效", func(t *testing.T) {
		// 当前契约只定义 !*<字面后缀>：!**/*.md 的后缀是字面量 "*/*.md"，
		// 无告警但永远不命中。判定=可接受边界（语法属后缀形态），但 check
		// 会打印 OK，用户可能误以为 md 已被排除——报告里单独列低危提示。
		list := parseSensitiveList([]byte("docs/\n!**/*.md\n"))
		if len(list.Warnings) != 0 {
			t.Fatalf("!**/*.md 当前按字面后缀接受，不应告警，得 %v", list.Warnings)
		}
		if got := matchSensitiveFilesWithExcludes([]string{"docs/a.md"}, list.Includes, list.Excludes); len(got) != 1 {
			t.Fatalf("!**/*.md 是字面后缀（非 glob），docs/a.md 应保持命中，得 %v", got)
		}
	})

	t.Run("大写后缀归一", func(t *testing.T) {
		list := parseSensitiveList([]byte("docs/\n!*.MD\n"))
		if len(list.Excludes) != 1 || list.Excludes[0].Suffix != ".md" {
			t.Fatalf("!*.MD 应归一为 .md，得 %+v", list.Excludes)
		}
		if matchSensitiveFilesWithExcludes([]string{"docs/a.md"}, list.Includes, list.Excludes) != nil {
			t.Fatal("!*.MD 应排除 docs/a.md")
		}
	})

	t.Run("行内注释使后缀静默失配", func(t *testing.T) {
		// 只有整行 # 注释；行内注释会并入后缀字面量（含空格），永远不命中，
		// 且无告警、check 打印 OK——与 !**/*.md 同类的静默失效（低危：偏吵）。
		list := parseSensitiveList([]byte("docs/\n!*_test.go # 测试\n"))
		if len(list.Warnings) != 0 {
			t.Fatalf("行内注释当前不告警，得 %v", list.Warnings)
		}
		if len(list.Excludes) != 1 || !strings.Contains(list.Excludes[0].Suffix, "#") {
			t.Fatalf("行内注释应并入后缀字面量，得 %+v", list.Excludes)
		}
		if got := matchSensitiveFilesWithExcludes([]string{"docs/a_test.go"}, list.Includes, list.Excludes); len(got) != 1 {
			t.Fatalf("行内注释后缀不应生效，docs/a_test.go 应保持命中，得 %v", got)
		}
	})
}

// TestBreakNoiseExclusionSuffixTrailingSlashDangerous 后缀排除末尾斜杠必须
// 判非法：!*.go/ 若被静默归一为后缀 .go 会排除全部生产 Go（防吵把防漏报
// 搞坏）。期望：告警并忽略该条，cmd/zb/main.go 仍命中，check 报 WARN exit 2。
func TestBreakNoiseExclusionSuffixTrailingSlashDangerous(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, "cmd/zb/main.go", "package main\n")
	noiseManifest(t, repo, "cmd/zb/", "!*.go/")
	code, out, errOut := runSensitiveCheck(t, "check", "--dir", repo)
	list, ok := loadSensitiveList(repo)
	if !ok {
		t.Fatal("清单应可加载")
	}
	if len(list.Warnings) != 1 {
		t.Fatalf("!*.go/ 应恰告警一条，得 %v", list.Warnings)
	}
	if len(list.Excludes) != 0 {
		t.Fatalf("非法排除条目不得进入匹配集，得 %+v", list.Excludes)
	}
	matched := matchSensitiveFilesWithExcludes([]string{"cmd/zb/main.go"}, list.Includes, list.Excludes)
	if len(matched) != 1 {
		t.Fatalf("cmd/zb/main.go 应仍命中（不得被 !*.go/ 排除），得 %v", matched)
	}
	if code != 2 {
		t.Fatalf("有非法排除应 exit 2，得 %d（stderr=%q out=%q）", code, errOut, out)
	}
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "!*.go/") {
		t.Fatalf("check 应报出非法条目原文与 WARN，得 %q", out)
	}
	// 结构化输出同样要保留原始条目形态，脚本才能定位是哪一条写错。
	codeJSON, outJSON, _ := runSensitiveCheck(t, "check", "--dir", repo, "--json")
	if codeJSON != 2 {
		t.Fatalf("有非法排除的 --json 应 exit 2，得 %d", codeJSON)
	}
	var rep sensitiveCheckReport
	if err := json.Unmarshal([]byte(outJSON), &rep); err != nil {
		t.Fatalf("--json 应可解析: %v（%q）", err, outJSON)
	}
	found := false
	for _, it := range rep.Items {
		if it.Status == sensitiveCheckWarn && it.Entry == "!*.go/" {
			found = true
		}
	}
	if !found {
		t.Fatalf("JSON WARN 条目应携带原始条目 !*.go/，得 %+v", rep.Items)
	}
}

// TestBreakNoiseLegalSuffixExclusionStillWorks D1 修复不得误伤合法后缀：
// !*.md 仍排除 README.md，且不影响生产 .go 命中。
func TestBreakNoiseLegalSuffixExclusionStillWorks(t *testing.T) {
	list := parseSensitiveList([]byte("cmd/zb/\n!*.md\n"))
	if len(list.Warnings) != 0 || len(list.Excludes) != 1 {
		t.Fatalf("!*.md 应合法生效，得 Excludes=%+v Warnings=%v", list.Excludes, list.Warnings)
	}
	if got := matchSensitiveFilesWithExcludes([]string{"cmd/zb/README.md"}, list.Includes, list.Excludes); len(got) != 0 {
		t.Fatalf("README.md 应被 !*.md 排除，得 %v", got)
	}
	if got := matchSensitiveFilesWithExcludes([]string{"cmd/zb/main.go"}, list.Includes, list.Excludes); len(got) != 1 {
		t.Fatalf("main.go 不应受 !*.md 影响，得 %v", got)
	}
}

// ---- 攻击面 3：正则绕过 ----

// TestBreakNoiseGitWordRegex 候选正则逐形态：允许的 git 执行词变体全部
// 进入；包含词（gitignore/gitleaks/digital/legit）与 xgit/git2/git_ 不进入。
func TestBreakNoiseGitWordRegex(t *testing.T) {
	cwd := t.TempDir()
	cases := []struct {
		name string
		cmd  string
		want bool
	}{
		{"tab分隔", "git\tcommit", true},
		{"换行分隔", "git\ncommit", true},
		{"分号分隔", "git;commit", true},
		{"全大写", "GIT", true},
		{"混合大小写git.exe", "Git.Exe", true},
		{"相对路径脚本", "./git-commit.sh", true},
		{"连字符前缀命令", "my-git-commit", true}, // 非 git 但只多付一次 git 调用，不进提醒
		{"带帽字符不是git", "gît commit", false},
		{"单独git", "git", true},
		{"双引号包裹", `"git" commit`, true},
		{"单引号包裹", `'git' commit`, true},
		{"括号前缀", "(git commit)", true},
		{"前缀字母x不命中", "xgit commit", false},
		{"数字后缀不命中", "git2 commit", false},
		{"下划线后缀不命中", "git_ commit", false},
		{"gitignore不命中", "cat .gitignore", false},
		{"gitleaks不命中", "gitleaks detect --source .", false},
		{"digital不命中", "echo digital", false},
		{"legit不命中", "echo legit", false},
		{"git-exec变体", "git-exec commit", true},
		{"出行状态词", "git committing", true},
		{"Windows绝对路径", `"C:\Program Files\Git\cmd\git.exe" commit -m x`, true},
		{"反斜杠路径", `C:\Git\cmd\git.exe commit`, true},
		{"变量名不是执行词", `"$GIT_BIN" commit`, false}, // 命令文本无 git 独立词：已知边界
		{"点git配置文件", "cat .git/config", true},    // 误进源仅多一次 git 调用，可接受
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			payload := sensitivePayload(t, "Bash", cwd, c.cmd, "")
			if got := isSensitiveSurfaceCandidate([]byte(payload)); got != c.want {
				t.Fatalf("命令 %q 候选应 %v，得 %v", c.cmd, c.want, got)
			}
		})
	}
	// 非 Bash 工具、空 cwd、空命令负对照。
	if isSensitiveSurfaceCandidate([]byte(sensitivePayload(t, "Read", cwd, "git commit", ""))) {
		t.Fatal("非 Bash 工具不应进入敏感面源")
	}
	if isSensitiveSurfaceCandidate([]byte(sensitivePayload(t, "Bash", "   ", "git commit", ""))) {
		t.Fatal("空 cwd 不应进入敏感面源")
	}
}

// ---- 攻击面 4：触发放宽后的行为 ----

// TestBreakNoiseWidenedTrigger 放宽后 git status/echo/cat 均进源：只有
// 窗口内存在「未留痕敏感提交」才提醒，提醒与命令是否真提交无关；同一
// sha 仍去重。文案称「本次提交」而实际触发是 status/echo——记录为措辞
// 不精确（低危，不影响提醒正确性）。
func TestBreakNoiseWidenedTrigger(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, dataRoot := sensitiveTestEnv(t)
	noiseManifest(t, repo, "internal/guard/")
	statusPayload := sensitivePayload(t, "Bash", repo, "git status",
		"On branch master\nnothing to commit, working tree clean")

	// 窗口内无敏感提交：git status 零输出。
	if out := runSensitiveHook(t, dataDir, statusPayload); strings.TrimSpace(out) != "" {
		t.Fatalf("窗口内无敏感提交时 git status 应零输出，得 %q", out)
	}

	// 窗口内出现未留痕敏感提交：git status 提醒（放宽的预期副作用）。
	sha1 := sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")
	ctx := assertSensitiveContext(t, runSensitiveHook(t, dataDir, statusPayload))
	if !strings.Contains(ctx, sensShort(sha1)) || !strings.Contains(ctx, "internal/guard/rule.go") {
		t.Fatalf("git status 应提醒窗口内未留痕敏感提交 %s，得 %q", sensShort(sha1), ctx)
	}
	if !strings.Contains(ctx, "本次提交") {
		t.Logf("措辞：提醒文案未称「本次提交」，得 %q", ctx)
	} else {
		t.Logf("注意：触发命令是 git status，但文案称「本次提交命中敏感面」——措辞不精确（低危）")
	}

	// 同一 sha 第二次：去重零输出。
	if out := runSensitiveHook(t, dataDir, statusPayload); strings.TrimSpace(out) != "" {
		t.Fatalf("同一 sha 第二次 git status 应零输出，得 %q", out)
	}

	// echo 回显（无 git 执行）同样进源：窗口内新提交仍未留痕 → 提醒。
	sha2 := sensCommit(t, repo, "internal/guard/rules.go", "package guard\n", "rules")
	echoPayload := sensitivePayload(t, "Bash", repo, `echo "git commit"`, "git commit")
	ctx2 := assertSensitiveContext(t, runSensitiveHook(t, dataDir, echoPayload))
	if !strings.Contains(ctx2, sensShort(sha2)) {
		t.Fatalf("echo 回显应提醒窗口内新敏感提交 %s，得 %q", sensShort(sha2), ctx2)
	}
	if out := runSensitiveHook(t, dataDir, echoPayload); strings.TrimSpace(out) != "" {
		t.Fatalf("echo 第二次应被 sha 去重，得 %q", out)
	}

	// cat git.log 同属宽判定进源；窗口内新提交 → 提醒。
	sha3 := sensCommit(t, repo, "internal/guard/rule2.go", "package guard\n", "rule2")
	catPayload := sensitivePayload(t, "Bash", repo, "cat git.log", "log")
	ctx3 := assertSensitiveContext(t, runSensitiveHook(t, dataDir, catPayload))
	if !strings.Contains(ctx3, sensShort(sha3)) {
		t.Fatalf("cat git.log 应提醒窗口内新敏感提交 %s，得 %q", sensShort(sha3), ctx3)
	}

	// 缓冲无关：三笔敏感提交各留痕一行。
	if recs := readSensitiveHits(t, dataRoot); len(recs) != 3 {
		t.Fatalf("应恰 3 行留痕，得 %d：%+v", len(recs), recs)
	}
}

// TestBreakNoiseFailureEventSkipsSensitive 失败事件（PostToolUseFailure）
// 跳过敏感面源：git commit 成功后链式命令失败时本次不提醒；后续 5 分钟
// 内任何含 git 命令会补报，窗口外则永久漏报——记录为已知边界。
func TestBreakNoiseFailureEventSkipsSensitive(t *testing.T) {
	repo := newSensitiveRepo(t)
	dataDir, _ := sensitiveTestEnv(t)
	noiseManifest(t, repo, "internal/guard/")
	sha := sensCommit(t, repo, "internal/guard/rule.go", "package guard\n", "guard")

	failRaw, err := json.Marshal(map[string]any{
		"hook_event_name": "PostToolUseFailure",
		"tool_name":       "Bash",
		"cwd":             repo,
		"tool_input":      map[string]any{"command": "git commit -m guard && false"},
		"error":           "exit status 1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := runSensitiveHook(t, dataDir, string(failRaw)); strings.TrimSpace(out) != "" {
		t.Fatalf("失败事件应跳过敏感面源（本次零输出），得 %q", out)
	}
	// 后续成功命令补报：证明提交未丢、只是延迟到下一次 git 命令。
	ctx := assertSensitiveContext(t, runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
		"git status", "On branch master")))
	if !strings.Contains(ctx, sensShort(sha)) {
		t.Fatalf("后续 git status 应补报 %s，得 %q", sensShort(sha), ctx)
	}
}

// ---- 攻击面 5：check 命令边界 ----

// TestBreakNoiseCheckEdges check 边界：子目录上溯、非 git 目录、清单是
// 目录、0 字节清单、--dir 是文件、多余位置参数、符号链接条目、真实仓
// 清单自检。
func TestBreakNoiseCheckEdges(t *testing.T) {
	t.Run("--dir子目录上溯到仓库根", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		noiseManifest(t, repo, "internal/guard/")
		sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
		sub := filepath.Join(repo, "sub", "deeper")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runSensitiveCheck(t, "check", "--dir", sub)
		if code != 0 {
			t.Fatalf("子目录应上溯仓库根 exit 0，得 %d（stderr=%q out=%q）", code, errOut, out)
		}
		if !strings.Contains(out, "OK internal/guard") {
			t.Fatalf("应核对仓库根清单条目，得 %q", out)
		}
		code, out, _ = runSensitiveCheck(t, "check", "--dir", sub, "--json")
		if code != 0 {
			t.Fatalf("子目录 --json 应 exit 0，得 %d", code)
		}
		var rep sensitiveCheckReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("JSON 应可解析: %v（%q）", err, out)
		}
		if !noiseSamePath(rep.Root, repo) {
			t.Fatalf("root 应为仓库根 %q，得 %q", repo, rep.Root)
		}
	})

	t.Run("非git目录以自身为根", func(t *testing.T) {
		dir := t.TempDir()
		noiseManifest(t, dir, "internal/guard/")
		sensWrite(t, dir, "internal/guard/rule.go", "package guard\n")
		code, out, errOut := runSensitiveCheck(t, "check", "--dir", dir)
		if code != 0 {
			t.Fatalf("非 git 目录含合法清单应 exit 0（以自身为根），得 %d（stderr=%q out=%q）", code, errOut, out)
		}
		if !strings.Contains(out, "OK internal/guard") {
			t.Fatalf("应核对目录自身清单，得 %q", out)
		}
	})

	t.Run("清单路径是目录exit2", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, sensitiveListDir, sensitiveListName), 0o755); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runSensitiveCheck(t, "check", "--dir", repo)
		if code != 2 {
			t.Fatalf("清单是目录应 exit 2，得 %d（out=%q）", code, out)
		}
		if !strings.Contains(out, "FAIL .zb/sensitive-paths.txt") {
			t.Fatalf("应输出清单缺失/不可读 FAIL，得 %q", out)
		}
	})

	t.Run("0字节清单WARN exit2", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		if err := os.MkdirAll(filepath.Join(repo, sensitiveListDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, sensitiveListDir, sensitiveListName), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runSensitiveCheck(t, "check", "--dir", repo, "--json")
		if code != 2 {
			t.Fatalf("0 字节清单应 exit 2，得 %d（out=%q）", code, out)
		}
		var rep sensitiveCheckReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("JSON 应可解析: %v（%q）", err, out)
		}
		if !rep.Present || rep.Includes != 0 || rep.Warnings != 1 || rep.OK {
			t.Fatalf("0 字节清单报告不符：%+v", rep)
		}
		if len(rep.Items) != 1 || rep.Items[0].Status != sensitiveCheckWarn {
			t.Fatalf("应恰一条空清单 WARN，得 %+v", rep.Items)
		}
	})

	t.Run("--dir是文件exit2", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "notdir.txt")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, _, errOut := runSensitiveCheck(t, "check", "--dir", file)
		if code != 2 || !strings.Contains(errOut, "不是可用目录") {
			t.Fatalf("--dir 是文件应 exit 2 并报错，得 code=%d stderr=%q", code, errOut)
		}
	})

	t.Run("多余位置参数exit2", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		noiseManifest(t, repo, "internal/guard/")
		sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
		code, _, errOut := runSensitiveCheck(t, "check", "--dir", repo, "extra")
		if code != 2 || !strings.Contains(errOut, "多余参数") {
			t.Fatalf("多余位置参数应 exit 2，得 code=%d stderr=%q", code, errOut)
		}
	})

	t.Run("符号链接条目按目标存在性判定", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		sensWrite(t, repo, "target.go", "package x\n")
		if err := os.Symlink(filepath.Join(repo, "target.go"), filepath.Join(repo, "link.go")); err != nil {
			t.Skipf("符号链接不可用（Windows 权限）：%v", err)
		}
		if err := os.Symlink(filepath.Join(repo, "missing-target.go"), filepath.Join(repo, "broken.go")); err != nil {
			t.Skipf("损坏符号链接不可建：%v", err)
		}
		noiseManifest(t, repo, "link.go", "broken.go")
		code, out, _ := runSensitiveCheck(t, "check", "--dir", repo)
		if code != 2 {
			t.Fatalf("损坏链接应 exit 2，得 %d（out=%q）", code, out)
		}
		if !strings.Contains(out, "OK link.go") || !strings.Contains(out, "FAIL broken.go（不存在）") {
			t.Fatalf("应区分有效/损坏链接，得 %q", out)
		}
	})

	t.Run("真实仓库清单自检exit0", func(t *testing.T) {
		root := noiseRepoRoot(t)
		// 清单属仓库特定配置：未配置的仓库本源功能关闭，跳过本仓库自检。
		if _, err := os.Stat(filepath.Join(root, sensitiveListDir, sensitiveListName)); os.IsNotExist(err) {
			t.Skip("本仓库未配置 .zb/sensitive-paths.txt（功能关闭），跳过仓库清单自检")
		}
		code, out, errOut := runSensitiveCheck(t, "check", "--dir", root)
		if code != 0 {
			t.Fatalf("本仓库清单自检应 exit 0，得 %d（stderr=%q out=%q）", code, errOut, out)
		}
	})

	t.Run("相对--dir上溯与绝对路径一致", func(t *testing.T) {
		// --dir 指向仓库内子目录时应上溯仓库根；相对路径（"."）与
		// 「缺省=当前目录」是同一语义，两者结果必须一致。
		repo := newSensitiveRepo(t)
		noiseManifest(t, repo, "internal/guard/")
		sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
		sub := filepath.Join(repo, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		old, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(sub); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chdir(old); err != nil {
				t.Errorf("还原 cwd: %v", err)
			}
		})

		// 对照：缺省 --dir（os.Getwd 绝对路径）能上溯。
		codeAbs, outAbs, errAbs := runSensitiveCheck(t, "check")
		if codeAbs != 0 || !strings.Contains(outAbs, "OK internal/guard") {
			t.Fatalf("缺省 --dir 应上溯仓库根 exit 0，得 %d（stderr=%q out=%q）", codeAbs, errAbs, outAbs)
		}

		codeRel, outRel, errRel := runSensitiveCheck(t, "check", "--dir", ".")
		if codeRel != 0 || !strings.Contains(outRel, "OK internal/guard") {
			t.Fatalf("--dir 相对路径应上溯仓库根 exit 0，得 %d（stderr=%q out=%q）", codeRel, errRel, outRel)
		}
	})
}

// TestBreakNoiseRealManifestInvariants 真实清单逐文件不变量：被清单目录
// 覆盖的每个真实 Go 文件，_test.go 必被排除、其余必命中（任何生产 .go
// 被误排除都是缺陷；任何真实测试文件未排除都会吵）。
func TestBreakNoiseRealManifestInvariants(t *testing.T) {
	root := noiseRepoRoot(t)
	// 清单属仓库特定配置：未配置的仓库本源功能关闭（零影响），跳过不变量。
	if _, err := os.Stat(filepath.Join(root, sensitiveListDir, sensitiveListName)); os.IsNotExist(err) {
		t.Skip("本仓库未配置 .zb/sensitive-paths.txt（功能关闭），跳过真实清单不变量")
	}
	list, ok := loadSensitiveList(root)
	if !ok {
		t.Fatalf("本仓库清单应可加载：%s", filepath.Join(root, sensitiveListDir, sensitiveListName))
	}
	if len(list.Warnings) != 0 {
		t.Fatalf("本仓库清单不应有非法排除条目，得 %v", list.Warnings)
	}
	if len(list.Includes) == 0 {
		t.Fatal("本仓库清单无正向条目（功能关闭）")
	}
	checked := 0
	for _, entry := range list.Includes {
		dir := filepath.Join(root, filepath.FromSlash(entry))
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() {
			continue // 文件条目在 check 用例覆盖；这里只遍历目录条目
		}
		err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			name := strings.ToLower(d.Name())
			if !strings.HasSuffix(name, ".go") {
				return nil
			}
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return relErr
			}
			relSlash := filepath.ToSlash(rel)
			checked++
			got := len(matchSensitiveFilesWithExcludes([]string{relSlash}, list.Includes, list.Excludes)) > 0
			want := !strings.HasSuffix(name, "_test.go")
			if got != want {
				t.Errorf("真实清单匹配异常：%s 命中=%v 期望=%v（测试文件必排除/生产文件必命中）", relSlash, got, want)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("遍历 %s: %v", entry, err)
		}
	}
	if checked == 0 {
		t.Fatal("未检查到任何真实 Go 文件，用例空转")
	}
	t.Logf("真实清单不变量检查了 %d 个 Go 文件", checked)
}

// ---- 攻击面 6：性能回归 ----

// TestBreakNoisePerf window 内 0/1/5 笔提交时源耗时与整链 posttool 耗时；
// git status 与 git commit 两条路径对照。只做宽松上界断言（5s 注册上限
// 与源内 1.2s 预算），具体数字记日志供报告引用。
func TestBreakNoisePerf(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用：跳过性能用例")
	}
	repo := t.TempDir()
	isolateSensitiveGit(t)
	sensGit(t, repo, "init", "-q")
	sensGit(t, repo, "config", "user.email", "t@example.com")
	sensGit(t, repo, "config", "user.name", "t")
	sensWrite(t, repo, "README.md", "base")
	sensGit(t, repo, "add", "-A")
	// 基线提交放到窗口外，保证「0 笔窗口内提交」夹具成立。
	sensGitAt(t, repo, time.Now().Add(-time.Hour).Unix(), "commit", "-q", "-m", "init")

	dataDir, dataRoot := sensitiveTestEnv(t)
	noiseManifest(t, repo, "internal/guard/")
	payloadStatus := sensitivePayload(t, "Bash", repo, "git status",
		"On branch master\nnothing to commit, working tree clean")
	payloadCommit := sensitivePayload(t, "Bash", repo, "git commit -m x",
		"[master abc] x\n 1 file changed")

	runSource := func() {
		var out bytes.Buffer
		if code := sensitiveSurfaceRun([]byte(payloadStatus), &out, dataRoot); code != 0 {
			t.Fatalf("sensitiveSurfaceRun 恒 exit 0，得 %d", code)
		}
		if strings.TrimSpace(out.String()) != "" {
			t.Fatalf("窗口内无敏感提交应零输出，得 %q", out.String())
		}
	}
	med0 := noiseMedian(t, "源内 git status 窗口 0 笔", 3, runSource)

	sensCommit(t, repo, "docs/note-0.md", "note\n", "note 0")
	med1 := noiseMedian(t, "源内 git status 窗口 1 笔无关提交（1 log+1 diff-tree）", 3, runSource)

	for i := 1; i < 5; i++ {
		sensCommit(t, repo, "docs/note-"+string(rune('0'+i))+".md", "note\n", "note")
	}
	med5 := noiseMedian(t, "源内 git status 窗口 5 笔无关提交（1 log+5 diff-tree）", 3, runSource)
	// 同一窗口用 git commit 载荷：源内成本应与 status 一致（候选判定之后
	// 不再看命令文本），用于把整链 status/commit 差异归因到 ledger 源。
	med5CommitSrc := noiseMedian(t, "源内 git commit 窗口 5 笔无关提交", 3, func() {
		var out bytes.Buffer
		if code := sensitiveSurfaceRun([]byte(payloadCommit), &out, dataRoot); code != 0 {
			t.Fatalf("sensitiveSurfaceRun 恒 exit 0，得 %d", code)
		}
		if strings.TrimSpace(out.String()) != "" {
			t.Fatalf("窗口内无敏感提交应零输出，得 %q", out.String())
		}
	})

	// 整链 posttool：git status 与 git commit 两条触发路径。
	medFullStatus := noiseMedian(t, "整链 posttool git status 窗口 5 笔", 3, func() {
		if out := runSensitiveHook(t, dataDir, payloadStatus); strings.TrimSpace(out) != "" {
			t.Fatalf("整链应零输出，得 %q", out)
		}
	})
	medFullCommit := noiseMedian(t, "整链 posttool git commit 窗口 5 笔", 3, func() {
		if out := runSensitiveHook(t, dataDir, payloadCommit); strings.TrimSpace(out) != "" {
			t.Fatalf("整链应零输出，得 %q", out)
		}
	})

	noiseAssertNoHitsFile(t, dataRoot) // 5 笔均非敏感：不得留痕

	// 真实仓单 git 进程口径（只读）：大历史下 log --since / diff-tree 的
	// 单进程成本，为临时仓整链数字提供可比背景。
	if root := noiseRepoRootOrEmpty(t); root != "" {
		head := strings.TrimSpace(sensitiveGitOutput(root, 5*time.Second, "rev-parse", "HEAD"))
		if head != "" {
			noiseMedian(t, "真实仓 git log --since 单进程", 3, func() {
				if _, err := ledger.GitRecentCommits(root, time.Now().Add(-ledger.FreshWindow), 5*time.Second); err != nil {
					t.Fatalf("真实仓 git log 失败：%v", err)
				}
			})
			noiseMedian(t, "真实仓 diff-tree HEAD 单进程", 3, func() {
				_ = gitCommitFiles(root, head, 5*time.Second)
			})
		}
	}

	const hookLimit = 5 * time.Second
	for label, d := range map[string]time.Duration{
		"源内0笔": med0, "源内1笔": med1, "源内5笔": med5,
		"整链status": medFullStatus, "整链commit": medFullCommit,
	} {
		if d > hookLimit {
			t.Fatalf("%s 中位耗时 %v 超过 hook 注册上限 %v", label, d, hookLimit)
		}
	}
	t.Logf("性能口径：源内 0笔=%v 1笔=%v 5笔=%v；源内 commit 5笔=%v；整链 status=%v commit=%v；status/commit 差=%v",
		med0, med1, med5, med5CommitSrc, medFullStatus, medFullCommit, medFullCommit-medFullStatus)
}

// ---- 攻击面 7：去重与排除交互 ----

// TestBreakNoiseDedupVsExclusion 排除与去重交互三分支：
//  1. 只提交测试文件（已排除）→ 零提醒且不留痕；随后生产文件提交只报生产文件；
//  2. 先命中并留痕的 sha，清单补排除后同 sha 不再提醒（留痕优先，可接受）；
//  3. 同一提交混合测试与生产文件 → 只报生产文件、留痕只记生产文件。
func TestBreakNoiseDedupVsExclusion(t *testing.T) {
	t.Run("排除提交不产生留痕不影响后续", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		dataDir, dataRoot := sensitiveTestEnv(t)
		noiseManifest(t, repo, "internal/guard/", "!*_test.go", "!*.md")
		shaTest := sensCommit(t, repo, "internal/guard/rule_test.go", "package guard\n", "test")
		payload := sensitivePayload(t, "Bash", repo, "git commit -m test", "[master abc] test")
		if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
			t.Fatalf("只有测试文件的提交应零输出，得 %q", out)
		}
		noiseAssertNoHitsFile(t, dataRoot)
		if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
			t.Fatalf("重复运行仍应零输出（无假留痕），得 %q", out)
		}
		shaProd := sensCommit(t, repo, "internal/guard/rules.go", "package guard\n", "prod")
		ctx := assertSensitiveContext(t, runSensitiveHook(t, dataDir,
			sensitivePayload(t, "Bash", repo, "git commit -m prod", "[master def] prod")))
		if !strings.Contains(ctx, sensShort(shaProd)) || strings.Contains(ctx, sensShort(shaTest)) {
			t.Fatalf("应只报生产提交 %s，得 %q", sensShort(shaProd), ctx)
		}
		if strings.Contains(ctx, "rule_test.go") {
			t.Fatalf("被排除的测试文件不应出现在文案，得 %q", ctx)
		}
		recs := readSensitiveHits(t, dataRoot)
		if len(recs) != 1 || recs[0].Commit != shaProd {
			t.Fatalf("留痕应只有生产提交 %s，得 %+v", shaProd, recs)
		}
	})

	t.Run("已留痕sha在补排除后仍去重", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		dataDir, dataRoot := sensitiveTestEnv(t)
		noiseManifest(t, repo, "internal/guard/") // 暂无排除：测试文件也命中
		sensCommit(t, repo, "internal/guard/rule_test.go", "package guard\n", "test")
		payload := sensitivePayload(t, "Bash", repo, "git commit -m test", "[master abc] test")
		if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) == "" {
			t.Fatal("无排除时测试文件提交应先命中")
		}
		noiseManifest(t, repo, "internal/guard/", "!*_test.go")
		if out := runSensitiveHook(t, dataDir, payload); strings.TrimSpace(out) != "" {
			t.Fatalf("已留痕 sha 不应因清单新增排除而重复提醒（去重优先），得 %q", out)
		}
		if recs := readSensitiveHits(t, dataRoot); len(recs) != 1 {
			t.Fatalf("留痕应仍为 1 行，得 %+v", recs)
		}
	})

	t.Run("同提交混合文件只报生产文件", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		dataDir, dataRoot := sensitiveTestEnv(t)
		noiseManifest(t, repo, "internal/guard/", "!*_test.go")
		sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
		sensWrite(t, repo, "internal/guard/rule_test.go", "package guard\n")
		sensGit(t, repo, "add", "-A")
		sensGit(t, repo, "commit", "-q", "-m", "mixed")
		sha := strings.TrimSpace(sensGit(t, repo, "rev-parse", "HEAD"))
		ctx := assertSensitiveContext(t, runSensitiveHook(t, dataDir,
			sensitivePayload(t, "Bash", repo, "git commit -m mixed", "[master abc] mixed")))
		if !strings.Contains(ctx, "internal/guard/rule.go") || strings.Contains(ctx, "rule_test.go") {
			t.Fatalf("混合提交应只列生产文件 rule.go，得 %q", ctx)
		}
		recs := readSensitiveHits(t, dataRoot)
		if len(recs) != 1 || recs[0].Commit != sha {
			t.Fatalf("留痕应只有该提交，得 %+v（sha=%s）", recs, sha)
		}
		if len(recs[0].Files) != 1 || recs[0].Files[0] != "internal/guard/rule.go" {
			t.Fatalf("留痕 files 应只含生产文件，得 %v", recs[0].Files)
		}
	})
}

// ---- 攻击面 8：清单正向与排除边界 ----

// TestBreakNoiseIncludeExcludeBoundary 正向目录与排除叠加：
//   - 目录被自身排除 → 目录内全部文件（含生产）都不提醒；
//   - 正向 internal/guard/ + !*guard.go → guard.go 不提醒、rules.go 提醒。
func TestBreakNoiseIncludeExcludeBoundary(t *testing.T) {
	t.Run("目录被同名排除覆盖", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		dataDir, dataRoot := sensitiveTestEnv(t)
		noiseManifest(t, repo, "internal/guard/", "!internal/guard/")
		sensCommit(t, repo, "internal/guard/guard.go", "package guard\n", "guard")
		out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
			"git commit -m guard", "[master abc] guard"))
		if strings.TrimSpace(out) != "" {
			t.Fatalf("目录被排除后生产文件也不应提醒，得 %q", out)
		}
		noiseAssertNoHitsFile(t, dataRoot)
	})

	t.Run("后缀排除生产guard.go但rules.go提醒", func(t *testing.T) {
		repo := newSensitiveRepo(t)
		dataDir, dataRoot := sensitiveTestEnv(t)
		noiseManifest(t, repo, "internal/guard/", "!*guard.go")
		shaGuard := sensCommit(t, repo, "internal/guard/guard.go", "package guard\n", "guard")
		if out := runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
			"git commit -m guard", "[master abc] guard")); strings.TrimSpace(out) != "" {
			t.Fatalf("!*guard.go 应排除 guard.go，得 %q", out)
		}
		noiseAssertNoHitsFile(t, dataRoot)

		shaRules := sensCommit(t, repo, "internal/guard/rules.go", "package guard\n", "rules")
		ctx := assertSensitiveContext(t, runSensitiveHook(t, dataDir, sensitivePayload(t, "Bash", repo,
			"git commit -m rules", "[master def] rules")))
		if !strings.Contains(ctx, sensShort(shaRules)) || !strings.Contains(ctx, "internal/guard/rules.go") {
			t.Fatalf("rules.go 应命中并提醒，得 %q", ctx)
		}
		if strings.Contains(ctx, sensShort(shaGuard)) || strings.Contains(ctx, "internal/guard/guard.go") {
			t.Fatalf("guard.go 不应出现在提醒，得 %q", ctx)
		}
		recs := readSensitiveHits(t, dataRoot)
		if len(recs) != 1 || recs[0].Commit != shaRules {
			t.Fatalf("留痕应只有 rules 提交 %s，得 %+v", shaRules, recs)
		}
	})
}
