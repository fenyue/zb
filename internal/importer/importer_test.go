package importer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/parser"
	"zb/internal/store"
)

func openStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// fixedToday 锚定日期规范化基线（testdata 数据均不晚于该日）。
var fixedToday = time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)

// TestImportAndVerifyFullChain 全量导入真实样本拷贝（testdata/）→ 五项对账全过。
func TestImportAndVerifyFullChain(t *testing.T) {
	s := openStore(t, t.TempDir())

	lstats, err := ImportLessons(s, "../../testdata/lessons", fixedToday)
	if err != nil {
		t.Fatalf("ImportLessons: %v", err)
	}
	if lstats.Adds != 66 {
		t.Errorf("lessons 新增=%d 期望 66（updates=%d noops=%d）", lstats.Adds, lstats.Updates, lstats.Noops)
	}
	kstats, err := ImportKnowledge(s, "../../testdata/knowledge")
	if err != nil {
		t.Fatalf("ImportKnowledge: %v", err)
	}
	if kstats.Adds != 5 {
		t.Errorf("knowledge 新增=%d 期望 5（testdata 基线）", kstats.Adds)
	}

	// 幂等：重导入全 noop（fail-closed 对账之下不应产生任何变更）。
	l2, err := ImportLessons(s, "../../testdata/lessons", fixedToday)
	if err != nil {
		t.Fatalf("重导入 lessons: %v", err)
	}
	if l2.Adds != 0 || l2.Updates != 0 || l2.Noops != 66 {
		t.Errorf("重导入非幂等: %+v", l2)
	}

	result, err := Verify(s, "../../testdata/lessons", "../../testdata/knowledge")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for _, line := range result.Lines {
		t.Log(line)
	}
}

func TestImportLessonsFailClosedCounts(t *testing.T) {
	base := "../../testdata/lessons"

	t.Run("counts少一个键", func(t *testing.T) {
		dir := copyToTemp(t, base)
		tamperCounts(t, dir, func(c map[string]map[string]int64) {
			delete(c["experiment"], "153") // 153 确认存在于 experiment.md（4 字段真实样本）
		})
		s := openStore(t, t.TempDir())
		_, err := ImportLessons(s, dir, fixedToday)
		if err == nil || !strings.Contains(err.Error(), "对账失败") {
			t.Errorf("counts 缺键应 fail-closed 报对账失败: %v", err)
		}
	})
	t.Run("md少一个条目", func(t *testing.T) {
		dir := copyToTemp(t, base)
		tamperCounts(t, dir, func(c map[string]map[string]int64) {
			c["cpp"]["9999"] = 1 // counts 有而 md 无
		})
		s := openStore(t, t.TempDir())
		if _, err := ImportLessons(s, dir, fixedToday); err == nil {
			t.Error("counts 多键应 fail-closed 失败")
		}
	})
	t.Run("分片整体缺失", func(t *testing.T) {
		dir := copyToTemp(t, base)
		if err := os.Remove(filepath.Join(dir, "windows.md")); err != nil {
			t.Fatal(err)
		}
		s := openStore(t, t.TempDir())
		if _, err := ImportLessons(s, dir, fixedToday); err == nil {
			t.Error("counts 有而 md 无（整分片）应失败")
		}
	})
}

// TestImportLessonsNoPartialWrite 对账失败必须发生在任何写入之前（零污染）。
func TestImportLessonsNoPartialWrite(t *testing.T) {
	dir := copyToTemp(t, "../../testdata/lessons")
	tamperCounts(t, dir, func(c map[string]map[string]int64) {
		delete(c["general"], "19/20")
	})
	dataDir := t.TempDir()
	s := openStore(t, dataDir)
	if _, err := ImportLessons(s, dir, fixedToday); err == nil {
		t.Fatal("应失败")
	}
	counts, err := s.CountEntries()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(counts[store.KindLesson]); n != 0 {
		t.Errorf("fail-closed 后库被污染: %d 个分片已写入", n)
	}
	events, _ := s.ReadEvents()
	if len(events) != 0 {
		t.Errorf("fail-closed 后 changelog 被污染: %d 条事件", len(events))
	}
}

