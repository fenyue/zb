// syncgit_test.go：sync-push / sync-pull 假 repo + 假数据根收敛测试。
// 模拟双机流：A 机写→push→演化→再 push；B 机（由 changelog 前缀重建的
// 落后库）pull 后库与 changelog 收敛到 A 的终态；本地含未推送事件时拒绝。
package cliops

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

func TestSyncPushPullConvergence(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	dataA := filepath.Join(t.TempDir(), "rootA", "db")
	dataB := filepath.Join(t.TempDir(), "rootB", "db")

	// A 机写入第 1 条 → push。
	sa, err := store.Open(dataA)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := sa.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "1", Title: "教训一", Body: "b1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncPush(filepath.Join(dataA, "changelog.jsonl"), repo); err != nil {
		t.Fatal(err)
	}
	repoLog := RepoLogPath(repo)
	if _, serr := os.Stat(repoLog); serr != nil {
		t.Fatalf("repo 中转副本应存在: %v", serr)
	}

	// A 机演化出第 2 条 → 再 push（repo 副本领先 B）。
	if _, _, err := sa.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "2", Title: "教训二", Body: "b2",
	}); err != nil {
		t.Fatal(err)
	}
	sa.Close()
	if _, err := SyncPush(filepath.Join(dataA, "changelog.jsonl"), repo); err != nil {
		t.Fatal(err)
	}

	// B 机初始态=落后库：用 repo 副本首行（1 条事件）重建。
	repoBytes, err := os.ReadFile(repoLog)
	if err != nil {
		t.Fatal(err)
	}
	firstLine := repoBytes[:bytes.IndexByte(repoBytes, '\n')+1]
	if err := os.MkdirAll(dataB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataB, "changelog.jsonl"), firstLine, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BuildFromChangelog(dataB, ""); err != nil {
		t.Fatal(err)
	}

	// B 机 pull：覆写 changelog + SyncApply 应用缺失的 ev2。
	rep, err := SyncPull(dataB, repo)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Applied != 1 || len(rep.Conflicts) != 0 {
		t.Fatalf("pull 报告异常: %+v", rep)
	}

	// 收敛断言：B 库 2 条；B changelog == repo 副本 == A changelog。
	sb, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := sb.ListEntries(store.KindLesson)
	sb.Close()
	if err != nil || len(entries) != 2 {
		t.Fatalf("pull 后 B 库 lessons=%d err=%v 期望 2", len(entries), err)
	}
	bLog, err := os.ReadFile(filepath.Join(dataB, "changelog.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	aLog, err := os.ReadFile(filepath.Join(dataA, "changelog.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bLog, repoBytes) || !bytes.Equal(bLog, aLog) {
		t.Fatal("三方 changelog 应逐字节一致（A / repo 副本 / B）")
	}

	// 幂等：重复 pull → 零应用零冲突。
	rep2, err := SyncPull(dataB, repo)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Applied != 0 || rep2.Skipped != 2 {
		t.Fatalf("重复 pull 应全跳过: %+v", rep2)
	}
}

func TestSyncPullRejectsUnpushedLocal(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	dataB := filepath.Join(t.TempDir(), "rootB", "db")

	// repo 副本=1 条事件；B 从该副本重建后又自行演化（产生本地事件）。
	s, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "1", Title: "教训一", Body: "b1",
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := SyncPush(filepath.Join(dataB, "changelog.jsonl"), repo); err != nil {
		t.Fatal(err)
	}
	s2, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s2.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "2", Title: "B 机私有教训", Body: "b2",
	}); err != nil {
		t.Fatal(err)
	}
	s2.Close()

	// pull 必须拒绝：B 第 2 行是本地未推送事件，覆写即永久丢失。
	if _, err := SyncPull(dataB, repo); err == nil || !strings.Contains(err.Error(), "未推送") {
		t.Fatalf("本地含未推送事件应拒绝覆盖，得 %v", err)
	}
	// 覆写被拒后本地 changelog 保持 2 行。
	bLog, err := os.ReadFile(filepath.Join(dataB, "changelog.jsonl"))
	if err != nil || len(bytes.Split(bytes.TrimRight(bLog, "\n"), []byte("\n"))) != 2 {
		t.Fatalf("本地 changelog 应保持 2 行未被覆写: %q err=%v", bLog, err)
	}
}

