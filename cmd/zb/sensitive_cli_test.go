// 敏感面清单自检 CLI 测试（2026-12-10 D）：真 git 临时仓库 + 全局 git 配置
// 隔离（isolateSensitiveGit），覆盖退出码 0/2 契约、FAIL/WARN 行、--json
// 结构与只读性。check 本身不依赖 HOME/数据根，故无需假 HOME。
package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// runSensitiveCheck 进程内调用 check（stdout/stderr 走缓冲，零真实终端）。
func runSensitiveCheck(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var so, se bytes.Buffer
	code = cmdSensitiveWith(args, &so, &se)
	return code, so.String(), se.String()
}

// TestSensitiveCheckCLIAllOK 合法清单→exit 0，逐条 OK 并含统计；检查后
// 工作树保持干净（只读：不写留痕、不改仓库文件）。
func TestSensitiveCheckCLIAllOK(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", strings.Join([]string{
		"# 清单",
		"internal/guard/",
		"cmd/zb/main.go",
		"!*_test.go",
		"!*.md",
	}, "\n"))
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	sensWrite(t, repo, "cmd/zb/main.go", "package main\n")
	sensGit(t, repo, "add", "-A")
	sensGit(t, repo, "commit", "-q", "-m", "fixture")

	code, out, errOut := runSensitiveCheck(t, "check", "--dir", repo)
	if code != 0 {
		t.Fatalf("合法清单应 exit 0，得 %d（stderr=%q out=%q）", code, errOut, out)
	}
	for _, want := range []string{
		"OK internal/guard",
		"OK cmd/zb/main.go",
		"OK !*_test.go",
		"OK !*.md",
		"统计：正向 2 条（0 条不存在）/ 排除 2 条 / WARN 0 条",
		"全部通过",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出应含 %q，得 %q", want, out)
		}
	}
	if errOut != "" {
		t.Fatalf("成功路径 stderr 应为空，得 %q", errOut)
	}
	if status := sensGit(t, repo, "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Fatalf("check 只读，工作树应干净，得 %q", status)
	}
}

// TestSensitiveCheckCLIMixedCaseEntry 混合大小写写法：先按原样条目 stat、
// 失败再试归一形态；大小写敏感文件系统不得假 FAIL。Windows 大小写不敏感
// 时原样 stat 即通过，回退分支在 macOS/Linux 才真正被覆盖。
func TestSensitiveCheckCLIMixedCaseEntry(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "INTERNAL/GUARD/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	code, out, errOut := runSensitiveCheck(t, "check", "--dir", repo)
	if code != 0 {
		t.Fatalf("混合大小写条目应按归一形态命中 exit 0，得 %d（stderr=%q out=%q）", code, errOut, out)
	}
	if !strings.Contains(out, "OK internal/guard") {
		t.Fatalf("应输出归一后条目的 OK 行，得 %q", out)
	}
}

// TestSensitiveCheckCLIEmptyManifest 清单存在但 0 正向条目=源内功能关闭，
// 属漏报面：WARN + exit 2（JSON 里是一条 warn 条目）。
func TestSensitiveCheckCLIEmptyManifest(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "# 只有注释与排除\n!*.md\n")
	code, out, _ := runSensitiveCheck(t, "check", "--dir", repo)
	if code != 2 {
		t.Fatalf("空清单应 exit 2，得 %d（out=%q）", code, out)
	}
	if !strings.Contains(out, "WARN 清单无正向条目") {
		t.Fatalf("应输出空清单 WARN，得 %q", out)
	}
	code, out, _ = runSensitiveCheck(t, "check", "--dir", repo, "--json")
	if code != 2 {
		t.Fatalf("空清单 --json 应 exit 2，得 %d", code)
	}
	var rep sensitiveCheckReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("--json 输出应可解析: %v（%q）", err, out)
	}
	if rep.OK || rep.Warnings != 1 || rep.Includes != 0 {
		t.Fatalf("空清单报告不符：%+v", rep)
	}
	warnCount := 0
	for _, it := range rep.Items {
		if it.Status == sensitiveCheckWarn {
			warnCount++
		}
	}
	if warnCount != 1 {
		t.Fatalf("空清单应恰有一条 WARN 条目，得 %+v", rep.Items)
	}
}

// TestEmitSensitiveCheckEmptyItems 零条目报告 --json 必须输出 items: []，
// 不能是 null（消费方脚本按数组遍历）。
func TestEmitSensitiveCheckEmptyItems(t *testing.T) {
	var so, se bytes.Buffer
	rep := sensitiveCheckReport{
		Root:     "R",
		Manifest: "R/.zb/sensitive-paths.txt",
		Present:  true,
		Items:    make([]sensitiveCheckItem, 0),
		OK:       true,
	}
	if code := emitSensitiveCheck(rep, true, &so, &se); code != 0 {
		t.Fatalf("空条目报告应 exit 0，得 %d（stderr=%q）", code, se.String())
	}
	if !strings.Contains(so.String(), `"items": []`) {
		t.Fatalf("items 应序列化为 []，得 %q", so.String())
	}
}

