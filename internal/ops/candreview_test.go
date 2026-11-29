// candreview_test.go：candidate 自动审核引擎单测（零真实环境——store 落
// t.TempDir 假根，打开方式与 integrate_engine_test 同款；模型面经 candJudge
// 包级注入点 mock，不真连网）。mock 改包级变量——本文件用例禁 t.Parallel。
package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// crNow 是用例统一的注入时刻。
func crNow() time.Time { return time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC) }

// crOpen 打开假根 store（用例结束自动关）。
func crOpen(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// crSeed 插一条 lesson 候选（draft 由调用方定制），返回 id。
func crSeed(t *testing.T, s *store.Store, d store.CandidateDraft) int64 {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.InsertCandidate(store.Candidate{
		SourceSession: "sess_a", Signature: "sig-" + d.Representative,
		Draft: string(raw), Created: "2026-11-12"})
	if err != nil {
		t.Fatalf("插候选: %v", err)
	}
	return id
}

// crStatus 查候选状态与留痕 note。
func crStatus(t *testing.T, s *store.Store, id int64) (string, string) {
	t.Helper()
	c, ok, err := s.GetCandidate(id)
	if err != nil || !ok {
		t.Fatalf("查候选 %d: ok=%v err=%v", id, ok, err)
	}
	return c.Status, c.Note
}

// crMaterialDraft 是三字段齐全的入库材料 draft（shard/date 均合法，可被
// PromoteCandidate 原样收下）。
func crMaterialDraft(summary string) store.CandidateDraft {
	return store.CandidateDraft{
		Representative: summary, Sessions: []string{"sess_a"}, Count: 2,
		FirstSeen: "2026-11-10", LastSeen: "2026-11-11", SuggestedShard: "zcode",
		WindowCounts: map[string]int{"w": 2},
		Summary:      summary, RootCause: "根因：hook 语法错导致静默失效", Fix: "修复：按 deny 文案纠正后重发",
	}
}

// crShellDraft 是残缺聚类壳（三字段全空，仅统计材料）。
func crShellDraft() store.CandidateDraft {
	return store.CandidateDraft{
		Representative: "timeout after 60s", Sessions: []string{"sess_a"}, Count: 3,
		FirstSeen: "2026-11-10", LastSeen: "2026-11-11", SuggestedShard: "general",
		WindowCounts: map[string]int{"w": 3},
	}
}

// crMock 把 candJudge 换成按 id 分派三态的 mock，返回恢复函数（defer 调用
// 还原生产实现，防污染后续用例）。
func crMock(t *testing.T, byID map[int64][2]string) func() {
	t.Helper()
	orig := candJudge
	candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (string, string, error) {
		v, ok := byID[e.ID]
		if !ok {
			return "", "", fmt.Errorf("mock 未命中 id=%d", e.ID)
		}
		return v[0], v[1], nil
	}
	return func() { candJudge = orig }
}

// TestCandReviewStageA：三字段全空壳确定性 dismiss；仅 summary 有字进 B
// （模型未配置 → manual 留库）。
func TestCandReviewStageA(t *testing.T) {
	s := crOpen(t)
	shell := crSeed(t, s, crShellDraft())
	mat := crSeed(t, s, crMaterialDraft("Edit 前未 Read 窗口"))

	res, err := ReviewCandidates(CandReviewConfig{Store: s, Now: crNow()})
	if err != nil {
		t.Fatalf("ReviewCandidates: %v", err)
	}
	if st, _ := crStatus(t, s, shell); st != store.CandStatusDismissed {
		t.Fatalf("残缺壳状态=%q want dismissed", st)
	}
	if st, _ := crStatus(t, s, mat); st != store.CandStatusCandidate {
		t.Fatalf("材料候选状态=%q want candidate（模型未配置不动库）", st)
	}
	if len(res.Dismissed) != 1 || res.Dismissed[0] != shell || len(res.Manual) != 1 || res.Manual[0] != mat {
		t.Fatalf("分桶异常: %+v", res)
	}
	d := res.Details[0]
	if d.Stage != "A" || d.Verdict != "reject" || d.Reason != "残缺聚类壳无正文" {
		t.Fatalf("Stage A detail 异常: %+v", d)
	}
}

// TestCandReviewModelVerdicts：mock 三态各一——promote 落库、reject 走
// dismiss 可恢复通道、manual 状态不动。
func TestCandReviewModelVerdicts(t *testing.T) {
	s := crOpen(t)
	idP := crSeed(t, s, crMaterialDraft("alpha 判收"))
	idR := crSeed(t, s, crMaterialDraft("beta 判删"))
	idM := crSeed(t, s, crMaterialDraft("gamma 留人工"))
	defer crMock(t, map[int64][2]string{
		idP: {"promote", "四问全过"},
		idR: {"reject", "fix 是泛词不过第③问"},
		idM: {"manual", "与已有知识部分重叠"},
	})()

	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: "local-glm/GLM-5.3", BaseURL: "http://127.0.0.1:9",
		APIKey: "sk-test", Now: crNow()})
	if err != nil {
		t.Fatalf("ReviewCandidates: %v", err)
	}
	if len(res.Promoted) != 1 || res.Promoted[0] != idP ||
		len(res.Dismissed) != 1 || res.Dismissed[0] != idR ||
		len(res.Manual) != 1 || res.Manual[0] != idM {
		t.Fatalf("分桶异常: %+v", res)
	}
	// promote：状态翻转 + note 留痕（PromoteCandidate 单事务保证 entry 同
	// 步落库，状态=promoted 即整事务成功）。
	if st, note := crStatus(t, s, idP); st != store.CandStatusPromoted ||
		!strings.Contains(note, "auto-review") || !strings.Contains(note, "四问全过") {
		t.Fatalf("promote 落库异常: st=%q note=%q", st, note)
	}
	// reject：dismissed（非 rejected 终态）+ 模型理由留痕。
	if st, note := crStatus(t, s, idR); st != store.CandStatusDismissed ||
		!strings.Contains(note, "fix 是泛词") {
		t.Fatalf("reject 通道异常: st=%q note=%q", st, note)
	}
	// manual：状态与 note 均不动。
	if st, note := crStatus(t, s, idM); st != store.CandStatusCandidate || note != "" {
		t.Fatalf("manual 不应写库: st=%q note=%q", st, note)
	}
}

