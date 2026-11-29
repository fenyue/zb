// cmd 包测试：zb add / zb bump 命令级路径（临时库，走真实 flag 解析与
// store 写路径；断言 DB 状态与 changelog 事件序）。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/parser"
	"zb/internal/store"
)

func TestAddAndBump(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")

	// add：5 位置参数（含管道/引号/emoji 特殊符号）。
	if err := cmdAdd([]string{
		"--data", data,
		"general", "09-10", "摘要 `反引号` \"引号\" 😀", "根因|x", "修复",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	entries, err := s.ListShard("general")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("add 后 general 应 1 条，得 %d", len(entries))
	}
	e := entries[0]
	if e.Ref != "1" {
		t.Fatalf("空库首编号应为 1，得 %s", e.Ref)
	}
	if e.HitCount != 1 || e.LastHit != "" {
		t.Fatalf("add 初始 hit=1 且 last_hit 空: %+v", e)
	}
	// MM-DD 规范化期望值动态计算（未来日期回退一年规则使断言与运行日解耦）。
	wantNorm, _ := parser.ParseLessonDate("09-10", time.Now())
	if e.DateNorm != wantNorm {
		t.Fatalf("MM-DD 日期规范化不符: got %s want %s", e.DateNorm, wantNorm)
	}
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	// 字段内竖线转义 \|，条目行 " | " 分割恒 5 字段。
	want := `1 | 09-10 | 摘要 ` + "`反引号`" + ` "引号" 😀 | 根因\|x | 修复`
	if body != want {
		t.Fatalf("条目行不符:\n got: %s\nwant: %s", body, want)
	}

	// query 命中（FTS/LIKE 路径复用 query 包的检索面）。
	hits, err := s.SearchLike(store.KindLesson, "%"+store.EscapeLike("反引号")+"%")
	if err != nil || len(hits) != 1 {
		t.Fatalf("LIKE 命中=%d err=%v（期望 1）", len(hits), err)
	}

	// bump：计数+1、last_hit=今天、changelog 追加 update 事件。
	if err := cmdBump([]string{"--data", data, "general", "1"}); err != nil {
		t.Fatalf("bump: %v", err)
	}
	entries, _ = s.ListShard("general")
	if entries[0].HitCount != 2 {
		t.Fatalf("bump 后 hit 应 2，得 %d", entries[0].HitCount)
	}
	today := time.Now().Format("2006-01-02")
	if entries[0].LastHit != today {
		t.Fatalf("bump 后 last_hit 应 %s，得 %s", today, entries[0].LastHit)
	}
	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("changelog 应 2 条（add+bump 的 update），得 %d", len(events))
	}
	if events[0].Op != store.OpAdd || events[1].Op != store.OpUpdate {
		t.Fatalf("changelog op 序不符: %s, %s", events[0].Op, events[1].Op)
	}
	if events[1].Payload.HitCount != 2 || events[1].Payload.LastHit != today {
		t.Fatalf("bump changelog payload 不符: %+v", events[1].Payload)
	}

	// 再 bump：3。
	if err := cmdBump([]string{"--data", data, "general", "1"}); err != nil {
		t.Fatal(err)
	}
	entries, _ = s.ListShard("general")
	if entries[0].HitCount != 3 {
		t.Fatalf("二次 bump 后 hit 应 3，得 %d", entries[0].HitCount)
	}

	// 幂等写入校验：changelog 3 条（add+update+update），无多余事件。
	if events, _ = s.ReadEvents(); len(events) != 3 {
		t.Fatalf("changelog 应 3 条，得 %d", len(events))
	}
}

func TestAddBumpValidation(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"add 非法 shard", []string{"--data", data, "nosuch", "09-10", "s", "r", "f"}, "白名单"},
		{"add 非法日期", []string{"--data", data, "general", "99-99", "s", "r", "f"}, "非法"},
		{"add 参数不足", []string{"--data", data, "general", "09-10", "s", "r"}, "5 个位置参数"},
		{"bump 不存在", []string{"--data", data, "general", "404"}, "不存在"},
		{"bump 非法 shard", []string{"--data", data, "nosuch", "1"}, "白名单"},
	}
	for _, c := range cases {
		var err error
		if strings.HasPrefix(c.name, "add") {
			err = cmdAdd(c.args)
		} else {
			err = cmdBump(c.args)
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: 期望错误含 %q，得 %v", c.name, c.want, err)
		}
	}
	// 全部失败路径零写入。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if events, _ := s.ReadEvents(); len(events) != 0 {
		t.Fatalf("失败路径不应有 changelog 事件，得 %d", len(events))
	}
}

