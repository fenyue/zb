// hookstop_subagent_test.go：Stop hook 子代理未决后台 Bash 守卫接线测试
// （假根+--db/--tasks-index 注入，零真实环境）。不变量：命中输出严格单行
// 两键 block JSON；守卫先于 GapNote/deliveryguard；熔断/空/坏 JSON 零输出
// 且恒 exit 0；任何异常 fail-open。
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/checkpoint"
	"zb/internal/subagentguard"
)

func hookSubagentOpenDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开夹具库: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func hookSubagentExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// newHookSubagentDB 最小 ZCode 夹具库（session/part/message/session_input）。
func newHookSubagentDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db := hookSubagentOpenDB(t, path)
	hookSubagentExec(t, db, `CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT,
		task_type TEXT, last_outcome TEXT, time_updated INTEGER)`)
	hookSubagentExec(t, db, `CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
		time_created INTEGER, data TEXT, sequence INTEGER)`)
	hookSubagentExec(t, db, `CREATE TABLE message(id TEXT, session_id TEXT,
		time_created INTEGER, data TEXT)`)
	hookSubagentExec(t, db, `CREATE TABLE session_input(id TEXT, session_id TEXT, kind TEXT,
		status TEXT, payload TEXT, time_created INTEGER)`)
	return path, db
}

// newHookSubagentTasks 最小 tasks-index 夹具库。
func newHookSubagentTasks(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tasks-index.sqlite")
	db := hookSubagentOpenDB(t, path)
	hookSubagentExec(t, db, `CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, ended_at INTEGER, updated_at INTEGER)`)
	return path, db
}

func hookSubagentSendText(t *testing.T, db *sql.DB, id, sessionID, text string, ms int64) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	hookSubagentExec(t, db, `INSERT INTO session_input(id,session_id,kind,status,payload,time_created)
		VALUES(?,?,'sendText','promoted',?,?)`, id, sessionID, string(payload), ms)
}

func hookSubagentTextPart(t *testing.T, db *sql.DB, id, sessionID string, ms int64, text string, seq int) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"type": "text", "text": text})
	if err != nil {
		t.Fatal(err)
	}
	hookSubagentExec(t, db, `INSERT INTO part(id,message_id,session_id,time_created,data,sequence)
		VALUES(?,'m',?,?,?,?)`, id, sessionID, ms, string(data), seq)
}

