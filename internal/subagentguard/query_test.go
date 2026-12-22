package subagentguard

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// —— 最小 sqlite 夹具（全部 t.TempDir，零真实环境） ——

func openFixtureSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开夹具库 %s: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func newZCodeFixtureAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建夹具目录 %s: %v", filepath.Dir(path), err)
	}
	db := openFixtureSQLite(t, path)
	mustExec(t, db, `CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT,
		task_type TEXT, last_outcome TEXT, time_updated INTEGER)`)
	mustExec(t, db, `CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
		time_created INTEGER, data TEXT, sequence INTEGER)`)
	mustExec(t, db, `CREATE TABLE message(id TEXT, session_id TEXT,
		time_created INTEGER, data TEXT)`)
	mustExec(t, db, `CREATE TABLE session_input(id TEXT, session_id TEXT, kind TEXT,
		status TEXT, payload TEXT, time_created INTEGER)`)
	return db
}

func newZCodeFixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	return path, newZCodeFixtureAt(t, path)
}

func newTasksFixtureAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("建夹具目录 %s: %v", filepath.Dir(path), err)
	}
	db := openFixtureSQLite(t, path)
	mustExec(t, db, `CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, ended_at INTEGER, updated_at INTEGER)`)
	return db
}

func newTasksFixture(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tasks-index.sqlite")
	return path, newTasksFixtureAt(t, path)
}

func addSession(t *testing.T, db *sql.DB, id string, parent, taskType, outcome any, updated int64) {
	t.Helper()
	mustExec(t, db, `INSERT INTO session(id,parent_id,task_type,last_outcome,time_updated)
		VALUES(?,?,?,?,?)`, id, parent, taskType, outcome, updated)
}

func addPart(t *testing.T, db *sql.DB, id, sessionID string, ms int64, data string, seq int) {
	t.Helper()
	mustExec(t, db, `INSERT INTO part(id,message_id,session_id,time_created,data,sequence)
		VALUES(?,'m',?,?,?,?)`, id, sessionID, ms, data, seq)
}

// bgBashPartData 构造真机形态的后台 Bash part JSON。artifactPath 非空时
// 写入 state.metadata.serialization.artifactPath。
func bgBashPartData(t *testing.T, command, description, execID, outputFile, artifactPath string, runInBackground bool) string {
	t.Helper()
	type input struct {
		Command         string `json:"command,omitempty"`
		Description     string `json:"description,omitempty"`
		RunInBackground bool   `json:"run_in_background"`
	}
	output := "Command running in background with ID: " + execID + "."
	if outputFile != "" {
		output += " Output is being written to: " + outputFile + ". You will be notified when it completes."
	}
	state := map[string]any{
		"status": "completed",
		"input":  input{Command: command, Description: description, RunInBackground: runInBackground},
		"output": output,
	}
	if artifactPath != "" {
		state["metadata"] = map[string]any{
			"serialization": map[string]any{"artifactPath": artifactPath},
		}
	}
	b, err := json.Marshal(map[string]any{"type": "tool", "tool": "Bash", "state": state})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func addBackgroundPart(t *testing.T, db *sql.DB, id, sessionID string, ms int64, command, description, execID, outputFile string, seq int) {
	t.Helper()
	data := bgBashPartData(t, command, description, execID, outputFile, "", true)
	addPart(t, db, id, sessionID, ms, data, seq)
}

func addPromotedSendText(t *testing.T, db *sql.DB, id, sessionID string, ms int64) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"text": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO session_input(id,session_id,kind,status,payload,time_created)
		VALUES(?,?,'sendText','promoted',?,?)`, id, sessionID, string(payload), ms)
}

// addMessageRaw 插一条 message 原始 data（用于负例/坏 JSON）。
func addMessageRaw(t *testing.T, db *sql.DB, id, sessionID string, ms int64, data string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO message(id,session_id,time_created,data) VALUES(?,?,?,?)`,
		id, sessionID, ms, data)
}

