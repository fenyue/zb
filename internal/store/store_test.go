package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustOpen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(%s): %v", dir, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// specialBody 覆盖领域致命项 2 的全部特殊符号形态（反引号/双引号/单引号/emoji/CRLF/转义竖线/中文）。
const specialBody = "正文 `反引号` \"双引号\" '单引号' 🚀✅\r\nCRLF 第二行 \\| tasklist \\| grep 中文"

func TestPutEntryLifecycle(t *testing.T) {
	s := mustOpen(t, t.TempDir())

	p := Payload{
		Kind: KindLesson, Shard: "general", Ref: "19/20",
		Title: "摘要 `x` \"y\" 🚀", DateRaw: "08-24", DateNorm: "2026-08-24",
		HitCount: 3, Body: specialBody,
	}
	op, id1, err := s.PutEntry(p)
	if err != nil || op != OpAdd {
		t.Fatalf("首次写入 op=%s err=%v", op, err)
	}
	if !strings.HasPrefix(id1, "zb_") {
		t.Errorf("entry_id 形态=%q", id1)
	}

	// 幂等重放：全字段相同 → noop，changelog 零追加。
	op, id2, err := s.PutEntry(p)
	if err != nil || op != "noop" || id2 != id1 {
		t.Fatalf("重放 op=%s id=%s err=%v", op, id2, err)
	}

	// 内容变化 → update，entry_id 保持稳定。
	p.Body = specialBody + "\n新增一行"
	p.HitCount = 4
	op, id3, err := s.PutEntry(p)
	if err != nil || op != OpUpdate || id3 != id1 {
		t.Fatalf("更新 op=%s id=%s err=%v", op, id3, err)
	}

	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 { // add + update；noop 不落日志
		t.Fatalf("changelog 事件数=%d 期望 2", len(events))
	}
	if events[0].Op != OpAdd || events[1].Op != OpUpdate || events[1].EntryID != id1 {
		t.Errorf("事件序/entry_id 异常: %+v", events)
	}

	// 特殊符号往返：body 字节精确。
	body, ok, err := s.GetBody(id1)
	if err != nil || !ok {
		t.Fatalf("GetBody: %v ok=%v", err, ok)
	}
	if body != p.Body {
		t.Errorf("特殊符号往返不等:\n got=%q\nwant=%q", body, p.Body)
	}
	if got := HashBody(body); got != events[1].Payload.ContentHash {
		t.Errorf("content_hash 与 changelog 载荷不一致")
	}

	// fts 同步：update 后 entry_fts 与 entry 行数一致且 title 可检索。
	var ftsN, entryN int
	if err := s.index.QueryRow(`SELECT count(*) FROM entry_fts`).Scan(&ftsN); err != nil {
		t.Fatal(err)
	}
	if err := s.index.QueryRow(`SELECT count(*) FROM entry`).Scan(&entryN); err != nil {
		t.Fatal(err)
	}
	if ftsN != entryN || entryN != 1 {
		t.Errorf("fts/entry 行数=%d/%d", ftsN, entryN)
	}
	// "摘要"仅 2 rune（trigram 需 ≥3），走 LIKE 路径验证 update 已生效。
	hits, err := s.SearchLike(KindLesson, "%"+EscapeLike("摘要")+"%")
	if err != nil || len(hits) != 1 || hits[0].HitCount != 4 {
		t.Errorf("update 后检索异常: %d hits err=%v", len(hits), err)
	}
}

