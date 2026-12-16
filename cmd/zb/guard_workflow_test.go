// 三拦截器 hook 壳级注入测试（2026-11-03 批次 1-3 手工注入三例的测试化）：
// 构造 stdin JSON 走 guardRun 假根（不真起 ZCode），断言 deny=exit 2+stderr
// 含指引 / allow=exit 0；diff-check 用真 git 假仓 fixture（git 缺失则跳过）。

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"zb/internal/guard"
	"zb/internal/store"
	"zb/internal/templates"
)

// workflowStdin 组装 Agent 派发 payload（proj 的 Windows 反斜杠按 JSON 转义）。
func workflowStdin(proj, prompt, subagentType string) string {
	return fmt.Sprintf(`{"tool_name":"Agent","tool_input":{"prompt":%q,"subagent_type":%q},"cwd":"%s"}`,
		prompt, subagentType, strings.ReplaceAll(proj, `\`, `\\`))
}

func TestGuardRunAgentDispatch(t *testing.T) {
	proj, data := guardTestEnv(t)
	// 假根里造一个真实存在的引用目标。
	refDir := filepath.Join(proj, "internal", "guard")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	refFile := filepath.Join(refDir, "guard.go")
	if err := os.WriteFile(refFile, []byte("package guard\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		stdin     string
		wantCode  int
		stderrHas []string // deny 时 stderr 必含子串
	}{
		{
			name:      "不存在行号引用+coder 无 Read 双违例聚合 deny",
			stdin:     workflowStdin(proj, "改 internal/guard/ghost.go:999 实现判定", "coder"),
			wantCode:  2,
			stderrHas: []string{"不存在", "Read", "重发"},
		},
		{
			name:     "引用存在且含 Read 放行",
			stdin:    workflowStdin(proj, "改 internal/guard/guard.go:87，Edit 前先 Read 目标窗口", "coder"),
			wantCode: 0,
		},
		{
			name:     "新建标注放行（文件盘上不存在属预期）",
			stdin:    workflowStdin(proj, "写 internal/guard/dispatch.go:1（新建）判定函数", "scout"),
			wantCode: 0,
		},
		{
			name:     "无引用纯调研放行",
			stdin:    workflowStdin(proj, "调研 guard 判定次序并总结", "scout"),
			wantCode: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(c.stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			for _, sub := range c.stderrHas {
				if !strings.Contains(errBuf.String(), sub) {
					t.Fatalf("stderr 缺 %q：%q", sub, errBuf.String())
				}
			}
			if c.wantCode != 0 && out.Len() != 0 {
				t.Fatalf("deny 路径 stdout 必须空，得 %q", out.String())
			}
		})
	}
	// 留痕：首例 deny 应有 R-dispatch 行。
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-dispatch" || rec["action"] != "deny" {
		t.Fatalf("留痕应为 R-dispatch deny：%v", rec)
	}
}

func TestGuardRunPlanCheck(t *testing.T) {
	proj, data := guardTestEnv(t)
	planPath := filepath.ToSlash(filepath.Join(proj, "task", "new-plan.md"))
	planOK := "# 计划\n\n- 要什么：拦截器（验收线：测试全绿）\n- 不要什么：不动既有规则面\n\n## 需求点\n\n- [ ] R1 拦截器\n\n## 预期改动文件\n\n- internal/guard/dispatch.go\n\n## 领域致命项\n\n1. 零 IO\n2. 不破坏既有规则\n3. deny 聚合\n\n## 验收标准\n\n1. `go test ./internal/guard/` → 全绿\n"
	planBad := "# 计划\n\n随便写点什么，缺必备节。\n"
	planStdin := func(fp, content string) string {
		return fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":%q},"cwd":"%s"}`,
			fp, content, proj)
	}

	cases := []struct {
		name      string
		stdin     string
		wantCode  int
		stderrHas []string
	}{
		{
			name:      "新建计划缺节 deny（含模板指引）",
			stdin:     planStdin(planPath, planBad),
			wantCode:  2,
			stderrHas: []string{"plan-check", "需求点", "预期改动文件", "_TEMPLATE.md", "zb template init plan"},
		},
		{
			name:     "齐全计划放行",
			stdin:    planStdin(planPath, planOK),
			wantCode: 0,
		},
		{
			name:     "非 task 路径不拦",
			stdin:    planStdin(filepath.ToSlash(filepath.Join(proj, "docs", "note.md")), planBad),
			wantCode: 0,
		},
		{
			name:      "Task 大小写变体仍拦",
			stdin:     planStdin(filepath.ToSlash(filepath.Join(proj, "Task", "x.md")), planBad),
			wantCode:  2,
			stderrHas: []string{"plan-check", "需求点"},
		},
		{
			name:      "空内容按缺全部必备节拒绝",
			stdin:     planStdin(planPath, ""),
			wantCode:  2,
			stderrHas: []string{"plan-check", "缺「要什么」", "缺「不要什么」", "缺「需求点」节", "缺「预期改动文件」节", "缺「验收标准」节", "缺「领域致命项」节", "zb template init plan"},
		},
		{
			name:      "纯空白内容按缺全部必备节拒绝",
			stdin:     planStdin(planPath, "  \n\t\n"),
			wantCode:  2,
			stderrHas: []string{"plan-check", "缺「需求点」节", "缺「验收标准」节"},
		},
		{
			name:      "相对路径按 projectRoot 解析后仍拦",
			stdin:     planStdin("task/rel-new.md", planBad),
			wantCode:  2,
			stderrHas: []string{"plan-check", "需求点"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(c.stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			for _, sub := range c.stderrHas {
				if !strings.Contains(errBuf.String(), sub) {
					t.Fatalf("stderr 缺 %q：%q", sub, errBuf.String())
				}
			}
		})
	}

	// 已存在文件改写放行（先落盘再注入同缺节内容）。
	if err := os.MkdirAll(filepath.Join(proj, "task"), 0o755); err != nil {
		t.Fatal(err)
	}
	existPath := filepath.Join(proj, "task", "old-plan.md")
	if err := os.WriteFile(existPath, []byte(planBad), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(planStdin(filepath.ToSlash(existPath), planBad)), &out, &errBuf, guard.AnalyzeSession)
	if code != 0 {
		t.Fatalf("已存在文件改写应放行，exit=%d（stderr=%q）", code, errBuf.String())
	}

	// Edit 同路径放行（不拦 Edit 契约）。
	editStdin := fmt.Sprintf(`{"tool_name":"Edit","tool_input":{"file_path":%q,"content":"x"},"cwd":"%s"}`,
		filepath.ToSlash(filepath.Join(proj, "task", "edited.md")), proj)
	out.Reset()
	errBuf.Reset()
	code = guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(editStdin), &out, &errBuf, guard.AnalyzeSession)
	if code != 0 {
		t.Fatalf("Edit 应放行，exit=%d（stderr=%q）", code, errBuf.String())
	}
	// 留痕：首例 deny 有 R-plan 行。
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-plan" || rec["action"] != "deny" {
		t.Fatalf("留痕应为 R-plan deny：%v", rec)
	}
}

