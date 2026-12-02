// edit_cli_test.go：zb edit 命令级测试（假根沙箱=临时 data 目录，复用
// removeSetup 建库；断言覆盖：字段更新/未给字段保持原值/changelog 尾行
// op=update/全同 noop 零写入/校验拒绝路径/--tags 三态（更新/清除/非法拒/
// 互斥/缺省保持）与 rebuild 重放一致性）。
package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"zb/internal/store"
)

func TestEditUpdatesTitleAndBody(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	bodyFile := filepath.Join(t.TempDir(), "new-body.md")
	newBody := "1 | 09-20 | 新标题 | 根因甲 | 修复甲\n追加：Mac 侧同根因案例行（合并操作形态）"
	if err := os.WriteFile(bodyFile, []byte(newBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--id", strconv.FormatInt(id, 10), "--title", "新标题", "--body-file", bodyFile}); err != nil {
		t.Fatalf("cmdEdit: %v", err)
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
	if e.Title != "新标题" {
		t.Fatalf("title 应已更新，得 %q", e.Title)
	}
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil || !ok {
		t.Fatalf("GetBody: ok=%v err=%v", ok, err)
	}
	if body != newBody {
		t.Fatalf("body 应为文件内容，得 %q", body)
	}
	// 未给的字段保持原值（dateRaw/hitCount/正文外元数据）。
	if e.DateRaw != "09-20" || e.HitCount != 1 {
		t.Fatalf("未给字段应保持原值: %+v", e)
	}
	// changelog 尾行 op=update（与既有 update 事件同构）。
	evs, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 || evs[len(evs)-1].Op != store.OpUpdate ||
		evs[len(evs)-1].Payload.Body != newBody {
		t.Fatalf("changelog 尾应 update 事件带新正文，得 %+v", evs[len(evs)-1])
	}
}

func TestEditNoopWhenIdentical(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["knowledge/experiment/topic-x"]
	s0, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s0.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	s0.Close()
	// 同值编辑：title/summary 给现值 → PutEntry 全同 → noop 零写入零日志。
	if err := cmdEdit([]string{"--data", data, "--kind", "knowledge",
		"--id", strconv.FormatInt(id, 10), "--title", "kb 标题", "--summary", "kb 摘要"}); err != nil {
		t.Fatalf("cmdEdit 同值: %v", err)
	}
	s1, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	after, err := s1.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("noop 应零新事件，before=%d after=%d", len(before), len(after))
	}
}

func TestEditValidation(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	kbID := ids["knowledge/experiment/topic-x"]
	emptyFile := filepath.Join(t.TempDir(), "empty.md")
	if err := os.WriteFile(emptyFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"kind 必填", []string{"--data", data, "--id", "1"}, "--kind"},
		{"寻址必填", []string{"--data", data, "--kind", "lesson"}, "必须给其一"},
		{"空跑拒绝", []string{"--data", data, "--kind", "lesson", "--id", strconv.FormatInt(id, 10)}, "至少给"},
		{"不存在", []string{"--data", data, "--kind", "lesson", "--id", "99999", "--title", "x"}, "不存在"},
		{"kind 不符", []string{"--data", data, "--kind", "knowledge",
			"--id", strconv.FormatInt(id, 10), "--title", "x"}, "不符"},
		{"标题换行", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--title", "a\nb"}, "禁换行"},
		{"body 文件缺失", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--body-file", filepath.Join(t.TempDir(), "nope.md")}, "读 --body-file"},
		{"body 空文件", []string{"--data", data, "--kind", "knowledge",
			"--id", strconv.FormatInt(kbID, 10), "--body-file", emptyFile}, "为空文件"},
	}
	for _, c := range cases {
		if err := cmdEdit(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 期望错误含 %q，得 %v", c.name, c.want, err)
		}
	}
	// 拒绝路径零改动：条目数与正文不变。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	es := mustListStore(t, s)
	if len(es) != 3 {
		t.Fatalf("拒绝路径应零改动（3 条），得 %d", len(es))
	}
	for _, e := range es {
		if _, ok, _ := s.GetBody(e.EntryID); !ok {
			t.Fatalf("id=%d 正文应未动", e.ID)
		}
	}
}

// ---- --tags/--tags-clear（三态语义 + 重放一致性） ----

// TestEditTagsUpdateAndRebuild：仅 --tags（无其他字段）也是合法编辑；更新
// 落库+changelog 尾事件带新 tags；rebuild 重放后 tags 保持新值（领域致命项
// 1：update payload 缺 tags 或重放不消费=双机同步后回填全丢=假标注）。
func TestEditTagsUpdateAndRebuild(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--id", strconv.FormatInt(id, 10), "--tags", "cpp,macos"}); err != nil {
		t.Fatalf("cmdEdit --tags: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.GetEntryByID(id)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if e.Tags != "cpp,macos" {
		s.Close()
		t.Fatalf("tags 应为 cpp,macos，得 %q", e.Tags)
	}
	evs, err := s.ReadEvents()
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	if last := evs[len(evs)-1]; last.Op != store.OpUpdate || last.Payload.Tags != "cpp,macos" {
		t.Fatalf("changelog 尾应 update 事件带新 tags，得 op=%s tags=%q", last.Op, last.Payload.Tags)
	}
	// rebuild 重放一致性：id 会重排，按 (kind,shard,ref) 找回断言。
	if err := cmdRebuild([]string{"--data", data}); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	s2, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	found := false
	for _, e := range mustListStore(t, s2) {
		if e.Kind == store.KindLesson && e.Shard == "general" && e.Ref == "1" {
			found = true
			if e.Tags != "cpp,macos" {
				t.Fatalf("rebuild 后 tags 应保持 cpp,macos，得 %q", e.Tags)
			}
		}
	}
	if !found {
		t.Fatal("rebuild 后未找回 lesson general/1")
	}
}

// TestEditTagsClear：--tags-clear 清空为 ""（=通用恒注入）。
func TestEditTagsClear(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--id", strconv.FormatInt(id, 10), "--tags", "cpp"}); err != nil {
		t.Fatalf("cmdEdit --tags: %v", err)
	}
	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--id", strconv.FormatInt(id, 10), "--tags-clear"}); err != nil {
		t.Fatalf("cmdEdit --tags-clear: %v", err)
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
	if e.Tags != "" {
		t.Fatalf("--tags-clear 后 tags 应为空串，得 %q", e.Tags)
	}
}

// TestAddPendingRejectsUnknownTag：CLI add --pending 保持严格标签校验（fail-closed），
// 未知标签返回含「未知标签」的 error 且不产生候选记录。
func TestAddPendingRejectsUnknownTag(t *testing.T) {
	data := filepath.Join(t.TempDir(), "db")
	err := addPending(data, "general", "", "测试摘要", "根因", "修复", "nosuchtag")
	if err == nil {
		t.Fatal("addPending 传未知标签应返回 error")
	}
	if !strings.Contains(err.Error(), "未知标签") {
		t.Fatalf("期望错误含「未知标签」，得 %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cands, err := s.ListCandidates("")
	if err != nil || len(cands) != 0 {
		t.Fatalf("拒收后不应产生候选记录: cands=%v err=%v", cands, err)
	}
}

// TestEditTagsValidation：非法 slug fail-closed（库内不变+零事件）、
// --tags/--tags-clear 互斥、tags 值禁换行（与 title/summary 同口径）。
func TestEditTagsValidation(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	s0, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s0.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	s0.Close()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"非法 slug", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--tags", "nosuchtag", "--title", "x"}, "未知标签"},
		{"互斥同传", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--tags", "cpp", "--tags-clear"}, "互斥"},
		{"tags 换行", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--tags", "cpp\nmacos"}, "禁换行"},
	}
	for _, c := range cases {
		if err := cmdEdit(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 期望错误含 %q，得 %v", c.name, c.want, err)
		}
	}
	// 拒绝路径零改动：tags/title 保持原值+零新事件。
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e, err := s.GetEntryByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if e.Tags != "" || e.Title != "标题甲" {
		t.Fatalf("拒绝执行不得改库: %+v", e)
	}
	after, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("拒绝路径应零新事件，before=%d after=%d", len(before), len(after))
	}
}

// TestEditKeepsTagsWhenFlagAbsent：未传 --tags 时编辑其他字段，tags 保持
// 原值（三态缺省语义回归；原值非空才有区分度，AddEntry 直建带标签条目）。
func TestEditKeepsTagsWhenFlagAbsent(t *testing.T) {
	data, _ := removeSetup(t)
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "3", Title: "带标签教训",
		DateRaw: "09-25", DateNorm: "2026-09-25", HitCount: 1,
		Tags: "zb,toolchain", Body: "3 | 09-25 | 带标签教训 | 根因 | 修复",
	}); err != nil {
		s.Close()
		t.Fatalf("AddEntry: %v", err)
	}
	var id int64
	for _, e := range mustListStore(t, s) {
		if e.Shard == "general" && e.Ref == "3" {
			id = e.ID
		}
	}
	s.Close()
	if id == 0 {
		t.Fatal("未找到 general/3")
	}
	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--id", strconv.FormatInt(id, 10), "--title", "改标题不动标签"}); err != nil {
		t.Fatalf("cmdEdit: %v", err)
	}
	s2, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	e, err := s2.GetEntryByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if e.Title != "改标题不动标签" || e.Tags != "zb,toolchain" {
		t.Fatalf("title 应更新且 tags 保持原值: %+v", e)
	}
}

