// ops_test.go：/api/ops/* 端点矩阵（假根 fixture db + 进程内 agent 假
// Anthropic server，零真实环境；key 永不回显/穿越拒绝/run 409/stats 三
// scope/summary ops 聚合/impl 触发链/agent-rule 确定性应用）。
package httpapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zb/internal/ops"
	"zb/internal/store"
)

// fakeAnthropicSrv 是 httpapi 层的假 Messages API server（impl 触发链用，
// 替代已退役的 fake Execer）：恒回 end_turn 文本（无工具调用）；blockCh
// 非 nil 时第 1 次请求阻塞到通道关闭（长跑锁占用窗口模拟）；count 记录
// 请求数；systemAt 取第 n 次请求的 system 段（prompt 契约断言）。
type fakeAnthropicSrv struct {
	mu      sync.Mutex
	n       int
	systems []string
	blockCh chan struct{}
}

func (f *fakeAnthropicSrv) start(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.n++
		n := f.n
		var p struct {
			System string `json:"system"`
		}
		_ = json.Unmarshal(body, &p)
		f.systems = append(f.systems, p.System)
		f.mu.Unlock()
		if n == 1 && f.blockCh != nil {
			<-f.blockCh
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":10}}`))
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (f *fakeAnthropicSrv) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func (f *fakeAnthropicSrv) systemAt(n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n < 1 || n > len(f.systems) {
		return ""
	}
	return f.systems[n-1]
}

// newOpsServer 起带 ops 的测试服务（ZCode fixture 复用 sessions_test 的
// buildZCodeFixture；zkb fixture 库注入 IndexDB——integrate 引擎数据源）。
// 定义目录指向假根 fixture（不触真实 ~/.zcode/agents、~/.agents/skills）。
func newOpsServer(t *testing.T) (*httptest.Server, ops.Dirs, *ops.Runner) {
	t.Helper()
	root := t.TempDir()
	dirs := ops.NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	agentsDir := filepath.Join(root, "agents")
	skillsDir := filepath.Join(root, "skills")
	for d, name := range map[string]string{agentsDir: "coder.md", skillsDir: "SKILL.md"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), []byte("# fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := buildZCodeFixture(t)
	// zkb fixture：db 子目录开库（integrate 引擎 DataDir=所在目录）。
	zkbDir := filepath.Join(root, "zkbdata")
	s, err := store.Open(zkbDir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	// P0-2：预置 config 显式禁用价格刷新——POST /api/ops/run 的 integrate
	// 成功链会走 6c 按缺省源真抓官方价格页（测试零真实外呼）。schedule
	// POST 是读改写保存，该字段在后续 POST 后保留；DefaultConfig 种子与
	// 文件缺席态的 GET 观测值全同（disabled+缺省时刻），缺省断言不受扰。
	seedCfg := ops.DefaultConfig()
	off := ""
	seedCfg.PricingSource = &off
	// RepoDir 钉到假根（测试隔离）：POST /api/ops/run 的 integrate/impl
	// 链会经 DetectRepoDir 盘符扫描 stat 真实仓库根（go.mod/AGENTS.md/
	// tmp 全进 testcache 输入键——仓库任何写入即拖动整包缓存），显式
	// 非空值短路扫描（runner.go DetectRepoDir）。
	seedCfg.RepoDir = root
	if err := ops.SaveConfig(dirs, seedCfg); err != nil {
		t.Fatal(err)
	}
	runner := ops.NewRunner(dirs, dbPath)
	runner.Timeout = 300 * time.Millisecond
	runner.AgentsDir, runner.SkillsDir = agentsDir, skillsDir
	runner.IndexDB = filepath.Join(zkbDir, "zkb-index.db")
	ts := httptest.NewServer(newTestAPITok(t, seedStore(t),
		createTokenFile(t, testToken),
		WithZCodeDB(runner.ZCodeDB), WithOps(dirs, runner)).Handler())
	t.Cleanup(ts.Close)
	return ts, dirs, runner
}

// todayStr 是报告文件名用日期（本地时区）。
func todayStr() string { return time.Now().Format("2006-01-02") }

func TestOpsScheduleGetPost(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)

	// 缺省 GET：disabled、api_key_set=false、last 空；顶层 enabled/time
	// 镜像 integrate 任务；tasks 数组两任务时刻错开。
	code, m := getJSON(t, ts.URL+"/api/ops/schedule")
	if code != 200 {
		t.Fatalf("GET code=%d", code)
	}
	if m["enabled"] != false || m["api_key_set"] != false || m["time"] != ops.DefaultTimeIntegrate {
		t.Fatalf("缺省值不符: %v", m)
	}
	if m["last_run"] != "" || m["last_status"] != "" {
		t.Fatalf("无记录时 last 应空: %v", m)
	}
	tasks, ok := m["tasks"].([]any)
	if !ok || len(tasks) != 3 {
		t.Fatalf("tasks 应为三元素数组（integrate/tune/observe）: %v", m["tasks"])
	}
	itTask, tuTask := tasks[0].(map[string]any), tasks[1].(map[string]any)
	if itTask["name"] != ops.TaskIntegrate || itTask["time"] != ops.DefaultTimeIntegrate ||
		tuTask["name"] != ops.TaskTune || tuTask["time"] != ops.DefaultTimeTune {
		t.Fatalf("tasks 缺省行不符: %v", tasks)
	}
	// observe 默认关：Normalize 恒补 disabled 行（config.go defaultTasks 注释）。
	obTask, ok := tasks[2].(map[string]any)
	if !ok || obTask["name"] != ops.TaskObserve || obTask["enabled"] != false ||
		obTask["time"] != ops.DefaultTimeObserve {
		t.Fatalf("observe 缺省行不符: %v", tasks[2])
	}

	// POST 校验：非法 time 400。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"time": "25:00"}); code != 400 {
		t.Fatalf("非法 time 应 400: %d %v", code, m)
	}
	if code, _ := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"time": "9:30"}); code != 400 {
		t.Fatal("非 HH:MM 补零格式应 400")
	}
	// 合法 POST（带 token；旧客户端顶层 enabled/time → 映射 integrate）。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"enabled": true, "time": "09:30"}); code != 200 ||
		m["enabled"] != true || m["time"] != "09:30" {
		t.Fatalf("POST 应成功: %d %v", code, m)
	}
	cfg, err := ops.LoadConfig(dirs)
	if err != nil {
		t.Fatal(err)
	}
	it := cfg.Task(ops.TaskIntegrate)
	if it == nil || !it.Enabled || it.Time != "09:30" {
		t.Fatalf("顶层 enabled/time 应落 integrate 任务: %+v", cfg.Tasks)
	}
	if tu := cfg.Task(ops.TaskTune); tu == nil || tu.Enabled {
		t.Fatalf("tune 不受顶层字段影响: %+v", cfg.Tasks)
	}
	// 无 token 401。
	if code, _ := doReq(t, "POST", ts.URL+"/api/ops/schedule", "",
		map[string]any{"time": "09:30"}); code != 401 {
		t.Fatalf("无 token 应 401: %d", code)
	}
	// 回读：api_key_set 在设置 key 后翻 true。
	if err := ops.SaveSecret(dirs, ops.Secret{APIKey: "sk-httpapi"}); err != nil {
		t.Fatal(err)
	}
	_, m = getJSON(t, ts.URL+"/api/ops/schedule")
	if m["api_key_set"] != true {
		t.Fatalf("key 设置后 api_key_set 应 true: %v", m)
	}
	// budget_tokens 缺省回显（Normalize 后 500000，int64 经 JSON 为 float）。
	if m["budget_tokens"] != float64(ops.DefaultConfig().BudgetTokens) {
		t.Fatalf("缺省 budget_tokens 应 %d: %v", ops.DefaultConfig().BudgetTokens, m["budget_tokens"])
	}
	if _, has := m["zcode_cli"]; has {
		t.Fatal("zcode_cli 字段已退役，不应再回显")
	}

	// F4：POST 响应派生字段必须与 GET 完全一致（api_key_set/last_run/
	// last_status 共用装配重算——修前 POST 只回 scheduleConfigJSON，派生
	// 字段恒 false/空，已配 key/有记录的状态假象）。key 已在上文落盘，
	// 再补一条 run 使 last_run/last_status 有非空事实。
	if err := ops.AppendRun(dirs, ops.Run{Task: ops.TaskIntegrate, Date: todayStr(),
		Started: "2026-09-14 08:00:00", Finished: "2026-09-14 08:01:00",
		Status: "success"}); err != nil {
		t.Fatal(err)
	}
	code, m = doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"time": "10:30"})
	if code != 200 {
		t.Fatalf("POST code=%d", code)
	}
	_, gm := getJSON(t, ts.URL+"/api/ops/schedule")
	for _, k := range []string{"api_key_set", "last_run", "last_status"} {
		if m[k] != gm[k] {
			t.Fatalf("POST 响应派生字段 %s 应与 GET 一致: post=%v get=%v", k, m[k], gm[k])
		}
	}
	if m["api_key_set"] != true || m["last_run"] != "2026-09-14 08:00:00" ||
		m["last_status"] != "success" {
		t.Fatalf("派生字段应反映已配 key+已有 run: post=%v get=%v", m, gm)
	}
}

