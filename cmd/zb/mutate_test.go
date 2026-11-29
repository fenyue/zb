package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mutGitFixture 建零真实环境假 git 仓库（git init+本地身份+首提交），
// 返回仓库目录。零真实环境纪律：全部落 t.TempDir，绝不触碰本仓工作区
// （与 guard_workflow_test.go 的 gitFixture 同族但签名/职责不同，mut
// 前缀避撞包内符号）。
func mutGitFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	mutGitRun(t, dir, "init")
	mutGitRun(t, dir, "config", "user.email", "t@example.com")
	mutGitRun(t, dir, "config", "user.name", "t")
	for name, content := range files {
		mutWriteFile(t, dir, name, content)
	}
	mutGitRun(t, dir, "add", "-A")
	mutGitRun(t, dir, "commit", "-m", "init")
	return dir
}

func mutGitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func mutWriteFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mutReadFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mutStatus(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "status", "--porcelain", "--", "*.go")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	return string(out)
}

// 主场景：工作区新增含 == 的 Eq 函数（唯一候选点）+ 覆盖它的未提交测试
// ——变异翻转 ==→!= 后测试必红 → captured；跑完文件字节恢复原样、
// git status 无新脏行。单一候选点+固定种子保证确定性（不赌洗牌顺序）。
func TestMutateCapturedAndRestore(t *testing.T) {
	dir := mutGitFixture(t, map[string]string{
		"go.mod":      "module mutfix\n\ngo 1.21\n",
		"foo.go":      "package mutfix\n\nfunc Base(a int) int { return a + 1 }\n",
		"foo_test.go": "package mutfix\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {\n\tif Base(1) != 2 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
	})
	// 工作区未提交改动：foo.go 增 Eq（含 ==）；foo_test.go 增 TestEq
	//（_test.go 改动不进候选点，但 go test 时参与编译执行）。
	const wantFoo = "package mutfix\n\nfunc Base(a int) int { return a + 1 }\n\nfunc Eq(a int) bool { return a == 1 }\n"
	mutWriteFile(t, dir, "foo.go", wantFoo)
	mutWriteFile(t, dir, "foo_test.go",
		"package mutfix\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {\n\tif Base(1) != 2 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n\nfunc TestEq(t *testing.T) {\n\tif !Eq(1) {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n")
	statusBefore := mutStatus(t, dir)
	t.Chdir(dir) // mutateRun 从进程 cwd 探测 git/diff，必须切进假仓库

	var out bytes.Buffer
	if code := mutateRun([]string{"--n", "1", "--seed", "7", "--pkgs", "./..."}, &out, &out); code != 0 {
		t.Fatalf("code=%d out=%s", code, out.String())
	}
	got := out.String()
	// 断言逐点判定形态（含判定备注），不能用裸 "ESCAPED"——汇总行
	// 「ESCAPED 0」恒存在，裸字面量断言必假阴。
	if !strings.Contains(got, "captured（测试变红）") || strings.Contains(got, "ESCAPED（测试仍绿）") {
		t.Fatalf("want captured-only, out=%s", got)
	}
	if !strings.Contains(got, "逃逸率 0/1") {
		t.Fatalf("want 逃逸率 0/1, out=%s", got)
	}
	// 恢复校验：字节级还原 + git status 前后一致（无本命令引入的脏文件）。
	if gotFoo := mutReadFile(t, dir, "foo.go"); gotFoo != wantFoo {
		t.Fatalf("文件未恢复原样:\n%s", gotFoo)
	}
	if statusAfter := mutStatus(t, dir); statusAfter != statusBefore {
		t.Fatalf("git status 漂移:\nbefore=%q\nafter=%q", statusBefore, statusAfter)
	}
	// 日志名含 nPoint 与 seed（2026-11-03 P2：不同 seed 复跑互不覆盖）。
	if _, err := os.Stat(filepath.Join(dir, "tmp", "mutate-n1-seed7.log")); err != nil {
		t.Fatalf("测试日志未落盘: %v", err)
	}
}

