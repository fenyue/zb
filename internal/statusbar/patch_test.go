package statusbar

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// writeMiniAsar 在临时目录构造只含 out/renderer/index.html 与 package.json
// 两个条目的合成 asar（头部布局与真实 asar 同构：u32=4、u32=hdrLen、
// hdr 内 u32@4=jsonLen、json@8，数据区起点 8+hdrLen）。零真实环境。
func writeMiniAsar(t *testing.T, html []byte) string {
	t.Helper()
	file := func(size int64, off string) map[string]any {
		return map[string]any{"size": size, "offset": off}
	}
	dir := func(files map[string]any) map[string]any {
		return map[string]any{"files": files}
	}
	tree := dir(map[string]any{
		"out": dir(map[string]any{
			"renderer": dir(map[string]any{
				"index.html": file(int64(len(html)), "0"),
			}),
		}),
		"package.json": file(2, strconv.Itoa(len(html))),
	})
	j, err := json.Marshal(tree)
	if err != nil {
		t.Fatalf("marshal tree: %v", err)
	}
	hdr := make([]byte, 8+len(j))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(j)))
	copy(hdr[8:], j)
	buf := make([]byte, 0, 8+len(hdr)+len(html)+2)
	buf = append(buf, 4, 0, 0, 0)
	h := uint32(len(hdr))
	buf = append(buf, byte(h), byte(h>>8), byte(h>>16), byte(h>>24))
	buf = append(buf, hdr...)
	buf = append(buf, html...)
	buf = append(buf, "{}"...) // package.json 数据
	p := filepath.Join(t.TempDir(), "app.asar")
	if err := os.WriteFile(p, buf, 0o644); err != nil {
		t.Fatalf("write mini asar: %v", err)
	}
	return p
}

// sampleHTML 构造带 <style>（含可压缩空白）与唯一 </body> 的最小页面。
func sampleHTML() []byte {
	style := strings.Repeat("\n    ", 80) // 400 字节空白可压缩
	return []byte(`<!doctype html><html><head><style>html,body{margin:0}` +
		style + `</style></head><body><div id=root></div></body></html>`)
}

func asarSize(t *testing.T, p string) int64 {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatalf("stat asar: %v", err)
	}
	return st.Size()
}

func mustOpen(t *testing.T, p string) *Archive {
	t.Helper()
	a, err := Open(p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return a
}

func TestInstallRemoveRoundTrip(t *testing.T) {
	html := sampleHTML()
	p := writeMiniAsar(t, html)
	root := t.TempDir()
	size0 := asarSize(t, p)

	a := mustOpen(t, p)
	res, err := Install(a, root, 7900)
	if err != nil || !res.Changed {
		t.Fatalf("install: res=%+v err=%v", res, err)
	}
	if got := asarSize(t, p); got != size0 {
		t.Fatalf("等长不变量破坏: %d→%d", size0, got)
	}
	st, _, err := a.State(root)
	if err != nil || !st.Injected || st.Port != 7900 || st.Version != 1 {
		t.Fatalf("state after install: %+v err=%v", st, err)
	}
	if !st.Backup {
		t.Fatalf("备份未落盘")
	}

	res2, err := Remove(a, root)
	if err != nil || !res2.Changed || !res2.Restored {
		t.Fatalf("remove: res=%+v err=%v", res2, err)
	}
	if got := asarSize(t, p); got != size0 {
		t.Fatalf("remove 后长度漂移: %d→%d", size0, got)
	}
	cur, _, err := a.Read(RendererEntry)
	if err != nil || !bytes.Equal(cur, html) {
		t.Fatalf("remove 后与原始不一致: err=%v equal=%v", err, bytes.Equal(cur, html))
	}
}

func TestInstallIdempotentSamePort(t *testing.T) {
	p := writeMiniAsar(t, sampleHTML())
	root := t.TempDir()
	a := mustOpen(t, p)
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("install1: %v", err)
	}
	res, err := Install(a, root, 7900)
	if err != nil || !res.Already || res.Changed {
		t.Fatalf("install2 期望 Already: res=%+v err=%v", res, err)
	}
}

