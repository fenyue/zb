// posttool 子命令测试（2026-11-02 三合一）：聚合逻辑纯函数单测 + hint 命中
// 聚合输出集成测。隔离关键：stdin payload 不带 session_id——steer/stale 对
// 无会话键立即静默返回 0（零副作用，不触碰真实 ZCode db 与数据根），hint
// 不需要会话键照常命中，恰好隔离验证「分发+聚合」这一 posttool 自有职责
// （steer/stale 内部行为由各自包测试覆盖）。假根同 hint_cli_test 口径。
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/dualdispatch"
	"zb/internal/guard"
	"zb/internal/paths"
)

// posttoolFixture 在假数据根放一条签名 hint（同 hintFixture）。
func posttoolFixture(t *testing.T) string {
	t.Helper()
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	rf := guard.RulesFile{
		Version: 1,
		Hints: []guard.Hint{
			{ID: "H-001", Signature: "no such column", Context: "SQL 别名限定。", Enabled: true},
		},
	}
	if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestMergeContexts(t *testing.T) {
	// 三源非空：按源序空行拼接。
	got := mergeContexts([]string{
		`{"additionalContext":"A"}`, "\n", `{"additionalContext":"B"}`,
		`{"other":1}`,
	})
	if got != "A\n\nB" {
		t.Fatalf("聚合期望 A\\n\\nB，得 %q", got)
	}
	// 全空/非法 JSON：空串（调用方不输出）。
	if got := mergeContexts([]string{"", "\n", "not-json", `{"additionalContext":""}`}); got != "" {
		t.Fatalf("全空期望空串，得 %q", got)
	}
}

func TestPosttoolRunHintAggregated(t *testing.T) {
	data := posttoolFixture(t)
	var out bytes.Buffer
	// 无 session_id：steer/stale 立即静默（见文件头隔离说明），hint 正常命中。
	code := posttoolRun([]string{"--data", data},
		strings.NewReader(`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_response":"sql: no such column: e.name","cwd":"F:/proj"}`),
		&out)
	if code != 0 {
		t.Fatalf("posttool 恒 exit 0，得 %d", code)
	}
	hintRunOutput(t, &out, "SQL 别名限定。")
	// P2-3：delivery hint 状态须落 --data 指示的数据根（本测试假根），
	// 无 session_id 时根本不写——真实数据根零接触的假根隔离佐证。
	if _, err := os.Stat(filepath.Join(filepath.Dir(data), "hint-state.json")); !os.IsNotExist(err) {
		t.Fatal("无 session_id 不应写 delivery hint 状态文件")
	}
}

func TestPosttoolRunSilent(t *testing.T) {
	data := posttoolFixture(t)
	var out bytes.Buffer
	code := posttoolRun([]string{"--data", data},
		strings.NewReader(`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_response":"all good","cwd":"F:/proj"}`),
		&out)
	if code != 0 {
		t.Fatalf("无命中也恒 exit 0，得 %d", code)
	}
	if out.Len() != 0 {
		t.Fatalf("无命中应零输出，得 %q", out.String())
	}
}

func TestPosttoolRunBadStdin(t *testing.T) {
	var out bytes.Buffer
	if code := posttoolRun(nil, strings.NewReader("{broken"), &out); code != 0 || out.Len() != 0 {
		t.Fatalf("stdin 畸形应 fail-open 静默，得 code=%d out=%q", code, out.String())
	}
}

// ---- delivery hint（2026-11-08 方案 2）：注入/节流/fail-open ----
// 直调 deliveryHintRun（不经 posttoolRun）：带 session_id 的 stdin 若走
// 三合一聚合会连带 steer 触真实 ZCode db（隔离关键，同文件头说明）；
// db/state 均假根注入，零真实环境。

// TestDeliveryHintInject 门 A 命中 → 单键严格 JSON 注入（含「折叠」）+
// 状态文件落盘。
func TestDeliveryHintInject(t *testing.T) {
	dbPath := newDeliveryDB(t, "给我命令", "命令见上一条消息。")
	statePath := filepath.Join(t.TempDir(), "hint-state.json")
	var out bytes.Buffer
	code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &out,
		dbPath, statePath, time.Now())
	if code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &m); err != nil {
		t.Fatalf("stdout 非 JSON: %v（%q）", err, out.String())
	}
	if len(m) != 1 {
		t.Fatalf("严格单键 additionalContext，得 %v", m)
	}
	ctx, _ := m["additionalContext"].(string)
	if !strings.Contains(ctx, "折叠") {
		t.Fatalf("additionalContext 应含「折叠」，得 %q", ctx)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("状态文件应落盘: %v", err)
	}
	var st deliveryHintState
	if err := json.Unmarshal(raw, &st); err != nil || st.LastDeliveryHintAt <= 0 {
		t.Fatalf("状态文件形态不符: %q err=%v", raw, err)
	}
}