// TestOpsSchedulePartialUpdateNewFields 锁定 T1 新字段（O1/O2/O3/O4）的
// 部分更新语义：POST 只改提及字段→落盘→GET 回显口径一致（Normalize 后），
// 未提及字段保持旧值；api_key 脱敏不受新字段影响。
func TestOpsSchedulePartialUpdateNewFields(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)

	// 第一次 POST：五个新字段全提交（不含 enabled/time/api_key）。
	code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken, map[string]any{
		"model":            "glm-partial-test",
		"max_turns":        7,
		"budget_tokens":    123456,
		"disallowed_tools": []string{"AskUserQuestion", "WebSearch"},
		"repo_dir":         `F:/repo/partial`,
	})
	if code != 200 {
		t.Fatalf("POST code=%d %v", code, m)
	}
	// 部分更新：未提及的 enabled/time 保持缺省（镜像 integrate 缺省时刻）。
	if m["enabled"] != false || m["time"] != ops.DefaultTimeIntegrate {
		t.Fatalf("部分更新不应动 enabled/time: %v", m)
	}
	// 响应即回显口径：normalize 后原样（非零非空值不回落）。
	if m["model"] != "glm-partial-test" || m["max_turns"] != float64(7) || m["budget_tokens"] != float64(123456) {
		t.Fatalf("回显 model/max_turns/budget_tokens 不符: %v", m)
	}
	if m["repo_dir"] != `F:/repo/partial` {
		t.Fatalf("回显 repo_dir 不符: %v", m)
	}
	if dt, ok := m["disallowed_tools"].([]any); !ok || len(dt) != 2 ||
		dt[0] != "AskUserQuestion" || dt[1] != "WebSearch" {
		t.Fatalf("回显 disallowed_tools 不符: %v", m["disallowed_tools"])
	}

	// 落盘核对：文件本体与回显一致。
	cfg, err := ops.LoadConfig(dirs)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "glm-partial-test" || cfg.MaxTurns != 7 || cfg.BudgetTokens != 123456 ||
		cfg.RepoDir != `F:/repo/partial` || len(cfg.DisallowedTools) != 2 ||
		cfg.DisallowedTools[1] != "WebSearch" {
		t.Fatalf("落盘不符: %+v", cfg)
	}

	// GET 独立回显：与 POST 响应同口径。
	_, m = getJSON(t, ts.URL+"/api/ops/schedule")
	if m["model"] != "glm-partial-test" || m["max_turns"] != float64(7) ||
		m["budget_tokens"] != float64(123456) || m["repo_dir"] != `F:/repo/partial` {
		t.Fatalf("GET 回显与落盘不一致: %v", m)
	}

	// 非法 budget_tokens 负值 400。
	if code, _ := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"budget_tokens": -1}); code != 400 {
		t.Fatal("负 budget_tokens 应 400")
	}

	// 第二次部分更新只提交 max_turns=0：恢复缺省 40，其余新字段保持。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"max_turns": 0}); code != 200 || m["max_turns"] != float64(ops.DefaultMaxTurns) {
		t.Fatalf("max_turns=0 应回落缺省 %d: %d %v", ops.DefaultMaxTurns, code, m)
	}
	if m["model"] != "glm-partial-test" || m["budget_tokens"] != float64(123456) {
		t.Fatalf("max_turns 重置不应连带清空其他字段: %v", m)
	}

	// api_key 脱敏不受新字段影响：设置 key 后 GET 全响应体无明文。
	if err := ops.SaveSecret(dirs, ops.Secret{APIKey: "sk-partial-xyz"}); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(ts.URL + "/api/ops/schedule")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "sk-partial-xyz") {
		t.Fatal("GET schedule 泄漏 api_key 明文")
	}
	if _, exists := m["api_key"]; exists {
		t.Fatal("schedule 回显不应含 api_key 键")
	}
}

// TestOpsScheduleTasksPost：POST tasks 数组按 name 匹配更新 enabled/time
// （未知 name 400、元素非法 time 400）；GET tasks 与落盘一致、顶层镜像
// 跟随 integrate。
func TestOpsScheduleTasksPost(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	// 未知任务名 400（整批拒绝，不留半应用状态）。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"tasks": []map[string]any{
			{"name": "bogus", "enabled": true},
		}}); code != 400 {
		t.Fatalf("未知任务名应 400: %d %v", code, m)
	}
	// tasks 元素非法 time 400。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"tasks": []map[string]any{
			{"name": ops.TaskTune, "enabled": true, "time": "24:99"},
		}}); code != 400 {
		t.Fatalf("任务非法 time 应 400: %d %v", code, m)
	}
	// 合法更新：tune 开启+改时刻；integrate 只改时刻（enabled 部分更新语义）。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"tasks": []map[string]any{
			{"name": ops.TaskTune, "enabled": true, "time": "22:15"},
			{"name": ops.TaskIntegrate, "time": "08:05"},
		}}); code != 200 {
		t.Fatalf("tasks 更新应成功: %d %v", code, m)
	} else {
		tasks := m["tasks"].([]any)
		it, tu := tasks[0].(map[string]any), tasks[1].(map[string]any)
		if it["enabled"] != false || it["time"] != "08:05" ||
			tu["enabled"] != true || tu["time"] != "22:15" {
			t.Fatalf("回显 tasks 不符: %v", tasks)
		}
		if m["enabled"] != false || m["time"] != "08:05" {
			t.Fatalf("顶层镜像应跟随 integrate: %v", m)
		}
	}
	// 落盘核对。
	cfg, err := ops.LoadConfig(dirs)
	if err != nil {
		t.Fatal(err)
	}
	if tu := cfg.Task(ops.TaskTune); tu == nil || !tu.Enabled || tu.Time != "22:15" {
		t.Fatalf("tune 落盘不符: %+v", cfg.Tasks)
	}
	if it := cfg.Task(ops.TaskIntegrate); it == nil || it.Enabled || it.Time != "08:05" {
		t.Fatalf("integrate 落盘不符（未提及 enabled 保持 false）: %+v", cfg.Tasks)
	}
	// GET 独立回显同口径。
	_, m := getJSON(t, ts.URL+"/api/ops/schedule")
	tasks := m["tasks"].([]any)
	if tu := tasks[1].(map[string]any); tu["enabled"] != true || tu["time"] != "22:15" {
		t.Fatalf("GET tasks 回显不符: %v", tasks)
	}
	// 顶层与 tasks 同 POST：tasks 后应用可覆盖顶层（旧客户端字段是缺省入口）。
	pcode, pm := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"enabled": false, "time": "09:00",
			"tasks": []map[string]any{{"name": ops.TaskIntegrate, "enabled": true}}})
	if pcode != 200 {
		t.Fatalf("混合 POST 应成功: %d %v", pcode, pm)
	}
	if pm["enabled"] != true || pm["time"] != "09:00" {
		t.Fatalf("tasks 应后应用覆盖顶层: %v", pm)
	}
	// 混合 POST 后 GET 复核（落盘生效）。
	_, m2 := getJSON(t, ts.URL+"/api/ops/schedule")
	if m2["enabled"] != true || m2["time"] != "09:00" {
		t.Fatalf("GET 应反映混合 POST 结果: %v", m2)
	}
	if tu := m2["tasks"].([]any)[1].(map[string]any); tu["enabled"] != true || tu["time"] != "22:15" {
		t.Fatalf("tune 不受 integrate 混合 POST 影响: %v", tu)
	}
}

// TestOpsRunTaskParam：POST /api/ops/run body 可选 task——integrate/tune
// 均确定性引擎零 key 触发（无 key 也 accepted 且落 runs，本改造关键语义）、
// 未知 400、缺省/空 body 走 integrate。
func TestOpsRunTaskParam(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	// 无 key：tune accepted 且真实触发（确定性引擎零 key 照跑）。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/run", testToken,
		map[string]any{"task": ops.TaskTune}); code != 200 || m["task"] != ops.TaskTune {
		t.Fatalf("tune 应 accepted（无 key）: %d %v", code, m)
	}
	waitFor(t, 3*time.Second, func() bool {
		for _, rec := range mustRuns(t, dirs) {
			if rec.Task == ops.TaskTune && rec.Status == "success" {
				return true
			}
		}
		return false
	})
	if code, _ := doReq(t, "POST", ts.URL+"/api/ops/run", testToken,
		map[string]any{"task": "bogus"}); code != 400 {
		t.Fatal("未知任务应 400")
	}
	// 单坑互斥：第一次 run 结束（记录落盘、占坑复位）后再触发第二次——
	// 紧连着发会被 Running 409（互斥语义正确，非本用例断言目标）。
	var code int
	waitFor(t, 2*time.Second, func() bool {
		code, _ = doReq(t, "POST", ts.URL+"/api/ops/run", testToken, nil)
		return code != http.StatusConflict
	})
	if code != 200 {
		t.Fatal("无 body 应按缺省 integrate accepted")
	}
	waitFor(t, time.Second, func() bool {
		return len(mustRuns(t, dirs)) >= 2
	})
	for _, rec := range mustRuns(t, dirs) {
		if rec.Task != ops.TaskIntegrate && rec.Task != ops.TaskTune {
			t.Fatalf("手动触发落盘 task 不符: %+v", rec)
		}
	}
}