func TestBuildFromChangelogEquivalence(t *testing.T) {
	srcDir := t.TempDir()
	s := mustOpen(t, srcDir)

	payloads := []Payload{
		{Kind: KindLesson, Shard: "general", Ref: "1", Title: "示例条目一", DateRaw: "08-24", DateNorm: "2026-08-24", HitCount: 2, Body: specialBody},
		{Kind: KindLesson, Shard: "general", Ref: "19/20", Title: "MSYS 路径改写冲突", HitCount: 1, Body: "19/20 | 08-24 | MSYS | 根因 | 模式"},
		{Kind: KindKnowledge, Shard: "示例领域", Ref: "kb-示例", Title: "示例条目二", Summary: "一句话", Aliases: "demo, 示例别名", HitCount: 0, Body: "---\r\naliases: demo, 示例别名\r\n---\r\n\r\n# 示例条目二\r\n"},
	}
	ids := make([]string, len(payloads))
	for i, p := range payloads {
		op, id, err := s.PutEntry(p)
		if err != nil || op != OpAdd {
			t.Fatalf("写入 %d: op=%s err=%v", i, op, err)
		}
		ids[i] = id
	}

	// 重放到新目录：changelog 是唯一权威源。先预置一个旧库（关闭句柄后再
	// rebuild：Windows 上 rename 打开中的文件会失败），再覆写 changelog 为
	// 源 3 行——验证 .bak 留档到 backupDir 而非 dataDir，且旧库被重放覆盖。
	dstDir := t.TempDir()
	old := mustOpen(t, dstDir)
	if _, _, err := old.PutEntry(
		Payload{Kind: KindLesson, Shard: "general", Ref: "0", Title: "旧条目", Body: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, logFile), mustRead(t, filepath.Join(srcDir, logFile)), 0o644); err != nil {
		t.Fatal(err)
	}
	backupDir := t.TempDir()
	added, err := BuildFromChangelog(dstDir, backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if matches, _ := filepath.Glob(filepath.Join(backupDir, dbFileIndex+".bak-*")); len(matches) != 1 {
		t.Fatalf("旧库应留档到 backupDir: %v", matches)
	}
	if matches, _ := filepath.Glob(filepath.Join(dstDir, "*.bak-*")); len(matches) != 0 {
		t.Fatalf("dataDir 内不应残留 .bak: %v", matches)
	}
	if added != len(payloads) {
		t.Fatalf("重放条数=%d 期望 %d", added, len(payloads))
	}

	s2 := mustOpen(t, dstDir)
	// rebuild 走同一 Open/DDL 路径：产物必须直接是 v2 结构（无 3 列唯一索引）。
	var rebuiltVer string
	if err := s2.index.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&rebuiltVer); err != nil || rebuiltVer != "2" {
		t.Fatalf("rebuild 产物 schema_version=%q err=%v 期望 2", rebuiltVer, err)
	}
	if name, err := refUniqueIndex(s2.index); err != nil || name != "" {
		t.Fatalf("rebuild 产物不应有 (kind,shard,ref) 唯一索引: name=%q err=%v", name, err)
	}
	entries, err := s2.ListEntries("")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(payloads) {
		t.Fatalf("重建后条目=%d 期望 %d", len(entries), len(payloads))
	}
	for i, e := range entries {
		want := payloads[i]
		if e.EntryID != ids[i] { // entry_id 必须逐字复刻（确定性重建）
			t.Errorf("条目 %d entry_id=%q 期望 %q", i, e.EntryID, ids[i])
		}
		if e.Title != want.Title || e.HitCount != want.HitCount || e.DateNorm != want.DateNorm || e.Shard != want.Shard {
			t.Errorf("条目 %d 字段漂移: %+v vs %+v", i, e, want)
		}
		body, ok, err := s2.GetBody(e.EntryID)
		if err != nil || !ok || body != want.Body {
			t.Errorf("条目 %d 正文漂移 ok=%v", i, ok)
		}
	}
}

