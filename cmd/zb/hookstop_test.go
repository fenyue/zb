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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/checkpoint"
	"zb/internal/ledger"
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
		time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`); err != nil {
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

// TestHookStopBlockMergesApproval 评审修复（2026-12-25）：前置门先 block 时
// 拍板提醒并进同一条 reason——否则第二次 Stop 已熔断，模型只去登记用户点、
// 照样以「等你拍板」收尾，拍板守卫永远轮不到。末段无等待措辞时 reason 不变。
func TestHookStopBlockMergesApproval(t *testing.T) {
	repo := t.TempDir() // 非 git 目录：避免 GapNote 抢答，聚焦用户点门
	data := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatal(err)
	}
	// 两个用户点：每个子用例各消耗一次提醒（TakeIntakeToRemind 置 reminded=1）。
	for _, p := range []string{"把用户点自动登记成需求并建用例", "拍板守卫的提醒要并进前置门"} {
		if _, _, err := st.RecordIntake("sess-dg", p); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()
	cases := []struct {
		name        string
		final       string
		wantIntake  bool
		wantApprove bool
	}{
		{"用户点门+拍板同回合→一条 reason 说两件事", "方案如上，等你拍板后我写计划。", true, true},
		{"仅用户点门→reason 不追加", "已经全部做完并提交。", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := newDeliveryDB(t, "帮我看看这个功能", c.final)
			stdin := `{"cwd":` + quoteJSON(filepath.ToSlash(repo)) + `,"session_id":"sess-dg"}`
			args := []string{"--data", data, "--db", db}
			var out bytes.Buffer
			code := hookStopRun(args, strings.NewReader(stdin), &out, nil)
			if code != 0 {
				t.Fatalf("Stop hook 恒 exit 0，得 %d", code)
			}
			var m map[string]any
			if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
				t.Fatalf("stdout 非单行 JSON: %v（%q）", err, out.String())
			}
			if len(m) != 2 || m["decision"] != checkpoint.DecisionBlock {
				t.Fatalf("应 block: %q", out.String())
			}
			reason, _ := m["reason"].(string)
			if got := strings.Contains(reason, "需求-用例追踪"); got != c.wantIntake {
				t.Fatalf("用户点提醒有无=%v，期望 %v: %q", got, c.wantIntake, reason)
			}
			if got := strings.Contains(reason, "不要停在拍板"); got != c.wantApprove {
				t.Fatalf("拍板提醒有无=%v，期望 %v: %q", got, c.wantApprove, reason)
			}
		})
	}
}

// TestHookStopIntakeLockTimeoutKeepsReminder 2027-01-01 tester P2：用户点门
// 写锁等待超时（stopIntakeCap）放弃本回合提醒后，reminded 不得被消费——
// 锁释放后的下一回合仍应 block 提醒（旧实现在 goroutine 里拿锁即置
// reminded=1，主链已放弃 → 提醒被静默吞掉）。
func TestHookStopIntakeLockTimeoutKeepsReminder(t *testing.T) {
	repo := t.TempDir() // 非 git 目录：避免 GapNote 抢答，聚焦用户点门
	data := t.TempDir()
	st, err := ledger.Open(data, repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordIntake("sess-dg", "写锁超时也不能吞掉这条用户点"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	// --db 指向不存在的交付库：双门取数失败 fail-open，不抢用户点门
	noDB := filepath.Join(t.TempDir(), "none.db")
	lockPath := ledger.DBPath(data, repo) + ".lock"
	if err := os.WriteFile(lockPath, []byte("held"), 0o644); err != nil {
		t.Fatalf("写锁文件: %v", err)
	}
	stdin := `{"cwd":` + quoteJSON(filepath.ToSlash(repo)) + `,"session_id":"sess-dg"}`
	args := []string{"--data", data, "--db", noDB}
	var out bytes.Buffer
	if code := hookStopRun(args, strings.NewReader(stdin), &out, nil); code != 0 {
		t.Fatalf("Stop hook 恒 exit 0，得 %d", code)
	}
	_ = os.Remove(lockPath)
	if strings.Contains(out.String(), "需求-用例追踪") {
		t.Fatalf("锁超时回合不应提醒（也不应消费）: %q", out.String())
	}
	out.Reset()
	if code := hookStopRun(args, strings.NewReader(stdin), &out, nil); code != 0 {
		t.Fatalf("Stop hook 恒 exit 0，得 %d", code)
	}
	if !strings.Contains(out.String(), "需求-用例追踪") {
		t.Fatalf("锁释放后提醒应仍在（锁超时不得消费 reminded）: %q", out.String())
	}
}

// TestHookStopDeliveryApprovalMerge 双门与拍板守卫同回合命中→一条 reason。
func TestHookStopDeliveryApprovalMerge(t *testing.T) {
	db := newDeliveryDB(t, "给我命令", "命令见上一条消息，要不要我直接贴出来？")
	var out bytes.Buffer
	code := hookStopRun([]string{"--db", db},
		strings.NewReader(`{"cwd":"/plain","session_id":"sess-dg"}`), &out, nil)
	if code != 0 || !strings.Contains(out.String(), "折叠") || !strings.Contains(out.String(), "不要停在拍板") {
		t.Fatalf("双门+拍板应合并进一条 block: code=%d out=%q", code, out.String())
	}
	if strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
		t.Fatalf("stdout 须单行 JSON: %q", out.String())
	}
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

// newHookEmptyReplyDB 空响应挂点 fixture：session_input（promoted 回合起点）
// + part + message 三表。userText 落 promoted session_input（ms=1000），
// 保证双门取数成功（queryTurn 报错会提前放行，空响应守卫就轮不到）；
// message/part 行由 build 自行灌入。part/session_input DDL 抄 newDeliveryDB。
func newHookEmptyReplyDB(t *testing.T, userText string, build func(db *sql.DB)) string {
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
		time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE message(id TEXT, session_id TEXT,
		time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`); err != nil {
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
	if build != nil {
		build(db)
	}
	return dbPath
}

