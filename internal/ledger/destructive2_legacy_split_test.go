package ledger

// REQ-019 敏感面破坏性测试第二轮（2026-12-25）：历史轮次切分新规则。
// 新规则=「本轮用例编号 ≤ 上一条编号 或 与上一条时间间隔 > 120 秒」即开新轮
// （编号递增且间隔 ≤120 秒不切，避免单个长耗时用例被误拆）。
// 注意：本分支实现仍是旧「且」规则（间隔 >120 秒 且 编号回退才切）；按任务
// 要求这里按新规则写断言，[EXPECTED-RED-新切分规则] 用例预期在另一路合入后
// 转绿，不为了变绿改断言。

import (
	"fmt"
	"testing"
	"time"
)

func d2LegacyTs(sec int) string {
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	return formatRFC3339(base.Add(time.Duration(sec) * time.Second))
}

// d2SeedLegacyTests 直插 n 条 auto 用例（TC-001..TC-00n），不走写路径以免
// 每用例备份轮转开销。
func d2SeedLegacyTests(t *testing.T, st *Store, n int) {
	t.Helper()
	const ts = "2026-12-20T00:00:00Z"
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("TC-%03d", i)
		if _, err := st.db.Exec(`INSERT INTO testcases(id,req_id,title,kind,cmd,expect,status,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?)`, id, "REQ-001", "用例", "auto", "true", "rc=0", "pending", ts, ts); err != nil {
			t.Fatalf("seed testcase %s: %v", id, err)
		}
	}
}

func d2RunTotals(t *testing.T, st *Store) []int {
	t.Helper()
	page, err := ReadTracePage(st.Path())
	if err != nil {
		t.Fatalf("ReadTracePage: %v", err)
	}
	out := make([]int, 0, len(page.Runs))
	for i, r := range page.Runs {
		if r.Round != i+1 {
			t.Errorf("轮次编号不连续: 第 %d 个 Round=%d", i+1, r.Round)
		}
		if r.Trigger != TriggerLegacy {
			t.Errorf("历史推算轮次 trigger=%q 期望 %s", r.Trigger, TriggerLegacy)
		}
		out = append(out, r.Total)
	}
	return out
}

func d2EqualInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func d2LegacyStore(t *testing.T, n int) *Store {
	t.Helper()
	st, _, _ := newTestStore(t)
	if _, err := st.AddReq("历史轮次需求", "用户", "doing", "", ""); err != nil {
		t.Fatal(err)
	}
	d2SeedLegacyTests(t, st, n)
	return st
}

func TestDestructive2LegacySplitNewRule(t *testing.T) {
	const commit = "aaa1111"

	t.Run("三块_018-020_再001-020_114秒后001-020", func(t *testing.T) {
		st := d2LegacyStore(t, 20)
		// 块 1：018,019,020 间隔 10 秒
		for i, id := range []string{"TC-018", "TC-019", "TC-020"} {
			insertLegacyRunEvent(t, st, d2LegacyTs(i*10), id, commit, TestStatusPass, 0)
		}
		// 10 秒后块 2：001..020（各隔 10 秒），块 2 末条在 30+190=220 秒
		for i := 1; i <= 20; i++ {
			insertLegacyRunEvent(t, st, d2LegacyTs(30+(i-1)*10), fmt.Sprintf("TC-%03d", i), commit, TestStatusPass, 0)
		}
		// 114 秒后（220+114=334）块 3：001..020
		for i := 1; i <= 20; i++ {
			insertLegacyRunEvent(t, st, d2LegacyTs(220+114+(i-1)*10), fmt.Sprintf("TC-%03d", i), commit, TestStatusPass, 0)
		}
		got := d2RunTotals(t, st)
		want := []int{3, 20, 20}
		if !d2EqualInts(got, want) {
			t.Errorf("[EXPECTED-RED-新切分规则] 历史轮次切分 total=%v 期望 %v（新规则：编号≤上一条 或 间隔>120s 即切；本分支仍是旧「且」规则，只在重复用例处提前错切得到 [20 20 3] 而非 [3 20 20]；预期在另一路合入后转绿）", got, want)
		}
	})

	t.Run("编号递增间隔100秒不切", func(t *testing.T) {
		st := d2LegacyStore(t, 3)
		insertLegacyRunEvent(t, st, d2LegacyTs(0), "TC-001", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(100), "TC-002", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(200), "TC-003", commit, TestStatusPass, 0)
		if got, want := d2RunTotals(t, st), []int{3}; !d2EqualInts(got, want) {
			t.Errorf("编号递增间隔 100 秒应不切 total=%v 期望 %v", got, want)
		}
	})

	t.Run("间隔121秒切", func(t *testing.T) {
		st := d2LegacyStore(t, 2)
		insertLegacyRunEvent(t, st, d2LegacyTs(0), "TC-001", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(121), "TC-002", commit, TestStatusPass, 0)
		got := d2RunTotals(t, st)
		want := []int{1, 1}
		if !d2EqualInts(got, want) {
			t.Errorf("[EXPECTED-RED-新切分规则] 间隔 121 秒应切（编号递增也不放行）total=%v 期望 %v；本分支旧规则要求编号回退才切，预期在另一路合入后转绿", got, want)
		}
	})

	t.Run("间隔恰好120秒编号递增不切", func(t *testing.T) {
		st := d2LegacyStore(t, 2)
		insertLegacyRunEvent(t, st, d2LegacyTs(0), "TC-001", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(120), "TC-002", commit, TestStatusPass, 0)
		if got, want := d2RunTotals(t, st), []int{2}; !d2EqualInts(got, want) {
			t.Errorf("间隔恰好 120 秒且编号递增应不切 total=%v 期望 %v", got, want)
		}
	})

	t.Run("间隔恰好120秒编号回退切", func(t *testing.T) {
		st := d2LegacyStore(t, 2)
		insertLegacyRunEvent(t, st, d2LegacyTs(0), "TC-002", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(120), "TC-001", commit, TestStatusPass, 0)
		got := d2RunTotals(t, st)
		want := []int{1, 1}
		if !d2EqualInts(got, want) {
			t.Errorf("[EXPECTED-RED-新切分规则] 编号回退（2→1）应切（不受 120 秒边界限制）total=%v 期望 %v；本分支旧规则间隔未 >120 不切，预期在另一路合入后转绿", got, want)
		}
	})

	t.Run("同一用例重复切", func(t *testing.T) {
		st := d2LegacyStore(t, 1)
		insertLegacyRunEvent(t, st, d2LegacyTs(0), "TC-001", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(5), "TC-001", commit, TestStatusFail, 1)
		if got, want := d2RunTotals(t, st), []int{1, 1}; !d2EqualInts(got, want) {
			t.Errorf("同一用例重复应切 total=%v 期望 %v", got, want)
		}
	})

	t.Run("非标准编号间隔121秒切", func(t *testing.T) {
		st := d2LegacyStore(t, 1)
		insertLegacyRunEvent(t, st, d2LegacyTs(0), "CUSTOM-1", commit, TestStatusPass, 0)
		insertLegacyRunEvent(t, st, d2LegacyTs(121), "CUSTOM-2", commit, TestStatusPass, 0)
		if got, want := d2RunTotals(t, st), []int{1, 1}; !d2EqualInts(got, want) {
			t.Errorf("非标准编号间隔 121 秒应切（无法比较编号退回间隔规则）total=%v 期望 %v", got, want)
		}
	})
}