// mustRuns 读 runs（读失败 Fatal——测试前置断言）。
func mustRuns(t *testing.T, dirs ops.Dirs) []ops.Run {
	t.Helper()
	runs, err := ops.ListRuns(dirs)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// TestOpsReportsTaskFilter：报告文件名 <task>-<date>.html 解析（旧
// <date>.html 归 integrate）、task 字段回显、?task= 过滤与非法值 400、
// 本体端点对任务前缀文件名的兼容探测。
func TestOpsReportsTaskFilter(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dirs.Reports, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(ops.TaskIntegrate+"-2026-09-10.html", "<html><head><title>integrate 日报</title></head></html>")
	write(ops.TaskTune+"-2026-09-10.html", "<html><head><title>tune 调优</title></head></html>")
	write("2026-09-09.html", "<html>旧格式报告</html>") // M1 前产物
	// runs pills 按任务+日期匹配：旧 run 行（无 task）挂旧格式文件。
	if err := ops.AppendRun(dirs, ops.Run{Date: "2026-09-09", Started: "2026-09-09 10:00:02",
		Status: "success", Total: 42}); err != nil {
		t.Fatal(err)
	}
	if err := ops.AppendRun(dirs, ops.Run{Task: ops.TaskTune, Date: "2026-09-10",
		Started: "2026-09-10 21:30:02", Status: "failed", Note: "tune task not implemented yet"}); err != nil {
		t.Fatal(err)
	}
	// 全量：3 条，task 字段正确（旧文件归 integrate），同日 task 名序稳定
	// （响应是顶层数组，直读原始 body 断言）。
	resp, _ := http.Get(ts.URL + "/api/ops/reports")
	if resp.StatusCode != 200 {
		t.Fatalf("reports code=%d", resp.StatusCode)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	s := string(data)
	for _, want := range []string{
		`"task":"integrate"`,
		`"task":"tune"`,
		`"title":"integrate 日报"`,
		`"title":"tune 调优"`,
		`"file":"reports/` + ops.TaskIntegrate + `-2026-09-10.html"`,
		`"file":"reports/2026-09-09.html"`, // 旧格式原样
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("reports 列表应含 %s:\n%s", want, s)
		}
	}
	// 旧格式文件 task 归 integrate + 挂旧 run pill。
	if !strings.Contains(s, `"date":"2026-09-09","task":"integrate"`) &&
		!strings.Contains(s, `"task":"integrate","date":"2026-09-09"`) {
		t.Fatalf("旧格式文件应归 integrate:\n%s", s)
	}
	// ?task=tune 过滤。
	resp, _ = http.Get(ts.URL + "/api/ops/reports?task=" + ops.TaskTune)
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(data), "tune 调优") ||
		strings.Contains(string(data), "integrate 日报") || strings.Contains(string(data), "2026-09-09") {
		t.Fatalf("?task=tune 应只剩 tune: %d %s", resp.StatusCode, data)
	}
	// ?task 非法 400。
	if code, _ := getJSON(t, ts.URL+"/api/ops/reports?task=bogus"); code != 400 {
		t.Fatal("非法 task 应 400")
	}
	// 本体端点：date 路由兼容任务前缀文件（integrate 优先）与旧格式文件。
	for date, want := range map[string]string{
		"2026-09-10": "integrate 日报", // integrate-<date>.html
		"2026-09-09": "旧格式报告",        // 旧 <date>.html
	} {
		resp, _ := http.Get(ts.URL + "/api/ops/reports/" + date)
		data, _ := io.ReadAll(resp.Body)
		ct := resp.Header.Get("Content-Type")
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(data), want) ||
			ct != "text/html; charset=utf-8" {
			t.Fatalf("本体 %s 应返回 %s: %d %s", date, want, resp.StatusCode, data)
		}
	}
	// D2a：?task=tune 探测 tune-<date>.html；同日双任务各自取本体；
	// 非法 task 400；tune 无该日期文件 404（旧平铺名只归 integrate）。
	resp, _ = http.Get(ts.URL + "/api/ops/reports/2026-09-10?task=" + ops.TaskTune)
	data, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(data), "tune 调优") {
		t.Fatalf("?task=tune 应返回 tune 本体: %d %s", resp.StatusCode, data)
	}
	if code, _ := getJSON(t, ts.URL+"/api/ops/reports/2026-09-10?task=bogus"); code != 400 {
		t.Fatal("本体端点非法 task 应 400")
	}
	// tune 探测不回落旧平铺名（2026-09-09 只有旧格式文件）。
	if code, _ := getJSON(t, ts.URL+"/api/ops/reports/2026-09-09?task="+ops.TaskTune); code != 404 {
		t.Fatal("?task=tune 无 tune 文件应 404（不回落旧平铺名）")
	}
}

func TestOpsAPIKeyNeverEchoed(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	// 空 key 400。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/apikey", testToken,
		map[string]any{"api_key": "  "}); code != 400 || m["api_key_set"] != nil {
		t.Fatalf("空 key 应 400: %d %v", code, m)
	}
	// 正常落盘：响应只有 api_key_set 布尔。
	code, m := doReq(t, "POST", ts.URL+"/api/ops/apikey", testToken,
		map[string]any{"api_key": "sk-secret-xyz"})
	if code != 200 || m["api_key_set"] != true {
		t.Fatalf("apikey 应成功: %d %v", code, m)
	}
	raw, _ := os.ReadFile(filepath.Join(dirs.Root, "secret.json"))
	if !strings.Contains(string(raw), "sk-secret-xyz") {
		t.Fatal("secret.json 应含 key（落盘本体）")
	}
	// 全部 GET 端点不回显 key（schedule/summary/reports）。
	for _, path := range []string{"/api/ops/schedule", "/api/ops/summary", "/api/ops/reports"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.Contains(string(body), "sk-secret-xyz") {
			t.Fatalf("GET %s 泄漏 key", path)
		}
	}
}

// TestOpsRunAcceptedNoKey：无 key 手动触发 integrate 也 accepted 且成功
// （确定性引擎零 key——api_key 仅 impl 需要，本改造关键语义）。
func TestOpsRunAcceptedNoKey(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/run", testToken, nil); code != 200 || m["started"] != true {
		t.Fatalf("无 key 应 accepted: %d %v", code, m)
	}
	// 窗口 5s+判空防护：全量并行负载下 integrate 落盘可超 3s（2026-11-11 全量
	// 偶发 index[-1] panic 根因），空切片直接 panic 无诊断信息。
	waitFor(t, 5*time.Second, func() bool {
		runs, _ := ops.ListRuns(dirs)
		return len(runs) >= 1 && runs[len(runs)-1].Status == "success"
	})
	runs, _ := ops.ListRuns(dirs)
	if len(runs) == 0 {
		t.Fatalf("5s 内无 runs 落盘（integrate 未完成），环境慢或回归")
	}
	if runs[len(runs)-1].Status != "success" || runs[len(runs)-1].Total != 0 {
		t.Fatalf("确定性 integrate 应 success 零消耗: %+v", runs[len(runs)-1])
	}
}

// TestOpsRun409SameRunner 已删除：确定性引擎毫秒级完成，无可靠窗口制造
// Running 状态（Execer 注入点退役）；conflict 语义由 ops 包
// TestRunnerConcurrentGuard 直测（Run→conflict 不落 runs），handler 侧
// Running()→409 映射仅 3 行直查。

