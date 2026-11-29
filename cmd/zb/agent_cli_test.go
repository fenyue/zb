// agent CLI 端到端测试（2026-11-29 M2）：真实 flag 解析 + 临时 HOME，
// 覆盖 list 表格 / clone 成功与两类 exit 2（dst 已存在、model 非法）/
// --force 覆盖 / sync 变更-幂等-干跑-源缺失跳过。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/agentdef"
)

// agentCLISrc 是测试源 agent（与 agentdef 包内夹具同形态：含注释/缩进行/
// 旧 model 对）。
const agentCLISrc = `---
name: reviewer
description: "评审代理"
color: red
tools: [Read, Bash]
# 说明注释
  nested: keep
model: old/model
thoughtLevel: low
---

正文第一行
第二行
`

// runAgentCLI 捕获 cmdAgent 的退出码与输出。
func runAgentCLI(t *testing.T, args ...string) (rc int, stdout, stderr string) {
	t.Helper()
	stdout = captureStdout(t, func() {
		stderr = captureStderr(t, func() {
			rc = cmdAgent(args)
		})
	})
	return rc, stdout, stderr
}

// fakeAgentHome 建临时 HOME：写 provider_config.json（给定组合）与可选源 agent。
func fakeAgentHome(t *testing.T, pairs ...string) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".zcode", "v2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rules := make([]string, 0, len(pairs))
	for _, p := range pairs {
		pid, mid, ok := strings.Cut(p, "/")
		if !ok {
			t.Fatalf("非法测试组合 %q", p)
		}
		rules = append(rules, fmt.Sprintf(`{"providerId":%q,"modelId":%q}`, pid, mid))
	}
	cfg := `{"config":{"modelConfigRules":{"providerModelRules":[` + strings.Join(rules, ",") + `]}}}`
	if err := os.WriteFile(filepath.Join(dir, "provider_config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return home
}

// writeCLIAgent 在 <home>/.zcode/agents 下写文件（夹具）。
func writeCLIAgent(t *testing.T, home, name, content string) {
	t.Helper()
	dir := filepath.Join(home, ".zcode", "agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentCLIList(t *testing.T) {
	home := fakeAgentHome(t, "new-provider-2/glm-5.3")
	writeCLIAgent(t, home, "reviewer.md", agentCLISrc)

	rc, out, errOut := runAgentCLI(t, "list", "--home", home)
	if rc != 0 {
		t.Fatalf("list rc=%d stderr=%q", rc, errOut)
	}
	for _, want := range []string{"NAME", "reviewer", "old/model", "low"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list 输出缺 %q：%q", want, out)
		}
	}

	// 空目录（agents 目录不存在）→ 只剩表头，exit 0。
	empty := t.TempDir()
	rc, out, errOut = runAgentCLI(t, "list", "--home", empty)
	if rc != 0 {
		t.Fatalf("空 home list rc=%d stderr=%q", rc, errOut)
	}
	if strings.Contains(out, "reviewer") || !strings.Contains(out, "NAME") {
		t.Fatalf("空 home 输出不符：%q", out)
	}
}

func TestAgentCLIClone(t *testing.T) {
	home := fakeAgentHome(t, "new-provider-2/glm-5.3", "account:cp/GLM-5.4")
	writeCLIAgent(t, home, "reviewer.md", agentCLISrc)
	dstPath := filepath.Join(home, ".zcode", "agents", "reviewer-54.md")

	t.Run("missing flags exit 2", func(t *testing.T) {
		rc, _, errOut := runAgentCLI(t, "clone", "reviewer", "r2", "--home", home)
		if rc != 2 || !strings.Contains(errOut, "--model") {
			t.Fatalf("rc=%d stderr=%q want 2+--model", rc, errOut)
		}
	})
	t.Run("unknown model exit 2 lists available", func(t *testing.T) {
		rc, _, errOut := runAgentCLI(t, "clone", "reviewer", "r2",
			"--model", "nope/nope", "--thought", "max", "--home", home)
		if rc != 2 {
			t.Fatalf("rc=%d want 2（stderr=%q）", rc, errOut)
		}
		if !strings.Contains(errOut, "new-provider-2/glm-5.3") || !strings.Contains(errOut, "account:cp/GLM-5.4") {
			t.Fatalf("stderr 未列可用组合：%q", errOut)
		}
	})
	t.Run("success", func(t *testing.T) {
		rc, out, errOut := runAgentCLI(t, "clone", "reviewer", "reviewer-54",
			"--model", "new-provider-2/glm-5.3", "--thought", "max", "--home", home)
		if rc != 0 {
			t.Fatalf("rc=%d stderr=%q", rc, errOut)
		}
		if !strings.Contains(out, "重启 ZCode") {
			t.Fatalf("输出须提示重启 ZCode 生效：%q", out)
		}
		raw, err := os.ReadFile(dstPath)
		if err != nil {
			t.Fatalf("副本未生成: %v", err)
		}
		for _, want := range []string{
			"name: reviewer-54\n", "base: reviewer\n", "model: new-provider-2/glm-5.3\n",
			"thoughtLevel: max\n", "description: \"评审代理\"\n", "正文第一行\n第二行\n",
		} {
			if !strings.Contains(string(raw), want) {
				t.Fatalf("副本缺 %q：\n%s", want, raw)
			}
		}
	})
	t.Run("dst exists exit 2", func(t *testing.T) {
		rc, _, errOut := runAgentCLI(t, "clone", "reviewer", "reviewer-54",
			"--model", "new-provider-2/glm-5.3", "--thought", "max", "--home", home)
		if rc != 2 || !strings.Contains(errOut, "--force") {
			t.Fatalf("rc=%d stderr=%q want 2+--force 提示", rc, errOut)
		}
	})
	t.Run("force overwrites", func(t *testing.T) {
		writeCLIAgent(t, home, "reviewer-54.md", "用户手改内容\n")
		rc, _, errOut := runAgentCLI(t, "clone", "reviewer", "reviewer-54",
			"--model", "new-provider-2/glm-5.3", "--thought", "max", "--force", "--home", home)
		if rc != 0 {
			t.Fatalf("rc=%d stderr=%q", rc, errOut)
		}
		raw, err := os.ReadFile(dstPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "用户手改内容") || !strings.Contains(string(raw), "base: reviewer") {
			t.Fatalf("--force 未覆盖：\n%s", raw)
		}
	})
}

func TestAgentCLISync(t *testing.T) {
	home := fakeAgentHome(t, "new-provider-2/glm-5.3")
	writeCLIAgent(t, home, "reviewer.md", agentCLISrc)
	if rc, _, errOut := runAgentCLI(t, "clone", "reviewer", "reviewer-54",
		"--model", "new-provider-2/glm-5.3", "--thought", "max", "--home", home); rc != 0 {
		t.Fatalf("前置 clone rc=%d stderr=%q", rc, errOut)
	}
	dstPath := filepath.Join(home, ".zcode", "agents", "reviewer-54.md")

	// 改源正文 → sync 同步 + 输出 changed。
	newSrc := strings.Replace(agentCLISrc, "第二行", "第二行改", 1)
	writeCLIAgent(t, home, "reviewer.md", newSrc)
	rc, out, errOut := runAgentCLI(t, "sync", "--home", home)
	if rc != 0 {
		t.Fatalf("sync rc=%d stderr=%q", rc, errOut)
	}
	if !strings.Contains(out, "reviewer-54") || strings.Contains(out, "无变更") {
		t.Fatalf("sync 输出应含 changed reviewer-54：%q", out)
	}
	raw, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "第二行改") || !strings.Contains(string(raw), "thoughtLevel: max") {
		t.Fatalf("sync 后内容不符：\n%s", raw)
	}

	// 再跑：幂等无变更。
	rc, out, errOut = runAgentCLI(t, "sync", "--home", home)
	if rc != 0 || !strings.Contains(out, "无变更") {
		t.Fatalf("二次 sync rc=%d out=%q stderr=%q", rc, out, errOut)
	}

	// --dry-run：改源后只打印、不写盘。
	newerSrc := strings.Replace(agentCLISrc, "第二行", "第二行再改", 1)
	writeCLIAgent(t, home, "reviewer.md", newerSrc)
	before, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	rc, out, errOut = runAgentCLI(t, "sync", "--dry-run", "--home", home)
	if rc != 0 {
		t.Fatalf("dry-run rc=%d stderr=%q", rc, errOut)
	}
	if !strings.Contains(out, "将同步") || !strings.Contains(out, "reviewer-54") {
		t.Fatalf("dry-run 输出应含将同步清单：%q", out)
	}
	after, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) || !strings.Contains(string(after), "第二行改") {
		t.Fatal("--dry-run 不应写盘")
	}

	// 源删除 → skipped 提示、exit 0。
	if err := os.Remove(filepath.Join(home, ".zcode", "agents", "reviewer.md")); err != nil {
		t.Fatal(err)
	}
	rc, out, errOut = runAgentCLI(t, "sync", "--home", home)
	if rc != 0 {
		t.Fatalf("源缺失 sync rc=%d stderr=%q", rc, errOut)
	}
	if !strings.Contains(out, "跳过") || !strings.Contains(out, "reviewer-54") {
		t.Fatalf("源缺失应提示 skipped：%q", out)
	}
}

func TestAgentCLIUsage(t *testing.T) {
	rc, _, errOut := runAgentCLI(t)
	if rc != 2 || !strings.Contains(errOut, "zb agent") {
		t.Fatalf("无参 rc=%d stderr=%q want 2+帮助", rc, errOut)
	}
	rc, _, errOut = runAgentCLI(t, "bogus")
	if rc != 2 || !strings.Contains(errOut, "未知") {
		t.Fatalf("未知子命令 rc=%d stderr=%q", rc, errOut)
	}
}

// 编译期断言：CLI 依赖的哨兵错误仍从包内导出（防重构误删）。
var _ = agentdef.ErrExists
var _ = agentdef.ErrInvalid