// seedHookSubagentUnresolved 建未决子代理场景（窗口 sendText 1000、子会话
// 已终止 updated 5000、后台 Bash part 2000）。
func seedHookSubagentUnresolved(t *testing.T, db *sql.DB, mainID, childID, execID string) {
	t.Helper()
	hookSubagentSendText(t, db, "u1", mainID, "hi", 1000)
	hookSubagentExec(t, db, `INSERT INTO session(id,parent_id,task_type,last_outcome,time_updated)
		VALUES(?,?,?,?,?)`, mainID, nil, "main", nil, 1000)
	hookSubagentExec(t, db, `INSERT INTO session(id,parent_id,task_type,last_outcome,time_updated)
		VALUES(?,?,?,?,?)`, childID, mainID, "subagent_child", "completed", 5000)
	data, err := json.Marshal(map[string]any{
		"type": "tool",
		"tool": "Bash",
		"state": map[string]any{
			"status": "completed",
			"input": map[string]any{
				"command":           "sleep 5 && echo DONE",
				"description":       "后台等待",
				"run_in_background": true,
			},
			"output": "Command running in background with ID: " + execID +
				". Output is being written to: /tmp/hook-bg.log. You will be notified when it completes.",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hookSubagentExec(t, db, `INSERT INTO part(id,message_id,session_id,time_created,data,sequence)
		VALUES('p1','m',?,?,?,1)`, childID, 2000, string(data))
}

// seedHookDeliveryTrigger 建 deliveryguard 双门命中面（用户消息「给我
// 命令」+ 中段代码块 + 末段无代码块）。
func seedHookDeliveryTrigger(t *testing.T, db *sql.DB, mainID string) {
	t.Helper()
	hookSubagentSendText(t, db, "u-dg", mainID, "给我命令", 1000)
	hookSubagentExec(t, db, `INSERT OR IGNORE INTO session(id,parent_id,task_type,last_outcome,time_updated)
		VALUES(?,NULL,'main',NULL,1000)`, mainID)
	hookSubagentTextPart(t, db, "p-mid", mainID, 1001, "跑法：\n```bash\necho hi\n```", 1)
	hookSubagentTextPart(t, db, "p-final", mainID, 1002, "命令见上一条消息。", 2)
}

// TestHookStopSubagent Stop hook 子代理守卫接线全路径。
func TestHookStopSubagent(t *testing.T) {
	const (
		mainID  = "sess_main_hook"
		childID = "sess_sub_hook_1"
		execID  = "exec_11111111-2222-3333-4444-555555555555"
	)

	t.Run("命中未决子代理→单行两键 block", func(t *testing.T) {
		dbPath, db := newHookSubagentDB(t)
		tasksPath, _ := newHookSubagentTasks(t)
		seedHookSubagentUnresolved(t, db, mainID, childID, execID)
		var out bytes.Buffer
		code := hookStopRun([]string{"--db", dbPath, "--tasks-index", tasksPath},
			strings.NewReader(`{"cwd":"/plain","session_id":"`+mainID+`"}`), &out, nil)
		if code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		raw := out.String()
		if strings.Count(raw, "\n") != 1 || !strings.HasSuffix(raw, "\n") {
			t.Fatalf("stdout 应严格单行，得 %q", raw)
		}
		var m map[string]any
		if err := unmarshalStrict(strings.TrimSuffix(raw, "\n"), &m); err != nil {
			t.Fatalf("stdout 非单对象 JSON: %v（%q）", err, raw)
		}
		if len(m) != 2 || m["decision"] != checkpoint.DecisionBlock {
			t.Fatalf("严格两键 block JSON 不符: %v", m)
		}
		reason, _ := m["reason"].(string)
		for _, want := range []string{"子代理", "Stop 拦截", "不要结束回合", childID, execID, "mcp__zb__wait"} {
			if !strings.Contains(reason, want) {
				t.Errorf("reason 缺 %q: %s", want, reason)
			}
		}
	})

	t.Run("熔断→零输出", func(t *testing.T) {
		dbPath, db := newHookSubagentDB(t)
		tasksPath, _ := newHookSubagentTasks(t)
		seedHookSubagentUnresolved(t, db, mainID, childID, execID)
		for _, stdin := range []string{
			`{"cwd":"/plain","session_id":"` + mainID + `","stop_hook_active":true}`,
			`{"cwd":"/plain","session_id":"` + mainID + `","stopHookActive":true}`,
		} {
			var out bytes.Buffer
			if code := hookStopRun([]string{"--db", dbPath, "--tasks-index", tasksPath},
				strings.NewReader(stdin), &out, nil); code != 0 {
				t.Fatalf("恒 exit 0，得 %d", code)
			}
			if out.Len() != 0 {
				t.Fatalf("熔断态 stdout 必须为空，得 %q（stdin=%s）", out.String(), stdin)
			}
		}
	})

	t.Run("未命中→回落 deliveryguard block", func(t *testing.T) {
		dbPath, db := newHookSubagentDB(t)
		tasksPath, _ := newHookSubagentTasks(t)
		seedHookDeliveryTrigger(t, db, mainID)
		var out bytes.Buffer
		if code := hookStopRun([]string{"--db", dbPath, "--tasks-index", tasksPath},
			strings.NewReader(`{"cwd":"/plain","session_id":"`+mainID+`","last_assistant_message":"命令见上一条消息。"}`),
			&out, nil); code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		var m map[string]any
		if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
			t.Fatalf("stdout 非单对象 JSON: %v（%q）", err, out.String())
		}
		if len(m) != 2 || m["decision"] != checkpoint.DecisionBlock {
			t.Fatalf("严格两键 block JSON 不符: %v", m)
		}
		reason, _ := m["reason"].(string)
		if !strings.Contains(reason, "折叠") {
			t.Fatalf("应回落原 deliveryguard block（reason 含折叠），得 %q", reason)
		}
		if strings.Contains(reason, "mcp__zb__wait") {
			t.Fatalf("未命中守卫不应出现子代理指令: %q", reason)
		}
	})

	t.Run("守卫优先于 deliveryguard", func(t *testing.T) {
		dbPath, db := newHookSubagentDB(t)
		tasksPath, _ := newHookSubagentTasks(t)
		seedHookSubagentUnresolved(t, db, mainID, childID, execID)
		seedHookDeliveryTrigger(t, db, mainID)
		var out bytes.Buffer
		if code := hookStopRun([]string{"--db", dbPath, "--tasks-index", tasksPath},
			strings.NewReader(`{"cwd":"/plain","session_id":"`+mainID+`","last_assistant_message":"命令见上一条消息。"}`),
			&out, nil); code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		var m map[string]any
		if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
			t.Fatalf("stdout 非单对象 JSON: %v（%q）", err, out.String())
		}
		reason, _ := m["reason"].(string)
		if !strings.Contains(reason, "mcp__zb__wait") || !strings.Contains(reason, childID) {
			t.Fatalf("守卫应优先命中: %q", reason)
		}
		if strings.Contains(reason, "折叠") {
			t.Fatalf("守卫命中时不应落到 deliveryguard: %q", reason)
		}
	})

	t.Run("守卫优先于 GapNote", func(t *testing.T) {
		dataDir, repo := newLedgerGitRepo(t, mainID)
		// 第二笔提交不入账 → 若走到 GapNote 会输出台账缺口提醒。
		if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("2"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, nil, "add", ".")
		gitIn(t, repo, nil, "commit", "-q", "-m", "second")
		dbPath, db := newHookSubagentDB(t)
		tasksPath, _ := newHookSubagentTasks(t)
		seedHookSubagentUnresolved(t, db, mainID, childID, execID)
		stdin := `{"cwd":"` + strings.ReplaceAll(repo, `\`, `\\`) + `","session_id":"` + mainID + `"}`
		var out bytes.Buffer
		if code := hookStopRun([]string{"--data", dataDir, "--db", dbPath, "--tasks-index", tasksPath},
			strings.NewReader(stdin), &out, nil); code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		var m map[string]any
		if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
			t.Fatalf("stdout 非单对象 JSON: %v（%q）", err, out.String())
		}
		reason, _ := m["reason"].(string)
		if !strings.Contains(reason, "mcp__zb__wait") || !strings.Contains(reason, childID) {
			t.Fatalf("守卫应优先于 GapNote 命中: %q", reason)
		}
		if strings.Contains(reason, "台账缺口提醒") {
			t.Fatalf("守卫命中时不应输出 GapNote: %q", reason)
		}
	})

	t.Run("空/坏 JSON→零输出恒 exit 0", func(t *testing.T) {
		dbPath, db := newHookSubagentDB(t)
		tasksPath, _ := newHookSubagentTasks(t)
		seedHookSubagentUnresolved(t, db, mainID, childID, execID)
		for _, stdin := range []string{"", `{"cwd":`} {
			var out bytes.Buffer
			if code := hookStopRun([]string{"--db", dbPath, "--tasks-index", tasksPath},
				strings.NewReader(stdin), &out, nil); code != 0 {
				t.Fatalf("恒 exit 0，得 %d", code)
			}
			if out.Len() != 0 {
				t.Fatalf("空/坏 JSON stdout 应为空，得 %q", out.String())
			}
		}
	})

	t.Run("缺失库 fail-open→零输出", func(t *testing.T) {
		missingDB := filepath.Join(t.TempDir(), "none.sqlite")
		missingTasks := filepath.Join(t.TempDir(), "none-tasks.sqlite")
		var out bytes.Buffer
		if code := hookStopRun([]string{"--db", missingDB, "--tasks-index", missingTasks},
			strings.NewReader(`{"cwd":"/plain","session_id":"`+mainID+`"}`), &out, nil); code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		if out.Len() != 0 {
			t.Fatalf("缺库 fail-open 应零输出，得 %q", out.String())
		}
	})

	t.Run("仅 --db 派生 tasks 路径（临时路径派生空→不碰宿主）", func(t *testing.T) {
		dbPath, db := newHookSubagentDB(t)
		if got := subagentguard.DeriveTasksIndexPath(dbPath); got != "" {
			t.Fatalf("临时 fixture --db 应派生为空（不碰宿主路径），得 %q", got)
		}
		seedHookSubagentUnresolved(t, db, mainID, childID, execID)
		var out bytes.Buffer
		if code := hookStopRun([]string{"--db", dbPath},
			strings.NewReader(`{"cwd":"/plain","session_id":"`+mainID+`"}`), &out, nil); code != 0 {
			t.Fatalf("恒 exit 0，得 %d", code)
		}
		var m map[string]any
		if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
			t.Fatalf("stdout 非单对象 JSON: %v（%q）", err, out.String())
		}
		reason, _ := m["reason"].(string)
		if !strings.Contains(reason, "mcp__zb__wait") || !strings.Contains(reason, execID) {
			t.Fatalf("仅 --db 应派生 tasks 路径并回落 sendText 命中: %q", reason)
		}
	})
}