func TestRepatchOnPortChange(t *testing.T) {
	p := writeMiniAsar(t, sampleHTML())
	root := t.TempDir()
	size0 := asarSize(t, p)
	a := mustOpen(t, p)
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("install 7900: %v", err)
	}
	res, err := Install(a, root, 7901)
	if err != nil || !res.Repatched || !res.Changed {
		t.Fatalf("repatch: res=%+v err=%v", res, err)
	}
	if got := asarSize(t, p); got != size0 {
		t.Fatalf("repatch 后长度漂移: %d→%d", size0, got)
	}
	st, _, err := a.State(root)
	if err != nil || st.Port != 7901 {
		t.Fatalf("repatch 后 state: %+v err=%v", st, err)
	}
	// 备份仍是首次注入的干净原文
	html, _, _ := a.Read(RendererEntry)
	if bytes.Equal(html, sampleHTML()) {
		t.Fatalf("repatch 后不应等于原文")
	}
}

func TestRemoveBlankWhenBackupMissing(t *testing.T) {
	p := writeMiniAsar(t, sampleHTML())
	root := t.TempDir()
	a := mustOpen(t, p)
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("install: %v", err)
	}
	// 模拟备份丢失：删掉备份目录
	if err := os.RemoveAll(BackupDir(root)); err != nil {
		t.Fatalf("rm backup: %v", err)
	}
	size0 := asarSize(t, p)
	res, err := Remove(a, root)
	if err != nil || !res.Changed || !res.Blanked {
		t.Fatalf("remove 期望空白化: res=%+v err=%v", res, err)
	}
	if got := asarSize(t, p); got != size0 {
		t.Fatalf("空白化后长度漂移: %d→%d", size0, got)
	}
	st, _, err := a.State(root)
	if err != nil || st.Injected {
		t.Fatalf("空白化后仍检出注入: %+v err=%v", st, err)
	}
}

func TestRemoveNotFoundAfterUpgrade(t *testing.T) {
	// ZCode 升级：整个 index.html 被新版本覆盖（无标记、size 不同）
	p := writeMiniAsar(t, sampleHTML())
	root := t.TempDir()
	a := mustOpen(t, p)
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("install: %v", err)
	}
	upgraded := append([]byte(nil), sampleHTML()...)
	upgraded = append(upgraded, []byte("<!-- new version extra -->")...)
	e, _ := a.entries[RendererEntry]
	e.Size = int64(len(upgraded))
	a.entries[RendererEntry] = e
	if err := a.writeEntryData(e, upgraded); err != nil {
		t.Fatalf("simulate upgrade: %v", err)
	}
	res, err := Remove(a, root)
	if err != nil || !res.NotFound {
		t.Fatalf("remove 期望 NotFound: res=%+v err=%v", res, err)
	}
}

func TestRemoveFallsBackToBlankOnBadBackup(t *testing.T) {
	p := writeMiniAsar(t, sampleHTML())
	root := t.TempDir()
	a := mustOpen(t, p)
	_, e, err := a.Read(RendererEntry)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("install: %v", err)
	}
	// 备份长度不符（伪造升级前旧备份）
	orig, _ := backupFiles(root, e.Size)
	if err := os.WriteFile(orig, []byte("short"), 0o644); err != nil {
		t.Fatalf("write bad backup: %v", err)
	}
	res, err := Remove(a, root)
	if err != nil || !res.Blanked {
		t.Fatalf("期望空白化: res=%+v err=%v", res, err)
	}
	st, _, _ := a.State(root)
	if st.Injected {
		t.Fatalf("空白化后仍检出注入")
	}
}

// staleLoader 是 404 旧路径版 loader（与 Loader(7900) 等长）——2026-11-25
// 真机形态：asar 内 /api/statusbar.js。
func staleLoader() []byte {
	return bytes.Replace(Loader(7900), []byte("/api/statusbar/js"), []byte("/api/statusbar.js"), 1)
}

