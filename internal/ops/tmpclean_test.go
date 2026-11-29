// tmpclean_test.go：C1 tmp 清理测试（假根 fixture + os.Chtimes 可控 mtime；
// 30 天阈值程序化断言——领域致命项 7：只碰 repo tmp/ 与 ops workdir）。
package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setAge 把路径 mtime（含目录）拨到 now-age。
func setAge(t *testing.T, path string, now time.Time, age time.Duration) {
	t.Helper()
	ts := now.Add(-age)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatalf("Chtimes %s: %v", path, err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("应保留 %s: %v", path, err)
	}
}

func mustGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("应删除 %s（仍存在 err=%v）", path, err)
	}
}

// TestCleanStaleTreeThreshold 阈值矩阵：31 天删 / 29 天留；空目录原超期删、
// 未超期留；嵌套超期树整树清空（文件+目录）；root 自身永不删。
func TestCleanStaleTreeThreshold(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	for _, d := range []string{root, nested, filepath.Join(root, "empty-old"), filepath.Join(root, "empty-new")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name string, age time.Duration) {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		setAge(t, p, now, age)
	}
	write("stale.txt", 31*24*time.Hour)
	write("fresh.txt", 29*24*time.Hour)
	write(filepath.Join("nested", "old.txt"), 31*24*time.Hour)
	setAge(t, nested, now, 31*24*time.Hour)
	setAge(t, filepath.Join(root, "empty-old"), now, 40*24*time.Hour)
	setAge(t, filepath.Join(root, "empty-new"), now, 2*24*time.Hour)

	n, err := cleanStaleTree(root, now)
	if err != nil {
		t.Fatalf("cleanStaleTree: %v", err)
	}
	// 4 = stale.txt + nested/old.txt + nested + empty-old；fresh.txt 与
	// empty-new（未超期空目录）保留。
	if n != 4 {
		t.Fatalf("删除数应 4（实删 %d）", n)
	}
	mustGone(t, filepath.Join(root, "stale.txt"))
	mustGone(t, filepath.Join(root, "nested"))
	mustGone(t, filepath.Join(root, "empty-old"))
	mustExist(t, filepath.Join(root, "fresh.txt"))
	mustExist(t, filepath.Join(root, "empty-new"))
	mustExist(t, root) // root 永不删
}

// TestTmpCleanFailOpen：root 不存在（探测失败的 repo）与存在但无超期项的
// workdir 均正常返回 0，不报错不阻断。
func TestTmpCleanFailOpen(t *testing.T) {
	r, dirs, _, _ := newDetRunner(t)
	if n := r.tmpClean(Config{RepoDir: "X:/definitely/not/exist"}, time.Now()); n != 0 {
		t.Fatalf("repo tmp 不存在应记 0（实得 %d）", n)
	}
	if _, err := os.Stat(dirs.WorkDir); err != nil {
		t.Fatalf("workdir 应存在: %v", err)
	}
}

// TestRunnerIntegrateTmpClean integrate 全链：成功收尾触发清理（workdir +
// repo tmp 两处）、note 记 tmp-cleaned、成功状态不受影响、Run 产物文件
// （input.json，mtime=now）不误删。
func TestRunnerIntegrateTmpClean(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	// 假 repo（显式配置，禁真实扫盘）：tmp/ 下 31 天×2 文件+超期空目录 +
	// 29 天文件（保留）。
	repo := filepath.Join(t.TempDir(), "repo")
	repoTmp := filepath.Join(repo, "tmp")
	if err := os.MkdirAll(filepath.Join(repoTmp, "empty-old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(dirs, Config{Tasks: []TaskConfig{
		{Name: TaskIntegrate, Enabled: true, Time: "10:00"},
	}, RepoDir: repo, PricingSource: ptrTo("")}); err != nil { // P0-2：禁价格刷新防外呼
		t.Fatal(err)
	}
	now := base
	touch := func(path string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		setAge(t, path, now, age)
	}
	touch(filepath.Join(repoTmp, "stale-repo.txt"), 31*24*time.Hour)
	touch(filepath.Join(repoTmp, "fresh-repo.txt"), 29*24*time.Hour)
	setAge(t, filepath.Join(repoTmp, "empty-old"), now, 35*24*time.Hour)
	// 致命项 7 程序化断言：repo 根下 tmp/ 之外的超期文件禁扫禁删。
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(filepath.Join(repo, "secret-stale.txt"), 31*24*time.Hour)
	touch(filepath.Join(repo, "src", "old.go"), 31*24*time.Hour)
	// workdir：31 天文件删 + 29 天文件留（input.json 由 Run 写出，
	// mtime=now 天然保留）。
	touch(filepath.Join(dirs.WorkDir, "stale-wd.json"), 31*24*time.Hour)
	touch(filepath.Join(dirs.WorkDir, "fresh-wd.json"), 29*24*time.Hour)

	rec := r.Run(context.Background(), TaskIntegrate, false)
	if rec.Status != "success" {
		t.Fatalf("清理不得影响成功判定: %+v", rec)
	}
	// 删除 3 项 = repo tmp 的 stale-repo.txt 与超期空目录 empty-old +
	// workdir 的 stale-wd.json（fresh 两个与 Run 产物保留）。
	if !strings.Contains(rec.Note, "tmp-cleaned: 3") {
		t.Fatalf("note 应记 tmp-cleaned: 3: %q", rec.Note)
	}
	mustGone(t, filepath.Join(repoTmp, "stale-repo.txt"))
	mustGone(t, filepath.Join(repoTmp, "empty-old"))
	mustGone(t, filepath.Join(dirs.WorkDir, "stale-wd.json"))
	mustExist(t, filepath.Join(repoTmp, "fresh-repo.txt"))
	mustExist(t, filepath.Join(dirs.WorkDir, "fresh-wd.json"))
	mustExist(t, filepath.Join(dirs.WorkDir, "input.json"))
	mustExist(t, filepath.Join(repo, "secret-stale.txt")) // tmp/ 外禁扫（致命项 7）
	mustExist(t, filepath.Join(repo, "src", "old.go"))
	mustExist(t, repoTmp) // 两处根目录永不删
}

