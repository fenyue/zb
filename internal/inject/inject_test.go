package inject

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// bareRefRe 匹配展示文本中残留的「行首数字编号 + " | "」（多行合并条目的
// 后续行历史上也带编号，T5 要求逐行剥净）。
var bareRefRe = regexp.MustCompile(`(?m)^\d+(?:/\d+)? \| `)

var injectToday = time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)

// seedShard 灌入 n 条条目：ref=i（i=1..n），hit=i，body 固定可辨识；
// dateNorm 由 norms[i] 指定（""=复合/非法日期）。返回 ref→entry_id 映射
// （展示层句柄断言用）。
func seedShard(t *testing.T, s *store.Store, shard string, n int, norms map[string]string) map[string]string {
	t.Helper()
	ids := make(map[string]string, n)
	for i := 1; i <= n; i++ {
		ref := itoa(i)
		var dn string
		if v, ok := norms[ref]; ok {
			dn = v
		}
		op, id, err := s.PutEntry(store.Payload{
			Kind: store.KindLesson, Shard: shard, Ref: ref,
			Title: "摘要" + ref, DateRaw: "08-24", DateNorm: dn,
			HitCount: int64(i), Body: "行" + ref + " 内容",
		})
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %s#%s: op=%s err=%v", shard, ref, op, err)
		}
		ids[ref] = id
	}
	return ids
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