func TestOpsReportsEndpoints(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	// 空目录 → 顶层 JSON 数组 []（非 null、非 {reports:...} 包装）。
	resp, _ := http.Get(ts.URL + "/api/ops/reports")
	if resp.StatusCode != 200 {
		t.Fatalf("reports code=%d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("空 reports 应 []: %s", body)
	}
	// 放两份报告（含 <title>）+ 一份非法命名（应被忽略）。
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dirs.Reports, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("2026-09-10.html", "<html><head><title>会话整理日报</title></head></html>")
	write("2026-09-09.html", "<html>无标题报告</html>")
	write("notes.txt", "junk")
	resp, _ = http.Get(ts.URL + "/api/ops/reports")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"date":"2026-09-10"`) ||
		!strings.Contains(string(body), `"title":"会话整理日报"`) ||
		!strings.Contains(string(body), `"title":"2026-09-09"`) ||
		strings.Contains(string(body), "notes.txt") {
		t.Fatalf("报告列表不符: %s", body)
	}
	// 降序：09-10 在 09-09 之前。
	if strings.Index(string(body), "2026-09-10") > strings.Index(string(body), "2026-09-09") {
		t.Fatalf("应按 date 降序: %s", body)
	}
	// 本体：text/html 直出 + CSP（报告契约内联 CSS 禁外链禁脚本——P1-2）。
	resp, _ = http.Get(ts.URL + "/api/ops/reports/2026-09-10")
	body, _ = io.ReadAll(resp.Body)
	ct := resp.Header.Get("Content-Type")
	csp := resp.Header.Get("Content-Security-Policy")
	resp.Body.Close()
	if resp.StatusCode != 200 || ct != "text/html; charset=utf-8" ||
		!strings.Contains(string(body), "会话整理日报") {
		t.Fatalf("报告本体不符: code=%d ct=%s", resp.StatusCode, ct)
	}
	if csp != "default-src 'none'; style-src 'unsafe-inline'" {
		t.Fatalf("报告本体应带 CSP 头: %q", csp)
	}
	// 穿越/非法日期：400/404。
	for _, bad := range []string{"..%2F..%2Fetc", "20260910", "abc-def-gh", "2026-09-10.html"} {
		resp, _ := http.Get(ts.URL + "/api/ops/reports/" + bad)
		resp.Body.Close()
		if resp.StatusCode != 400 && resp.StatusCode != 404 {
			t.Fatalf("非法 date %q 应 400/404: %d", bad, resp.StatusCode)
		}
	}
	// 不存在的合法日期 404。
	resp, _ = http.Get(ts.URL + "/api/ops/reports/2020-01-01")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("不存在应 404: %d", resp.StatusCode)
	}
}

func TestOpsStatsScopes(t *testing.T) {
	t.Parallel()
	ts, _, _ := newOpsServer(t)
	// session scope：fixture 基准日 fxD9 动态=昨天（v9），恒在全库窗口
	// （v10：起点=MIN(started_at)）内——3 个 usage 会话稳定出现。断言：形状
	// （scope/rows）+ 新字段值域；截断/跨日合并/全库窗口等深度契约由
	// TestOpsStatsSessionMerge / TestOpsStatsFullLibraryWindow 专项覆盖。
	code, m := getJSON(t, ts.URL+"/api/ops/stats?scope=session")
	if code != 200 || m["scope"] != "session" {
		t.Fatalf("session scope: %d %v", code, m)
	}
	if _, ok := m["rows"].([]any); !ok {
		t.Fatalf("rows 应为数组: %v", m)
	}
	// v9 合并表新字段：directory/models/first_date/last_date/last_ts（v15 增
	// first_ts）恒在行形状里（零值也输出）；有数据的行再核值域——last_ts>0 且
	// first_date ≤ last_date（ISO 日期字典序可比）、models 为数组、
	// last_ts 降序。
	for _, ri := range m["rows"].([]any) {
		row := ri.(map[string]any)
		for _, k := range []string{"directory", "models", "first_date", "last_date", "last_ts", "first_ts"} {
			if _, ok := row[k]; !ok {
				t.Fatalf("session 行缺新字段 %q: %v", k, row)
			}
		}
		if _, ok := row["models"].([]any); !ok {
			t.Fatalf("session 行 models 应为数组: %v", row)
		}
		ld, _ := row["last_date"].(string)
		fd, _ := row["first_date"].(string)
		if ld != "" {
			if row["last_ts"].(float64) <= 0 {
				t.Fatalf("有 last_date 的行 last_ts 应>0: %v", row)
			}
			// v15 first_ts：窗口内首条请求真时刻（毫秒）；有 usage 行
			// （requests>0）的会话恒>0；仅 tool 错误无请求行的会话合法为 0
			// （前端 fail-open 不显时间小字）。
			if row["requests"].(float64) > 0 && row["first_ts"].(float64) <= 0 {
				t.Fatalf("有请求行的 first_ts 应>0: %v", row)
			}
			if fd == "" || fd > ld {
				t.Fatalf("first_date 应≤last_date: %v", row)
			}
		}
	}
	sessRows := m["rows"].([]any)
	for i := 1; i < len(sessRows); i++ {
		a := sessRows[i-1].(map[string]any)["last_ts"].(float64)
		b := sessRows[i].(map[string]any)["last_ts"].(float64)
		if a < b {
			t.Fatalf("session 行应 last_ts 降序: %v < %v", a, b)
		}
	}
	// day scope。
	code, m = getJSON(t, ts.URL+"/api/ops/stats?scope=day")
	if code != 200 || m["scope"] != "day" {
		t.Fatalf("day scope: %d %v", code, m)
	}
	// all scope：全库单行（fixture 恒有数据）。
	code, m = getJSON(t, ts.URL+"/api/ops/stats?scope=all")
	if code != 200 || m["scope"] != "all" {
		t.Fatalf("all scope: %d %v", code, m)
	}
	rows := m["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("all 应单行: %d", len(rows))
	}
	row := rows[0].(map[string]any)
	// fixture input 总额：3×900K+50K+10K+1M+20K+250K = 4.03M（幻影剔除
	// 不影响 /api/ops/stats 的 all 行——LibraryTotals 是计费口径全量）。
	if int64(row["in"].(float64)) != 4_030_000 {
		t.Fatalf("all in 应 4030000: %v", row["in"])
	}
	if row["requests"].(float64) != 8 { // bg0-3 + ph0-2 + su0 = 8 行
		t.Fatalf("all requests 应 8: %v", row["requests"])
	}
	if row["sessions"].(float64) != 3 { // DISTINCT session_id（err 会话无 usage 行不计）
		t.Fatalf("all sessions 应 3: %v", row["sessions"])
	}
	if row["errors"].(float64) != 1 { // tool_usage 主源计数（part 补充不进 all 行口径）
		t.Fatalf("all errors 应 1: %v", row["errors"])
	}
	if _, ok := row["notes"].([]any); !ok {
		t.Fatalf("notes 应为数组: %v", row["notes"])
	}
	// 非法 scope 400。
	if code, _ := getJSON(t, ts.URL+"/api/ops/stats?scope=bogus"); code != 400 {
		t.Fatal("非法 scope 应 400")
	}
	// 缺省 scope=session。
	if code, m := getJSON(t, ts.URL+"/api/ops/stats"); code != 200 || m["scope"] != "session" {
		t.Fatalf("缺省 scope: %d %v", code, m)
	}
}

// buildStatsMergeFixture 建 30 会话 mini ZCode db（v9 合并表验收专用，
// 吸收 tester tmp/sessmerge-verify 思路）：today-1 22 个 + today-3 8 个
// sid（其中 2 个跨日，同 sid 两日各一行且换模型）；3 项目（含空串）×
// 3 模型；5 会话带 tool_usage 错误。表结构与 buildZCodeFixture 对齐。
func buildStatsMergeFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	exec(`CREATE TABLE model_usage(
		id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
		session_id TEXT, model_id TEXT, started_at INTEGER,
		input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
		cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
		turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`)
	exec(`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`)
	exec(`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`)
	exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`)
	exec(`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
		tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
		exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`)
	must := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("插入 %q: %v", q, err)
		}
	}
	mu := func(id, sid, model string, ts time.Time, in, out, cr int64) {
		must(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, 1, sid, model, ts.UnixMilli(), in, out, cr, 0, 0, "t_"+id, "completed", nil, nil)
	}
	addSess := func(id, title, dir string, ts time.Time) {
		must(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			id, title, "C:/w", dir, ts.UnixMilli())
	}
	tuErr := func(id, sid string, ts time.Time) {
		must(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,
			status,started_at,exit_code,error_type,error_code,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, sid, "t_"+id, "call_"+id, "Read", "error", ts.UnixMilli(), 1, "String", nil,
			"File has not been read yet. (F:/x.go)")
	}
	dayAt := func(daysAgo, h, m int) time.Time {
		return fxDay(daysAgo).Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	// today-1：22 会话，3 项目（含空串）/3 模型轮转，i%5==0 带错误。
	dirs := []string{"F:/code/proj", "F:/other/proj", ""}
	models := []string{"GLM-5.3", "GLM-5.3-Flash", "deepseek-chat"}
	for i := 0; i < 22; i++ {
		sid := fmt.Sprintf("s_d1_%02d", i)
		addSess(sid, "标题"+sid, dirs[i%3], dayAt(1, 9, 0))
		mu("m_"+sid, sid, models[i%3], dayAt(1, 10, i%60), int64(10000+i*1000), 500, 9000)
		if i%5 == 0 {
			tuErr("tu_"+sid, sid, dayAt(1, 10, i%60))
		}
	}
	// today-3：6 独立会话（项目 proj、模型 GLM-5.3）。
	for i := 0; i < 6; i++ {
		sid := fmt.Sprintf("s_d3_%02d", i)
		addSess(sid, "标题"+sid, "F:/code/proj", dayAt(3, 9, 0))
		mu("a_"+sid, sid, "GLM-5.3", dayAt(3, 11, i), 20000, 300, 18000)
	}
	// 2 个跨日会话：today-3 与 today-1 各一行（同 sid），today-1 行换模型。
	for i := 0; i < 2; i++ {
		sid := fmt.Sprintf("s_x_%d", i)
		addSess(sid, "跨日会话"+sid, "F:/code/proj", dayAt(3, 8, 0))
		mu("x1_"+sid, sid, "GLM-5.3", dayAt(3, 8, 30), 30000, 400, 28000)
		mu("x2_"+sid, sid, "deepseek-chat", dayAt(1, 8, 45), 12000, 600, 10000)
	}
	return path
}

// TestOpsStatsSessionMerge 是 v9 合并表深度契约：截断放开（30 行>20 全量
// 返回）、跨日合并（sessions=2/首末日期/双模型）、directory 透传（含空串
// 未知项目）、errors>0 行存在（errFilter 前端契约依赖）、默认序 last_ts
// 降序。日期动态（today-1/today-3），无时间炸弹。
func TestOpsStatsSessionMerge(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildStatsMergeFixture(t))).Handler())
	t.Cleanup(ts.Close)

	code, m := getJSON(t, ts.URL+"/api/ops/stats?scope=session")
	if code != 200 || m["scope"] != "session" {
		t.Fatalf("session scope: %d %v", code, m)
	}
	rows, _ := m["rows"].([]any)
	// 截断放开：30 sid（跨日 sid 合并仍 1 行）全量返回（>20 且 ≤2000）。
	if len(rows) != 30 {
		t.Fatalf("行数=%d 应 30（22+6+2 sid，跨日 sid 合并 1 行；截断未放开则 ≤20）", len(rows))
	}
	var errRows, dirEmpty, dirOther int
	modelSet := map[string]bool{}
	lastTS := int64(1) << 62
	for _, ri := range rows {
		r := ri.(map[string]any)
		if r["errors"].(float64) > 0 {
			errRows++
		}
		switch r["directory"] {
		case "":
			dirEmpty++
		case "F:/other/proj":
			dirOther++
		}
		for _, mm := range r["models"].([]any) {
			modelSet[mm.(string)] = true
		}
		if ts := int64(r["last_ts"].(float64)); ts > lastTS {
			t.Fatalf("last_ts 降序破坏: %d > %d", ts, lastTS)
		} else {
			lastTS = ts
		}
	}
	if errRows == 0 || dirEmpty == 0 || dirOther == 0 {
		t.Fatalf("fixture 注入未生效: errRows=%d dirEmpty=%d dirOther=%d", errRows, dirEmpty, dirOther)
	}
	for _, want := range []string{"GLM-5.3", "GLM-5.3-Flash", "deepseek-chat"} {
		if !modelSet[want] {
			t.Fatalf("models 缺 %s: %v", want, modelSet)
		}
	}
	// 跨日会话：sessions=2、first=today-3、last=today-1、双模型。
	byKey := map[string]map[string]any{}
	for _, ri := range rows {
		r := ri.(map[string]any)
		byKey[r["key"].(string)] = r
	}
	for _, xid := range []string{"s_x_0", "s_x_1"} {
		r, ok := byKey[xid]
		if !ok {
			t.Fatalf("跨日会话 %s 未出现", xid)
		}
		if r["sessions"].(float64) != 2 {
			t.Fatalf("跨日会话 %s sessions=%v 应 2", xid, r["sessions"])
		}
		if want := fxDay(3).Format("2006-01-02"); r["first_date"] != want {
			t.Fatalf("跨日会话 %s first_date=%v 应 %s", xid, r["first_date"], want)
		}
		if want := fxDay(1).Format("2006-01-02"); r["last_date"] != want {
			t.Fatalf("跨日会话 %s last_date=%v 应 %s", xid, r["last_date"], want)
		}
		if len(r["models"].([]any)) != 2 {
			t.Fatalf("跨日会话 %s models=%v 应 2 模型", xid, r["models"])
		}
	}
}

