// cutover 假根全链测试：dry-run 零改动 → --yes 执行全断言 → 幂等重跑 →
// rollback 还原；预检失败分支拒绝且零改动。全程 t.TempDir() 假根 +
// 路径前缀断言，绝不触碰真实 ~/.zcode（环境改动型测试零真实环境约束）。
package cliops

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/importer"
	"zb/internal/store"
)

// fixedCutoverAt 注入固定时间戳（断言路径名可复现）。
var fixedCutoverAt = time.Date(2026, 9, 10, 23, 0, 0, 0, time.Local)

const fixedCutoverTS = "20260910-230000"

// fakeAgentsLines 构造与真实 ~/.zcode/AGENTS.md 结构等价的 60 行 fixture
// （两节标题文本逐字一致、位于 L18/L24、后邻 L31 验证节；其余节内容为
// 等位数占位——字节断言只依赖 fixture 自身重建，不依赖真实文件内容）。
func fakeAgentsLines() []string {
	return []string{
		"# 角色定位",
		"资深系统级架构师兼高级开发工程师。",
		"",
		"# 核心工作流",
		"任务分级: L1 轻量 / L2 标准。",
		"方案审查: 先判定方案可行性与合理性。",
		"规划先行: 执行前在 task/ 建计划文件。",
		"迭代与重试: 失败最多自动修 2 次。",
		"安全边界: 未经同意禁改项目目录外文件。",
		"子代理流水线: 编码优先走子代理。",
		"上下文经济: 重探索派 scout。",
		"会话拆分与工具开销: 上下文达 300K 写 checkpoint。",
		"跨会话接力: 会话上下文互不继承。",
		"核心工作流收尾行。",
		"",
		"（核心工作流尾注）",
		"",
		"# 防重复犯错（lessons 分片计数制）",
		"- ~/.zcode/lessons/ 按技术域分片，counts.json 记每条命中计数。",
		"- 注入: 新会话首个编码任务前跑 lessons.py top 注入前 10 条。",
		"- 计数与新增: 命中 bump / 新教训 add。",
		"- 单片段 <=15K 字节，超限按低计数+旧日期优先归档。",
		"",
		"# 跨项目知识库（knowledge/）",
		"- ~/.zcode/knowledge/ 存跨项目已验证方案: 一主题一文件。",
		"- 任务开场: rg -il 检索知识库，命中后窄读再动手。",
		"- 收尾落盘: 新打通方案经实际命令验证后入库。",
		"- 落盘侧重: 易错点/踩坑修复与本机实际验证的高复用方案。",
		"- 构建环境隔离: 跨项目禁直接复用他项目的构建环境。",
		"",
		"# 验证与证据先行",
		"编译通过/测试通过必须附实际命令+关键输出。",
		"文档自洽性检查: 抽关键论断逐条核对。",
		"环境改动型测试零真实环境。",
		"API 查证: 不熟的库函数先查证。",
		"检索: 大目录递归优先 rg。",
		"",
		"# 环境硬性约定",
		"编码: 源文件 UTF-8 无 BOM。",
		"平台: 双机环境 Windows 11 + macOS。",
		"工具选型: 工具类小程序优先 Golang。",
		"",
		"# 全局编码哲学",
		"显式优于隐式。",
		"正交与最小特权。",
		"契约先行。",
		"备份留档: 项目根无 .git 即自动 git init。",
		"",
		"# 语言级规范",
		"C/C++: 栈内存与 RAII 优先。",
		"Golang: 禁 _ 吞 error。",
		"Rust: 非测试禁 unwrap()。",
		"Python: Windows 一律 PYTHONUTF8=1。",
		"Shell: 改源码一律 Edit 工具。",
		"PowerShell: .ps1 必须 UTF-8 带 BOM。",
		"",
		"# 交互与输出",
		"全程中文输出结论。",
		"节奏: 禁一次性数百行代码。",
		"注释只写 Why 与不变量。",
	}
}