// TestCandReviewModelOff：APIKey 空 → 不触模型、全部 manual、nil error。
func TestCandReviewModelOff(t *testing.T) {
	s := crOpen(t)
	idA := crSeed(t, s, crMaterialDraft("alpha"))
	idB := crSeed(t, s, crMaterialDraft("beta"))
	calls := 0
	orig := candJudge
	candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (string, string, error) {
		calls++
		return "promote", "不应被调", nil
	}
	defer func() { candJudge = orig }()

	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: "m", BaseURL: "http://127.0.0.1:9", APIKey: "", Now: crNow()})
	if err != nil {
		t.Fatalf("模型未配置不应报错: %v", err)
	}
	if calls != 0 {
		t.Fatalf("模型未配置仍调用了 judge %d 次", calls)
	}
	if len(res.Manual) != 2 || len(res.Promoted)+len(res.Dismissed) != 0 {
		t.Fatalf("分桶异常: %+v", res)
	}
	for _, id := range []int64{idA, idB} {
		if st, _ := crStatus(t, s, id); st != store.CandStatusCandidate {
			t.Fatalf("id=%d 状态=%q want candidate", id, st)
		}
	}
}

// TestCandReviewBadModelOutput：模型输出不可解析 → manual 留库不删。
func TestCandReviewBadModelOutput(t *testing.T) {
	s := crOpen(t)
	id := crSeed(t, s, crMaterialDraft("输出非法"))
	orig := candJudge
	candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (string, string, error) {
		// 走生产解析路径：无 JSON 对象的原始输出 → error。
		return parseCandVerdict("我觉得这条不错，直接收了吧")
	}
	defer func() { candJudge = orig }()

	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: "m", BaseURL: "http://127.0.0.1:9", APIKey: "k", Now: crNow()})
	if err != nil {
		t.Fatalf("解析失败不应整批报错: %v", err)
	}
	if st, _ := crStatus(t, s, id); st != store.CandStatusCandidate {
		t.Fatalf("状态=%q want candidate（宁积压勿误删）", st)
	}
	if len(res.Manual) != 1 || !strings.Contains(res.Details[0].Reason, "模型评审失败") {
		t.Fatalf("detail 异常: %+v", res)
	}
}

// TestCandReviewMaxPerRun：单批上限 1 → 1 条评审 + 1 条超上限 manual。
func TestCandReviewMaxPerRun(t *testing.T) {
	s := crOpen(t)
	id1 := crSeed(t, s, crMaterialDraft("first"))
	id2 := crSeed(t, s, crMaterialDraft("second"))
	calls := 0
	orig := candJudge
	candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (string, string, error) {
		calls++
		return "manual", "存疑", nil
	}
	defer func() { candJudge = orig }()

	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: "m", BaseURL: "http://127.0.0.1:9", APIKey: "k",
		MaxPerRun: 1, Now: crNow()})
	if err != nil {
		t.Fatalf("ReviewCandidates: %v", err)
	}
	if calls != 1 {
		t.Fatalf("评审次数=%d want 1", calls)
	}
	if len(res.Manual) != 2 {
		t.Fatalf("分桶异常: %+v", res)
	}
	var overflow CandReviewDetail
	for _, d := range res.Details {
		if strings.Contains(d.Reason, "超过单批上限") {
			overflow = d
		}
	}
	if overflow.ID != id2 || overflow.Stage != "B" {
		t.Fatalf("超上限条目异常: %+v", overflow)
	}
	// id1 是被评审的那条：manual verdict 不写库，状态保持 candidate。
	if st, _ := crStatus(t, s, id1); st != store.CandStatusCandidate {
		t.Fatalf("id1 状态=%q want candidate", st)
	}
}

