// emptyreply_test.go：空响应续跑守卫（纯判定表驱动 + 假库 IO 用例，零真实
// 环境）。核心不变量：最新 assistant 既无可见正文也无工具调用 → block；
// 有正文/有工具/finish 非 stop/缺表/坏 JSON/空参 → fail-open 放行。
package deliveryguard

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// TestEmptyReplyPureLogic 纯判定表驱动（ShouldBlockEmptyReply）+ reason 文案约束。
func TestEmptyReplyPureLogic(t *testing.T) {
	cases := []struct {
		name    string
		hasText bool
		hasTool bool
		want    bool
	}{
		{"无正文无工具→拦", false, false, true},
		{"有正文→放", true, false, false},
		{"有工具→放", false, true, false},
		{"正文与工具都有→放", true, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ShouldBlockEmptyReply(c.hasText, c.hasTool); got != c.want {
				t.Fatalf("ShouldBlockEmptyReply(%v,%v)=%v，期望 %v", c.hasText, c.hasTool, got, c.want)
			}
		})
	}
	if !strings.Contains(EmptyReplyBlockReason, "空响应") || !strings.Contains(EmptyReplyBlockReason, "继续") {
		t.Fatalf("reason 须含「空响应」与「继续」: %q", EmptyReplyBlockReason)
	}
	if strings.ContainsAny(EmptyReplyBlockReason, "\r\n") {
		t.Fatalf("reason 须单行: %q", EmptyReplyBlockReason)
	}
}

// newEmptyReplyDB 最小 schema 假库（message + part 真实列子集），setup 负责
// 建表/灌数据。setup 传 nil 时建两张标准表。
func newEmptyReplyDB(t *testing.T, setup func(db *sql.DB)) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if setup == nil {
		erSchema(t, db)
		return dbPath
	}
	setup(db)
	return dbPath
}

// erSchema 建 message/part 表（列形态对齐 ZCode 客户端库实列）。
func erSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE message (
		id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE part (
		id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER
	)`); err != nil {
		t.Fatal(err)
	}
}

func erInsertMsg(t *testing.T, db *sql.DB, id, sessionID string, ms int64, data string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO message (id, session_id, time_created, time_updated, data, sequence)
		VALUES (?, ?, ?, ?, ?, ?)`, id, sessionID, ms, ms, data, ms); err != nil {
		t.Fatal(err)
	}
}