// TestDeliveryHintThrottle 30min 硬窗：窗内第二次零输出；窗外（31min）再注入。
func TestDeliveryHintThrottle(t *testing.T) {
	dbPath := newDeliveryDB(t, "给我命令", "命令见上一条消息。")
	statePath := filepath.Join(t.TempDir(), "hint-state.json")
	now := time.Now()
	var first bytes.Buffer
	if code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &first,
		dbPath, statePath, now); code != 0 || first.Len() == 0 {
		t.Fatalf("首回应注入，得 code=%d out=%q", code, first.String())
	}
	var second bytes.Buffer
	if code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &second,
		dbPath, statePath, now.Add(time.Minute)); code != 0 || second.Len() != 0 {
		t.Fatalf("窗内第二次应零输出，得 code=%d out=%q", code, second.String())
	}
	var third bytes.Buffer
	if code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &third,
		dbPath, statePath, now.Add(31*time.Minute)); code != 0 || third.Len() == 0 {
		t.Fatalf("窗外应再注入，得 code=%d out=%q", code, third.String())
	}
}

// TestDeliveryHintFailOpen 未命中不写状态/状态损坏视作可注入/db 缺失/
// 无 session 键全零输出。
func TestDeliveryHintFailOpen(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "hint-state.json")
	missDB := newDeliveryDB(t, "帮我看看这段日志", "命令见上一条消息。")
	var out bytes.Buffer
	if code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &out,
		missDB, statePath, time.Now()); code != 0 || out.Len() != 0 {
		t.Fatalf("门 A 未中应零输出，得 code=%d out=%q", code, out.String())
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatal("未命中不应写状态文件")
	}
	out.Reset() // 复用 buffer 逐步清零，防前步输出污染断言
	if code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &out,
		filepath.Join(t.TempDir(), "nope.sqlite"), statePath, time.Now()); code != 0 || out.Len() != 0 {
		t.Fatalf("db 缺失应 fail-open 零输出，得 code=%d out=%q", code, out.String())
	}
	if err := os.WriteFile(statePath, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	blockDB := newDeliveryDB(t, "给我命令", "命令见上一条消息。")
	if code := deliveryHintRun(strings.NewReader(`{"session_id":"sess-dg"}`), &out,
		blockDB, statePath, time.Now()); code != 0 || out.Len() == 0 {
		t.Fatalf("状态文件损坏应视作可注入，得 code=%d out=%q", code, out.String())
	}
	out.Reset()
	if code := deliveryHintRun(strings.NewReader(`{"tool_name":"Bash"}`), &out,
		blockDB, statePath, time.Now().Add(31*time.Minute)); code != 0 || out.Len() != 0 {
		t.Fatalf("无 session 键应零输出，得 code=%d out=%q", code, out.String())
	}
}

// ---- 双派提醒（2026-12-02 并入第四源）：端到端集成测试 ----

// setupDualDispatchEnv 构造隔离环境并显式三源全开：生产默认关（配置缺失=
// 全关），既有双派用例须先落 true 配置；默认关行为由
// TestPosttoolRunDualDispatchDefaultOff（Bare 变体）覆盖。
func setupDualDispatchEnv(t *testing.T, sessionID, mainModel string) (dataDir, stateFile string) {
	t.Helper()
	dataDir, stateFile = setupDualDispatchEnvBare(t, sessionID, mainModel)
	if err := dualdispatch.SavePairConfig(dataDir, dualdispatch.PairConfig{
		Scout: true, Reviewer: true, Architect: true,
	}); err != nil {
		t.Fatalf("写双派开关配置: %v", err)
	}
	return dataDir, stateFile
}