// TestCandReviewRacePromoted：评审窗口内人审先行 promote → 模型判收落库
// 撞状态守卫（ErrNotCandidateState）→ 记 manual 不中断，状态不被破坏。
// 竞态预置必须在 mock judge 内部翻状态（模拟模型调用期间的并发人审）——
// 在 ListCandidates 之前翻会让条目根本不进 pending 队列，竞态无法复现。
func TestCandReviewRacePromoted(t *testing.T) {
	s := crOpen(t)
	id := crSeed(t, s, crMaterialDraft("竞态条目"))
	orig := candJudge
	candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (string, string, error) {
		if err := s.SetCandidateStatus(e.ID, store.CandStatusPromoted); err != nil {
			return "", "", err
		}
		return "promote", "模型判收", nil
	}
	defer func() { candJudge = orig }()

	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: "m", BaseURL: "http://127.0.0.1:9", APIKey: "k", Now: crNow()})
	if err != nil {
		t.Fatalf("状态竞争不应整批报错: %v", err)
	}
	if st, _ := crStatus(t, s, id); st != store.CandStatusPromoted {
		t.Fatalf("状态=%q want promoted（不被自动流程改写）", st)
	}
	if len(res.Manual) != 1 || len(res.Promoted) != 0 ||
		!strings.Contains(res.Details[0].Reason, "写库失败") {
		t.Fatalf("detail 异常: %+v", res)
	}
}

// TestCandReviewRaceHumanPromoteModelReject：P1 回归锚点——评审窗口内人工
// 先 promote，模型后返回 reject：守卫 UPDATE（status='candidate'）匹配零行，
// 终态不被覆盖成 dismissed（旧 SetCandidateStatusNote 无条件 UPDATE 会连
// 人工 note 一起冲掉，undismiss 再 promote 产生重复条目）。
func TestCandReviewRaceHumanPromoteModelReject(t *testing.T) {
	s := crOpen(t)
	id := crSeed(t, s, crMaterialDraft("人审先收，模型要删"))
	orig := candJudge
	candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (string, string, error) {
		// 模拟评审窗口内人工通过 HTTP 通道 promote（守卫事务路径）。
		if _, err := s.PromoteCandidate(store.PromoteInput{
			ID: e.ID, Shard: "general", Summary: "人审收下", RootCause: "机理",
			Fix: "做法", Date: "2026-11-12", Now: crNow(),
		}); err != nil {
			return "", "", err
		}
		return "reject", "模型误判要删", nil
	}
	defer func() { candJudge = orig }()

	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: "m", BaseURL: "http://127.0.0.1:9", APIKey: "k", Now: crNow()})
	if err != nil {
		t.Fatalf("不应整批报错: %v", err)
	}
	if st, _ := crStatus(t, s, id); st != store.CandStatusPromoted {
		t.Fatalf("状态=%q want promoted（人工终态不得被 reject 覆盖）", st)
	}
	if len(res.Manual) != 1 || len(res.Dismissed) != 0 {
		t.Fatalf("应归 manual 不 dismiss: %+v", res)
	}
}

// TestCandReviewParseVerdict：输出解析正例 + 三类反例（无对象/值域外/坏
// JSON）——守卫前置，禁肉眼复查即用。
func TestCandReviewParseVerdict(t *testing.T) {
	v, r, err := parseCandVerdict(`好的。{"verdict":"promote","reason":"四问全过"} 以上。`)
	if err != nil || v != "promote" || r != "四问全过" {
		t.Fatalf("正例异常: v=%q r=%q err=%v", v, r, err)
	}
	for _, tc := range []struct{ name, raw string }{
		{"无JSON对象", "这条不错直接收了吧"},
		{"verdict值域外", `{"verdict":"ok","reason":"x"}`},
		{"坏JSON", `{"verdict":`},
		{"只有开括号", "{"},
	} {
		if _, _, err := parseCandVerdict(tc.raw); err == nil {
			t.Fatalf("%s: 应报错", tc.name)
		}
	}
}
