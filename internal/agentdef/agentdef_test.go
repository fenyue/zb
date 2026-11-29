// agentdef 包单测（2026-11-29 M1）：全部临时 HOME，零真实环境。
// 覆盖 clone 生成/校验失败、sync 更新/幂等/源缺失跳过/CRLF 保持/备份滚动
// 保留 3 个、provider_config 提取与异常。
package agentdef

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTestFile 建父目录并写文件（测试夹具）。
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建目录 %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件 %s: %v", path, err)
	}
}

// fakeHome 建临时 HOME，并按 providerId/modelId 组合写 provider_config.json。
func fakeHome(t *testing.T, pairs ...string) string {
	t.Helper()
	home := t.TempDir()
	if len(pairs) == 0 {
		return home
	}
	rules := make([]string, 0, len(pairs))
	for _, p := range pairs {
		pid, mid, ok := strings.Cut(p, "/")
		if !ok {
			t.Fatalf("非法测试组合 %q", p)
		}
		rules = append(rules, fmt.Sprintf(`{"providerId":%q,"modelId":%q,"config":{"properties":{"contextWindow":200000}}}`, pid, mid))
	}
	cfg := `{"schemaVersion":1,"config":{"modelConfigRules":{"providerModelRules":[` + strings.Join(rules, ",") + `]}}}`
	writeTestFile(t, filepath.Join(home, ".zcode", "v2", "provider_config.json"), cfg)
	return home
}

// srcAgent 是测试源 agent：含 name/description/color/tools + 注释行 + 缩进行
// + 旧 model 对，正文两行。
const srcAgent = `---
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

// wantClone 是 srcAgent 经 clone 为 reviewer-54 的期望全文（键序固定：
// name/base/其余/model/thoughtLevel；注释与缩进行原样；正文逐字节同）。
const wantClone = `---
name: reviewer-54
base: reviewer
description: "评审代理"
color: red
tools: [Read, Bash]
# 说明注释
  nested: keep
model: new-provider-2/glm-5.3
thoughtLevel: max
---