// staleAsarWithBackup 构造「已注入旧 loader 且备份有效」夹具——真机形态：
// 首次注入时 saveBackup 已落盘，其后 loader 内容过期（同端口换内容）。
// 重打的前提是备份可用，所以不能再拿无备份的合成 asar 充当已注入机器。
// 返回 asar 路径与数据根。
func staleAsarWithBackup(t *testing.T) (p, root string) {
	t.Helper()
	p = writeMiniAsar(t, sampleHTML())
	root = t.TempDir()
	a := mustOpen(t, p)
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("首次注入: %v", err)
	}
	html, e, err := a.Read(RendererEntry)
	if err != nil {
		t.Fatalf("读回: %v", err)
	}
	span := markerRe.FindIndex(html)
	old := staleLoader()
	if span == nil || len(old) != span[1]-span[0] {
		t.Fatalf("夹具前提破坏：旧 loader 应与现片段等长（span=%v）", span)
	}
	copy(html[span[0]:], old)
	if err := a.writeEntryData(e, html); err != nil {
		t.Fatalf("写入旧 loader: %v", err)
	}
	return p, root
}

// readAsar 读 asar 全量字节（拒写断言用：改动前后必须逐字节相等）。
func readAsar(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("读 asar: %v", err)
	}
	return b
}

// assertRepatchRefused 断言重打被拒：返回 error、未写（Changed=false）、
// 错误带备份路径与补救办法、asar 字节逐字节不变。
func assertRepatchRefused(t *testing.T, res InstallResult, err error, root, p string, before []byte) {
	t.Helper()
	if err == nil {
		t.Fatalf("备份不可用时重打应拒写: res=%+v", res)
	}
	if res.Changed {
		t.Fatalf("拒写时不应标记 Changed: %+v", res)
	}
	// 注入不改条目长度：备份路径按原文长度定位。
	orig, _ := backupFiles(root, int64(len(sampleHTML())))
	for _, want := range []string{"未写入", orig, "zb statusbar install"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("拒写错误应含 %q（备份路径与补救办法），得 %q", want, err.Error())
		}
	}
	if after := readAsar(t, p); !bytes.Equal(after, before) {
		t.Fatal("拒写后 asar 字节被改动")
	}
}

func TestInstallRepatchsOnLoaderContentChange(t *testing.T) {
	// 回归：幂等判定曾按 Port 判等——同端口换 loader 内容被误判 Already
	// 永不重写（404 修复被吞的根因）。现在按内容逐字节比较。
	p, root := staleAsarWithBackup(t)
	a := mustOpen(t, p)
	res, err := Install(a, root, 7900)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !res.Repatched || !res.Changed {
		t.Fatalf("期望 Repatched+Changed: %+v", res)
	}
	// 重写后 asar 内应为新 loader，且再 install 幂等跳过
	html, _, err := a.Read(RendererEntry)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if m := markerRe.FindIndex(html); m == nil ||
		!bytes.Equal(html[m[0]:m[1]], Loader(7900)) {
		t.Fatalf("重写后 loader 与期望不符")
	}
	res2, err := Install(a, t.TempDir(), 7900)
	if err != nil || !res2.Already || res2.Changed {
		t.Fatalf("二次 install 期望 Already: %+v err=%v", res2, err)
	}
}

// TestInstallRepatchRefusesWhenBackupMissing：已注入机器重打前备份缺失 →
// 拒写（asar 已非原始态，备份是唯一还原源），错误点明备份路径与补救
// 办法，asar 字节不变。
func TestInstallRepatchRefusesWhenBackupMissing(t *testing.T) {
	p, root := staleAsarWithBackup(t)
	if err := os.RemoveAll(BackupDir(root)); err != nil {
		t.Fatalf("删备份目录: %v", err)
	}
	before := readAsar(t, p)
	res, err := Install(mustOpen(t, p), root, 7901)
	assertRepatchRefused(t, res, err, root, p, before)
}