// handleMap 取全表 entry_id→handle（断言期望行用，与渲染同源但独立拼接）。
func handleMap(t *testing.T, s *store.Store) map[string]string {
	t.Helper()
	m, err := s.HandleMap()
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// rendered 生成期望展示行：body 无数字前缀时形态为 "#<handle> <body>"。
func rendered(t *testing.T, handles map[string]string, id, body string) string {
	t.Helper()
	h := handles[id]
	if h == "" {
		t.Fatalf("entry %s 缺 handle（期望表中不可达）", id)
	}
	return "#" + h + " " + body
}

// TestBuildInjectionTopAndFallback：25 条 hit=i（v2 top20 需 >20 条才触发保底）。
// ranked=25..1；top20=25..6；ranked[20:]=5..1 中近 7 天=5(边界)/3/2，4 为复合日期，1 过旧。
func TestBuildInjectionTopAndFallback(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ids := seedShard(t, s, "gen", 25, map[string]string{
		"5": "2026-09-03", // today-7d 边界：>= cutoff 应入选
		"4": "",           // 复合日期：不参与保底
		"3": "2026-09-10", // 今天
		"2": "2026-09-09", // 昨天
		"1": "2026-01-01", // 过旧
	})
	hdls := handleMap(t, s)

	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("预算充裕不应截断")
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")

	if lines[0] != "## lessons·gen（top 20 / 共 25 条）" {
		t.Errorf("头部=%q", lines[0])
	}
	// 保底段前置（2026-11-03 指令减量：预算 8000 下 top 常截断，保底后置会被
	// 整段跳过）：头部行后先出保底段——头部 + 3 条摘要行（ranked[20:]=5..1 取
	// 5,3,2；形态=#句柄 日期|Title 摘要，不注全文）。
	if lines[1] != "## lessons·gen 新增近7天·保底注入 3 条（计数未进top20）" {
		t.Errorf("保底头部=%q", lines[1])
	}
	for i, ref := range []string{"5", "3", "2"} {
		want := "#" + hdls[ids[ref]] + " " + map[string]string{
			"5": "2026-09-03", "3": "2026-09-10", "2": "2026-09-09",
		}[ref] + " | 摘要" + ref
		if lines[2+i] != want {
			t.Errorf("保底[%d]=%q 期望 %q", i, lines[2+i], want)
		}
	}
	// top20 顺序：hit 降序 → 行25..行6；展示行前置短句柄、无裸数字编号。
	for i := 0; i < 20; i++ {
		ref := itoa(25 - i)
		want := rendered(t, hdls, ids[ref], "行"+ref+" 内容")
		if lines[5+i] != want {
			t.Errorf("top[%d]=%q 期望 %q", i, lines[5+i], want)
		}
	}
	if len(lines) != 25 { // 1 头 + 1 保底头 + 3 保底摘要 + 20 top（末尾空行已 TrimRight）
		t.Errorf("总行数=%d: %q", len(lines), lines)
	}
}

// TestBuildInjectionSmallShard 条目 < topN（20）：全部进 top，无保底段。
func TestBuildInjectionSmallShard(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedShard(t, s, "small", 3, map[string]string{"1": "2026-09-10"})
	text, truncated, err := BuildInjection(s, []string{"small"}, nil, 100000, injectToday)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	if !strings.Contains(text, "（top 3 / 共 3 条）") {
		t.Errorf("小分片头部异常: %q", strings.SplitN(text, "\n", 2)[0])
	}
	if strings.Contains(text, "保底注入") {
		t.Error("ranked[topN:] 为空不应有保底段")
	}
}

// TestBuildInjectionTieBreakLastHit：hit_count 平局按 last_hit 近者优先
// （空最末），v4.5 治 bump 闭环空转（此前 bump 只加 hit_count，平局群内
// 次序恒静态）。topN 选取/保底机制不受影响。
func TestBuildInjectionTieBreakLastHit(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// 5 条同 hit_count=5、ref 决定编号首数字（1<2<3<4<5）：无 last_hit 键时
	// 次序恒 1,2,3,4,5；注入 last_hit 后期望 4（09-10）、2（09-08）、
	// 3（09-02）、1（09-01）、5（空串最末）。
	ids := make(map[string]string, 5)
	seed := func(ref, lastHit string) {
		op, id, err := s.PutEntry(store.Payload{
			Kind: store.KindLesson, Shard: "tie", Ref: ref,
			Title: "摘要" + ref, DateRaw: "08-24", HitCount: 5,
			LastHit: lastHit, Body: "行" + ref + " 内容",
		})
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 tie#%s: op=%s err=%v", ref, op, err)
		}
		ids[ref] = id
	}
	seed("1", "2026-09-01")
	seed("2", "2026-09-08")
	seed("3", "2026-09-02")
	seed("4", "2026-09-10")
	seed("5", "") // 从未 bump：恒最末

	text, truncated, err := BuildInjection(s, []string{"tie"}, nil, 100000, injectToday)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	hdls := handleMap(t, s)
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, ref := range []string{"4", "2", "3", "1", "5"} {
		want := rendered(t, hdls, ids[ref], "行"+ref+" 内容")
		if lines[1+i] != want {
			t.Errorf("top[%d]=%q 期望 %q（last_hit 近者优先，空最末）", i, lines[1+i], want)
		}
	}
	if !strings.Contains(text, "（top 5 / 共 5 条）") {
		t.Errorf("头部异常: %q", lines[0])
	}
}

// TestBuildInjectionBudget：预算恰好容纳 头部+top 前 3 条 → 第 4 条触发截断。
func TestBuildInjectionBudget(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ids := seedShard(t, s, "gen", 15, nil)
	hdls := handleMap(t, s)

	// topN 被条数截到 15（v2 top20 > 条数）：头部随 min(20,len)。
	header := "## lessons·gen（top 15 / 共 15 条）"
	budget := len(header) + 1
	var wantLines []string
	for i := 0; i < 3; i++ {
		ref := itoa(15 - i)
		line := rendered(t, hdls, ids[ref], "行"+ref+" 内容")
		wantLines = append(wantLines, line)
		budget += len(line) + 1
	}
	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, budget, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Fatal("应触发截断")
	}
	if !strings.Contains(text, TruncationNote(budget)) {
		t.Error("缺截断提示行")
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	// 过滤出条目行（"#handle …"；排除 "##" 分片头）：应只有 行15/行14/行13。
	var entryLines []string
	for _, l := range lines {
		if strings.HasPrefix(l, "#") && !strings.HasPrefix(l, "## ") {
			entryLines = append(entryLines, l)
		}
	}
	if len(entryLines) != 3 {
		t.Errorf("截断后条目行=%d 期望 3: %v", len(entryLines), entryLines)
	} else {
		for i, want := range wantLines {
			if entryLines[i] != want {
				t.Errorf("条目行[%d]=%q 期望 %q", i, entryLines[i], want)
			}
		}
	}
	// 预算硬保证：截断提示行之外的字节数（含末尾换行）<= budget。
	trim := strings.TrimSuffix(strings.TrimRight(text, "\n"), TruncationNote(budget))
	if len(trim) > budget {
		t.Errorf("预算越界: 正文 %d 字节 > 预算 %d", len(trim), budget)
	}
}

