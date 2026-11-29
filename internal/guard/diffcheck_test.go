// diff-check 纯函数表驱动测试（批次 3）：git commit 子命令判定（含全局旗/
// 误判反例）、计划清单解析、staged 超集三态（子集放行/超集 deny/message 豁免）。

package guard

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestIsGitCommitCmd(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"git commit -m fix", true},
		{`git commit -m "feat: x"`, true},
		{"git -C sub commit -m x", true},
		{"git -c core.quotepath=false commit -m x", true},
		{"git --no-pager commit -m x", true},
		{"cd a && git commit -m x", true},
		{"git add . && git commit -m x", true},
		{"git log --grep commit", false},             // --grep 的值含 commit，非子命令
		{"git diff HEAD commit", false},              // diff 子命令后位置参数
		{`echo "git commit -m x"`, false},            // 引号字面量不触发
		{"echo git commit -m x", false},              // 裸字面量：echo 参数非真调用（P2）
		{"echo git commit && git commit -m y", true}, // echo 豁免不跨段，第二段照拦
		{"echo git commit | head", false},            // echo 豁免同段管道形态
		{"git status", false},
		{"git commitlog", false}, // 子命令精确匹配
		{"", false},
	}
	for _, c := range cases {
		if got := IsGitCommitCmd(c.cmd); got != c.want {
			t.Fatalf("IsGitCommitCmd(%q)=%v want %v", c.cmd, got, c.want)
		}
	}
}

func TestExtractCommitMessage(t *testing.T) {
	cases := []struct {
		cmd, want string
	}{
		{`git commit -m "fix: guard"`, "fix: guard"},
		{`git commit -m fix`, "fix"},
		{`git commit --message=direct`, "direct"},
		{`git commit -m a -m b`, "a\nb"}, // 多 -m 拼接（git 语义为多段）
		{"git commit", ""},
	}
	for _, c := range cases {
		if got := ExtractCommitMessage(c.cmd); got != c.want {
			t.Fatalf("ExtractCommitMessage(%q)=%q want %q", c.cmd, got, c.want)
		}
	}
}

func TestParsePlanExpectedFiles(t *testing.T) {
	plan := "# 计划\n\n## 预期改动文件\n\n- internal/a/b.go\n- 新建: internal/a/c.go\n- 新建：d.md（三拦截器文档）\n- \n\n## 验收标准\n\n- `go test` 绿\n"
	got := ParsePlanExpectedFiles(plan)
	want := []string{"internal/a/b.go", "internal/a/c.go", "d.md"}
	if len(got) != len(want) {
		t.Fatalf("清单不符：want %v got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("清单[%d] 不符：want %q got %q", i, want[i], got[i])
		}
	}
	if got := ParsePlanExpectedFiles("# 计划\n\n## 验收标准\n- x"); got != nil {
		t.Fatalf("无预期改动文件节应返回空，得 %v", got)
	}
}

func TestDiffExtraFiles(t *testing.T) {
	// allowed 语义=已解析清单（「新建:」前缀由 ParsePlanExpectedFiles 剥，
	// DiffExtraFiles 收纯路径）。
	allowed := []string{"internal/a/b.go", "task/x.md", "cmd/zb/main.go"}
	// 子集：全在清单内 → 空（放行）。
	if got := DiffExtraFiles([]string{"internal/a/b.go", "task/x.md"}, allowed, ""); len(got) != 0 {
		t.Fatalf("子集应放行，得 %v", got)
	}
	// 超集：staged 多出文件 → 列出（deny）。
	got := DiffExtraFiles([]string{"internal/a/b.go", "extra_new.go"}, allowed, "")
	if len(got) != 1 || got[0] != "extra_new.go" {
		t.Fatalf("超集判定不符：want [extra_new.go] got %v", got)
	}
	// message 豁免：超集文件 basename 出现在 commit message → 放行。
	if got := DiffExtraFiles([]string{"extra_new.go"}, allowed, "extra_new.go: 补充说明用途"); len(got) != 0 {
		t.Fatalf("message 豁免应放行，得 %v", got)
	}
	// message 豁免大小写不敏感（2026-11-26 实测两轮误拦：message 写大写
	// `README.md`、归一后 basename 是小写 `readme.md`；stem 同理）。
	if got := DiffExtraFiles([]string{"readme.md"}, allowed, "Update README.md: 补 matcher 说明"); len(got) != 0 {
		t.Fatalf("大小写不敏感豁免应放行，得 %v", got)
	}
	if got := DiffExtraFiles([]string{"docs/guide.md"}, allowed, "update the GUIDE for install"); len(got) != 0 {
		t.Fatalf("stem 大小写不敏感豁免应放行，得 %v", got)
	}
	// 后缀容错：清单写仓库相对路径、staged 亦相对（同形）直接命中；绝对/相对混写走后缀。
	if got := DiffExtraFiles([]string{"cmd/zb/main.go"}, []string{"F:/repo/cmd/zb/main.go"}, ""); len(got) != 0 {
		t.Fatalf("后缀容错应命中，得 %v", got)
	}
	// 反斜杠归一：清单 Windows 形态。
	if got := DiffExtraFiles([]string{"cmd/zb/main.go"}, []string{`cmd\zb\main.go`}, ""); len(got) != 0 {
		t.Fatalf("反斜杠归一应命中，得 %v", got)
	}
	// deny 文案 ≤4000 rune 且含两出口指引。
	r := DiffDenyReason([]string{"extra_new.go"}, "F:/repo/task/plan.md")
	if len([]rune(r)) > reasonMaxRunes || !strings.Contains(r, "预期改动文件") || !strings.Contains(r, "commit message") {
		t.Fatalf("deny 文案不符：%q", r)
	}
}