// TestInstallRepatchRefusesWhenBackupSizeMismatch：备份大小与现条目不符 →
// 同样拒写；补救链（移走旧备份 → 恢复原始 asar → 首次注入重建备份）走通
// 后重打恢复放行。移走这步已非必需（原始态 install 会直接覆盖不符的
// 备份，见 TestInstallRefreshesStaleBackupOnPristineEntry）；保留它是
// 顺带覆盖「备份缺失」的创建分支。
func TestInstallRepatchRefusesWhenBackupSizeMismatch(t *testing.T) {
	p, root := staleAsarWithBackup(t)
	a := mustOpen(t, p)
	_, e, err := a.Read(RendererEntry)
	if err != nil {
		t.Fatalf("读条目: %v", err)
	}
	orig, _ := backupFiles(root, e.Size)
	if err := os.WriteFile(orig, []byte("short"), 0o644); err != nil {
		t.Fatalf("伪造大小不符的备份: %v", err)
	}
	before := readAsar(t, p)
	res, err := Install(a, root, 7901)
	assertRepatchRefused(t, res, err, root, p, before)

	// 补救链：移走不符的备份 → 原始 asar 就位 → 首次注入重建备份。
	if err := os.Remove(orig); err != nil {
		t.Fatalf("移走旧备份: %v", err)
	}
	if err := os.WriteFile(p, readAsar(t, writeMiniAsar(t, sampleHTML())), 0o644); err != nil {
		t.Fatalf("恢复原始 asar: %v", err)
	}
	if res, err := Install(mustOpen(t, p), root, 7901); err != nil || !res.Changed || res.Repatched {
		t.Fatalf("补救后首次注入应成功: res=%+v err=%v", res, err)
	}
	if _, ok := loadBackup(root, e); !ok {
		t.Fatal("补救后应重建可用备份")
	}
	if res, err := Install(mustOpen(t, p), root, 7902); err != nil || !res.Repatched || !res.Changed {
		t.Fatalf("备份可用后重打应放行: res=%+v err=%v", res, err)
	}
}

// upgradedHTML 造「ZCode 升级后的新版 index.html」。sameSize=true 时与旧版
// 逐字节等长（只换内容不换长度）——专打「备份与条目大小恰好相同」的盲区：
// 只比大小判不出旧版，必须逐字节比。
func upgradedHTML(sameSize bool) []byte {
	base := sampleHTML()
	if sameSize {
		return bytes.Replace(base, []byte("<div id=root>"), []byte("<div id=boot>"), 1)
	}
	return append(append([]byte(nil), base...), []byte("<!-- upgraded -->")...)
}

// TestInstallRefreshesStaleBackupOnPristineEntry：备份不变量——备份恒等于
// 当前条目的原始态。ZCode 升级把 asar 换成新版（未注入），备份仍是旧版；
// 此时 install 走原始态路径，必须把备份刷新为新版条目的逐字节副本
// （旧策略「首份优先、从不覆盖」会留着旧版备份：此后重打全被拒，卸载
// 还会拿旧版回灌新客户端）。
func TestInstallRefreshesStaleBackupOnPristineEntry(t *testing.T) {
	t.Run("upgrade_changes_size", func(t *testing.T) { assertStaleBackupRefreshed(t, false) })
	t.Run("upgrade_same_size_diff_content", func(t *testing.T) { assertStaleBackupRefreshed(t, true) })
}