// buildStatsLibFixture 建 v10 全库窗口验收 mini db：schema 与
// buildStatsMergeFixture 对齐；oldDays>0 时插 1 个该天数前的会话
// （s_old）+1 个昨日会话（s_cur），oldDays<=0 时只建表不插数据
// （model_usage 无行——fail-open 回退用）。
func buildStatsLibFixture(t *testing.T, oldDays int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE model_usage(
			id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
			session_id TEXT, model_id TEXT, started_at INTEGER,
			input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
			cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
			turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`,
		`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`,
		`CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
			tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
			exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	if oldDays <= 0 {
		return path
	}
	ins := func(id, sid string, ts time.Time, in int64) {
		_, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, "req_"+id, 1, sid, "GLM-5.3", ts.UnixMilli(), in, 500, 9000, 0, 0, "t_"+id, "completed", nil, nil)
		if err != nil {
			t.Fatalf("插入 %s: %v", id, err)
		}
	}
	for _, s := range []struct {
		sid, title string
		ts         time.Time
		in         int64
	}{
		{"s_old", "全库起点会话", fxDay(oldDays).Add(11 * time.Hour), 15000},
		{"s_cur", "近日会话", fxDay(1).Add(20 * time.Hour), 25000},
	} {
		if _, err := db.Exec(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			s.sid, s.title, "C:/w", "F:/code/proj", s.ts.UnixMilli()); err != nil {
			t.Fatalf("插入 session %s: %v", s.sid, err)
		}
		ins("m_"+s.sid, s.sid, s.ts, s.in)
	}
	return path
}

// TestOpsStatsFullLibraryWindow 是 v10 全库窗口契约：起点=ZCode db
// MIN(started_at) 所在日。40 天前 > 旧 7 天窗口与 fail-open 回退 30 天
// （双重防御——任一旧口径回归此断言即红），该会话必须出现在 session 行；
// day 视图不受影响（仍近 7 天）；响应 window 标注="full"。
func TestOpsStatsFullLibraryWindow(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildStatsLibFixture(t, 40))).Handler())
	t.Cleanup(ts.Close)

	code, m := getJSON(t, ts.URL+"/api/ops/stats?scope=session")
	if code != 200 || m["scope"] != "session" {
		t.Fatalf("session scope: %d %v", code, m)
	}
	if m["window"] != "full" {
		t.Fatalf("window=%v 应 full", m["window"])
	}
	rows, _ := m["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("行数=%d 应 2（s_old+s_cur 全库全量）", len(rows))
	}
	oldSeen := false
	for _, ri := range rows {
		r := ri.(map[string]any)
		if r["key"] == "s_old" && r["last_date"] == fxDay(40).Format("2006-01-02") {
			oldSeen = true
		}
	}
	if !oldSeen {
		t.Fatalf("40 天前的 s_old 未出现（窗口未全库化）: %v", rows)
	}
	// day 视图保持近 7 天：40 天前不入行。
	code, m = getJSON(t, ts.URL+"/api/ops/stats?scope=day")
	if code != 200 {
		t.Fatalf("day scope: %d", code)
	}
	if _, has := m["window"]; has {
		t.Fatalf("day 视图不应带 window 标注: %v", m["window"])
	}
	for _, ri := range m["rows"].([]any) {
		if ri.(map[string]any)["key"] == fxDay(40).Format("2006-01-02") {
			t.Fatal("day 视图应保持近 7 天，40 天前不应出现")
		}
	}
}

// buildStatsPagesFixture 建 v11 分段读验收 mini db：n 个单日会话
// （s_p_01..s_p_n，第 i 个活跃于 i 天前）——last_ts 严格互异且与 sid
// 字典序同向，排序 LastTS↓ 唯一确定（跨段一致性断言的前提）。schema
// 与 buildStatsLibFixture 对齐。
func buildStatsPagesFixture(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE model_usage(
			id TEXT PRIMARY KEY, logical_request_id TEXT, attempt_index INTEGER,
			session_id TEXT, model_id TEXT, started_at INTEGER,
			input_tokens INTEGER, output_tokens INTEGER, cache_read_input_tokens INTEGER,
			cache_creation_input_tokens INTEGER, reasoning_tokens INTEGER,
			turn_id TEXT, status TEXT, error_type TEXT, error_message TEXT)`,
		`CREATE TABLE session(id TEXT PRIMARY KEY, title TEXT, path TEXT, directory TEXT, time_created INTEGER)`,
		`CREATE TABLE message(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT)`,
		`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, turn_id TEXT,
			tool_call_id TEXT, tool_name TEXT, status TEXT, started_at INTEGER,
			exit_code INTEGER, error_type TEXT, error_code TEXT, error_message TEXT)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("建表: %v", err)
		}
	}
	for i := 1; i <= n; i++ {
		sid := fmt.Sprintf("s_p_%02d", i)
		ts := fxDay(i).Add(11 * time.Hour)
		if _, err := db.Exec(`INSERT INTO session(id,title,path,directory,time_created) VALUES(?,?,?,?,?)`,
			sid, "分页会话"+sid, "C:/w", "F:/code/proj", ts.UnixMilli()); err != nil {
			t.Fatalf("插入 session %s: %v", sid, err)
		}
		if _, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
			model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
			cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			"m_"+sid, "req_"+sid, 1, sid, "GLM-5.3", ts.UnixMilli(), int64(1000*i), 500, 9000, 0, 0,
			"t_"+sid, "completed", nil, nil); err != nil {
			t.Fatalf("插入 %s: %v", sid, err)
		}
	}
	return path
}

// statKeys 从 stats 响应按序抽行 key（分段拼接断言用）。
func statKeys(t *testing.T, m map[string]any) []string {
	t.Helper()
	rows, _ := m["rows"].([]any)
	out := make([]string, 0, len(rows))
	for _, ri := range rows {
		out = append(out, ri.(map[string]any)["key"].(string))
	}
	return out
}

// TestOpsStatsSessionPagination 是 v11 分段读契约：不传 limit=全量无截断
// 且 total=全量行数；limit>0 切 [offset,offset+limit) 且 total 恒全量；
// offset 超出末尾=空段；多段拼接（limit=3 循环）=全量且顺序一致；offset<0
// 归 0；limit 解析失败=不分段；day 视图不带 total 不分段。
func TestOpsStatsSessionPagination(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildStatsPagesFixture(t, 5))).Handler())
	t.Cleanup(ts.Close)

	// 全量基准：5 行（i 天前会话，last_ts 降序=sid 升序）。
	code, m := getJSON(t, ts.URL+"/api/ops/stats?scope=session")
	if code != 200 || m["scope"] != "session" {
		t.Fatalf("session scope: %d %v", code, m)
	}
	if m["total"] != float64(5) {
		t.Fatalf("不传 limit total=%v 应 5（全量行数）", m["total"])
	}
	full := statKeys(t, m)
	if len(full) != 5 || full[0] != "s_p_01" || full[4] != "s_p_05" {
		t.Fatalf("全量行=%v 应 5 行且 s_p_01 首 / s_p_05 末", full)
	}

	// limit=2&offset=0：恰为全量前 2 行 + total 恒 5。
	_, m = getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=2&offset=0")
	rows, _ := m["rows"].([]any)
	if m["total"] != float64(5) || len(rows) != 2 {
		t.Fatalf("limit=2: total=%v rows=%d 应 5/2", m["total"], len(rows))
	}
	if got := statKeys(t, m); got[0] != full[0] || got[1] != full[1] {
		t.Fatalf("limit=2 段=%v 应=全量前 2 %v", got, full[:2])
	}

	// offset 超出末尾：空段 + total 不变。
	_, m = getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=2&offset=100")
	if rows, _ = m["rows"].([]any); m["total"] != float64(5) || len(rows) != 0 {
		t.Fatalf("offset 超末尾: total=%v rows=%d 应 5/0", m["total"], len(rows))
	}

	// 多段拼接（limit=3 循环 offset，段长<limit 即停——前端同款停拉条件）
	// =全量且顺序一致。
	var merged []string
	for off := 0; ; off += 3 {
		_, m = getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=3&offset="+strconv.Itoa(off))
		seg := statKeys(t, m)
		if m["total"] != float64(5) {
			t.Fatalf("分段 total=%v 应恒 5", m["total"])
		}
		merged = append(merged, seg...)
		if len(seg) < 3 {
			break
		}
	}
	if strings.Join(merged, ",") != strings.Join(full, ",") {
		t.Fatalf("多段拼接=%v 应=全量 %v", merged, full)
	}

	// offset<0 归 0（等价 offset=0 段）；limit 解析失败=不分段。
	_, m = getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=2&offset=-3")
	if got := statKeys(t, m); len(got) != 2 || got[0] != full[0] || got[1] != full[1] {
		t.Fatalf("offset=-3 应归 0 取前 2: %v", got)
	}
	_, m = getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=abc")
	if m["total"] != float64(5) || len(statKeys(t, m)) != 5 {
		t.Fatalf("limit 解析失败应不分段: total=%v", m["total"])
	}

	// day 视图：不带 total（limit/offset 被忽略）。
	_, m = getJSON(t, ts.URL+"/api/ops/stats?scope=day&limit=2&offset=1")
	if _, has := m["total"]; has {
		t.Fatalf("day 视图不应带 total: %v", m["total"])
	}
}

// TestOpsStatsFullWindowFallback 是 v10 fail-open 契约：起点查询失败
// （schema 齐备但 model_usage 无行——MinStartedAtDate 报「无数据」）时
// 回退近 30 天窗口：接口 200（不得 500）+ window="fallback:30d" + 空行。
func TestOpsStatsFullWindowFallback(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildStatsLibFixture(t, 0))).Handler())
	t.Cleanup(ts.Close)

	code, m := getJSON(t, ts.URL+"/api/ops/stats?scope=session")
	if code != 200 {
		t.Fatalf("空库应 fail-open 200，实得 %d: %v", code, m)
	}
	if m["window"] != "fallback:30d" {
		t.Fatalf("window=%v 应 fallback:30d", m["window"])
	}
	rows, _ := m["rows"].([]any)
	if len(rows) != 0 {
		t.Fatalf("空库 rows 应空: %v", rows)
	}
}