// 逃逸场景：新增无测试覆盖的 Dead 函数（含 >）——翻转后测试仍绿 →
// ESCAPED、逃逸率 1/1，且文件同样恢复原样。
func TestMutateEscapedAndRestore(t *testing.T) {
	dir := mutGitFixture(t, map[string]string{
		"go.mod":      "module mutfix\n\ngo 1.21\n",
		"bar.go":      "package mutfix\n\nfunc Base(a int) int { return a + 1 }\n",
		"bar_test.go": "package mutfix\n\nimport \"testing\"\n\nfunc TestBase(t *testing.T) {\n\tif Base(1) != 2 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n",
	})
	const wantBar = "package mutfix\n\nfunc Base(a int) int { return a + 1 }\n\nfunc Dead(a int) bool { return a > 0 }\n"
	mutWriteFile(t, dir, "bar.go", wantBar)
	statusBefore := mutStatus(t, dir)
	t.Chdir(dir) // 同 captured 用例：mutateRun 从进程 cwd 探测 git/diff

	var out bytes.Buffer
	if code := mutateRun([]string{"--n", "1", "--seed", "3", "--pkgs", "./..."}, &out, &out); code != 0 {
		t.Fatalf("code=%d out=%s", code, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "ESCAPED（测试仍绿）") || !strings.Contains(got, "逃逸率 1/1") {
		t.Fatalf("want ESCAPED+逃逸率 1/1, out=%s", got)
	}
	if gotBar := mutReadFile(t, dir, "bar.go"); gotBar != wantBar {
		t.Fatalf("文件未恢复原样:\n%s", gotBar)
	}
	if statusAfter := mutStatus(t, dir); statusAfter != statusBefore {
		t.Fatalf("git status 漂移:\nbefore=%q\nafter=%q", statusBefore, statusAfter)
	}
}

// parseDiffPoints 行号映射锁定：多 hunk、单行替换（-N +M）、删除行混合
// 场景下候选点行号必须与新文件实际行号一致。回归锁两个实修过的坑：
// 「+」行先取当前行号再自增（先加会整体 +1）、「-」行不推进计数（推进
// 则每个删除行再 +1——两坑同存时实测整体偏 +2）。
func TestParseDiffPointsLineMapping(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"index 111..222 100644",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -10,0 +11,2 @@ func f() {",
		"+c := a == b",
		"+d := x < y",
		"@@ -20 +22 @@ func g() {",
		"-old := z != 1",
		"+new := z != 1",
		"@@ -30,2 +33,3 @@ func h() {",
		"-drop1 := 1",
		"-drop2 := 2",
		"+keep := w > v",
		"+more := 1",
		"+last := p <= q",
		"@@ -40,0 +41,1 @@",
		"+tail := a >= b",
		"\\ No newline at end of file",
		"diff --git a/a_test.go b/a_test.go",
		"--- a/a_test.go",
		"+++ b/a_test.go",
		"@@ -1,2 +1,3 @@",
		"+if x == x {",
		"",
	}, "\n")
	pts := parseDiffPoints(diff)
	want := []mutPoint{
		{File: "a.go", Line: 11},
		{File: "a.go", Line: 12},
		{File: "a.go", Line: 22},
		{File: "a.go", Line: 33},
		{File: "a.go", Line: 35},
		{File: "a.go", Line: 41},
	}
	if len(pts) != len(want) {
		t.Fatalf("点数 want %d got %d: %+v", len(want), len(pts), pts)
	}
	for i, w := range want {
		if pts[i].File != w.File || pts[i].Line != w.Line {
			t.Errorf("点[%d] want %s:%d got %s:%d", i, w.File, w.Line, pts[i].File, pts[i].Line)
		}
	}
}

// 边界：非 git 目录 → 报「无改动可变异」恒 exit 0；坏 flag → exit 2。
// t.Chdir 必须：mutateRun 从进程 cwd 探测 git，不切走会在真实仓库上跑
// diff（零真实环境纪律红线）。
func TestMutateBoundaries(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	var out bytes.Buffer
	if code := mutateRun(nil, &out, &out); code != 0 {
		t.Fatalf("非 git 目录应 exit 0, got %d", code)
	}
	if !strings.Contains(out.String(), "无改动可变异") {
		t.Fatalf("want 无改动可变异, out=%s", out.String())
	}
	if code := mutateRun([]string{"--bogus"}, &out, &out); code != 2 {
		t.Fatalf("坏 flag 应 exit 2, got %d", code)
	}
	if code := mutateRun([]string{"--n", "0"}, &out, &out); code != 2 {
		t.Fatalf("--n 0 应 exit 2, got %d", code)
	}
}

// findCmpOp 词法口径（2026-11-03 P2 批）：字符串段与行注释内的比较符不算
// 真候选（防假 ESCAPED）；URL 形态 https:// 两级斜杠不误截；裸比较正常命中。
func TestFindCmpOpLexical(t *testing.T) {
	cases := []struct {
		line   string
		wantOK bool
	}{
		{`x := "a>b"`, false},                     // 字符串内比较符不算
		{`x := "a\"b>c"`, false},                  // 转义引号内的比较符不算
		{`x := a // > b`, false},                  // 行注释尾整段忽略
		{`url := "https://x"`, false},             // URL 形态不误截（无候选即无命中）
		{`u := "https://x" > 1`, true},            // 字符串内 // 不截断其后有效区
		{`x := a > b`, true},                      // 裸比较正常命中
		{`if a == b && c < d`, true},              // 多运算符取首个（既有形态回归）
		{`p := a > b // https://x`, true},         // 注释在候选点之后不影响命中
		{`s := "unclosed >`, false},               // 未闭合字符串整段掩掉
		{`v := map[string]int{"a": 1} > 0`, true}, // 闭引号后有效区命中
	}
	for _, c := range cases {
		_, _, _, got := findCmpOp(c.line)
		if got != c.wantOK {
			t.Fatalf("findCmpOp(%q) ok=%v want %v", c.line, got, c.wantOK)
		}
	}
}
