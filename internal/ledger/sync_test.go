package ledger

// sync_test.go 双机同步验收（task 规格）：往返全等/幂等零变化/增量补入/
// 冲突回滚零写入/LWW 双向/损坏载体零写入。假根：newTestStore 同款形态，
// 每库独立 dataDir+root（两机 repo 路径不同→pid 不同的现实形态）。

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// syncOpenLib 独立假根库（每调用全新 dataDir+root）。
func syncOpenLib(t *testing.T) *Store {
	t.Helper()
	dataDir, root := t.TempDir(), t.TempDir()
	st, err := Open(dataDir, root)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// syncDump 库三表快照（events 含 dedup_key；测试在包内可访问非导出查询）。
func syncDump(t *testing.T, st *Store) ([]Req, []Bug, []syncEventRow) {
	t.Helper()
	reqs, err := st.ListReqs(nil)
	if err != nil {
		t.Fatalf("ListReqs: %v", err)
	}
	bugs, err := st.ListBugs(nil)
	if err != nil {
		t.Fatalf("ListBugs: %v", err)
	}
	evs, err := st.eventsSync()
	if err != nil {
		t.Fatalf("eventsSync: %v", err)
	}
	return reqs, bugs, evs
}

// syncEventEqualModSeq 事件业务字段全等（seq 两库各自自增，不入比较）。
func syncEventEqualModSeq(a, b syncEventRow) bool {
	a.Seq, b.Seq = 0, 0
	return a == b
}

// assertSyncStoresEqual 两库三表全等（reqs/bugs 逐字段 ==；events 业务字段）。
func assertSyncStoresEqual(t *testing.T, want, got *Store) {
	t.Helper()
	wr, wb, we := syncDump(t, want)
	gr, gb, ge := syncDump(t, got)
	if len(wr) != len(gr) || len(wb) != len(gb) || len(we) != len(ge) {
		t.Fatalf("三表行数不等: reqs %d/%d bugs %d/%d events %d/%d",
			len(wr), len(gr), len(wb), len(gb), len(we), len(ge))
	}
	for i := range wr {
		if wr[i] != gr[i] {
			t.Fatalf("reqs[%d] 失真:\nwant %+v\ngot  %+v", i, wr[i], gr[i])
		}
	}
	for i := range wb {
		if wb[i] != gb[i] {
			t.Fatalf("bugs[%d] 失真:\nwant %+v\ngot  %+v", i, wb[i], gb[i])
		}
	}
	for i := range we {
		if !syncEventEqualModSeq(we[i], ge[i]) {
			t.Fatalf("events[%d] 失真:\nwant %+v\ngot  %+v", i, we[i], ge[i])
		}
	}
}

// syncSeedA 库 A 造全形态数据（req/bug/note/status/commit 事件+特殊字符）。
func syncSeedA(t *testing.T, a *Store) string {
	t.Helper()
	id1, err := a.AddReq("需求一", "用户", "进行", "交付物A", "详情A")
	if err != nil {
		t.Fatalf("AddReq: %v", err)
	}
	if _, err := a.AddReq(`需求二 "引号"与
换行`, "", "搁置", "", "含 emoji ✅ 与反斜杠 \\"); err != nil {
		t.Fatalf("AddReq2: %v", err)
	}
	bid, err := a.AddBug("缺陷一", "P1", "审计", "todo", "")
	if err != nil {
		t.Fatalf("AddBug: %v", err)
	}
	if err := a.Note(id1, "备注文本", "sess1"); err != nil {
		t.Fatalf("Note: %v", err)
	}
	if _, err := a.Update(id1, UpdateField{Status: StatusDelivered, HasStatus: true}, "sess1"); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := a.RecordCommit("abc1234def", 1700000000, fmt.Sprintf("fix: 修复 %s", bid), "s1", nil); err != nil {
		t.Fatalf("RecordCommit: %v", err)
	}
	return id1
}

// fixUpdatedAt 直改条目 updated_at（LWW/冲突用例的时序构造；包内测试可直连）。
func fixUpdatedAt(t *testing.T, st *Store, code, ts string) {
	t.Helper()
	kind, id, ok := ParseID(code)
	if !ok {
		t.Fatalf("ParseID %q", code)
	}
	if _, err := st.db.Exec(`UPDATE `+kindTable(kind)+` SET updated_at=? WHERE id=?`, ts, id); err != nil {
		t.Fatalf("fixUpdatedAt: %v", err)
	}
}

func TestSyncRoundtrip(t *testing.T) {
	a, b := syncOpenLib(t), syncOpenLib(t)
	syncSeedA(t, a)
	payload, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync: %v", err)
	}
	if !strings.HasPrefix(payload, `{"table":"meta","row":{"source_pid":`) {
		t.Fatalf("载体缺 meta 头行: %q", firstLine(payload))
	}
	stats, err := ApplySync(b, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("ApplySync: %v", err)
	}
	if stats.ReqsNew != 2 || stats.BugsNew != 1 || stats.EventsNew != 6 {
		t.Fatalf("计数: reqs=%d bugs=%d events=%d (want 2/1/6)", stats.ReqsNew, stats.BugsNew, stats.EventsNew)
	}
	assertSyncStoresEqual(t, a, b)
}