func erInsertPart(t *testing.T, db *sql.DB, id, msgID, sessionID string, ms int64, data string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data, sequence)
		VALUES (?, ?, ?, ?, ?, ?)`, id, msgID, sessionID, ms, data, ms); err != nil {
		t.Fatal(err)
	}
}

// TestEmptyReplyRun 假库 IO 用例（RunEmptyReply + LastAssistantReplyState）。
func TestEmptyReplyRun(t *testing.T) {
	const sid = "sess-er"
	// 真实空响应样本形态（2026-12-29 Win msg_my82yaaa）：仅 step-start/reasoning/
	// step-finish(stop)，finish="stop"。
	emptySetup := func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop"}`)
		erInsertPart(t, db, "p1", "m1", sid, 2001, `{"type":"step-start"}`)
		erInsertPart(t, db, "p2", "m1", sid, 2002, `{"type":"reasoning","text":"thinking..."}`)
		erInsertPart(t, db, "p3", "m1", sid, 2003, `{"type":"step-finish","reason":"stop"}`)
	}
	withPart := func(partData string, finish string) string {
		return newEmptyReplyDB(t, func(db *sql.DB) {
			erSchema(t, db)
			msg := `{"role":"assistant","finish":"` + finish + `"}`
			erInsertMsg(t, db, "m1", sid, 2000, msg)
			erInsertPart(t, db, "p1", "m1", sid, 2001, partData)
		})
	}
	textDB := withPart(`{"type":"text","text":"已全部完成并提交。"}`, "stop")
	blankTextDB := withPart(`{"type":"text","text":"  \n\t"}`, "stop")
	syntheticDB := withPart(`{"type":"text","text":"注入提示","synthetic":true}`, "stop")
	toolDB := withPart(`{"type":"tool","tool":"bash","callID":"c1"}`, "stop")
	nonStopDB := withPart(`{"type":"step-finish","reason":"tool"}`, "tool-calls")
	badMsgDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m1", sid, 2000, `{"role":`)
	})
	badJSONLatestWithOldEmptyDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m-old", sid, 1000, `{"role":"assistant","finish":"stop"}`)
		erInsertPart(t, db, "po1", "m-old", sid, 1001, `{"type":"reasoning","text":"旧消息连正文都没有"}`)
		erInsertMsg(t, db, "m-new", sid, 2000, `{"role":"assistant"`)
	})
	errorDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m1", sid, 2000,
			`{"role":"assistant","error":{"name":"AiSdkModelAdapterError","code":"model_request_cancelled"}}`)
		erInsertPart(t, db, "p1", "m1", sid, 2001, `{"type":"step-start"}`)
	})
	errorNullDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop","error":null}`)
		erInsertPart(t, db, "p1", "m1", sid, 2001, `{"type":"reasoning","text":"中断"}`)
	})
	noPartTableDB := newEmptyReplyDB(t, func(db *sql.DB) {
		if _, err := db.Exec(`CREATE TABLE message (
			id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER
		)`); err != nil {
			t.Fatal(err)
		}
		erInsertMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop"}`)
	})
	spacedTextDB := withPart(`{"type": "text", "text": "带空格的正文"}`, "stop")
	spacedToolDB := withPart(`{"type": "tool"}`, "stop")
	badPartJSONDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop"}`)
		erInsertPart(t, db, "p1", "m1", sid, 2001, `{"type":`)
		erInsertPart(t, db, "p2", "m1", sid, 2002, `{"type":"reasoning","text":"中断"}`)
	})
	oldTextLatestEmptyDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m-old", sid, 1000, `{"role":"assistant","finish":"stop"}`)
		erInsertPart(t, db, "po1", "m-old", sid, 1001, `{"type":"text","text":"上一条有正文"}`)
		erInsertMsg(t, db, "m-new", sid, 2000, `{"role":"assistant","finish":"stop"}`)
		erInsertPart(t, db, "pn1", "m-new", sid, 2001, `{"type":"reasoning","text":"中断"}`)
	})
	userLatestDB := newEmptyReplyDB(t, func(db *sql.DB) {
		erSchema(t, db)
		erInsertMsg(t, db, "m-a", sid, 1000, `{"role":"assistant","finish":"stop"}`)
		erInsertPart(t, db, "pa1", "m-a", sid, 1001, `{"type":"reasoning","text":"中断"}`)
		erInsertMsg(t, db, "m-u", sid, 2000, `{"role":"user"}`)
		erInsertPart(t, db, "pu1", "m-u", sid, 2001, `{"type":"text","text":"用户消息不算正文"}`)
	})
	noMessageTableDB := newEmptyReplyDB(t, func(db *sql.DB) {
		if _, err := db.Exec(`CREATE TABLE part (
			id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER
		)`); err != nil {
			t.Fatal(err)
		}
	})
	emptyDB := newEmptyReplyDB(t, nil)

	cases := []struct {
		name    string
		dbPath  string
		session string
		want    bool
	}{
		{"最新 assistant 仅 reasoning+step-finish stop→拦", newEmptyReplyDB(t, emptySetup), sid, true},
		{"有非空 text→放", textDB, sid, false},
		{"空白 text 不算正文→拦", blankTextDB, sid, true},
		{"synthetic text only→拦", syntheticDB, sid, true},
		{"有 tool part→放", toolDB, sid, false},
		{"finish 非 stop→放", nonStopDB, sid, false},
		{"message data 坏 JSON→放", badMsgDB, sid, false},
		{"最新坏 JSON 不回看旧 assistant→放", badJSONLatestWithOldEmptyDB, sid, false},
		{"error 非空（取消/额度等）→放", errorDB, sid, false},
		{"error:null + finish stop + 仅 reasoning→拦", errorNullDB, sid, true},
		{"旧 assistant 有 text 但最新 assistant 空→拦", oldTextLatestEmptyDB, sid, true},
		{"最新是 user 消息→仍看最新 assistant（空）→拦", userLatestDB, sid, true},
		{"带空格 JSON text→放", spacedTextDB, sid, false},
		{"带空格 JSON tool→放", spacedToolDB, sid, false},
		{"坏 part JSON 跳过不弃整查→拦", badPartJSONDB, sid, true},
		{"缺 message 表→放", noMessageTableDB, sid, false},
		{"缺 part 表→放", noPartTableDB, sid, false},
		{"无 assistant 消息→放", emptyDB, sid, false},
		{"空 session→放", emptyDB, "", false},
		{"空 db 路径→放", "", sid, false},
		{"db 文件不存在→放", filepath.Join(t.TempDir(), "nope.sqlite"), sid, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason := RunEmptyReply(c.dbPath, c.session)
			if got != c.want {
				t.Fatalf("RunEmptyReply=%v，期望 %v（reason=%q）", got, c.want, reason)
			}
			if got && !strings.Contains(reason, "空响应") {
				t.Fatalf("reason 缺「空响应」: %q", reason)
			}
			if !got && reason != "" {
				t.Fatalf("放行时 reason 应为空: %q", reason)
			}
		})
	}
}
