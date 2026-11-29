// handle_cli_test.go：zb bump/edit/remove 的 handle 寻址与旧形态消歧（T4）。
// 假根沙箱（removeSetup 的临时 data 目录），零真实环境。
package main

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"zb/internal/store"
)

// handleOf 取数字 id 对应条目的 canonical handle（zb query 输出 handle= 同源）。
func handleOf(t *testing.T, data string, id int64) string {
	t.Helper()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e, err := s.GetEntryByID(id)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	h, ok := m[e.EntryID]
	if !ok {
		t.Fatalf("HandleMap 缺 %s", e.EntryID)
	}
	return h
}

// lessonsByRef 返回某分片下指定 ref 的全部条目（重复编号场景用）。
func lessonsByRef(t *testing.T, data, shard, ref string) []store.Entry {
	t.Helper()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	es, err := s.ListShard(shard)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Entry
	for _, e := range es {
		if e.Ref == ref {
			out = append(out, e)
		}
	}
	return out
}

// TestBumpByHandleCLI：zb bump <handle> 只 bump 目标条；# 前缀/大写归一化可用；
// knowledge 句柄拒绝（bump 只服务 lessons 注入排序）。
func TestBumpByHandleCLI(t *testing.T) {
	data, ids := removeSetup(t)
	idA := ids["lesson/general/1"]
	idB := ids["lesson/general/2"]
	h := handleOf(t, data, idA)

	if err := cmdBump([]string{"--data", data, h}); err != nil {
		t.Fatalf("bump --handle: %v", err)
	}
	if err := cmdBump([]string{"--data", data, "#" + strings.ToUpper(h)}); err != nil {
		t.Fatalf("bump #大写 handle: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, err := s.GetEntryByID(idA)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.GetEntryByID(idB)
	if err != nil {
		t.Fatal(err)
	}
	if a.HitCount != 3 || a.LastHit == "" {
		t.Fatalf("目标条应 bump 两次（hit=3）: %+v", a)
	}
	if b.HitCount != 1 || b.LastHit != "" {
		t.Fatalf("非目标条不得被 bump: %+v", b)
	}
	kbHandle := handleOf(t, data, ids["knowledge/experiment/topic-x"])
	if err := cmdBump([]string{"--data", data, kbHandle}); err == nil || !strings.Contains(err.Error(), "只支持 lesson") {
		t.Fatalf("knowledge 句柄 bump 应拒绝，得 %v", err)
	}
	if err := cmdBump([]string{"--data", data, "zzzz"}); err == nil || !strings.Contains(err.Error(), "无匹配") {
		t.Fatalf("未知句柄应报无匹配，得 %v", err)
	}
	if err := cmdBump([]string{"--data", data, "general", "1", "extra"}); err == nil || !strings.Contains(err.Error(), "1 个位置参数") {
		t.Fatalf("3 个位置参数应报形态错误，得 %v", err)
	}
}

// TestBumpLegacyAmbiguousCLI：zb bump <shard> <ref> 在重复编号时 fail-closed，
// 错误含两个候选 handle 且零写入；同时保留旧形态单条可用（removeSetup 的
// general/2 唯一）。
func TestBumpLegacyAmbiguousCLI(t *testing.T) {
	data, _ := removeSetup(t)
	// 追加同 (general, 1) 的第二条（schema v2 起 lesson ref 允许重复）。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "1", Title: "重复号乙",
		DateRaw: "09-20", DateNorm: "2026-09-20", HitCount: 1,
		Body: "1 | 09-20 | 重复号乙 | 根因乙 | 修复乙",
	}); err != nil {
		s.Close()
		t.Fatalf("AddEntry: %v", err)
	}
	m, err := s.HandleMap()
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	s.Close()

	err = cmdBump([]string{"--data", data, "general", "1"})
	if err == nil {
		t.Fatal("重复编号的旧形态 bump 应 fail-closed")
	}
	for _, want := range []string{"命中 2 条", "zb bump <handle>"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应含 %q，得 %v", want, err)
		}
	}
	dups := lessonsByRef(t, data, "general", "1")
	if len(dups) != 2 {
		t.Fatalf("general#1 应 2 条，得 %d", len(dups))
	}
	for _, e := range dups {
		if !strings.Contains(err.Error(), m[e.EntryID]) {
			t.Fatalf("错误应含候选 handle %s（entry_id=%s），得 %v", m[e.EntryID], e.EntryID, err)
		}
		if e.HitCount != 1 {
			t.Fatalf("fail-closed 不得改计数: %+v", e)
		}
	}
	// 唯一 ref 的旧形态照常。
	if err := cmdBump([]string{"--data", data, "general", "2"}); err != nil {
		t.Fatalf("唯一 ref 旧形态: %v", err)
	}
	if es := lessonsByRef(t, data, "general", "2"); len(es) != 1 || es[0].HitCount != 2 {
		t.Fatalf("general#2 应 bump 到 2: %+v", es)
	}
}

