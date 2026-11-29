// runner_test.go：Runner 触发链测试（integrate/tune=进程内确定性引擎；
// impl=进程内 agent 对接假 Anthropic server——禁真拉起/真网络，零真实
// 环境；假根 fixture db）。
package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"zb/internal/guard"
)

// ---- 假 Anthropic server（impl 专用，替代已退役的 fake Execer）----

// fakeAnthropic 按请求序回放预设响应（耗尽后重复最后一个；空则恒 end_turn
// 文本）。捕获每次请求体与 system 段（链式轮次断言逐轮 prompt）；hook 在
// 每次请求处理后调用（impl 链式测试在轮间改状态文件——进程内等价于旧
// fakeExec.hook）；blockCh 非 nil 时第 blockN 个请求（0 视为 1）阻塞到通道
// 关闭（长跑占用锁窗口模拟；blockN>1=先成功若干轮再阻塞——早退路径的
// token 累计非零，legacy 回填断言才有事实可核，F3）。
type fakeAnthropic struct {
	mu      sync.Mutex
	resps   []string
	reqs    []string
	systems []string
	hook    func(n int)
	blockCh chan struct{}
	blockN  int
	n       int
}

// fakeTextResp 构造 end_turn 文本终态响应（usage 固定 1000/100）。
func fakeTextResp(text string) string {
	return fmt.Sprintf(`{"content":[{"type":"text","text":%s}],"stop_reason":"end_turn",`+
		`"usage":{"input_tokens":1000,"output_tokens":100}}`, mustQuote(text))
}

// fakeBashResp 构造含 bash tool_use 的响应（stop_reason tool_use——循环
// 契约只看 content 块，stop_reason 非终态即可）。
func fakeBashResp(id, cmd string) string {
	return fmt.Sprintf(`{"content":[{"type":"tool_use","id":%s,"name":"bash","input":{"command":%s}}],`+
		`"stop_reason":"tool_use","usage":{"input_tokens":500,"output_tokens":50}}`,
		mustQuote(id), mustQuote(cmd))
}

func mustQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// start 起假 server（t.Cleanup 自动关）。
func (f *fakeAnthropic) start(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.n++
		n := f.n
		f.reqs = append(f.reqs, string(body))
		var p struct {
			System   string          `json:"system"`
			Messages json.RawMessage `json:"messages"`
		}
		_ = json.Unmarshal(body, &p)
		f.systems = append(f.systems, p.System)
		resp := fakeTextResp("done")
		if len(f.resps) > 0 {
			resp = f.resps[len(f.resps)-1]
			if n <= len(f.resps) {
				resp = f.resps[n-1]
			}
		}
		hook := f.hook
		blockCh, blockN := f.blockCh, f.blockN
		f.mu.Unlock()
		if hook != nil {
			hook(n)
		}
		if blockN < 1 {
			blockN = 1
		}
		if blockCh != nil && n == blockN {
			<-blockCh
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (f *fakeAnthropic) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func (f *fakeAnthropic) systemAt(n int) string { // n 从 1 起
	f.mu.Lock()
	defer f.mu.Unlock()
	if n < 1 || n > len(f.systems) {
		return ""
	}
	return f.systems[n-1]
}

func (f *fakeAnthropic) reqAt(n int) string { // n 从 1 起
	f.mu.Lock()
	defer f.mu.Unlock()
	if n < 1 || n > len(f.reqs) {
		return ""
	}
	return f.reqs[n-1]
}

// ---- 通用 fixture ----

// newDetRunner 组装确定性引擎测试 Runner（推进式 Now + 假根 fixture db；
// 不配 key——api_key 已非前置）。返回的 base 是首次 Now 值（≈started）。
func newDetRunner(t *testing.T) (*Runner, Dirs, string, time.Time) {
	t.Helper()
	root := t.TempDir()
	dbPath := buildFixtureDB(t, root)
	dirs := NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	base := fxE.Add(2 * time.Hour) // 导出窗口内有 a/b/d 会话
	tick := int64(0)
	r := &Runner{
		Dirs: dirs, ZCodeDB: dbPath,
		Now:     func() time.Time { tick++; return base.Add(time.Duration(tick) * time.Second) },
		Timeout: 5 * time.Second,
	}
	return r, dirs, dbPath, base
}

// readyRunner 灌满前置条件（integrate enabled——无 key：确定性引擎零 key
// 照跑是本改造的关键语义，测试即守卫）。P0-2：PricingSource 显式禁用
// ——integrate 成功链收尾 6c 会按缺省源真抓官方价格页，测试零真实外呼。
func readyRunner(t *testing.T, r *Runner, dirs Dirs) {
	t.Helper()
	// RepoDir 显式假根（M3 起必须）：integrate 收尾 tmpClean/archiveTasks
	// 均按 DetectRepoDir 解析——留空会盘扫命中真实 repo（零真实环境红线），
	// 显式假根令两步全部空态跳过。
	if err := SaveConfig(dirs, Config{Tasks: []TaskConfig{
		{Name: TaskIntegrate, Enabled: true, Time: "10:00"},
	}, PricingSource: ptrTo(""), RepoDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
}

// newImplFixture 组装 RunImpl 测试环境：假 Anthropic server 写入 config
// BaseURL/Model（Client 经 config 组装）；数据根 <root>/（guard-rules.json）
// 与 db 子目录（IndexDB——impl 按其推导数据根，差一级坑的守卫断言）；
// 定义目录假根。rules nil 时写空规则文件（bash 全 allow）。
// RepoDir 显式假根（零真实环境红线）：DetectRepoDir 留空会走 cwd/盘扫，
// 探测不到即 ProjectRoot="" → guard fail-open，守卫类用例全失效。
func newImplFixture(t *testing.T, fa *fakeAnthropic, maxTurns int, rules []guard.UserRule) (*Runner, Dirs) {
	t.Helper()
	root := t.TempDir()
	dirs := NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	dbDir := filepath.Join(root, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := guard.SaveRules(root, guard.RulesFile{UserRules: rules}); err != nil {
		t.Fatal(err)
	}
	agentsDir, skillsDir, _ := buildTuneDirs(t, root)
	ts := fa.start(t)
	if err := SaveConfig(dirs, Config{Model: "prov/m-test", BaseURL: ts.URL, MaxTurns: maxTurns,
		RepoDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := SaveSecret(dirs, Secret{APIKey: "sk-test"}); err != nil {
		t.Fatal(err)
	}
	tick := int64(0)
	r := &Runner{
		Dirs:      dirs,
		IndexDB:   filepath.Join(dbDir, "zkb-index.db"),
		Now:       func() time.Time { tick++; return fxE.Add(time.Duration(tick) * time.Second) },
		Timeout:   10 * time.Second,
		AgentsDir: agentsDir, SkillsDir: skillsDir,
	}
	return r, dirs
}

// ---- Run：确定性引擎链 ----

// TestRunnerIntegrateSuccessChain：integrate 全链（零 key 守卫）——
// ops-export 产 input.json（statistics/candidates 节）→ 引擎产报告 →
// success 落 runs → 游标更新；确定性任务消耗恒 0（无模型调用）。
func TestRunnerIntegrateSuccessChain(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	readyRunner(t, r, dirs)
	today := base.Format("2006-01-02")
	rec := r.Run(context.Background(), TaskIntegrate, false)
	if rec.Status != "success" {
		t.Fatalf("应 success（无 key 照跑是本改造关键语义）: %+v", rec)
	}
	// 报告产物（引擎产出，reports/integrate-<date>.html）。
	reportPath := filepath.Join(dirs.Reports, TaskIntegrate+"-"+today+".html")
	if _, err := os.Stat(reportPath); err != nil {
		t.Fatalf("引擎报告未产出: %v", err)
	}
	// input.json 附 statistics/candidates 节（fixture 无待审 → 空数组）。
	ij, err := os.ReadFile(filepath.Join(dirs.WorkDir, "input.json"))
	if err != nil {
		t.Fatalf("input.json 未生成: %v", err)
	}
	var inDoc map[string]any
	if err := json.Unmarshal(ij, &inDoc); err != nil {
		t.Fatalf("input.json 非法 JSON: %v", err)
	}
	if st, ok := inDoc["statistics"].(map[string]any); !ok || st["window_days"] == nil {
		t.Fatalf("input.json 应含 statistics 节: %v", inDoc["statistics"])
	}
	if cands, ok := inDoc["candidates"].([]any); !ok || len(cands) != 0 {
		t.Fatalf("input.json 应含空 candidates 节: %v", inDoc["candidates"])
	}
	// 确定性任务消耗恒 0（零模型）。
	if rec.In != 0 || rec.Out != 0 || rec.Total != 0 || rec.SessionID != "" {
		t.Fatalf("确定性任务消耗应零值: %+v", rec)
	}
	if rec.Turns != 0 || rec.TokensIn != 0 || len(rec.ToolLog) != 0 {
		t.Fatalf("确定性任务不应有 agent 留痕字段: %+v", rec)
	}
	// 成功后游标落盘。
	st, _ := LoadState(dirs)
	if st.LastSuccess == "" {
		t.Fatal("成功后应更新 state.last_success")
	}
	runs, _ := ListRuns(dirs)
	if len(runs) != 1 || runs[0].Task != TaskIntegrate || runs[0].Status != "success" {
		t.Fatalf("integrate 成功应落 runs: %+v", runs)
	}
}

// TestRunnerIntegrateNoIndexDB：IndexDB 缺席=integrate 引擎数据源缺失，
// fail-closed 记 failed（绝不静默跳过 candidate 粗筛职责）。
func TestRunnerIntegrateNoIndexDB(t *testing.T) {
	r, dirs, _, _ := newDetRunner(t)
	readyRunner(t, r, dirs)
	rec := r.Run(context.Background(), TaskIntegrate, true)
	if rec.Status != "failed" || !strings.Contains(rec.Note, "数据源缺失") {
		t.Fatalf("IndexDB 缺席应 failed: %+v", rec)
	}
}

func TestRunnerBlockedDisabled(t *testing.T) {
	r, _, _, _ := newDetRunner(t)
	rec := r.Run(context.Background(), TaskIntegrate, false) // 定时路径：enabled=false
	if rec.Status != "blocked" {
		t.Fatalf("禁用+定时应 blocked: %+v", rec)
	}
	// 手动触发跳过 enabled 检查（无 key 照进执行链——引擎 failed/success
	// 皆可，语义=不被 disabled 阻塞）。
	rec = r.Run(context.Background(), TaskIntegrate, true)
	if rec.Status == "blocked" {
		t.Fatalf("手动触发不应因 disabled 阻塞: %+v", rec)
	}
}

// TestRunnerTuneSuccessChain：tune 全链——export 附 tune 节 → 确定性引擎
// 产建议文件+报告；tune 不再自动改定义（无快照、无 key）。
func TestRunnerTuneSuccessChain(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	// 定义目录注入假根（零真实环境：不触真实 ~/.zcode/agents 等）。
	agentsDir, skillsDir, _ := buildTuneDirs(t, t.TempDir())
	r.AgentsDir, r.SkillsDir = agentsDir, skillsDir
	if err := SaveConfig(dirs, Config{Tasks: []TaskConfig{
		{Name: TaskTune, Enabled: true, Time: "22:00"},
	}}); err != nil {
		t.Fatal(err)
	}
	today := base.Format("2006-01-02")
	rec := r.Run(context.Background(), TaskTune, true)
	if rec.Status != "success" {
		t.Fatalf("tune 应 success（无 key 无快照）: %+v", rec)
	}
	if strings.HasPrefix(rec.Note, "backup: ") {
		t.Fatalf("确定性 tune 不再快照: %q", rec.Note)
	}
	// 无快照目录（不自动改定义）。
	snaps, err := filepath.Glob(filepath.Join(dirs.Backup, "tune-*"))
	if err != nil || len(snaps) != 0 {
		t.Fatalf("确定性 tune 不得产生快照: %v err=%v", snaps, err)
	}
	// input.json 附 tune 节（agents 清单指向注入目录）。
	ij, err := os.ReadFile(filepath.Join(dirs.WorkDir, "input.json"))
	if err != nil {
		t.Fatal(err)
	}
	var inDoc map[string]any
	if err := json.Unmarshal(ij, &inDoc); err != nil {
		t.Fatalf("input.json 非法 JSON: %v", err)
	}
	tune, ok := inDoc["tune"].(map[string]any)
	if !ok {
		t.Fatalf("input.json 缺 tune 节: %v", inDoc)
	}
	if ag, ok := tune["agents"].(map[string]any); !ok || ag["dir"] != agentsDir {
		t.Fatalf("tune.agents.dir 不符: %v", tune["agents"])
	}
	// 引擎产物：建议文件（D2c 数据契约，空建议也落盘）+ HTML 报告。
	sug, err := os.ReadFile(SuggestPath(dirs, today))
	if err != nil {
		t.Fatalf("tune 建议文件未产出: %v", err)
	}
	var s TuneSuggest
	if err := json.Unmarshal(sug, &s); err != nil || s.Date != today {
		t.Fatalf("建议文件形状不符: %v %s", err, sug)
	}
	if _, err := os.Stat(filepath.Join(dirs.Reports, TaskTune+"-"+today+".html")); err != nil {
		t.Fatalf("tune 报告未产出: %v", err)
	}
	runs, _ := ListRuns(dirs)
	if len(runs) != 1 || runs[0].Task != TaskTune || runs[0].Status != "success" {
		t.Fatalf("tune 成功应落 runs: %+v", runs)
	}
}

// TestRunnerUnknownTask：未知任务名 failed（不猜、不回退 integrate）。
func TestRunnerUnknownTask(t *testing.T) {
	r, dirs, _, _ := newDetRunner(t)
	readyRunner(t, r, dirs)
	rec := r.Run(context.Background(), "bogus", true)
	if rec.Status != "failed" || !strings.Contains(rec.Note, "unknown task") {
		t.Fatalf("未知任务应 failed: %+v", rec)
	}
	// 空任务名归 integrate（手动触发旧调用方兼容）：进入执行链（引擎缺
	// IndexDB 时 failed"数据源缺失"，而非 unknown task）。
	rec = r.Run(context.Background(), "", true)
	if rec.Task != TaskIntegrate || strings.Contains(rec.Note, "unknown task") {
		t.Fatalf("空任务名应按 integrate 处理: %+v", rec)
	}
}

// TestRunnerTaskArtifactsCoexist：双任务同日产物文件并存（领域致命项 4：
// 文件名带任务前缀，互不覆盖）。integrate 跑成功后，同日预置的 tune 侧
// reports/pending 文件原样保留。
func TestRunnerTaskArtifactsCoexist(t *testing.T) {
	r, dirs, _, base := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	readyRunner(t, r, dirs)
	today := base.Format("2006-01-02")
	tuneReport := filepath.Join(dirs.Reports, TaskTune+"-"+today+".html")
	tunePending := filepath.Join(dirs.Pending, TaskTune+"-"+today+".md")
	if err := os.WriteFile(tuneReport, []byte("tune-report"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tunePending, []byte("tune-pending"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := r.Run(context.Background(), TaskIntegrate, true)
	if rec.Status != "success" {
		t.Fatalf("应 success: %+v", rec)
	}
	for path, want := range map[string]string{tuneReport: "tune-report", tunePending: "tune-pending"} {
		b, err := os.ReadFile(path)
		if err != nil || string(b) != want {
			t.Fatalf("integrate 运行不得动 tune 产物 %s: %v %q", path, err, b)
		}
	}
	if _, err := os.Stat(filepath.Join(dirs.Reports, TaskIntegrate+"-"+today+".html")); err != nil {
		t.Fatalf("integrate 产物应在: %v", err)
	}
}

// TestRunnerConcurrentGuard：running 占坑期间二次 Run 返回 conflict 且
// 不追加 runs（防重语义由调用方 409 表达）。
func TestRunnerConcurrentGuard(t *testing.T) {
	r, dirs, _, _ := newDetRunner(t)
	readyRunner(t, r, dirs)
	// 占坑（确定性引擎毫秒级完成，无法靠真实运行制造窗口——直接置位
	// 等价于运行中状态）。
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	rec := r.Run(context.Background(), TaskIntegrate, true)
	if rec.Status != "conflict" {
		t.Fatalf("并发应 conflict: %+v", rec)
	}
	runs, _ := ListRuns(dirs)
	if len(runs) != 0 { // conflict 不追加记录
		t.Fatalf("conflict 不应记 runs: %d", len(runs))
	}
	r.mu.Lock()
	r.running = false
	r.mu.Unlock()
	if r.Running() {
		t.Fatal("结束后标志应复位")
	}
}

func TestRunnerSinceCursor(t *testing.T) {
	r, dirs, dbPath, _ := newDetRunner(t)
	r.IndexDB = buildIndexDB(t, t.TempDir())
	readyRunner(t, r, dirs)
	// 游标=10:30（晚于 fixture 全部数据 a/b/d 的最后行 10:01，早于 Run 的
	// started=base+1s=11:00:01）→ input.json 会话为空（增量语义）。
	if err := SaveState(dirs, State{LastSuccess: fxE.Add(90 * time.Minute).Format(StampMinute)}); err != nil {
		t.Fatal(err)
	}
	rec := r.Run(context.Background(), TaskIntegrate, true)
	if rec.Status != "success" {
		t.Fatalf("应 success: %+v（db=%s）", rec, dbPath)
	}
	doc := decodeExport(t, filepath.Join(dirs.WorkDir, "input.json"))
	if n := len(doc["sessions"].([]any)); n != 0 {
		t.Fatalf("游标后应无新会话，得 %d", n)
	}
	if win := doc["window"].(map[string]any); !strings.HasPrefix(win["since"].(string), "2026-09-10T10:30") {
		t.Fatalf("窗口起点应为游标: %+v", win)
	}
}

// ---- zb 源码目录探测（O1，假盘符根——不打真盘）----

func TestScanRepoRoot(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	mk := func(root string, withMarkers bool) string {
		p := filepath.Join(root, "code", "zb")
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if withMarkers {
			for _, m := range []string{"go.mod", "AGENTS.md"} {
				if err := os.WriteFile(filepath.Join(p, m), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		return p
	}
	miss := mk(rootA, false) // 同名目录无标记文件：不认定
	hit := mk(rootB, true)
	if got := scanRepoRoot([]string{rootA, rootB}); got != hit {
		t.Fatalf("应跳过无标记目录: got=%q want=%q miss=%q", got, hit, miss)
	}
	if got := scanRepoRoot([]string{rootB, rootA}); got != hit {
		t.Fatalf("首根命中: %q", got)
	}
	if got := scanRepoRoot([]string{rootA}); got != "" {
		t.Fatalf("无命中应空串: %q", got)
	}
}

func TestDetectRepoDir(t *testing.T) {
	if got := DetectRepoDir("E:/explicit"); got != "E:/explicit" {
		t.Fatalf("显式优先: %q", got)
	}
	t.Setenv(EnvRepoDir, "E:/envdir") // t.Setenv 自动恢复，不污染真实环境
	if got := DetectRepoDir(""); got != "E:/envdir" {
		t.Fatalf("env 次之: %q", got)
	}
	if got := DetectRepoDir("E:/explicit"); got != "E:/explicit" {
		t.Fatalf("显式仍最优先: %q", got)
	}
}

// ---- promptImpl（D2c：建议实现员模板，授权/红线与历史 tune/integrate 同源）----

func TestPromptImpl(t *testing.T) {
	p := promptImpl("2026-09-13", "P/tune-status-2026-09-13.json", "S/tune-suggest-2026-09-13.json",
		[]string{"a1", "a2"}, "H/.zcode/agents", "K/.agents/skills", "B/tune-ts", "X:/zb/repo", "G/.zcode/AGENTS.md", "D:/zkb")
	for _, want := range []string{
		"2026-09-13",
		"P/tune-status-2026-09-13.json", "S/tune-suggest-2026-09-13.json",
		"建议实现员",
		"本轮待办 id：a1、a2（快照；执行中仍以磁盘最新状态文件为准）",
		"清积压：一次拉起吃掉全部待办", // 跑前重读，不止触发那一条
		"无待办=直接成功退出",
		`"status":"implemented"`, // 终态回写契约
		`或 "skipped"`,
		// 写回措辞（reviewer 2b）：写前重读磁盘，防内存旧 map 覆盖窗口期
		// 用户 POST。
		"写终态前重读磁盘上的状态文件，以磁盘\n   最新内容为基底只改本条 id 的条目后整文件原子写",
		"禁止改 proposed/ignored/已终态条目",
		"禁止产出 HTML 报告",
		// 授权段（agents/skills/zkb 复用 tuneClauses=一字不差）
		"允许修改 H/.zcode/agents 下的代理定义文件",
		"允许修改 K/.agents/skills 下各 skill 的 SKILL.md",
		"zkb 数据目录 D:/zkb 下的双库与 changelog 只读",
		// global 段适配（reviewer 2-4）：建议文案载体=终态 reason 字段。
		"禁止修改用户全局 G/.zcode/AGENTS.md",
		"以状态回写的\n   reason 字段给出可直接粘贴的文案",
		"不得\n   产出报告文件",
		// zb 源码授权段（历史 integrate 文本：git 基线+构建失败回滚）
		"允许修改 zb 源码（X:/zb/repo）",
		"改动前先 git 提交基线再动手",
		"构建失败必须回滚（git checkout）",
		// 红线（原文）
		"禁止杀/重启任何进程",
		"可从本次快照 B/tune-ts 恢复",
		"回滚=按相对路径\n   覆盖回去",
		"回写全部终态",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("impl prompt 应含 %q:\n%s", want, p)
		}
	}
	// 空待办快照：prompt 仍指引以磁盘实读为准。
	if q := promptImpl("d", "P", "S", nil, "A", "K", "B", "X", "G", "Z"); !strings.Contains(q, "（空——以磁盘状态文件实读为准）") {
		t.Fatalf("空待办应有指引: %s", q)
	}
	if strings.Contains(p, "C:/Users/user") || strings.Contains(p, "F:/code/proj") {
		t.Fatalf("prompt 不得含硬编码字面量路径:\n%s", p)
	}
	// 降级：路径空串=跳过对应授权（绝不留空路径授权段）。
	q := promptImpl("d", "P", "S", nil, "", "K", "B", "X", "G", "Z")
	if !strings.Contains(q, "未定位 agents 目录") {
		t.Fatalf("agents 空应降级: %s", q)
	}
	q = promptImpl("d", "P", "S", nil, "A", "", "B", "X", "G", "Z")
	if !strings.Contains(q, "未定位 skills 目录") {
		t.Fatalf("skills 空应降级: %s", q)
	}
	q = promptImpl("d", "P", "S", nil, "A", "K", "B", "", "G", "Z")
	if !strings.Contains(q, "未定位 zb 源码目录") {
		t.Fatalf("repo 空应降级: %s", q)
	}
	q = promptImpl("d", "P", "S", nil, "A", "K", "B", "X", "", "Z")
	if !strings.Contains(q, "禁止修改任何用户全局 AGENTS.md") {
		t.Fatalf("全局 AGENTS 路径空应保持红线: %s", q)
	}
	q = promptImpl("d", "P", "S", nil, "A", "K", "B", "X", "G", "")
	if !strings.Contains(q, "zkb 数据目录未注入") {
		t.Fatalf("zkb 空应降级: %s", q)
	}
}

// ---- RunImpl：进程内 Go agent（D2c）----

// TestRunImpl：impl 执行链——独立 workdir/impl、不占 r.running（致命项 7
// impl 侧）、快照先行、链式补拉（轮间新采纳入队+逐轮 system 待办快照）、
// runs.jsonl 记 task=impl+turns/tokens 留痕扩展、guard 数据根差一级守卫。
func TestRunImpl(t *testing.T) {
	fa := &fakeAnthropic{resps: []string{fakeTextResp("done")}}
	r, dirs := newImplFixture(t, fa, 8, nil)
	// 链式补拉：第 1 轮（请求 1）"完成" a1+模拟窗口期新采纳 a2；第 2 轮
	// 清零（lost-wakeup 场景——第 2 轮必须被同锁补拉且 system 快照含 a2）。
	// hook 在响应后改状态文件=进程内等价的旧 fakeExec.hook。
	fa.hook = func(n int) {
		switch n {
		case 1:
			writeSuggest(t, dirs, "tune-status-2026-09-13.json",
				`{"a1":{"status":"implemented","reason":"done","ts":"t"},"a2":"accepted"}`)
		case 2:
			writeSuggest(t, dirs, "tune-status-2026-09-13.json",
				`{"a1":{"status":"implemented","reason":"done","ts":"t"},"a2":{"status":"skipped","reason":"超授权","ts":"t"}}`)
		}
	}
	writeSuggest(t, dirs, "tune-suggest-2026-09-13.json",
		`{"date":"2026-09-13","items":[{"id":"a1","title":"t","level":"高","category":"agents","evidence":"e","suggestion":"s","ts":"t"},{"id":"a2","title":"t2","level":"低","category":"skills","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, dirs, "tune-status-2026-09-13.json", `{"a1":"accepted"}`)

	// 两任务 workdir 在跑的语义隔离：先占 r.running，RunImpl 仍可执行
	//（不互斥——致命项 7 的 impl 侧）。
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()

	tok, ok := TryAcquireImplLock(dirs, r.now())
	if !ok {
		t.Fatal("占锁失败")
	}
	defer ReleaseImplLock(dirs, tok)
	rec := r.RunImpl(context.Background(), "2026-09-13", tok)
	if rec.Status != "success" {
		t.Fatalf("RunImpl 应成功: %+v", rec)
	}
	if rec.Task != TaskImpl {
		t.Fatalf("runs 应记 task=impl: %+v", rec)
	}
	// 链式补拉生效：两轮（第 1 轮吃 a1+发现 a2，第 2 轮吃 a2）。
	if fa.count() != 2 {
		t.Fatalf("应两轮 agent 请求: %d", fa.count())
	}
	if s1 := fa.systemAt(1); !strings.Contains(s1, "本轮待办 id：a1") {
		t.Fatalf("第 1 轮 system 应含 a1 快照:\n%s", s1)
	}
	if s2 := fa.systemAt(2); !strings.Contains(s2, "本轮待办 id：a2") {
		t.Fatalf("第 2 轮 system 应含窗口期新采纳 a2 快照:\n%s", s2)
	}
	// 请求形状：model 已去 provider 前缀（prov/m-test→m-test）+user 首条
	// message 为 kick-off 指令。
	req1 := fa.reqAt(1)
	if !strings.Contains(req1, `"model":"m-test"`) {
		t.Fatalf("model 应去 provider 前缀: %s", req1[:min(300, len(req1))])
	}
	if !strings.Contains(req1, "开始执行") {
		t.Fatalf("首条 user message 应为 kick-off 指令: %s", req1[:min(300, len(req1))])
	}
	// 留痕扩展：turns/tokens（每轮 1000/100，两轮）。
	if rec.Turns != 2 || rec.TokensIn != 2000 || rec.TokensOut != 200 {
		t.Fatalf("turns/tokens 留痕不符: %+v", rec)
	}
	if rec.In != rec.TokensIn || rec.Out != rec.TokensOut || rec.Total != rec.In+rec.Out {
		t.Fatalf("in/out 应与 tokens 同源: %+v", rec)
	}
	// 成功记录带快照 note；runs.jsonl 已记 impl 行（含留痕扩展字段）。
	if rec.Note == "" || !strings.HasPrefix(rec.Note, "backup: ") {
		t.Fatalf("成功记录应带快照 note: %+v", rec)
	}
	runs, err := ListRuns(dirs)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rc := range runs {
		if rc.Task == TaskImpl {
			found = true
			if rc.Turns != 2 || len(rc.ToolLog) != 0 {
				t.Fatalf("runs impl 行留痕扩展不符: %+v", rc)
			}
		}
	}
	if !found {
		t.Fatalf("runs.jsonl 应含 impl 行: %+v", runs)
	}
	// 快照目录唯一（exec 前代码级备份）。
	snaps, serr := filepath.Glob(filepath.Join(dirs.Backup, "tune-*"))
	if serr != nil || len(snaps) != 1 {
		t.Fatalf("应有唯一快照目录: %v err=%v", snaps, serr)
	}
	// 锁在链式全程被本人持有（每轮续期），RunImpl 返回后仍持（释放归调用方）。
	if !ImplRunning(dirs, time.Now()) {
		t.Fatal("RunImpl 返回后锁应仍由调用方持有（defer 释放）")
	}

	// degraded：accepted 永不回写（fake 恒 end_turn 且不动状态文件）——
	// 轮次尽（implMaxRounds）仍有残留，不得记 success（reviewer 2c）。
	fa2 := &fakeAnthropic{resps: []string{fakeTextResp("done")}}
	r2, dirs2 := newImplFixture(t, fa2, 8, nil)
	writeSuggest(t, dirs2, "tune-suggest-2026-09-14.json",
		`{"date":"2026-09-14","items":[{"id":"z1","title":"t","level":"低","category":"agents","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, dirs2, "tune-status-2026-09-14.json", `{"z1":"accepted"}`)
	tok2, _ := TryAcquireImplLock(dirs2, time.Now())
	rec2 := r2.RunImpl(context.Background(), "2026-09-14", tok2)
	ReleaseImplLock(dirs2, tok2)
	if rec2.Status != "degraded" || !strings.Contains(rec2.Note, "z1") {
		t.Fatalf("零回写应 degraded+残留 id: %+v", rec2)
	}
	if fa2.count() != implMaxRounds {
		t.Fatalf("应跑满 %d 轮: %d", implMaxRounds, fa2.count())
	}

	// blocked 路径：无 key 不空跑（impl 仍需 key——与确定性任务相反）。
	fa3 := &fakeAnthropic{}
	r3, dirs3 := newImplFixture(t, fa3, 8, nil)
	if err := SaveSecret(dirs3, Secret{}); err != nil {
		t.Fatal(err)
	}
	rec3 := r3.RunImpl(context.Background(), "2026-09-14", "tok")
	if rec3.Status != "blocked" || fa3.count() != 0 {
		t.Fatalf("无 key 应 blocked 不拉起: %+v", rec3)
	}
}

// TestRunImplTimeout：单轮预算超时（ctx 传播到 HTTP 请求）→ timeout 留痕。
// blockN=2：第 1 轮正常完成（usage 1000/100 已累计，z1 仍待办触发第 2 轮），
// 第 2 轮首请求阻塞到超时——早退路径 legacy 回填有非零事实可核（F3；若
// 首请求即阻塞，TokensIn/Out 恒 0，同源断言退化为 0==0 无意义）。
func TestRunImplTimeout(t *testing.T) {
	release := make(chan struct{})
	fa := &fakeAnthropic{blockCh: release, blockN: 2}
	r, dirs := newImplFixture(t, fa, 8, nil)
	r.Timeout = 300 * time.Millisecond
	writeSuggest(t, dirs, "tune-suggest-2026-09-14.json",
		`{"date":"2026-09-14","items":[{"id":"z1","title":"t","level":"低","category":"agents","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, dirs, "tune-status-2026-09-14.json", `{"z1":"accepted"}`)
	rec := r.RunImpl(context.Background(), "2026-09-14", "tok")
	close(release) // 放行阻塞的 handler（防 leak）
	if rec.Status != "timeout" {
		t.Fatalf("超时应 timeout: %+v", rec)
	}
	if fa.count() != 2 {
		t.Fatalf("应两次请求（第 1 轮完成+第 2 轮阻塞超时）: %d", fa.count())
	}
	// F3：timeout 早退路径 legacy 字段与新字段同源（非零——第 1 轮 1000/100）。
	if rec.In != rec.TokensIn || rec.Out != rec.TokensOut || rec.Total != rec.In+rec.Out {
		t.Fatalf("timeout 早退 legacy 应与 tokens 同源: %+v", rec)
	}
	if rec.In != 1000 || rec.Out != 100 || rec.Total != 1100 {
		t.Fatalf("timeout 早退 legacy 消耗不符: %+v", rec)
	}
}

// TestRunImplGuardAbort：bash 连续 deny 3 次熔断 → 本轮 failed（fail-
// closed，致命项 6）。数据根=IndexDB 上一级目录（差一级守卫：规则文件
// 放 <root> 而非 <root>/db）。
func TestRunImplGuardAbort(t *testing.T) {
	fa := &fakeAnthropic{resps: []string{fakeBashResp("t1", "echo zz-deny-me")}}
	rules := []guard.UserRule{{ID: "U-901", Kind: guard.RuleKindDeny, Tool: guard.RuleToolBash,
		Pattern: "zz-deny-me", Reason: "测试 deny", Enabled: true, Source: guard.RuleSourceManual}}
	r, dirs := newImplFixture(t, fa, 4, rules)
	writeSuggest(t, dirs, "tune-suggest-2026-09-14.json",
		`{"date":"2026-09-14","items":[{"id":"z1","title":"t","level":"低","category":"agents","evidence":"e","suggestion":"s","ts":"t"}]}`)
	writeSuggest(t, dirs, "tune-status-2026-09-14.json", `{"z1":"accepted"}`)
	rec := r.RunImpl(context.Background(), "2026-09-14", "tok")
	if rec.Status != "failed" || !strings.Contains(rec.Note, "熔断") {
		t.Fatalf("guard 连续拒绝应 failed 熔断: %+v", rec)
	}
	// F3：guard 熔断早退路径 legacy 同源（非零——MaxTurns=4 内 4 次请求各
	// 500/50：第 3 次 deny 后熔断、第 4 轮 MaxTurns 截断，usage 均已累计）。
	if rec.In != rec.TokensIn || rec.Out != rec.TokensOut || rec.Total != rec.In+rec.Out {
		t.Fatalf("guard 熔断早退 legacy 应与 tokens 同源: %+v", rec)
	}
	if rec.In != 2000 || rec.Out != 200 || rec.Total != 2200 {
		t.Fatalf("guard 熔断早退 legacy 消耗不符（4 请求×500/50）: %+v", rec)
	}
	// 工具留痕：3 次 bash 全 error。
	errs := 0
	for _, tc := range rec.ToolLog {
		if tc.Tool == "bash" && tc.IsError {
			errs++
		}
	}
	if errs != 3 {
		t.Fatalf("应有 3 次 bash deny 留痕: %+v", rec.ToolLog)
	}
}

// min 是 Go 1.21+ 内建；本地定义避免依赖版本细节（测试文件专用）。
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
