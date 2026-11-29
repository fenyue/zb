// hookstop_test.go：Stop hook 进程壳的 stdin→判定→stdout 契约（假根+依赖
// 注入，零真实环境）。核心不变量：恒 exit 0；只有双门/缺口提醒命中才输出
// 单行两键 JSON，其余路径零输出。commit 覆盖检查分支已退役（2026-11-16
// M2，b6f7648 误拦源），其机械态落库用例见 hookstop_cp_test.go。
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/checkpoint"
)

// TestHookStopStates 退役后收敛态（M2）：熔断/空 stdin/破损 JSON/非法参数
// 一律零输出且 exit 0（原「应续跑 block」分支已退役）。
func TestHookStopStates(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		stdin string
	}{
		{name: "stop_hook_active snake 熔断", stdin: `{"cwd":"/proj","stop_hook_active":true}`},
		{name: "stopHookActive camel 熔断", stdin: `{"cwd":"/proj","stopHookActive":true}`},
		{name: "空 stdin→零输出", stdin: ``},
		{name: "破损 JSON→零输出", stdin: `{"cwd":`},
		{name: "非法参数→零输出", args: []string{"--bogus"}, stdin: `{"cwd":"/proj"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			code := hookStopRun(c.args, strings.NewReader(c.stdin), &out, nil)
			if code != 0 {
				t.Fatalf("Stop hook 必须恒 exit 0，得 %d", code)
			}
			if out.Len() != 0 {
				t.Fatalf("零输出路径 stdout 必须为空，得 %q", out.String())
			}
		})
	}
}

// unmarshalStrict 解析并确保无尾随数据（单行单对象契约）。
func unmarshalStrict(s string, v *map[string]any) error {
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("尾随数据")
	}
	return nil
}

// newDeliveryDB 双门 fixture 假库（t.TempDir，零真实环境；DDL 等价真库
// 子集——session_input 抄 steer fixture 实库 sqlite_master 形态，part 抄
// analyze fixture）。userText 落 promoted session_input（回合起点 ms=1000）；
// part 三行=中段 fence(1001)/synthetic fence(1002，须被滤)/末段 finalText(1003)。
// hookstop/posttool 两测试文件共用（同包）。
func newDeliveryDB(t *testing.T, userText, finalText string) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE session_input (
		id text primary key,
		session_id text not null,
		kind text not null,
		delivery text not null check(delivery in ('startNow', 'guide', 'queue')),
		payload text not null,
		admitted_sequence integer not null,
		promoted_sequence integer,
		promoted_message_id text,
		status text not null check(status in ('admitted', 'promoted', 'cancelled', 'discarded', 'failed')),
		status_reason text,
		time_created integer not null,
		time_updated integer not null
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT,
		time_created INTEGER, data TEXT, sequence INTEGER)`); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(struct {
		Text string `json:"text"`
	}{userText})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_input
		(id, session_id, kind, delivery, payload, admitted_sequence, status, time_created, time_updated)
		VALUES ('u1', 'sess-dg', 'sendText', 'queue', ?, 1, 'promoted', 1000, 1000)`,
		string(payload)); err != nil {
		t.Fatal(err)
	}
	part := func(id, text string, ms int64, synthetic bool) {
		t.Helper()
		b, err := json.Marshal(text) // JSON 字符串转义统一走标准库，禁手拼
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		sb.WriteString(`{"type":"text"`)
		if synthetic {
			sb.WriteString(`,"synthetic":true`)
		}
		sb.WriteString(`,"text":`)
		sb.Write(b)
		sb.WriteString(`}`)
		if _, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data)
			VALUES (?, 'm1', 'sess-dg', ?, ?)`, id, ms, sb.String()); err != nil {
			t.Fatal(err)
		}
	}
	part("p1", "跑法：\n```bash\necho hi\n```", 1001, false)
	part("p2", "注入提示：```bash\necho x\n```", 1002, true)
	part("p3", finalText, 1003, false)
	return dbPath
}

// TestHookStopDeliveryGate 双门挂点用例：t76 形态拦（reason 含「折叠」）/
// 末段有 fence 放/词表未中放/熔断优先/db 缺失 fail-open/无 session 短路/
// camel 键容错。原「checkpoint 命中优先于双门」用例随分支退役删除（M2）。
func TestHookStopDeliveryGate(t *testing.T) {
	blockDB := newDeliveryDB(t, "给我命令", "命令见上一条消息。")
	passDB := newDeliveryDB(t, "给我命令", "完整命令：\n```bash\necho hi\n```")
	missDB := newDeliveryDB(t, "帮我看看这段日志", "命令见上一条消息。")
	cases := []struct {
		name       string
		args       []string
		stdin      string
		wantBlock  bool
		wantReason string // reason 须含子串；仅 wantBlock 时校验
	}{
		{
			name:       "双门同开→拦停补发",
			args:       []string{"--db", blockDB},
			stdin:      `{"cwd":"/plain","session_id":"sess-dg","last_assistant_message":"命令见上一条消息。"}`,
			wantBlock:  true,
			wantReason: "折叠",
		},
		{
			name:      "末段已含代码块→放行",
			args:      []string{"--db", passDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "词表未中→放行",
			args:      []string{"--db", missDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "熔断优先于双门→零输出",
			args:      []string{"--db", blockDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg","stop_hook_active":true}`,
			wantBlock: false,
		},
		{
			name:      "db 文件缺失→fail-open 放行",
			args:      []string{"--db", filepath.Join(t.TempDir(), "nope.sqlite")},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "无 session_id→短路不触 db",
			args:      []string{"--db", blockDB},
			stdin:     `{"cwd":"/plain"}`,
			wantBlock: false,
		},
		{
			name:       "camel 键+responseText 双形态容错",
			args:       []string{"--db", blockDB},
			stdin:      `{"cwd":"/plain","sessionId":"sess-dg","responseText":"命令见上一条消息。"}`,
			wantBlock:  true,
			wantReason: "折叠",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			code := hookStopRun(c.args, strings.NewReader(c.stdin), &out, nil)
			if code != 0 {
				t.Fatalf("恒 exit 0，得 %d", code)
			}
			if !c.wantBlock {
				if out.Len() != 0 {
					t.Fatalf("应放行零输出，得 %q", out.String())
				}
				return
			}
			var m map[string]any
			if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
				t.Fatalf("stdout 非 JSON: %v（%q）", err, out.String())
			}
			if len(m) != 2 || m["decision"] != checkpoint.DecisionBlock {
				t.Fatalf("严格两键 block JSON 不符: %v", m)
			}
			reason, _ := m["reason"].(string)
			if !strings.Contains(reason, c.wantReason) {
				t.Fatalf("reason 缺 %q: %v", c.wantReason, m["reason"])
			}
		})
	}
}