func TestBuildFromChangelogRejectsUnsupportedOp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, logFile),
		[]byte(`{"ts":"2026-09-10T00:00:00Z","op":"bump","entry_id":"zb_x","payload":{}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildFromChangelog(dir, ""); err == nil {
		t.Fatal("非白名单 op 应显式报错（fail-closed）")
	}
	// update 先于 add（库无基态）同样在校验阶段拒绝。
	if err := os.WriteFile(filepath.Join(dir, logFile),
		[]byte(`{"ts":"2026-09-10T00:00:00Z","op":"update","entry_id":"zb_y","payload":{}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildFromChangelog(dir, ""); err == nil || !strings.Contains(err.Error(), "非 add") {
		t.Fatalf("首事件非 add 应拒绝，得 %v", err)
	}
}

// TestBuildFromChangelogCorruptTailKeepsDB（P1-2）：changelog 尾行截半（进程
// 崩溃场景）→ rebuild 必须报错且现有库文件原样——不删、不改名、可正常打开。
func TestBuildFromChangelogCorruptTailKeepsDB(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	for _, p := range []Payload{
		{Kind: KindLesson, Shard: "general", Ref: "1", Title: "一", HitCount: 1, Body: "1 | 09-10 | 一 | r | f"},
		{Kind: KindLesson, Shard: "general", Ref: "2", Title: "二", HitCount: 1, Body: "2 | 09-10 | 二 | r | f"},
	} {
		if _, _, err := s.PutEntry(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(dir, dbFileIndex)
	before := mustRead(t, indexPath)

	// 截掉尾行末 10 字节：最后一条 JSON 失去闭合。
	logPath := filepath.Join(dir, logFile)
	raw := mustRead(t, logPath)
	if err := os.WriteFile(logPath, raw[:len(raw)-10], 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := BuildFromChangelog(dir, "")
	if err == nil || !strings.Contains(err.Error(), "拒绝执行") || !strings.Contains(err.Error(), "第 2 行") {
		t.Fatalf("坏尾行应拒绝执行并定位行号，得 %v", err)
	}
	if got := mustRead(t, indexPath); string(got) != string(before) {
		t.Fatal("拒绝执行后 zkb-index.db 字节应原样")
	}
	if baks, _ := filepath.Glob(filepath.Join(dir, "*.bak-*")); len(baks) != 0 {
		t.Fatalf("拒绝执行不应产生备份文件: %v", baks)
	}
	s2 := mustOpen(t, dir)
	entries, err := s2.ListEntries("")
	if err != nil || len(entries) != 2 {
		t.Fatalf("原库应仍可开且 2 条: n=%d err=%v", len(entries), err)
	}
}

// TestBuildFromChangelogReplaysUpdatesWithBackup（P1-2）：add → update（bump
// 语义）→ rebuild：旧库 rename 为 .bak 留档、update 事件亦重放、末态复刻、
// changelog 零追加。
func TestBuildFromChangelogReplaysUpdatesWithBackup(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	p := Payload{Kind: KindLesson, Shard: "general", Ref: "1", Title: "t", HitCount: 1, Body: "1 | 09-10 | t | r | f"}
	_, id, err := s.PutEntry(p)
	if err != nil {
		t.Fatal(err)
	}
	p.HitCount, p.LastHit = 3, "2026-09-10"
	if op, _, err := s.PutEntry(p); err != nil || op != OpUpdate {
		t.Fatalf("update: op=%s err=%v", op, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	logBefore := mustRead(t, filepath.Join(dir, logFile))

	applied, err := BuildFromChangelog(dir, "")
	if err != nil {
		t.Fatalf("含 update 的 changelog 应可全量重建: %v", err)
	}
	if applied != 2 {
		t.Fatalf("重放事件数=%d 期望 2（add+update）", applied)
	}
	for _, f := range []string{dbFileIndex, dbFileContent} {
		baks, _ := filepath.Glob(filepath.Join(dir, f+".bak-*"))
		if len(baks) != 1 {
			t.Fatalf("%s 旧库应留档 1 个 .bak，得 %v", f, baks)
		}
	}
	if logAfter := mustRead(t, filepath.Join(dir, logFile)); string(logAfter) != string(logBefore) {
		t.Fatal("rebuild 不得改动 changelog")
	}
	s2 := mustOpen(t, dir)
	entries, err := s2.ListShard("general")
	if err != nil || len(entries) != 1 {
		t.Fatalf("重建后应 1 条: n=%d err=%v", len(entries), err)
	}
	e := entries[0]
	if e.EntryID != id || e.HitCount != 3 || e.LastHit != "2026-09-10" {
		t.Fatalf("末态未复刻: %+v（期望 id=%s hit=3 last_hit=2026-09-10）", e, id)
	}
	if body, ok, _ := s2.GetBody(e.EntryID); !ok || body != p.Body {
		t.Fatalf("正文未复刻 ok=%v body=%q", ok, body)
	}
}

// TestAddEntryAllowsDuplicateRef（schema v2）：同 (kind,shard,ref) 多条目
// 合法——ref 是展示序号而非身份；AddEntry 恒新增独立 entry_id，绝不覆盖
// 任何既有条目（原 TestAddEntryConflictNoOverwrite 的语义反转）。
func TestAddEntryAllowsDuplicateRef(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	orig := Payload{Kind: KindLesson, Shard: "general", Ref: "7", Title: "原条目", HitCount: 2, Body: "7 | 09-10 | 原条目 | r | f"}
	_, id, err := s.PutEntry(orig)
	if err != nil {
		t.Fatal(err)
	}
	dup := orig
	dup.Title, dup.Body = "同号条目", "7 | 09-10 | 同号条目 | r2 | f2"
	dupID, err := s.AddEntry(dup)
	if err != nil {
		t.Fatalf("同 ref add 应成功（v2 允许重复号），得 %v", err)
	}
	if dupID == id {
		t.Fatal("重复 ref 的新条目必须生成独立 entry_id")
	}
	entries, err := s.ListShard("general")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].EntryID != id || entries[1].EntryID != dupID {
		t.Fatalf("同号两条应共存: %+v", entries)
	}
	if entries[0].Title != "原条目" || entries[1].Title != "同号条目" {
		t.Fatalf("两条标题应各自独立: %+v", entries)
	}
	// 正文按 entry_id 各自独立（ref 相同不共享 content 行）。
	if body, ok, err := s.GetBody(id); err != nil || !ok || body != orig.Body {
		t.Fatalf("原条目正文应原样: ok=%v err=%v", ok, err)
	}
	if body, ok, err := s.GetBody(dupID); err != nil || !ok || body != dup.Body {
		t.Fatalf("新条目正文不符: ok=%v err=%v", ok, err)
	}
	if events, _ := s.ReadEvents(); len(events) != 2 || events[0].Op != OpAdd || events[1].Op != OpAdd {
		t.Fatalf("应落两条 add 事件，得 %+v", events)
	}
}

// TestOpenColdPathUnderExternalWriteLock（P1-3）：他连接持写锁（BEGIN IMMEDIATE）
// 时，已初始化库的 Open 走纯只读探测——必须立即成功而非等 busy_timeout 2s。
func TestOpenColdPathUnderExternalWriteLock(t *testing.T) {
	dir := t.TempDir()
	s1 := mustOpen(t, dir) // 首开：建 schema（此时拿写锁合理）
	ctx := context.Background()
	conn, err := s1.index.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("模拟外部写锁失败: %v", err)
	}
	t.Cleanup(func() {
		conn.ExecContext(ctx, "ROLLBACK") //nolint:errcheck // 清理
		conn.Close()
	})

	start := time.Now()
	s2, err := Open(dir)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("他人持写锁时只读 Open 应成功，得 %v（耗时 %v）", err, elapsed)
	}
	s2.Close()
	if elapsed > time.Second {
		t.Fatalf("冷启动 Open 耗时 %v：仍走写路径等锁（busy_timeout 2s），应毫秒级", elapsed)
	}
	t.Logf("外部写锁下 Open 耗时 %v", elapsed)
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestAppendEventDurability（O5 fsync 路径）：appendEvent 返回成功即证明
// 内容+fsync 均通过；再断言文件侧完整——单行、末尾换行、JSON 可解回且
// 特殊符号字节精确（changelog 是唯一权威源，截半行会破坏 sync 重放）。
func TestAppendEventDurability(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	p := Payload{Kind: KindLesson, Shard: "general", Ref: "19/20",
		Title: "摘要 `x` \"y\" 🚀", Body: specialBody, HitCount: 1}
	if err := s.appendEvent(OpAdd, "zb_test_1", p); err != nil {
		t.Fatalf("appendEvent: %v", err)
	}
	raw := mustRead(t, filepath.Join(s.dataDir, logFile))
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		t.Fatalf("changelog 应为完整单行（末尾换行），得 %d 字节", len(raw))
	}
	var ev Event
	if err := json.Unmarshal(raw[:len(raw)-1], &ev); err != nil {
		t.Fatalf("changelog 行非法 JSON: %v\n%s", err, raw)
	}
	if ev.Op != OpAdd || ev.EntryID != "zb_test_1" || ev.Payload.Body != specialBody {
		t.Errorf("事件往返字段漂移: %+v", ev)
	}
}

// TestPutEntryShardMigration：edit --shard 迁移底座——定位键 (kind,ref) 与
// shard 可迁移语义。仅迁 shard = update（entry_id 稳定、payload.Shard=新值）；
// 同参数重放 noop 零写入；shard 变更不得被误判 noop。
func TestPutEntryShardMigration(t *testing.T) {
	s := mustOpen(t, t.TempDir())

	p := Payload{Kind: KindLesson, Shard: "general", Ref: "1",
		Title: "t", DateNorm: "2026-10-24", Body: "b"}
	op, id1, err := s.PutEntry(p)
	if err != nil || op != OpAdd {
		t.Fatalf("首次写入 op=%s err=%v", op, err)
	}

	// 仅迁 shard → update，entry_id 稳定。
	p2 := p
	p2.Shard = "zcode"
	op, id2, err := s.PutEntry(p2)
	if err != nil || op != OpUpdate || id2 != id1 {
		t.Fatalf("迁移 op=%s id %s→%s err=%v", op, id1, id2, err)
	}
	var shard string
	if err := s.index.QueryRow(`SELECT shard FROM entry WHERE entry_id=?`, id1).Scan(&shard); err != nil {
		t.Fatal(err)
	}
	if shard != "zcode" {
		t.Errorf("迁移后 shard=%q 期望 zcode", shard)
	}

	// changelog：add + update，update 事件 payload.Shard=新值（对端重放
	// updateEntryByID SET shard 的前提）。
	events, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("changelog 事件数=%d 期望 2", len(events))
	}
	if events[1].Op != OpUpdate || events[1].EntryID != id1 || events[1].Payload.Shard != "zcode" {
		t.Fatalf("update 事件异常: %+v", events[1])
	}

	// 同参数重放 → noop（迁移后库状态与 payload 全同，零写入零日志）。
	if op, _, err := s.PutEntry(p2); err != nil || op != "noop" {
		t.Fatalf("重放 op=%s err=%v", op, err)
	}
}

// TestAddEntryKnowledgeRefUnique：knowledge 的 ref 唯一性按旧语义保留——
// (kind,shard,ref) 已被占用（无论挂在哪个 entry_id 下）→ ErrConflict 且零
// 写入，AddEntry 与 PutEntry 的 add 分支同口径；lesson 的同 ref 重复仍合法
// （见 TestAddEntryAllowsDuplicateRef）。
func TestAddEntryKnowledgeRefUnique(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	p := Payload{Kind: KindKnowledge, Shard: "示例领域", Ref: "kb-x",
		Title: "示例", Body: "---\na: b\n---\n\n# x\n"}
	if _, err := s.AddEntry(p); err != nil {
		t.Fatal(err)
	}
	before, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	dup := p
	dup.Body = p.Body + "改"
	if _, err := s.AddEntry(dup); !errors.Is(err, ErrConflict) {
		t.Fatalf("knowledge 同 (kind,shard,ref) 应报 ErrConflict，得 %v", err)
	}
	// PutEntry 的 add 分支同样受限：显式 EntryID 在库中缺失时走 add 路径，
	// 也必须复检知识 slug 占位。
	if _, _, err := s.PutEntry(Payload{Kind: KindKnowledge, Shard: "示例领域",
		Ref: "kb-x", EntryID: "zb_test_ghost_0001", Title: "撞", Body: "b"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("PutEntry knowledge 占位应报 ErrConflict，得 %v", err)
	}
	after, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("冲突路径应零写入: before=%d after=%d", len(before), len(after))
	}
	entries, err := s.ListEntries(KindKnowledge)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Ref != "kb-x" || entries[0].Title != "示例" {
		t.Fatalf("冲突后原条目应原样: %+v", entries)
	}
}

// TestPutEntryAmbiguousRefFailClosed（schema v2）：同 (kind,ref) 多条且未给
// EntryID → PutEntry fail-closed：错误列出全部候选 entry_id，库与 changelog
// 零改动（禁任取首行、禁静默覆盖）。
func TestPutEntryAmbiguousRefFailClosed(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	idA, err := s.AddEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "147",
		Title: "甲", Body: "147 | 09-10 | 甲 | r | f"})
	if err != nil {
		t.Fatal(err)
	}
	idB, err := s.AddEntry(Payload{Kind: KindLesson, Shard: "windows", Ref: "147",
		Title: "乙", Body: "147 | 09-10 | 乙 | r | f"})
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.PutEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "147",
		Title: "丙", Body: "147 | 09-10 | 丙 | r | f"})
	if err == nil {
		t.Fatal("同 ref 多条且无 EntryID 的 PutEntry 应 fail-closed")
	}
	for _, want := range []string{"定位歧义", idA, idB} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误应含 %q，得 %v", want, err)
		}
	}
	after, err := s.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("歧义拒绝应零新事件: before=%d after=%d", len(before), len(after))
	}
	entries, err := s.ListEntries(KindLesson)
	if err != nil {
		t.Fatalf("零改动核验失败: %v", err)
	}
	if len(entries) != 2 || entries[0].Title != "甲" || entries[1].Title != "乙" {
		t.Fatalf("歧义拒绝后库内容应原样: %+v", entries)
	}
	if body, ok, _ := s.GetBody(idB); !ok || body != "147 | 09-10 | 乙 | r | f" {
		t.Fatalf("候选正文应原样: ok=%v", ok)
	}
}