func TestDiffExtraFilesExemptions(t *testing.T) {
	// 2026-11-18 两豁免（Mac 0-def 四连误拦根治）：
	// task/ 自提交豁免 + message 匹配放宽（stem/父目录名 ≥3 字符）。
	// 场景原型=Mac 留痕：allowed 清单不含计划自身与产物目录。

	// task/ 根前缀豁免（16:15 形态：git add task/ 提交计划/进度文件）。
	if got := DiffExtraFiles([]string{"task/2026-11-18-R-diff豁免出口修复.md"}, nil, ""); len(got) != 0 {
		t.Fatalf("task/ 根前缀应豁免，得 %v", got)
	}
	// task/ 父路径形态（projRoot 为仓库子目录时 git 输出带前缀）。
	if got := DiffExtraFiles([]string{"sub/dir/task/x.md"}, nil, ""); len(got) != 0 {
		t.Fatalf("task/ 父路径应豁免，得 %v", got)
	}
	// stem 豁免（16:18 形态：message 写 key_start，文件 key_start.png）。
	if got := DiffExtraFiles([]string{"anime-studio/episodes/E01/shots/S004/key_start.png"}, nil, "feat: S004 空镜（key_start/key_end/video.mp4）"); len(got) != 0 {
		t.Fatalf("stem 匹配应豁免，得 %v", got)
	}
	// 父目录名豁免（staged 整目录产物，message 提及目录名）。
	if got := DiffExtraFiles([]string{"anime-studio/episodes/E01/shots/S004/frames_strip/f1.png"}, nil, "feat: frames_strip 全量产物"); len(got) != 0 {
		t.Fatalf("父目录名匹配应豁免，得 %v", got)
	}
	// basename 全名豁免保持（既有行为回归）。
	if got := DiffExtraFiles([]string{"extra_new.go"}, nil, "说明 extra_new.go 用途"); len(got) != 0 {
		t.Fatalf("basename 全名应豁免，得 %v", got)
	}
	// 短 stem 门槛：ab（2 字符）不触发豁免（message 恰含英文常用词 ab）。
	if got := DiffExtraFiles([]string{"x/ab.png"}, nil, "message 恰好含 ab 一词"); len(got) != 1 {
		t.Fatalf("短 stem 不得豁免，得 %v", got)
	}
	// 短目录名同理：xx（2 字符）不触发。
	if got := DiffExtraFiles([]string{"a/xx/f.png"}, nil, "说明 xx 产物"); len(got) != 1 {
		t.Fatalf("短目录名不得豁免，得 %v", got)
	}
	// 真超集仍拦：staged 超清单且 message 无任何名形说明（R-diff 主业不漏）。
	if got := DiffExtraFiles([]string{"src/leak.cpp"}, []string{"src/ok.go"}, "feat: 产物一批"); len(got) != 1 || got[0] != "src/leak.cpp" {
		t.Fatalf("真超集应仍拦，得 %v", got)
	}
	// $(cat) 字面量形态维持拦截（#249a 定案：提取到的是命令替换文本非文件名）。
	if got := DiffExtraFiles([]string{"task2/x.md", "src/a.go"}, []string{"src/a.go"}, "$(cat tmp/commit_msg.txt)"); len(got) != 1 || got[0] != "task2/x.md" {
		t.Fatalf("$(cat) 形态 task2/ 应仍拦（非 task/ 目录），得 %v", got)
	}
	// 空 message 恒不豁免（既有行为回归）。
	if got := DiffExtraFiles([]string{"src/leak.cpp"}, []string{"src/ok.go"}, ""); len(got) != 1 {
		t.Fatalf("空 message 不得豁免，得 %v", got)
	}
}