// setupDualDispatchEnvBare 构造完全隔离的假 HOME（含 agents/*.md 与 ZCode db
// model_usage）和假数据根，同时清空 paths.DefaultDriveRoots 防其他源触真实盘；
// 不写双派开关配置（默认关用例专用）。
func setupDualDispatchEnvBare(t *testing.T, sessionID, mainModel string) (dataDir, stateFile string) {
	t.Helper()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	origDrives := paths.DefaultDriveRoots
	paths.DefaultDriveRoots = nil
	t.Cleanup(func() { paths.DefaultDriveRoots = origDrives })

	agentsDir := filepath.Join(fakeHome, ".zcode", "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"scout.md":       "---\nname: scout\n---\nbody\n",
		"scout-ds.md":    "---\nname: scout-ds\nbase: scout\nmodel: new-provider-2/deepseek-v4.1-flash\n---\nbody\n",
		"reviewer.md":    "---\nname: reviewer\n---\nbody\n",
		"reviewer-ds.md": "---\nname: reviewer-ds\nbase: reviewer\nmodel: new-provider-2/deepseek-v4.1-flash\n---\nbody\n",
		"coder.md":       "---\nname: coder\n---\nbody\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(agentsDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dbPath := filepath.Join(fakeHome, ".zcode", "cli", "db", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	dsn := "file:" + strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(filepath.ToSlash(dbPath)) + "?mode=rwc"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE model_usage (
		id TEXT PRIMARY KEY,
		session_id TEXT NOT NULL,
		query_source TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		model_id TEXT NOT NULL,
		status TEXT NOT NULL,
		started_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO model_usage VALUES (?,?,?,?,?,?,?)`,
		"u_e2e_1", sessionID, "main_turn", "account:bigmodel", mainModel, "completed", time.Now().UnixMilli(),
	); err != nil {
		t.Fatal(err)
	}

	dataDir = filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dataDir, dualdispatch.StatePath(dataDir)
}

func TestPosttoolRunDualDispatchAgentRemind(t *testing.T) {
	dataDir, stateFile := setupDualDispatchEnv(t, "sess_e2e_1", "GLM-5.4")
	payload := `{"hook_event_name":"PostToolUse","session_id":"sess_e2e_1","tool_name":"Agent","tool_input":{"subagent_type":"scout","prompt":"check"},"tool_response":"done"}`

	start := time.Now()
	var out bytes.Buffer
	code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out)
	elapsed := time.Since(start)
	if code != 0 {
		t.Fatalf("posttool 恒 exit 0，得 %d", code)
	}
	if elapsed >= 3500*time.Millisecond {
		t.Fatalf("hook 整体耗时须 <3.5s，实耗 %v", elapsed)
	}
	trimmed := strings.TrimSpace(out.String())
	if strings.Contains(trimmed, "\n") {
		t.Fatalf("stdout 须为单行 JSON，得:\n%s", out.String())
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		t.Fatalf("stdout 非合法 JSON: %v（%q）", err, trimmed)
	}
	want := dualdispatch.FormatReminder("scout", "scout-ds")
	if m["additionalContext"] != want {
		t.Fatalf("additionalContext 不符:\n得 %q\n要 %q", m["additionalContext"], want)
	}
	rawState, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("状态文件应落于数据根 %s: %v", stateFile, err)
	}
	if !strings.Contains(string(rawState), `"kind":"dispatch"`) || !strings.Contains(string(rawState), `"kind":"reminded"`) {
		t.Fatalf("状态文件应含 dispatch 与 reminded 记录:\n%s", rawState)
	}
}

func TestPosttoolRunDualDispatchNonAgentZeroIO(t *testing.T) {
	dataDir, stateFile := setupDualDispatchEnv(t, "sess_e2e_2", "GLM-5.4")
	payloads := []string{
		`{"hook_event_name":"PostToolUse","session_id":"sess_e2e_2","tool_name":"Read","tool_input":{"file_path":"a.go"},"tool_response":"ok"}`,
		`{"hook_event_name":"PostToolUse","session_id":"sess_e2e_2","tool_name":"Bash","tool_input":{"command":"ls"},"tool_response":"ok"}`,
		`{"hook_event_name":"PostToolUse","session_id":"sess_e2e_2","tool_name":"Agent","tool_input":{"prompt":"no subagent_type"},"tool_response":"ok"}`,
	}
	for _, p := range payloads {
		var out bytes.Buffer
		if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(p), &out); code != 0 || out.Len() != 0 {
			t.Fatalf("非 Agent/空 subagent_type 应静默 exit 0，得 code=%d out=%q（payload=%s）", code, out.String(), p)
		}
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("非 Agent 工具必须零 IO 早退，不应创建状态文件（stat err=%v）", err)
	}
}

func TestPosttoolRunDualDispatchTaskAlias(t *testing.T) {
	dataDir, stateFile := setupDualDispatchEnv(t, "sess_e2e_3", "GLM-5.4")

	// 先派副本 reviewer-ds（静默写入 dispatch）
	var out bytes.Buffer
	twinPayload := `{"hook_event_name":"PostToolUse","session_id":"sess_e2e_3","tool_name":"Agent","tool_input":{"subagent_type":"reviewer-ds"},"tool_response":"ok"}`
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(twinPayload), &out); code != 0 || out.Len() != 0 {
		t.Fatalf("副本派发应静默，得 code=%d out=%q", code, out.String())
	}

	// 再以别名 Task 派源 reviewer：窗口内已有 reviewer-ds，瞬间发成对提醒
	out.Reset()
	start := time.Now()
	taskOK := `{"hook_event_name":"PostToolUse","session_id":"sess_e2e_3","tool_name":"Task","tool_input":{"subagent_type":"reviewer"},"tool_response":"ok"}`
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(taskOK), &out); code != 0 {
		t.Fatalf("已有副本时 Task 派源恒 exit 0，得 %d", code)
	}
	if time.Since(start) >= 1000*time.Millisecond {
		t.Fatalf("已有副本不应进入轮询，实耗 %v", time.Since(start))
	}
	var paired map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &paired); err != nil {
		t.Fatalf("已有副本时 Task 派源输出非合法 JSON: %v（%q）", err, out.String())
	}
	wantPaired := dualdispatch.FormatPairedReminder("reviewer", "reviewer-ds")
	if paired["additionalContext"] != wantPaired {
		t.Fatalf("已有副本时 Task 派源 additionalContext 不符:\n得 %q\n要 %q", paired["additionalContext"], wantPaired)
	}
	rawState, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("状态文件应落于数据根 %s: %v", stateFile, err)
	}
	if !strings.Contains(string(rawState), `"kind":"paired"`) {
		t.Fatalf("状态文件应含 paired 记录:\n%s", rawState)
	}

	// 以别名 Task 单派 scout（无副本）：应输出提醒
	out.Reset()
	taskMiss := `{"hook_event_name":"PostToolUse","session_id":"sess_e2e_3","tool_name":"Task","tool_input":{"subagent_type":"scout"},"tool_response":"ok"}`
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(taskMiss), &out); code != 0 {
		t.Fatalf("Task 单派 scout 恒 exit 0，得 %d", code)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &m); err != nil {
		t.Fatalf("Task 单派输出非合法 JSON: %v（%q）", err, out.String())
	}
	if !strings.Contains(m["additionalContext"], "scout") || !strings.Contains(m["additionalContext"], "scout-ds") {
		t.Fatalf("Task 别名应触发双派提醒，得 %q", m["additionalContext"])
	}
}

func TestPosttoolRunDualDispatchCamelCase(t *testing.T) {
	dataDir, _ := setupDualDispatchEnv(t, "sess_camel_1", "GLM-5.4")
	payload := `{"hook_event_name":"PostToolUse","sessionId":"sess_camel_1","tool_name":"Agent","tool_input":{"subagentType":"scout","prompt":"check"},"tool_response":"done"}`
	var out bytes.Buffer
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttool 恒 exit 0，得 %d", code)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &m); err != nil {
		t.Fatalf("stdout 非合法 JSON: %v（%q）", err, out.String())
	}
	if m["additionalContext"] != dualdispatch.FormatReminder("scout", "scout-ds") {
		t.Fatalf("camelCase subagentType 应触发提醒，得 %q", m["additionalContext"])
	}
}

func TestPosttoolRunDualDispatchDefaultOff(t *testing.T) {
	dataDir, stateFile := setupDualDispatchEnvBare(t, "sess_off_1", "GLM-5.4")
	payload := `{"hook_event_name":"PostToolUse","session_id":"sess_off_1","tool_name":"Agent","tool_input":{"subagent_type":"scout"},"tool_response":"ok"}`
	var out bytes.Buffer
	if code := posttoolRun([]string{"--data", dataDir}, strings.NewReader(payload), &out); code != 0 {
		t.Fatalf("posttool 恒 exit 0，得 %d", code)
	}
	if out.Len() != 0 {
		t.Fatalf("默认关（无配置）应无 additionalContext，得 %q", out.String())
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("默认关不应创建状态文件（stat err=%v）", err)
	}
}

func TestGuardRunDualDispatchPreRecord(t *testing.T) {
	dataDir, stateFile := setupDualDispatchEnv(t, "sess_guard_1", "GLM-5.4")
	payload := `{"hook_event_name":"PreToolUse","session_id":"sess_guard_1","tool_name":"Agent","tool_input":{"subagent_type":"scout-ds","prompt":"check"}}`
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", dataDir, "--dir", t.TempDir()}, strings.NewReader(payload), &out, &errBuf, nil)
	if code != 0 {
		t.Fatalf("guardRun 放行应 exit 0，得 %d", code)
	}
	if !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("guardRun 放行应输出 allow JSON，得 %q", out.String())
	}
	rawState, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("guardRun 放行 scout-ds 应前置落盘状态文件: %v", err)
	}
	if !strings.Contains(string(rawState), `"agent":"scout-ds"`) || !strings.Contains(string(rawState), `"kind":"dispatch"`) {
		t.Fatalf("状态文件应含 scout-ds dispatch 记录:\n%s", rawState)
	}
}