// TestEmitSensitiveCheckUnknownStatus 未知状态是内部错误：exit 1 且不得按
// OK 行输出（防状态字面量写错把问题静默吞掉）。
func TestEmitSensitiveCheckUnknownStatus(t *testing.T) {
	var so, se bytes.Buffer
	rep := sensitiveCheckReport{
		Present: true,
		Items:   []sensitiveCheckItem{{Entry: "x", Status: "bogus"}},
	}
	if code := emitSensitiveCheck(rep, false, &so, &se); code != 1 {
		t.Fatalf("未知状态应 exit 1，得 %d（stdout=%q）", code, so.String())
	}
	if strings.Contains(so.String(), "OK x") {
		t.Fatalf("未知状态不得按 OK 输出，得 %q", so.String())
	}
}

// TestSensitiveCheckCLIMissingEntry 清单条目指向不存在的路径→FAIL 行 +
// exit 2；存在的条目仍逐条 OK。
func TestSensitiveCheckCLIMissingEntry(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\ncmd/zb/missing.go\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	code, out, _ := runSensitiveCheck(t, "check", "--dir", repo)
	if code != 2 {
		t.Fatalf("缺路径应 exit 2，得 %d（out=%q）", code, out)
	}
	if !strings.Contains(out, "FAIL cmd/zb/missing.go（不存在）") {
		t.Fatalf("应输出 FAIL 行，得 %q", out)
	}
	if !strings.Contains(out, "OK internal/guard") {
		t.Fatalf("存在的条目应 OK，得 %q", out)
	}
}

// TestSensitiveCheckCLIManifestMissing 清单缺失→FAIL 行 + exit 2。
func TestSensitiveCheckCLIManifestMissing(t *testing.T) {
	repo := newSensitiveRepo(t) // 不写清单
	code, out, _ := runSensitiveCheck(t, "check", "--dir", repo)
	if code != 2 {
		t.Fatalf("清单缺失应 exit 2，得 %d（out=%q）", code, out)
	}
	if !strings.Contains(out, "FAIL .zb/sensitive-paths.txt") {
		t.Fatalf("应输出清单缺失 FAIL 行，得 %q", out)
	}
}

// TestSensitiveCheckCLIInvalidExclusion 非法排除条目→WARN 行 + exit 2
// （语法错与缺失同归退出码 2），且不影响正向条目核对。
func TestSensitiveCheckCLIInvalidExclusion(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\n!\n!../x/\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	code, out, _ := runSensitiveCheck(t, "check", "--dir", repo)
	if code != 2 {
		t.Fatalf("非法排除条目应 exit 2，得 %d（out=%q）", code, out)
	}
	if !strings.Contains(out, "WARN ") || !strings.Contains(out, "忽略非法排除条目") {
		t.Fatalf("应输出 WARN 行，得 %q", out)
	}
	if !strings.Contains(out, "OK internal/guard") {
		t.Fatalf("正向条目仍应核对，得 %q", out)
	}
}

// TestSensitiveCheckCLIJSON --json 输出可反序列化，统计字段与退出码一致。
func TestSensitiveCheckCLIJSON(t *testing.T) {
	repo := newSensitiveRepo(t)
	sensWrite(t, repo, ".zb/sensitive-paths.txt", "internal/guard/\nmissing/file.go\n!*_test.go\n")
	sensWrite(t, repo, "internal/guard/rule.go", "package guard\n")
	code, out, _ := runSensitiveCheck(t, "check", "--dir", repo, "--json")
	if code != 2 {
		t.Fatalf("含缺失条目应 exit 2，得 %d（out=%q）", code, out)
	}
	var rep sensitiveCheckReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("--json 输出应可解析: %v（%q）", err, out)
	}
	if !rep.Present || rep.Includes != 2 || rep.Excludes != 1 || rep.Failures != 1 || rep.Warnings != 0 || rep.OK {
		t.Fatalf("JSON 统计不符：%+v", rep)
	}
	if rep.Root == "" || rep.Manifest == "" {
		t.Fatalf("JSON 应含 root/manifest：%+v", rep)
	}
}

// TestSensitiveCheckCLIUsage 无子命令/未知 flag/未知子命令均 exit 2 并带帮助。
func TestSensitiveCheckCLIUsage(t *testing.T) {
	if code, _, se := runSensitiveCheck(t); code != 2 || !strings.Contains(se, "zb sensitive") {
		t.Fatalf("无子命令应 exit 2 且打印帮助，得 %d stderr=%q", code, se)
	}
	if code, _, _ := runSensitiveCheck(t, "check", "--bogus"); code != 2 {
		t.Fatalf("未知 flag 应 exit 2，得 %d", code)
	}
	if code, _, _ := runSensitiveCheck(t, "nope"); code != 2 {
		t.Fatalf("未知子命令应 exit 2，得 %d", code)
	}
}