func crlfJoin(lines []string) []byte {
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

// cutoverFixture 构造假 home（AGENTS.md 60 行 CRLF + lessons/knowledge 拷
// testdata + install 态 config.json）与导入完成的临时库，返回
// (home, dataDir, exe, 原始 AGENTS.md 字节)。
func cutoverFixture(t *testing.T) (home, dataDir, exe string, origAgents []byte) {
	t.Helper()
	home = filepath.Join(t.TempDir(), "fakehome")
	zcode := filepath.Join(home, ".zcode")

	lines := fakeAgentsLines()
	if len(lines) != 60 {
		t.Fatalf("fixture 应 60 行（对齐真实文件），得 %d", len(lines))
	}
	origAgents = crlfJoin(lines)
	if err := os.MkdirAll(zcode, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentsMDPath(home), origAgents, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct{ src, dst string }{
		{"../../testdata/lessons", filepath.Join(zcode, "lessons")},
		{"../../testdata/knowledge", filepath.Join(zcode, "knowledge")},
	} {
		if err := copyDir(pair.src, pair.dst); err != nil {
			t.Fatalf("拷 fixture %s: %v", pair.src, err)
		}
	}

	// 临时库：全量 import testdata（预检基线 66+5 的来源）。
	dataDir = filepath.Join(t.TempDir(), "data")
	s, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := importer.ImportLessons(s, "../../testdata/lessons", fixedCutoverAt); err != nil {
		t.Fatalf("ImportLessons: %v", err)
	}
	if _, err := importer.ImportKnowledge(s, "../../testdata/knowledge"); err != nil {
		t.Fatalf("ImportKnowledge: %v", err)
	}

	// install 态 config.json（hook+MCP 指向 fake exe）。
	exe = fakeExe(t)
	if _, err := Install(home, exe, dataDir); err != nil {
		t.Fatal(err)
	}
	return home, dataDir, exe, origAgents
}

func cutoverOpts(home, dataDir, exe string, yes bool) CutoverOptions {
	return CutoverOptions{Home: home, DataDir: dataDir, ExePath: exe, Yes: yes, Now: fixedCutoverAt}
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func readAgents(t *testing.T, home string) []byte {
	t.Helper()
	b, err := os.ReadFile(agentsMDPath(home))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCutoverDryRunZeroMutation(t *testing.T) {
	home, dataDir, exe, orig := cutoverFixture(t)

	rep, err := Cutover(cutoverOpts(home, dataDir, exe, false))
	if err != nil {
		t.Fatal(err)
	}
	if !rep.DryRun || rep.Idempotent {
		t.Fatalf("期望 DryRun=true Idempotent=false: %+v", rep)
	}
	if rep.LessonEntries != 66 || rep.KnowledgeEntries != 5 {
		t.Fatalf("预检计数应为 66+5，得 %d+%d", rep.LessonEntries, rep.KnowledgeEntries)
	}
	// 零改动：AGENTS.md 字节不变；快照/zip/归档/标记均未生成。
	if got := readAgents(t, home); !bytes.Equal(got, orig) {
		t.Fatal("dry-run 改动了 AGENTS.md")
	}
	for _, p := range []string{
		cutoverSnapshotPath(home, fixedCutoverTS), cutoverZipPath(home, fixedCutoverTS),
		cutoverZipPath(home, fixedCutoverTS) + ".md5", cutoverArchiveDir(home, fixedCutoverTS),
		cutoverLastPath(home),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("dry-run 不应产生 %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".zcode", "lessons")); err != nil {
		t.Fatal("dry-run 后旧 lessons 目录应仍在原位")
	}
	for _, l := range rep.Lines() {
		t.Log(l)
	}
}

func TestCutoverExecuteIdempotentRollback(t *testing.T) {
	home, dataDir, exe, orig := cutoverFixture(t)
	zcode := filepath.Join(home, ".zcode")
	lessonsDir := filepath.Join(zcode, "lessons")
	knowledgeDir := filepath.Join(zcode, "knowledge")

	// ① 执行 --yes。
	rep, err := Cutover(cutoverOpts(home, dataDir, exe, true))
	if err != nil {
		t.Fatalf("cutover --yes: %v", err)
	}
	if rep.DryRun || rep.Idempotent || rep.Timestamp != fixedCutoverTS {
		t.Fatalf("报告状态不符: %+v", rep)
	}
	mustInFakeHome(t, rep.Snapshot, home)
	mustInFakeHome(t, rep.ZipPath, home)
	mustInFakeHome(t, rep.ArchiveDir, home)

	// 快照存在且字节=原文件。
	snap, err := os.ReadFile(rep.Snapshot)
	if err != nil {
		t.Fatalf("快照未生成: %v", err)
	}
	if !bytes.Equal(snap, orig) {
		t.Fatal("快照应与原 AGENTS.md 逐字节相等")
	}

	// zip 存在且 md5 匹配；条目保留顶层目录名且数量与源一致。
	zipBytes, err := os.ReadFile(rep.ZipPath)
	if err != nil {
		t.Fatalf("zip 未生成: %v", err)
	}
	sum := md5.Sum(zipBytes)
	wantMD5 := hex.EncodeToString(sum[:]) + "\n"
	gotMD5, err := os.ReadFile(rep.MD5Path)
	if err != nil {
		t.Fatalf("md5 清单未生成: %v", err)
	}
	if string(gotMD5) != wantMD5 {
		t.Fatalf("md5 清单不符: got %q want %q", gotMD5, wantMD5)
	}
	zr, err := zip.OpenReader(rep.ZipPath)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	zr.Close()
	wantCount := countFiles(t, "../../testdata/lessons") + countFiles(t, "../../testdata/knowledge")
	if len(names) != wantCount {
		t.Fatalf("zip 条目数=%d（期望源文件数 %d）", len(names), wantCount)
	}
	for _, must := range []string{"lessons/counts.json", "lessons/lessons.py", "knowledge/INDEX.md"} {
		if !names[must] {
			t.Fatalf("zip 缺条目 %s（顶层目录名应保留）", must)
		}
	}

	// AGENTS.md：两节被替换为新节，行尾仍纯 CRLF，其余行字节不变。
	// 新节「项目根」= exe 所在目录（运行时注入，正斜杠），非硬编码盘符路径。
	got := readAgents(t, home)
	lines := fakeAgentsLines()
	projRoot := filepath.ToSlash(filepath.Dir(exe))
	wantLines := append(append([]string{}, lines[:17]...), cutoverSectionLines(projRoot)...)
	wantLines = append(wantLines, "")
	wantLines = append(wantLines, lines[30:]...)
	want := crlfJoin(wantLines)
	if !bytes.Equal(got, want) {
		t.Fatalf("AGENTS.md 改写不符（期望仅 L18-L30 区间替换为新节+CRLF）：\n got %dB\nwant %dB", len(got), len(want))
	}
	if !bytes.Contains(got, []byte("项目根 "+projRoot+"）")) {
		t.Fatalf("新节应含运行时项目根 %q", projRoot)
	}
	if bytes.Contains(got, []byte("C:/Users/user/zb")) {
		t.Fatal("新节不得含硬编码盘符路径 C:/Users/user/zb（两机共用 AGENTS.md，Mac 端失真）")
	}
	if c := bytes.Count(got, []byte("\r\n")); c != bytes.Count(got, []byte("\n")) {
		t.Fatalf("改写后行尾应纯 CRLF：CRLF=%d LF=%d", c, bytes.Count(got, []byte("\n")))
	}

	// 旧目录已归档（mv 非 rm）。
	for _, d := range []string{lessonsDir, knowledgeDir} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Fatalf("旧目录 %s 应已移走", d)
		}
	}
	archL := filepath.Join(rep.ArchiveDir, "lessons")
	archK := filepath.Join(rep.ArchiveDir, "knowledge")
	if n := countFiles(t, archL); n != countFiles(t, "../../testdata/lessons") {
		t.Fatalf("归档 lessons 文件数=%d", n)
	}
	if n := countFiles(t, archK); n != countFiles(t, "../../testdata/knowledge") {
		t.Fatalf("归档 knowledge 文件数=%d", n)
	}

	// 标记文件=时间戳（rollback 依赖）。
	markRaw, err := os.ReadFile(cutoverLastPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(markRaw)) != fixedCutoverTS {
		t.Fatalf("cutover 标记=%q（期望 %q）", markRaw, fixedCutoverTS)
	}

	// ② 幂等重跑：exit 0 且不新增快照。
	rep2, err := Cutover(cutoverOpts(home, dataDir, exe, true))
	if err != nil || !rep2.Idempotent {
		t.Fatalf("已 cutover 状态重跑应幂等成功: %+v err=%v", rep2, err)
	}
	snaps, _ := filepath.Glob(filepath.Join(zcode, "AGENTS.md.pre-zkb-*"))
	if len(snaps) != 1 {
		t.Fatalf("幂等重跑不应新增快照（现 %d 个）", len(snaps))
	}

	// ③ rollback：AGENTS.md 字节=快照=原始；目录归位；标记删除。
	rb, err := Rollback(home)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if len(rb.Restored) != 2 || rb.Timestamp != fixedCutoverTS {
		t.Fatalf("rollback 报告不符: %+v", rb)
	}
	if got := readAgents(t, home); !bytes.Equal(got, orig) {
		t.Fatal("rollback 后 AGENTS.md 应回滚为原始字节")
	}
	if n := countFiles(t, lessonsDir); n != countFiles(t, "../../testdata/lessons") {
		t.Fatalf("归位 lessons 文件数=%d", n)
	}
	if _, err := os.Stat(filepath.Join(knowledgeDir, "INDEX.md")); err != nil {
		t.Fatalf("归位 knowledge 缺 INDEX.md: %v", err)
	}
	if _, err := os.Stat(cutoverLastPath(home)); !os.IsNotExist(err) {
		t.Fatal("rollback 后 cutover 标记应删除")
	}
	if _, err := os.Stat(archL); !os.IsNotExist(err) {
		t.Fatal("rollback 后归档 lessons 应已移回")
	}
	// 回滚后再 cutover 又可全链执行（可逆闭环）。
	rep3, err := Cutover(cutoverOpts(home, dataDir, exe, true))
	if err != nil || rep3.Idempotent {
		t.Fatalf("rollback 后应可再次 cutover: %+v err=%v", rep3, err)
	}
	for _, l := range rep.Lines() {
		t.Log(l)
	}
}

func TestCutoverPrefailEmptyStore(t *testing.T) {
	// 假 home 完整 + install 态，但库目录为空（未 import）→ 预检拒绝且零改动。
	home, _, exe, orig := cutoverFixture(t)
	emptyData := filepath.Join(t.TempDir(), "emptydata")

	_, err := Cutover(cutoverOpts(home, emptyData, exe, true))
	if err == nil || !strings.Contains(err.Error(), "预检") {
		t.Fatalf("空库应预检拒绝，得 err=%v", err)
	}
	if got := readAgents(t, home); !bytes.Equal(got, orig) {
		t.Fatal("预检失败不应改动 AGENTS.md")
	}
	if _, serr := os.Stat(filepath.Join(home, ".zcode", "lessons")); serr != nil {
		t.Fatal("预检失败旧 lessons 目录应仍在")
	}
	if _, serr := os.Stat(cutoverSnapshotPath(home, fixedCutoverTS)); !os.IsNotExist(serr) {
		t.Fatal("预检失败不应产生快照")
	}
}

func TestCutoverPrefailNotInstalled(t *testing.T) {
	// 库完整但未 install（config.json 指向别的 exe）→ 预检拒绝且零改动。
	home, dataDir, _, orig := cutoverFixture(t)
	otherExe := filepath.Join(t.TempDir(), "other.exe")
	if _, err := Install(home, otherExe, dataDir); err != nil {
		t.Fatal(err)
	}

	_, err := Cutover(cutoverOpts(home, dataDir, otherExe+"-ghost", true))
	if err == nil || !strings.Contains(err.Error(), "预检") {
		t.Fatalf("未 install 应预检拒绝，得 err=%v", err)
	}
	if got := readAgents(t, home); !bytes.Equal(got, orig) {
		t.Fatal("预检失败不应改动 AGENTS.md")
	}
	if _, serr := os.Stat(cutoverZipPath(home, fixedCutoverTS)); !os.IsNotExist(serr) {
		t.Fatal("预检失败不应产生 zip")
	}
}

func TestRollbackNoMark(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome")
	if _, err := Rollback(home); err == nil || !strings.Contains(err.Error(), "cutover 记录") {
		t.Fatalf("无标记应报『未找到 cutover 记录』，得 %v", err)
	}
}

// rewriteAgentsMD 的结构 fail-closed：两节之间夹其他一级节 → 拒绝。
func TestRewriteAgentsRejectsDriftedStructure(t *testing.T) {
	lines := fakeAgentsLines()
	drifted := append([]string{}, lines...)
	drifted = append(drifted[:23], append([]string{"# 插入的陌生节"}, drifted[23:]...)...)
	_, err := rewriteAgentsMD(crlfJoin(drifted), "/fake/zb")
	if err == nil || !strings.Contains(err.Error(), "结构漂移") {
		t.Fatalf("夹节应拒绝改写，得 %v", err)
	}
	// 旧节标题缺失（截去两节，从验证节起）→ 拒绝。
	_, err = rewriteAgentsMD(crlfJoin(lines[30:]), "/fake/zb")
	if err == nil || !strings.Contains(err.Error(), "未定位到旧节") {
		t.Fatalf("缺旧节应拒绝，得 %v", err)
	}
}

// zip 往返内容抽查：条目字节与源文件一致（备份可还原性）。
func TestCutoverZipContentRoundtrip(t *testing.T) {
	home, dataDir, exe, _ := cutoverFixture(t)
	rep, err := Cutover(cutoverOpts(home, dataDir, exe, true))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(rep.ZipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != "lessons/counts.json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		inZip, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		src, err := os.ReadFile(filepath.Join(home, ".zcode", "archive-pre-zkb", fixedCutoverTS, "lessons", "counts.json"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(inZip, src) {
			t.Fatal("zip 内 counts.json 与源文件字节不符")
		}
		return
	}
	t.Fatal("zip 缺 lessons/counts.json")
}

// TestRollbackIdempotent（P2-3）：rollback 已把目录移回、但删标记前中断（标记
// 残留）→ 再跑 rollback 必须成功：目标在位且归档已空视为已归位，不报
// 「归档缺目录」；两目录都记入 Restored，标记最终删除。
func TestRollbackIdempotent(t *testing.T) {
	home, dataDir, exe, orig := cutoverFixture(t)
	if _, err := Cutover(cutoverOpts(home, dataDir, exe, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(home); err != nil {
		t.Fatalf("首次 rollback: %v", err)
	}
	// 模拟中断：标记文件恢复（目录已在原位，归档时戳目录已被清理）。
	if err := os.WriteFile(cutoverLastPath(home), []byte(fixedCutoverTS+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rb, err := Rollback(home)
	if err != nil {
		t.Fatalf("目录已归位时重跑 rollback 应幂等成功，得 %v", err)
	}
	if len(rb.Restored) != 2 {
		t.Fatalf("幂等 rollback 应报告两目录就位: %+v", rb)
	}
	if got := readAgents(t, home); !bytes.Equal(got, orig) {
		t.Fatal("幂等 rollback 后 AGENTS.md 应仍为原始字节")
	}
	if _, err := os.Stat(filepath.Join(home, ".zcode", "lessons", "counts.json")); err != nil {
		t.Fatalf("lessons 目录应在原位: %v", err)
	}
	if _, err := os.Stat(cutoverLastPath(home)); !os.IsNotExist(err) {
		t.Fatal("幂等 rollback 后标记应删除")
	}

	// 归档与原位都缺 → 仍 fail-closed 报错（真丢目录不能静默成功）。
	if err := os.WriteFile(cutoverLastPath(home), []byte(fixedCutoverTS+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".zcode", "knowledge")); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(home); err == nil || !strings.Contains(err.Error(), "均无目录") {
		t.Fatalf("两边都缺应报错，得 %v", err)
	}
}

// TestCutoverSectionNoProfileTagLiteral：新节文案不得含合法形态的
// `<!-- zb-profile: ... -->` 字面量——否则写入 ~/.zcode/AGENTS.md 后，hook
// 的 profile 检测在 .zcode 内 workspace 向上扫描时会命中该"示例标签"
// （自污染，2026-09-11 实证）。说明改用纯文字描述 zb-profile 注释标签。
func TestCutoverSectionNoProfileTagLiteral(t *testing.T) {
	for _, line := range cutoverSectionLines("C:/repo") {
		if strings.Contains(line, "<!-- zb-profile:") {
			t.Fatalf("新节文案不得含合法 zb-profile 标签字面量: %s", line)
		}
	}
	joined := strings.Join(cutoverSectionLines("C:/repo"), "\n")
	if !strings.Contains(joined, "zb-profile") {
		t.Fatal("新节应仍以文字形式说明 zb-profile 注释标签")
	}
}