// TestPutEntryByEntryID：带 EntryID 的 PutEntry 精确落到目标行（同 ref 多条
// 时按身份消歧），另一条与目标 entry_id 均不变；同参数重放 noop。
func TestPutEntryByEntryID(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	idA, err := s.AddEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "147", Title: "甲", Body: "b-a"})
	if err != nil {
		t.Fatal(err)
	}
	idB, err := s.AddEntry(Payload{Kind: KindLesson, Shard: "cpp", Ref: "147", Title: "乙", Body: "b-b"})
	if err != nil {
		t.Fatal(err)
	}
	p := Payload{Kind: KindLesson, Shard: "cpp", Ref: "147", EntryID: idB, Title: "乙改", Body: "b-b2"}
	op, got, err := s.PutEntry(p)
	if err != nil || op != OpUpdate || got != idB {
		t.Fatalf("按 entry_id 更新: op=%s id=%s err=%v（期望 update %s）", op, got, err, idB)
	}
	// 目标行更新、另一条原样、entry_id 不变。
	var titleA, titleB, refB string
	if err := s.index.QueryRow(`SELECT title FROM entry WHERE entry_id=?`, idA).Scan(&titleA); err != nil {
		t.Fatal(err)
	}
	if err := s.index.QueryRow(`SELECT title, ref FROM entry WHERE entry_id=?`, idB).Scan(&titleB, &refB); err != nil {
		t.Fatal(err)
	}
	if titleA != "甲" || titleB != "乙改" || refB != "147" {
		t.Fatalf("目标行/邻行漂移: 甲=%q 目标=%q ref=%q", titleA, titleB, refB)
	}
	if body, ok, _ := s.GetBody(idA); !ok || body != "b-a" {
		t.Fatalf("另一条正文应原样: ok=%v body=%q", ok, body)
	}
	// 同参数重放 → noop（精确身份也走幂等语义）。
	if op, got, err := s.PutEntry(p); err != nil || op != "noop" || got != idB {
		t.Fatalf("重放: op=%s id=%s err=%v 期望 noop %s", op, got, err, idB)
	}
	// 显式 EntryID 在库中缺失 → add 并沿用该 ID（身份补齐语义）。
	const missing = "zb_test_missing_0001"
	op, got, err = s.PutEntry(Payload{Kind: KindLesson, Shard: "general", Ref: "9",
		EntryID: missing, Title: "补", Body: "b-c"})
	if err != nil || op != OpAdd || got != missing {
		t.Fatalf("缺失身份 add: op=%s id=%s err=%v（期望 add %s）", op, got, err, missing)
	}
}

