// candidate_cli_test.go：zb candidate / zb knowledge 命令级路径（临时库，
// 走真实 flag 解析与 store 写通道；断言 DB 终态、changelog 事件与幂等守卫
// 的非零退出语义=返回 error）。
package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"zb/internal/store"
)

// seedCLIStore 建临时数据根并插 n 条待审候选，返回数据目录与 id 列表。
func seedCLIStore(t *testing.T, n int) (string, []int64) {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		d, err := json.Marshal(store.CandidateDraft{
			Representative: "File has not been read yet",
			Sessions:       []string{"sess_a", "sess_b"},
			Count:          3,
			FirstSeen:      "2026-09-08",
			LastSeen:       "2026-09-10",
			SuggestedShard: "zcode",
		})
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.InsertCandidate(store.Candidate{
			SourceSession: "sess_a", Signature: "sig-" + strconv.Itoa(i),
			Draft: string(d), Created: "2026-09-08"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	s.Close()
	return data, ids
}

func TestCandidateCLIPromoteReject(t *testing.T) {
	data, ids := seedCLIStore(t, 3) // 第三条供空 reason 校验（须仍是 candidate 态）
	id1, id2 := strconv.FormatInt(ids[0], 10), strconv.FormatInt(ids[1], 10)

	// promote happy path：空库首编号=1；note 留痕（flags 在前、id 末位）。
	if err := cmdCandidate([]string{"promote",
		"--shard", "zcode", "--summary", "未读先写必失败",
		"--root-cause", "Edit 前未 Read", "--fix", "先 Read 再 Write",
		"--note", "证据：sess_a+not-read-yet", "--data", data, id1}); err != nil {
		t.Fatalf("promote: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	c, _, err := s.GetCandidate(ids[0])
	if err != nil || c.Status != store.CandStatusPromoted || c.Note != "证据：sess_a+not-read-yet" {
		t.Fatalf("promote 终态不符: %+v err=%v", c, err)
	}
	entries, err := s.ListShard("zcode")
	if err != nil || len(entries) != 1 || entries[0].Ref != "1" {
		t.Fatalf("lessons 新增不符: %+v err=%v", entries, err)
	}
	events, err := s.ReadEvents()
	// promote 产 add（tags 空=显式通用）；回填一次性锚定（P1.1）后新库条目
	// 不被 Open 迁移改写——恰 1 事件、tags 恒空。
	if err != nil || len(events) != 1 || events[0].Op != store.OpAdd ||
		events[0].Payload.Ref != "1" || events[0].Payload.Kind != store.KindLesson {
		t.Fatalf("changelog 追加不符: %+v err=%v", events, err)
	}
	if entries[0].Tags != "" {
		t.Fatalf("锚定后显式通用语义不得被改写: %+v", entries[0])
	}

	// 幂等守卫：已 promoted 的 id 再 promote → 非零退出（返回 error）。
	if err := cmdCandidate([]string{"promote",
		"--shard", "zcode", "--summary", "x", "--root-cause", "y", "--fix", "z",
		"--data", data, id1}); err == nil {
		t.Fatal("重复 promote 应报错")
	} else if !errors.Is(err, store.ErrNotCandidateState) {
		t.Fatalf("重复 promote 应 ErrNotCandidateState: %v", err)
	}
	if events, _ = s.ReadEvents(); len(events) != 1 {
		t.Fatalf("重复 promote 不得重复入库: %d 条事件", len(events))
	}

	// reject：状态+理由留痕；重复 reject / 空 reason / 不存在 id 均报错。
	if err := cmdCandidate([]string{"reject",
		"--reason", "误聚类：sess_a 与 zcode#1 重复", "--data", data, id2}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	c2, _, err := s.GetCandidate(ids[1])
	if err != nil || c2.Status != store.CandStatusRejected || c2.Note != "误聚类：sess_a 与 zcode#1 重复" {
		t.Fatalf("reject 终态不符: %+v err=%v", c2, err)
	}
	if err := cmdCandidate([]string{"reject", "--reason", "再拒", "--data", data, id2}); !errors.Is(err, store.ErrNotCandidateState) {
		t.Fatalf("重复 reject 应 ErrNotCandidateState: %v", err)
	}
	if err := cmdCandidate([]string{"reject", "--data", data,
		strconv.FormatInt(ids[2], 10)}); !errors.Is(err, store.ErrInput) {
		t.Fatalf("缺 --reason 应 ErrInput: %v", err)
	}
	if err := cmdCandidate([]string{"reject", "--reason", "x", "--data", data, "999"}); !errors.Is(err, store.ErrCandidateNotFound) {
		t.Fatalf("不存在 id 应 ErrCandidateNotFound: %v", err)
	}
}

func TestCandidateCLIList(t *testing.T) {
	data, ids := seedCLIStore(t, 2)
	if err := cmdCandidate([]string{"promote",
		"--shard", "zcode", "--summary", "未读先写必失败",
		"--root-cause", "r", "--fix", "f",
		"--data", data, strconv.FormatInt(ids[0], 10)}); err != nil {
		t.Fatal(err)
	}

	// 缺省 status=candidate：只剩未处置的一条。
	if err := cmdCandidate([]string{"list", "--data", data}); err != nil {
		t.Fatalf("list: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pending, err := s.ListCandidates(store.CandStatusCandidate)
	if err != nil || len(pending) != 1 {
		t.Fatalf("待审应剩 1 条: %+v err=%v", pending, err)
	}
	out, err := candidateListText(pending)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ID", "STATUS", "COUNT", "LAST_SEEN",
		strconv.FormatInt(ids[1], 10), "candidate", "File has not been read yet"} {
		if !strings.Contains(out, want) {
			t.Errorf("list 表格应含 %q:\n%s", want, out)
		}
	}

	// promoted 过滤+留痕列。
	promoted, err := s.ListCandidates(store.CandStatusPromoted)
	if err != nil || len(promoted) != 1 {
		t.Fatalf("promoted 应 1 条: %+v err=%v", promoted, err)
	}
	// 非法 status 拒绝。
	if err := cmdCandidate([]string{"list", "--data", data, "--status", "bogus"}); err == nil {
		t.Fatal("非法 --status 应报错")
	}
	// limit 截断。
	if err := cmdCandidate([]string{"list", "--data", data, "--status", "", "--limit", "1"}); err != nil {
		t.Fatalf("list --limit: %v", err)
	}
	all, _ := s.ListCandidates("")
	if len(all) != 2 {
		t.Fatalf("全量应 2 条: %d", len(all))
	}
}

// cliAddBody 过详细度门槛的正文（≥200 rune+围栏；2026-09-19 知识入库
// 通道改造后 add 统一过共用校验器，旧短正文直入行为已被门槛取代）。
func cliAddBody() string {
	return "# 示例条目二\n\n" + strings.Repeat("适用条件与结论说明。", 30) +
		"\n\n## 示例\n\n```go\nfmt.Println(\"验证\")\n```\n"
}

func TestKnowledgeAddCLI(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")

	if err := cmdKnowledge([]string{"add",
		"--summary", "示例摘要", "--aliases", "demo, 示例别名",
		"--body", cliAddBody(),
		"--data", data, "示例领域", "kb-新方案", "示例条目二"}); err != nil {
		t.Fatalf("knowledge add: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	entries, err := s.ListEntries(store.KindKnowledge)
	if err != nil || len(entries) != 1 {
		t.Fatalf("knowledge 应 1 条: %+v err=%v", entries, err)
	}
	e := entries[0]
	if e.Shard != "示例领域" || e.Ref != "kb-新方案" || e.Title != "示例条目二" ||
		e.Summary != "示例摘要" || e.Aliases != "demo, 示例别名" {
		t.Fatalf("knowledge 字段不符: %+v", e)
	}
	if body, ok, err := s.GetBody(e.EntryID); err != nil || !ok || body != cliAddBody() {
		t.Fatalf("knowledge 正文不符: ok=%v err=%v", ok, err)
	}

	// --body-file 变体（多行 markdown 文件，正文过门槛+aliases 必填）。
	f := filepath.Join(t.TempDir(), "kb.md")
	if err := os.WriteFile(f, []byte(cliAddBody()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdKnowledge([]string{"add", "--body-file", f, "--aliases", "别名二",
		"--data", data, "域二", "kb-second", "第二条"}); err != nil {
		t.Fatalf("knowledge add --body-file: %v", err)
	}
	entries, _ = s.ListEntries(store.KindKnowledge)
	if len(entries) != 2 {
		t.Fatalf("应 2 条: %d", len(entries))
	}
	// summary 缺省=title。
	for _, e := range entries {
		if e.Ref == "kb-second" && e.Summary != "第二条" {
			t.Fatalf("summary 缺省应=title: %+v", e)
		}
	}

	// ref 冲突 fail-closed（不覆盖；body 须过门槛才能到达冲突检查）；
	// --body/--body-file 互斥校验（原生检查先于共用校验器）。
	if err := cmdKnowledge([]string{"add", "--body", cliAddBody(), "--aliases", "a",
		"--data", data, "示例领域", "kb-新方案", "撞号"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("ref 冲突应 ErrConflict: %v", err)
	}
	if err := cmdKnowledge([]string{"add", "--body", "x", "--body-file", f,
		"--data", data, "d", "r", "t"}); err == nil {
		t.Fatal("--body 与 --body-file 同给应报错")
	}
	if err := cmdKnowledge([]string{"add", "--data", data, "d", "r", "t"}); err == nil {
		t.Fatal("--body 与 --body-file 全缺应报错")
	}
}
