// tags_cli_test.go：项目标签体系 CLI 路径——add --tags/--basic 落库、
// tags 词表、inject 单行 JSON 守卫+实时探测 eligible（领域致命项 4：
// SessionStart hook 契约）。
package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

func TestAddWithTagsAndBasic(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if err := cmdAdd([]string{
		"--data", data, "--tags", "cpp,toolchain", "--basic",
		"cpp", "09-12", "摘要", "根因", "修复",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	entries, err := s.ListShard("cpp")
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries: %+v err=%v", entries, err)
	}
	e := entries[0]
	if e.Tags != "cpp,toolchain" || !e.Basic {
		t.Fatalf("tags/basic 落库不符: %+v", e)
	}
	// tags 不入 body（条目行恒 5 字段不变量）。
	body, _, err := s.GetBody(e.EntryID)
	if err != nil || strings.Count(body, " | ") != 4 {
		t.Fatalf("body 5 字段不变量被破: %q err=%v", body, err)
	}
	// 未知 slug fail-closed 拒绝。
	if err := cmdAdd([]string{
		"--data", data, "--tags", "自由文字",
		"cpp", "09-12", "摘要", "根因", "修复",
	}); err == nil {
		t.Fatal("未知 slug 应拒绝")
	}
	// 拒绝后库中仍 1 条。
	if entries, _ = s.ListShard("cpp"); len(entries) != 1 {
		t.Fatalf("拒绝执行不得入库: %d", len(entries))
	}
}

func TestTagsCommand(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if err := cmdTags([]string{"--data", data}); err != nil {
		t.Fatalf("tags: %v", err)
	}
}

// captureStdout 捕获 fn 期间的 stdout 输出。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = old
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestInjectSingleLineJSONGuard：inject stdout 严格单行 JSON（hook 契约）+
// 实时探测 eligible 双向（通用恒入选 / 探测命中 zb 注入 zb 条目）+
// knowledge 块就位；零库侧 project 写入（定案后无该路径）。
func TestInjectSingleLineJSONGuard(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	// 预灌：通用 lesson + zb lesson（tags=zb）+ 非 eligible lesson + knowledge。
	evBefore := 0
	{
		s, err := store.Open(data)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		for _, p := range []store.Payload{
			{Kind: store.KindLesson, Shard: "general", Ref: "1", Title: "通用教训",
				DateNorm: "2026-09-10", HitCount: 3, Body: "通用教训行"},
			{Kind: store.KindLesson, Shard: "zcode", Ref: "2", Title: "zb教训",
				DateNorm: "2026-09-10", HitCount: 2, Body: "zb教训行", Tags: "zb"},
			{Kind: store.KindLesson, Shard: "experiment", Ref: "3", Title: "experiment教训",
				DateNorm: "2026-09-10", HitCount: 9, Body: "experiment教训行", Tags: "experiment"},
			{Kind: store.KindKnowledge, Shard: "kb", Ref: "k1", Title: "部署方案",
				Summary: "一键部署", HitCount: 2, Body: "正文"},
		} {
			if _, _, err := s.PutEntry(p); err != nil {
				t.Fatal(err)
			}
		}
		evs, err := s.ReadEvents()
		if err != nil {
			t.Fatal(err)
		}
		evBefore = len(evs)
	}

	// 项目目录（go.mod + AGENTS.md 含 zb-profile 标签与 zb 关键词）→ shards
	// 含 zcode 分片 + 实时探测 {golang,zb}∪平台。
	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "go.mod"), []byte("module demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"),
		[]byte("<!-- zb-profile: general zcode -->\n\n开发 zb 工具链\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var injectErr error
	out := captureStdout(t, func() {
		injectErr = cmdInject([]string{"--data", data, "--dir", proj})
	})
	if injectErr != nil {
		t.Fatalf("inject: %v", injectErr)
	}
	// 严格单行 JSON（含结尾换行恰一行）。
	if n := strings.Count(strings.TrimRight(out, "\n"), "\n"); n != 0 {
		t.Fatalf("inject 输出应严格单行 JSON，得 %d 个换行: %.200s", n, out)
	}
	var decoded struct {
		AdditionalContext string `json:"additionalContext"`
	}
	if err := json.Unmarshal([]byte(strings.TrimRight(out, "\n")), &decoded); err != nil {
		t.Fatalf("非合法 JSON: %v（%.200s）", err, out)
	}
	for _, want := range []string{"通用教训行", "zb教训行", `- [kb] 部署方案 — 一键部署（全文: zb query "部署方案"）`} {
		if !strings.Contains(decoded.AdditionalContext, want) {
			t.Fatalf("应注入 %q:\n%s", want, decoded.AdditionalContext)
		}
	}
	if strings.Contains(decoded.AdditionalContext, "experiment教训行") {
		t.Fatalf("experiment 条目应被探测作用域排除:\n%s", decoded.AdditionalContext)
	}

	// 零库侧写入：inject 后 changelog 行数不变（无 project 持久化路径）。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	evs, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != evBefore {
		t.Fatalf("inject 不得写 changelog: before=%d after=%d", evBefore, len(evs))
	}
}