// TestTmpCleanGuardRootsCompress（矩阵 11）：guard-roots.jsonl >30 天行
// 压缩、坏行丢弃、新行保留；同目录无关文件不误删（单文件路径不走
// cleanStaleTree）；无剔除时文件不动。
func TestTmpCleanGuardRootsCompress(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	dataRoot := filepath.Dir(dirs.Root)
	rootsPath := filepath.Join(dataRoot, guardRootsFile)
	oldTs := base.Add(-31 * 24 * time.Hour).Format(time.RFC3339)
	freshTs := base.Add(-29 * 24 * time.Hour).Format(time.RFC3339)
	content := `{"ts":"` + oldTs + `","session":"s-old","root":"F:/old"}` + "\n" +
		`{"ts":"` + freshTs + `","session":"s-new","root":"F:/new"}` + "\n" +
		`broken-line` + "\n"
	if err := os.WriteFile(rootsPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// 同目录无关文件：单文件压缩路径禁误删（数据根不属 cleanStaleTree 两根）。
	neighbor := filepath.Join(dataRoot, "guard-hits.jsonl")
	if err := os.WriteFile(neighbor, []byte(`{"x":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// RepoDir 指向不存在路径：禁真实扫盘（测试零真实环境）。
	if n := r.tmpClean(Config{RepoDir: "X:/definitely/not/exist"}, base); n != 2 {
		t.Fatalf("压缩应剔除 2 行（旧+坏），得 %d", n)
	}
	b, err := os.ReadFile(rootsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"s-new"`) || !strings.Contains(lines[0], `"F:/new"`) {
		t.Fatalf("压缩后应只剩新行：%q", string(b))
	}
	mustExist(t, neighbor)

	// 无剔除（全保留）：不重写文件、返回 0。
	before := string(b)
	if n := r.tmpClean(Config{RepoDir: "X:/definitely/not/exist"}, base); n != 0 {
		t.Fatalf("无剔除应记 0（实得 %d）", n)
	}
	if after, _ := os.ReadFile(rootsPath); string(after) != before {
		t.Fatalf("全保留禁重写文件：%q", string(after))
	}
}

// TestTmpCleanBakCleanup（提案 #10）：数据根顶层超期 *.bak 删、未超期留；
// 顶层非 .bak 超期文件与子目录内 .bak 均不碰（仅顶层不递归）。
func TestTmpCleanBakCleanup(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	dataRoot := filepath.Dir(dirs.Root)
	touch := func(path string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		setAge(t, path, base, age)
	}
	touch(filepath.Join(dataRoot, "old.bak"), 31*24*time.Hour)
	touch(filepath.Join(dataRoot, "new.bak"), 29*24*time.Hour)
	touch(filepath.Join(dataRoot, "keep.txt"), 40*24*time.Hour) // 超期但非 .bak
	sub := filepath.Join(dataRoot, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	touch(filepath.Join(sub, "inner.bak"), 40*24*time.Hour) // 子目录不递归

	// workdir 空 + guard 单文件缺失 + repo 指向不存在 → 计数只含 .bak。
	if n := r.tmpClean(Config{RepoDir: "X:/definitely/not/exist"}, base); n != 1 {
		t.Fatalf("应仅删 1 个数据根顶层 .bak（实得 %d）", n)
	}
	mustGone(t, filepath.Join(dataRoot, "old.bak"))
	mustExist(t, filepath.Join(dataRoot, "new.bak"))
	mustExist(t, filepath.Join(dataRoot, "keep.txt"))
	mustExist(t, filepath.Join(sub, "inner.bak"))
}