// TestHookStopSubagentBudgetAccounting 守卫耗时计入 Stop 链总预算（P0）：
// 注入守卫耗 1.2s（超包内 1s 上限模拟未及时中止），后续机械态等待也按同一
// bud.left() 封顶，总耗 < stopProbeBudget+0.8s；旧实现（守卫在 newCPBudget
// 之前）会额外多出完整 4.2s 预算 → ~5.4s 越界。
func TestHookStopSubagentBudgetAccounting(t *testing.T) {
	dataDir, repo := newCPEnv(t, false)
	orig := subagentGuardRun
	t.Cleanup(func() { subagentGuardRun = orig })

	deadlineCh := make(chan time.Duration, 1)
	const guardCost = 1200 * time.Millisecond
	subagentGuardRun = func(ctx context.Context, dbPath, tasksIndexPath, sessionID string, stderr io.Writer) (bool, string) {
		if dl, ok := ctx.Deadline(); ok {
			deadlineCh <- time.Until(dl)
		} else {
			deadlineCh <- 0
		}
		time.Sleep(guardCost)
		return false, ""
	}

	release := make(chan struct{})
	planned := make(chan struct{})
	deps := &cpDeps{
		head:  func(string) (string, bool) { <-release; return "", false },
		dirty: func(string) int { return 0 },
		plan: func(string) (string, bool) {
			close(planned)
			return "", false
		},
	}
	stdin := cpStdin(repo, "sess-budget-guard")
	t0 := time.Now()
	var out bytes.Buffer
	code := hookStopRun([]string{"--data", dataDir, "--db", filepath.Join(t.TempDir(), "none.db")},
		strings.NewReader(stdin), &out, deps)
	elapsed := time.Since(t0)
	close(release)
	if code != 0 {
		t.Fatalf("恒 exit 0，得 %d", code)
	}
	if out.Len() != 0 {
		t.Fatalf("未命中守卫 stdout 应为空，得 %q", out.String())
	}
	if rem := <-deadlineCh; rem <= 0 || rem > subagentguard.DefaultTimeout+150*time.Millisecond {
		t.Fatalf("守卫 ctx deadline 应取 min(包内 1s, bud.left()): 剩余 %v", rem)
	}
	if limit := stopProbeBudget + 800*time.Millisecond; elapsed >= limit {
		t.Fatalf("守卫耗时未计入 Stop 预算（旧 bug 形态）: elapsed=%v limit=%v", elapsed, limit)
	}
	if elapsed < stopProbeBudget-500*time.Millisecond {
		t.Fatalf("后续机械态未按剩余预算等待，测试未覆盖预算合并: elapsed=%v budget=%v", elapsed, stopProbeBudget)
	}
	t.Logf("守卫注入耗时=%v hookStopRun 总耗时=%v Stop 预算=%v（旧实现会 ~%.1fs 越界）",
		guardCost, elapsed, stopProbeBudget, (guardCost + stopProbeBudget).Seconds())
	select {
	case <-planned:
	case <-time.After(2 * time.Second):
		t.Fatal("释放 head 后机械态未走到 plan")
	}
	time.Sleep(30 * time.Millisecond) // 等 recordStopCheckpoint defer st.Close，防 Windows TempDir 清理竞态
}