func TestImportKnowledgeSkipsIndexAndTemplate(t *testing.T) {
	s := openStore(t, t.TempDir())
	stats, err := ImportKnowledge(s, "../../testdata/knowledge")
	if err != nil {
		t.Fatal(err)
	}
	if stats.Adds != 5 {
		t.Fatalf("knowledge 导入=%d 期望 5（INDEX/_TEMPLATE 应跳过）", stats.Adds)
	}
	entries, err := s.ListEntries(store.KindKnowledge)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Ref == "INDEX" || e.Ref == "_TEMPLATE" {
			t.Errorf("索引/模板被误导入: %s", e.Ref)
		}
		if e.Shard == "" || e.Shard == "未分类" {
			t.Errorf("条目 %s 域=%q（INDEX 映射失效？）", e.Ref, e.Shard)
		}
	}
}

// TestVerifyDynamicBaseline（P1-1）：源演化（experiment +1 → 67 条）后带源 verify
// 仍 PASS（冻结计数基线会假 FAIL）；无源走下限校验亦 PASS；库与源不一致
// 时带源 verify 仍 fail-closed。
func TestVerifyDynamicBaseline(t *testing.T) {
	dir := copyToTemp(t, "../../testdata/lessons")
	f, err := os.OpenFile(filepath.Join(dir, "experiment.md"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n9999 | 09-10 | 新增条目 | 根因 | 正确模式\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	tamperCounts(t, dir, func(c map[string]map[string]int64) { c["experiment"]["9999"] = 1 })

	s := openStore(t, t.TempDir())
	lstats, err := ImportLessons(s, dir, fixedToday)
	if err != nil {
		t.Fatalf("ImportLessons: %v", err)
	}
	if lstats.Adds != 67 {
		t.Fatalf("lessons 新增=%d 期望 67", lstats.Adds)
	}
	if _, err := ImportKnowledge(s, "../../testdata/knowledge"); err != nil {
		t.Fatal(err)
	}

	// 带源：动态对账 PASS（experiment=11）。
	res, err := Verify(s, dir, "../../testdata/knowledge")
	if err != nil {
		t.Fatalf("源演化后带源 verify 应 PASS: %v", err)
	}
	if len(res.Lines) == 0 || !strings.Contains(res.Lines[0], "experiment=11") || !strings.Contains(res.Lines[0], "精确对账") {
		t.Fatalf("① 文案应体现动态对账与 experiment=11: %v", res.Lines)
	}
	// 无源：下限校验 PASS，文案标注。
	res, err = Verify(s, "", "")
	if err != nil {
		t.Fatalf("无源 verify 应走下限校验 PASS: %v", err)
	}
	if !strings.Contains(res.Lines[0], "下限校验") {
		t.Fatalf("无源 ① 文案应注明下限校验: %q", res.Lines[0])
	}
	// 库（67）与旧源（66）不一致：带源仍 fail-closed。
	if _, err := Verify(s, "../../testdata/lessons", ""); err == nil || !strings.Contains(err.Error(), "FAIL ①") {
		t.Fatalf("库与源不一致应 FAIL ①，得 %v", err)
	}

	// 下限：库低于基线（仅 knowledge）→ 无源 verify FAIL。
	small := openStore(t, t.TempDir())
	if _, err := ImportKnowledge(small, "../../testdata/knowledge"); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(small, "", ""); err == nil || !strings.Contains(err.Error(), "下限校验") {
		t.Fatalf("lessons=0 应 FAIL 下限校验，得 %v", err)
	}
}

// copyToTemp 把源目录整体拷进临时目录（红线：绝不写 ~/.zcode 原目录）。
func copyToTemp(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func tamperCounts(t *testing.T, dir string, mutate func(map[string]map[string]int64)) {
	t.Helper()
	path := filepath.Join(dir, "counts.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var counts map[string]map[string]int64
	if err := json.Unmarshal(raw, &counts); err != nil {
		t.Fatal(err)
	}
	mutate(counts)
	out, err := json.Marshal(counts)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyAfterRemove（A 节）：delete 事件后无源 verify 的 ③ changelog
// 口径通过（final map 感知 delete）；带源精确对账必失配且差异输出附
// 「zb remove 后带源不适用」提示。
func TestVerifyAfterRemove(t *testing.T) {
	t.Run("无源③changelog口径通过", func(t *testing.T) {
		s := openStore(t, t.TempDir())
		if _, err := ImportLessons(s, "../../testdata/lessons", fixedToday); err != nil {
			t.Fatal(err)
		}
		if _, err := ImportKnowledge(s, "../../testdata/knowledge"); err != nil {
			t.Fatal(err)
		}
		// +1 条再删它：lessons 回到 66（≥基线），changelog 含 add+delete。
		if _, _, err := s.PutEntry(store.Payload{
			Kind: store.KindLesson, Shard: "cpp", Ref: "99990", Tags: "cpp",
			Title: "临时条目", DateRaw: "09-20", DateNorm: "2026-09-20",
			HitCount: 1, Body: "99990 | 09-20 | 临时 | 根因 | 修复",
		}); err != nil {
			t.Fatal(err)
		}
		var victim int64
		for _, e := range mustList(t, s, store.KindLesson) {
			if e.Ref == "99990" {
				victim = e.ID
			}
		}
		if victim == 0 {
			t.Fatal("临时条目未找到")
		}
		if _, err := s.RemoveEntry(victim); err != nil {
			t.Fatal(err)
		}
		res, err := Verify(s, "", "")
		if err != nil {
			t.Fatalf("delete 后无源 verify 应 PASS（changelog 口径）: %v", err)
		}
		found := false
		for _, line := range res.Lines {
			if strings.Contains(line, "③") && strings.Contains(line, "changelog 末态↔DB 一致") {
				found = true
			}
		}
		if !found {
			t.Fatalf("③ 应按 changelog 口径 PASS: %v", res.Lines)
		}
	})
	t.Run("带源失配附提示", func(t *testing.T) {
		s := openStore(t, t.TempDir())
		if _, err := ImportLessons(s, "../../testdata/lessons", fixedToday); err != nil {
			t.Fatal(err)
		}
		if _, err := ImportKnowledge(s, "../../testdata/knowledge"); err != nil {
			t.Fatal(err)
		}
		// 删一条源内条目（避开 ④ FTS 探针依赖的 MSYS 条目：选 general 首条）。
		victims := mustList(t, s, store.KindLesson)
		var victim = victims[0]
		if victim.Shard == "cpp" && strings.Contains(victim.Title, "MSYS") {
			victim = victims[1]
		}
		if _, err := s.RemoveEntry(victim.ID); err != nil {
			t.Fatal(err)
		}
		_, err := Verify(s, "../../testdata/lessons", "../../testdata/knowledge")
		if err == nil || !strings.Contains(err.Error(), "FAIL ①") {
			t.Fatalf("删源内条目后带源 verify 应 FAIL ①，得 %v", err)
		}
		if !strings.Contains(err.Error(), "zb remove") ||
			!strings.Contains(err.Error(), "以 changelog 口径为准") {
			t.Fatalf("FAIL 输出应附 remove 口径提示，得: %v", err)
		}
	})
}

// TestImportResolvesDuplicateRefByContentHash（T2）：库里已有多条同
// (kind,shard,ref) 的条目（schema v2 允许的撞号共存）时，导入按
// content_hash 二次匹配：无命中 → 新增并保持该 ref（不覆盖任何既有条目、
// 不报冲突）；重导入 → 恰好命中源侧那条走 noop，三条共存不变。
func TestImportResolvesDuplicateRefByContentHash(t *testing.T) {
	s := openStore(t, t.TempDir())
	localBodies := []string{"153 | 08-01 | 本地甲 | r | f", "153 | 08-02 | 本地乙 | r | f"}
	localIDs := make([]string, 0, len(localBodies))
	for _, body := range localBodies {
		id, err := s.AddEntry(store.Payload{
			Kind: store.KindLesson, Shard: "experiment", Ref: "153",
			Title: "本地撞号", DateRaw: "08-01", DateNorm: "2026-08-01", Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		localIDs = append(localIDs, id)
	}
	st, err := ImportLessons(s, "../../testdata/lessons", fixedToday)
	if err != nil {
		t.Fatalf("撞号库导入不应失败: %v", err)
	}
	if st.Adds != 66 {
		t.Fatalf("源 66 条应全部新增（ref 153 无正文命中 → 允许重复号），得 %+v", st)
	}
	same := 0
	for _, e := range mustList(t, s, store.KindLesson) {
		if e.Shard == "experiment" && e.Ref == "153" {
			same++
		}
	}
	if same != 3 {
		t.Fatalf("experiment#153 应三条共存（两条本地 + 源），得 %d", same)
	}
	// 本地两条未被覆盖（entry_id 与正文原样）。
	for i, id := range localIDs {
		if body, ok, err := s.GetBody(id); err != nil || !ok || body != localBodies[i] {
			t.Fatalf("本地第 %d 条正文应原样: ok=%v err=%v", i, ok, err)
		}
	}
	// 重导入：content_hash 恰好命中源侧那条 → 全 noop，零新增零覆盖。
	st2, err := ImportLessons(s, "../../testdata/lessons", fixedToday)
	if err != nil {
		t.Fatalf("重复导入: %v", err)
	}
	if st2.Adds != 0 || st2.Updates != 0 || st2.Noops != 66 {
		t.Fatalf("重复导入应全 noop: %+v", st2)
	}
	after := 0
	for _, e := range mustList(t, s, store.KindLesson) {
		if e.Shard == "experiment" && e.Ref == "153" {
			after++
		}
	}
	if after != 3 {
		t.Fatalf("重复导入后仍应三条共存，得 %d", after)
	}
}

// TestImportDuplicateRefRoundtrip（P0）：含重复 ref 的源目录 md 有两行
// 同号——回导到新库必须保留两条（旧实现第二行按 (kind,ref) 更新第一行，
// 静默丢条目），二次导入幂等（零新增零覆盖）。源目录用静态 fixture 构造
// （exporter 已退役删除，fixture md 与旧导出格式逐字一致）。
func TestImportDuplicateRefRoundtrip(t *testing.T) {
	bodies := []string{
		"147 | 09-01 | 甲机撞号条目 | 根因甲 | 修复甲",
		"147 | 09-02 | 乙机撞号条目 | 根因乙 | 修复乙",
	}
	lessonsDir := filepath.Join(t.TempDir(), "lessons")
	if err := os.MkdirAll(lessonsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("# lessons 片段·general\n")
	b.WriteString("# 通用流程/测试纪律/git/报告/脚本纪律。行格式：编号 | 日期 | 摘要 | Root Cause | 正确模式；计数见 counts.json；top10 注入用 lessons.py top general\n")
	for _, body := range bodies {
		b.WriteString(body)
		b.WriteString("\n")
	}
	if err := os.WriteFile(filepath.Join(lessonsDir, "general.md"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lessonsDir, "counts.json"),
		[]byte(`{"general":{"147":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	dst := openStore(t, t.TempDir())
	if _, err := ImportLessons(dst, lessonsDir, fixedToday); err != nil {
		t.Fatalf("重复号回导不应失败: %v", err)
	}
	got := lessonsByRef(t, dst, "general", "147")
	if len(got) != 2 {
		t.Fatalf("重复号回导后应 2 条共存，得 %d", len(got))
	}
	gotBodies := make(map[string]bool, len(got))
	for _, e := range got {
		body, ok, err := dst.GetBody(e.EntryID)
		if err != nil || !ok {
			t.Fatalf("读正文: ok=%v err=%v", ok, err)
		}
		gotBodies[body] = true
	}
	for _, want := range bodies {
		if !gotBodies[want] {
			t.Fatalf("正文丢失（被同号行覆盖）: %q（实得 %v）", want, gotBodies)
		}
	}

	// 二次导入：幂等——零新增、零覆盖、条目数与正文不变。
	st2, err := ImportLessons(dst, lessonsDir, fixedToday)
	if err != nil {
		t.Fatalf("二次导入: %v", err)
	}
	if st2.Adds != 0 || st2.Updates != 0 || st2.Noops != 2 {
		t.Fatalf("二次导入应全 noop: %+v", st2)
	}
	again := lessonsByRef(t, dst, "general", "147")
	if len(again) != 2 {
		t.Fatalf("二次导入后仍应 2 条，得 %d", len(again))
	}
	for _, e := range again {
		body, ok, err := dst.GetBody(e.EntryID)
		if err != nil || !ok || !gotBodies[body] {
			t.Fatalf("二次导入后正文漂移: ok=%v err=%v body=%q", ok, err, body)
		}
	}
}

// TestVerifyRoundtripDuplicateRef：⑤ 往返按 (ref, body) 多重集比对。重复号且
// 正文不同的库，其源目录必须 PASS ⑤（旧「按 ref 末行胜」映射会误报）；把
// 其中一行正文改掉的负例必须 FAIL ⑤（证明断言真的会触发）。lessons 源=
// testdata 副本追加一条同号不同正文行（撞号库形态；exporter 已退役删除，
// 不再经导出构造源目录）；knowledge 源直接复用 testdata（导入与往返同源）。
func TestVerifyRoundtripDuplicateRef(t *testing.T) {
	lessonsOut := copyToTemp(t, "../../testdata/lessons")
	const dupBody = "1 | 09-02 | 撞号重复条目 | 根因乙 | 修复乙"
	f, err := os.OpenFile(filepath.Join(lessonsOut, "general.md"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n" + dupBody + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// 同 (shard,ref) 多条使 counts 一对一语义失效（③ 对该键降级 warning），
	// 键集合不变即可；hit 值加一保持对非重复键口径无影响。
	tamperCounts(t, lessonsOut, func(c map[string]map[string]int64) { c["general"]["1"]++ })
	kbOut := "../../testdata/knowledge"

	s := openStore(t, t.TempDir())
	if _, err := ImportLessons(s, lessonsOut, fixedToday); err != nil {
		t.Fatal(err)
	}
	if _, err := ImportKnowledge(s, kbOut); err != nil {
		t.Fatal(err)
	}
	res, err := Verify(s, lessonsOut, kbOut)
	if err != nil {
		t.Fatalf("重复号源目录应 PASS ⑤，得 %v", err)
	}
	pass5 := false
	for _, line := range res.Lines {
		if strings.HasPrefix(line, "PASS ⑤") {
			pass5 = true
		}
	}
	if !pass5 {
		t.Fatalf("应出现 PASS ⑤: %v", res.Lines)
	}

	// 负例：只改重复条目行的正文（编号不动，故 ①③ 计数/对账口径不变）。
	general := filepath.Join(lessonsOut, "general.md")
	raw, err := os.ReadFile(general)
	if err != nil {
		t.Fatal(err)
	}
	const orig = "1 | 09-02 | 撞号重复条目 | 根因乙 | 修复乙"
	tampered := strings.Replace(string(raw), orig, "1 | 09-02 | 撞号重复条目 | 根因丙 | 修复丙", 1)
	if tampered == string(raw) {
		t.Fatal("负例构造失败：md 中未找到待替换正文")
	}
	if err := os.WriteFile(general, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(s, lessonsOut, kbOut); err == nil || !strings.Contains(err.Error(), "FAIL ⑤") {
		t.Fatalf("改正文后应 FAIL ⑤，得 %v", err)
	}
}

// TestImportCrossShardSameRef：跨分片同号（cpp#153 与 experiment#153 正文不同）的
// 源目录导入后两条各守其分片——consumedLedger 的过滤口径必须是 kind+ref 全分片
// 并集。若把记账键收窄成含 shard 的三元组，首次导入第二条会看不到第一条已被
// 本批消费，进而按 ref 命中的唯一候选把它改成分片/正文 → 本用例必红。
// 再导入一次：两条各自 noop，分片归属不变（跨分片配对幂等）。
func TestImportCrossShardSameRef(t *testing.T) {
	dir := copyToTemp(t, "../../testdata/lessons")
	f, err := os.OpenFile(filepath.Join(dir, "cpp.md"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	const cppBody = "153 | 09-02 | 跨分片同号条目 | 根因跨 | 修复跨"
	if _, err := f.WriteString("\n" + cppBody + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	tamperCounts(t, dir, func(c map[string]map[string]int64) { c["cpp"]["153"] = 1 })

	// 源侧基线：experiment.md 原有 153 的正文（逐字节比对基准）。
	experimentRaw, err := os.ReadFile(filepath.Join(dir, "experiment.md"))
	if err != nil {
		t.Fatal(err)
	}
	experimentItems, err := parser.ParseLessonsShard("experiment", string(experimentRaw))
	if err != nil {
		t.Fatal(err)
	}
	experimentBody := ""
	for _, it := range experimentItems {
		if it.Ref == "153" {
			experimentBody = it.Body
		}
	}
	if experimentBody == "" || experimentBody == cppBody {
		t.Fatalf("夹具失效：experiment#153 正文=%q（应存在且与 cpp 侧不同）", experimentBody)
	}

	s := openStore(t, t.TempDir())
	if st, err := ImportLessons(s, dir, fixedToday); err != nil {
		t.Fatalf("跨分片同号导入失败: %v", err)
	} else if st.Adds != 67 {
		t.Fatalf("新增=%d 期望 67（testdata 66 + cpp#153）: %+v", st.Adds, st)
	}
	want := map[string]string{"cpp": cppBody, "experiment": experimentBody}
	got := bodiesByShard(t, s, "153")
	if len(got) != 2 {
		t.Fatalf("跨分片同号应 2 条各守其分片，得 %v", got)
	}
	for shard, body := range want {
		if got[shard] != body {
			t.Fatalf("%s#153 归属/正文漂移: got=%q want=%q（全量 %v）", shard, got[shard], body, got)
		}
	}

	// 再导入：两条各自 noop，分片归属不变（跨分片配对幂等）。
	st2, err := ImportLessons(s, dir, fixedToday)
	if err != nil {
		t.Fatalf("二次导入: %v", err)
	}
	if st2.Adds != 0 || st2.Updates != 0 || st2.Noops != 67 {
		t.Fatalf("二次导入应全 noop: %+v", st2)
	}
	again := bodiesByShard(t, s, "153")
	if len(again) != 2 || again["cpp"] != cppBody || again["experiment"] != experimentBody {
		t.Fatalf("二次导入后跨分片同号漂移: %v", again)
	}
}

// bodiesByShard 返回指定 ref 的全部 lesson 条目的 shard → 正文（同分片多条
// 视为夹具失效直接失败）。
func bodiesByShard(t *testing.T, s *store.Store, ref string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, e := range mustList(t, s, store.KindLesson) {
		if e.Ref != ref {
			continue
		}
		body, ok, err := s.GetBody(e.EntryID)
		if err != nil || !ok {
			t.Fatalf("读 %s#%s 正文: ok=%v err=%v", e.Shard, e.Ref, ok, err)
		}
		if _, dup := out[e.Shard]; dup {
			t.Fatalf("分片 %s 出现多条 ref=%s: %v", e.Shard, ref, out)
		}
		out[e.Shard] = body
	}
	return out
}

// lessonsByRef 返回某分片下指定 ref 的全部 lesson 条目（重复号场景）。
func lessonsByRef(t *testing.T, s *store.Store, shard, ref string) []store.Entry {
	t.Helper()
	var out []store.Entry
	for _, e := range mustList(t, s, store.KindLesson) {
		if e.Shard == shard && e.Ref == ref {
			out = append(out, e)
		}
	}
	return out
}

func mustList(t *testing.T, s *store.Store, kind string) []store.Entry {
	t.Helper()
	es, err := s.ListEntries(kind)
	if err != nil {
		t.Fatal(err)
	}
	return es
}