// addTaskNotificationMessage 真实形态严格通知：顶层
// inputPresentation="task_notification_steer" + metadata.originMeta.workId。
func addTaskNotificationMessage(t *testing.T, db *sql.DB, id, sessionID, execID string, ms int64) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"inputPresentation": "task_notification_steer",
		"metadata": map[string]any{
			"originMeta": map[string]any{"workId": execID, "backgroundSource": "bash"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	addMessageRaw(t, db, id, sessionID, ms, string(payload))
}

func addBackgroundNotification(t *testing.T, db *sql.DB, id, sessionID, execID string, ms int64) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"text":   "任务 <task-id>" + execID + "</task-id> 已完成",
		"taskId": execID,
		"originMeta": map[string]any{
			"workId": execID, "backgroundSource": "bash",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	addSessionInputRaw(t, db, id, sessionID, "backgroundNotification", "promoted", string(payload), ms)
}

func addSessionInputRaw(t *testing.T, db *sql.DB, id, sessionID, kind, status, payload string, ms int64) {
	t.Helper()
	mustExec(t, db, `INSERT INTO session_input(id,session_id,kind,status,payload,time_created)
		VALUES(?,?,?,?,?,?)`, id, sessionID, kind, status, payload, ms)
}

func addOffPeakTaskStatus(t *testing.T, db *sql.DB, id, sessionID, status string, startedAt, endedAt any) {
	t.Helper()
	mustExec(t, db, `INSERT INTO off_peak_tasks(off_peak_task_id,session_id,status,
		started_at,ended_at,updated_at) VALUES(?,?,?,?,?,?)`,
		id, sessionID, status, startedAt, endedAt, 0)
}

func addOffPeakTask(t *testing.T, db *sql.DB, id, sessionID string, startedAt, endedAt any) {
	t.Helper()
	addOffPeakTaskStatus(t, db, id, sessionID, "running", startedAt, endedAt)
}

// seedUnresolved 建一套最小未决场景：窗口 1000（promoted sendText）、
// 已终止子会话 updated 5000、子会话 part 2000 后台 Bash。
func seedUnresolved(t *testing.T) (zcode string, zdb *sql.DB, tasks string, tdb *sql.DB, execID string) {
	t.Helper()
	zcode, zdb = newZCodeFixture(t)
	tasks, tdb = newTasksFixture(t)
	addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
	addSession(t, zdb, "sess_main", nil, "main", nil, 1000)
	addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
	execID = "exec_11111111-2222-3333-4444-555555555555"
	addBackgroundPart(t, zdb, "p1", "sess_sub_1", 2000, "sleep 30 && echo DONE", "等待后台任务", execID, "/tmp/subagent-bg.log", 1)
	return
}

// TestSubagentGuard 计划测试名契约（表驱动核心组合正/负路径）。
func TestSubagentGuard(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) (string, string)
		want  bool
	}{
		{
			name: "未决子代理后台 Bash→block",
			setup: func(t *testing.T) (string, string) {
				zcode, _, tasks, _, _ := seedUnresolved(t)
				return zcode, tasks
			},
			want: true,
		},
		{
			name: "严格通知已解决→allow",
			setup: func(t *testing.T) (string, string) {
				zcode, zdb, tasks, _, execID := seedUnresolved(t)
				addTaskNotificationMessage(t, zdb, "m1", "sess_sub_1", execID, 3000)
				return zcode, tasks
			},
			want: false,
		},
		{
			name: "last_outcome NULL 仍跑→allow",
			setup: func(t *testing.T) (string, string) {
				zcode, zdb := newZCodeFixture(t)
				tasks, _ := newTasksFixture(t)
				addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
				addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", nil, 5000)
				addBackgroundPart(t, zdb, "p1", "sess_sub_1", 2000, "sleep 30", "", "exec_aaaaaaaa-0000-0000-0000-000000000001", "/tmp/x.log", 1)
				return zcode, tasks
			},
			want: false,
		},
		{
			name: "主会话自己的后台 Bash→allow",
			setup: func(t *testing.T) (string, string) {
				zcode, zdb := newZCodeFixture(t)
				tasks, _ := newTasksFixture(t)
				addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
				addSession(t, zdb, "sess_main", nil, "main", "completed", 5000)
				addBackgroundPart(t, zdb, "p1", "sess_main", 2000, "sleep 30", "", "exec_aaaaaaaa-0000-0000-0000-000000000002", "/tmp/x.log", 1)
				return zcode, tasks
			},
			want: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			zcode, tasks := c.setup(t)
			blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
			if blocked != c.want {
				t.Fatalf("blocked=%v 期望 %v（reason=%q）", blocked, c.want, reason)
			}
			if c.want && !strings.Contains(reason, "mcp__zb__wait") {
				t.Fatalf("block reason 缺等待指令: %q", reason)
			}
			if !c.want && reason != "" {
				t.Fatalf("放行 reason 应为空: %q", reason)
			}
		})
	}
}

// TestSubagentGuardBlockUnresolved 未决子代理后台 Bash → block，reason 含
// 子代理会话 id/exec id/命令/输出文件/等待指令。
func TestSubagentGuardBlockUnresolved(t *testing.T) {
	zcode, _, tasks, _, execID := seedUnresolved(t)
	blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
	if !blocked {
		t.Fatal("未决后台 Bash 应拦截")
	}
	for _, want := range []string{"子代理", "Stop 拦截", "不要结束回合", "sess_sub_1", execID,
		"sleep 30", "/tmp/subagent-bg.log", "mcp__zb__wait"} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason 缺 %q: %s", want, reason)
		}
	}
}

// TestSubagentGuardResolvedNotification 严格已解决正例（message 两种形态
// + 主会话 message + session_input backgroundNotification promoted）与负例
// （普通文本/summary.body/sendText/status=admitted/仅文本 payload/坏 JSON）。
func TestSubagentGuardResolvedNotification(t *testing.T) {
	const execID = "exec_11111111-2222-3333-4444-555555555555"
	cases := []struct {
		name   string
		seed   func(t *testing.T, zdb *sql.DB)
		expect bool // blocked
	}{
		{
			name: "严格 message task_notification_steer 解决（顶层 inputPresentation）",
			seed: func(t *testing.T, zdb *sql.DB) {
				addTaskNotificationMessage(t, zdb, "msg1", "sess_sub_1", execID, 3000)
			},
			expect: false,
		},
		{
			name: "严格 message metadata.inputPresentation 解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addMessageRaw(t, zdb, "msg_nested", "sess_sub_1", 3000,
					`{"metadata":{"inputPresentation":"task_notification","originMeta":{"workId":"`+execID+`"}}}`)
			},
			expect: false,
		},
		{
			name: "主会话 message 严格通知解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addTaskNotificationMessage(t, zdb, "msg_main", "sess_main", execID, 3000)
			},
			expect: false,
		},
		{
			name: "session_input backgroundNotification promoted 解决（主会话）",
			seed: func(t *testing.T, zdb *sql.DB) {
				addBackgroundNotification(t, zdb, "bi1", "sess_main", execID, 3000)
			},
			expect: false,
		},
		{
			name: "session_input backgroundNotification promoted 解决（子会话）",
			seed: func(t *testing.T, zdb *sql.DB) {
				addBackgroundNotification(t, zdb, "bi2", "sess_sub_1", execID, 3000)
			},
			expect: false,
		},
		{
			name: "session_input 仅 originMeta.workId 解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addSessionInputRaw(t, zdb, "bi_origin", "sess_main", "backgroundNotification", "promoted",
					`{"text":"done","originMeta":{"workId":"`+execID+`"}}`, 3000)
			},
			expect: false,
		},
		{
			name: "启动前严格 message 不算解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addTaskNotificationMessage(t, zdb, "msg_old", "sess_sub_1", execID, 1500)
			},
			expect: true,
		},
		{
			name: "普通 message 正文含 exec id 不算解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addMessageRaw(t, zdb, "msg_plain", "sess_sub_1", 3000,
					`{"role":"assistant","parts":[{"type":"text","text":"后台 `+execID+` 已完成"}]}`)
			},
			expect: true,
		},
		{
			name: "summary.body 含 exec id 不算解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addMessageRaw(t, zdb, "msg_summary", "sess_sub_1", 3000,
					`{"summary":{"body":"总结 `+execID+`"},"metadata":{"originMeta":{"workId":"`+execID+`"}}}`)
			},
			expect: true,
		},
		{
			name: "session_input sendText payload 含 exec id 不算解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				// 同毫秒（2000）不把 sendText 窗口推过 part 启动点，又能检验 kind 过滤。
				addSessionInputRaw(t, zdb, "si_text", "sess_main", "sendText", "promoted",
					`{"text":"看 `+execID+`","taskId":"`+execID+`"}`, 2000)
			},
			expect: true,
		},
		{
			name: "backgroundNotification status=admitted 不算解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addSessionInputRaw(t, zdb, "bi_adm", "sess_main", "backgroundNotification", "admitted",
					`{"text":"done","taskId":"`+execID+`","originMeta":{"workId":"`+execID+`"}}`, 3000)
			},
			expect: true,
		},
		{
			name: "backgroundNotification promoted 仅文本含 exec id 不算解决",
			seed: func(t *testing.T, zdb *sql.DB) {
				addSessionInputRaw(t, zdb, "bi_textonly", "sess_main", "backgroundNotification", "promoted",
					`{"text":"任务 `+execID+` 完成"}`, 3000)
			},
			expect: true,
		},
		{
			name: "坏 message JSON 跳过该行仍拦截",
			seed: func(t *testing.T, zdb *sql.DB) {
				addMessageRaw(t, zdb, "msg_bad", "sess_sub_1", 3000,
					`{"inputPresentation":"task_notification","metadata":{"originMeta":{"workId":"`+execID+`"`)
				addSessionInputRaw(t, zdb, "bi_bad", "sess_main", "backgroundNotification", "promoted",
					`{"taskId":"`+execID, 3001)
			},
			expect: true,
		},
		{
			name: "坏 message JSON 跳过不影响后续严格通知",
			seed: func(t *testing.T, zdb *sql.DB) {
				addMessageRaw(t, zdb, "msg_bad2", "sess_sub_1", 2900, `{"broken":"`+execID)
				addTaskNotificationMessage(t, zdb, "msg_good", "sess_sub_1", execID, 3000)
			},
			expect: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			zcode, zdb, tasks, _, id := seedUnresolved(t)
			if id != execID {
				t.Fatalf("fixture exec id 失配: %s", id)
			}
			c.seed(t, zdb)
			blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
			if blocked != c.expect {
				t.Fatalf("blocked=%v 期望 %v（reason=%q）", blocked, c.expect, reason)
			}
			if !c.expect && reason != "" {
				t.Fatalf("放行时 reason 应为空，得 %q", reason)
			}
		})
	}
}