func assertStaleBackupRefreshed(t *testing.T, sameSize bool) {
	t.Helper()
	old := sampleHTML()
	p := writeMiniAsar(t, old)
	root := t.TempDir()
	if _, err := Install(mustOpen(t, p), root, 7900); err != nil {
		t.Fatalf("旧版注入: %v", err)
	}
	// 升级：asar 整体换成新版（未注入态），数据根里的备份原地不动
	up := upgradedHTML(sameSize)
	if err := os.WriteFile(p, readAsar(t, writeMiniAsar(t, up)), 0o644); err != nil {
		t.Fatalf("模拟升级: %v", err)
	}
	a := mustOpen(t, p)
	orig, _ := backupFiles(root, a.entries[RendererEntry].Size)
	if bak, err := os.ReadFile(orig); err != nil || !bytes.Equal(bak, old) {
		t.Fatalf("夹具前提破坏：升级后备份应仍是旧版（err=%v equal=%v）", err, bytes.Equal(bak, old))
	}

	res, err := Install(a, root, 7900)
	if err != nil || !res.Changed || res.Repatched {
		t.Fatalf("升级后首次注入应成功: res=%+v err=%v", res, err)
	}
	if bak, err := os.ReadFile(orig); err != nil || !bytes.Equal(bak, up) {
		t.Fatalf("备份应刷新为新版条目的逐字节副本: err=%v equal=%v", err, bytes.Equal(bak, up))
	}
	// 备份已跟上当前条目：此后的重打不再被拒
	if res, err := Install(a, root, 7901); err != nil || !res.Repatched || !res.Changed {
		t.Fatalf("升级后重打应放行: res=%+v err=%v", res, err)
	}
	// 卸载还原到新版（不是旧版）——禁止用旧备份降级客户端
	if res, err := Remove(a, root); err != nil || !res.Restored {
		t.Fatalf("新版注入后卸载应按备份还原: res=%+v err=%v", res, err)
	}
	if cur, _, err := a.Read(RendererEntry); err != nil || !bytes.Equal(cur, up) {
		t.Fatalf("还原后应等于新版原始条目: err=%v equal=%v", err, bytes.Equal(cur, up))
	}
}

// TestInstallSkipsRewriteWhenBackupIsCurrent：备份已是当前原始条目的逐字节
// 副本 → install 不重写备份（幂等，不产生多余写入）。备份置只读作确定性
// 判据：任何重写都会失败并让 install 报「备份失败」；mtime 是补充证据。
func TestInstallSkipsRewriteWhenBackupIsCurrent(t *testing.T) {
	html := sampleHTML()
	p := writeMiniAsar(t, html)
	root := t.TempDir()
	a := mustOpen(t, p)
	if _, err := Install(a, root, 7900); err != nil {
		t.Fatalf("首次注入: %v", err)
	}
	// 卸载按备份还原 → 条目回到原始态，备份正是它的逐字节副本
	if _, err := Remove(a, root); err != nil {
		t.Fatalf("卸载: %v", err)
	}
	orig, _ := backupFiles(root, int64(len(html)))
	before, err := os.ReadFile(orig)
	if err != nil || !bytes.Equal(before, html) {
		t.Fatalf("夹具前提破坏：备份应等于原始条目: err=%v", err)
	}
	st0, err := os.Stat(orig)
	if err != nil {
		t.Fatalf("stat 备份: %v", err)
	}
	if err := os.Chmod(orig, 0o444); err != nil {
		t.Fatalf("备份置只读: %v", err)
	}
	t.Cleanup(func() { os.Chmod(orig, 0o644) })

	res, err := Install(a, root, 7900)
	if err != nil || !res.Changed || res.Repatched {
		t.Fatalf("备份已是副本：应不重写备份并照常注入: res=%+v err=%v", res, err)
	}
	st1, err := os.Stat(orig)
	if err != nil || !st1.ModTime().Equal(st0.ModTime()) {
		t.Fatalf("备份被重写: mtime %v → %v（err=%v）", st0.ModTime(), st1.ModTime(), err)
	}
	if after, err := os.ReadFile(orig); err != nil || !bytes.Equal(after, html) {
		t.Fatalf("备份内容应不变: err=%v", err)
	}
}

