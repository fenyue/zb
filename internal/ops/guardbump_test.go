// guardbump_test.go：围栏命中聚合 bump 闭环（B2 #5）+建议终态回写。
// 假根+假库（store 纯 Go SQLite，零真实环境）。promptTune 的 guard-rule
// 起草段随 headless 路径退役删除（tune 建议改由确定性引擎生成）。
package ops

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
	"zb/internal/store"
)

// newBumpFixture 建假根：guard-rules.json（U-001 lesson#5 / U-002 无 lesson /
// H-001 lesson#7）+ 当日命中（U-001 x3、H-001 x2、U-002 x1、R-pyc x1——
// R-pyc 走内置清单常量映射 #147，修复轮 ③）+ 昨日命中（U-001 x9 窗外
// 不计）+ 假库三条 lessons（zcode#5、general#7、zcode#147）。
// 返回 runner（Now 固定）与库目录。
func newBumpFixture(t *testing.T) (*Runner, string) {
	t.Helper()
	dataRoot := t.TempDir()
	dbDir := filepath.Join(dataRoot, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	five, seven := 5, 7
	rf := guard.RulesFile{
		Version: 1,
		UserRules: []guard.UserRule{
			{ID: "U-001", Kind: "deny", Tool: "bash", Pattern: "x", Reason: "r", LessonID: &five, Enabled: true, Source: "manual"},
			{ID: "U-002", Kind: "ask", Tool: "any", Pattern: "y", Reason: "r", Enabled: true, Source: "manual"},
		},
		Hints: []guard.Hint{
			{ID: "H-001", Signature: "s", Context: "c", LessonID: &seven, Enabled: true},
		},
	}
	if err := guard.SaveRules(dataRoot, rf); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	yday := now.AddDate(0, 0, -1)
	var b strings.Builder
	for i := 0; i < 3; i++ {
		writeHitLine(&b, now, "U-001")
	}
	for i := 0; i < 2; i++ {
		writeHitLine(&b, now, "H-001")
	}
	writeHitLine(&b, now, "U-002")
	writeHitLine(&b, now, "R-pyc")
	for i := 0; i < 9; i++ { // 昨日命中：聚合窗=当日，不计
		writeHitLine(&b, yday, "U-001")
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "guard-hits.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	// 假库三条 lessons（bump 目标；hit_count 起点 1）。#147=R-pyc 内置
	// 映射目标（python -c 转义教训属 zcode 分片）。
	s, err := store.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []store.Payload{
		{Kind: store.KindLesson, Shard: "zcode", Ref: "5", Title: "t5", Body: "b5", HitCount: 1},
		{Kind: store.KindLesson, Shard: "general", Ref: "7", Title: "t7", Body: "b7", HitCount: 1},
		{Kind: store.KindLesson, Shard: "zcode", Ref: "147", Title: "t147", Body: "b147", HitCount: 1},
	} {
		if _, _, err := s.PutEntry(p); err != nil {
			s.Close()
			t.Fatal(err)
		}
	}
	s.Close()

	dirs := NewDirs(dataRoot)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(dirs, "")
	r.IndexDB = filepath.Join(dbDir, store.IndexDBFile)
	r.Now = func() time.Time { return now }
	return r, dbDir
}

func writeHitLine(b *strings.Builder, ts time.Time, rule string) {
	line, _ := json.Marshal(map[string]any{
		"ts": ts.Format(time.RFC3339), "rule": rule, "action": "deny", "paths": []string{}, "project": "p", "cmd": "c",
	})
	b.Write(line)
	b.WriteByte('\n')
}

// TestGuardBumpAggregate 幂等：首轮 bump 两个带 lesson 的对（note 记数），
// 同日重跑零 bump（状态文件幂等）。
func TestGuardBumpAggregate(t *testing.T) {
	r, dbDir := newBumpFixture(t)
	now := r.now()
	note := r.guardBump(now)
	// note 稳定序=字典序："H-001#7 x2; R-pyc#147 x1; U-001#5 x3"——R-pyc
	// 走内置清单常量映射（修复轮 ③，规则文件未声明也参与）；U-002（无
	// lesson）不入 note；昨日 9 次不计。
	if note != "bumped: H-001#7 x2; R-pyc#147 x1; U-001#5 x3" {
		t.Fatalf("note 不符: %q", note)
	}
	s, err := store.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, want := range []struct{ shard, ref string }{
		{"zcode", "5"}, {"general", "7"}, {"zcode", "147"},
	} {
		entries, err := s.ListShard(want.shard)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range entries {
			if e.Ref == want.ref {
				found = true
				if e.HitCount != 2 {
					t.Fatalf("%s#%s hit_count 应 +1 → 2，得 %d", want.shard, want.ref, e.HitCount)
				}
			}
		}
		if !found {
			t.Fatalf("lessons %s#%s 缺失", want.shard, want.ref)
		}
	}
	// 幂等：同日第二轮零 bump（note 空）。
	if note2 := r.guardBump(now); note2 != "" {
		t.Fatalf("同日重跑应零 bump: %q", note2)
	}
	// 状态文件存在且日期=当日。
	var st struct {
		Date string          `json:"date"`
		Done map[string]bool `json:"done"`
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(r.Dirs.Root), "guard-bump-state.json"))
	if err != nil {
		t.Fatalf("状态文件应存在: %v", err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Date != now.Format("2006-01-02") || !st.Done["U-001"] || !st.Done["H-001"] || !st.Done["R-pyc"] {
		t.Fatalf("状态文件不符: %+v", st)
	}
}

// TestGuardBumpDegraded：IndexDB 空=零 bump；lesson 不存在=跳过该对不报错。
func TestGuardBumpDegraded(t *testing.T) {
	r, _ := newBumpFixture(t)
	r.IndexDB = "" // 无库路径降级
	if note := r.guardBump(r.now()); note != "" {
		t.Fatalf("无库应零 bump: %q", note)
	}

	// lesson 缺失：规则指到不存在的编号——该对跳过，其余照常（R-pyc 内置
	// 映射 #147 仍在 fixture 库中照常 bump）。
	r2, _ := newBumpFixture(t)
	nine := 9
	rf, _ := guard.LoadRules(filepath.Dir(r2.Dirs.Root))
	rf.UserRules[0].LessonID = &nine // U-001 → 不存在的 #9
	if err := guard.SaveRules(filepath.Dir(r2.Dirs.Root), rf); err != nil {
		t.Fatal(err)
	}
	if note := r2.guardBump(r2.now()); note != "bumped: H-001#7 x2; R-pyc#147 x1" {
		t.Fatalf("缺失 lesson 的对应跳过: %q", note)
	}
}

// TestGuardBumpAmbiguousRefSkips：schema v2 起 ref 允许重复（双机各自取号/
// 导入撞号）——规则映射的编号命中多条时无法唯一定位，该对跳过（fail-open
// 记日志），其余对照常 bump；歧义对的两条计数均不得变化。
func TestGuardBumpAmbiguousRefSkips(t *testing.T) {
	r, dbDir := newBumpFixture(t)
	s, err := store.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	// 追加 cpp#7（与 fixture 的 general#7 撞号）。ref 重复必须走 AddEntry：
	// PutEntry 无 EntryID 时按 (kind,ref) 定位，会把既有行改成迁移而非新增。
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindLesson, Shard: "cpp", Ref: "7", Title: "t7-dup",
		Body: "b7-dup", HitCount: 1,
	}); err != nil {
		s.Close()
		t.Fatalf("AddEntry: %v", err)
	}
	s.Close()

	note := r.guardBump(r.now())
	if note != "bumped: R-pyc#147 x1; U-001#5 x3" {
		t.Fatalf("歧义编号（H-001#7）应跳过: %q", note)
	}
	s2, err := store.Open(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	for _, shard := range []string{"general", "cpp"} {
		es, err := s2.ListShard(shard)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			if e.Ref == "7" && e.HitCount != 1 {
				t.Fatalf("%s#7 不得被 bump: %+v", shard, e)
			}
		}
	}
	// 幂等状态：歧义对未记 Done（下一日/修复后仍可重试），其余已记。
	var st struct {
		Done map[string]bool `json:"done"`
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(r.Dirs.Root), "guard-bump-state.json"))
	if err != nil {
		t.Fatalf("状态文件应存在: %v", err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Done["H-001"] || !st.Done["U-001"] || !st.Done["R-pyc"] {
		t.Fatalf("歧义对不应记 Done: %+v", st.Done)
	}
}

// TestGuardBumpDayCounts：聚合窗=当日本地时区（昨日/坏行/空 rule 跳过）。
func TestGuardBumpDayCounts(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	var b strings.Builder
	writeHitLine(&b, now, "A")
	writeHitLine(&b, now.AddDate(0, 0, -1), "A") // 昨日
	b.WriteString("{broken\n")                   // 坏行
	b.WriteString("\n")                          // 空行
	writeHitLine(&b, now, "")
	b.WriteString(`{"ts":"` + now.Format(time.RFC3339) + `","rule":"A","probe":true}` + "\n") // 探针行：不计
	if err := os.WriteFile(filepath.Join(dir, "guard-hits.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got := guardBumpDayCounts(dir, now.Format("2006-01-02"))
	if got["A"] != 1 {
		t.Fatalf("当日 A 应计 1（昨日/坏行/空 rule/探针行不计）: %v", got)
	}
}

// TestSetSuggestFinalStatus：终态回写枚举校验+reason 落盘。
func TestSetSuggestFinalStatus(t *testing.T) {
	dataRoot := t.TempDir()
	dirs := NewDirs(dataRoot)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	sug := `{"date":"2026-09-12","items":[{"id":"a1","title":"t","level":"中","category":"guard-rule","evidence":"e","suggestion":"s","ts":"t"}]}`
	if err := os.WriteFile(SuggestPath(dirs, "2026-09-12"), []byte(sug), 0o644); err != nil {
		t.Fatal(err)
	}
	// 非终态枚举拒绝（用户态 accepted 不能从这里伪造）。
	if _, err := SetSuggestFinalStatus(dirs, "2026-09-12", "a1", SuggestAccepted, ""); err == nil {
		t.Fatal("accepted 应被终态入口拒绝")
	}
	got, err := SetSuggestFinalStatus(dirs, "2026-09-12", "a1", SuggestImplemented, "已合入规则表（U-001）")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 1 || got.Items[0].Status != SuggestImplemented || got.Items[0].Reason != "已合入规则表（U-001）" {
		t.Fatalf("终态回显不符: %+v", got.Items[0])
	}
	list, err := LoadTuneSuggests(dirs)
	if err != nil || list[0].Items[0].Status != SuggestImplemented {
		t.Fatalf("落盘后再读: %+v %v", list, err)
	}
	if _, err := SetSuggestFinalStatus(dirs, "2026-09-12", "nope", SuggestImplemented, "r"); err == nil {
		t.Fatal("未知条目应报错")
	}
}