// TestSubagentGuardTerminalChildOnly 只打已终止的直接子代理：last_outcome
// NULL/空串仍跑→放行；窗口外旧子会话/旧 part→放行；主会话自己的后台
// Bash→放行；workflow_child/孙代理不处理→放行。
func TestSubagentGuardTerminalChildOnly(t *testing.T) {
	const execID = "exec_aaaaaaaa-0000-0000-0000-000000000001"

	t.Run("last_outcome NULL 仍运行→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", nil, 5000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 2000, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("last_outcome NULL 应放行，得 reason=%q", reason)
		}
	})

	t.Run("last_outcome 空串视为未终止→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 2000, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("last_outcome 空串应放行，得 reason=%q", reason)
		}
	})

	t.Run("子会话时间在窗口外→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 10000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 20000, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("子会话窗口外应放行，得 reason=%q", reason)
		}
	})

	t.Run("part 时间在窗口外→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 500, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("part 窗口外应放行，得 reason=%q", reason)
		}
	})

	t.Run("主会话自己的后台 Bash→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_main", nil, "main", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_main", 2000, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("主会话自己的后台 Bash 不应拦截，得 reason=%q", reason)
		}
	})

	t.Run("workflow_child 非子代理目标→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_wf", "sess_main", "workflow_child", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_wf", 2000, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("workflow_child 不在范围应放行，得 reason=%q", reason)
		}
	})

	t.Run("孙代理不递归→放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		addSession(t, zdb, "sess_grand", "sess_sub_1", "subagent_child", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_grand", 2000, "sleep 30", "desc", execID, "/tmp/x.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("孙代理不递归应放行，得 reason=%q", reason)
		}
	})
}

// TestSubagentGuardOffPeakWindow tasks-index 当前运行行 started_at 窗口
// 生效：子会话 part 早于最新 session_input sendText 也不漏；已结束/非
// running 脏行不遮蔽；started_at=0 不采用（回落 sendText）。
func TestSubagentGuardOffPeakWindow(t *testing.T) {
	const execID = "exec_487defca-fdd9-4a80-99be-248803b32e66"
	t.Run("运行行窗口覆盖早于最新 sendText 的子会话命令", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, tdb := newTasksFixture(t)
		addOffPeakTask(t, tdb, "op-running", "sess_main", int64(10000), nil)
		addPromotedSendText(t, zdb, "u-late", "sess_main", 20000)
		// 已结束行（started_at 更大）不应被选中。
		addOffPeakTask(t, tdb, "op-done", "sess_main", int64(30000), int64(40000))
		addSession(t, zdb, "sess_main", nil, "main", nil, 10000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 12000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 11000, "go test ./...", "测试", execID, "/tmp/op.log", 1)

		blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
		if !blocked {
			t.Fatal("闲时运行行窗口应覆盖早于最新 sendText 的子会话后台命令")
		}
		for _, want := range []string{"sess_sub_1", execID, "go test ./...", "/tmp/op.log"} {
			if !strings.Contains(reason, want) {
				t.Errorf("reason 缺 %q: %s", want, reason)
			}
		}
	})

	t.Run("cancelled ended NULL 脏行不遮蔽 running 行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, tdb := newTasksFixture(t)
		addOffPeakTask(t, tdb, "op-running", "sess_main", int64(10000), nil)
		addOffPeakTaskStatus(t, tdb, "op-cancelled", "sess_main", "cancelled", int64(30000), nil)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 12000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 11000, "go test ./...", "", execID, "/tmp/op.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); !blocked {
			t.Fatalf("cancelled 脏行不应遮蔽 running 行，得 reason=%q", reason)
		}
	})

	t.Run("started_at=0 脏行不采用回落 sendText", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, tdb := newTasksFixture(t)
		addOffPeakTask(t, tdb, "op-zero", "sess_main", int64(0), nil)
		addPromotedSendText(t, zdb, "u1", "sess_main", 5000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 6000)
		// part 4000 早于 sendText 窗口 5000：若误用 started_at=0（全窗口）会误拦。
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 4000, "sleep 5", "", execID, "/tmp/f.log", 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("started_at=0 应被忽略并回落 sendText 窗口（排除旧 part），得 reason=%q", reason)
		}
	})
}