// TestInstallCreatesBackupWhenMissing：备份缺失＋条目原始态 → install 创建
// 等于原始条目的备份（连同 meta），照常注入。
func TestInstallCreatesBackupWhenMissing(t *testing.T) {
	html := sampleHTML()
	p := writeMiniAsar(t, html)
	root := t.TempDir() // 全新数据根：连 statusbar 目录都还没有
	res, err := Install(mustOpen(t, p), root, 7900)
	if err != nil || !res.Changed || res.Repatched {
		t.Fatalf("备份缺失时应直接创建并注入: res=%+v err=%v", res, err)
	}
	a := mustOpen(t, p)
	e := a.entries[RendererEntry]
	bak, ok := loadBackup(root, e)
	if !ok || !bytes.Equal(bak, html) {
		t.Fatalf("应创建等于原始条目的备份: ok=%v equal=%v", ok, bytes.Equal(bak, html))
	}
	orig, meta := backupFiles(root, e.Size)
	if b, err := os.ReadFile(orig); err != nil || !bytes.Equal(b, html) {
		t.Fatalf("备份文件应等于原始条目: err=%v", err)
	}
	if _, err := os.Stat(meta); err != nil {
		t.Fatalf("meta 应随备份落盘: %v", err)
	}
	if st, _, err := a.State(root); err != nil || !st.Backup {
		t.Fatalf("State 应报备份存在: st=%+v err=%v", st, err)
	}
}

// TestInstallInjectedLeavesBackupUntouched：条目注入态下 install 的三条路径
// （重打/幂等跳过/拒写）都不碰备份——备份只能是原始态，注入态内容一旦存
// 进去，卸载就会还原出带残片的页面。备份置只读作确定性判据：重打与幂等
// 路径上任何对备份的写入都会让 install 报「备份失败」。
// 「注入态＋备份大小不符 → 拒写且 asar 字节不变」已有
// TestInstallRepatchRefusesWhenBackupSizeMismatch，此处只补「备份原样不动」。
func TestInstallInjectedLeavesBackupUntouched(t *testing.T) {
	p, root := staleAsarWithBackup(t)
	a := mustOpen(t, p)
	e := a.entries[RendererEntry]
	pristine := sampleHTML()
	orig, _ := backupFiles(root, e.Size)
	if bak, err := os.ReadFile(orig); err != nil || !bytes.Equal(bak, pristine) {
		t.Fatalf("夹具前提破坏：备份应等于原始条目: err=%v", err)
	}
	if err := os.Chmod(orig, 0o444); err != nil {
		t.Fatalf("备份置只读: %v", err)
	}
	t.Cleanup(func() { os.Chmod(orig, 0o644) })

	// ① 重打（旧 loader → 新 loader）：只写 asar
	if res, err := Install(a, root, 7900); err != nil || !res.Repatched || !res.Changed {
		t.Fatalf("重打应放行且不碰备份: res=%+v err=%v", res, err)
	}
	// ② 幂等跳过
	if res, err := Install(a, root, 7900); err != nil || !res.Already || res.Changed {
		t.Fatalf("同 loader 应幂等跳过: res=%+v err=%v", res, err)
	}
	if bak, err := os.ReadFile(orig); err != nil || !bytes.Equal(bak, pristine) {
		t.Fatalf("重打/幂等后备份仍是原始条目: err=%v", err)
	}

	// ③ 拒写：备份换成与条目大小不符的内容 → 重打被拒，备份原样不动
	// （既不覆盖也不删——不会被注入态内容顶替）。
	if err := os.Chmod(orig, 0o644); err != nil {
		t.Fatalf("备份恢复可写: %v", err)
	}
	stale := []byte("not the pristine entry")
	if err := os.WriteFile(orig, stale, 0o644); err != nil {
		t.Fatalf("写入不符的备份: %v", err)
	}
	before := readAsar(t, p)
	res, err := Install(a, root, 7901)
	assertRepatchRefused(t, res, err, root, p, before)
	if bak, err := os.ReadFile(orig); err != nil || !bytes.Equal(bak, stale) {
		t.Fatalf("拒写后备份应原样不动: err=%v", err)
	}

	// 最后一道闸本身：直接拿注入态内容调 saveBackup 必须被拒，备份不动
	// （此处备份已置回可写，闸若失效写入会成功——与上面的只读判据互补）。
	cur, _, err := a.Read(RendererEntry)
	if err != nil || !markerRe.Match(cur) {
		t.Fatalf("条目应为注入态: err=%v injected=%v", err, markerRe.Match(cur))
	}
	if err := saveBackup(root, p, cur, e); err == nil {
		t.Fatal("注入态内容不得存为备份")
	}
	if bak, err := os.ReadFile(orig); err != nil || !bytes.Equal(bak, stale) {
		t.Fatalf("闸拒后备份应原样不动: err=%v", err)
	}
}