// TestEditByHandleCLI：--handle 走同一编辑逻辑且 entry_id 不变；--id/--handle
// 互斥；两者都缺拒绝。
func TestEditByHandleCLI(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	h := handleOf(t, data, id)
	s0, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s0.GetEntryByID(id)
	if err != nil {
		s0.Close()
		t.Fatal(err)
	}
	s0.Close()

	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--handle", h, "--tags", "cpp"}); err != nil {
		t.Fatalf("edit --handle: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e, err := s.GetEntryByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if e.Tags != "cpp" || e.EntryID != before.EntryID || e.Ref != before.Ref {
		t.Fatalf("handle 编辑应生效且身份不变: before=%+v after=%+v", before, e)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"互斥", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--handle", h, "--title", "x"}, "互斥"},
		{"都缺", []string{"--data", data, "--kind", "lesson", "--title", "x"}, "必须给其一"},
		{"未知句柄", []string{"--data", data, "--kind", "lesson",
			"--handle", "zzzz", "--title", "x"}, "无匹配"},
	}
	for _, c := range cases {
		if err := cmdEdit(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 期望错误含 %q，得 %v", c.name, c.want, err)
		}
	}
	if e2, err := s.GetEntryByID(id); err != nil || e2.Title != before.Title {
		t.Fatalf("拒绝路径不得改库: %+v %v", e2, err)
	}
}

// TestRemoveByHandleCLI：--handle 删除单条（确认清单含目标标题）；与 --id /
// --ids 互斥。
func TestRemoveByHandleCLI(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	h := handleOf(t, data, id)

	var out bytes.Buffer
	if err := removeRun([]string{"--data", data, "--kind", "lesson",
		"--handle", h, "--yes"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("remove --handle: %v", err)
	}
	if !strings.Contains(out.String(), "标题甲") || !strings.Contains(out.String(), "共 1 条") {
		t.Fatalf("确认清单应含目标标题:\n%s", out.String())
	}
	if got := countEntries(t, data); got != 2 {
		t.Fatalf("删后应剩 2 条，得 %d", got)
	}
	if es := lessonsByRef(t, data, "general", "2"); len(es) != 1 {
		t.Fatalf("非目标条目应保留: %+v", es)
	}

	for _, args := range [][]string{
		{"--data", data, "--kind", "lesson", "--handle", h, "--id", "1"},
		{"--data", data, "--kind", "lesson", "--handle", h, "--ids", "1,2"},
		{"--data", data, "--kind", "lesson"},
	} {
		var b bytes.Buffer
		err := removeRun(append(args, "--yes"), strings.NewReader(""), &b)
		if err == nil || !strings.Contains(err.Error(), "只能给一个") {
			t.Fatalf("args=%v 期望「只能给一个」，得 %v", args, err)
		}
	}
	if got := countEntries(t, data); got != 2 {
		t.Fatalf("拒绝路径不得删除，应仍 2 条，得 %d", got)
	}
}
