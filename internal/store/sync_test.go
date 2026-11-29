// sync_test.go：zb sync-apply 对账与重放测试。
// 场景：①双库收敛（库 A 只见过 changelog 前 3 行 → 补齐后与全量库 B 逐项
// 一致，changelog 零追加，幂等重跑零变更）；②diverged 冲突（手工改库侧
// 正文 → 拒绝+清单+零写入）；③同 ref 双机共存（lesson 两机各自 add 同
// (kind,shard,ref)、不同 entry_id → 合并后零冲突、两条共存；knowledge 撞
// slug 则仍 identity 冲突零写入）；④retire 事件重放（status 下线，幂等）。
package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// syncFixture 构造“全量库”（changelog 与库同步推进）。
// 事件序：add e1 → add e2 → add e3 → update e1(hit=5) → update e2(bump) → add e4。
// 前 3 行全是 add——供落后库用 BuildFromChangelog 非循环地构造前缀状态。
func syncFixture(t *testing.T) (dir string, eids map[string]string) {
	t.Helper()
	dir = t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	mk := func(ref, body string, hit int64) Payload {
		// Tags 自带 cpp：新体系事件流形态——避免 Open 迁移回填在 fixture
		// 反复开关库时追加 update 事件、撕裂“前 3 行全是 add”的既定序。
		return Payload{Kind: KindLesson, Shard: "cpp", Ref: ref, Tags: "cpp",
			Title: "t-" + ref, Summary: "s-" + ref, Aliases: "a-" + ref,
			DateRaw: "09-10", DateNorm: "2026-09-10", HitCount: hit, Body: body}
	}
	if _, _, err := s.PutEntry(mk("1", "body-1-v1 `反引号` 😀", 1)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(mk("2", "body-2-v1", 1)); err != nil {
		t.Fatal(err)
	}
	kb := Payload{Kind: KindKnowledge, Shard: "kb", Ref: "topic-a",
		Title: "t-kb", Summary: "s-kb", HitCount: 0, Body: "body-kb-v1"}
	if _, _, err := s.PutEntry(kb); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(mk("1", "body-1-v2 \"引号\"", 5)); err != nil {
		t.Fatal(err)
	}
	p2 := mk("2", "body-2-v1", 2)
	p2.LastHit = "2026-09-09"
	if _, _, err := s.PutEntry(p2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(mk("3", "body-3-v1", 1)); err != nil {
		t.Fatal(err)
	}
	eids = map[string]string{}
	for _, e := range mustListAll(t, s) {
		eids[e.Shard+"/"+e.Ref] = e.EntryID
	}
	return dir, eids
}

// buildBehind 用 changelog 前 n 行建“落后库”，再换入全量 changelog
// （模拟 git pull：库落后、changelog 已是权威全量）。
func buildBehind(t *testing.T, fullDir string, n int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fullDir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if n > len(lines) {
		t.Fatalf("前缀 %d 超过事件总数 %d", n, len(lines))
	}
	behind := t.TempDir()
	if err := os.WriteFile(filepath.Join(behind, logFile),
		[]byte(strings.Join(lines[:n], "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildFromChangelog(behind, ""); err != nil {
		t.Fatal(err)
	}
	// git pull：changelog 替换为全量（git 权威）。
	if err := os.WriteFile(filepath.Join(behind, logFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return behind
}

func mustListAll(t *testing.T, s *Store) []Entry {
	t.Helper()
	es, err := s.ListEntries("")
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// assertStoresEqual 逐项比对两库：entry 集合（entry_id 定位）+ 全元数据 + 正文。
func assertStoresEqual(t *testing.T, want, got *Store) {
	t.Helper()
	wm := map[string]Entry{}
	for _, e := range mustListAll(t, want) {
		wm[e.EntryID] = e
	}
	gotList := mustListAll(t, got)
	if len(gotList) != len(wm) {
		t.Fatalf("条目数不等: want %d got %d", len(wm), len(gotList))
	}
	for _, g := range gotList {
		w, ok := wm[g.EntryID]
		if !ok {
			t.Fatalf("多余 entry_id=%s", g.EntryID)
		}
		if g.Kind != w.Kind || g.Shard != w.Shard || g.Ref != w.Ref ||
			g.Title != w.Title || g.Summary != w.Summary || g.Aliases != w.Aliases ||
			g.DateRaw != w.DateRaw || g.DateNorm != w.DateNorm ||
			g.HitCount != w.HitCount || g.LastHit != w.LastHit ||
			g.ContentHash != w.ContentHash || g.Status != w.Status ||
			g.Tags != w.Tags || g.Basic != w.Basic {
			t.Errorf("entry %s 元数据不一致:\n want %+v\n got  %+v", g.EntryID, w, g)
		}
		wb, _, err := want.GetBody(w.EntryID)
		if err != nil {
			t.Fatal(err)
		}
		gb, _, err := got.GetBody(g.EntryID)
		if err != nil {
			t.Fatal(err)
		}
		if wb != gb {
			t.Errorf("entry %s 正文不一致:\n want %q\n got  %q", g.EntryID, wb, gb)
		}
	}
}

func mustEvents(t *testing.T, s *Store) []Event {
	t.Helper()
	evs, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func TestSyncApplyConvergesBehindDB(t *testing.T) {
	fullDir, _ := syncFixture(t)
	full, err := Open(fullDir)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()
	if got := len(mustEvents(t, full)); got != 6 {
		t.Fatalf("fixture 应产 6 事件，得 %d", got)
	}

	behindDir := buildBehind(t, fullDir, 3)
	behind, err := Open(behindDir)
	if err != nil {
		t.Fatal(err)
	}
	defer behind.Close()
	if got := len(mustListAll(t, behind)); got != 3 {
		t.Fatalf("落后库基线应 3 条，得 %d", got)
	}

	logBefore, err := os.ReadFile(filepath.Join(behindDir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := behind.SyncApply(mustEvents(t, behind))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Conflicts) != 0 || rep.Applied != 3 || rep.Skipped != 3 {
		t.Fatalf("首次 sync-apply 期望 应用3/跳过3/冲突0，得 应用%d/跳过%d/冲突%d",
			rep.Applied, rep.Skipped, len(rep.Conflicts))
	}
	assertStoresEqual(t, full, behind)

	// changelog 零追加：重放的事件本就在日志里，文件必须逐字节不变。
	logAfter, err := os.ReadFile(filepath.Join(behindDir, logFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(logBefore) != string(logAfter) {
		t.Fatal("sync-apply 不得追加 changelog")
	}

	// 幂等：重跑零变更。
	rep2, err := behind.SyncApply(mustEvents(t, behind))
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Applied != 0 || rep2.Skipped != 6 {
		t.Fatalf("幂等重跑期望 应用0/跳过6，得 应用%d/跳过%d", rep2.Applied, rep2.Skipped)
	}
	assertStoresEqual(t, full, behind)
}

func TestSyncApplyConflictDiverged(t *testing.T) {
	fullDir, _ := syncFixture(t)
	behind, err := Open(fullDir) // fixture 库本身即与 changelog 全量同步
	if err != nil {
		t.Fatal(err)
	}
	defer behind.Close()

	// 手工改库（绕过写路径=无 changelog 事件）：模拟另一台机器本地新修改。
	const localBody = "body-1-local-edit"
	var eid string
	for _, e := range mustListAll(t, behind) {
		if e.Shard == "cpp" && e.Ref == "1" {
			eid = e.EntryID
		}
	}
	if eid == "" {
		t.Fatal("找不到 cpp/1")
	}
	if _, err := behind.content.Exec(`UPDATE content SET body=? WHERE entry_id=?`,
		localBody, eid); err != nil {
		t.Fatal(err)
	}
	if _, err := behind.index.Exec(`UPDATE entry SET content_hash=? WHERE entry_id=?`,
		HashBody(localBody), eid); err != nil {
		t.Fatal(err)
	}

	rep, err := behind.SyncApply(mustEvents(t, behind))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Conflicts) != 1 {
		t.Fatalf("期望 1 条冲突，得 %d", len(rep.Conflicts))
	}
	c := rep.Conflicts[0]
	if c.EntryID != eid || c.DBHash != HashBody(localBody) || c.Reason != "diverged" {
		t.Fatalf("冲突明细不符: %+v", c)
	}
	if c.LogHash == "" || c.LogHash == c.DBHash {
		t.Fatalf("LogHash 应为 changelog 侧推导 hash: %+v", c)
	}
	// 零写入：本地修改原样保留，applied=0。
	if rep.Applied != 0 {
		t.Fatalf("冲突时不得应用，得 applied=%d", rep.Applied)
	}
	body, _, err := behind.GetBody(eid)
	if err != nil || body != localBody {
		t.Fatalf("冲突拒绝后本地正文应原样: %q err=%v", body, err)
	}
}

// TestSyncApplyDuplicateRefNoConflict 锁死 schema v2 语义：ref 只是展示序号，
// (kind,shard,ref) 不再是身份。两机各自独立 add ref=147（标题/正文/entry_id
// 均不同），git 合并 changelog 后两条共存、零冲突，各自按 entry_id 收敛。
func TestSyncApplyDuplicateRefNoConflict(t *testing.T) {
	mk := func(title, body string) Payload {
		return Payload{Kind: KindLesson, Shard: "cpp", Ref: "147", Tags: "cpp",
			Title: title, Summary: "s-" + title, Body: body}
	}

	// B 机：本地新增 ref=147。
	dirB := t.TempDir()
	sb, err := Open(dirB)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	_, eidB, err := sb.PutEntry(mk("t-local", "body-local"))
	if err != nil {
		t.Fatal(err)
	}
	logB, err := os.ReadFile(filepath.Join(dirB, logFile))
	if err != nil {
		t.Fatal(err)
	}

	// A 机：独立库、同 shard+ref、不同内容（双机各自取号撞号的真实形态）。
	dirA := t.TempDir()
	sa, err := Open(dirA)
	if err != nil {
		t.Fatal(err)
	}
	_, eidA, err := sa.PutEntry(mk("t-remote", "body-remote"))
	if err != nil {
		t.Fatal(err)
	}
	logA, err := os.ReadFile(filepath.Join(dirA, logFile))
	sa.Close()
	if err != nil {
		t.Fatal(err)
	}
	if eidA == eidB {
		t.Fatalf("两机各自 add 的 entry_id 应不同，得同一 %s", eidA)
	}

	// git 合并：B 本地行在前（前缀成立），A 机行追加（等价 sync-pull 后的
	// incoming changelog）。
	merged := strings.TrimRight(string(logB), "\n") + "\n" +
		strings.TrimRight(string(logA), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dirB, logFile), []byte(merged), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := sb.SyncApply(mustEvents(t, sb))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Conflicts) != 0 {
		t.Fatalf("同 ref 双机条目应零冲突，得 %+v", rep.Conflicts)
	}
	if rep.Applied != 1 || rep.Skipped != 1 {
		t.Fatalf("期望 应用1/跳过1，得 应用%d/跳过%d", rep.Applied, rep.Skipped)
	}

	// 两条共存：同 shard+ref、不同 entry_id，正文各自保留。
	list := mustListAll(t, sb)
	if len(list) != 2 {
		t.Fatalf("共存后应 2 条，得 %d", len(list))
	}
	got := map[string]Entry{}
	for _, e := range list {
		if e.Shard != "cpp" || e.Ref != "147" {
			t.Fatalf("共存条目 shard/ref 不符: %s/%s#%s", e.Kind, e.Shard, e.Ref)
		}
		got[e.EntryID] = e
	}
	for _, want := range []struct{ eid, body, title string }{
		{eidB, "body-local", "t-local"},
		{eidA, "body-remote", "t-remote"},
	} {
		e, ok := got[want.eid]
		if !ok {
			t.Fatalf("库中缺 entry_id=%s", want.eid)
		}
		if e.Title != want.title {
			t.Fatalf("entry_id=%s 标题应为 %q，得 %q", want.eid, want.title, e.Title)
		}
		body, ok, err := sb.GetBody(want.eid)
		if err != nil || !ok || body != want.body {
			t.Fatalf("entry_id=%s 正文应为 %q，得 %q ok=%v err=%v", want.eid, want.body, body, ok, err)
		}
	}
}

// TestSyncApplyKnowledgeRefIdentity：knowledge 的 ref 是人写 slug，写入路径
// （PutEntry/importer）保留 (kind,shard,ref) 唯一，重放不得绕过——两库各自
// add knowledge 同 (shard,ref)、不同 entry_id → identity 冲突、零写入。
// 对照组是同场景 lesson：合法共存（TestSyncApplyDuplicateRefNoConflict）。
func TestSyncApplyKnowledgeRefIdentity(t *testing.T) {
	mk := func(title, body string) Payload {
		return Payload{Kind: KindKnowledge, Shard: "kb", Ref: "kb-1",
			Title: title, Summary: "s-" + title, Body: body}
	}

	// B 机：本地 knowledge kb-1。
	dirB := t.TempDir()
	sb, err := Open(dirB)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	_, eidB, err := sb.PutEntry(mk("t-local", "body-local"))
	if err != nil {
		t.Fatal(err)
	}
	logB, err := os.ReadFile(filepath.Join(dirB, logFile))
	if err != nil {
		t.Fatal(err)
	}

	// A 机：独立库同 (shard,ref)、不同内容。
	dirA := t.TempDir()
	sa, err := Open(dirA)
	if err != nil {
		t.Fatal(err)
	}
	_, eidA, err := sa.PutEntry(mk("t-remote", "body-remote"))
	if err != nil {
		t.Fatal(err)
	}
	logA, err := os.ReadFile(filepath.Join(dirA, logFile))
	sa.Close()
	if err != nil {
		t.Fatal(err)
	}
	if eidA == eidB {
		t.Fatalf("两库各自 add 的 entry_id 应不同，得同一 %s", eidA)
	}

	merged := strings.TrimRight(string(logB), "\n") + "\n" +
		strings.TrimRight(string(logA), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dirB, logFile), []byte(merged), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := sb.SyncApply(mustEvents(t, sb))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Conflicts) != 1 {
		t.Fatalf("knowledge 撞 slug 应 1 条 identity 冲突，得 %+v", rep.Conflicts)
	}
	c := rep.Conflicts[0]
	if c.EntryID != eidA || !strings.HasPrefix(c.Reason, "identity") ||
		!strings.Contains(c.Reason, "knowledge ref 唯一") {
		t.Fatalf("冲突明细不符（期望 entry_id=%s / identity / knowledge ref 唯一）: %+v", eidA, c)
	}
	if rep.Applied != 0 {
		t.Fatalf("冲突应零写入，得 applied=%d", rep.Applied)
	}
	list := mustListAll(t, sb)
	if len(list) != 1 || list[0].EntryID != eidB {
		t.Fatalf("零写入：库内应仍只有本地条目 %s，得 %+v", eidB, list)
	}
	body, _, err := sb.GetBody(eidB)
	if err != nil || body != "body-local" {
		t.Fatalf("本地条目正文应原样: %q err=%v", body, err)
	}

	// 补充：incoming 自身携带同 slug 的两条 knowledge（不同 entry_id）同样
	// 必须拦——否则重放绕过写入路径的 slug 唯一性。
	dirD := t.TempDir()
	sd, err := Open(dirD)
	if err != nil {
		t.Fatal(err)
	}
	defer sd.Close()
	mkEv := func(eid, title, body string) Event {
		return Event{TS: "2026-11-02T00:00:00Z", Op: OpAdd, EntryID: eid,
			Payload: Payload{Kind: KindKnowledge, Shard: "kb", Ref: "kb-1",
				Title: title, Summary: "s-" + title, Body: body}}
	}
	var rawD strings.Builder
	for _, e := range []Event{mkEv("zb_a_1_00", "t-a", "body-a"), mkEv("zb_b_1_01", "t-b", "body-b")} {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		rawD.Write(line)
		rawD.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(dirD, logFile), []byte(rawD.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	repD, err := sd.SyncApply(mustEvents(t, sd))
	if err != nil {
		t.Fatal(err)
	}
	if len(repD.Conflicts) != 1 || !strings.HasPrefix(repD.Conflicts[0].Reason, "identity") {
		t.Fatalf("incoming 内部同 slug 两条目应 identity 冲突，得 %+v", repD.Conflicts)
	}
	if got := len(mustListAll(t, sd)); got != 0 {
		t.Fatalf("冲突应零写入，得 %d 条", got)
	}
}

func TestSyncApplyRetire(t *testing.T) {
	fullDir, eids := syncFixture(t)
	s, err := Open(fullDir) // fixture 库已与 changelog 全量同步
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 手工构造 retire 事件（当前写路径不产生；payload=该 entry 最终态快照）。
	evs := mustEvents(t, s)
	var last Event
	for _, ev := range evs {
		if ev.EntryID == eids["cpp/2"] {
			last = ev
		}
	}
	if last.EntryID == "" {
		t.Fatal("changelog 中无 cpp/2 事件")
	}
	retireEv := Event{TS: "2026-09-10T12:00:00Z", Op: OpRetire, EntryID: last.EntryID, Payload: last.Payload}
	line, err := json.Marshal(retireEv)
	if err != nil {
		t.Fatal(err)
	}
	line = append(line, '\n')
	f, err := os.OpenFile(filepath.Join(fullDir, logFile), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(line); err != nil {
		t.Fatal(err)
	}
	f.Close()

	rep, err := s.SyncApply(mustEvents(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if rep.Applied != 1 {
		t.Fatalf("retire 应应用 1 条，得 %d", rep.Applied)
	}
	for _, e := range mustListAll(t, s) {
		if e.EntryID == eids["cpp/2"] && e.Status != StatusRetired {
			t.Fatalf("cpp/2 应 retired，得 %s", e.Status)
		}
	}
	// 幂等：retire 已反映 → 重跑零应用。
	rep2, err := s.SyncApply(mustEvents(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Applied != 0 {
		t.Fatalf("retire 幂等重跑期望 0 应用，得 %d", rep2.Applied)
	}
}

func TestSyncApplyRejectsUnknownOp(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.PutEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "1",
		Title: "t", HitCount: 1, Body: "b"}); err != nil {
		t.Fatal(err)
	}
	bad := Event{Op: "mystery", EntryID: "zb_x_1_00", Payload: Payload{Body: "x"}}
	if _, err := s.SyncApply([]Event{bad}); err == nil {
		t.Fatal("未知 op 应 fail-closed 报错")
	}
}