func TestBuildInjectionUnknownShard(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// 2026-11-11 韧性化（原 P2-6 硬错误改跳过）：未知分片名（零条目+白名单
	// 外）stderr 警告并跳过，显式 shards 全未知才回退 general；不报错。
	seedShard(t, s, "general", 2, nil)
	text, _, err := BuildInjection(s, []string{"no-such-shard"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatalf("全部未知分片应回退 general 不报错，得 %v", err)
	}
	if !strings.Contains(text, "## lessons·general") {
		t.Errorf("全部未知应回退 general 注入:\n%s", text)
	}
	// 混入未知名的显式 profile：未知名跳过不炸、已知分片照常注入。
	text, _, err = BuildInjection(s, []string{"no-such-shard", "general"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatalf("未知分片应跳过不炸，得 %v", err)
	}
	if strings.Contains(text, "no-such-shard") || !strings.Contains(text, "## lessons·general") {
		t.Errorf("未知分片应跳过、general 照常注入:\n%s", text)
	}
}

// TestBuildInjectionZeroEntries：白名单内分片零条目（空库新机）静默跳过不
// 报错，其余分片照常注入；全空库输出空串（合法结构由 cmd 层同构 JSON 兜底）。
func TestBuildInjectionZeroEntries(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedShard(t, s, "toolchain", 2, nil) // general 零条目
	text, truncated, err := BuildInjection(s, []string{"general", "toolchain"}, nil, 100000, injectToday)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v（零条目分片应静默跳过）", err, truncated)
	}
	if strings.Contains(text, "## lessons·general") {
		t.Errorf("零条目分片不应有分片头:\n%s", text)
	}
	if !strings.Contains(text, "## lessons·toolchain") {
		t.Errorf("非空分片应照常注入:\n%s", text)
	}
	empty, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if text, _, err = BuildInjection(empty, []string{"general"}, nil, DefaultBudget, injectToday); err != nil || text != "" {
		t.Fatalf("全空库应输出空串不报错: err=%v text=%q", err, text)
	}
}

// TestBuildInjectionShardFairness（修复 2）：general 长正文单分片足以吃满
// 预算时，分片间轮转 + 单分片 70% 保护帽保证 profile 分片（toolchain）不被
// 饿死；轮转与输出顺序=profile 声明在前、general 恒最后；总字节 ≤ 预算。
func TestBuildInjectionShardFairness(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// general：12 条 ~1.2KB 长正文（总量远超预算，单分片必吃满）。ref 用 g
	// 前缀：PutEntry 无 EntryID 时按 (kind,ref) 跨分片定位，纯数字会与
	// toolchain 的 1..3 相撞变 update。
	long := strings.Repeat("甲", 380)
	for i := 1; i <= 12; i++ {
		if _, _, err := s.PutEntry(store.Payload{Kind: store.KindLesson, Shard: "general",
			Ref: "g" + itoa(i), Title: "g" + itoa(i), HitCount: int64(i), Body: long}); err != nil {
			t.Fatal(err)
		}
	}
	seedShard(t, s, "toolchain", 3, nil)

	text, truncated, err := BuildInjection(s, []string{"general", "toolchain"}, nil, DefaultBudget, injectToday)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if !truncated {
		t.Fatal("有内容未注完应置 truncated")
	}
	// 段序：toolchain 块在 general 块之前（profile 分片在前、general 恒最后）。
	ti := strings.Index(text, "## lessons·toolchain")
	gi := strings.Index(text, "## lessons·general")
	if ti < 0 || gi < 0 || ti > gi {
		t.Fatalf("分片段序不符（toolchain 应在前）:\n%s", text)
	}
	// toolchain 条目不被饿死：3 条全注入。
	for _, m := range []string{"行1 内容", "行2 内容", "行3 内容"} {
		if !strings.Contains(text, m) {
			t.Fatalf("toolchain 条目 %q 被饿死:\n%s", m, text)
		}
	}
	// 保护帽（无 kb：lessons 可用=8000，帽=70%=5600）：general 段 ≤ 5600 字节；
	// 总字节（去截断提示）≤ 预算。
	body := strings.TrimSuffix(strings.TrimRight(text, "\n"), TruncationNote(DefaultBudget))
	if g := len(body) - gi; g > 5600 {
		t.Fatalf("general 段 %d 字节超保护帽 5600", g)
	}
	if len(body) > DefaultBudget {
		t.Fatalf("总字节 %d 超预算 %d", len(body), DefaultBudget)
	}
}

func TestDetectProfile(t *testing.T) {
	// 目录树：root/AGENTS.md 无标签；root/proj/AGENTS.md 有标签 → 最近者胜。
	root := t.TempDir()
	proj := root + "/proj"
	sub := proj + "/sub"
	for _, d := range []string{proj, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(root+"/AGENTS.md", []byte("# 根\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proj+"/AGENTS.md", []byte("# 项目\n<!-- zb-profile: cpp   general -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := DetectProfile(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "cpp" || got[1] != "general" {
		t.Errorf("profile=%v（空白容错/顺序保持失败）", got)
	}

	// 无任何标签 → general。
	empty := t.TempDir()
	got, err = DetectProfile(empty)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "general" {
		t.Errorf("缺省 profile=%v 期望 [general]", got)
	}
}

// TestDetectProfileSkipsUserAgents：用户级 <home>/.zcode/AGENTS.md 里的合法
// 标签是文档示例（cutover 写入的说明文案），不得被当真命中——检测须跳过它
// 继续向上；无更上层命中则 general，项目级标签仍正常生效。
func TestDetectProfileSkipsUserAgents(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".zcode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".zcode", "AGENTS.md"),
		[]byte("# 全局\n- 说明文案含示例标签 <!-- zb-profile: cpp windows -->，仅文档示例。\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ① dir 在 <home>/.zcode/... 下（真实场景：ZCode workspace 位于 .zcode 内，
	// 向上遍历必经用户级文件）：跳过用户文件后无更上层命中 → general。
	//（home 之上是测试临时区，不放 AGENTS.md。）
	proj := filepath.Join(home, ".zcode", "workspace", "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := DetectProfile(proj)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "general" {
		t.Fatalf("用户级标签应被跳过：profile=%v 期望 [general]", got)
	}

	// ② 项目级 AGENTS.md 仍最近者胜（不受跳过逻辑影响）。
	if err := os.WriteFile(filepath.Join(proj, "AGENTS.md"),
		[]byte("# 项目\n<!-- zb-profile: experiment -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = DetectProfile(filepath.Join(proj, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "experiment" {
		t.Fatalf("项目级标签应生效：profile=%v 期望 [experiment]", got)
	}
}

func TestParseExplicitProfile(t *testing.T) {
	got := ParseExplicitProfile(" a , b ,a, ")
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("显式 profile=%v（应去空白去重）", got)
	}
	if ParseExplicitProfile(" , ") != nil {
		t.Error("全空白应为空切片（触发检测路径）")
	}
}

// --- 项目标签双注入 v2（2026-09-13）---

// TestEligibleFilterByProjectTags：entry.tags 空=通用恒入选；非空与项目
// 标签集无交集则整分片排除（静默跳过非报错）。
func TestEligibleFilterByProjectTags(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mk := func(shard, ref, tags string) {
		t.Helper()
		if _, _, err := s.PutEntry(store.Payload{Kind: store.KindLesson, Shard: shard,
			Ref: ref, Title: "t" + ref, Body: "行" + ref + " 内容", Tags: tags}); err != nil {
			t.Fatal(err)
		}
	}
	mk("mix", "1", "")           // 通用
	mk("mix", "2", "cpp")        // 命中
	mk("mix", "3", "experiment") // 不命中

	// 命中：通用+cpp 入选。
	text, _, err := BuildInjection(s, []string{"mix"}, []string{"cpp", "windows"}, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "行1 内容") || !strings.Contains(text, "行2 内容") {
		t.Fatalf("通用+命中条目应入选:\n%s", text)
	}
	if strings.Contains(text, "行3 内容") {
		t.Fatalf("experiment 条目应被排除:\n%s", text)
	}
	if !strings.Contains(text, "（top 2 / 共 2 条）") {
		t.Fatalf("eligible 计数应为 2:\n%s", text)
	}

	// 无命中作用域（golang）：仅剩通用条目（空 tags 恒入选），命中映射分片
	// 条目全部排除；全排除时（假想）静默跳过。
	text, _, err = BuildInjection(s, []string{"mix"}, []string{"golang"}, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "行1 内容") {
		t.Fatalf("通用条目应恒入选:\n%s", text)
	}
	if strings.Contains(text, "行2 内容") || strings.Contains(text, "行3 内容") {
		t.Fatalf("golang 作用域下 cpp/experiment 条目应排除:\n%s", text)
	}
	if !strings.Contains(text, "（top 1 / 共 1 条）") {
		t.Fatalf("eligible 计数应为 1（仅通用）:\n%s", text)
	}
}

// TestBasicSortFirstKey：basic 基础席是排序第一键——低 hit 的 basic 条目
// 压过高 hit 的普通条目。
func TestBasicSortFirstKey(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, idOrd, err := s.PutEntry(store.Payload{Kind: store.KindLesson, Shard: "bs",
		Ref: "1", Title: "t", Body: "普通高hit", HitCount: 99})
	if err != nil {
		t.Fatal(err)
	}
	_, idBasic, err := s.PutEntry(store.Payload{Kind: store.KindLesson, Shard: "bs",
		Ref: "2", Title: "t", Body: "基础低hit", HitCount: 1, Basic: true})
	if err != nil {
		t.Fatal(err)
	}
	text, _, err := BuildInjection(s, []string{"bs"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	hdls := handleMap(t, s)
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) < 3 || lines[1] != rendered(t, hdls, idBasic, "基础低hit") ||
		lines[2] != rendered(t, hdls, idOrd, "普通高hit") {
		t.Fatalf("basic 应为第一键:\n%s", text)
	}
}

// seedKnowledge 灌入 n 条 knowledge（hit=i 序、summary 可自定义）。
func seedKnowledge(t *testing.T, s *store.Store, n int, summary string) {
	t.Helper()
	for i := 1; i <= n; i++ {
		ref := itoa(i)
		if _, _, err := s.PutEntry(store.Payload{Kind: store.KindKnowledge,
			Shard: "kb", Ref: "k" + ref, Title: "方案" + ref,
			Summary: summary, HitCount: int64(i), Body: "正文" + ref}); err != nil {
			t.Fatal(err)
		}
	}
}

// TestKnowledgeBlock：格式（标题/行形态/指针）+ 前 5 截断 + eligible 过滤。
func TestKnowledgeBlock(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedShard(t, s, "gen", 3, nil)
	seedKnowledge(t, s, 7, "一句话简介")

	text, _, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "## knowledge·按项目类型（5 条）") {
		t.Fatalf("knowledge 块标题+前5截断不符:\n%s", text)
	}
	if !strings.Contains(text, `- [kb] 方案7 — 一句话简介（全文: zb query "方案7"）`) {
		t.Fatalf("knowledge 行格式不符（hit 最高者胜）:\n%s", text)
	}
	if strings.Contains(text, "方案2）") || strings.Contains(text, `[kb] 方案2 `) {
		t.Fatalf("前 5 外条目不得注入:\n%s", text)
	}
	// 非 eligible（有 tags 且无交集）的 knowledge 不注入。
	if _, _, err := s.PutEntry(store.Payload{Kind: store.KindKnowledge, Shard: "kb",
		Ref: "kexperiment", Title: "示例方案", Summary: "s", HitCount: 999, Tags: "experiment"}); err != nil {
		t.Fatal(err)
	}
	text, _, err = BuildInjection(s, []string{"gen"}, []string{"cpp"}, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "示例方案") {
		t.Fatalf("experiment knowledge 应被 cpp 作用域排除:\n%s", text)
	}
}

// TestKnowledgeBlockByteCap：knowledge 块 ≤3000 字节（块内双上限第二维）。
func TestKnowledgeBlockByteCap(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedShard(t, s, "gen", 3, nil)
	long := strings.Repeat("长", 300) // 每行 summary 截 80 字 + 标题/指针 ≈ 150B，5 行远小于 3000；
	seedKnowledge(t, s, 5, long)
	text, _, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(text, "## knowledge")
	if start < 0 {
		t.Fatal("knowledge 块缺失")
	}
	if n := len(text[start:]); n > 3000 {
		t.Fatalf("knowledge 块 %d 字节超上限 3000", n)
	}
	// summary 截 80 字生效。
	if !strings.Contains(text, strings.Repeat("长", 80)+"…") {
		t.Fatalf("summary 应截 80 字:\n%.200s", text[start:])
	}
}

// TestKnowledgeBlockLongTitleCap：knowledgeLine 不截 title——超长 title 行
// 实际行使 kbBlockBudget（3000 字节）拒绝分支：块行被砍、不超限、置 truncated。
func TestKnowledgeBlockLongTitleCap(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedShard(t, s, "gen", 3, nil)
	longTitle := strings.Repeat("题", 400) // 单行 ≈1.2KB+，5 行总量远超 3000
	for i := 1; i <= 5; i++ {
		if _, _, err := s.PutEntry(store.Payload{Kind: store.KindKnowledge, Shard: "kb",
			Ref: "k" + itoa(i), Title: longTitle, Summary: "简介",
			HitCount: int64(i), Body: "正文"}); err != nil {
			t.Fatal(err)
		}
	}
	// 总预算给足（100000）：块截断只能来自 kbBlockBudget 自身。
	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(text, "## knowledge")
	if start < 0 {
		t.Fatal("knowledge 块缺失")
	}
	block := text[start:]
	if n := len(block); n > 3000 {
		t.Fatalf("knowledge 块 %d 字节超上限 3000", n)
	}
	if lines := strings.Count(block, "- [kb] "); lines >= 5 {
		t.Fatalf("超长 title 行应被块预算砍（得 %d 行 ≥5）", lines)
	}
	if !truncated {
		t.Fatal("块预算拒绝分支触发应置 truncated")
	}
}

// TestKnowledgeBudgetReserve：knowledge 非空时预算预留（2026-11-11 语义，
// 替代原 TestKnowledgeBudgetCutFirst 的「lessons 优先、kb 拿剩余」——预留后
// lessons 可用 = budget − 3000，kb 块恒有余量不再被整块挤掉；knowledge 为
// 空时不预留=原语义，lessons 可用整个预算）。
func TestKnowledgeBudgetReserve(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedShard(t, s, "gen", 3, nil)
	seedKnowledge(t, s, 2, "简介")

	// lessons 段本体（kb 头行之前，含块尾空行）。
	full, _, err := BuildInjection(s, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	kbAt := strings.Index(full, "## knowledge")
	if kbAt < 0 {
		t.Fatal("knowledge 块缺失")
	}
	// 预算 = lessons 段 + 预留 3000 再压掉一份末条正文：无预留时全装得下；
	// 有预留时 lessons 可用=budget−3000，末位条目（hit 最低的 行1）被砍。
	// 25=「块间空行+末条行装不下的最小压线差」：使 used+1 > lessonsAvail 在
	// 末条处恰好触发（reviewer P3：seedShard 行渲染变化时此值需同步复核）。
	budget := kbAt + 3000 - 25
	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, budget, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Fatal("lessons 被预留压线应置 truncated")
	}
	if strings.Contains(text, "行1 内容") {
		t.Fatalf("lessons 应止步于 budget−3000（末条被砍）:\n%s", text)
	}
	if !strings.Contains(text, "行3 内容") {
		t.Fatalf("lessons 头部条目应保留:\n%s", text)
	}
	// kb 块凭预留恒可注入（两条全量）。
	if !strings.Contains(text, "方案2") || !strings.Contains(text, "方案1") {
		t.Fatalf("knowledge 应凭预留全量注入:\n%s", text)
	}

	// knowledge 为空：不预留（原语义）——lessons 可用整个预算，全量注入。
	s2, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	seedShard(t, s2, "gen", 3, nil)
	full2, _, err := BuildInjection(s2, []string{"gen"}, nil, 100000, injectToday)
	if err != nil {
		t.Fatal(err)
	}
	if text, truncated, err = BuildInjection(s2, []string{"gen"}, nil, len(full2)+1, injectToday); err != nil || truncated {
		t.Fatalf("无 kb 不预留应全量装下: err=%v truncated=%v", err, truncated)
	}
	if !strings.Contains(text, "行1 内容") || !strings.Contains(text, "行3 内容") {
		t.Fatalf("无预留 lessons 应完整:\n%s", text)
	}
}

// TestBuildInjectionHandleRendering：正文首字段的数字编号在注入层被替换为
// 短句柄（AC5 形态 "#ce1e 08-23 | …"），无裸数字前缀；lessons 块不超 12K 预算。
func TestBuildInjectionHandleRendering(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	op, id, err := s.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "gen", Ref: "152", Title: "摘要",
		DateRaw: "08-23", Body: "152 | 08-23 | 摘要 | 根因 | 修复",
	})
	if err != nil || op != store.OpAdd {
		t.Fatalf("灌入: op=%s err=%v", op, err)
	}

	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, DefaultBudget, injectToday)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	hdls := handleMap(t, s)
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	want := "#" + hdls[id] + " 08-23 | 摘要 | 根因 | 修复"
	if len(lines) < 2 || lines[1] != want {
		t.Fatalf("条目行=%q 期望 %q", lines[1], want)
	}
	if strings.Contains(text, "152 | ") {
		t.Errorf("裸数字编号前缀应被剥离:\n%s", text)
	}
	if n := len(text); n > DefaultBudget {
		t.Errorf("lessons 注入块 %d 字节超预算 %d", n, DefaultBudget)
	}
}

// TestBuildInjectionMultilineMergedBody：历史合并条目（body 内多行、每行各带
// 编号）注入后首行换 #handle，后续行编号也须逐行剥净——全文无 `\d+ | ` 残留。
func TestBuildInjectionMultilineMergedBody(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	op, id, err := s.PutEntry(store.Payload{
		Kind: store.KindLesson, Shard: "gen", Ref: "147", Title: "甲",
		DateRaw: "2026-09-07",
		Body:    "147 | 2026-09-07 | 甲\n315 | 2026-08-29 | 乙\n",
	})
	if err != nil || op != store.OpAdd {
		t.Fatalf("灌入: op=%s err=%v", op, err)
	}

	text, truncated, err := BuildInjection(s, []string{"gen"}, nil, DefaultBudget, injectToday)
	if err != nil || truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	hdls := handleMap(t, s)
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("行数=%d 期望 3（头 + 两行正文）: %q", len(lines), lines)
	}
	if want := "#" + hdls[id] + " 2026-09-07 | 甲"; lines[1] != want {
		t.Errorf("首行=%q 期望 %q", lines[1], want)
	}
	if lines[2] != "2026-08-29 | 乙" {
		t.Errorf("后续行编号应剥净: %q", lines[2])
	}
	if m := bareRefRe.FindString(text); m != "" {
		t.Errorf("注入文本仍有裸编号前缀残留 %q:\n%s", m, text)
	}
}