// v1Schema 是 schema v1 的 zkb-index.db 表结构夹具（表级
// UNIQUE(kind,shard,ref)）。除 entry 外与 indexSchema 同形：Open 尾部的各
// migrateXxx 会探测这些表，缺表会让 Open 报错而非测到目标迁移。
var v1Schema = []string{
	`CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT)`,
	`INSERT INTO meta(key, value) VALUES ('schema_version', '1')`,
	`CREATE TABLE entry(
		id INTEGER PRIMARY KEY,
		entry_id TEXT NOT NULL UNIQUE,
		kind TEXT NOT NULL CHECK(kind IN ('lesson','knowledge')),
		shard TEXT NOT NULL,
		ref TEXT NOT NULL,
		title TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		aliases TEXT NOT NULL DEFAULT '',
		date_raw TEXT NOT NULL DEFAULT '',
		date_norm TEXT NOT NULL DEFAULT '',
		hit_count INTEGER NOT NULL DEFAULT 0,
		last_hit TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','candidate','retired')),
		content_hash TEXT NOT NULL,
		tags TEXT NOT NULL DEFAULT '',
		basic INTEGER NOT NULL DEFAULT 0,
		UNIQUE(kind, shard, ref)
	)`,
	`CREATE VIRTUAL TABLE entry_fts USING fts5(
		entry_id UNINDEXED, title, summary, aliases, tokenize='trigram'
	)`,
	`CREATE TABLE usage_snapshot(
		date TEXT, session_id TEXT, agent_kind TEXT, model TEXT,
		tok_in INTEGER, tok_out INTEGER, cache_read INTEGER,
		cache_write INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0,
		phantom INTEGER DEFAULT 0,
		PRIMARY KEY(date, session_id, model)
	)`,
	`CREATE TABLE daily_report(date TEXT PRIMARY KEY, summary_json TEXT NOT NULL)`,
	`CREATE TABLE session_cache(
		session_id TEXT PRIMARY KEY, date TEXT, tokens INTEGER, anomalies_json TEXT NOT NULL
	)`,
	`CREATE TABLE candidate(
		id INTEGER PRIMARY KEY, source_session TEXT, signature TEXT NOT NULL,
		draft TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'candidate', created TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'lesson'
	)`,
}