func insertHookMsg(t *testing.T, db *sql.DB, id, sessionID string, ms int64, data string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO message (id, session_id, time_created, time_updated, data, sequence)
		VALUES (?, ?, ?, ?, ?, ?)`, id, sessionID, ms, ms, data, ms); err != nil {
		t.Fatal(err)
	}
}

func insertHookPart(t *testing.T, db *sql.DB, id, msgID, sessionID string, ms int64, data string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data, sequence)
		VALUES (?, ?, ?, ?, ?, ?)`, id, msgID, sessionID, ms, data, ms); err != nil {
		t.Fatal(err)
	}
}

// TestHookStopEmptyReply 空响应续跑挂点用例（2026-12-29）：最新 assistant 仅
// reasoning/step-finish(stop) → block（单行两键 JSON、reason 含「空响应」及
// 「继续」）；熔断优先零输出；有正文/有工具调用/无 message 表（旧 fixture）
// → 零输出放行。
func TestHookStopEmptyReply(t *testing.T) {
	const sid = "sess-dg"
	emptyDB := newHookEmptyReplyDB(t, "接着把测试跑完", func(db *sql.DB) {
		insertHookMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop"}`)
		insertHookPart(t, db, "p1", "m1", sid, 2001, `{"type":"step-start"}`)
		insertHookPart(t, db, "p2", "m1", sid, 2002, `{"type":"reasoning","text":"thinking"}`)
		insertHookPart(t, db, "p3", "m1", sid, 2003, `{"type":"step-finish","reason":"stop"}`)
	})
	textDB := newHookEmptyReplyDB(t, "接着把测试跑完", func(db *sql.DB) {
		insertHookMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop"}`)
		insertHookPart(t, db, "p1", "m1", sid, 2001, `{"type":"text","text":"已经全部做完并提交。"}`)
	})
	toolDB := newHookEmptyReplyDB(t, "接着把测试跑完", func(db *sql.DB) {
		insertHookMsg(t, db, "m1", sid, 2000, `{"role":"assistant","finish":"stop"}`)
		insertHookPart(t, db, "p1", "m1", sid, 2001, `{"type":"tool","tool":"bash"}`)
	})
	// 旧 fixture 无 message 表：空响应探测缺表必须 fail-open，不打断放行路径。
	legacyDB := newDeliveryDB(t, "帮我修这个 bug", "已经修好并提交，测试全部通过。")
	cases := []struct {
		name      string
		args      []string
		stdin     string
		wantBlock bool
	}{
		{
			name:      "空响应→拦停续跑",
			args:      []string{"--db", emptyDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: true,
		},
		{
			name:      "熔断优先于空响应→零输出",
			args:      []string{"--db", emptyDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg","stop_hook_active":true}`,
			wantBlock: false,
		},
		{
			name:      "有正文→放行",
			args:      []string{"--db", textDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "有工具调用→放行",
			args:      []string{"--db", toolDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "旧 fixture 无 message 表→放行",
			args:      []string{"--db", legacyDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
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
			if strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
				t.Fatalf("stdout 须单行 JSON: %q", out.String())
			}
			var m map[string]any
			if err := unmarshalStrict(strings.TrimSuffix(out.String(), "\n"), &m); err != nil {
				t.Fatalf("stdout 非 JSON: %v（%q）", err, out.String())
			}
			if len(m) != 2 || m["decision"] != checkpoint.DecisionBlock {
				t.Fatalf("严格两键 block JSON 不符: %v", m)
			}
			reason, _ := m["reason"].(string)
			if !strings.Contains(reason, "空响应") || !strings.Contains(reason, "继续") {
				t.Fatalf("reason 缺「空响应」或「继续」: %v", m["reason"])
			}
		})
	}
}

// TestHookStopApprovalGate 末段拍板守卫挂点用例（2026-12-25）：末段以
// 「等你拍板/建议下一步」收尾且用户未说不实施 → block（reason 含「拍板」）；
// 用户明确要求不实施/普通完成汇报 → 零输出放行；熔断优先。
func TestHookStopApprovalGate(t *testing.T) {
	blockDB := newDeliveryDB(t, "还是全部审核一遍，看看是不是足够方便简洁",
		"报告……\n## 建议下一步（批34 候选，按性价比排序，等你拍板）")
	noImplDB := newDeliveryDB(t, "先不用直接游戏上做改进，你先去研究",
		"研究阶段全部完成。开工改进前，三个决定需要你拍板。")
	normalDB := newDeliveryDB(t, "帮我修这个 bug", "已经修好并提交，测试全部通过。")
	cases := []struct {
		name      string
		args      []string
		stdin     string
		wantBlock bool
	}{
		{
			name:      "拍板收尾→拦停续跑",
			args:      []string{"--db", blockDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: true,
		},
		{
			name:      "用户明确要求不实施→放行",
			args:      []string{"--db", noImplDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "普通完成汇报→放行",
			args:      []string{"--db", normalDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg"}`,
			wantBlock: false,
		},
		{
			name:      "熔断优先于拍板守卫→零输出",
			args:      []string{"--db", blockDB},
			stdin:     `{"cwd":"/plain","session_id":"sess-dg","stop_hook_active":true}`,
			wantBlock: false,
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
			if !strings.Contains(reason, "拍板") {
				t.Fatalf("reason 缺「拍板」: %v", m["reason"])
			}
		})
	}
}
