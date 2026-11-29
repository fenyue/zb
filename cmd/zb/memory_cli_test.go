// memory_cli_test.go：zb memory compact 命令级测试（2026-11-28 记忆治理 B）。
// 覆盖：dry-run 不改文件、真实压缩后变小+备份+归档、连跑幂等（changed:false）、
// 当前项目 pid 精确选择、参数错误退出码。全部走假 HOME，零真实环境。

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// memoryCLIFixture 构造 ≥26,000 字符 MEMORY.md 索引（同 internal/memory 夹具
// 形态：3 条同 file 重复 + 2 条失效标记 + 1 条超长 hook）。
func memoryCLIFixture(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("# MEMORY.md\n\n## 活跃任务与待拍板\n")
	b.WriteString("- [重复主题 旧](dup-topic.md) — 旧内容 AAA\n")
	b.WriteString("- [重复主题 中](dup-topic.md) — 中间内容 BBB\n")
	b.WriteString("- [重复主题 新](dup-topic.md) — 最新内容-保留我\n")
	b.WriteString("- [旧方案（已退役）](retired-a.md) — 旧实现细节\n")
	b.WriteString("- [普通标题](retired-b.md) — 该方案已删除，不再使用\n")
	b.WriteString("- [超长条目](long-hook.md) — " + strings.Repeat("超长说明", 200) + "\n")
	for i := 0; utf8.RuneCountInString(b.String()) < 26000; i++ {
		if i > 400 {
			t.Fatalf("夹具构建未收敛（i=%d）", i)
		}
		b.WriteString(fmt.Sprintf("- [填充条目 %03d](fill-%03d.md) — %s\n", i, i, strings.Repeat("可读记忆正文", 15)))
	}
	b.WriteString("\n## 归档\n- [archived-index-2026-11-20.md](archived-index-2026-11-20.md)\n")
	return b.String()
}

// memoryTestReport 是 --json 输出解码形态（与 internal/memory.Report 的 tag 对齐）。
type memoryTestReport struct {
	Path              string `json:"path"`
	BeforeChars       int    `json:"before_chars"`
	AfterChars        int    `json:"after_chars"`
	BeforeLines       int    `json:"before_lines"`
	AfterLines        int    `json:"after_lines"`
	RemovedDuplicates int    `json:"removed_duplicates"`
	Retired           int    `json:"retired"`
	OverlongArchived  int    `json:"overlong_archived"`
	TailArchived      int    `json:"tail_archived"`
	Changed           bool   `json:"changed"`
	ArchiveName       string `json:"archive_name"`
}

// TestMemoryCompactCLIEndToEnd 验收 4/5/6：dry-run → 真压缩 → 幂等。
func TestMemoryCompactCLIEndToEnd(t *testing.T) {
	home := t.TempDir()
	memDir := filepath.Join(home, ".zcode", "cli", "memories", "projects", "testproj-0000000000000000", "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("建假记忆目录: %v", err)
	}
	path := filepath.Join(memDir, "MEMORY.md")
	content := memoryCLIFixture(t)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写夹具: %v", err)
	}

	// ① dry-run --json：合法 JSON、字符数口径、文件与目录零写入、rc 0。
	var rc int
	var out string
	out = captureStdout(t, func() {
		rc = cmdMemory([]string{"compact", "--home", home, "--dry-run", "--json"})
	})
	if rc != 0 {
		t.Fatalf("dry-run rc=%d（期望 0）", rc)
	}
	var rep memoryTestReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("--json 输出不是合法 JSON: %v\n%s", err, out)
	}
	if rep.BeforeChars < 26000 || rep.BeforeChars > 26300 {
		t.Fatalf("BeforeChars=%d（期望 26000 左右）", rep.BeforeChars)
	}
	if rep.AfterChars > 24000 {
		t.Fatalf("dry-run AfterChars=%d 超目标 24000", rep.AfterChars)
	}
	if !rep.Changed {
		t.Fatalf("26K 夹具 dry-run 应报告将压缩")
	}
	if rep.RemovedDuplicates != 2 || rep.Retired != 1 || rep.OverlongArchived != 1 {
		t.Fatalf("动作计数不符: dup=%d retired=%d overlong=%d",
			rep.RemovedDuplicates, rep.Retired, rep.OverlongArchived)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != content {
		t.Fatalf("dry-run 改动了文件（err=%v）", err)
	}
	if baks, _ := filepath.Glob(path + ".bak-*"); len(baks) != 0 {
		t.Fatalf("dry-run 不应产生备份: %v", baks)
	}
	if arcs, _ := filepath.Glob(filepath.Join(memDir, "archived-index-*.md")); len(arcs) != 0 {
		t.Fatalf("dry-run 不应产生归档: %v", arcs)
	}

	// ② 真实压缩：字符变小 ≤24000，备份存在，归档含超长条目，重复只剩一条。
	out = captureStdout(t, func() {
		rc = cmdMemory([]string{"compact", "--home", home})
	})
	if rc != 0 {
		t.Fatalf("压缩 rc=%d（期望 0）: %s", rc, out)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读压缩后文件: %v", err)
	}
	afterChars := utf8.RuneCountInString(string(got))
	if afterChars > 24000 {
		t.Fatalf("压缩后 %d 字符仍超 24000", afterChars)
	}
	if len(got) >= len(content) {
		t.Fatalf("压缩后字节数未变小: %d → %d", len(content), len(got))
	}
	if !strings.Contains(string(got), "最新内容-保留我") || strings.Count(string(got), "dup-topic.md") != 1 {
		t.Fatalf("重复条目未按「只留最后一条」处理")
	}
	if !strings.Contains(string(got), "- ~~旧方案（已退役）~~（已退役，见") {
		t.Fatalf("失效条目未变成一行标记")
	}
	if strings.Contains(string(got), "- ~~普通标题~~") || !strings.Contains(string(got), "该方案已删除") {
		t.Fatalf("hook 提到已删除不应整条退役（只认标题括注）")
	}
	baks, _ := filepath.Glob(path + ".bak-*")
	if len(baks) != 1 {
		t.Fatalf("应有 1 个备份，实际 %d", len(baks))
	}
	if bak, err := os.ReadFile(baks[0]); err != nil || string(bak) != content {
		t.Fatalf("备份应保存压缩前全文（err=%v）", err)
	}
	arcs, _ := filepath.Glob(filepath.Join(memDir, "archived-index-*.md"))
	if len(arcs) != 1 {
		t.Fatalf("应有 1 个归档文件，实际 %d", len(arcs))
	}
	arc, err := os.ReadFile(arcs[0])
	if err != nil {
		t.Fatalf("读归档: %v", err)
	}
	if !strings.Contains(string(arc), "[超长条目](long-hook.md)") {
		t.Fatalf("归档文件缺超长条目原行: %s", arc)
	}
	if filepath.Base(arcs[0]) != rep.ArchiveName {
		t.Fatalf("归档文件名与报错不一致: %s vs %s", filepath.Base(arcs[0]), rep.ArchiveName)
	}

	// ③ 再跑一次：changed:false、文件不变、备份/归档不新增。
	out = captureStdout(t, func() {
		rc = cmdMemory([]string{"compact", "--home", home, "--json"})
	})
	if rc != 0 {
		t.Fatalf("二次压缩 rc=%d（期望 0）", rc)
	}
	var rep2 memoryTestReport
	if err := json.Unmarshal([]byte(out), &rep2); err != nil {
		t.Fatalf("二次 --json 非法: %v\n%s", err, out)
	}
	if rep2.Changed {
		t.Fatalf("二次压缩应 changed=false: %+v", rep2)
	}
	got2, err := os.ReadFile(path)
	if err != nil || string(got2) != string(got) {
		t.Fatalf("二次压缩改动了文件（err=%v）", err)
	}
	if baks2, _ := filepath.Glob(path + ".bak-*"); len(baks2) != 1 {
		t.Fatalf("二次压缩不应新增备份，实际 %d", len(baks2))
	}
}

