package ledger

// 时间线按时间排序与 (ts, seq) 游标分页（2026-12-25 REQ-019 增补）：
// 钩子补记的提交事件入库晚（seq 大）但提交时间早，按 seq 排会倒挂；改按
// (ts DESC, seq DESC)，游标 before_ts+before_seq，响应给 next_before_ts/seq。
// 假根零真实环境（newTestStore + t.TempDir）。

import (
	"fmt"
	"testing"
	"time"
)

func TestTraceTimelineSortByTimeAndCursor(t *testing.T) {
	st, _, _ := newTestStore(t)
	rid, err := st.AddReq("需求一", "用户", "doing", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// 删掉开项事件（ts=当前时间），只用受控时间的事件构造倒挂场景
	if _, err := st.db.Exec(`DELETE FROM events WHERE kind='item' AND item_id=?`, rid); err != nil {
		t.Fatal(err)
	}
	// 入库顺序=seq 升序：
	//   seq1 note 12:00
	//   seq2 test 12:42（新建用例）
	//   seq3 commit 事件 ts=13:00 但 commit_unix=12:29（钩子补记：seq 最大、时间早 13 分钟）
	//   seq4 note 12:42（与 seq2 同秒，seq 更大应排在前面）
	insertEventRaw(t, st, "2026-12-25T12:00:00Z", "note", rid, rid, "tl:1", `{"text":"最早备注"}`)
	insertEventRaw(t, st, "2026-12-25T12:42:00Z", "test", "TC-001", "TC-001", "tl:2", `{"title":"新建用例"}`)
	ct := time.Date(2026, 12, 25, 12, 29, 0, 0, time.UTC).Unix()
	insertEventRaw(t, st, "2026-12-25T13:00:00.000000000Z", "commit", rid, "3c31712", "tl:3",
		fmt.Sprintf(`{"sha":"3c31712000000000000000000000000000000000","subject":"feat: REQ-001 补记提交","commit_unix":%d,"files":"a.go","items":["REQ-001"]}`, ct))
	insertEventRaw(t, st, "2026-12-25T12:42:00Z", "note", rid, rid, "tl:4", `{"text":"同秒较新备注"}`)

	all, err := ReadTraceTimeline(st.Path(), "", 0, 0, "")
	if err != nil {
		t.Fatalf("ReadTraceTimeline: %v", err)
	}
	if len(all.Items) != 4 {
		t.Fatalf("items=%d 期望 4: %+v", len(all.Items), all.Items)
	}
	wantKinds := []string{"note", "test", "commit", "note"}
	wantTexts := []string{"备注：同秒较新备注", "新建用例 TC-001 新建用例", "提交 3c31712 feat: REQ-001 补记提交", "备注：最早备注"}
	for i, it := range all.Items {
		if it.Kind != wantKinds[i] || it.Text != wantTexts[i] {
			t.Fatalf("时间线顺序[%d]=%s/%q 期望 %s/%q（完整: %+v）", i, it.Kind, it.Text, wantKinds[i], wantTexts[i], all.Items)
		}
	}
	// 同秒（12:42）按 seq 倒序：seq4 在 seq2 前
	if all.Items[0].Seq <= all.Items[1].Seq {
		t.Fatalf("同秒应 seq 倒序: %d <= %d", all.Items[0].Seq, all.Items[1].Seq)
	}
	// 补记的旧时间提交排在 12:42 之后、12:00 之前
	if all.Items[2].Commit != "3c31712" {
		t.Fatalf("补记提交时间位置不对: %+v", all.Items[2])
	}

	// 游标连续翻页（limit=1）：覆盖全部 4 条，不重不漏，顺序与全量一致
	var paged []TraceTimelineItem
	beforeTs, beforeSeq := "", int64(0)
	for pageIdx := 0; pageIdx < 10; pageIdx++ {
		pg, err := ReadTraceTimeline(st.Path(), "", 1, beforeSeq, beforeTs)
		if err != nil {
			t.Fatalf("分页 %d: %v", pageIdx, err)
		}
		if len(pg.Items) == 0 {
			if pg.More {
				t.Fatal("more=true 但下一页为空")
			}
			break
		}
		if pg.NextBeforeTs != pg.Items[len(pg.Items)-1].Ts || pg.NextBeforeSeq != pg.Items[len(pg.Items)-1].Seq {
			t.Fatalf("next_before 游标应为本页最后一条: %q/%d vs %+v", pg.NextBeforeTs, pg.NextBeforeSeq, pg.Items[len(pg.Items)-1])
		}
		paged = append(paged, pg.Items...)
		beforeTs, beforeSeq = pg.NextBeforeTs, pg.NextBeforeSeq
		if !pg.More {
			break
		}
	}
	if len(paged) != len(all.Items) {
		t.Fatalf("游标翻页合计 %d 条期望 %d", len(paged), len(all.Items))
	}
	for i := range paged {
		if paged[i].Seq != all.Items[i].Seq || paged[i].Ts != all.Items[i].Ts {
			t.Fatalf("游标翻页[%d]=%+v 与全量不一致 %+v", i, paged[i], all.Items[i])
		}
	}

	// kinds 过滤与游标叠加：只看 note，limit=1 → 两条 note 分两页
	p1, err := ReadTraceTimeline(st.Path(), "note", 1, 0, "")
	if err != nil {
		t.Fatalf("kinds note 页1: %v", err)
	}
	if len(p1.Items) != 1 || p1.Items[0].Text != "备注：同秒较新备注" || !p1.More {
		t.Fatalf("kinds note 页1 不对: %+v", p1)
	}
	p2, err := ReadTraceTimeline(st.Path(), "note", 1, p1.NextBeforeSeq, p1.NextBeforeTs)
	if err != nil {
		t.Fatalf("kinds note 页2: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].Text != "备注：最早备注" || p2.More {
		t.Fatalf("kinds note 页2 不对: %+v", p2)
	}

	// 只给 before_ts（before_seq=0）：返回 ts 严格小于游标的条目
	onlyTs, err := ReadTraceTimeline(st.Path(), "", 0, 0, "2026-12-25T12:42:00Z")
	if err != nil {
		t.Fatalf("只给 before_ts: %v", err)
	}
	if len(onlyTs.Items) != 2 || onlyTs.Items[0].Kind != "commit" || onlyTs.Items[1].Text != "备注：最早备注" {
		t.Fatalf("只给 before_ts 结果不对（同 ts 应排除）: %+v", onlyTs.Items)
	}

	// 旧用法：只给 before_seq → seq < before_seq，仍按时间排序
	// （最早备注的 seq 最小；取它 +1 作游标应只返回它一条）
	earliestSeq := all.Items[len(all.Items)-1].Seq
	old, err := ReadTraceTimeline(st.Path(), "", 10, earliestSeq+1, "")
	if err != nil {
		t.Fatalf("旧 before_seq: %v", err)
	}
	if len(old.Items) != 1 || old.Items[0].Text != "备注：最早备注" {
		t.Fatalf("旧 before_seq 语义不对: %+v", old.Items)
	}

	// 非法 before_ts：忽略并回落首页（全部 4 条）
	bad, err := ReadTraceTimeline(st.Path(), "", 0, 0, "not-a-time")
	if err != nil {
		t.Fatalf("非法 before_ts: %v", err)
	}
	if len(bad.Items) != 4 {
		t.Fatalf("非法 before_ts 应回落首页: %d 条", len(bad.Items))
	}
}