正文第一行
第二行
`

func TestDirAndValidName(t *testing.T) {
	home := filepath.Join("C:", "fakehome")
	want := filepath.Join(home, ".zcode", "agents")
	if got := Dir(home); got != want {
		t.Fatalf("Dir=%q want %q", got, want)
	}
	for _, ok := range []string{"reviewer", "reviewer-54", "a_b", "A1", strings.Repeat("x", 64)} {
		if !ValidName(ok) {
			t.Fatalf("ValidName(%q)=false want true", ok)
		}
	}
	for _, bad := range []string{"", "a/b", "..", "a.b", "a b", strings.Repeat("x", 65)} {
		if ValidName(bad) {
			t.Fatalf("ValidName(%q)=true want false", bad)
		}
	}
}

func TestList(t *testing.T) {
	home := t.TempDir()
	agentsDir := Dir(home)

	entries, err := List(agentsDir)
	if err != nil {
		t.Fatalf("目录缺失应返回空列表: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("空目录条目=%d want 0", len(entries))
	}

	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	writeTestFile(t, filepath.Join(agentsDir, "plain.md"), "---\nname: plain\ndescription: 无副本\n---\n正文\n")
	writeTestFile(t, filepath.Join(agentsDir, "bad name.md"), "---\nname: bad\n---\n") // 名字非法=跳过
	writeTestFile(t, filepath.Join(agentsDir, "notes.txt"), "非 md 跳过")
	if err := os.MkdirAll(filepath.Join(agentsDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	entries, err = List(agentsDir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("条目=%v want 2 条（reviewer/plain）", entries)
	}
	// 按 name 排序：plain < reviewer。
	if entries[0].Name != "plain" || entries[1].Name != "reviewer" {
		t.Fatalf("排序不符: %+v", entries)
	}
	rev := entries[1]
	if rev.Base != "" || rev.Model != "old/model" || rev.ThoughtLevel != "low" {
		t.Fatalf("reviewer 字段不符: %+v", rev)
	}
	if rev.Path != filepath.Join(agentsDir, "reviewer.md") {
		t.Fatalf("Path=%q 不符", rev.Path)
	}
}

func TestCloneGeneratesCopy(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3", "account:cp/GLM-5.4")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)

	if err := Clone(home, agentsDir, "reviewer", "reviewer-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(agentsDir, "reviewer-54.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantClone {
		t.Fatalf("clone 内容不符:\n--- got ---\n%s\n--- want ---\n%s", got, wantClone)
	}
	// 正文与源逐字节同（从闭合围栏后起算）。
	srcRaw, err := os.ReadFile(filepath.Join(agentsDir, "reviewer.md"))
	if err != nil {
		t.Fatal(err)
	}
	srcBody := string(srcRaw)[strings.Index(string(srcRaw), "\n---\n")+5:]
	gotBody := string(got)[strings.Index(string(got), "\n---\n")+5:]
	if gotBody != srcBody {
		t.Fatalf("正文非逐字节同: got=%q want=%q", gotBody, srcBody)
	}
}

func TestCloneAcceptsMdSuffix(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	if err := Clone(home, agentsDir, "reviewer.md", "reviewer-54.md", "new-provider-2/glm-5.3", "high"); err != nil {
		t.Fatalf("带 .md 后缀应可用: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "reviewer-54.md")); err != nil {
		t.Fatalf("副本未生成: %v", err)
	}
}

func TestCloneCRLFPreserved(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	crlfSrc := strings.ReplaceAll(srcAgent, "\n", "\r\n")
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), crlfSrc)

	if err := Clone(home, agentsDir, "reviewer", "reviewer-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(agentsDir, "reviewer-54.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.ReplaceAll(wantClone, "\n", "\r\n"); string(got) != want {
		t.Fatalf("CRLF clone 不符:\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
	if n := strings.Count(string(got), "\n"); n != strings.Count(string(got), "\r\n") {
		t.Fatalf("出现裸 LF（%d 个 \\n，%d 个 \\r\\n）", n, strings.Count(string(got), "\r\n"))
	}
}

func TestCloneValidation(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3", "account:cp/GLM-5.4")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	writeTestFile(t, filepath.Join(agentsDir, "exists.md"), "---\nname: exists\n---\n")

	t.Run("dst exists", func(t *testing.T) {
		err := Clone(home, agentsDir, "reviewer", "exists", "new-provider-2/glm-5.3", "max")
		if !errors.Is(err, ErrExists) {
			t.Fatalf("err=%v want ErrExists", err)
		}
	})
	t.Run("bad dst name", func(t *testing.T) {
		err := Clone(home, agentsDir, "reviewer", "../evil", "new-provider-2/glm-5.3", "max")
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("err=%v want ErrInvalid", err)
		}
	})
	t.Run("unknown model lists available", func(t *testing.T) {
		err := Clone(home, agentsDir, "reviewer", "r2", "nope/nope", "max")
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("err=%v want ErrInvalid", err)
		}
		for _, want := range []string{"new-provider-2/glm-5.3", "account:cp/GLM-5.4"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("错误未列出可用组合 %q: %v", want, err)
			}
		}
	})
	t.Run("missing provider config", func(t *testing.T) {
		bare := t.TempDir()
		bareAgents := Dir(bare)
		writeTestFile(t, filepath.Join(bareAgents, "reviewer.md"), srcAgent)
		err := Clone(bare, bareAgents, "reviewer", "r2", "new-provider-2/glm-5.3", "max")
		if err == nil || errors.Is(err, ErrInvalid) {
			t.Fatalf("err=%v want 非校验类错误（provider_config.json 不可读）", err)
		}
		if !strings.Contains(err.Error(), "provider_config.json") {
			t.Fatalf("错误未提及 provider_config.json: %v", err)
		}
	})
	t.Run("missing src", func(t *testing.T) {
		err := Clone(home, agentsDir, "ghost", "r2", "new-provider-2/glm-5.3", "max")
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("err=%v want ErrInvalid", err)
		}
	})
	t.Run("src without frontmatter", func(t *testing.T) {
		writeTestFile(t, filepath.Join(agentsDir, "nofm.md"), "只有正文\n")
		err := Clone(home, agentsDir, "nofm", "r2", "new-provider-2/glm-5.3", "max")
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("err=%v want ErrInvalid", err)
		}
	})
	t.Run("empty thought", func(t *testing.T) {
		err := Clone(home, agentsDir, "reviewer", "r2", "new-provider-2/glm-5.3", "")
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("err=%v want ErrInvalid", err)
		}
	})
}

func TestSyncUpdateIdempotentAndBackup(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	if err := Clone(home, agentsDir, "reviewer", "reviewer-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	copyPath := filepath.Join(agentsDir, "reviewer-54.md")
	before, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}

	// 改源正文 + description（其余键随源同步）。
	newSrc := strings.Replace(srcAgent, "description: \"评审代理\"", "description: \"评审代理 v2\"", 1)
	newSrc = strings.Replace(newSrc, "正文第一行\n第二行", "正文第一行\n第二行改\n", 1)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), newSrc)

	res, err := Sync(agentsDir)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(res.Changed) != 1 || res.Changed[0] != "reviewer-54" {
		t.Fatalf("Changed=%v want [reviewer-54]", res.Changed)
	}
	if len(res.Skipped) != 0 {
		t.Fatalf("Skipped=%v want 空", res.Skipped)
	}
	got, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"name: reviewer-54\n", "base: reviewer\n", "model: new-provider-2/glm-5.3\n",
		"thoughtLevel: max\n", "description: \"评审代理 v2\"\n", "第二行改\n",
	} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("同步后缺 %q:\n%s", want, got)
		}
	}
	if strings.Contains(string(got), "old/model") {
		t.Fatalf("副本 model 被源覆盖:\n%s", got)
	}

	// 备份：同一次 sync 一个目录，内容=被覆盖前原文。
	backs, err := filepath.Glob(filepath.Join(agentsDir, backupPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(backs) != 1 {
		t.Fatalf("备份目录=%v want 1 个", backs)
	}
	backRaw, err := os.ReadFile(filepath.Join(backs[0], "reviewer-54.md"))
	if err != nil {
		t.Fatalf("备份文件缺失: %v", err)
	}
	if !bytes.Equal(backRaw, before) {
		t.Fatal("备份内容应等于被覆盖前副本")
	}

	// 再跑一次：无变更、字节不变（幂等）。
	res, err = Sync(agentsDir)
	if err != nil {
		t.Fatalf("二次 Sync: %v", err)
	}
	if len(res.Changed) != 0 {
		t.Fatalf("二次 Changed=%v want 空（幂等）", res.Changed)
	}
	after, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, after) {
		t.Fatal("幂等路径不应改写文件")
	}
}

func TestSyncSourceMissingSkipped(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	bare := strings.Replace(srcAgent, "name: reviewer", "name: bare", 1)
	writeTestFile(t, filepath.Join(agentsDir, "bare.md"), bare)
	if err := Clone(home, agentsDir, "bare", "bare-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	copyPath := filepath.Join(agentsDir, "bare-54.md")
	before, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(agentsDir, "bare.md")); err != nil {
		t.Fatal(err)
	}
	res, err := Sync(agentsDir)
	if err != nil {
		t.Fatalf("源删除后 Sync 不应报错: %v", err)
	}
	if len(res.Skipped) != 1 || res.Skipped[0] != "bare-54" {
		t.Fatalf("Skipped=%v want [bare-54]", res.Skipped)
	}
	if len(res.Changed) != 0 {
		t.Fatalf("Changed=%v want 空", res.Changed)
	}
	after, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("源缺失时副本不应被改写")
	}
}

func TestSyncCRLFPreserved(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	crlf := strings.ReplaceAll(srcAgent, "\n", "\r\n")
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), crlf)
	if err := Clone(home, agentsDir, "reviewer", "reviewer-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	newSrc := strings.Replace(crlf, "第二行", "第二行改", 1)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), newSrc)

	res, err := Sync(agentsDir)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(res.Changed) != 1 {
		t.Fatalf("Changed=%v want 1", res.Changed)
	}
	got, err := os.ReadFile(filepath.Join(agentsDir, "reviewer-54.md"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(got), "\n"); n != strings.Count(string(got), "\r\n") {
		t.Fatalf("CRLF 副本出现裸 LF: %q", got)
	}
	if !strings.Contains(string(got), "第二行改\r\n") {
		t.Fatalf("正文未同步: %q", got)
	}
}

func TestSyncSkipsUnmanaged(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "plain.md"), "---\nname: plain\nmodel: x/y\n---\n正文\n")
	writeTestFile(t, filepath.Join(agentsDir, "nopair.md"), "---\nname: nopair\nbase: plain\n---\n正文\n")
	writeTestFile(t, filepath.Join(agentsDir, "escape.md"), "---\nname: escape\nbase: ../../../etc/passwd\nmodel: a/b\nthoughtLevel: max\n---\n")
	res, err := Sync(agentsDir)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(res.Changed) != 0 {
		t.Fatalf("Changed=%v want 空", res.Changed)
	}
	want := map[string]bool{"nopair": true, "escape": true}
	if len(res.Skipped) != len(want) {
		t.Fatalf("Skipped=%v want %v", res.Skipped, want)
	}
	for _, s := range res.Skipped {
		if !want[s] {
			t.Fatalf("Skipped 多出 %q（plain 无 base 应静默不计数）", s)
		}
	}
}

func TestSyncBackupRetention(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	if err := Clone(home, agentsDir, "reviewer", "reviewer-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	// 预置 3 个旧备份目录（字典序最老的应被清掉）。
	for _, ts := range []string{"20000101-000001", "20000101-000002", "20000101-000003"} {
		writeTestFile(t, filepath.Join(agentsDir, backupPrefix+ts, "old.md"), "old\n")
	}
	newSrc := strings.Replace(srcAgent, "第二行", "第二行改", 1)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), newSrc)

	if _, err := Sync(agentsDir); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	backs, err := filepath.Glob(filepath.Join(agentsDir, backupPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(backs) != backupKeep {
		t.Fatalf("备份目录=%v want %d 个", backs, backupKeep)
	}
	if _, err := os.Stat(filepath.Join(agentsDir, backupPrefix+"20000101-000001")); !os.IsNotExist(err) {
		t.Fatalf("最老备份应被清理: err=%v", err)
	}
	for _, ts := range []string{"20000101-000002", "20000101-000003"} {
		if _, err := os.Stat(filepath.Join(agentsDir, backupPrefix+ts)); err != nil {
			t.Fatalf("较新备份 %s 应保留: %v", ts, err)
		}
	}
}

func TestSyncDryRunNoWrite(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3")
	agentsDir := Dir(home)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), srcAgent)
	if err := Clone(home, agentsDir, "reviewer", "reviewer-54", "new-provider-2/glm-5.3", "max"); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	copyPath := filepath.Join(agentsDir, "reviewer-54.md")
	before, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	newSrc := strings.Replace(srcAgent, "第二行", "第二行改", 1)
	writeTestFile(t, filepath.Join(agentsDir, "reviewer.md"), newSrc)

	res, err := SyncWith(agentsDir, SyncOpts{DryRun: true})
	if err != nil {
		t.Fatalf("SyncWith dry-run: %v", err)
	}
	if len(res.Changed) != 1 || res.Changed[0] != "reviewer-54" {
		t.Fatalf("dry-run Changed=%v want [reviewer-54]", res.Changed)
	}
	after, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("dry-run 不应改文件")
	}
	infoAfter, err := os.Stat(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("dry-run 不应改 mtime: %v → %v", infoBefore.ModTime(), infoAfter.ModTime())
	}
	if backs, _ := filepath.Glob(filepath.Join(agentsDir, backupPrefix+"*")); len(backs) != 0 {
		t.Fatalf("dry-run 不应建备份: %v", backs)
	}
}

func TestAvailableModels(t *testing.T) {
	home := fakeHome(t, "new-provider-2/glm-5.3", "account:cp/GLM-5.4", "new-provider-2/glm-5.3")
	models, err := AvailableModels(home)
	if err != nil {
		t.Fatalf("AvailableModels: %v", err)
	}
	want := []string{"account:cp/GLM-5.4", "new-provider-2/glm-5.3"}
	if len(models) != len(want) {
		t.Fatalf("models=%v want %v（去重+排序）", models, want)
	}
	for i := range want {
		if models[i] != want[i] {
			t.Fatalf("models=%v want %v", models, want)
		}
	}

	if _, err := AvailableModels(t.TempDir()); err == nil {
		t.Fatal("provider_config.json 缺失应返回错误")
	}

	// 结构异常：providerModelRules 不是数组。
	bad := t.TempDir()
	writeTestFile(t, filepath.Join(bad, ".zcode", "v2", "provider_config.json"),
		`{"config":{"modelConfigRules":{"providerModelRules":{"oops":1}}}}`)
	if _, err := AvailableModels(bad); err == nil || !strings.Contains(err.Error(), "providerModelRules") {
		t.Fatalf("结构异常应报错并指明路径: %v", err)
	}

	// 非法 JSON。
	bad2 := t.TempDir()
	writeTestFile(t, filepath.Join(bad2, ".zcode", "v2", "provider_config.json"), `{not json`)
	if _, err := AvailableModels(bad2); err == nil || !strings.Contains(err.Error(), "非法 JSON") {
		t.Fatalf("非法 JSON 应报错: %v", err)
	}
}