func TestLoaderURLMatchesServeRoute(t *testing.T) {
	// 回归：loader URL 与 serve 路由 /api/statusbar/js 逐字一致——
	// 曾因写成 /api/statusbar.js（404）致状态条静默不挂载（2026-11-25）。
	loader := string(Loader(7900))
	if !strings.Contains(loader, `s.src="http://127.0.0.1:7900/api/statusbar/js?t="`) {
		t.Fatalf("loader URL 与 serve 路由不符: %s", loader)
	}
	if strings.Contains(loader, "statusbar.js") {
		t.Fatalf("loader 仍含 404 旧路径 statusbar.js")
	}
}

// legacyLoaderV1 是首版 loader 原文（5 次×3 秒重试），只作长度预算基准：
// 已注入机器上旧片段的空位长度=首版片段长度，等长原位重写要求新 loader
// 不超过它。禁随 Loader 同步修改（289 字节@7900 由 TestLoaderWithinLegacyBudget
// 固化）。
func legacyLoaderV1(port int) []byte {
	return []byte(`<script>` + MarkerStart + `1*/!function r(n){var s=document.createElement("script");` +
		`window.__ZB_PORT__=` + strconv.Itoa(port) + `;` +
		`s.src="http://127.0.0.1:` + strconv.Itoa(port) + `/api/statusbar/js?t="+Date.now();` +
		`s.onerror=function(){n>0&&setTimeout(function(){r(n-1)},3e3)};` +
		`document.body.appendChild(s)}(5)` + MarkerEnd + `</script>`)
}

func TestLoaderWithinLegacyBudget(t *testing.T) {
	// 等长原位重写前提：新片段必须塞得进首版片段的空位（端口位数变化时
	// 两者同步增减，差值恒定；1/7900/65535 覆盖个位、四位、五位端口）。
	for _, p := range []int{1, 7900, 65535} {
		if n, legacy := len(Loader(p)), len(legacyLoaderV1(p)); n > legacy {
			t.Fatalf("port=%d: 新 loader %d 字节 > 首版 %d 字节，已注入机器无法原位重写",
				p, n, legacy)
		}
	}
	if got := len(legacyLoaderV1(7900)); got != 289 {
		t.Fatalf("首版片段长度被改动: 期望 289 实得 %d（长度预算基准，禁改）", got)
	}
	// 逐字节 golden：长期重试版全文 288 字节（2026-11-26）。
	const want = `<script>/*zb-statusbar:v1*/!function r(n){var s=document.createElement("script");window.__ZB_PORT__=7900;s.src="http://127.0.0.1:7900/api/statusbar/js?t="+Date.now();s.onerror=function(){0<n--&&setTimeout(r,939<n?3e3:3e4,n)};document.body.appendChild(s)}(960)/*zb-statusbar:end*/</script>`
	if got := Loader(7900); !bytes.Equal(got, []byte(want)) {
		t.Fatalf("loader 与期望片段不逐字节相等（实得 %d 字节，期望 %d）:\n got: %s",
			len(got), len(want), got)
	}
	loader := string(Loader(7900))
	for _, frag := range []string{"}(960)", "939<n?3e3:3e4"} {
		if !strings.Contains(loader, frag) {
			t.Fatalf("loader 缺少长期重试片段 %q: %s", frag, loader)
		}
	}
}

