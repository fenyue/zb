// posttool 子命令测试（2026-11-02 三合一）：聚合逻辑纯函数单测 + hint 命中
// 聚合输出集成测。隔离关键：stdin payload 不带 session_id——steer/stale 对
// 无会话键立即静默返回 0（零副作用，不触碰真实 ZCode db 与数据根），hint
// 不需要会话键照常命中，恰好隔离验证「分发+聚合」这一 posttool 自有职责
// （steer/stale 内部行为由各自包测试覆盖）。假根同 hint_cli_test 口径。
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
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