// TestGuardRunPlanCheckTemplateStates 项目模板三态（未初始化/旧版/当前版）：
// 旧版模板（缺需求点或功能验收标题）改用内置骨架并提示 --force；当前版照抄
// 盘上骨架（按项目模板重写）。
func TestGuardRunPlanCheckTemplateStates(t *testing.T) {
	runPlan := func(t *testing.T, proj, data string) (int, string) {
		t.Helper()
		fp := filepath.ToSlash(filepath.Join(proj, "task", "x.md"))
		stdin := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":%q},"cwd":"%s"}`,
			fp, "缺必备节的内容\n", proj)
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
		return code, errBuf.String()
	}

	t.Run("旧版模板改用内置骨架并提示force更新", func(t *testing.T) {
		proj, data := guardTestEnv(t)
		dir := filepath.Join(proj, "task")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		oldTpl := "# 旧版模板\n\n## 问题重述\n- 要什么：x\n- 不要什么：y\n\n## 验收标准\n- `go test`\n"
		if err := os.WriteFile(filepath.Join(dir, "_TEMPLATE.md"), []byte(oldTpl), 0o644); err != nil {
			t.Fatal(err)
		}
		code, errS := runPlan(t, proj, data)
		if code != 2 {
			t.Fatalf("旧版模板缺节应拒，exit=%d（stderr=%q）", code, errS)
		}
		for _, sub := range []string{"项目模板是旧版", "zb template init plan --force", "## 需求点", "### 功能验收"} {
			if !strings.Contains(errS, sub) {
				t.Fatalf("旧版模板 deny 文案缺 %q：%q", sub, errS)
			}
		}
		if strings.Contains(errS, "# 旧版模板") || strings.Contains(errS, "按项目模板重写") {
			t.Fatalf("旧版模板不应照抄盘上骨架：%q", errS)
		}
	})

	t.Run("当前版模板照抄盘上骨架", func(t *testing.T) {
		proj, data := guardTestEnv(t)
		dir := filepath.Join(proj, "task")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		tpl := string(templates.MustGet("plan")) + "\n<!-- disk-marker -->\n"
		if err := os.WriteFile(filepath.Join(dir, "_TEMPLATE.md"), []byte(tpl), 0o644); err != nil {
			t.Fatal(err)
		}
		code, errS := runPlan(t, proj, data)
		if code != 2 {
			t.Fatalf("当前版模板缺节应拒，exit=%d（stderr=%q）", code, errS)
		}
		for _, sub := range []string{"按项目模板重写", "disk-marker", "## 需求点"} {
			if !strings.Contains(errS, sub) {
				t.Fatalf("当前版模板 deny 文案缺 %q：%q", sub, errS)
			}
		}
		if strings.Contains(errS, "项目模板是旧版") || strings.Contains(errS, "zb template init plan --force") {
			t.Fatalf("当前版模板不应提示旧版：%q", errS)
		}
	})
}

