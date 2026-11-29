// integrate_engine_test.go：确定性 integrate 粗筛引擎单测（零真实环境——
// store 与全部产物落在 t.TempDir 假根；层2 基线走 PromoteCandidate 真实
// 写路径构造，不手工改状态——与生产同源防 fixture 漂移）。statistics
// fixture 复用同包 tuneStatFixture（input.json 用 exporter 结构体 marshal，
// 与 RunExport 产物同构）。
package ops

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/store"
)

// integEnv 是假根环境（数据根+ops 布局的 input/报告路径）。
type integEnv struct {
	cfg IntegrateEngineConfig
}

func integEnvNew(t *testing.T) integEnv {
	t.Helper()
	root := t.TempDir()
	return integEnv{cfg: IntegrateEngineConfig{
		DataDir:    filepath.Join(root, "zkbdata"),
		InputPath:  filepath.Join(root, "ops", "workdir", "input.json"),
		ReportPath: filepath.Join(root, "ops", "reports", "integrate-2026-09-14.html"),
		Today:      "2026-09-14",
	}}
}

// integOpen 打开假根 store（用例结束自动关）。
func integOpen(t *testing.T, env integEnv) *store.Store {
	t.Helper()
	s, err := store.Open(env.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// integSeed 插一条 candidate 态候选（draft 含 representative），返回 id。
func integSeed(t *testing.T, s *store.Store, sig, representative string) int64 {
	t.Helper()
	d, err := json.Marshal(store.CandidateDraft{
		Representative: representative,
		Sessions:       []string{"sess_a"},
		Count:          2,
		FirstSeen:      "2026-09-12",
		LastSeen:       "2026-09-13",
		SuggestedShard: "zcode",
		WindowCounts:   map[string]int{"2026-09-12~2026-09-13": 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.InsertCandidate(store.Candidate{
		SourceSession: "sess_a", Signature: sig, Draft: string(d), Created: "2026-09-12"})
	if err != nil {
		t.Fatalf("插候选 %q: %v", sig, err)
	}
	return id
}

// integStatus 查候选状态与留痕 note。
func integStatus(t *testing.T, s *store.Store, id int64) (string, string) {
	t.Helper()
	c, ok, err := s.GetCandidate(id)
	if err != nil || !ok {
		t.Fatalf("查候选 %d: ok=%v err=%v", id, ok, err)
	}
	return c.Status, c.Note
}

// TestIntegrateEngineDupCandidates 层1：同签名两条 → reject 较大 id、保留
// 最小者 needs-review；独立签名单条不动。
func TestIntegrateEngineDupCandidates(t *testing.T) {
	env := integEnvNew(t)
	s := integOpen(t, env)
	idA1 := integSeed(t, s, "sig-alpha <ctx>", "Edit 前未 Read")
	idA2 := integSeed(t, s, "sig-alpha <ctx>", "Edit 前未 Read")
	idB := integSeed(t, s, "sig-beta", "port already in use")

	res, err := RunIntegrateDeterministic(env.cfg)
	if err != nil {
		t.Fatalf("RunIntegrateDeterministic: %v", err)
	}
	if res.Reviewed != 3 || res.AutoRejected != 1 || res.NeedReview != 2 || res.ReportPath != env.cfg.ReportPath {
		t.Fatalf("result 异常：+%v", res)
	}
	// 确定性选择：同组 reject 较大 id（idA2>idA1），reason 含保留对象 id。
	st, note := integStatus(t, s, idA2)
	if st != store.CandStatusRejected {
		t.Fatalf("idA2 状态=%q want rejected", st)
	}
	if !strings.Contains(note, "auto: duplicate signature") || !strings.Contains(note, "保留 id=") {
		t.Fatalf("idA2 note 缺判据: %q", note)
	}
	if st2, _ := integStatus(t, s, idA1); st2 != store.CandStatusCandidate {
		t.Fatalf("idA1（保留者）状态=%q want candidate", st2)
	}
	if st3, _ := integStatus(t, s, idB); st3 != store.CandStatusCandidate {
		t.Fatalf("idB（独立签名）状态=%q want candidate", st3)
	}
	if _, err := os.Stat(env.cfg.ReportPath); err != nil {
		t.Fatalf("报告未产出: %v", err)
	}
}

// TestIntegrateEngineDupLesson 层2：签名已入库为 lesson（走 PromoteCandidate
// 真实路径构造）→ 新同签名候选整组 reject，reason 引用 promoted candidate id。
func TestIntegrateEngineDupLesson(t *testing.T) {
	env := integEnvNew(t)
	s := integOpen(t, env)
	pid := integSeed(t, s, "sig-lesson", "timeout after 60s")
	if _, err := s.PromoteCandidate(store.PromoteInput{
		ID: pid, Shard: "zcode", Summary: "网络工具超时",
		RootCause: "默认无超时", Fix: "显式设 60s 超时",
		Date: "2026-09-13", Note: "证据：sess_a",
		Now: time.Date(2026, 9, 14, 7, 30, 0, 0, time.Local),
	}); err != nil {
		t.Fatalf("构造 promoted 基线: %v", err)
	}
	cid := integSeed(t, s, "sig-lesson", "timeout after 60s")

	res, err := RunIntegrateDeterministic(env.cfg)
	if err != nil {
		t.Fatalf("RunIntegrateDeterministic: %v", err)
	}
	if res.Reviewed != 1 || res.AutoRejected != 1 || res.NeedReview != 0 {
		t.Fatalf("result 异常：+%v", res)
	}
	st, note := integStatus(t, s, cid)
	if st != store.CandStatusRejected {
		t.Fatalf("cid 状态=%q want rejected", st)
	}
	if !strings.Contains(note, "已入库为 lesson") ||
		!strings.Contains(note, fmt.Sprintf("promoted candidate id=%d", pid)) {
		t.Fatalf("cid note 缺 promoted 引用: %q", note)
	}
}

// TestIntegrateEngineEmptyAndIdempotent 空库正常产报告（零 candidate 不是
// 错误）；粗筛后重跑幂等（rejected 不再进入待审集，AutoRejected=0）。
func TestIntegrateEngineEmptyAndIdempotent(t *testing.T) {
	env := integEnvNew(t)

	res, err := RunIntegrateDeterministic(env.cfg)
	if err != nil {
		t.Fatalf("空库运行: %v", err)
	}
	if res.Reviewed != 0 || res.AutoRejected != 0 || res.NeedReview != 0 {
		t.Fatalf("空库 result 异常：+%v", res)
	}
	raw, err := os.ReadFile(env.cfg.ReportPath)
	if err != nil {
		t.Fatalf("空库报告未产出: %v", err)
	}
	if !strings.Contains(string(raw), "本次无待审候选") {
		t.Fatalf("空库报告缺说明: %s", raw)
	}

	s := integOpen(t, env)
	integSeed(t, s, "sig-x", "e1")
	integSeed(t, s, "sig-x", "e1")
	if _, err := RunIntegrateDeterministic(env.cfg); err != nil {
		t.Fatal(err)
	}
	res2, err := RunIntegrateDeterministic(env.cfg)
	if err != nil {
		t.Fatalf("重跑: %v", err)
	}
	// 首轮 reject 1 条后，重跑待审集=1（保留者），无新 reject。
	if res2.Reviewed != 1 || res2.AutoRejected != 0 || res2.NeedReview != 1 {
		t.Fatalf("重跑 result 异常：+%v", res2)
	}
}

// TestIntegrateEngineReport 报告内容：标题/三数/HTML 转义（representative
// 含 <&>）/statistics 摘要行；input.json 缺席容错说明行。
func TestIntegrateEngineReport(t *testing.T) {
	env := integEnvNew(t)
	s := integOpen(t, env)
	integSeed(t, s, "sig-html<&>", "boom <&> \"quoted\"")
	integSeed(t, s, "sig-html<&>", "boom <&> \"quoted\"")

	res, err := RunIntegrateDeterministic(env.cfg)
	if err != nil {
		t.Fatalf("input 缺席运行: %v", err)
	}
	if res.Reviewed != 2 || res.AutoRejected != 1 || res.NeedReview != 1 {
		t.Fatalf("result 异常：+%v", res)
	}
	raw, err := os.ReadFile(env.cfg.ReportPath)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, want := range []string{
		"integrate 整理报告 · 2026-09-14",
		"input.json 读取失败（统计摘要缺席）",             // InputPath 文件不存在→读失败说明行
		"boom &lt;&amp;&gt; &#34;quoted&#34;", // representative 转义
		"auto: duplicate signature",           // 判据列
		"确定性粗筛引擎生成（零模型调用）",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("报告缺 %q", want)
		}
	}
	if strings.Contains(doc, "boom <&>") {
		t.Errorf("报告存在未转义原文")
	}

	// 带 statistics 节的 input.json → 摘要行展示 totals（复用 tune fixture）。
	if err := os.MkdirAll(filepath.Dir(env.cfg.InputPath), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(ExportDoc{
		Window:     ExportWindow{Since: "2026-09-13T07:30:00+08:00", Until: "2026-09-14T07:30:00+08:00"},
		Statistics: tuneStatFixture(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.cfg.InputPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RunIntegrateDeterministic(env.cfg); err != nil {
		t.Fatal(err)
	}
	raw2, err := os.ReadFile(env.cfg.ReportPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw2), "requests=100") || !strings.Contains(string(raw2), "模型 2 个") {
		t.Errorf("statistics 摘要行异常: %s", raw2)
	}
}