// TestOpsStatsSessionCache 锁定 session 视图短 TTL 缓存契约：同一 API 实例
// 连续请求复用缓存（TTL 内改库不重查、分段读一致）；返回切片副本防调用方
// 原地修改污染缓存；缓存行 Models 恒非 nil（JSON [] 契约）；新实例立即看到
// 新数据；错误不缓存（失败后同路径落库即可成功）。
func TestOpsStatsSessionCache(t *testing.T) {
	// 不 t.Parallel：本测试临时改包级 statsSessCacheTTL（t.Cleanup 恢复），
	// 避免与其它并行测试互相干扰。
	oldTTL := statsSessCacheTTL
	statsSessCacheTTL = time.Minute
	t.Cleanup(func() { statsSessCacheTTL = oldTTL })

	dbPath := buildStatsPagesFixture(t, 3)
	// 给 s_p_01 补一条工具错误：让首行 Notes 非空以断言 Notes 切片克隆。
	db0, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db0.Exec(`INSERT INTO tool_usage(id,session_id,turn_id,tool_call_id,tool_name,
		status,started_at,exit_code,error_type,error_code,error_message)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		"tu_cache", "s_p_01", "t_tu_cache", "c_cache", "Read", "error",
		fxDay(1).Add(12*time.Hour).UnixMilli(), 1, nil, nil,
		"File has not been read yet. (F:/x.go)"); err != nil {
		db0.Close()
		t.Fatalf("插错误行: %v", err)
	}
	db0.Close()
	a := newTestAPI(t, seedStore(t), WithZCodeDB(dbPath))

	// 直接调带缓存的 statsSessionRows：首次计算 + 二次命中缓存；调用方原地
	// 写元素（Label/Models[0]/Notes[0]）不污染缓存。
	rows1, win1, err := a.statsSessionRows()
	if err != nil || len(rows1) != 3 || win1 != "full" {
		t.Fatalf("首次 statsSessionRows: len=%d win=%q err=%v", len(rows1), win1, err)
	}
	for i, r := range rows1 {
		if r.Models == nil {
			t.Fatalf("row[%d] Models 应非 nil（JSON [] 契约）", i)
		}
	}
	if len(rows1[0].Models) == 0 || len(rows1[0].Notes) == 0 {
		t.Fatalf("fixture 首行应有 Models/Notes 供克隆断言: %+v", rows1[0])
	}
	rows1[0].Label = "mutated"
	rows1[0].Models[0] = "HACK"
	rows1[0].Notes[0].Text = "HACK"
	rows2, win2, err := a.statsSessionRows()
	if err != nil || win2 != "full" || len(rows2) != 3 {
		t.Fatalf("缓存命中 statsSessionRows: len=%d win=%q err=%v", len(rows2), win2, err)
	}
	if rows2[0].Label == "mutated" || rows2[0].Models[0] == "HACK" || rows2[0].Notes[0].Text == "HACK" {
		t.Fatalf("缓存被调用方原地写污染: label=%q model=%q note=%q",
			rows2[0].Label, rows2[0].Models[0], rows2[0].Notes[0].Text)
	}

	// HTTP 层同实例分段读：limit 切片不污染缓存，全量仍 3 行。
	ts := httptest.NewServer(a.Handler())
	t.Cleanup(ts.Close)
	code, m1 := getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=2&offset=0")
	if code != 200 || m1["total"] != float64(3) || len(statKeys(t, m1)) != 2 {
		t.Fatalf("首段: code=%d total=%v rows=%v", code, m1["total"], statKeys(t, m1))
	}
	code, mFull := getJSON(t, ts.URL+"/api/ops/stats?scope=session")
	if code != 200 || mFull["total"] != float64(3) || len(statKeys(t, mFull)) != 3 {
		t.Fatalf("全量段: code=%d total=%v rows=%d", code, mFull["total"], len(statKeys(t, mFull)))
	}

	// 改库：新增一个会话（TTL 内仍命中缓存返回 3 行；新实例立即看到 4 行）。
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
		model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
		cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"m_late", "req_late", 1, "s_late", "GLM-5.3", fxDay(0).Add(time.Hour).UnixMilli(),
		9999, 100, 0, 0, 0, "t_late", "completed", nil, nil); err != nil {
		db.Close()
		t.Fatalf("插新会话: %v", err)
	}
	db.Close()
	code, m2 := getJSON(t, ts.URL+"/api/ops/stats?scope=session&limit=2&offset=0")
	if code != 200 || m2["total"] != float64(3) {
		t.Fatalf("TTL 内应命中缓存 total=3: code=%d total=%v", code, m2["total"])
	}
	ts2 := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(dbPath)).Handler())
	t.Cleanup(ts2.Close)
	code, m3 := getJSON(t, ts2.URL+"/api/ops/stats?scope=session")
	if code != 200 || m3["total"] != float64(4) {
		t.Fatalf("新实例应见新数据 total=4: code=%d total=%v", code, m3["total"])
	}

	// 错误不缓存：先对不存在路径失败，再在同路径落库应立即成功。
	missing := filepath.Join(t.TempDir(), "late.sqlite")
	tsErr := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB(missing)).Handler())
	t.Cleanup(tsErr.Close)
	if code, _ := getJSON(t, tsErr.URL+"/api/ops/stats?scope=session"); code != 500 {
		t.Fatalf("缺库应 500: %d", code)
	}
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(missing, data, 0o644); err != nil {
		t.Fatal(err)
	}
	code, m4 := getJSON(t, tsErr.URL+"/api/ops/stats?scope=session")
	if code != 200 || m4["total"] != float64(4) {
		t.Fatalf("错误不应被缓存（落库后应成功 total=4）: code=%d total=%v", code, m4["total"])
	}
}

// TestOpsStatsSessionSWR 锁定 stale-while-revalidate 契约（2027-01-01）：缓存
// 过期后请求立即返回旧快照（不阻塞），并触发单飞后台刷新；刷新完成后下一
// 次请求看到新数据。
func TestOpsStatsSessionSWR(t *testing.T) {
	oldTTL := statsSessCacheTTL
	statsSessCacheTTL = 40 * time.Millisecond
	t.Cleanup(func() { statsSessCacheTTL = oldTTL })

	dbPath := buildStatsPagesFixture(t, 3)
	a := newTestAPI(t, seedStore(t), WithZCodeDB(dbPath))
	rows0, _, err := a.statsSessionRows()
	if err != nil || len(rows0) != 3 {
		t.Fatalf("首次 statsSessionRows: len=%d err=%v", len(rows0), err)
	}
	// 改库：新增一个会话
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_usage(id,logical_request_id,attempt_index,session_id,
		model_id,started_at,input_tokens,output_tokens,cache_read_input_tokens,
		cache_creation_input_tokens,reasoning_tokens,turn_id,status,error_type,error_message)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"m_swr", "req_swr", 1, "s_swr", "GLM-5.3", fxDay(0).Add(time.Hour).UnixMilli(),
		1000, 100, 0, 0, 0, "t_swr", "completed", nil, nil); err != nil {
		db.Close()
		t.Fatalf("插新会话: %v", err)
	}
	db.Close()
	time.Sleep(60 * time.Millisecond) // 等缓存过期
	rows1, _, err := a.statsSessionRows()
	if err != nil || len(rows1) != 3 {
		t.Fatalf("过期首请求应立刻返回旧快照 total=3: len=%d err=%v", len(rows1), err)
	}
	// 后台刷新应很快完成；轮询直到新数据可见（最多 5s）。
	deadline := time.Now().Add(5 * time.Second)
	got := 0
	for time.Now().Before(deadline) {
		r, _, e := a.statsSessionRows()
		if e == nil {
			got = len(r)
			if got == 4 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got != 4 {
		t.Fatalf("后台刷新后应见新会话 total=4，实得 %d", got)
	}
}

// TestOpsStatsPrewarm 锁定 serve 启动预热：WithStatsPrewarm 后缓存自动就绪，
// 首个请求复用同一次计算（不重算）；TTL 内后续请求命中缓存。
func TestOpsStatsPrewarm(t *testing.T) {
	dbPath := buildStatsPagesFixture(t, 2)
	a := newTestAPI(t, seedStore(t), WithZCodeDB(dbPath), WithStatsPrewarm())
	rows, win, err := a.statsSessionRows()
	if err != nil || len(rows) != 2 || win != "full" {
		t.Fatalf("预热/首请求 statsSessionRows: len=%d win=%q err=%v", len(rows), win, err)
	}
	a.statsSessMu.Lock()
	at1 := a.statsSessAt
	flight := a.statsSessFlight
	a.statsSessMu.Unlock()
	if at1.IsZero() || flight != nil {
		t.Fatalf("预热后缓存应就绪且无在飞计算: at=%v flight=%v", at1, flight)
	}
	if _, _, err := a.statsSessionRows(); err != nil {
		t.Fatalf("缓存命中: %v", err)
	}
	a.statsSessMu.Lock()
	at2 := a.statsSessAt
	a.statsSessMu.Unlock()
	if !at2.Equal(at1) {
		t.Fatalf("TTL 内请求不应触发重算: at %v -> %v", at1, at2)
	}
}

// TestOpsStatsPrewarmFailureShared 锁住 2027-01-01 tester P2：预热在飞计算
// 失败后，并发等待者必须共享同一次失败结果，而不是各自退出等待再串行重算
// （旧实现 K 个等待者 = K 次失败聚合，延时放大 K 倍）。
func TestOpsStatsPrewarmFailureShared(t *testing.T) {
	dbPath := buildStatsPagesFixture(t, 2)
	oldFn := statsSessComputeFn
	t.Cleanup(func() { statsSessComputeFn = oldFn })
	var calls int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	var mu sync.Mutex
	fail := true
	statsSessComputeFn = func(a *API) ([]statRowJSON, string, error) {
		atomic.AddInt32(&calls, 1)
		started <- struct{}{}
		<-release
		mu.Lock()
		f := fail
		mu.Unlock()
		if f {
			return nil, "", errors.New("db locked (simulated)")
		}
		return oldFn(a)
	}
	a := newTestAPI(t, seedStore(t), WithZCodeDB(dbPath), WithStatsPrewarm())
	<-started // 预热已进入计算（flight 已登记）
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := a.statsSessionRows()
			errs <- err
		}()
	}
	time.Sleep(60 * time.Millisecond) // 让两个首请求进入等待 flight
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil {
			t.Fatal("在飞计算失败时等待者应收到错误")
		}
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("两个等待者应共享同一次计算（calls=1），得 %d", n)
	}
	// 失败不缓存：新请求重试成功并写缓存
	mu.Lock()
	fail = false
	mu.Unlock()
	rows, win, err := a.statsSessionRows()
	if err != nil || len(rows) != 2 || win != "full" {
		t.Fatalf("失败后重试应成功: len=%d win=%q err=%v", len(rows), win, err)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("失败后新请求应再算一次（calls=2），得 %d", n)
	}
}

// TestOpsStatsFlightPanicRecovered 锁住 tester P3：预热/首算 panic 必须兜成
// error 并复位 flight（旧实现 prewarm panic 带崩进程、同步首算 panic 让
// 后续请求永久阻塞在 wait 上）。
func TestOpsStatsFlightPanicRecovered(t *testing.T) {
	dbPath := buildStatsPagesFixture(t, 2)
	oldFn := statsSessComputeFn
	t.Cleanup(func() { statsSessComputeFn = oldFn })
	var calls int32
	started := make(chan struct{}, 1)
	statsSessComputeFn = func(a *API) ([]statRowJSON, string, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			started <- struct{}{}
			panic("boom")
		}
		return oldFn(a)
	}
	a := newTestAPI(t, seedStore(t), WithZCodeDB(dbPath), WithStatsPrewarm())
	<-started
	deadline := time.Now().Add(2 * time.Second)
	for {
		a.statsSessMu.Lock()
		fl, at := a.statsSessFlight, a.statsSessAt
		a.statsSessMu.Unlock()
		if fl == nil && at.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("预热 panic 后 flight 未清空: flight=%v at=%v", fl, at)
		}
		time.Sleep(10 * time.Millisecond)
	}
	rows, win, err := a.statsSessionRows()
	if err != nil || len(rows) != 2 || win != "full" {
		t.Fatalf("panic 后下次请求应重试成功: len=%d win=%q err=%v", len(rows), win, err)
	}
}

func TestOpsSummaryOpsPart(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	// 无 runs：ops 部分零值。
	_, m := getJSON(t, ts.URL+"/api/ops/summary")
	opsPart := m["ops"].(map[string]any)
	if opsPart["cumulative"].(map[string]any)["runs"].(float64) != 0 {
		t.Fatalf("无记录应零值: %v", opsPart)
	}
	// 灌两条（1 success + 1 blocked）：cumulative 只计 success；last=该条。
	if err := ops.AppendRun(dirs, ops.Run{Date: "2026-09-10", Started: "2026-09-10 10:00:02",
		Finished: "2026-09-10 10:05:00", Status: "success", In: 100, Out: 20, Total: 120}); err != nil {
		t.Fatal(err)
	}
	if err := ops.AppendRun(dirs, ops.Run{Date: "2026-09-11", Started: "2026-09-11 10:00:02",
		Status: "blocked", Note: "api key not set"}); err != nil {
		t.Fatal(err)
	}
	_, m = getJSON(t, ts.URL+"/api/ops/summary")
	opsPart = m["ops"].(map[string]any)
	cum := opsPart["cumulative"].(map[string]any)
	if cum["runs"].(float64) != 1 || int64(cum["in"].(float64)) != 100 ||
		int64(cum["out"].(float64)) != 20 || int64(cum["total"].(float64)) != 120 {
		t.Fatalf("cumulative 只计 success: %v", cum)
	}
	last := opsPart["last"].(map[string]any)
	if last["date"] != "2026-09-10" || int64(last["total"].(float64)) != 120 {
		t.Fatalf("last 应为唯一 success: %v", last)
	}
}

func TestReviewPageTokenInjected(t *testing.T) {
	t.Parallel()
	ts, _, _ := newOpsServer(t)
	resp, err := http.Get(ts.URL + "/review")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("review 页异常: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if strings.Contains(string(body), "__ZB_TOKEN__") {
		t.Fatal("review 页占位符未被替换（token 注入失败）")
	}
	if !strings.Contains(string(body), "const ZB_TOKEN = \"") {
		t.Fatalf("review 页应注入 token 变量: %s", body[:200])
	}
}

// waitFor 轮询断言（带超时 Fatal）。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestOpsTuneSuggest：D2b 建议闭环端点——GET 空目录空列表、文件解析与
// 坏文件跳过、POST 全链（鉴权 401/参数 400/缺文件与缺条目 404/成功回显
// 与磁盘落盘原子可再读）。fixture 全在假根 pending/（零真实环境）。
func TestOpsTuneSuggest(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)

	// 空目录：GET 返回空 suggests（前端 items 断言依赖 [] 非 null）+锁不在跑。
	code, running, arr := getJSONArray(t, ts.URL+"/api/ops/tune-suggest")
	if code != 200 || len(arr) != 0 || running {
		t.Fatalf("空目录应 200 空列表且 impl_running=false: %d %v %v", code, running, arr)
	}

	// fixture：两日期建议内容文件（纯内容契约——status 由状态文件合并注入）
	// + 一份坏 JSON（应跳过）+ 一份非契约命名。
	sugJSON := `{"date":"2026-09-12","items":[` +
		`{"id":"2026-09-12-01","title":"补 Edit 前置读硬规则","level":"高","category":"agents","evidence":"not-read-yet 占 38%","suggestion":"coder.md 加锚点纪律","ts":"2026-09-12 21:31:02"},` +
		`{"id":"2026-09-12-02","title":"scout 输出限行","level":"中","category":"skills","evidence":"输出/输入比 0.31","suggestion":"SKILL.md 加回灌上限","ts":"2026-09-12 21:31:02"}]}`
	for name, content := range map[string]string{
		"tune-suggest-2026-09-12.json": sugJSON,
		"tune-suggest-2026-09-10.json": `{"date":"2026-09-10","items":[{"id":"2026-09-10-01","title":"旧建议","level":"低","category":"global","evidence":"e","suggestion":"s","ts":"t"}]}`,
		"tune-suggest-2026-09-11.json": `{bad json`,
		"integrate-2026-09-12.md":      "# 优化点（非建议契约，不进列表）",
	} {
		if err := os.WriteFile(filepath.Join(dirs.Pending, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	code, _, arr = getJSONArray(t, ts.URL+"/api/ops/tune-suggest")
	if code != 200 || len(arr) != 2 {
		t.Fatalf("应只列 2 份合法建议文件（坏 JSON/非契约命名跳过）: %d %v", code, arr)
	}
	if arr[0]["date"] != "2026-09-12" { // date 降序
		t.Fatalf("列表应 date 降序: %v", arr)
	}

	// POST 校验链。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", "",
		map[string]any{"date": "2026-09-12", "id": "2026-09-12-01", "status": "accepted"}); code != 401 {
		t.Fatalf("无 token 应 401: %d %v", code, m)
	}
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "2026-09-12-01", "status": "bogus"}); code != 400 {
		t.Fatalf("非法 status 应 400: %d %v", code, m)
	}
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "", "status": "accepted"}); code != 400 {
		t.Fatalf("缺 id 应 400: %d %v", code, m)
	}
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-01", "id": "x", "status": "accepted"}); code != 404 {
		t.Fatalf("无建议文件应 404: %d %v", code, m)
	}
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "不存在", "status": "accepted"}); code != 404 {
		t.Fatalf("条目缺失应 404: %d %v", code, m)
	}
	// 穿越形状 date 拒绝（先验后拼纪律；handler 层 400）。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "../../etc", "id": "x", "status": "accepted"}); code != 400 || m["error"] == nil {
		t.Fatalf("非法 date 格式应被拒: %d %v", code, m)
	}

	// 合法 POST：回显更新后完整 JSON；磁盘文件同步且可再解析（原子写不破格式）。
	// 本服务未配 key → D2c 触发链标 no-key（不拉 impl）。
	code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "2026-09-12-01", "status": "accepted"})
	if code != 200 {
		t.Fatalf("POST 应成功: %d %v", code, m)
	}
	if m["triggered"] != "no-key" {
		t.Fatalf("无 key 采纳应 triggered=no-key: %v", m["triggered"])
	}
	items, ok := m["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("回显应含全部条目: %v", m)
	}
	if items[0].(map[string]any)["status"] != "accepted" ||
		items[1].(map[string]any)["status"] != "proposed" {
		t.Fatalf("只目标条目状态变化: %v", items)
	}
	got, err := ops.LoadTuneSuggests(dirs)
	if err != nil || len(got) != 2 {
		t.Fatalf("落盘后再读失败: %v %v", got, err)
	}
	if got[0].Items[0].Status != ops.SuggestAccepted {
		t.Fatalf("磁盘文件状态应已更新: %+v", got[0].Items[0])
	}
}

// TestOpsTuneSuggestImpl：D2c 采纳即自动实现触发链——无 key 只落状态
// （no-key，不拉起不占锁）；配 key 后 POST accepted 拉起 impl（进程内
// Go agent 对接假 Anthropic server：system 含红线段原文/清积压指令/状态
// 文件路径）；锁在跑时第二 POST 不二次拉起只入队（queued=true，状态照常
// 落盘）；agent 返回后锁释放（下一 POST 可再拉起）；runs.jsonl 记
// task=impl。假 server 全程零真实环境。
func TestOpsTuneSuggestImpl(t *testing.T) {
	t.Parallel()
	fa := &fakeAnthropicSrv{}
	apiTs, dirs, _ := newOpsServer(t)
	// 假 server 写入 config（impl Client 经 config 组装：BaseURL/Model）。
	faSrv := fa.start(t)
	cfg, err := ops.LoadConfig(dirs)
	if err != nil {
		t.Fatal(err)
	}
	cfg.BaseURL, cfg.Model = faSrv.URL, "prov/m-httpapi"
	if err := ops.SaveConfig(dirs, cfg); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(dirs.Pending, 0o755) // newOpsServer 已 Ensure，防御
	sug := `{"date":"2026-09-12","items":[` +
		`{"id":"a1","title":"补 Edit 前置读硬规则","level":"高","category":"agents","evidence":"not-read-yet 占 38%","suggestion":"coder.md 加锚点纪律","ts":"t"},` +
		`{"id":"a2","title":"scout 输出限行","level":"中","category":"skills","evidence":"比 0.31","suggestion":"SKILL.md 加回灌上限","ts":"t"}]}`
	if err := os.WriteFile(filepath.Join(dirs.Pending, "tune-suggest-2026-09-12.json"), []byte(sug), 0o644); err != nil {
		t.Fatal(err)
	}

	// 无 key：状态照常落盘，triggered=no-key，不拉起不占锁。
	code, m := doReq(t, "POST", apiTs.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "a1", "status": "accepted"})
	if code != 200 || m["triggered"] != "no-key" || m["queued"] != false {
		t.Fatalf("无 key 采纳应 no-key: %d %v", code, m)
	}
	if fa.count() != 0 || ops.ImplRunning(dirs, time.Now()) {
		t.Fatal("无 key 不应拉起或占锁")
	}
	// 忽略不触发（triggered=none）。
	code, m = doReq(t, "POST", apiTs.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "a2", "status": "ignored"})
	if code != 200 || m["triggered"] != "none" || fa.count() != 0 {
		t.Fatalf("忽略不应触发: %d %v", code, m)
	}

	// 配 key（走真实端点写 secret.json）。
	if code, m = doReq(t, "POST", apiTs.URL+"/api/ops/apikey", testToken,
		map[string]any{"api_key": "sk-test"}); code != 200 {
		t.Fatalf("配 key 失败: %d %v", code, m)
	}

	// 第一采纳：拉起 impl。blockCh 模拟长跑（锁占用窗口）。
	release := make(chan struct{})
	fa.blockCh = release
	code, m = doReq(t, "POST", apiTs.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "a1", "status": "accepted"})
	if code != 200 || m["triggered"] != "started" || m["queued"] != false {
		t.Fatalf("有 key 采纳应 started: %d %v", code, m)
	}
	waitFor(t, 2*time.Second, func() bool { return fa.count() == 1 })
	// system 契约：红线段原文+清积压指令+状态/建议文件路径+终态格式。
	p := fa.systemAt(1)
	for _, want := range []string{
		"建议实现员",
		"清积压：一次拉起吃掉全部待办",
		"tune-status-2026-09-12.json",
		"tune-suggest-2026-09-12.json",
		"禁止杀/重启任何进程",
		"改动前先 git 提交基线再动手",
		"构建失败必须回滚（git checkout）",
		`"status":"implemented"`,
		"禁止产出 HTML 报告",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("impl system 应含 %q:\n%s", want, p)
		}
	}
	// 锁在跑：GET impl_running=true。
	if code, running, _ := getJSONArray(t, apiTs.URL+"/api/ops/tune-suggest"); code != 200 || !running {
		t.Fatalf("impl 在跑应 impl_running=true: %d %v", code, running)
	}

	// 第二采纳（不同 id）：不二次拉起（queued），状态照常落盘。
	code, m = doReq(t, "POST", apiTs.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "a2", "status": "accepted"})
	if code != 200 || m["triggered"] != "queued" || m["queued"] != true {
		t.Fatalf("锁在时应 queued: %d %v", code, m)
	}
	if fa.count() != 1 {
		t.Fatalf("锁在时不应二次拉起: %d", fa.count())
	}
	items, _ := m["items"].([]any)
	if len(items) != 2 || items[1].(map[string]any)["status"] != "accepted" {
		t.Fatalf("queued 响应仍应回显最新状态: %v", m)
	}

	// 放行 → agent 各轮返回（无终态回写，链式跑满 implMaxRounds 后
	// degraded）→ 锁释放。
	close(release)
	waitFor(t, 5*time.Second, func() bool { return !ops.ImplRunning(dirs, time.Now()) })
	// runs.jsonl 已记 impl 行（degraded——假 server 不回写终态）。
	waitFor(t, 2*time.Second, func() bool {
		runs, err := ops.ListRuns(dirs)
		if err != nil {
			return false
		}
		for _, rc := range runs {
			if rc.Task == ops.TaskImpl {
				return true
			}
		}
		return false
	})

	// 锁已释放：下一采纳可再拉起（同一 RunImpl 链式语义在 ops 包
	// TestRunImpl 覆盖；httpapi 层只断言二次拉起发生）。
	code, m = doReq(t, "POST", apiTs.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-12", "id": "a2", "status": "accepted"})
	if code != 200 || m["triggered"] != "started" {
		t.Fatalf("锁释放后应可再拉起: %d %v", code, m)
	}
	waitFor(t, 3*time.Second, func() bool { return fa.count() >= 2 })
}

// TestOpsTuneSuggestAgentRule：agent-rule 类建议确定性应用（设计终态
// B.3）——采纳即追加到 agents/coder.md（快照先行 backup/tune-<ts>/），
// 终态 implemented；重复采纳幂等短路（applied-dup 不再追加）。
func TestOpsTuneSuggestAgentRule(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)
	suggestion := "【错误集中防护】ReadFile 类错误高频复发时，先核对工具调用前置条件"
	sug := `{"date":"2026-09-14","items":[` +
		`{"id":"r1","title":"高频错误防护：ReadFile","level":"高","category":"` + ops.SuggestCatAgentRule + `","evidence":"top_errors：ReadFile 类 38 次，占 61%","suggestion":"` + suggestion + `","ts":"t"}]}`
	if err := os.WriteFile(filepath.Join(dirs.Pending, "tune-suggest-2026-09-14.json"), []byte(sug), 0o644); err != nil {
		t.Fatal(err)
	}
	// newOpsServer 的定义目录假根布局：<tmp>/agents（dirs.Root=<tmp>/ops，
	// 故取其上一级）。
	coderMD := filepath.Join(filepath.Dir(dirs.Root), "agents", "coder.md")
	before, err := os.ReadFile(coderMD)
	if err != nil {
		t.Fatal(err)
	}

	// 采纳：确定性应用（不拉 impl——无 key 也 applied，零模型）。
	code, m := doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-14", "id": "r1", "status": "accepted"})
	if code != 200 {
		t.Fatalf("采纳应 200: %d %v", code, m)
	}
	if m["triggered"] != "none" || m["queued"] != false {
		t.Fatalf("agent-rule 确定性应用不应触发 impl: %v %v", m["triggered"], m["queued"])
	}
	items, _ := m["items"].([]any)
	r1, _ := items[0].(map[string]any)
	if r1["status"] != "implemented" || !strings.Contains(r1["reason"].(string), "已追加到") {
		t.Fatalf("r1 应 implemented+追加理由: %v", r1)
	}
	// coder.md 已含建议文本+章节头；原内容保留（追加不覆盖）。
	after, err := os.ReadFile(coderMD)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), suggestion) || !strings.Contains(string(after), "## tune 防护规则（2026-09-14 采纳 r1）") {
		t.Fatalf("coder.md 应含追加段:\n%s", after)
	}
	if !strings.HasPrefix(string(after), string(before)) {
		t.Fatalf("追加不得覆盖原内容:\n%s", after)
	}
	// 快照先行：backup/tune-<ts>/ 镜像 agents 树。
	snaps, serr := filepath.Glob(filepath.Join(dirs.Backup, "tune-*"))
	if serr != nil || len(snaps) != 1 {
		t.Fatalf("应用前应恰一份快照: %v err=%v", snaps, serr)
	}
	snapCoder, _ := os.ReadFile(filepath.Join(snaps[0], "agents", "coder.md"))
	if !strings.EqualFold(string(snapCoder), string(before)) {
		t.Fatalf("快照应是应用前镜像:\n%s", snapCoder)
	}
	assertNoImplRun(t, dirs)

	// 幂等：重复采纳同条——applied-dup，文件不再追加。
	code, m = doReq(t, "POST", ts.URL+"/api/ops/tune-suggest", testToken,
		map[string]any{"date": "2026-09-14", "id": "r1", "status": "accepted"})
	if code != 200 {
		t.Fatalf("重复采纳应 200: %d %v", code, m)
	}
	items, _ = m["items"].([]any)
	r1b, _ := items[0].(map[string]any)
	if r1b["status"] != "implemented" || !strings.Contains(r1b["reason"].(string), "applied-dup") {
		t.Fatalf("重复采纳应 applied-dup: %v", r1b)
	}
	dup, _ := os.ReadFile(coderMD)
	if strings.Count(string(dup), suggestion) != 1 {
		t.Fatalf("重复采纳不得二次追加:\n%s", dup)
	}
}

// getJSONArray 同 getJSON 但解建议列表契约（D2c 对象形状：
// {impl_running, suggests:[...]}，suggests 恒数组）。
func getJSONArray(t *testing.T, url string) (int, bool, []map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		ImplRunning bool             `json:"impl_running"`
		Suggests    []map[string]any `json:"suggests"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("解析建议列表失败: %v", err)
	}
	return resp.StatusCode, body.ImplRunning, body.Suggests
}
