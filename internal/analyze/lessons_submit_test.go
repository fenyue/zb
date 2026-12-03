// lessons_submit_test.go：SubmitLesson 共用提交通道的契约矩阵——校验全拒
// 零落库、平台前缀自动补、查重三态（入队/pending 撞车/incoming 已入库/
// rejected 后可重提）、promote 闭环含竖线与特殊符号无损。零真实环境
// （t.TempDir 假库，与 store 包测试基建同款）。
package analyze

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

var submitNow = time.Date(2026, 10, 18, 10, 0, 0, 0, time.Local)

func newSubmitStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mustSubmit(t *testing.T, s *store.Store, in LessonSubmitInput) LessonSubmitResult {
	t.Helper()
	res, err := SubmitLesson(s, in, submitNow)
	if err != nil {
		t.Fatalf("SubmitLesson(%+v): %v", in, err)
	}
	return res
}

func candidateOf(t *testing.T, s *store.Store, id int64) (store.Candidate, store.CandidateDraft) {
	t.Helper()
	c, ok, err := s.GetCandidate(id)
	if err != nil || !ok {
		t.Fatalf("候选 %d 应存在: ok=%v err=%v", id, ok, err)
	}
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(c.Draft), &d); err != nil {
		t.Fatalf("draft 非法 JSON: %v", err)
	}
	return c, d
}

func TestSubmitLessonValidation(t *testing.T) {
	s := newSubmitStore(t)
	cases := []struct {
		name string
		in   LessonSubmitInput
	}{
		{"shard 非法", LessonSubmitInput{Shard: "nope", Summary: "s", RootCause: "r", Fix: "f"}},
		{"shard 空", LessonSubmitInput{Summary: "s", RootCause: "r", Fix: "f"}},
		{"summary 缺失", LessonSubmitInput{Shard: "general", RootCause: "r", Fix: "f"}},
		{"root_cause 缺失", LessonSubmitInput{Shard: "general", Summary: "s", Fix: "f"}},
		{"fix 缺失", LessonSubmitInput{Shard: "general", Summary: "s", RootCause: "r"}},
		{"summary 换行", LessonSubmitInput{Shard: "general", Summary: "s\nx", RootCause: "r", Fix: "f"}},
		{"summary 超长", LessonSubmitInput{Shard: "general",
			Summary: strings.Repeat("长", lessonSubmitMaxFieldRunes+1), RootCause: "r", Fix: "f"}},
		{"fix 超长", LessonSubmitInput{Shard: "general", Summary: "s", RootCause: "r",
			Fix: strings.Repeat("修", lessonSubmitMaxFieldRunes+1)}},
		{"date 非法", LessonSubmitInput{Shard: "general", Date: "2026/01/02", Summary: "s", RootCause: "r", Fix: "f"}},
		{"默认严格校验拒未知标签", LessonSubmitInput{Shard: "general", Summary: "s", RootCause: "r", Fix: "f", Tags: []string{"nosuchtag"}}},
	}
	for _, tc := range cases {
		res, err := SubmitLesson(s, tc.in, submitNow)
		if err == nil {
			t.Fatalf("%s: 应拒，得 %+v", tc.name, res)
		}
		if tc.name == "默认严格校验拒未知标签" && !strings.Contains(err.Error(), "未知标签") {
			t.Fatalf("%s: 期望错误含「未知标签」，得 %v", tc.name, err)
		}
		t.Logf("%s 拒因: %v", tc.name, err)
	}
	// 全拒零副作用：candidate 表空。
	cands, err := s.ListCandidates("")
	if err != nil || len(cands) != 0 {
		t.Fatalf("校验全拒后应零候选: %v %v", cands, err)
	}
}