// TestSubagentGuardFallbackWindow 无可用闲时窗口时回落 session_input 最近
// promoted sendText；两者都没有直接放行。
func TestSubagentGuardFallbackWindow(t *testing.T) {
	t.Run("tasks-index 缺失回落 sendText", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 5000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 7000)
		execID := "exec_bbbbbbbb-0000-0000-0000-000000000001"
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 6000, "sleep 5", "", execID, "/tmp/f.log", 1)
		missingTasks := filepath.Join(t.TempDir(), "no-tasks-index.sqlite")
		blocked, reason := Run(zcode, missingTasks, "sess_main", io.Discard)
		if !blocked || !strings.Contains(reason, execID) {
			t.Fatalf("回落 sendText 窗口应拦截: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("已结束闲时行不参与窗口仍回落 sendText", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, tdb := newTasksFixture(t)
		// 已结束行 started_at=8000 若被误用会把 6000 的 part 排除；正确回落到 sendText 5000。
		addOffPeakTask(t, tdb, "op-done", "sess_main", int64(8000), int64(9000))
		addPromotedSendText(t, zdb, "u1", "sess_main", 5000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 7000)
		execID := "exec_bbbbbbbb-0000-0000-0000-000000000002"
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 6000, "sleep 5", "", execID, "/tmp/f.log", 1)
		blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
		if !blocked {
			t.Fatalf("应回落 sendText 窗口拦截，得 reason=%q", reason)
		}
	})

	t.Run("无窗口直接放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addSession(t, zdb, "sess_main", nil, "main", nil, 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", "sess_sub_1", 2000, "sleep 5", "", "exec_bbbbbbbb-0000-0000-0000-000000000003", "/tmp/f.log", 1)
		// 非 promoted 的 sendText 不算窗口。
		addSessionInputRaw(t, zdb, "u1", "sess_main", "sendText", "admitted", `{"text":"hi"}`, 1000)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked {
			t.Fatalf("无窗口应直接放行，得 reason=%q", reason)
		}
	})
}