// TestGuardRunPlanCheckRelativeCwd 相对路径基准：钩子载荷 cwd 在项目子
// 目录时以 cwd 为基准解析（..\task 仍命中项目 task/，子目录 task/ 不
// 误判为计划）；cwd 缺失或在项目外退回项目根。
func TestGuardRunPlanCheckRelativeCwd(t *testing.T) {
	proj, data := guardTestEnv(t)
	sub := filepath.Join(proj, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	planBad := "# 计划\n\n随便写点什么，缺必备节。\n"
	cases := []struct {
		name      string
		rel       string
		cwd       string
		wantCode  int
		stderrHas string
	}{
		{
			name:      "cwd 子目录用 .. 回项目 task 仍拦",
			rel:       filepath.Join("..", "task", "rel_sub.md"),
			cwd:       sub,
			wantCode:  2,
			stderrHas: "plan-check",
		},
		{
			name:     "cwd 子目录下相对 task/ 落子目录不按计划拦",
			rel:      filepath.Join("task", "rel_sub.md"),
			cwd:      sub,
			wantCode: 0,
		},
		{
			name:      "cwd 在项目外退回项目根",
			rel:       filepath.Join("task", "rel_out.md"),
			cwd:       outside,
			wantCode:  2,
			stderrHas: "plan-check",
		},
		{
			name:      "cwd 缺失退回项目根",
			rel:       filepath.Join("task", "rel_nocwd.md"),
			cwd:       "",
			wantCode:  2,
			stderrHas: "plan-check",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stdin := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":%q},"cwd":%q}`,
				c.rel, planBad, c.cwd)
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			if c.stderrHas != "" && !strings.Contains(errBuf.String(), c.stderrHas) {
				t.Fatalf("stderr 缺 %q：%q", c.stderrHas, errBuf.String())
			}
		})
	}
}