// TestSubmitLessonTagFilter：未知标签降级为丢弃并提示——混有未知/全部未知/
// 大小写不符/全合法/空白与重复归一化全覆盖，合法标签驱动平台前缀、未知标签
// 不污染入队记录。
func TestSubmitLessonTagFilter(t *testing.T) {
	eq := func(a, b []string) bool {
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
	cases := []struct {
		name        string
		tags        []string
		summary     string
		wantTags    []string
		wantDropped []string
		wantWarning string
		wantSummary string
	}{
		{
			name:        "混有未知标签",
			tags:        []string{"windows", "go", "zcode"},
			summary:     "混有未知标签摘要",
			wantTags:    []string{"windows"},
			wantDropped: []string{"go", "zcode"},
			wantWarning: "已忽略词表外标签: go, zcode",
			wantSummary: "仅 Windows: 混有未知标签摘要",
		},
		{
			name:        "混有未知与空白空项",
			tags:        []string{"", "  ", " cpp ", " nosuch ", "golang"},
			summary:     "混有空白摘要",
			wantTags:    []string{"cpp", "golang"},
			wantDropped: []string{"nosuch"},
			wantWarning: "已忽略词表外标签: nosuch",
			wantSummary: "混有空白摘要",
		},
		{
			name:        "全部未知",
			tags:        []string{"go", "zcode"},
			summary:     "全部未知摘要",
			wantTags:    nil,
			wantDropped: []string{"go", "zcode"},
			wantWarning: "已忽略词表外标签: go, zcode",
			wantSummary: "全部未知摘要",
		},
		{
			name:        "大小写不符按未知丢弃不触发平台前缀",
			tags:        []string{"Windows", "GO"},
			summary:     "大小写不符摘要",
			wantTags:    nil,
			wantDropped: []string{"Windows", "GO"},
			wantWarning: "已忽略词表外标签: Windows, GO",
			wantSummary: "大小写不符摘要",
		},
		{
			name:        "全合法无警告",
			tags:        []string{"cpp", "golang"},
			summary:     "全合法摘要",
			wantTags:    []string{"cpp", "golang"},
			wantDropped: nil,
			wantWarning: "",
			wantSummary: "全合法摘要",
		},
		{
			name:        "全合法含空白空项与重复沿用现有归一化",
			tags:        []string{"", "  ", "cpp", " cpp "},
			summary:     "全合法重复摘要",
			wantTags:    []string{"cpp", "cpp"},
			wantDropped: nil,
			wantWarning: "",
			wantSummary: "全合法重复摘要",
		},
		{
			name:        "未传标签无警告",
			tags:        nil,
			summary:     "空标签摘要",
			wantTags:    nil,
			wantDropped: nil,
			wantWarning: "",
			wantSummary: "空标签摘要",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSubmitStore(t)
			res := mustSubmit(t, s, LessonSubmitInput{
				Shard: "general", Summary: tc.summary, RootCause: "r", Fix: "f",
				Tags: tc.tags, Source: "mcp", DropUnknownTags: true,
			})
			if res.Duplicate != "" || res.CandidateID < 1 {
				t.Fatalf("应正常入队，得 %+v", res)
			}
			if !eq(res.Tags, tc.wantTags) {
				t.Errorf("Tags=%v，期望 %v", res.Tags, tc.wantTags)
			}
			if !eq(res.DroppedTags, tc.wantDropped) {
				t.Errorf("DroppedTags=%v，期望 %v", res.DroppedTags, tc.wantDropped)
			}
			if tc.wantWarning == "" {
				if res.Warning != "" {
					t.Errorf("Warning=%q，期望无警告", res.Warning)
				}
			} else if !strings.Contains(res.Warning, tc.wantWarning) ||
				!strings.Contains(res.Warning, "合法词表") ||
				!strings.Contains(res.Warning, "wontfix") {
				t.Errorf("Warning=%q，期望含 %q 与合法词表(wontfix)", res.Warning, tc.wantWarning)
			}
			c, d := candidateOf(t, s, res.CandidateID)
			if d.Summary != tc.wantSummary || d.Representative != tc.wantSummary {
				t.Errorf("落库摘要不符: summary=%q rep=%q want=%q", d.Summary, d.Representative, tc.wantSummary)
			}
			for _, bad := range tc.wantDropped {
				if strings.Contains(c.Draft, bad) || strings.Contains(c.Note, bad) {
					t.Errorf("落库候选不应含被丢弃标签 %q: draft=%s note=%s", bad, c.Draft, c.Note)
				}
			}
		})
	}
}