// TestSubagentGuardFailOpen 坏 JSON/缺表/缺文件/坏库/0 字节/目录/空参数→放行不 panic。
func TestSubagentGuardFailOpen(t *testing.T) {
	t.Run("坏 JSON part", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		bad := `{"type":"tool","tool":"Bash","state":{"input":{"run_in_background":true},` +
			`"output":"Command running in background with ID: exec_deadbeef-0000"`
		addPart(t, zdb, "p_bad", "sess_sub_1", 2000, bad, 1)
		if blocked, reason := Run(zcode, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("坏 JSON 应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("缺 part 表", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "partial.sqlite")
		db := openFixtureSQLite(t, path)
		mustExec(t, db, `CREATE TABLE session_input(id TEXT, session_id TEXT, kind TEXT,
			status TEXT, payload TEXT, time_created INTEGER)`)
		mustExec(t, db, `CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT,
			task_type TEXT, last_outcome TEXT, time_updated INTEGER)`)
		addPromotedSendText(t, db, "u1", "sess_main", 1000)
		addSession(t, db, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		tasks := filepath.Join(t.TempDir(), "no-tasks.sqlite")
		if blocked, reason := Run(path, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("缺 part 表应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("缺 message 表", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nomsg.sqlite")
		db := openFixtureSQLite(t, path)
		mustExec(t, db, `CREATE TABLE session_input(id TEXT, session_id TEXT, kind TEXT,
			status TEXT, payload TEXT, time_created INTEGER)`)
		mustExec(t, db, `CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT,
			task_type TEXT, last_outcome TEXT, time_updated INTEGER)`)
		mustExec(t, db, `CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
			time_created INTEGER, data TEXT, sequence INTEGER)`)
		addPromotedSendText(t, db, "u1", "sess_main", 1000)
		addSession(t, db, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		addBackgroundPart(t, db, "p1", "sess_sub_1", 2000, "sleep 5", "", "exec_cccccccc-0000-0000-0000-000000000001", "/tmp/x.log", 1)
		tasks := filepath.Join(t.TempDir(), "no-tasks.sqlite")
		if blocked, reason := Run(path, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("缺 message 表应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("缺 session 表", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nosession.sqlite")
		db := openFixtureSQLite(t, path)
		mustExec(t, db, `CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
			time_created INTEGER, data TEXT, sequence INTEGER)`)
		_ = db
		tasksPath, tasksDB := newTasksFixture(t)
		addOffPeakTask(t, tasksDB, "op", "sess_main", int64(1000), nil)
		if blocked, reason := Run(path, tasksPath, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("缺 session 表应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("缺 session_input 表", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "noinput.sqlite")
		db := openFixtureSQLite(t, path)
		mustExec(t, db, `CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT,
			task_type TEXT, last_outcome TEXT, time_updated INTEGER)`)
		mustExec(t, db, `CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
			time_created INTEGER, data TEXT, sequence INTEGER)`)
		mustExec(t, db, `CREATE TABLE message(id TEXT, session_id TEXT,
			time_created INTEGER, data TEXT)`)
		_ = db
		tasks := filepath.Join(t.TempDir(), "no-tasks.sqlite")
		if blocked, reason := Run(path, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("缺 session_input 表应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("缺 session_input 表（有闲时窗口）", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "noinput2.sqlite")
		db := openFixtureSQLite(t, path)
		mustExec(t, db, `CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT,
			task_type TEXT, last_outcome TEXT, time_updated INTEGER)`)
		mustExec(t, db, `CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
			time_created INTEGER, data TEXT, sequence INTEGER)`)
		mustExec(t, db, `CREATE TABLE message(id TEXT, session_id TEXT,
			time_created INTEGER, data TEXT)`)
		addSession(t, db, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		addBackgroundPart(t, db, "p1", "sess_sub_1", 2000, "sleep 5", "", "exec_cccccccc-0000-0000-0000-000000000002", "/tmp/x.log", 1)
		tasksPath, tasksDB := newTasksFixture(t)
		addOffPeakTask(t, tasksDB, "op", "sess_main", int64(1000), nil)
		if blocked, reason := Run(path, tasksPath, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("缺 session_input 表（有窗口）应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("缺文件", func(t *testing.T) {
		missingDB := filepath.Join(t.TempDir(), "none.sqlite")
		missingTasks := filepath.Join(t.TempDir(), "none-tasks.sqlite")
		if blocked, reason := Run(missingDB, missingTasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("缺库文件应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("坏库文件", func(t *testing.T) {
		badDB := filepath.Join(t.TempDir(), "garbage.sqlite")
		if err := os.WriteFile(badDB, []byte("this is not a sqlite database"), 0o644); err != nil {
			t.Fatal(err)
		}
		tasks := filepath.Join(t.TempDir(), "none-tasks.sqlite")
		if blocked, reason := Run(badDB, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("坏库文件应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("0 字节库文件", func(t *testing.T) {
		emptyDB := filepath.Join(t.TempDir(), "empty.sqlite")
		if err := os.WriteFile(emptyDB, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		tasks := filepath.Join(t.TempDir(), "none-tasks.sqlite")
		if blocked, reason := Run(emptyDB, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("0 字节库应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("目录路径", func(t *testing.T) {
		dirDB := t.TempDir()
		tasks := filepath.Join(t.TempDir(), "none-tasks.sqlite")
		if blocked, reason := Run(dirDB, tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("目录路径应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("空 session", func(t *testing.T) {
		zcode, _, tasks, _, _ := seedUnresolved(t)
		if blocked, reason := Run(zcode, tasks, "   ", io.Discard); blocked || reason != "" {
			t.Fatalf("空 session 应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("空 dbPath", func(t *testing.T) {
		_, _, tasks, _, _ := seedUnresolved(t)
		if blocked, reason := Run("", tasks, "sess_main", io.Discard); blocked || reason != "" {
			t.Fatalf("空 dbPath 应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
	})
}

// TestSubagentGuardCapAndOrder 多条未决：最多列 5 条、顺序稳定（按启动
// 时间/会话/exec 排序）、摘要截断、总长 ≤2000 rune；5000 rune session id
// 字段级截断仍保留完整 exec id。
func TestSubagentGuardCapAndOrder(t *testing.T) {
	t.Run("封顶 5 条且顺序稳定", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 20000)
		type launch struct {
			ms  int64
			id  string
			seq int
		}
		launches := []launch{
			{8000, "exec_00000008-0000-0000-0000-000000000000", 8},
			{2000, "exec_00000001-0000-0000-0000-000000000000", 1},
			{6000, "exec_00000005-0000-0000-0000-000000000000", 5},
			{4000, "exec_00000003-0000-0000-0000-000000000000", 3},
			{9000, "exec_00000009-0000-0000-0000-000000000000", 9},
			{3000, "exec_00000002-0000-0000-0000-000000000000", 2},
			{7000, "exec_00000006-0000-0000-0000-000000000000", 6},
			{5000, "exec_00000004-0000-0000-0000-000000000000", 4},
		}
		longCmd := strings.Repeat("长命令abc", 50)
		for _, l := range launches {
			addBackgroundPart(t, zdb, fmt.Sprintf("p%d", l.seq), "sess_sub_1", l.ms,
				longCmd, "描述", l.id, "/tmp/cap.log", l.seq)
		}
		blocked1, reason1 := Run(zcode, tasks, "sess_main", io.Discard)
		blocked2, reason2 := Run(zcode, tasks, "sess_main", io.Discard)
		if !blocked1 || !blocked2 {
			t.Fatal("多条未决应拦截")
		}
		if reason1 != reason2 {
			t.Fatal("两次 Run 的 reason 应稳定一致")
		}
		if !utf8.ValidString(reason1) {
			t.Fatal("reason 应为合法 UTF-8")
		}
		if n := utf8.RuneCountInString(reason1); n > maxReasonRunes {
			t.Fatalf("reason 长 %d rune 超上限 %d", n, maxReasonRunes)
		}
		if n := strings.Count(reason1, "未决后台命令"); n != maxListed {
			t.Fatalf("应恰好列 %d 条，实得 %d: %s", maxListed, n, reason1)
		}
		order := []string{
			"exec_00000001-0000-0000-0000-000000000000",
			"exec_00000002-0000-0000-0000-000000000000",
			"exec_00000003-0000-0000-0000-000000000000",
			"exec_00000004-0000-0000-0000-000000000000",
			"exec_00000005-0000-0000-0000-000000000000",
		}
		lastIdx := -1
		for _, id := range order {
			idx := strings.Index(reason1, id)
			if idx < 0 {
				t.Fatalf("缺第 %s 条: %s", id, reason1)
			}
			if idx <= lastIdx {
				t.Fatalf("顺序不稳定/非升序: %s", reason1)
			}
			lastIdx = idx
		}
		for _, hidden := range []string{"exec_00000006-", "exec_00000008-", "exec_00000009-"} {
			if strings.Contains(reason1, hidden) {
				t.Fatalf("第 6 条起不应列出: %s", hidden)
			}
		}
		if !strings.Contains(reason1, "…") {
			t.Fatalf("超长命令应被截断带省略号: %s", reason1)
		}
		if strings.Contains(reason1, longCmd) {
			t.Fatal("完整超长命令不应出现在 reason")
		}
	})

	t.Run("极长路径下总长上界", func(t *testing.T) {
		items := make([]BackgroundLaunch, 0, 5)
		longPath := "/tmp/" + strings.Repeat("路径x", 2000)
		longCmd := strings.Repeat("命令", 2000)
		for i := 0; i < 5; i++ {
			items = append(items, BackgroundLaunch{
				SessionID:  "sess_sub_long",
				ExecID:     fmt.Sprintf("exec_%08d-0000-0000-0000-000000000000", i),
				Command:    longCmd,
				OutputFile: longPath,
				LaunchMs:   int64(i),
			})
		}
		reason := FormatReason(items)
		if !utf8.ValidString(reason) {
			t.Fatal("reason 应为合法 UTF-8")
		}
		if n := utf8.RuneCountInString(reason); n > maxReasonRunes {
			t.Fatalf("reason 长 %d rune 超上限 %d", n, maxReasonRunes)
		}
		if !strings.Contains(reason, "mcp__zb__wait") {
			t.Fatalf("长内容截断后仍须保留动作指令: %s", reason)
		}
	})

	t.Run("5000 rune session id 截断保留完整 exec id", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		hugeID := strings.Repeat("s", 5000)
		const execID = "exec_487defca-fdd9-4a80-99be-248803b32e66"
		addSession(t, zdb, hugeID, "sess_main", "subagent_child", "completed", 5000)
		addBackgroundPart(t, zdb, "p1", hugeID, 2000, "go test ./...", "desc", execID, "/tmp/huge.log", 1)
		blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
		if !blocked {
			t.Fatal("超长 session id 仍应拦截")
		}
		if !utf8.ValidString(reason) {
			t.Fatal("reason 应为合法 UTF-8")
		}
		if n := utf8.RuneCountInString(reason); n > maxReasonRunes {
			t.Fatalf("reason %d rune 超上限 %d", n, maxReasonRunes)
		}
		if !strings.Contains(reason, execID) || !strings.Contains(reason, "mcp__zb__wait") {
			t.Fatalf("首条应含完整 exec id 与动作指令: %s", reason)
		}
		if strings.Contains(reason, hugeID) {
			t.Fatal("5000 rune session id 应被截断")
		}
	})
}

// TestSubagentGuardRealShape 按 dfe8 真实字段值构造：同子代理三条后台
// Bash，其中两条未决、一条已有严格 task-notification → 只列两条未决。
func TestSubagentGuardRealShape(t *testing.T) {
	zcode, zdb := newZCodeFixture(t)
	tasks, tdb := newTasksFixture(t)
	const (
		mainID      = "sess_offpeak_dfe8_main"
		childID     = "sess_subagent_agent_10165227-7c9a-4dc1-a1c0-15f2b7590311"
		unresolved1 = "exec_487defca-fdd9-4a80-99be-248803b32e66"
		unresolved2 = "exec_870ea97a-bc5a-4eba-b162-8c97f6a87363"
		resolvedID  = "exec_3c0b0d37-fea3-4f49-ba49-93a201cade4d"
	)
	base := time.Date(2026, 12, 18, 1, 48, 0, 0, time.UTC).UnixMilli()
	launch1 := time.Date(2026, 12, 18, 1, 50, 0, 0, time.UTC).UnixMilli()
	launch2 := time.Date(2026, 12, 18, 1, 51, 0, 0, time.UTC).UnixMilli()
	launch3 := time.Date(2026, 12, 18, 1, 52, 0, 0, time.UTC).UnixMilli()
	notifyAt := time.Date(2026, 12, 18, 1, 54, 17, 0, time.UTC).UnixMilli()

	addOffPeakTask(t, tdb, "op-dfe8", mainID, base, nil)
	addSession(t, zdb, mainID, nil, "root", nil, base)
	addSession(t, zdb, childID, mainID, "subagent_child", "completed", launch3+60000)

	part1 := `{"type":"tool","tool":"Bash","state":{"status":"completed",` +
		`"input":{"command":"go test ./... -count=1","description":"全仓测试","run_in_background":true},` +
		`"output":"Command running in background with ID: ` + unresolved1 +
		`. Output is being written to: C:\\tmp\\bg-487defca.output. You will be notified when it completes.",` +
		`"metadata":{"serialization":{"artifactPath":"C:\\tmp\\bg-487defca.output"}}}}`
	addPart(t, zdb, "p1", childID, launch1, part1, 1)

	part2 := `{"type":"tool","tool":"Bash","state":{"status":"completed",` +
		`"input":{"command":"bash scripts/build.sh","description":"构建","run_in_background":true},` +
		`"output":"Command running in background with ID: ` + unresolved2 + `. ",` +
		`"metadata":{"serialization":{"artifactPath":"C:\\tmp\\bg-870ea97a.output"}}}}`
	addPart(t, zdb, "p2", childID, launch2, part2, 2)

	addBackgroundPart(t, zdb, "p3", childID, launch3,
		"cmd /c dir", "列目录", resolvedID, `C:\tmp\bg-3c0b0d37.output`, 3)
	// 真实嵌套字段形态：metadata.inputPresentation + metadata.originMeta.
	// workId（顶层 inputPresentation 兼容已由 ResolvedNotification 覆盖）。
	addMessageRaw(t, zdb, "msg-notify", childID, notifyAt,
		`{"metadata":{"inputPresentation":"task_notification_steer","originMeta":{"backgroundSource":"bash","workId":"`+resolvedID+`"}}}`)

	blocked, reason := Run(zcode, tasks, mainID, io.Discard)
	if !blocked {
		t.Fatal("dfe8 真形态应拦截（两条未决）")
	}
	if n := strings.Count(reason, "未决后台命令"); n != 2 {
		t.Fatalf("应只列 2 条未决，实得 %d: %s", n, reason)
	}
	for _, want := range []string{
		"子代理", "Stop 拦截", "不要结束回合",
		childID, unresolved1, unresolved2,
		"go test ./...", "build.sh",
		`C:\tmp\bg-487defca.output`, `C:\tmp\bg-870ea97a.output`,
		"mcp__zb__wait",
	} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason 缺 %q: %s", want, reason)
		}
	}
	if strings.Contains(reason, resolvedID) {
		t.Fatalf("已通知的 exec 不应列为未决: %s", reason)
	}
}

// TestSubagentGuardMarkerVariants Run 级 marker 变体/多 marker：tab+双空格+
// 大写十六进制可识别；同 part 两个 marker 第二条未通知也拦；第一条已通知
// 时只列第二条。
func TestSubagentGuardMarkerVariants(t *testing.T) {
	const upperID = "exec_ABCDEF01-2345-6789-ABCD-EF0123456789"
	zcode, zdb := newZCodeFixture(t)
	tasks, _ := newTasksFixture(t)
	addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
	addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
	output := "command  running\tin background with id:\t" + upperID +
		". Output is being written to: /tmp/upper.log. You will be notified."
	data := mustJSON(t, map[string]any{
		"type": "tool", "tool": "Bash",
		"state": map[string]any{
			"input":  map[string]any{"command": "echo hi", "run_in_background": true},
			"output": output,
		},
	})
	addPart(t, zdb, "p1", "sess_sub_1", 2000, data, 1)
	blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
	if !blocked || !strings.Contains(reason, upperID) || !strings.Contains(reason, "/tmp/upper.log") {
		t.Fatalf("变体 marker 应拦截并保留大写 id/路径: blocked=%v reason=%q", blocked, reason)
	}

	// 一个 part 输出两个 marker：第二条未通知也要拦，第一条严格通知后放行。
	const id1 = "exec_11111111-1111-1111-1111-111111111111"
	const id2 = "exec_22222222-2222-2222-2222-222222222222"
	zcode2, zdb2 := newZCodeFixture(t)
	tasks2, _ := newTasksFixture(t)
	addPromotedSendText(t, zdb2, "u1", "sess_main", 1000)
	addSession(t, zdb2, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
	out2 := "Command running in background with ID: " + id1 +
		". Output is being written to: /tmp/m1.log. You will be notified. " +
		"Command running in background with ID: " + id2 +
		". Output is being written to: /tmp/m2.log. You will be notified."
	data2 := mustJSON(t, map[string]any{
		"type": "tool", "tool": "Bash",
		"state": map[string]any{
			"input":  map[string]any{"command": "two bgs", "run_in_background": true},
			"output": out2,
		},
	})
	addPart(t, zdb2, "p1", "sess_sub_1", 2000, data2, 1)
	blocked, reason = Run(zcode2, tasks2, "sess_main", io.Discard)
	if !blocked || !strings.Contains(reason, id1) || !strings.Contains(reason, id2) || strings.Count(reason, "未决后台命令") != 2 {
		t.Fatalf("双 marker 应列两条未决: blocked=%v reason=%q", blocked, reason)
	}
	// 仅第一条收到严格通知 → 只剩第二条未决。
	addTaskNotificationMessage(t, zdb2, "m1", "sess_sub_1", id1, 3000)
	blocked, reason = Run(zcode2, tasks2, "sess_main", io.Discard)
	if !blocked || !strings.Contains(reason, id2) || strings.Contains(reason, id1) {
		t.Fatalf("第一条已通知后应只列第二条未决: blocked=%v reason=%q", blocked, reason)
	}
}

// TestSubagentGuardPercentPath 临时目录名含 %20：roDSN 必须先转义 %→%25
// 才能正确打开只读库并命中。
func TestSubagentGuardPercentPath(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dir%20name")
	zcode := filepath.Join(dir, "db.sqlite")
	zdb := newZCodeFixtureAt(t, zcode)
	tasks, _ := newTasksFixture(t)
	addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
	addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
	execID := "exec_11111111-2222-3333-4444-555555555555"
	addBackgroundPart(t, zdb, "p1", "sess_sub_1", 2000, "echo percent", "", execID, "/tmp/p.log", 1)
	blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
	if !blocked || !strings.Contains(reason, execID) {
		t.Fatalf("含 %%20 路径应正常查询并拦截: blocked=%v reason=%q", blocked, reason)
	}
}

// TestSubagentGuardDeriveTasksIndexPath 仅标准布局派生 tasks-index 路径
// （Windows/Linux 字面路径 + 标准假 home 布局），非标准临时/任意路径返回
// 空字符串（不碰宿主 ~/.zcode）；RunContext 空 tasksIndexPath 时按派生走。
func TestSubagentGuardDeriveTasksIndexPath(t *testing.T) {
	if got, want := DeriveTasksIndexPath(`C:\Users\x\.zcode\cli\db\db.sqlite`),
		`C:\Users\x\.zcode\v2\tasks-index.sqlite`; got != want {
		t.Fatalf("Windows 标准布局派生不符: got=%q want=%q", got, want)
	}
	if got, want := DeriveTasksIndexPath(`/Users/x/.zcode/cli/db/db.sqlite`),
		`/Users/x/.zcode/v2/tasks-index.sqlite`; got != want {
		t.Fatalf("Linux 标准布局派生不符: got=%q want=%q", got, want)
	}
	home := filepath.Join(t.TempDir(), "home")
	standardDB := filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
	if got, want := DeriveTasksIndexPath(standardDB),
		filepath.Join(home, ".zcode", "v2", "tasks-index.sqlite"); got != want {
		t.Fatalf("临时 home 标准布局派生不符: got=%q want=%q", got, want)
	}
	// 非标准路径一律返回空：临时 fixture db.sqlite / 其它盘任意路径 / Linux tmp。
	for _, nonStandard := range []string{
		filepath.Join(t.TempDir(), "db.sqlite"),
		`R:\tmp\proj\db.sqlite`,
		`/tmp/proj/db.sqlite`,
		`C:\Users\x\.zcode\cli\db\other.sqlite`,
		`C:\Users\x\.zcode\db\cli\db.sqlite`,
		"",
	} {
		if got := DeriveTasksIndexPath(nonStandard); got != "" {
			t.Fatalf("非标准路径 %q 应派生为空，得 %q", nonStandard, got)
		}
	}

	// 真实标准布局（假 home）下 Run 传空 tasksIndexPath：走派生 tasks 窗口。
	root := t.TempDir()
	zcode := filepath.Join(root, ".zcode", "cli", "db", "db.sqlite")
	tasks := filepath.Join(root, ".zcode", "v2", "tasks-index.sqlite")
	zdb := newZCodeFixtureAt(t, zcode)
	tdb := newTasksFixtureAt(t, tasks)
	execID := "exec_77777777-7777-7777-7777-777777777777"
	addOffPeakTask(t, tdb, "op-derived", "sess_main", int64(10000), nil)
	addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 12000)
	addBackgroundPart(t, zdb, "p1", "sess_sub_1", 11000, "derived path", "", execID, "/tmp/d.log", 1)
	blocked, reason := RunContext(context.Background(), zcode, "", "sess_main", io.Discard)
	if !blocked || !strings.Contains(reason, execID) {
		t.Fatalf("空 tasksIndexPath 应派生并生效: blocked=%v reason=%q", blocked, reason)
	}
}

// TestSubagentGuardHugePartDeadline 超大 part 长度上限快速 fail-open：
// 8MB 合法 part + 150ms deadline 不解析、快速返回 blocked=false；中小多行
// part 正常循环不误伤；取消 ctx 多行快速放行。
func TestSubagentGuardHugePartDeadline(t *testing.T) {
	t.Run("8MB part 150ms deadline 快速 fail-open", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_main", nil, "main", nil, 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		bigOutput := "Command running in background with ID: exec_88888888-8888-8888-8888-888888888888. " +
			"Output is being written to: /tmp/big.log. " + strings.Repeat("x", 8<<20)
		data := mustJSON(t, map[string]any{
			"type": "tool", "tool": "Bash",
			"state": map[string]any{
				"input":  map[string]any{"command": "big", "run_in_background": true},
				"output": bigOutput,
			},
		})
		if len(data) <= maxPartBytes {
			t.Fatalf("夹具应超过 maxPartBytes: %d", len(data))
		}
		addPart(t, zdb, "p_big", "sess_sub_1", 2000, data, 1)

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		blocked, reason := RunContext(ctx, zcode, tasks, "sess_main", io.Discard)
		el := time.Since(t0)
		if blocked || reason != "" {
			t.Fatalf("超长 part 应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
		if el >= 900*time.Millisecond {
			t.Fatalf("8MB part 150ms ctx 应快速 fail-open，实耗 %v", el)
		}
		t.Logf("8MB part + 150ms ctx fail-open 耗时=%v", el)
	})

	t.Run("多行中小 part 循环不误伤", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		for i := 0; i < 200; i++ {
			data := `{"type":"tool","tool":"Bash","state":{"input":{"run_in_background":false},"output":""}}`
			addPart(t, zdb, fmt.Sprintf("p_skip_%d", i), "sess_sub_1", 1500, data, i+1)
		}
		execID := "exec_99999999-9999-9999-9999-999999999999"
		addBackgroundPart(t, zdb, "p_ok", "sess_sub_1", 2000, "echo ok", "", execID, "/tmp/ok.log", 300)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		blocked, reason := RunContext(ctx, zcode, tasks, "sess_main", io.Discard)
		if !blocked || !strings.Contains(reason, execID) {
			t.Fatalf("中小 part 行不应被误伤: blocked=%v reason=%q", blocked, reason)
		}
	})

	t.Run("取消 ctx 多行快速放行", func(t *testing.T) {
		zcode, zdb := newZCodeFixture(t)
		tasks, _ := newTasksFixture(t)
		addPromotedSendText(t, zdb, "u1", "sess_main", 1000)
		addSession(t, zdb, "sess_sub_1", "sess_main", "subagent_child", "completed", 5000)
		for i := 0; i < 100; i++ {
			data := `{"type":"tool","tool":"Bash","state":{"input":{"run_in_background":false},"output":""}}`
			addPart(t, zdb, fmt.Sprintf("p_many_%d", i), "sess_sub_1", 1500, data, i+1)
		}
		addBackgroundPart(t, zdb, "p_ok", "sess_sub_1", 2000, "echo ok", "", "exec_99999999-9999-9999-9999-999999999998", "/tmp/ok.log", 200)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		t0 := time.Now()
		blocked, reason := RunContext(ctx, zcode, tasks, "sess_main", io.Discard)
		el := time.Since(t0)
		if blocked || reason != "" {
			t.Fatalf("取消 ctx 应 fail-open: blocked=%v reason=%q", blocked, reason)
		}
		if el >= 300*time.Millisecond {
			t.Fatalf("取消 ctx 多行应快速返回，实耗 %v", el)
		}
	})
}

// TestSubagentGuardOversizedNoticesSkipped 超 1MB 的 message/session_input
// 通知行跳过（保守保留未决）：即便内容是严格通知形态也不误放行。
func TestSubagentGuardOversizedNoticesSkipped(t *testing.T) {
	const execID = "exec_11111111-2222-3333-4444-555555555555"
	zcode, zdb, tasks, _, id := seedUnresolved(t)
	if id != execID {
		t.Fatalf("fixture exec id 失配: %s", id)
	}
	pad := strings.Repeat("p", maxNoticeBytes+256)
	// 超长严格 message（若解析会解决，但超限必须跳过→保留未决）。
	hugeMsg := `{"metadata":{"inputPresentation":"task_notification_steer",` +
		`"originMeta":{"backgroundSource":"bash","workId":"` + execID + `"}},` +
		`"summary":{"body":"` + pad + `"}}`
	addMessageRaw(t, zdb, "msg_huge", "sess_sub_1", 3000, hugeMsg)
	// 超长 backgroundNotification promoted payload 同样跳过。
	hugePayload := `{"taskId":"` + execID + `","text":"` + pad + `"}`
	addSessionInputRaw(t, zdb, "bi_huge", "sess_main", "backgroundNotification", "promoted", hugePayload, 3001)

	t0 := time.Now()
	blocked, reason := Run(zcode, tasks, "sess_main", io.Discard)
	el := time.Since(t0)
	if !blocked || !strings.Contains(reason, execID) {
		t.Fatalf("超长通知应跳过并保守保留未决: blocked=%v reason=%q", blocked, reason)
	}
	if el >= 900*time.Millisecond {
		t.Fatalf("跳过超长通知应快速返回，实耗 %v", el)
	}
}

// TestSubagentGuardRunContextDeadline RunContext 在取消 ctx / 短 deadline+
// 锁库下按上限返回且 fail-open（不 panic、不卡死）。
func TestSubagentGuardRunContextDeadline(t *testing.T) {
	zcode, zdb, tasks, _, _ := seedUnresolved(t)
	_ = zdb

	// 已取消 ctx → 立刻 fail-open。
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	t0 := time.Now()
	if blocked, reason := RunContext(ctxCanceled, zcode, tasks, "sess_main", io.Discard); blocked || reason != "" {
		t.Fatalf("取消 ctx 应 fail-open: blocked=%v reason=%q", blocked, reason)
	} else if el := time.Since(t0); el > 500*time.Millisecond {
		t.Fatalf("取消 ctx 应快速返回，实耗 %v", el)
	}

	// 锁库 + 短 deadline：返回不超短 deadline+余量且 fail-open。
	lockDB, err := sql.Open("sqlite", zcode)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("取独占锁: %v", err)
	}
	ctxShort, cancelShort := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelShort()
	t0 = time.Now()
	blocked, reason := RunContext(ctxShort, zcode, tasks, "sess_main", io.Discard)
	el := time.Since(t0)
	if _, err := lockConn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatalf("释放锁: %v", err)
	}
	if blocked || reason != "" {
		t.Fatalf("锁库短 deadline 应 fail-open: blocked=%v reason=%q", blocked, reason)
	}
	if el >= 500*time.Millisecond {
		t.Fatalf("短 deadline/锁库应按 deadline 上限返回（busy_timeout 随 ctx 收紧）: 实耗 %v", el)
	}
}