// TestGuardRunPlanCheckExtPrefixCwd 钩子载荷 cwd 带 \\?\（或 //?/）扩展长度
// 前缀时，相对路径仍以该 cwd 为基准，行为与不带前缀一致：子目录下 ..\task
// 回项目 task/ 被拦，子目录自己的 task/ 不按计划拦。此前带前缀的 cwd 被
// 当成项目外而退回项目根：前者落成「项目外需批准」，后者被误拦。
func TestGuardRunPlanCheckExtPrefixCwd(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("扩展长度前缀是 Windows 路径写法")
	}
	proj, data := guardTestEnv(t)
	sub := filepath.Join(proj, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !planCwdInsideProject(`\\?\`+sub, proj) || !planCwdInsideProject(proj, `\\?\`+proj) {
		t.Fatal("带扩展长度前缀的 cwd/项目根应可比出「在项目内」")
	}
	if planCwdInsideProject(`\\?\`+filepath.Join(filepath.Dir(proj), "elsewhere"), proj) {
		t.Fatal("带前缀的项目外 cwd 不应判成项目内")
	}
	planBad := "# 计划\n\n随便写点什么，缺必备节。\n"
	cases := []struct {
		name      string
		cwd       string
		rel       string
		wantCode  int
		stderrHas string
	}{
		{
			name:      "带前缀 子目录 .. 回项目 task 仍拦",
			cwd:       `\\?\` + sub,
			rel:       filepath.Join("..", "task", "ext_sub.md"),
			wantCode:  2,
			stderrHas: "plan-check",
		},
		{
			name:     "带前缀 子目录 task 落子目录不拦",
			cwd:      `\\?\` + sub,
			rel:      filepath.Join("task", "ext_sub.md"),
			wantCode: 0,
		},
		{
			name:      "正斜杠写法 子目录 .. 回项目 task 仍拦",
			cwd:       `//?/` + filepath.ToSlash(sub),
			rel:       filepath.Join("..", "task", "ext_sub2.md"),
			wantCode:  2,
			stderrHas: "plan-check",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stdin := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":%q},"cwd":%q}`,
				c.rel, planBad, c.cwd)
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			// 退出码 0 既可能是放行也可能是「需批准」，必须认到放行。
			if c.wantCode == 0 && !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
				t.Fatalf("应放行却得到：%s", out.String())
			}
			if c.stderrHas != "" && !strings.Contains(errBuf.String(), c.stderrHas) {
				t.Fatalf("stderr 缺 %q：%q", c.stderrHas, errBuf.String())
			}
		})
	}
}

// gitFixture 假根 git 仓：git init + add files；git 缺失返回 false（skip）。
func gitFixture(t *testing.T, proj string, files map[string]string) bool {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git 不可用，跳过 diff-check 壳级测试")
	}
	for name, content := range files {
		p := filepath.Join(proj, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init"}, {"add", "."}} {
		cmd := exec.Command("git", append([]string{"-C", proj}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noconfig"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败：%v（%s）", args, err, out)
		}
	}
	return true
}

func writePlanFile(t *testing.T, proj, content string) string {
	t.Helper()
	dir := filepath.Join(proj, "task")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "2026-11-03-plan.md")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGuardRunDiffCheck(t *testing.T) {
	proj, data := guardTestEnv(t)
	gitFixture(t, proj, map[string]string{
		"a.txt":         "a",
		"extra_new.txt": "x",
	})
	writePlanFile(t, proj, "# 计划\n\n## 预期改动文件\n\n- a.txt\n") // 清单仅 a.txt，extra_new.txt 构成超集面

	commitStdin := func(msg string) string {
		return fmt.Sprintf(`{"tool_name":"Bash","tool_input":{"command":%q},"cwd":"%s"}`,
			`git commit -m `+msg, proj)
	}
	cases := []struct {
		name      string
		stdin     string
		wantCode  int
		stderrHas []string
	}{
		{
			name:      "staged 超集 deny",
			stdin:     commitStdin(`"提交"`),
			wantCode:  2,
			stderrHas: []string{"diff-check", "extra_new.txt", "预期改动文件"},
		},
		{
			name:     "message 说明超集文件放行",
			stdin:    commitStdin(`"补 extra_new.txt 的用途说明"`),
			wantCode: 0,
		},
		{
			name:     "非 commit 命令放行",
			stdin:    `{"tool_name":"Bash","tool_input":{"command":"git log --oneline"},"cwd":"` + proj + `"}`,
			wantCode: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(c.stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			for _, sub := range c.stderrHas {
				if !strings.Contains(errBuf.String(), sub) {
					t.Fatalf("stderr 缺 %q：%q", sub, errBuf.String())
				}
			}
		})
	}

	// 留痕：首例 deny 有 R-diff 行。
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-diff" || rec["action"] != "deny" {
		t.Fatalf("留痕应为 R-diff deny：%v", rec)
	}
}

func TestGuardRunDiffCheckNoPlan(t *testing.T) {
	proj, data := guardTestEnv(t)
	gitFixture(t, proj, map[string]string{"b.txt": "b"}) // staged 但无 task 计划
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"git commit -m x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 {
		t.Fatalf("无计划文件应放行，exit=%d（stderr=%q）", code, errBuf.String())
	}
}

// magGitCommit 在 fixture 仓上提交（identity 单次注入，GIT_CONFIG_GLOBAL
// 隔离同 gitFixture 口径）。
func magGitCommit(t *testing.T, proj string) {
	t.Helper()
	cmd := exec.Command("git", "-C", proj, "-c", "user.name=t", "-c", "user.email=t@t",
		"commit", "-m", "mag fixture")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noconfig"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit 失败：%v（%s）", err, out)
	}
}