// TestRenderBodyLineFailOpen：HandleMap 失败（handles=nil）时注入退化为原 body；
// 条目不在映射内则走 parser 防御分支（只剥数字、不加 '#'）。
func TestRenderBodyLineFailOpen(t *testing.T) {
	body := "152 | 08-23 | 摘要"
	if got := renderBodyLine(nil, "whatever", body); got != body {
		t.Errorf("handles=nil 应原样返回 body: %q", got)
	}
	if got := renderBodyLine(map[string]string{"e1": "ce1e"}, "e1", body); got != "#ce1e 08-23 | 摘要" {
		t.Errorf("句柄渲染异常: %q", got)
	}
	if got := renderBodyLine(map[string]string{"e1": "ce1e"}, "missing", body); got != "08-23 | 摘要" {
		t.Errorf("条目缺句柄应只剥数字: %q", got)
	}
}

// TestCompactPointer 压缩源续接点（领域致命项 6）：指向 mtime 最新且非 _
// 开头的计划文件，字数 ≤200，且绝不带 lessons/knowledge 块。
func TestCompactPointer(t *testing.T) {
	root := t.TempDir()
	taskDir := filepath.Join(root, "task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(taskDir, "2026-01-01-old.md")
	newest := filepath.Join(taskDir, "2026-11-04-zb-hook-stop.md")
	tpl := filepath.Join(taskDir, "_TEMPLATE.md")
	for _, p := range []string{old, newest, tpl} {
		if err := os.WriteFile(p, []byte("# 计划\n## 进度\n- x\n## 交接\n- y\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-2 * time.Hour)
	t1 := time.Now().Add(-1 * time.Hour)
	t2 := time.Now()
	for p, tm := range map[string]time.Time{old: t0, newest: t1, tpl: t2} {
		if err := os.Chtimes(p, tm, tm); err != nil {
			t.Fatal(err)
		}
	}

	got := CompactPointer(root)
	if !strings.Contains(got, "2026-11-04-zb-hook-stop.md") {
		t.Fatalf("应指向最新计划文件（模板除外），得 %q", got)
	}
	if strings.Contains(got, "_TEMPLATE.md") || strings.Contains(got, "2026-01-01-old.md") {
		t.Fatalf("不应指向模板/旧计划: %q", got)
	}
	if !strings.Contains(got, "进度") || !strings.Contains(got, "交接") {
		t.Fatalf("应指向「进度」「交接」节: %q", got)
	}
	if n := len([]rune(got)); n > CompactMaxChars {
		t.Fatalf("短句 %d 字超上限 %d: %q", n, CompactMaxChars, got)
	}
	if strings.Contains(got, "lessons") || strings.Contains(got, "knowledge") {
		t.Fatalf("compact 短句不得含 lessons/knowledge 块: %q", got)
	}

	// 无 task 目录：通用短句，仍有界。
	fallback := CompactPointer(t.TempDir())
	if fallback == "" || len([]rune(fallback)) > CompactMaxChars {
		t.Fatalf("无计划文件应给有界通用短句，得 %q", fallback)
	}
}

// TestSessionStartSource 解析 SessionStart stdin 的 source；缺失/破损/空
// 一律空串（调用方回退 start 语义）。
func TestSessionStartSource(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"compact", `{"hook_event_name":"SessionStart","source":"compact"}`, "compact"},
		{"startup", `{"source":"startup"}`, "startup"},
		{"缺 source", `{"hook_event_name":"SessionStart"}`, ""},
		{"空输入", ``, ""},
		{"破损 JSON", `{"source":`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SessionStartSource([]byte(c.raw)); got != c.want {
				t.Fatalf("SessionStartSource=%q，期望 %q", got, c.want)
			}
		})
	}
}