// TestAddRejectsNewlines（P1-5）：任一字段含 \n/\r → 拒绝（「条目=单行」不变量），
// 错误文案指明改法，且库零写入。
func TestAddRejectsNewlines(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	cases := []struct {
		name string
		args []string
	}{
		{"summary LF", []string{"--data", data, "general", "09-10", "第一段\n第二段", "根因", "修复"}},
		{"root_cause CRLF", []string{"--data", data, "general", "09-10", "摘要", "根因\r\n续行", "修复"}},
		{"fix CR", []string{"--data", data, "general", "09-10", "摘要", "根因", "修复\r尾"}},
		{"date LF", []string{"--data", data, "general", "09-10\n", "摘要", "根因", "修复"}},
	}
	for _, c := range cases {
		err := cmdAdd(c.args)
		if err == nil || !strings.Contains(err.Error(), "字段禁换行，多段内容用分号/①②连接") {
			t.Fatalf("%s: 应拒绝并指明改法，得 %v", c.name, err)
		}
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if entries, _ := s.ListShard("general"); len(entries) != 0 {
		t.Fatalf("拒绝路径库应零条目，得 %d", len(entries))
	}
	if events, _ := s.ReadEvents(); len(events) != 0 {
		t.Fatalf("拒绝路径 changelog 应零事件，得 %d", len(events))
	}
}

// TestSyncApplyCLI：命令级双机同步——库 A（只见 changelog 首行）经
// cmdSyncApply 与库 B（全量）收敛；幂等重跑零写入；同 ref 双机条目 merge
// 后不冲突、两条共存（exit 0）。
func TestSyncApplyCLI(t *testing.T) {
	// 库 B：全量（add → bump 两事件）。
	dataB := filepath.Join(t.TempDir(), "dataB")
	if err := cmdAdd([]string{"--data", dataB, "general", "09-10", "摘要v1", "根因", "修复"}); err != nil {
		t.Fatal(err)
	}
	if err := cmdBump([]string{"--data", dataB, "general", "1"}); err != nil {
		t.Fatal(err)
	}
	sB, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	defer sB.Close()
	entriesB, err := sB.ListShard("general")
	if err != nil || len(entriesB) != 1 {
		t.Fatalf("库 B 基线: %v n=%d", err, len(entriesB))
	}
	eid := entriesB[0].EntryID
	if entriesB[0].HitCount != 2 {
		t.Fatalf("库 B bump 后 hit 应 2，得 %d", entriesB[0].HitCount)
	}

	// 库 A：只见过 changelog 首行（=git pull 之前的旧状态）——用首行重建
	//（BuildFromChangelog 支持 add 重放），再换入全量 changelog（=git pull）。
	rawB, err := os.ReadFile(filepath.Join(dataB, "changelog.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(rawB), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("库 B changelog 应 2 行，得 %d", len(lines))
	}
	dataA := filepath.Join(t.TempDir(), "dataA")
	if err := os.MkdirAll(dataA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataA, "changelog.jsonl"),
		[]byte(lines[0]+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdRebuild([]string{"--data", dataA}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataA, "changelog.jsonl"), rawB, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := cmdSyncApply([]string{"--data", dataA}); err != nil {
		t.Fatalf("sync-apply: %v", err)
	}
	sA, err := store.Open(dataA)
	if err != nil {
		t.Fatal(err)
	}
	defer sA.Close()
	entriesA, err := sA.ListShard("general")
	if err != nil || len(entriesA) != 1 {
		t.Fatalf("库 A 同步后应 1 条: %v n=%d", err, len(entriesA))
	}
	// entry_id 收敛（重放不生成新 id）+ 计数/正文一致。
	if entriesA[0].EntryID != eid {
		t.Fatalf("entry_id 应收敛为 %s，得 %s", eid, entriesA[0].EntryID)
	}
	if entriesA[0].HitCount != entriesB[0].HitCount {
		t.Fatalf("hit_count 不一致: A=%d B=%d", entriesA[0].HitCount, entriesB[0].HitCount)
	}
	bodyA, _, _ := sA.GetBody(entriesA[0].EntryID)
	bodyB, _, _ := sB.GetBody(eid)
	if bodyA != bodyB {
		t.Fatalf("正文应一致: A=%q B=%q", bodyA, bodyB)
	}

	// 幂等：重跑零写入（changelog 逐字节不变）。
	before, _ := os.ReadFile(filepath.Join(dataA, "changelog.jsonl"))
	if err := cmdSyncApply([]string{"--data", dataA}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dataA, "changelog.jsonl"))
	if string(before) != string(after) {
		t.Fatal("幂等重跑不得改动 changelog")
	}

	// 撞 ref 不冲突：库 C 本地独立 add 同 (shard,ref)（不同 entry_id，ref=1
	// 由空库 NextLessonRef 生成），换入库 B 的 changelog 后 merge → exit 0、
	// 两条共存、标题各自保留（schema v2：ref 只是展示序号，不是身份）。
	dataC := filepath.Join(t.TempDir(), "dataC")
	if err := cmdAdd([]string{"--data", dataC, "general", "09-10", "本地不同内容", "根因", "修复"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataC, "changelog.jsonl"), rawB, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdSyncApply([]string{"--data", dataC}); err != nil {
		t.Fatalf("同 ref 不同 entry_id 不应冲突（exit 0），得 %v", err)
	}
	sC, err := store.Open(dataC)
	if err != nil {
		t.Fatal(err)
	}
	defer sC.Close()
	cs, err := sC.ListShard("general")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("共存后库 C 应 2 条，得 %d", len(cs))
	}
	byTitle := map[string]store.Entry{}
	for _, e := range cs {
		if e.Ref != "1" {
			t.Fatalf("两条应同为通用编号 ref=1，得 %q（%s）", e.Ref, e.Title)
		}
		byTitle[e.Title] = e
	}
	local, okLocal := byTitle["本地不同内容"]
	synced, okSynced := byTitle["摘要v1"]
	if !okLocal || !okSynced {
		t.Fatalf("两条标题都应保留，得 %v", byTitle)
	}
	if local.EntryID == synced.EntryID {
		t.Fatalf("两条 entry_id 应不同，得同一 %s", local.EntryID)
	}
	if synced.EntryID != eid {
		t.Fatalf("同步条目 entry_id 应收敛为库 B 侧 %s，得 %s", eid, synced.EntryID)
	}
}
