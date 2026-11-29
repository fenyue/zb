package ledger

// ScanProjects 空表 SUM=NULL 回归：仅 bugs 无 reqs 的库不得被判坏。
// SQLite 空表 SUM 返回 NULL，Scan 进 int 曾报 converting NULL to int，
// 健康库被标 Error 并从跨项目未决聚合静默剔除——COALESCE 修复守卫。

import (
	"testing"
)

func TestScanProjectsBugsOnly(t *testing.T) {
	dataDir := t.TempDir()
	root := t.TempDir()
	lst, err := Open(dataDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lst.AddBug("缺陷甲", "P1", "审计", "todo", ""); err != nil {
		t.Fatal(err)
	}
	if err := lst.Close(); err != nil {
		t.Fatal(err)
	}
	sums, err := ScanProjects(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	id := ProjectID(root)
	for _, s := range sums {
		if s.ID != id {
			continue
		}
		if s.ErrText != "" || s.SchemaBad {
			t.Fatalf("仅 bugs 库不应判坏: %+v", s)
		}
		if s.ReqTotal != 0 || s.ReqOpen != 0 {
			t.Fatalf("reqs 空表应计 0: %+v", s)
		}
		if s.BugTotal != 1 || s.BugOpen != 1 {
			t.Fatalf("bugs 计数失真: %+v", s)
		}
		return
	}
	t.Fatalf("未扫到项目 %s（sums=%d 条）", id, len(sums))
}