func TestSyncIdempotent(t *testing.T) {
	a, b := syncOpenLib(t), syncOpenLib(t)
	syncSeedA(t, a)
	payload, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync: %v", err)
	}
	if _, err := ApplySync(b, strings.NewReader(payload)); err != nil {
		t.Fatalf("首次 ApplySync: %v", err)
	}
	stats2, err := ApplySync(b, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("二次 ApplySync: %v", err)
	}
	if stats2.ReqsNew+stats2.ReqsOver+stats2.BugsNew+stats2.BugsOver+stats2.EventsNew != 0 {
		t.Fatalf("同载体二次 apply 应零变化: %+v", stats2)
	}
	if stats2.EventsDup != 6 {
		t.Fatalf("events 应全部 dedup 命中: dup=%d", stats2.EventsDup)
	}
	assertSyncStoresEqual(t, a, b)
}

func TestSyncIncrement(t *testing.T) {
	a, b := syncOpenLib(t), syncOpenLib(t)
	syncSeedA(t, a)
	// B 先有自己的本地事件（不占条目号：commit/deploy 事件流）。
	if err := b.RecordCommit("local0sha", 1690000000, "chore: B 本地提交", "sB", nil); err != nil {
		t.Fatalf("B RecordCommit: %v", err)
	}
	if err := b.RecordDeploy("deploy0sha", "sB"); err != nil {
		t.Fatalf("B RecordDeploy: %v", err)
	}
	_, _, bBefore := syncDump(t, b)
	payload, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync: %v", err)
	}
	stats, err := ApplySync(b, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("ApplySync: %v", err)
	}
	// B 本地事件保留（dedup 命中集含 local 两条）。
	_, _, bAfter := syncDump(t, b)
	found := 0
	for _, e := range bAfter {
		if e.DedupKey == "commit:local0sha" || e.DedupKey == "deploy:deploy0sha" {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("B 本地事件应保留 2 条, 命中 %d", found)
	}
	// A 侧数据全量补入：行数 = B 本地 2 + A 全部。
	_, _, aEvs := syncDump(t, a)
	if len(bAfter) != len(bBefore)+len(aEvs) {
		t.Fatalf("events 计数: B=%d 本地=%d A=%d", len(bAfter), len(bBefore), len(aEvs))
	}
	if stats.EventsNew != len(aEvs) {
		t.Fatalf("补入 events=%d want %d", stats.EventsNew, len(aEvs))
	}
	if stats.ReqsNew != 2 || stats.BugsNew != 1 {
		t.Fatalf("补入条目: reqs=%d bugs=%d", stats.ReqsNew, stats.BugsNew)
	}
}

func TestSyncConflict(t *testing.T) {
	a, b := syncOpenLib(t), syncOpenLib(t)
	if _, err := a.AddReq("A 版标题", "", "todo", "", ""); err != nil {
		t.Fatalf("A AddReq: %v", err)
	}
	if _, err := b.AddReq("B 版标题", "", "doing", "", ""); err != nil {
		t.Fatalf("B AddReq: %v", err)
	}
	// 两库 updated_at 钉同一固定值 → 时间不可判 + 内容互异 → 冲突。
	const frozen = "2026-01-01T00:00:00.000000000Z"
	fixUpdatedAt(t, a, "REQ-001", frozen)
	fixUpdatedAt(t, b, "REQ-001", frozen)
	payload, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync: %v", err)
	}
	bReqs, bBugs, bEvs := syncDump(t, b)
	_, err = ApplySync(b, strings.NewReader(payload))
	if !errors.Is(err, ErrSyncConflict) {
		t.Fatalf("应 ErrSyncConflict, got %v", err)
	}
	// 冲突清单含 id 与两版关键字段摘要。
	for _, want := range []string{"REQ-001", "A 版标题", "B 版标题", frozen, "todo", "doing"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("冲突清单缺 %q: %v", want, err)
		}
	}
	// 零写入：三表快照逐字节等值（Req/Bug/事件结构可比）。
	aReqs, aBugs, aEvs := syncDump(t, b)
	if fmt.Sprint(bReqs, bBugs, bEvs) != fmt.Sprint(aReqs, aBugs, aEvs) {
		t.Fatal("冲突事务应回滚零写入")
	}
	// Bug 冲突同形态。
	b2 := syncOpenLib(t)
	if _, err := b2.AddBug("本地缺陷", "P0", "", "todo", ""); err != nil {
		t.Fatalf("AddBug: %v", err)
	}
	if _, err := a.AddBug("载体缺陷", "P1", "", "todo", ""); err != nil {
		t.Fatalf("A AddBug: %v", err)
	}
	fixUpdatedAt(t, b2, "BUG-001", frozen)
	fixUpdatedAt(t, a, "BUG-001", frozen)
	payload2, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync2: %v", err)
	}
	if _, err := ApplySync(b2, strings.NewReader(payload2)); !errors.Is(err, ErrSyncConflict) {
		t.Fatalf("bug 冲突应 ErrSyncConflict, got %v", err)
	}
}