// TestMigrateEntryRefUniqueFromV1（AC1）：v1 旧库（旧 DDL + 行 + FTS 行）→
// Open 后 schema_version=2、无 3 列唯一索引、行数与身份不变、FTS 仍命中且
// 指向正确条目；迁移后同 ref 可新增（约束确已移除）。
func TestMigrateEntryRefUniqueFromV1(t *testing.T) {
	dir := t.TempDir()
	raw, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileIndex)))
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range v1Schema {
		if _, err := raw.Exec(ddl); err != nil {
			t.Fatalf("建 v1 夹具失败: %v\n%s", err, ddl)
		}
	}
	// 全文检索命中自证夹具用了 trigram（≥3 rune）。
	old := []struct {
		id                        int64
		eid, kind, shard, ref, ti string
		hash                      string
	}{
		{1, "zb_old_1_aaaa", KindLesson, "general", "1", "示例条目一", "h1"},
		{2, "zb_old_2_bbbb", KindLesson, "cpp", "19/20", "MSYS 路径改写冲突", "h2"},
		{3, "zb_old_3_cccc", KindKnowledge, "示例领域", "kb-x", "示例条目二", "h3"},
	}
	for _, o := range old {
		if _, err := raw.Exec(
			`INSERT INTO entry(id, entry_id, kind, shard, ref, title, content_hash) VALUES (?,?,?,?,?,?,?)`,
			o.id, o.eid, o.kind, o.shard, o.ref, o.ti, o.hash); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(
			`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases) VALUES (?,?,?,'','')`,
			o.id, o.eid, o.ti); err != nil {
			t.Fatal(err)
		}
	}
	// 夹具有效性自证：v1 确有 (kind,shard,ref) 三列唯一索引。
	if name, err := refUniqueIndex(raw); err != nil || name == "" {
		t.Fatalf("v1 夹具应含 (kind,shard,ref) 唯一索引: name=%q err=%v", name, err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	// content 双库也要有正文：Open 尾部的 tag 回填走 PutEntry，缺正文会
	// 按双库不一致报错（真库恒有正文，夹具照实造）。
	cont, err := sql.Open("sqlite", dsn(filepath.Join(dir, dbFileContent)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cont.Exec(
		`CREATE TABLE content(entry_id TEXT PRIMARY KEY, body TEXT NOT NULL, updated INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, o := range old {
		if _, err := cont.Exec(
			`INSERT INTO content(entry_id, body, updated) VALUES (?,?,0)`, o.eid, o.ti+"\n正文"); err != nil {
			t.Fatal(err)
		}
	}
	if err := cont.Close(); err != nil {
		t.Fatal(err)
	}

	s := mustOpen(t, dir)
	var ver string
	if err := s.index.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver); err != nil || ver != "2" {
		t.Fatalf("迁移后 schema_version=%q err=%v 期望 2", ver, err)
	}
	if name, err := refUniqueIndex(s.index); err != nil || name != "" {
		t.Fatalf("迁移后不应再有 3 列唯一索引: name=%q err=%v", name, err)
	}
	var idxName string
	if err := s.index.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_entry_kind_shard_ref'`).Scan(&idxName); err != nil {
		t.Fatalf("迁移后应建非唯一索引: %v", err)
	}
	// P1：重建表的同时补 knowledge 部分唯一索引（DB 级 slug 兜底）。
	if err := s.index.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_entry_kb_unique'`).Scan(&idxName); err != nil {
		t.Fatalf("迁移后应建 knowledge 部分唯一索引: %v", err)
	}

	// 行数与身份逐字不变（id 保留 ⇒ FTS rowid 对齐关系保留）。
	rows, err := s.index.Query(`SELECT id, entry_id, title FROM entry ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var id int64
		var eid, title string
		if err := rows.Scan(&id, &eid, &title); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		got = append(got, eid+"|"+title)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(old) {
		t.Fatalf("迁移后条目数=%d 期望 %d", len(got), len(old))
	}
	for i, o := range old {
		if got[i] != o.eid+"|"+o.ti {
			t.Fatalf("第 %d 行漂移: got=%q want=%q", i, got[i], o.eid+"|"+o.ti)
		}
	}

	// FTS 仍命中且指向正确条目。
	hits, err := s.SearchMatch(KindLesson, `"示例条目"`)
	if err != nil || len(hits) != 1 || hits[0].EntryID != "zb_old_1_aaaa" {
		t.Fatalf("迁移后 FTS 命中异常: n=%d err=%v", len(hits), err)
	}

	// 约束确已移除：同 (kind,shard,ref) 新增成功且旧行原样。
	if _, err := s.AddEntry(Payload{Kind: KindLesson, Shard: "general", Ref: "1",
		Title: "迁移后同号", Body: "1 | 11-02 | 迁移后同号 | r | f"}); err != nil {
		t.Fatalf("迁移后同 ref add 应成功: %v", err)
	}
	entries, err := s.ListShard("general")
	if err != nil || len(entries) != 2 {
		t.Fatalf("general 分片应 2 条同号共存: n=%d err=%v", len(entries), err)
	}
}

// TestOpenFreshDBIsSchemaV2：全新空库直接是 v2 结构（无迁移写入、无唯一
// 三元组索引、schema_version=2）。
func TestOpenFreshDBIsSchemaV2(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	var ver string
	if err := s.index.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&ver); err != nil || ver != "2" {
		t.Fatalf("新库 schema_version=%q err=%v 期望 2", ver, err)
	}
	if name, err := refUniqueIndex(s.index); err != nil || name != "" {
		t.Fatalf("新库不应有 (kind,shard,ref) 唯一索引: name=%q err=%v", name, err)
	}
	var idxName string
	if err := s.index.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_entry_kind_shard_ref'`).Scan(&idxName); err != nil {
		t.Fatalf("新库应有非唯一索引: %v", err)
	}
}

// TestKnowledgeRefPartialUniqueIndex（P1）：knowledge 的 (kind,shard,ref) 唯一性
// 补 DB 级兜底——新库存在部分唯一索引；绕过应用层预检直接插同号 knowledge
// 会被 DB 拒绝；lesson 同号多条目不受该索引影响（WHERE 只约束 knowledge）。
func TestKnowledgeRefPartialUniqueIndex(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	var ddl string
	if err := s.index.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_entry_kb_unique'`).Scan(&ddl); err != nil {
		t.Fatalf("新库应有 knowledge 部分唯一索引: %v", err)
	}
	up := strings.ToUpper(ddl)
	if !strings.Contains(up, "UNIQUE") || !strings.Contains(up, "WHERE") {
		t.Fatalf("索引应为 partial UNIQUE: %s", ddl)
	}
	const ins = `INSERT INTO entry(entry_id, kind, shard, ref, title, content_hash)
		VALUES (?,?,?,?,?,?)`
	if _, err := s.index.Exec(ins, "zb_test_kb_0001", KindKnowledge, "示例领域", "kb-dup", "甲", "h1"); err != nil {
		t.Fatalf("首条 knowledge 插入应成功: %v", err)
	}
	if _, err := s.index.Exec(ins, "zb_test_kb_0002", KindKnowledge, "示例领域", "kb-dup", "乙", "h2"); err == nil {
		t.Fatal("同 (kind,shard,ref) 的第二条 knowledge 应被部分唯一索引拒绝（DB 级兜底）")
	} else if !strings.Contains(strings.ToLower(err.Error()), "unique") {
		t.Fatalf("拒绝原因应为唯一约束: %v", err)
	}
	for _, eid := range []string{"zb_test_ls_0001", "zb_test_ls_0002"} {
		if _, err := s.index.Exec(ins, eid, KindLesson, "general", "1", "课", eid+"-hash"); err != nil {
			t.Fatalf("lesson 同号条目 %s 插入应成功（不受部分唯一索引影响）: %v", eid, err)
		}
	}

	// 「已是 v2 但缺索引」的旧库（先前版本迁移产物）：Open 幂等补建。
	if _, err := s.index.Exec(`DROP INDEX idx_entry_kb_unique`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := mustOpen(t, dir)
	if err := s2.index.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_entry_kb_unique'`).Scan(&ddl); err != nil {
		t.Fatalf("重开缺索引的 v2 库应补建 idx_entry_kb_unique: %v", err)
	}
}

// TestRebuildPreservesDuplicateRefEntries（P2 端到端，AC7）：双机撞 ref 合并库
// （两条同 (kind,shard,ref)、不同 entry_id）经 BuildFromChangelog 重建后，
// 条目数、entry_id 集合与 HandleMap 三者与 rebuild 前一致。
func TestRebuildPreservesDuplicateRefEntries(t *testing.T) {
	dir := t.TempDir()
	s := mustOpen(t, dir)
	bodies := []string{
		"147 | 09-05 | 甲机条目 | 根因甲 | 修复甲",
		"147 | 09-06 | 乙机条目 | 根因乙 | 修复乙",
	}
	for i, body := range bodies {
		if _, err := s.AddEntry(Payload{
			Kind: KindLesson, Shard: "general", Ref: "147",
			Title: "撞号条目", DateRaw: "09-05", DateNorm: "2026-09-05",
			HitCount: int64(i + 1), Body: body,
		}); err != nil {
			t.Fatalf("写入第 %d 条: %v", i, err)
		}
	}
	before, err := s.ListEntries(KindLesson)
	if err != nil || len(before) != 2 {
		t.Fatalf("前置条目数=%d err=%v 期望 2", len(before), err)
	}
	beforeIDs := make(map[string]bool, len(before))
	for _, e := range before {
		beforeIDs[e.EntryID] = true
	}
	beforeHandles, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeHandles) != 2 {
		t.Fatalf("前置 handle 数=%d 期望 2", len(beforeHandles))
	}
	if err := s.Close(); err != nil { // Windows：rebuild rename 前须断开库句柄
		t.Fatal(err)
	}

	applied, err := BuildFromChangelog(dir, t.TempDir())
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if applied != 2 {
		t.Fatalf("重放事件数=%d 期望 2（两条独立 add）", applied)
	}

	s2 := mustOpen(t, dir)
	after, err := s2.ListEntries(KindLesson)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 {
		t.Fatalf("rebuild 后条目数=%d 期望 2（撞号共存不得塌成 1 条）", len(after))
	}
	for _, e := range after {
		if !beforeIDs[e.EntryID] {
			t.Fatalf("rebuild 后出现未知 entry_id=%s（身份漂移）", e.EntryID)
		}
		if e.Shard != "general" || e.Ref != "147" {
			t.Fatalf("rebuild 后 shard/ref 漂移: %+v", e)
		}
	}
	afterHandles, err := s2.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterHandles) != len(beforeHandles) {
		t.Fatalf("rebuild 后 handle 数=%d 期望 %d", len(afterHandles), len(beforeHandles))
	}
	for id, h := range beforeHandles {
		if afterHandles[id] != h {
			t.Fatalf("handle 漂移: entry_id=%s before=%q after=%q", id, h, afterHandles[id])
		}
	}
}
