// handle_test.go：短句柄（entry_id 最短唯一后缀）的生成、解析与按身份 bump（T4）。
package store

import (
	"fmt"
	"strings"
	"testing"
)

// TestShortestHandlesLengtheningAndFallback：4 位撞车自动加长；'_' 与大小写
// 不敏感；归一化后仍无法区分时退回完整原 ID（不伪造「唯一」）。
func TestShortestHandlesLengtheningAndFallback(t *testing.T) {
	ids := []string{"zb_a_1_ce1e", "zb_a_2_xce1e", "zb_b_3_ab12"}
	m := shortestHandles(ids)
	// A 的 4 位后缀 ce1e 同时是 B（xce1e）的后缀 → 不能选；5 位各自唯一。
	if got := m[ids[0]]; got != "1ce1e" {
		t.Fatalf("A handle=%q（期望加长到 1ce1e）", got)
	}
	if got := m[ids[1]]; got != "xce1e" {
		t.Fatalf("B handle=%q（期望 xce1e）", got)
	}
	if got := m[ids[2]]; got != "ab12" {
		t.Fatalf("C handle=%q（期望最小 4 位 ab12）", got)
	}
	// 大小写与下划线不敏感：同一组 ID 换形输入得到同样的句柄。
	m2 := shortestHandles([]string{"ZB_A_1_CE1E", "zb_a_2_xce1e"})
	if m2["ZB_A_1_CE1E"] != "1ce1e" || m2["zb_a_2_xce1e"] != "xce1e" {
		t.Fatalf("归一化不一致: %+v", m2)
	}
	// 边界：两个 ID 去 '_' + 小写后同形 → 全后缀均不唯一，退回完整原 ID。
	dup := shortestHandles([]string{"zb_a_b", "z_b_ab"})
	if dup["zb_a_b"] != "zb_a_b" || dup["z_b_ab"] != "z_b_ab" {
		t.Fatalf("同形归一化应退回全 ID: %+v", dup)
	}
}

// TestHandleMapResolveRoundtrip：真实库（随机 entry_id）下 HandleMap 给出
// 4 位小写无下划线的唯一后缀，ResolveHandle 对句柄/完整 ID/#前缀/大写均能
// 解析回同一条目；0 命中与 <4 字符 fail-closed。
func TestHandleMapResolveRoundtrip(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	var ids []string
	for i, title := range []string{"甲", "乙", "丙"} {
		id, err := s.AddEntry(Payload{
			Kind: KindLesson, Shard: "general", Ref: fmt.Sprintf("%d", i+1),
			Title: title, DateRaw: "09-10", DateNorm: "2026-09-10", HitCount: 1,
			Body: fmt.Sprintf("%d | 09-10 | %s | r | f", i+1, title),
		})
		if err != nil {
			t.Fatalf("AddEntry %s: %v", title, err)
		}
		ids = append(ids, id)
	}
	m, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != len(ids) {
		t.Fatalf("HandleMap 条数=%d（期望 %d）", len(m), len(ids))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		h := m[id]
		if len(h) < minHandleLen || strings.Contains(h, "_") || h != strings.ToLower(h) {
			t.Fatalf("handle 形态不符（≥4/小写/无下划线）: id=%s h=%q", id, h)
		}
		if seen[h] {
			t.Fatalf("handle 撞车: %q", h)
		}
		seen[h] = true
		for _, probe := range []string{h, id, "#" + h, "#" + strings.ToUpper(h)} {
			e, err := s.ResolveHandle(probe)
			if err != nil {
				t.Fatalf("ResolveHandle(%q): %v", probe, err)
			}
			if e.EntryID != id {
				t.Fatalf("ResolveHandle(%q) 解析到 %s（期望 %s）", probe, e.EntryID, id)
			}
		}
	}
	if _, err := s.ResolveHandle("zzzz"); err == nil || !strings.Contains(err.Error(), "无匹配") {
		t.Fatalf("0 命中应报「无匹配」，得 %v", err)
	}
	if _, err := s.ResolveHandle("abc"); err == nil || !strings.Contains(err.Error(), "至少 4 字符") {
		t.Fatalf("<4 字符应报「至少 4 字符」，得 %v", err)
	}
}

// TestResolveHandleAmbiguousListsCandidates：后缀命中多条时 fail-closed，
// 错误列出全部候选完整 entry_id，并提示加长；加长后的 canonical 句柄可解析。
func TestResolveHandleAmbiguousListsCandidates(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	_, idA, err := s.PutEntry(Payload{
		Kind: KindLesson, Shard: "general", Ref: "1", EntryID: "zb_a_1_ce1e",
		Title: "甲", DateRaw: "09-10", DateNorm: "2026-09-10", HitCount: 1,
		Body: "1 | 09-10 | 甲 | r | f",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, idB, err := s.PutEntry(Payload{
		Kind: KindLesson, Shard: "general", Ref: "2", EntryID: "zb_a_2_xce1e",
		Title: "乙", DateRaw: "09-10", DateNorm: "2026-09-10", HitCount: 1,
		Body: "2 | 09-10 | 乙 | r | f",
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	// ce1e 是 B 的后缀，不能作为 A 的 canonical 句柄。
	if m[idA] == "ce1e" {
		t.Fatalf("A 的 handle 不应为 ce1e（B 以 ce1e 结尾，必然歧义）: %+v", m)
	}
	_, err = s.ResolveHandle("ce1e")
	if err == nil {
		t.Fatal("ce1e 应多命中 fail-closed")
	}
	for _, want := range []string{"命中 2 条", idA, idB, "加长"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("歧义错误应含 %q，得 %v", want, err)
		}
	}
	for id, h := range m {
		e, err := s.ResolveHandle(h)
		if err != nil {
			t.Fatalf("canonical handle %q 应可解析: %v", h, err)
		}
		if e.EntryID != id {
			t.Fatalf("canonical handle %q 解析到 %s（期望 %s）", h, e.EntryID, id)
		}
	}
}