// ---- --shard（分片迁移） ----

// TestEditShardMigrationAndRebuild：--shard 迁移 lesson 条目分片——库行 shard
// 变更、其余字段保持原值；changelog 尾事件 op=update 且 payload.Shard=新值；
// rebuild 重放（applyEvent→updateEntryByID SET shard）后迁移不回退。
func TestEditShardMigrationAndRebuild(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	if err := cmdEdit([]string{"--data", data, "--kind", "lesson",
		"--id", strconv.FormatInt(id, 10), "--shard", "zcode"}); err != nil {
		t.Fatalf("cmdEdit --shard: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.GetEntryByID(id)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if e.Shard != "zcode" || e.Ref != "1" || e.Title != "标题甲" || e.HitCount != 1 {
		s.Close()
		t.Fatalf("迁移后应仅 shard 变更: %+v", e)
	}
	evs, err := s.ReadEvents()
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	if last := evs[len(evs)-1]; last.Op != store.OpUpdate || last.Payload.Shard != "zcode" {
		t.Fatalf("changelog 尾应 update 事件带新 shard，得 op=%s shard=%q", last.Op, last.Payload.Shard)
	}
	// rebuild 重放一致性：id 重排，按 (kind,shard,ref) 找回断言。
	if err := cmdRebuild([]string{"--data", data}); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	s2, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	found := false
	for _, e := range mustListStore(t, s2) {
		if e.Kind == store.KindLesson && e.Shard == "zcode" && e.Ref == "1" {
			found = true
			if e.Title != "标题甲" {
				t.Fatalf("rebuild 后 title 漂移: %+v", e)
			}
		}
		if e.Kind == store.KindLesson && e.Shard == "general" && e.Ref == "1" {
			t.Fatalf("旧分片位不应残留行: %+v", e)
		}
	}
	if !found {
		t.Fatal("rebuild 后未找回 lesson zcode/1")
	}
}

// TestEditShardValidation：lesson 非法 shard 拒绝（错误列白名单合法值）；
// knowledge 自由主题非空即可（含中文分片名）；仅 --shard 也是合法编辑意图
// （不触发「至少给一个」空跑拒绝）；拒绝路径零写入。
func TestEditShardValidation(t *testing.T) {
	data, ids := removeSetup(t)
	id := ids["lesson/general/1"]
	kbID := ids["knowledge/experiment/topic-x"]
	s0, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s0.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	s0.Close()
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"lesson 非法分片", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--shard", "ml-graph"}, "白名单"},
		{"空跑拒绝", []string{"--data", data, "--kind", "lesson",
			"--id", strconv.FormatInt(id, 10), "--shard", ""}, "至少给"},
	}
	for _, c := range cases {
		if err := cmdEdit(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 期望错误含 %q，得 %v", c.name, c.want, err)
		}
	}
	// knowledge 迁到自由主题分片（任务场景形态：中文分片名）。
	if err := cmdEdit([]string{"--data", data, "--kind", "knowledge",
		"--id", strconv.FormatInt(kbID, 10), "--shard", "工具与平台特性"}); err != nil {
		t.Fatalf("knowledge --shard: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	kb, err := s.GetEntryByID(kbID)
	if err != nil {
		t.Fatal(err)
	}
	if kb.Shard != "工具与平台特性" {
		t.Fatalf("knowledge shard 应已迁移，得 %q", kb.Shard)
	}
	// lesson 条目在拒绝路径后未动（仍在原分片）。
	le, err := s.GetEntryByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if le.Shard != "general" {
		t.Fatalf("拒绝路径不得改库，lesson shard=%q", le.Shard)
	}
	after, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	// 仅 knowledge 迁移产生 1 条新 update 事件；两次拒绝路径零事件。
	if len(after) != len(before)+1 {
		t.Fatalf("事件数 before=%d after=%d（期望恰 +1 条 knowledge 迁移）", len(before), len(after))
	}
	if last := after[len(after)-1]; last.Payload.Shard != "工具与平台特性" {
		t.Fatalf("尾事件 payload.Shard=%q", last.Payload.Shard)
	}
}