func TestRepatchInPlaceLegacyToLongRetry(t *testing.T) {
	// 已注入机器的升级路径：首版片段（空位 289）→ 长期重试片段（288），
	// 等长补空格，span 外一个字节不动。
	html, err := buildPatched(sampleHTML(), legacyLoaderV1(7900))
	if err != nil {
		t.Fatalf("buildPatched(首版 loader): %v", err)
	}
	span := markerRe.FindIndex(html)
	if span == nil || !bytes.Equal(html[span[0]:span[1]], legacyLoaderV1(7900)) {
		t.Fatalf("合成 html 的注入片段应为首版 loader 原文")
	}
	loader := Loader(7900)
	got, err := repatchInPlace(html, loader, [2]int{span[0], span[1]})
	if err != nil {
		t.Fatalf("repatchInPlace: %v", err)
	}
	if len(got) != len(html) {
		t.Fatalf("等长不变量破坏: %d→%d", len(html), len(got))
	}
	if !bytes.Contains(got, loader) {
		t.Fatalf("重写后不含新 loader")
	}
	if bytes.Contains(got, []byte(`(5)/*zb-statusbar`)) {
		t.Fatalf("重写后仍残留首版片段文本")
	}
	if !bytes.Equal(got[:span[0]], html[:span[0]]) || !bytes.Equal(got[span[1]:], html[span[1]:]) {
		t.Fatalf("span 外字节被改动")
	}
	// 新片段之后到 span 末尾应恰为「首版-新版」长度差的全空格补位
	tail := got[span[0]+len(loader) : span[1]]
	if want := len(legacyLoaderV1(7900)) - len(loader); len(tail) != want {
		t.Fatalf("补位长度 %d ≠ 首版与新版长度差 %d", len(tail), want)
	}
	for i, b := range tail {
		if b != ' ' {
			t.Fatalf("补位第 %d 字节不是空格: %q", i, tail)
		}
	}
	// 二次重写（新→新）幂等：Install 幂等判定与 Check 过期判定都按
	// markerRe span 与 Loader 逐字节比较，补位空格在 </script> 之后不入 span。
	span2 := markerRe.FindIndex(got)
	if span2 == nil || !bytes.Equal(got[span2[0]:span2[1]], loader) {
		t.Fatalf("重写后 markerRe span 应恰为新 loader")
	}
	again, err := repatchInPlace(got, loader, [2]int{span2[0], span2[1]})
	if err != nil {
		t.Fatalf("repatchInPlace 二次: %v", err)
	}
	if !bytes.Equal(again, got) {
		t.Fatalf("二次 repatchInPlace 应幂等（输出与输入逐字节相等）")
	}
}

func TestBuildPatchedInsufficientSpace(t *testing.T) {
	// <style> 无空白可压
	html := []byte(`<!doctype html><html><head><style>a{b:c}</style></head><body>x</body></html>`)
	_, err := buildPatched(html, Loader(7900))
	if err == nil || !strings.Contains(err.Error(), "空白不足") {
		t.Fatalf("期望空白不足错误: %v", err)
	}
}

func TestOpenRejectsGarbage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.asar")
	os.WriteFile(p, []byte("not an asar at all"), 0o644)
	if _, err := Open(p); err == nil {
		t.Fatalf("垃圾文件应报错")
	}
	a := writeMiniAsar(t, sampleHTML())
	ar := mustOpen(t, a)
	if _, _, err := ar.Read("no/such/file"); err == nil {
		t.Fatalf("缺失条目应报错")
	}
}

func TestWritableFalseOnReadonly(t *testing.T) {
	p := writeMiniAsar(t, sampleHTML())
	os.Chmod(p, 0o400)
	t.Cleanup(func() { os.Chmod(p, 0o644) })
	a := mustOpen(t, p)
	if a.Writable() {
		t.Fatalf("只读文件不应可写")
	}
	if _, err := Install(a, t.TempDir(), 7900); err != ErrNotWritable {
		t.Fatalf("期望 ErrNotWritable: %v", err)
	}
}