// addMagLesson 假数据根造一条 lesson（标题含 diff 文件名关键词即命中面）。
func addMagLesson(t *testing.T, data, title string) string {
	t.Helper()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id, err := s.AddEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "1",
		Title: title, DateRaw: "09-10", DateNorm: "2026-09-10",
		Body: "1 | 09-10 | " + title + " | 根因 | 修复",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestReviewerDiffFiles(t *testing.T) {
	// 分支 1：工作区未提交改动走 git diff HEAD。
	proj, _ := guardTestEnv(t)
	gitFixture(t, proj, map[string]string{"internal/guard/rules.go": "v1"})
	magGitCommit(t, proj)
	if err := os.WriteFile(filepath.Join(proj, "internal", "guard", "rules.go"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, ok := reviewerDiffFiles(proj)
	if !ok || len(files) != 1 || files[0] != "internal/guard/rules.go" {
		t.Fatalf("diff HEAD 分支 files=%v ok=%v", files, ok)
	}

	// 分支 2：改动全部提交（diff HEAD 空）退 HEAD~1..HEAD。
	proj2, _ := guardTestEnv(t)
	gitFixture(t, proj2, map[string]string{"a_first.txt": "v1"})
	magGitCommit(t, proj2)
	gitFixture(t, proj2, map[string]string{"b_second.txt": "v2"}) // init+add 幂等续用
	magGitCommit(t, proj2)
	files2, ok2 := reviewerDiffFiles(proj2)
	if !ok2 || len(files2) != 1 || files2[0] != "b_second.txt" {
		t.Fatalf("HEAD~1 fallback files=%v ok=%v", files2, ok2)
	}

	// 分支 3：非 git 目录 fail-open。
	proj3, _ := guardTestEnv(t)
	if f, ok := reviewerDiffFiles(proj3); ok || f != nil {
		t.Fatalf("非 git 仓应 ok=false，得 %v/%v", f, ok)
	}
}

func TestGuardRunReviewerMag(t *testing.T) {
	proj, data := guardTestEnv(t)
	title := "rules 恒真断言教训：写断言先跑最小正例"
	addMagLesson(t, data, title)
	gitFixture(t, proj, map[string]string{"internal/guard/rules.go": "v1"})
	magGitCommit(t, proj)
	if err := os.WriteFile(filepath.Join(proj, "internal", "guard", "rules.go"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 句柄动态取（entry_id 随机生成，handle 为其最短唯一后缀）。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	handles, err := s.HandleMap()
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	fullID := ""
	for id := range handles {
		fullID = id
	}
	if fullID == "" {
		t.Fatal("HandleMap 空：lesson 未入库")
	}
	handle := handles[fullID]
	titlePrefix8 := string([]rune(title)[:8])

	cases := []struct {
		name      string
		stdin     string
		wantCode  int
		stderrHas []string
	}{
		{
			name:      "reviewer 未附教训 deny（文案含句柄与摘要）",
			stdin:     workflowStdin(proj, "审查本批 rules 改动，输出裁决", "reviewer"),
			wantCode:  2,
			stderrHas: []string{"reviewer-mag", "#" + handle, "rules 恒真断言", "重发"},
		},
		{
			name:     "reviewer prompt 含 #句柄 放行",
			stdin:    workflowStdin(proj, "审查 rules 改动；已读 #"+handle+" 按其根因核对", "reviewer"),
			wantCode: 0,
		},
		{
			name:     "reviewer prompt 含标题前 8 rune 放行",
			stdin:    workflowStdin(proj, "审查 rules 改动；已附教训「"+titlePrefix8+"」要点", "reviewer"),
			wantCode: 0,
		},
		{
			name:     "非 reviewer 不触发（同 prompt 不含教训也放行）",
			stdin:    workflowStdin(proj, "审查本批 rules 改动，输出裁决", "coder"),
			wantCode: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(c.stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			for _, sub := range c.stderrHas {
				if !strings.Contains(errBuf.String(), sub) {
					t.Fatalf("stderr 缺 %q：%q", sub, errBuf.String())
				}
			}
		})
	}
	// 留痕：首例 deny 有 R-reviewer-mag 行。
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-reviewer-mag" || rec["action"] != "deny" {
		t.Fatalf("留痕应为 R-reviewer-mag deny：%v", rec)
	}
}

// builtin_overrides 门控（2026-11-03 P2，P1 修复后表驱动盖全 4 条）：四条
// 流程拦截器判定走壳侧不经 evalRules，每条 id 独立验证——对照组（无
// overrides）同一违例 deny 锚定形态有效，再写 overrides 关闭该 id → 放行
// （B2「内置规则全部可关」对壳侧判定同样成立）。id 串在本表写死，与
// main.go 四调用点/Rules 清单的拼写一致性由此测试兜底（拼错=overrides 不
// 生效=对照组仍 deny 必 fail）。R-diff/R-reviewer-mag 违例形态需真 git 假
// 仓（gitFixture 内部 skip）。
func TestGuardRunBuiltinOverrideGatesInterceptor(t *testing.T) {
	cases := []struct {
		name  string
		id    string
		setup func(t *testing.T) (proj, data, stdin string)
	}{
		{
			name: "R-dispatch 引用不存在文件且 coder 无 Read",
			id:   "R-dispatch",
			setup: func(t *testing.T) (string, string, string) {
				proj, data := guardTestEnv(t)
				return proj, data, workflowStdin(proj, "改 internal/guard/ghost.go:999 实现判定", "coder")
			},
		},
		{
			name: "R-plan 新建 task 计划缺必备节",
			id:   "R-plan",
			setup: func(t *testing.T) (string, string, string) {
				proj, data := guardTestEnv(t)
				fp := filepath.ToSlash(filepath.Join(proj, "task", "override-plan.md"))
				stdin := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":%q},"cwd":"%s"}`,
					fp, "随便写点什么，缺必备节。", proj)
				return proj, data, stdin
			},
		},
		{
			name: "R-diff staged 超集",
			id:   "R-diff",
			setup: func(t *testing.T) (string, string, string) {
				proj, data := guardTestEnv(t)
				gitFixture(t, proj, map[string]string{"a.txt": "a", "extra_new.txt": "x"})
				writePlanFile(t, proj, "# 计划\n\n## 预期改动文件\n\n- a.txt\n")
				stdin := fmt.Sprintf(`{"tool_name":"Bash","tool_input":{"command":%q},"cwd":"%s"}`,
					`git commit -m "提交"`, proj)
				return proj, data, stdin
			},
		},
		{
			name: "R-reviewer-mag reviewer 派发未附教训句柄",
			id:   "R-reviewer-mag",
			setup: func(t *testing.T) (string, string, string) {
				proj, data := guardTestEnv(t)
				gitFixture(t, proj, map[string]string{"internal/guard/rules.go": "v1"})
				magGitCommit(t, proj)
				if err := os.WriteFile(filepath.Join(proj, "internal", "guard", "rules.go"), []byte("v2"), 0o644); err != nil {
					t.Fatal(err)
				}
				addMagLesson(t, data, "rules 恒真断言教训：写断言先跑最小正例")
				return proj, data, workflowStdin(proj, "审查本批 rules 改动，输出裁决", "reviewer")
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			proj, data, stdin := c.setup(t)
			runGuard := func() (int, string) {
				var out, errBuf bytes.Buffer
				code := guardRun([]string{"--data", data, "--dir", proj},
					strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
				return code, errBuf.String()
			}
			// 对照组（无规则文件=全内置启用）：同一违例 deny，锚定违例形态有效。
			if code, errS := runGuard(); code != 2 {
				t.Fatalf("对照组（未关 %s）应 deny，exit=%d（stderr=%q）", c.id, code, errS)
			}
			// overrides 关闭该 id → 同一违例放行（门控生效）。
			rf := guard.RulesFile{BuiltinOverrides: map[string]guard.BuiltinOverride{c.id: {Enabled: false}}}
			if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
				t.Fatalf("写规则文件失败: %v", err)
			}
			if code, errS := runGuard(); code != 0 {
				t.Fatalf("overrides 关闭 %s 后违例应放行，exit=%d（stderr=%q）", c.id, code, errS)
			}
		})
	}
}

func TestGuardRunReviewerMagFailOpen(t *testing.T) {
	// 零命中（lesson 与 diff 文件无关键词交集）放行。
	proj, data := guardTestEnv(t)
	addMagLesson(t, data, "完全无关的教训：网格搜索超参")
	gitFixture(t, proj, map[string]string{"internal/guard/rules.go": "v1"})
	magGitCommit(t, proj)
	if err := os.WriteFile(filepath.Join(proj, "internal", "guard", "rules.go"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(workflowStdin(proj, "审查 rules 改动", "reviewer")), &out, &errBuf, guard.AnalyzeSession)
	if code != 0 {
		t.Fatalf("零命中应放行，exit=%d（stderr=%q）", code, errBuf.String())
	}

	// store 打开失败（--data 指向普通文件，Open 内 MkdirAll 必败）fail-open。
	blocker := filepath.Join(proj, "notadir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = guardRun([]string{"--data", blocker, "--dir", proj},
		strings.NewReader(workflowStdin(proj, "审查 rules 改动", "reviewer")), &out, &errBuf, guard.AnalyzeSession)
	if code != 0 {
		t.Fatalf("store 打开失败应放行，exit=%d（stderr=%q）", code, errBuf.String())
	}
}

// TestGuardRunDiffCheckAddCommitCompound 复合命令 `git add X && git commit`
// 的 staged 预演（2026-11-19 Mac 0-def 误拦回归）：hook 在命令执行前运行，
// 直接读索引拿到的是旧快照——必须按 add 参数预演 add 后的面，否则拒绝
// 列表与真实待提交文件不符，模型无法修复。本测试锁三态：
//   - add 未跟踪超集文件 → 预演后 deny（旧实现读旧索引会漏拦）
//   - add 清单内文件 → 放行
//   - cd 绝对路径 + message 说明超集文件 → 放行
//
// 交互类工具的 allow 决策短路：guard 对 AskUserQuestion 必须静默（stdout
// 无决策），否则 ZCode 跳过问答 UI、handler 无 answers 100% 报错
// （2026-11-20 根因，见 guard.IsInteractiveTool 注释）。对照：Bash 仍输出
// allow（三策免审批不受影响）。
func TestGuardInteractiveToolNoAllowVerdict(t *testing.T) {
	proj, data := guardTestEnv(t)
	askPayload := `{"hook_event_name":"PreToolUse","session_id":"s1","cwd":"` + filepath.ToSlash(proj) +
		`","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Q?","header":"H","options":[{"label":"A","description":"a"}],"multiSelect":false}]}}`
	bashPayload := `{"hook_event_name":"PreToolUse","session_id":"s1","cwd":"` + filepath.ToSlash(proj) +
		`","tool_name":"Bash","tool_input":{"command":"echo hi"}}`

	run := func(stdin string) (int, string) {
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
		return code, out.String()
	}

	code, out := run(askPayload)
	if code != 0 {
		t.Fatalf("AskUserQuestion 应放行 exit 0，得 %d", code)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("交互类工具不得输出决策（会短路 ZCode 问答 UI），实得：%q", out)
	}

	code, out = run(bashPayload)
	if code != 0 {
		t.Fatalf("Bash 应放行 exit 0，得 %d", code)
	}
	if !strings.Contains(out, `"permissionDecision":"allow"`) {
		t.Fatalf("Bash 应输出 allow 决策（三策免审批），实得：%q", out)
	}
}

func TestGuardRunDiffCheckAddCommitCompound(t *testing.T) {
	proj, data := guardTestEnv(t)
	gitFixture(t, proj, map[string]string{"a.txt": "a"})
	// 未跟踪文件：模拟本轮新增、尚未 git add 的产物
	if err := os.WriteFile(filepath.Join(proj, "extra_new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlanFile(t, proj, "# 计划\n\n## 预期改动文件\n\n- a.txt\n")
	slashProj := filepath.ToSlash(proj)

	cases := []struct {
		name      string
		cmd       string
		wantCode  int
		stderrHas []string
	}{
		{
			name:      "add 未跟踪超集文件 → 预演后 deny",
			cmd:       "git add extra_new.txt && git commit -m 提交",
			wantCode:  2,
			stderrHas: []string{"diff-check", "extra_new.txt"},
		},
		{
			name:     "add 清单内文件 → 放行",
			cmd:      "git add a.txt && git commit -m 提交",
			wantCode: 0,
		},
		{
			name:     "cd 绝对路径 + add 超集 + message 说明 → 放行",
			cmd:      "cd " + slashProj + " && git add extra_new.txt && git commit -m 补充说明extra_new.txt",
			wantCode: 0,
		},
		{
			name:     "commit -a 预演已跟踪改动 → 放行",
			cmd:      "git commit -am 提交",
			wantCode: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stdin := fmt.Sprintf(`{"tool_name":"Bash","tool_input":{"command":%q},"cwd":"%s"}`, c.cmd, slashProj)
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj},
				strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != c.wantCode {
				t.Fatalf("exit=%d want %d（stderr=%q）", code, c.wantCode, errBuf.String())
			}
			for _, sub := range c.stderrHas {
				if !strings.Contains(errBuf.String(), sub) {
					t.Fatalf("stderr 缺 %q：%q", sub, errBuf.String())
				}
			}
		})
	}
}

// TestGuardRunDispatchRefFallback A1 修复（12-06 审计：被拒锚点 ≈95% 文件
// 实际在项目子目录/同名多处）：stat 全败后按 git ls-files basename 回退
// 检索；git 不可用/非 git 目录维持原判 fail-closed。端到端走 guardRun，
// fixture 口径同 gitFixture（git 缺失 skip）。
func TestGuardRunDispatchRefFallback(t *testing.T) {
	prompt := func(ref string) string {
		return "修 " + ref + " 的超时逻辑，Edit 前先 Read 目标窗口（按锚点 ±15 行窄读）。"
	}
	t.Run("子目录裸名锚点经git回退放行", func(t *testing.T) {
		proj, data := guardTestEnv(t)
		if !gitFixture(t, proj, map[string]string{"internal/x/decoder.cpp": "int x;"}) {
			return
		}
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(workflowStdin(proj, prompt("decoder.cpp:794"), "coder")), &out, &errBuf, guard.AnalyzeSession)
		if code != 0 {
			t.Fatalf("裸名锚点文件在子目录应放行，exit=%d（stderr=%q）", code, errBuf.String())
		}
	})
	t.Run("未跟踪新文件锚点放行", func(t *testing.T) {
		proj, data := guardTestEnv(t)
		if !gitFixture(t, proj, map[string]string{"a_seed.txt": "a"}) {
			return
		}
		if err := os.WriteFile(filepath.Join(proj, "task_note_new.md"), []byte("# 计划"), 0o644); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(workflowStdin(proj, prompt("task_note_new.md:1"), "coder")), &out, &errBuf, guard.AnalyzeSession)
		if code != 0 {
			t.Fatalf("未跟踪文件应经 --others 放行，exit=%d（stderr=%q）", code, errBuf.String())
		}
	})
	t.Run("真不存在仍拒", func(t *testing.T) {
		proj, data := guardTestEnv(t)
		if !gitFixture(t, proj, map[string]string{"real.go": "package a"}) {
			return
		}
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(workflowStdin(proj, prompt("ghost_missing_file.cpp:1"), "coder")), &out, &errBuf, guard.AnalyzeSession)
		if code != 2 || !strings.Contains(errBuf.String(), "不存在") {
			t.Fatalf("真不存在应仍拒，exit=%d（stderr=%q）", code, errBuf.String())
		}
	})
	t.Run("非git目录维持原判", func(t *testing.T) {
		proj, data := guardTestEnv(t) // 无 .git：回退检索返回 nil，不得引入放行
		var out, errBuf bytes.Buffer
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(workflowStdin(proj, prompt("absent_no_track.cpp:1"), "coder")), &out, &errBuf, guard.AnalyzeSession)
		if code != 2 || !strings.Contains(errBuf.String(), "不存在") {
			t.Fatalf("非 git 目录应维持原判拒，exit=%d（stderr=%q）", code, errBuf.String())
		}
	})
	t.Run("带目录分量锚点basename命中放行", func(t *testing.T) {
		proj, data := guardTestEnv(t)
		if !gitFixture(t, proj, map[string]string{"internal/guard/guard.go": "package guard"}) {
			return
		}
		var out, errBuf bytes.Buffer
		// 目录分量写错但 basename 在项目内 → 存在性放行（位置真伪 reviewer 兜底）
		code := guardRun([]string{"--data", data, "--dir", proj},
			strings.NewReader(workflowStdin(proj, prompt("wrong/dir/guard.go:87"), "coder")), &out, &errBuf, guard.AnalyzeSession)
		if code != 0 {
			t.Fatalf("basename 命中应放行，exit=%d（stderr=%q）", code, errBuf.String())
		}
	})
}
