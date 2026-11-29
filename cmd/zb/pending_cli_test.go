// pending_cli_test.go：add --pending 分支——入队不入库（零 entry/零
// changelog）、同签名重提拒非零退出、非法 shard 拒、--basic 互斥拒、
// promote 闭环可终审（条目行竖线转义无损）。临时库零真实环境。
package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

func TestAddPending(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	argv := func() []string {
		return []string{"--data", data, "--pending", "zcode", "10-18",
			"未读先写必失败", "Edit 前未 Read|会话无缓存", "先 Read 再 Edit"}
	}
	if err := cmdAdd(argv()); err != nil {
		t.Fatalf("add --pending: %v", err)
	}
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	// 不入库：零 entry、零 changelog、恰 1 条待审候选。
	entries, err := s.ListShard("zcode")
	if err != nil || len(entries) != 0 {
		t.Fatalf("--pending 不应入库: %v %v", entries, err)
	}
	events, err := s.ReadEvents()
	if err != nil || len(events) != 0 {
		t.Fatalf("--pending 不应产生 changelog: %v %v", events, err)
	}
	cands, err := s.ListCandidates("")
	if err != nil || len(cands) != 1 {
		t.Fatalf("应恰 1 条候选: %v %v", cands, err)
	}
	c := cands[0]
	if c.Kind != store.KindLesson || c.Status != store.CandStatusCandidate {
		t.Fatalf("候选形态不符: %+v", c)
	}
	if !strings.Contains(c.Note, "cli") {
		t.Fatalf("note 应含来源 cli: %q", c.Note)
	}
	// 提交材料逐字持久化（含竖线；人审预填数据源）。
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		t.Fatalf("draft 非法 JSON: %v", err)
	}
	if d.Summary != "未读先写必失败" || d.RootCause != "Edit 前未 Read|会话无缓存" || d.Fix != "先 Read 再 Edit" {
		t.Fatalf("提交材料应逐字持久化: %+v", d)
	}
	// 同签名重提 → pending 撞车拒（非零退出）。
	if err := cmdAdd(argv()); err == nil {
		t.Fatal("同签名重提应拒")
	} else if !strings.Contains(err.Error(), "待审") {
		t.Fatalf("拒因应指明待审撞车: %v", err)
	}
	// 校验拒：非法 shard。
	if err := cmdAdd([]string{"--data", data, "--pending", "nope", "10-18", "s", "r", "f"}); err == nil {
		t.Fatal("非法 shard 应拒")
	}
	// --pending 与 --basic 互斥。
	if err := cmdAdd([]string{"--data", data, "--pending", "--basic", "zcode", "10-18", "s", "r", "f"}); err == nil {
		t.Fatal("--pending --basic 应互斥拒")
	}
	// 互斥/校验拒均零副作用：仍恰 1 条候选。
	cands, err = s.ListCandidates("")
	if err != nil || len(cands) != 1 {
		t.Fatalf("拒后应仍 1 条候选: %v %v", cands, err)
	}
	// /kb 终审闭环：promote 该候选入库成功，条目行竖线转义无损。
	pr, err := s.PromoteCandidate(store.PromoteInput{ID: c.ID, Shard: "zcode",
		Summary: "未读先写必失败", RootCause: "Edit 前未 Read|会话无缓存",
		Fix: "先 Read 再 Edit", Date: "2026-10-18", Now: time.Now()})
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	want := "1 | 2026-10-18 | 未读先写必失败 | Edit 前未 Read\\|会话无缓存 | 先 Read 再 Edit"
	if pr.Body != want {
		t.Fatalf("条目行不符:\n got: %s\nwant: %s", pr.Body, want)
	}
}
