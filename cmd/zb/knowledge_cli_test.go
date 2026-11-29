// knowledge_cli_test.go：zb knowledge add/approve 命令级路径（临时库，
// 走真实 flag 解析与 store 写通道；断言 --pending 挂起/缺省直入双模式、
// 共用校验器拒绝、approve 采纳与幂等守卫的非零退出语义=返回 error）。
package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

// cliKBBody 构造过详细度门槛的正文（>200 rune+围栏）。
func cliKBBody() string {
	return "# 标题\n\n" + strings.Repeat("适用条件与结论说明。", 30) +
		"\n\n## 示例\n\n```go\nfmt.Println(\"验证\")\n```\n"
}

func TestKnowledgeCLIPendingAndApprove(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	// --pending：挂起候选（kind=knowledge），不写 entry（位置 ref 被忽略）。
	if err := cmdKnowledge([]string{"add", "--data", data, "--pending",
		"--aliases", "示例,demo", "--summary", "示例摘要",
		"--body", cliKBBody(), "示例领域", "kb-ignored", "示例条目二"}); err != nil {
		t.Fatalf("add --pending: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	cands, err := s.ListCandidates(store.CandStatusCandidate)
	if err != nil || len(cands) != 1 {
		t.Fatalf("应挂起 1 条候选: %+v err=%v", cands, err)
	}
	c := cands[0]
	if c.Kind != store.KindKnowledge || c.SourceSession != "manual" {
		t.Fatalf("候选 kind/source 不符: %+v", c)
	}
	if entries, _ := s.ListEntries(store.KindKnowledge); len(entries) != 0 {
		t.Fatalf("pending 不得写 entry: %d", len(entries))
	}

	// approve：入库自动取号 kb-1（--pending 时位置 ref 被忽略）+状态翻转。
	if err := cmdKnowledge([]string{"approve", "--data", data,
		"--note", "CLI 人审", "1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	entries, err := s.ListEntries(store.KindKnowledge)
	if err != nil || len(entries) != 1 || entries[0].Ref != "kb-1" ||
		entries[0].Title != "示例条目二" {
		t.Fatalf("采纳入库不符: %+v err=%v", entries, err)
	}
	if c, _, _ = s.GetCandidate(1); c.Status != store.CandStatusPromoted || c.Note != "CLI 人审" {
		t.Fatalf("采纳后状态+留痕不符: %+v", c)
	}
	// 重复 approve → 非零退出（ErrNotCandidateState）。
	if err := cmdKnowledge([]string{"approve", "--data", data, "1"}); !errors.Is(err, store.ErrNotCandidateState) {
		t.Fatalf("重复 approve 应 ErrNotCandidateState: %v", err)
	}
}

// TestKnowledgeCLIPendingOmitRef：--pending 两段位置参数（<shard> <title>，
// ref 省略——评审修复 7）合法挂起且材料完整；非 pending 两段仍报参数数错误。
func TestKnowledgeCLIPendingOmitRef(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	if err := cmdKnowledge([]string{"add", "--data", data, "--pending",
		"--aliases", "示例,demo", "--summary", "示例摘要",
		"--body", cliKBBody(), "示例领域", "示例条目二"}); err != nil {
		t.Fatalf("add --pending 两段应合法: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	cands, err := s.ListCandidates(store.CandStatusCandidate)
	if err != nil || len(cands) != 1 {
		t.Fatalf("两段式应挂起 1 条候选: %+v err=%v", cands, err)
	}
	if cands[0].Kind != store.KindKnowledge || cands[0].Signature != "knowledge:示例领域:示例条目二" {
		t.Fatalf("两段式候选 kind/signature 不符: %+v", cands[0])
	}
	if entries, _ := s.ListEntries(store.KindKnowledge); len(entries) != 0 {
		t.Fatalf("pending 两段式不得写 entry: %d", len(entries))
	}
	// 非 pending 两段（缺 ref）仍报参数数错误（直入必须显式 ref）。
	if err := cmdKnowledge([]string{"add", "--data", data, "--aliases", "a,b",
		"--summary", "s", "--body", cliKBBody(), "示例领域", "标题"}); err == nil ||
		!strings.Contains(err.Error(), "3 个位置参数") {
		t.Fatalf("非 pending 两段应报参数数错误: %v", err)
	}
}

func TestKnowledgeCLIDirect(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	// 缺省直入：ref 保留位置参数（既有脚本兼容）。
	if err := cmdKnowledge([]string{"add", "--data", data, "--aliases", "计划,plan",
		"--summary", "计划摘要", "--body", cliKBBody(), "任务与计划", "kb-custom", "双机同步计划"}); err != nil {
		t.Fatalf("direct add: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	entries, _ := s.ListEntries(store.KindKnowledge)
	if len(entries) != 1 || entries[0].Ref != "kb-custom" || entries[0].Shard != "任务与计划" {
		t.Fatalf("直入条目不符: %+v", entries)
	}
	if cands, _ := s.ListCandidates(""); len(cands) != 0 {
		t.Fatalf("直入零候选: %+v", cands)
	}
	// 同 ref 再直入 → 冲突报错（AddEntry fail-closed）。
	err = cmdKnowledge([]string{"add", "--data", data, "--aliases", "计划,plan",
		"--summary", "计划摘要", "--body", cliKBBody(), "任务与计划", "kb-custom", "双机同步计划"})
	if err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("重复 ref 应冲突报错: %v", err)
	}
}

func TestKnowledgeCLIValidationReject(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	// 短正文+缺 aliases → 共用校验器拒绝，零写入。
	err := cmdKnowledge([]string{"add", "--data", data, "--summary", "s",
		"--body", "短", "示例领域", "kb-9", "标题"})
	if err == nil || !strings.Contains(err.Error(), "知识条目校验失败") {
		t.Fatalf("应校验拒绝: %v", err)
	}
	if !strings.Contains(err.Error(), "aliases") || !strings.Contains(err.Error(), "body 过短") {
		t.Fatalf("缺项应逐项指明: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if entries, _ := s.ListEntries(store.KindKnowledge); len(entries) != 0 {
		t.Fatalf("校验拒绝零 entry: %d", len(entries))
	}
	if cands, _ := s.ListCandidates(""); len(cands) != 0 {
		t.Fatalf("校验拒绝零候选: %+v", cands)
	}
}