// TestMemoryCompactsCurrentProjectPID 多项目只处理当前项目（pid 由工作目录
// 向上回溯匹配 ZCode 记忆目录名）。
func TestMemoryCompactCLIPicksCurrentProject(t *testing.T) {
	root := memoryRepoRoot(t)
	pid := memoryProjectID(root)
	if pid == "" {
		t.Fatalf("当前项目 pid 为空")
	}
	home := t.TempDir()
	write := func(dir, name, body string) string {
		full := filepath.Join(home, ".zcode", "cli", "memories", "projects", dir, "memory")
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatalf("建目录: %v", err)
		}
		p := filepath.Join(full, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("写文件: %v", err)
		}
		return p
	}
	curPath := write(pid, "MEMORY.md", "# MEMORY.md\n- [当前](a.md) — 当前项目内容\n")
	otherPath := write("other-0000000000000000", "MEMORY.md", "# MEMORY.md\n- [别的](b.md) — 别的项目内容\n")

	var rc int
	out := captureStdout(t, func() {
		rc = cmdMemory([]string{"compact", "--home", home, "--dry-run", "--json"})
	})
	if rc != 0 {
		t.Fatalf("rc=%d（期望 0）: %s", rc, out)
	}
	var rep memoryTestReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("JSON 非法: %v\n%s", err, out)
	}
	if rep.Path != curPath {
		t.Fatalf("应只处理当前项目 %s，实际 %s", curPath, rep.Path)
	}
	if other, _ := os.ReadFile(otherPath); !strings.Contains(string(other), "别的项目内容") {
		t.Fatalf("其他项目文件被改动")
	}
}

// TestMemoryCompactCLIParams 参数/路径错误一律 rc 2（不写盘）。
func TestMemoryCompactCLIParams(t *testing.T) {
	home := t.TempDir()
	cases := []struct {
		name string
		args []string
	}{
		{"无子命令", nil},
		{"未知子命令", []string{"unknown"}},
		{"target 非正", []string{"compact", "--home", home, "--target", "0"}},
		{"多余位置参数", []string{"compact", "--home", home, "extra"}},
		{"显式文件不存在", []string{"compact", "--file", filepath.Join(home, "nope.md")}},
		{"无记忆文件自动发现", []string{"compact", "--home", home}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var rc int
			captureStderr(t, func() {
				rc = cmdMemory(c.args)
			})
			if rc != 2 {
				t.Fatalf("rc=%d（期望 2）", rc)
			}
		})
	}
}

// memoryRepoRoot 向上找含 go.mod 的模块根（pid 选择测试用）。
func memoryRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("找不到 go.mod（起点 %s）", dir)
		}
		dir = parent
	}
}