func TestSubmitLessonEnqueueShape(t *testing.T) {
	s := newSubmitStore(t)
	res := mustSubmit(t, s, LessonSubmitInput{Shard: "zcode", Date: "10-17",
		Summary: "未读先写必失败", RootCause: "r", Fix: "f", Source: "cli"})
	if res.Duplicate != "" || res.CandidateID < 1 {
		t.Fatalf("首提应入队: %+v", res)
	}
	c, d := candidateOf(t, s, res.CandidateID)
	if c.Kind != store.KindLesson || c.Status != store.CandStatusCandidate {
		t.Fatalf("kind/status 不符: %+v", c)
	}
	if !strings.Contains(c.Note, "cli") {
		t.Fatalf("note 应含来源 cli: %q", c.Note)
	}
	if d.Representative != "未读先写必失败" || d.SuggestedShard != "zcode" ||
		d.Count != 1 || d.WindowCounts["2026-10-17"] != 1 {
		t.Fatalf("draft 不符: %+v", d)
	}
	if c.Signature != SignatureOf("未读先写必失败") {
		t.Fatalf("签名应与聚类同源: %q", c.Signature)
	}
}

func TestSubmitLessonPlatformPrefix(t *testing.T) {
	s := newSubmitStore(t)
	// 缺前缀 → 自动补「仅 Windows: 」。
	res := mustSubmit(t, s, LessonSubmitInput{Shard: "windows", Summary: "signtool /n 只认裸 CN 值",
		RootCause: "r", Fix: "f", Tags: []string{"windows"}})
	_, d := candidateOf(t, s, res.CandidateID)
	want := "仅 Windows: signtool /n 只认裸 CN 值"
	if d.Representative != want {
		t.Fatalf("应自动补前缀:\n got: %s\nwant: %s", d.Representative, want)
	}
	// 已有前缀（两存量形态）不重复补。
	for _, sum := range []string{"仅 Windows: x 路径坑", "[仅Windows] y 半像素偏移"} {
		res := mustSubmit(t, s, LessonSubmitInput{Shard: "windows", Summary: sum,
			RootCause: "r", Fix: "f", Tags: []string{"windows"}})
		_, d := candidateOf(t, s, res.CandidateID)
		if d.Representative != sum {
			t.Fatalf("已有前缀不应重复补:\n got: %s\nwant: %s", d.Representative, sum)
		}
	}
	// macOS 前缀。
	res = mustSubmit(t, s, LessonSubmitInput{Shard: "toolchain", Summary: "sed -i 须带备份后缀",
		RootCause: "r", Fix: "f", Tags: []string{"macos"}})
	_, d = candidateOf(t, s, res.CandidateID)
	if !strings.HasPrefix(d.Representative, "仅 macOS: ") {
		t.Fatalf("应补 macOS 前缀: %s", d.Representative)
	}
	// 双平台 tags=跨平台不补；无平台 tags 不补。
	for _, tags := range [][]string{{"windows", "macos"}, nil} {
		res := mustSubmit(t, s, LessonSubmitInput{Shard: "general", Summary: "通用教训",
			RootCause: "r", Fix: "f", Tags: tags})
		_, d := candidateOf(t, s, res.CandidateID)
		if d.Representative != "通用教训" {
			t.Fatalf("tags=%v 不应补前缀: %s", tags, d.Representative)
		}
	}
}