// TestExtractGitAddSpecs 复合命令 add 参数面解析（2026-11-19 旧快照误拦
// 修复的纯函数层）：路径/全仓/仅跟踪三态 + 交互式拒绝预演。
func TestExtractGitAddSpecs(t *testing.T) {
	cases := []struct {
		cmd       string
		wantN     int
		wantPaths []string
		wantAll   bool
		wantUpd   bool
		wantOK    bool
	}{
		{"git add a.txt b.txt && git commit -m x", 1, []string{"a.txt", "b.txt"}, false, false, true},
		{"git add -A && git commit -m x", 1, nil, true, false, true},
		{"git add --all && git commit -m x", 1, nil, true, false, true},
		{"git add -u && git commit -m x", 1, nil, false, true, true},
		{"git add -p && git commit -m x", 0, nil, false, false, false},
		{"git add --patch && git commit", 0, nil, false, false, false},
		{"cd /tmp/p && git add src/ && git commit -m x", 1, []string{"src/"}, false, false, true},
		{"git commit -m x", 0, nil, false, false, true},
		{"git add 'a b.txt' && git commit -m x", 1, []string{"a b.txt"}, false, false, true},
	}
	for _, c := range cases {
		specs, ok := ExtractGitAddSpecs(c.cmd)
		if ok != c.wantOK || len(specs) != c.wantN {
			t.Fatalf("ExtractGitAddSpecs(%q)=(%v,%v) want n=%d ok=%v", c.cmd, specs, ok, c.wantN, c.wantOK)
		}
		if c.wantN == 0 {
			continue
		}
		s := specs[0]
		if s.All != c.wantAll || s.Update != c.wantUpd {
			t.Fatalf("%q flags all=%v upd=%v want all=%v upd=%v", c.cmd, s.All, s.Update, c.wantAll, c.wantUpd)
		}
		if len(s.Paths) != len(c.wantPaths) {
			t.Fatalf("%q paths=%v want %v", c.cmd, s.Paths, c.wantPaths)
		}
		for i := range c.wantPaths {
			if s.Paths[i] != c.wantPaths[i] {
				t.Fatalf("%q paths[%d]=%q want %q", c.cmd, i, s.Paths[i], c.wantPaths[i])
			}
		}
	}
}

// TestExtractGitCommitAll commit -a 识别：-am 粘连命中，-ma（消息值 a）与
// --amend 不误判。
func TestExtractGitCommitAll(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"git commit -a -m x", true},
		{"git commit -am 提交", true},
		{"git commit --all -m x", true},
		{"git -c core.x=y commit -am x", true},
		{"git commit -m x", false},
		{"git commit -ma", false}, // -m 带值 a：消息，不是 --all
		{"git commit --amend", false},
		{"git add -A && git commit -m x", false},
	}
	for _, c := range cases {
		if got := ExtractGitCommitAll(c.cmd); got != c.want {
			t.Fatalf("ExtractGitCommitAll(%q)=%v want %v", c.cmd, got, c.want)
		}
	}
}

// TestExtractCDDir cd 目标解析三态：绝对路径可用 / 相对不可预演 / 无 cd。
func TestExtractCDDir(t *testing.T) {
	absDir := filepath.ToSlash(t.TempDir()) // 平台无关的绝对路径样本
	if dir, found, ok := ExtractCDDir("cd " + absDir + " && git add x && git commit -m y"); dir != filepath.Clean(absDir) || !found || !ok {
		t.Fatalf("绝对 cd=(%q,%v,%v) want %q", dir, found, ok, filepath.Clean(absDir))
	}
	if _, found, ok := ExtractCDDir("cd rel/proj && git commit -m y"); !found || ok {
		t.Fatalf("相对 cd 应 found=true ok=false，得 found=%v ok=%v", found, ok)
	}
	if _, found, ok := ExtractCDDir("git commit -m y"); found || !ok {
		t.Fatalf("无 cd 应 found=false ok=true，得 found=%v ok=%v", found, ok)
	}
}