func TestSyncLWW(t *testing.T) {
	a, b := syncOpenLib(t), syncOpenLib(t)
	id, err := a.AddReq("A 标题", "", "todo", "", "")
	if err != nil {
		t.Fatalf("AddReq: %v", err)
	}
	if _, err := a.Update(id, UpdateField{Status: StatusDelivered, HasStatus: true}, "s"); err != nil {
		t.Fatalf("Update: %v", err)
	}
	payload, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync: %v", err)
	}
	// 载体重于本地：B 的行钉在更早时刻 → 覆盖。
	if _, err := b.AddReq("B 旧版", "", "todo", "", ""); err != nil {
		t.Fatalf("B AddReq: %v", err)
	}
	fixUpdatedAt(t, b, "REQ-001", "2025-01-01T00:00:00.000000000Z")
	stats, err := ApplySync(b, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("ApplySync(重): %v", err)
	}
	if stats.ReqsOver != 1 {
		t.Fatalf("应覆盖 1 条: %+v", stats)
	}
	// 覆盖后 B 的 req 行与 A 全等（B 本地 open 事件与 A 的 dedup_key 同为
	// item:REQ-001——按语义只补缺不改既有，B 保留本地版 payload，属预期）。
	aReqs, _ := a.ListReqs(nil)
	bReqs, _ := b.ListReqs(nil)
	if len(bReqs) != 1 || bReqs[0] != aReqs[0] {
		t.Fatalf("LWW 覆盖失真:\nwant %+v\ngot  %+v", aReqs[0], bReqs[0])
	}
	// 载体轻于本地：新库 C 行钉在更晚时刻 → 保留本地。
	c := syncOpenLib(t)
	if _, err := c.AddReq("C 新版", "", "void", "", ""); err != nil {
		t.Fatalf("C AddReq: %v", err)
	}
	fixUpdatedAt(t, c, "REQ-001", time.Now().UTC().Add(24*time.Hour).Format("2006-01-02T15:04:05.000000000Z07:00"))
	stats2, err := ApplySync(c, strings.NewReader(payload))
	if err != nil {
		t.Fatalf("ApplySync(轻): %v", err)
	}
	if stats2.ReqsSkip != 1 || stats2.ReqsOver != 0 {
		t.Fatalf("应跳过 1 条: %+v", stats2)
	}
	reqs, _ := c.ListReqs(nil)
	if len(reqs) != 1 || reqs[0].Title != "C 新版" || reqs[0].Status != StatusVoid {
		t.Fatalf("本地应保留: %+v", reqs)
	}
}

func TestSyncCorrupt(t *testing.T) {
	a, b := syncOpenLib(t), syncOpenLib(t)
	syncSeedA(t, a)
	payload, err := ExportSync(a)
	if err != nil {
		t.Fatalf("ExportSync: %v", err)
	}
	lines := strings.Split(strings.TrimRight(payload, "\n"), "\n")
	// 用例矩阵：截断行 / 未知 table / 缺 meta 头 / 空 载体。
	cases := []struct {
		name    string
		payload string
	}{
		{"截断行", strings.Join([]string{lines[0], lines[1][:len(lines[1])/2]}, "\n")},
		{"未知table", lines[0] + "\n" + `{"table":"haha","row":{}}`},
		{"缺头行", lines[1]},
		{"空载体", "\n\n"},
		{"坏时间戳", lines[0] + "\n" + `{"table":"req","row":{"id":"REQ-009","title":"x","created_at":"2026-13-99","updated_at":"nope"}}`},
		{"缺dedup", lines[0] + "\n" + `{"table":"event","row":{"ts":"2026-01-01T00:00:00.000000000Z","kind":"note"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ApplySync(b, strings.NewReader(tc.payload))
			if !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("应 os.ErrInvalid(exit 2), got %v", err)
			}
		})
	}
	// 全部用例零写入：B 库仍为空。
	reqs, bugs, evs := syncDump(t, b)
	if len(reqs)+len(bugs)+len(evs) != 0 {
		t.Fatalf("损坏载体应零写入: reqs=%d bugs=%d evs=%d", len(reqs), len(bugs), len(evs))
	}
}

// firstLine 首行（头行形态断言用）。
func firstLine(s string) string {
	s = strings.TrimRight(s, "\n")
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