func TestSubmitLessonDedup(t *testing.T) {
	s := newSubmitStore(t)
	in := LessonSubmitInput{Shard: "zcode", Summary: "未读先写必失败", RootCause: "r", Fix: "f"}
	r1 := mustSubmit(t, s, in)
	// 同接口重复提交 → pending 撞车，带回既有 id。
	r2 := mustSubmit(t, s, in)
	if r2.Duplicate != "pending" || r2.CandidateID != r1.CandidateID || r2.Message == "" {
		t.Fatalf("重提应 pending 撞车: %+v", r2)
	}
	// promote 后同签名 → incoming，带回 promoted candidate id 作 ref。
	if _, err := s.PromoteCandidate(store.PromoteInput{ID: r1.CandidateID, Shard: "zcode",
		Summary: in.Summary, RootCause: in.RootCause, Fix: in.Fix, Date: "2026-10-18", Now: submitNow}); err != nil {
		t.Fatalf("promote: %v", err)
	}
	r3 := mustSubmit(t, s, in)
	if r3.Duplicate != "incoming" || r3.Ref != r1.CandidateID || r3.CandidateID != 0 {
		t.Fatalf("promote 后应 incoming: %+v", r3)
	}
	// rejected 的既有行不算撞车：重提产生新候选（终态是人的决定，重审合法）。
	in2 := LessonSubmitInput{Shard: "cpp", Summary: "临时目录串行删必撞并发", RootCause: "r", Fix: "f"}
	r4 := mustSubmit(t, s, in2)
	if err := s.RejectCandidate(r4.CandidateID, "不要这条"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	r5 := mustSubmit(t, s, in2)
	if r5.Duplicate != "" || r5.CandidateID == r4.CandidateID {
		t.Fatalf("rejected 后重提应产生新候选: got %+v prev %+v", r5, r4)
	}
	// P1-1 时序回归：第三次提交必须撞上 r5（pending 点查带 status 过滤，
	// 不得被更早的 r4(rejected) 误导再净增一条候选无限累积）。
	r6 := mustSubmit(t, s, in2)
	if r6.Duplicate != "pending" || r6.CandidateID != r5.CandidateID {
		t.Fatalf("三次提交应撞最新 pending 行（不净增）: %+v want id=%d", r6, r5.CandidateID)
	}
	cands, err := s.ListCandidates("")
	if err != nil || len(cands) != 3 { // r1(promoted)+r4(rejected)+r5(candidate)，无净增
		t.Fatalf("候选行数应止于 3 不累积: %v %v", cands, err)
	}
}

func TestSubmitLessonPromoteRoundTrip(t *testing.T) {
	s := newSubmitStore(t)
	sum := "摘要 `x` \"引号\" 😀"
	root := "根因|含竖线"
	fix := "模式a\\b与\"引号\""
	res := mustSubmit(t, s, LessonSubmitInput{Shard: "general", Summary: sum,
		RootCause: root, Fix: fix, Source: "mcp", Date: "2026-10-18"})
	c, d := candidateOf(t, s, res.CandidateID)
	if !strings.Contains(c.Note, "mcp") {
		t.Fatalf("note 应含来源 mcp: %q", c.Note)
	}
	if d.Representative != sum {
		t.Fatalf("代表证据应无损: %q", d.Representative)
	}
	// 提交材料逐字持久化（打回修正：root_cause/fix 不许只留在提交方上下文）。
	if d.Summary != sum || d.RootCause != root || d.Fix != fix {
		t.Fatalf("提交材料应逐字入 draft:\n got: %q|%q|%q\nwant: %q|%q|%q",
			d.Summary, d.RootCause, d.Fix, sum, root, fix)
	}
	// Summary 承载完整摘要（>300 rune 不截断；representative 才截断）。
	longSum := strings.Repeat("长", 400)
	resL := mustSubmit(t, s, LessonSubmitInput{Shard: "general", Summary: longSum,
		RootCause: "r", Fix: "f"})
	_, dL := candidateOf(t, s, resL.CandidateID)
	if len([]rune(dL.Summary)) != 400 {
		t.Fatalf("Summary 应完整不截断（%d rune）", len([]rune(dL.Summary)))
	}
	if dL.Representative != longSum[:300*3] { // 400 汉字前 300 rune=900 字节（每汉字 3 字节）
		t.Fatalf("Representative 应截 300 rune: %d", len([]rune(dL.Representative)))
	}
	// promote 闭环：候选 → 入库，条目行竖线转义恒 5 字段。
	pr, err := s.PromoteCandidate(store.PromoteInput{ID: res.CandidateID, Shard: "general",
		Summary: sum, RootCause: root, Fix: fix, Date: "2026-10-18", Now: submitNow})
	if err != nil {
		t.Fatalf("promote 闭环应成功: %v", err)
	}
	wantBody := "1 | 2026-10-18 | 摘要 `x` \"引号\" 😀 | 根因\\|含竖线 | 模式a\\b与\"引号\""
	if pr.Body != wantBody {
		t.Fatalf("条目行不符:\n got: %s\nwant: %s", pr.Body, wantBody)
	}
	body, ok, err := s.GetBody(pr.EntryID)
	if err != nil || !ok || body != wantBody {
		t.Fatalf("content 正文不符: ok=%v err=%v", ok, err)
	}
}

// TestClusterDraftShapeUnchanged：analyze 聚类产出的 lesson 候选 draft
// 不写提交材料三字段（零值 omitempty），JSON 形态与扩字段前逐字节一致
// （扩形不得漂移纪律）。
func TestClusterDraftShapeUnchanged(t *testing.T) {
	g := &sigGroup{
		parts:     []ToolError{{SessionID: "s1", Message: "boom C:\\x\\y.txt", Time: 1790000000000}},
		textCount: map[string]int{"boom C:\\x\\y.txt": 1},
	}
	b, err := json.Marshal(buildDraft(g, "2026-01-01..2026-01-02"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"summary"`, `"root_cause"`, `"fix"`, `"kind"`, `"title"`} {
		if strings.Contains(string(b), key) {
			t.Fatalf("聚类 draft 出现材料字段键 %s，形态漂移: %s", key, b)
		}
	}
}

// TestMergeDraftPreservesSubmitMaterials（P1-2）：analyze 聚类撞提交通道
// 签名时，mergeDraft 重建不得清空 prev 的提交材料三字段；聚类字段
// （count/window）语义不回退。
func TestMergeDraftPreservesSubmitMaterials(t *testing.T) {
	s := newSubmitStore(t)
	res := mustSubmit(t, s, LessonSubmitInput{Shard: "zcode", Summary: "未读先写必失败",
		RootCause: "根|因", Fix: "先读", Source: "mcp"})
	c, _ := candidateOf(t, s, res.CandidateID)
	next := store.CandidateDraft{Representative: "新窗口错误原文", Sessions: []string{"s2"},
		Count: 2, FirstSeen: "2026-10-19", LastSeen: "2026-10-19", SuggestedShard: "zcode",
		WindowCounts: map[string]int{"w2": 2}}
	merged, err := mergeDraft(c.Draft, next, "w2")
	if err != nil {
		t.Fatal(err)
	}
	if merged.Summary != "未读先写必失败" || merged.RootCause != "根|因" || merged.Fix != "先读" {
		t.Fatalf("聚类 merge 清空提交材料: %+v", merged)
	}
	if merged.Count != 3 || merged.WindowCounts["w2"] != 2 || merged.Representative != "新窗口错误原文" {
		t.Fatalf("聚类字段语义漂移: %+v", merged)
	}
}

// TestMergeDraftPreservesKnowledgeMaterials：knowledge 候选材料字段同型
// 透传（既有潜伏缺陷顺手修）。
func TestMergeDraftPreservesKnowledgeMaterials(t *testing.T) {
	prev, err := json.Marshal(store.CandidateDraft{Kind: store.KindKnowledge,
		Title: "标题", Shard: "域", Aliases: "a,b", Summary: "摘要", Body: "正文"})
	if err != nil {
		t.Fatal(err)
	}
	next := store.CandidateDraft{Representative: "x", WindowCounts: map[string]int{"w": 1}}
	merged, err := mergeDraft(string(prev), next, "w")
	if err != nil {
		t.Fatal(err)
	}
	if merged.Kind != store.KindKnowledge || merged.Title != "标题" || merged.Body != "正文" ||
		merged.Aliases != "a,b" || merged.Summary != "摘要" || merged.Shard != "域" {
		t.Fatalf("knowledge 材料被聚类 merge 清空: %+v", merged)
	}
}

// TestSubmitLessonWontfixDirect：tags 含 wontfix 时提交即入库（免人工
// promote）——结果三字段、候选终态、条目 tags/正文/ref、draft 保留处置标签、
// 同输入重提走 incoming 查重。
func TestSubmitLessonWontfixDirect(t *testing.T) {
	s := newSubmitStore(t)
	in := LessonSubmitInput{Shard: "general", Summary: "上游流式偶发三连乱码",
		RootCause: "上游增量解码", Fix: "遇时重试该轮",
		Tags: []string{store.TagWontfix}, Source: "mcp"}
	res := mustSubmit(t, s, in)
	if !res.Promoted || res.EntryID == "" || !strings.HasPrefix(res.EntryRef, "general#") {
		t.Fatalf("wontfix 应直入库: %+v", res)
	}
	c, d := candidateOf(t, s, res.CandidateID)
	if c.Status != store.CandStatusPromoted {
		t.Fatalf("candidate 应已 promoted: %+v", c)
	}
	entries, err := s.ListShard("general")
	if err != nil || len(entries) != 1 {
		t.Fatalf("general 分片应恰 1 条: %v %v", entries, err)
	}
	if entries[0].Tags != store.TagWontfix || entries[0].EntryID != res.EntryID {
		t.Fatalf("条目标签/ID 不符: %+v", entries[0])
	}
	if !strings.HasSuffix(res.EntryRef, "#"+entries[0].Ref) {
		t.Fatalf("EntryRef=%q 与条目 ref=%q 不一致", res.EntryRef, entries[0].Ref)
	}
	if body, ok, err := s.GetBody(res.EntryID); err != nil || !ok || body == "" {
		t.Fatalf("content 正文应非空: ok=%v err=%v", ok, err)
	}
	if len(d.Tags) != 1 || d.Tags[0] != store.TagWontfix {
		t.Fatalf("draft.Tags 应保留 wontfix: %+v", d.Tags)
	}
	again := mustSubmit(t, s, in)
	if again.Duplicate != "incoming" || again.Ref != res.CandidateID {
		t.Fatalf("重提应 incoming 且 ref=candidate id: %+v want id=%d", again, res.CandidateID)
	}
}

// TestSubmitLessonNonWontfixStaysCandidate：非 wontfix 标签维持原语义——
// 只入候选不直入库（zcode 是分片名非标签，MCP 放宽路径丢弃不影响断言）。
func TestSubmitLessonNonWontfixStaysCandidate(t *testing.T) {
	s := newSubmitStore(t)
	res := mustSubmit(t, s, LessonSubmitInput{Shard: "zcode", Summary: "未读先写必失败",
		RootCause: "r", Fix: "f", Tags: []string{"zcode", "cpp"},
		Source: "mcp", DropUnknownTags: true})
	if res.Promoted || res.EntryID != "" || res.EntryRef != "" {
		t.Fatalf("非 wontfix 不应直入库: %+v", res)
	}
	entries, err := s.ListShard("zcode")
	if err != nil || len(entries) != 0 {
		t.Fatalf("zcode 分片应 0 条: %v %v", entries, err)
	}
	c, _ := candidateOf(t, s, res.CandidateID)
	if c.Status != store.CandStatusCandidate {
		t.Fatalf("候选应保持 candidate: %+v", c)
	}
}
