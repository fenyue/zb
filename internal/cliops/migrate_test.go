// migrate_test.go：migrate-data 假目录全链测试（t.TempDir 模拟旧/新数据
// 根，绝不触碰真实盘符根——环境改动型测试零真实环境约束）。
package cliops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

// seedMigrateStore 在 dir 建库并写入 n 条 lesson（产生真实 WAL 活动）。
func seedMigrateStore(t *testing.T, dir string, n int) {
	t.Helper()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		if _, _, err := s.PutEntry(store.Payload{
			Kind: store.KindLesson, Shard: "general", Ref: itoa(i),
			Title: "教训" + itoa(i), Body: "body " + itoa(i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateDataFullAndIdempotent(t *testing.T) {
	src := t.TempDir()
	seedMigrateStore(t, src, 2)
	dst := filepath.Join(t.TempDir(), "newroot", "db")

	rep, err := MigrateData(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Already || len(rep.Files) != 3 || rep.Entries != 2 || rep.Content != 2 {
		t.Fatalf("迁移报告异常: %+v", rep)
	}
	for _, f := range []string{"zkb-index.db", "zkb-content.db", "changelog.jsonl"} {
		if _, serr := os.Stat(filepath.Join(dst, f)); serr != nil {
			t.Fatalf("目标缺 %s: %v", f, serr)
		}
	}
	// 源三件套保留（copy 非 move——迁移后旧位置仍可回退）。
	srcCounts, _, err := storeCounts(src)
	if err != nil || srcCounts != 2 {
		t.Fatalf("源库应保留且计数 2: counts=%d err=%v", srcCounts, err)
	}
	// 目标可正常查询。
	s, err := store.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := s.ListEntries(store.KindLesson)
	s.Close()
	if err != nil || len(entries) != 2 {
		t.Fatalf("目标库 lessons=%d err=%v 期望 2", len(entries), err)
	}

	// 幂等重跑：计数一致 → Already。
	rep2, err := MigrateData(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if !rep2.Already {
		t.Fatalf("重跑应报已迁移: %+v", rep2)
	}
	// 目标残留 .migr-tmp 不应存在（rename 成功后清零）。
	if matches, _ := filepath.Glob(filepath.Join(dst, "*.migr-tmp")); len(matches) != 0 {
		t.Fatalf("目标残留临时文件: %v", matches)
	}
}

func TestMigrateDataRejectsMismatchedTarget(t *testing.T) {
	src := t.TempDir()
	seedMigrateStore(t, src, 2)
	dst := t.TempDir()
	seedMigrateStore(t, dst, 1) // 目标已有不同计数的库
	if _, err := MigrateData(src, dst); err == nil || !strings.Contains(err.Error(), "计数不一致") {
		t.Fatalf("目标计数不一致应拒绝，得 %v", err)
	}
}

func TestMigrateDataRejectsIncompleteSource(t *testing.T) {
	empty := t.TempDir() // 无任何文件
	if _, err := MigrateData(empty, filepath.Join(t.TempDir(), "db")); err == nil ||
		!strings.Contains(err.Error(), "源缺少") {
		t.Fatalf("空源应报缺文件，得 %v", err)
	}
	// from == to 防呆。
	d := t.TempDir()
	if _, err := MigrateData(d, d); err == nil || !strings.Contains(err.Error(), "相同") {
		t.Fatalf("from==to 应报错，得 %v", err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