// TestSyncPullConflictLeavesLogUntouched 锁死 2026-10-21 Mac 双机同步实锤
// 的原子性缺陷：incoming 与本地库存在 diverged 冲突时，SyncApply fail-closed
// 零写入，**数据根 changelog 文件必须原样**——原时序先覆写文件后 apply，冲突
// 时文件已被改而 CLI 报「未写入任何数据」（报告失真），后续修正版再 pull
// 即被前缀检查死锁。
//
// 构造：本地库已吃到 update（库超前于截短后的本地日志），incoming 给同一
// entry_id 的另一个 update——库状态不在 incoming 状态链上 = diverged。
// （schema v2 起同 ref 挂不同 entry_id 已不是冲突，冲突只剩 diverged 一类。）
func TestSyncPullConflictLeavesLogUntouched(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	dataB := filepath.Join(t.TempDir(), "rootB", "db")

	// B 机：add ref=9 再 update 同条目（库状态=update 后），随后把本地日志
	// 截回首行，模拟「库超前于自身日志」的机器。
	if err := os.MkdirAll(dataB, 0o755); err != nil {
		t.Fatal(err)
	}
	sb, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(body string) store.Payload {
		return store.Payload{Kind: store.KindLesson, Shard: "general", Ref: "9",
			Title: "B 侧九号", Body: body}
	}
	if _, _, err := sb.PutEntry(mk("bb")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sb.PutEntry(mk("bb2")); err != nil {
		t.Fatal(err)
	}
	entries, err := sb.ListEntries(store.KindLesson)
	sb.Close()
	if err != nil || len(entries) != 1 {
		t.Fatalf("B 基线应 1 条: %d err=%v", len(entries), err)
	}
	eid := entries[0].EntryID
	localLog := filepath.Join(dataB, "changelog.jsonl")
	full, err := os.ReadFile(localLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimRight(full, "\n"), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("B 基线 changelog 应 2 行，得 %d", len(lines))
	}
	local1 := append(append([]byte{}, lines[0]...), '\n')
	if err := os.WriteFile(localLog, local1, 0o644); err != nil {
		t.Fatal(err)
	}

	// incoming = 本地首行（前缀成立）+ 同 entry_id 的另一次 update（正文与
	// 库内状态不同 → 链外修改 → diverged）。
	upd := store.Event{TS: "2026-10-21T00:00:00Z", Op: store.OpUpdate, EntryID: eid,
		Payload: store.Payload{Kind: store.KindLesson, Shard: "general", Ref: "9",
			Title: "B 侧九号", Body: "bb3"}}
	updLine, err := json.Marshal(upd)
	if err != nil {
		t.Fatal(err)
	}
	incoming := string(local1) + string(updLine) + "\n"
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(RepoLogPath(repo), []byte(incoming), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := SyncPull(dataB, repo)
	if err != nil {
		t.Fatalf("SyncApply 冲突走报告通道，err 应为 nil: %v", err)
	}
	if len(rep.Conflicts) == 0 || rep.Conflicts[0].Reason != "diverged" {
		t.Fatalf("应报 diverged 冲突: %+v", rep)
	}
	if rep.Applied != 0 {
		t.Fatalf("冲突应零写入，得 applied=%d", rep.Applied)
	}
	after, err := os.ReadFile(localLog)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(local1, after) {
		t.Fatalf("冲突时数据根 changelog 被覆写（原子性破坏）：before %d bytes → after %d bytes",
			len(local1), len(after))
	}
}

// TestSyncPullDuplicateRefCoexists 锁死 schema v2 同步语义：同 (kind,shard,ref)
// 挂不同 entry_id 不再是 identity 冲突（ref 降级为可重复展示序号）。B 机本地
// ref=9，incoming 追加另一 entry_id 的同 ref 条目（双机各自取号撞号形态）→
// pull 成功、零冲突、两条共存，changelog 正常覆写为 incoming。
func TestSyncPullDuplicateRefCoexists(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	dataB := filepath.Join(t.TempDir(), "rootB", "db")

	if err := os.MkdirAll(dataB, 0o755); err != nil {
		t.Fatal(err)
	}
	sb, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	_, eidB, err := sb.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "general", Ref: "9", Title: "B 侧九号", Body: "bb",
	})
	if err != nil {
		t.Fatal(err)
	}
	sb.Close()
	local1, err := os.ReadFile(filepath.Join(dataB, "changelog.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	// incoming 第二行 = 同 ref、不同 entry_id、不同内容的条目（模拟 A 机）。
	var ev store.Event
	if err := json.Unmarshal(bytes.TrimRight(local1, "\n"), &ev); err != nil {
		t.Fatal(err)
	}
	dup := ev
	dup.EntryID = "x_" + ev.EntryID
	dup.Payload.Title = "A 侧同号"
	dup.Payload.Body = "aa"
	dupLine, err := json.Marshal(dup)
	if err != nil {
		t.Fatal(err)
	}
	incoming := string(bytes.TrimRight(local1, "\n")) + "\n" + string(dupLine) + "\n"
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(RepoLogPath(repo), []byte(incoming), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := SyncPull(dataB, repo)
	if err != nil {
		t.Fatalf("同 ref 双机条目应同步成功，得 %v", err)
	}
	if len(rep.Conflicts) != 0 {
		t.Fatalf("同 ref 双机条目应零冲突，得 %+v", rep.Conflicts)
	}
	if rep.Applied != 1 || rep.Skipped != 1 {
		t.Fatalf("期望 应用1/跳过1，得 应用%d/跳过%d", rep.Applied, rep.Skipped)
	}
	after, err := os.ReadFile(filepath.Join(dataB, "changelog.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != incoming {
		t.Fatal("pull 成功后数据根 changelog 应覆写为 incoming")
	}

	sb2, err := store.Open(dataB)
	if err != nil {
		t.Fatal(err)
	}
	defer sb2.Close()
	list, err := sb2.ListEntries(store.KindLesson)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("共存后应 2 条，得 %d", len(list))
	}
	byID := map[string]store.Entry{}
	for _, e := range list {
		if e.Shard != "general" || e.Ref != "9" {
			t.Fatalf("共存条目 shard/ref 不符: %s#%s", e.Shard, e.Ref)
		}
		byID[e.EntryID] = e
	}
	_, okB := byID[eidB]
	_, okA := byID[dup.EntryID]
	if !okB || !okA {
		t.Fatalf("两条 entry_id 应都在库中（want %s / %s），得 %v", eidB, dup.EntryID, byID)
	}
}

func TestSyncPushMissingLog(t *testing.T) {
	if _, err := SyncPush(filepath.Join(t.TempDir(), "changelog.jsonl"), t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "不存在") {
		t.Fatalf("源 changelog 缺失应报错，得 %v", err)
	}
}
