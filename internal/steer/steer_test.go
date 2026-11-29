package steer

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// isQueuePrefixed：四种「排队」写法等价豁免，其余文本不豁免。
func TestIsQueuePrefixed(t *testing.T) {
	for _, s := range []string{"排队：做完这个", "排队:做完这个", "排队，做完这个", "排队,做完这个"} {
		if !isQueuePrefixed(s) {
			t.Errorf("isQueuePrefixed(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"排队", "插话：立即做", " 排队：前置空格", ""} {
		if isQueuePrefixed(s) {
			t.Errorf("isQueuePrefixed(%q) = true, want false", s)
		}
	}
}

// truncateRunes：短串原样；超限截断且落在 UTF-8 边界（产物须合法 UTF-8）。
func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("abc", 10); got != "abc" {
		t.Errorf("short string mutated: %q", got)
	}
	// 3 字节汉字 ×1000 = 3000 字节，截到 2000 字节应落在整字边界
	long := strings.Repeat("汉", 1000)
	got := truncateRunes(long, 2000)
	if n := len(got); n > 2000+len("…（已截断）") {
		t.Errorf("truncated length %d exceeds cap+%d", n, len("…（已截断）"))
	}
	if !strings.HasSuffix(got, "…（已截断）") {
		t.Errorf("truncated suffix missing: %q", got[len(got)-30:])
	}
	if strings.ContainsRune(strings.TrimSuffix(got, "…（已截断）"), 0xFFFD) {
		t.Errorf("truncation split a rune (U+FFFD present)")
	}
}

// buildContext 注入集合契约：返回实际注入的行（msgs 前缀子集）——T7 标记与
// 水位推进都以它为准。全部注入完 → 集合==msgs（调用点推进水位到 maxRowid）；
// 因 maxTotal 截断 → 集合停在最后一条已注入消息（截断消息不得被推过水位，
// 评审 blocker；未注入行的重扫由 process 级测试验证）。
func TestBuildContextWatermark(t *testing.T) {
	base := time.UnixMilli(1700000000000)
	mk := func(rowid int64, id, text string) queuedMsg {
		return queuedMsg{rowid: rowid, id: id, text: text, at: base}
	}

	// 全注入：两条短消息，injected 应为完整前缀集合。（「排队」前缀豁免在
	// process() 的 rows 循环过滤，buildContext 只组装不负责——豁免行为
	// 由 process 级测试验证，不在此断言。）
	msgs := []queuedMsg{mk(10, "queue_a", "第一条"), mk(12, "queue_b", "第二条")}
	ctx, injected := buildContext(msgs)
	if len(injected) != 2 || injected[0].rowid != 10 || injected[1].rowid != 12 {
		t.Errorf("all-injected injected=%v, want rowids [10 12]", injected)
	}
	if !strings.Contains(ctx, "第一条") || !strings.Contains(ctx, "第二条") {
		t.Errorf("injected text missing from context")
	}

	// 截断：第一条即超 maxTotal 时至少注入一条（i>0 才截），集合只含首条
	big := string(make([]byte, maxTotal)) // 单条已超总限
	msgs2 := []queuedMsg{mk(20, "queue_c", big), mk(21, "queue_d", big), mk(22, "queue_e", big)}
	_, injected2 := buildContext(msgs2)
	if len(injected2) != 1 || injected2[0].rowid != 20 {
		t.Errorf("truncated injected=%v, want [rowid 20] (first injected only)", injected2)
	}

	// 截断提示文案存在（余下条数）。三条各 1500B：前两条合计 3000<maxTotal
	// 均注入，第三条触发截断 → 集合停在第二条已注入消息 rowid=31。
	msgs3 := []queuedMsg{mk(30, "queue_f", strings.Repeat("x", 1500)), mk(31, "queue_g", strings.Repeat("y", 1500)), mk(32, "queue_h", strings.Repeat("z", 1500))}
	ctx3, injected3 := buildContext(msgs3)
	if !strings.Contains(ctx3, "其余") || !strings.Contains(ctx3, "下个间隙继续送达") {
		t.Errorf("truncation notice missing in context")
	}
	if !strings.Contains(ctx3, strings.Repeat("y", 1500)) {
		t.Errorf("second message (within budget) unexpectedly dropped")
	}
	if len(injected3) != 2 || injected3[1].rowid != 31 {
		t.Errorf("partial injected=%v, want rowids [30 31]", injected3)
	}
}

// loadState：文件不存在→空状态；损坏 JSON→空状态重启（fail-open 契约）。
func TestLoadStateFailOpen(t *testing.T) {
	st, err := loadState(t.TempDir() + "/nope.json")
	if err != nil || st == nil || st.Sessions == nil {
		t.Fatalf("missing state file: st=%v err=%v (want empty state, nil err)", st, err)
	}
	p := t.TempDir() + "/broken.json"
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	st2, err := loadState(p)
	if err != nil || st2 == nil || len(st2.Sessions) != 0 {
		t.Fatalf("broken state file: st=%v err=%v (want empty state, nil err)", st2, err)
	}
}

// ---- T7 注入后标记（防客户端二次派发）process 级测试 ----

// newFixtureDB 假根 db：手写等价真库的 session_input DDL（2026-10-11 实库
// sqlite_master 抄录——id TEXT 主键 + delivery/status CHECK 枚举原样保留，
// 外键略：fixture 不建 session 表且 Go sqlite 默认关外键）。
func newFixtureDB(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "db.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ddl := `CREATE TABLE session_input (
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
	)`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	// model_usage 最小表：防重拦截的「已消费」判据（注入后确有主线完成请求）。
	ddlUsage := `CREATE TABLE model_usage (
		id integer primary key autoincrement,
		session_id text not null,
		query_source text not null,
		status text not null,
		started_at integer not null
	)`
	if _, err := db.Exec(ddlUsage); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// seedConsumed 插一条主线完成请求（started_at=atMs）：作为「注入已被模型
// 读到」的消费确认证据（UserPromptSubmit 防重拦截的前置条件）。
func seedConsumed(t *testing.T, dbPath, sessionID string, atMs int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		`INSERT INTO model_usage (session_id, query_source, status, started_at) VALUES (?, 'main_turn', 'completed', ?)`,
		sessionID, atMs); err != nil {
		t.Fatal(err)
	}
}

// seedInput 插一条排队 sendText（payload 形状与客户端一致 {"text":...}）。
func seedInput(t *testing.T, dbPath, id, sessionID, text, status string) {
	t.Helper()
	seedInputAt(t, dbPath, id, sessionID, text, status, 1700000000000)
}

// seedInputAt 同 seedInput 但 time_created/time_updated（毫秒）显式指定：
// 初见锚定窗口用例需要把行落进/落出 anchorWindow。
func seedInputAt(t *testing.T, dbPath, id, sessionID, text, status string, createdMs int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(
		`INSERT INTO session_input (id, session_id, kind, delivery, payload, admitted_sequence, status, time_created, time_updated)
		 VALUES (?, ?, 'sendText', 'queue', ?, 1, ?, ?, ?)`,
		id, sessionID, fmt.Sprintf(`{"text":%q}`, text), status, createdMs, createdMs)
	if err != nil {
		t.Fatal(err)
	}
}

// seedState 预写水位文件（last_rowid=0）：绕过"初见会话锚定"分支，单次
// process 即可触发注入路径。
func seedState(t *testing.T, dir, sessionID string) string {
	t.Helper()
	statePath := filepath.Join(dir, "state.json")
	body := fmt.Sprintf(`{"sessions":{%q:{"last_rowid":0,"updated_unix":1700000000}}}`, sessionID)
	if err := os.WriteFile(statePath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return statePath
}

func runSteer(t *testing.T, dbPath, statePath, sessionID string) (rc int, stdout, stderr string) {
	t.Helper()
	return runSteerHome(t, dbPath, statePath, filepath.Join(t.TempDir(), "nohome"), sessionID)
}

// runSteerHome 同 runSteer 但 home 显式指定（闲时票夹具在 <home>/.zcode/v2/）。
// nohome 路径无 tasks-index → 票查询 (false,nil)，既有测试行为零变化。
func runSteerHome(t *testing.T, dbPath, statePath, home, sessionID string) (rc int, stdout, stderr string) {
	t.Helper()
	stdin := strings.NewReader(fmt.Sprintf(`{"session_id":%q,"hook_event_name":"PostToolUse"}`, sessionID))
	var outBuf, errBuf bytes.Buffer
	rc = process(stdin, &outBuf, &errBuf, dbPath, statePath, home, false)
	return rc, outBuf.String(), errBuf.String()
}

// rowStatus 查库取行状态（断言标记结果用）。
func rowStatus(t *testing.T, dbPath, id string) (status, reason string, timeUpdated int64) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.QueryRow(
		`SELECT status, COALESCE(status_reason,''), time_updated FROM session_input WHERE id=?`, id).
		Scan(&status, &reason, &timeUpdated)
	if err != nil {
		t.Fatal(err)
	}
	return status, reason, timeUpdated
}

// 注入成功路径：已注入行保持 admitted+reason 正确+time_updated 毫秒被刷新
// （2026-11-30 修订：不再 cancel，队列项保持可投递，防重侧按消费确认拦截）；
// 「排队」前缀豁免行不注入不标记（仍 admitted，等正式派发）；stderr 汇总 2/2。
func TestProcessMarksInjectedKeepsAdmitted(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_t7"
	statePath := seedState(t, dir, sid)
	seedInput(t, dbPath, "queue_a", sid, "帮我查下日志", "admitted")
	seedInput(t, dbPath, "queue_b", sid, "另外把单测跑绿", "admitted")
	seedInput(t, dbPath, "queue_q", sid, "排队：这条等任务完成再执行", "admitted")

	rc, stdout, stderr := runSteer(t, dbPath, statePath, sid)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if !strings.Contains(stdout, "additionalContext") || !strings.Contains(stdout, "帮我查下日志") {
		t.Fatalf("stdout missing injection: %q", stdout)
	}
	for _, id := range []string{"queue_a", "queue_b"} {
		st, reason, updated := rowStatus(t, dbPath, id)
		if st != "admitted" || reason != "zb-steer-injected" {
			t.Errorf("%s status=%s reason=%q, want admitted/zb-steer-injected", id, st, reason)
		}
		if updated == 1700000000000 {
			t.Errorf("%s time_updated not refreshed", id)
		}
	}
	if st, _, _ := rowStatus(t, dbPath, "queue_q"); st != "admitted" {
		t.Errorf("queue-exempt row status=%s, want admitted (not injected, not marked)", st)
	}
	if !strings.Contains(stderr, "marked 2/2") {
		t.Errorf("stderr summary missing: %q", stderr)
	}
}

// 截断场景：未注入行不标记仍 admitted，且水位未越过它——第二轮 process 重扫
// 到该行、注入并标记（水位语义不变 + injected 集合精确）。
func TestProcessTruncationLeavesRestAdmitted(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_t7t"
	statePath := seedState(t, dir, sid)
	// 三条各 1500B：前两条合计 3000<maxTotal 注入，第三条截断留待下间隙
	seedInput(t, dbPath, "queue_x1", sid, strings.Repeat("a", 1500), "admitted")
	seedInput(t, dbPath, "queue_x2", sid, strings.Repeat("b", 1500), "admitted")
	seedInput(t, dbPath, "queue_x3", sid, strings.Repeat("c", 1500), "admitted")

	rc, stdout, stderr := runSteer(t, dbPath, statePath, sid)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if strings.Contains(stdout, strings.Repeat("c", 100)) {
		t.Errorf("third message unexpectedly injected in round 1")
	}
	for _, id := range []string{"queue_x1", "queue_x2"} {
		if st, reason, _ := rowStatus(t, dbPath, id); st != "admitted" || reason != "zb-steer-injected" {
			t.Errorf("%s status=%s reason=%q, want admitted/zb-steer-injected", id, st, reason)
		}
	}
	if st, _, _ := rowStatus(t, dbPath, "queue_x3"); st != "admitted" {
		t.Errorf("uninjected row status=%s, want admitted", st)
	}
	// M=len(injected)=2：截断丢弃的 x3 不在注入集合内（规格明确不标），不计入分母
	if !strings.Contains(stderr, "marked 2/2") {
		t.Errorf("stderr summary missing: %q", stderr)
	}

	// 第二轮：水位停在第二条 rowid，x3 应被重扫注入并标记
	rc2, stdout2, stderr2 := runSteer(t, dbPath, statePath, sid)
	if rc2 != 0 {
		t.Fatalf("round2 rc=%d, want 0", rc2)
	}
	if !strings.Contains(stdout2, strings.Repeat("c", 100)) {
		t.Errorf("round2 did not inject remaining message: %q", stdout2)
	}
	if st, reason, _ := rowStatus(t, dbPath, "queue_x3"); st != "admitted" || reason != "zb-steer-injected" {
		t.Errorf("round2 queue_x3 status=%s reason=%q, want admitted/zb-steer-injected", st, reason)
	}
	if !strings.Contains(stderr2, "marked 1/1") {
		t.Errorf("round2 stderr summary missing: %q", stderr2)
	}
}

// db 写失败 fail-open：库文件只读（Windows READONLY 属性 → 写连接 UPDATE 失败）
// 时退出码仍 0、stdout 注入照常、stderr 有失败行（回退=现状，客户端照发+硬约束兜底）。
func TestProcessMarkFailureFailOpen(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_t7f"
	statePath := seedState(t, dir, sid)
	seedInput(t, dbPath, "queue_f1", sid, "写失败也要注入", "admitted")

	if err := os.Chmod(dbPath, 0o444); err != nil {
		t.Skipf("cannot chmod readonly on this platform: %v", err)
	}
	t.Cleanup(func() { os.Chmod(dbPath, 0o666) })

	rc, stdout, stderr := runSteer(t, dbPath, statePath, sid)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0 (mark failure must not affect exit code)", rc)
	}
	if !strings.Contains(stdout, "additionalContext") {
		t.Errorf("injection missing despite mark failure: %q", stdout)
	}
	if !strings.Contains(stderr, "zb steer: mark ") && !strings.Contains(stderr, "zb steer: open write db") {
		t.Errorf("stderr failure line missing: %q", stderr)
	}
	// 行未被标记（写失败）→ 仍 admitted：客户端二次派发=现状回退路径
	if st, _, _ := rowStatus(t, dbPath, "queue_f1"); st != "admitted" {
		t.Errorf("row status=%s after failed mark, want admitted", st)
	}
}

// 初见锚定回退：会话无水位 + anchorWindow 内已有 admitted 在途留言（起手消息
// 后、首个工具边沿前落库）→ 首触锚点回退到其前一行（只锚定、stdout 空），
// 下个工具边沿注入并标记——修复初见 MAX 锚定把这类插话永久跳过的问题。
func TestFirstSightAnchorsBackToInFlight(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_fs1"
	statePath := filepath.Join(dir, "state.json") // 不预写 → 走初见分支
	seedInputAt(t, dbPath, "queue_n1", sid, "窗口内在途留言", "admitted",
		time.Now().UnixMilli()-time.Minute.Milliseconds())

	rc, stdout, _ := runSteer(t, dbPath, statePath, sid)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if stdout != "" {
		t.Errorf("first sight should anchor only, stdout=%q", stdout)
	}

	rc2, stdout2, stderr2 := runSteer(t, dbPath, statePath, sid)
	if rc2 != 0 {
		t.Fatalf("round2 rc=%d, want 0", rc2)
	}
	if !strings.Contains(stdout2, "additionalContext") || !strings.Contains(stdout2, "窗口内在途留言") {
		t.Errorf("round2 missing injection: %q", stdout2)
	}
	if st, reason, _ := rowStatus(t, dbPath, "queue_n1"); st != "admitted" || reason != "zb-steer-injected" {
		t.Errorf("queue_n1 status=%s reason=%q, want admitted/zb-steer-injected", st, reason)
	}
	if !strings.Contains(stderr2, "marked 1/1") {
		t.Errorf("round2 stderr summary missing: %q", stderr2)
	}
}

// 初见 + 窗口外旧 admitted queue 行（now-11min，明确落 anchorWindow 外，禁边界
// 值防漂移）→ 锚点维持 MAX(rowid)：stdout 空、行仍 admitted，历史遗留不灌。
func TestFirstSightSkipsOutOfWindowMsg(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_fs2"
	statePath := filepath.Join(dir, "state.json")
	seedInputAt(t, dbPath, "queue_old", sid, "历史遗留留言", "admitted",
		time.Now().UnixMilli()-11*time.Minute.Milliseconds())

	rc, stdout, _ := runSteer(t, dbPath, statePath, sid)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if stdout != "" {
		t.Errorf("out-of-window row must stay anchored out, stdout=%q", stdout)
	}
	if st, reason, _ := rowStatus(t, dbPath, "queue_old"); st != "admitted" || reason != "" {
		t.Errorf("queue_old status=%s reason=%q, want admitted/empty", st, reason)
	}
}

// 混合：窗口外旧行 + 窗口内新行 → 锚点回退到窗口内首行前一行，下个边沿只注入
// 新行；旧行不出现且仍 admitted（等客户端正常派发）。
func TestFirstSightMixedInjectsInWindowOnly(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_fs3"
	statePath := filepath.Join(dir, "state.json")
	nowMs := time.Now().UnixMilli()
	seedInputAt(t, dbPath, "queue_m_old", sid, "窗口外旧留言", "admitted",
		nowMs-11*time.Minute.Milliseconds())
	seedInputAt(t, dbPath, "queue_m_new", sid, "窗口内新留言", "admitted",
		nowMs-time.Minute.Milliseconds())

	rc, stdout, _ := runSteer(t, dbPath, statePath, sid)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if stdout != "" {
		t.Errorf("first sight should anchor only, stdout=%q", stdout)
	}

	rc2, stdout2, _ := runSteer(t, dbPath, statePath, sid)
	if rc2 != 0 {
		t.Fatalf("round2 rc=%d, want 0", rc2)
	}
	if !strings.Contains(stdout2, "窗口内新留言") {
		t.Errorf("round2 missing in-window injection: %q", stdout2)
	}
	if strings.Contains(stdout2, "窗口外旧留言") {
		t.Errorf("round2 must not inject out-of-window row: %q", stdout2)
	}
	if st, reason, _ := rowStatus(t, dbPath, "queue_m_new"); st != "admitted" || reason != "zb-steer-injected" {
		t.Errorf("queue_m_new status=%s reason=%q, want admitted/zb-steer-injected", st, reason)
	}
	if st, _, _ := rowStatus(t, dbPath, "queue_m_old"); st != "admitted" {
		t.Errorf("queue_m_old status=%s, want admitted (not injected, not marked)", st)
	}
}

// ---- UserPromptSubmit 防重拦截（2026-10-18 排水防重）----

// seedMarked 预写一条可控标记行（status/status_reason/time_updated 毫秒独立指定）。
func seedMarked(t *testing.T, dbPath, id, sessionID, text, status, reason string, updatedMs int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(
		`INSERT INTO session_input (id, session_id, kind, delivery, payload, admitted_sequence, status, status_reason, time_created, time_updated)
		 VALUES (?, ?, 'sendText', 'queue', ?, 1, ?, ?, 1700000000000, ?)`,
		id, sessionID, fmt.Sprintf(`{"text":%q}`, text), status, reason, updatedMs)
	if err != nil {
		t.Fatal(err)
	}
}

// runPromptSubmit 以指定事件跑 process；statePath 传临时目录下不存在的路径
// ——拦截分支若误触水位逻辑会 fail-open 得 0，块路径测试即暴露。
func runPromptSubmit(t *testing.T, dbPath, sessionID, event, prompt string) (rc int, stdout, stderr string) {
	t.Helper()
	return runPromptSubmitHome(t, dbPath, filepath.Join(t.TempDir(), "nohome"), sessionID, event, prompt)
}

// runPromptSubmitHome 同 runPromptSubmit 但 home 显式指定（闲时票夹具）。
func runPromptSubmitHome(t *testing.T, dbPath, home, sessionID, event, prompt string) (rc int, stdout, stderr string) {
	t.Helper()
	stdin := strings.NewReader(fmt.Sprintf(`{"session_id":%q,"hook_event_name":%q,"prompt":%q}`, sessionID, event, prompt))
	var outBuf, errBuf bytes.Buffer
	rc = process(stdin, &outBuf, &errBuf, dbPath, filepath.Join(t.TempDir(), "unused-state.json"), home, false)
	return rc, outBuf.String(), errBuf.String()
}

// 命中拦截：本工具已注入行（status_reason='zb-steer-injected'）与 prompt
// 归一化全等（admitted/cancelled/promoted 三态）/CRLF+空白归一化全等/≥16 rune
// 前缀 → exit 2 + stderr 含「已拦截重复派发」+ stdout 恒空。前置：已消费
// （注入后确有主线完成请求），与未消费放行用例成对。
func TestPromptSubmitBlocksDuplicate(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_ups"
	now := time.Now().UnixMilli()
	seedConsumed(t, dbPath, sid, now) // 消费确认：注入后确有主线完成请求

	cases := []struct {
		name   string
		seed   string
		status string
		prompt string
	}{
		{"exact cancelled", "做完任务后关机", "cancelled", "做完任务后关机"},
		{"normalized equal (CRLF+spaces)", "做完任务后关机", "cancelled", " 做完任务后关机\r\n  "},
		{"promoted residual reason", "做完任务后关机", "promoted", "做完任务后关机"},
		{"prefix >=16 runes", strings.Repeat("字", 16), "cancelled", strings.Repeat("字", 16) + "，后面补一句"},
		{"emoji row vs emoji+CRLF prompt", "🎉任务完成后🎉记得通知我", "cancelled", "🎉任务完成后🎉记得通知我\r\n"},
	}
	for i, tc := range cases {
		id := fmt.Sprintf("queue_ups_%d", i)
		seedMarked(t, dbPath, id, sid, tc.seed, tc.status, "zb-steer-injected", now)
		rc, stdout, stderr := runPromptSubmit(t, dbPath, sid, "UserPromptSubmit", tc.prompt)
		if rc != 2 {
			t.Errorf("%s: rc=%d, want 2 (block)", tc.name, rc)
		}
		if !strings.Contains(stderr, "已拦截重复派发") {
			t.Errorf("%s: stderr missing block reason: %q", tc.name, stderr)
		}
		if stdout != "" {
			t.Errorf("%s: stdout must stay empty, got %q", tc.name, stdout)
		}
	}
}

// fail-open 全表：任何不确定一律 exit 0 放行（误拦=吞用户消息）——admitted
// 未标记行（含「排队」前缀行=预期排水放行）、reason 非本工具、超 24h 窗口、
// 短前缀（<16 rune）、事件缺省/不识别、prompt 缺失、其他会话、库打不开，
// 以及**未确认消费**（本 fixture 无 model_usage 完成行）。
func TestPromptSubmitFailsOpen(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_ups_fo"
	now := time.Now().UnixMilli()
	const text = "请帮我整理本次会话的要点并归档"

	seedInput(t, dbPath, "q_admitted", sid, text, "admitted")
	seedMarked(t, dbPath, "q_other_reason", sid, text, "cancelled", "user_removed", now)
	seedMarked(t, dbPath, "q_stale", sid, text, "cancelled", "zb-steer-injected", now-25*60*60*1000)
	seedMarked(t, dbPath, "q_queue", sid, "排队：这条走正常排队", "admitted", "", now)
	seedMarked(t, dbPath, "q_short", sid, strings.Repeat("短", 15), "cancelled", "zb-steer-injected", now)
	seedMarked(t, dbPath, "q_tiny", sid, "继续", "cancelled", "zb-steer-injected", now)

	cases := []struct {
		name    string
		event   string
		prompt  string
		session string
	}{
		{"admitted row not in match set", "UserPromptSubmit", text, sid},
		{"other status_reason", "UserPromptSubmit", text, sid},
		{"older than 24h", "UserPromptSubmit", text, sid},
		{"queue-prefixed unmarked row", "UserPromptSubmit", "排队：这条走正常排队", sid},
		{"short prefix <16 runes", "UserPromptSubmit", strings.Repeat("短", 15) + "补一句", sid},
		{"exact match <4 runes is legal new input", "UserPromptSubmit", "继续", sid},
		{"unknown event", "PromptSubmit", text, sid},
		{"missing event", "", text, sid},
		{"missing prompt", "UserPromptSubmit", "", sid},
		{"other session", "UserPromptSubmit", text, "sess_other"},
	}
	for _, tc := range cases {
		rc, _, stderr := runPromptSubmit(t, dbPath, tc.session, tc.event, tc.prompt)
		if rc != 0 {
			t.Errorf("%s: rc=%d, want 0 (fail-open), stderr=%q", tc.name, rc, stderr)
		}
	}

	// db 打不开（不存在的库）→ exit 0
	if rc, _, _ := runPromptSubmit(t, filepath.Join(dir, "nope.sqlite"), sid, "UserPromptSubmit", text); rc != 0 {
		t.Errorf("missing db: rc=%d, want 0 (fail-open)", rc)
	}
}

// 未确认消费不拦截（2026-11-30）：注入标记只证明 additionalContext 已写出，
// 不证明模型读到——注入后无主线完成请求时放行排水，客户端重新投递（宁重不丢）。
func TestPromptSubmitFailsOpenUnconsumed(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_ups_unconsumed"
	now := time.Now().UnixMilli()
	seedMarked(t, dbPath, "queue_unconsumed", sid, "这条插话还没被模型读到", "admitted", "zb-steer-injected", now)

	rc, _, stderr := runPromptSubmit(t, dbPath, sid, "UserPromptSubmit", "这条插话还没被模型读到")
	if rc != 0 {
		t.Errorf("unconsumed injection must not block: rc=%d stderr=%q", rc, stderr)
	}

	// 补一条完成请求后再查同一文字 → 拦截（证明放行真因是消费未确认）。
	seedConsumed(t, dbPath, sid, now+1000)
	if rc2, _, _ := runPromptSubmit(t, dbPath, sid, "UserPromptSubmit", "这条插话还没被模型读到"); rc2 != 2 {
		t.Errorf("consumed injection should block: rc=%d, want 2", rc2)
	}
}

// normalizePrompt/promptMatches 匹配键程序化自验（禁肉眼复查）：空白归一化/
// emoji 往返/前缀阈值按 rune 计数（正例+反例）/空文本不匹配/反向前缀。
func TestPromptMatchKey(t *testing.T) {
	if got := normalizePrompt("  做完\t任务\n后关机  "); got != "做完 任务 后关机" {
		t.Errorf("normalizePrompt whitespace collapse: %q", got)
	}
	emoji := "📱记得截图📱"
	if got := normalizePrompt(emoji + "\r\n"); got != emoji {
		t.Errorf("normalizePrompt emoji/CRLF: %q", got)
	}
	a, b := normalizePrompt(strings.Repeat("字", 16)), normalizePrompt(strings.Repeat("字", 16)+"尾")
	if !promptMatches(a, b) || !promptMatches(b, a) {
		t.Error("16-rune prefix must match (both directions)")
	}
	if promptMatches("继续", "继续") {
		t.Error("exact match <4 runes must NOT match (legal new input)")
	}
	if !promptMatches("继续任务", "继续任务") {
		t.Error("exact match >=4 runes must match")
	}
	if promptMatches(normalizePrompt(strings.Repeat("字", 15)), normalizePrompt(strings.Repeat("字", 16))) {
		t.Error("15-rune prefix must NOT match")
	}
	if promptMatches("", "") || promptMatches("完全不同", "另一段话内容") {
		t.Error("empty/unrelated texts must not match")
	}
}

// ---- 闲时任务插话拦截（2026-11-28）----

// newTasksIndexDB 假根 tasks-index.sqlite：off_peak_tasks 最小 DDL（列型与
// internal/stale/offpeak_test.go 同源；检测消费 session_id/status/started_at/
// updated_at/prompt 五列，prompt 供豁免 d 匹配任务原文）。
func newTasksIndexDB(t *testing.T, home string) string {
	t.Helper()
	v2 := filepath.Join(home, ".zcode", "v2")
	if err := os.MkdirAll(v2, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(v2, "tasks-index.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, updated_at INTEGER, prompt TEXT)`); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// seedOffPeakTask 插一条 off_peak_tasks 票（updated_at 取当前毫秒；prompt 为
// 任务原文，空串=无原文）。
func seedOffPeakTask(t *testing.T, dbPath, sessionID, status, prompt string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UnixMilli()
	if _, err := db.Exec(
		`INSERT INTO off_peak_tasks(off_peak_task_id, session_id, status, started_at, updated_at, prompt)
		 VALUES(?,?,?,?,?,?)`,
		fmt.Sprintf("opt_%s_%s_%d", sessionID, status, time.Now().UnixNano()),
		sessionID, status, now, now, prompt); err != nil {
		t.Fatal(err)
	}
}

// seedRawInput 插一条指定 kind/payload 的 session_input 行（time_created
// 毫秒显式：行序/内容判定用）。
func seedRawInput(t *testing.T, dbPath, id, sessionID, kind, payload, status string, createdMs int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		`INSERT INTO session_input (id, session_id, kind, delivery, payload, admitted_sequence, status, time_created, time_updated)
		 VALUES (?, ?, ?, 'startNow', ?, 1, ?, ?, ?)`,
		id, sessionID, kind, payload, status, createdMs, createdMs); err != nil {
		t.Fatal(err)
	}
}

// seedOrigin 插一条带 intent 的输入行；scid/clientID/inputOrigin 留空即 payload
// 中无对应字段（真库形状：queue 用户行带 inputOrigin，startNow 用户行不带；
// 判定已不消费 inputOrigin，留参只为忠实复刻夹具形态）。
func seedOrigin(t *testing.T, dbPath, id, sessionID, text, scid, clientID, inputOrigin, status string, createdMs int64) {
	t.Helper()
	intent := map[string]any{}
	if scid != "" {
		intent["sourceCommandId"] = scid
	}
	if clientID != "" {
		intent["clientId"] = clientID
	}
	if inputOrigin != "" {
		intent["inputOrigin"] = inputOrigin
	}
	body := map[string]any{"text": text}
	if len(intent) > 0 {
		body["intent"] = intent
	}
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	seedRawInput(t, dbPath, id, sessionID, "sendText", string(payload), status, createdMs)
}

// promptOrigin 来源判定单测：用户两字段齐全/任务 zcode- 前缀（clientId
// host-services- 同现）/intent 缺失全空/无匹配行/同文本取最新一行/库缺失。
func TestPromptOrigin(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_origin"
	now := time.Now().UnixMilli()
	const userText = "帮我看下这个报错"
	seedOrigin(t, dbPath, "q_o_user", sid, userText, "3f2a-uuid-source", "client-abc", "desktop", "promoted", now)
	seedOrigin(t, dbPath, "q_o_disp", sid, "整理今天的候选教训", "zcode-sess_origin", "host-services-x", "", "promoted", now)
	seedRawInput(t, dbPath, "q_o_nointent", sid, "sendText", `{"text":"没有意图字段的输入"}`, "promoted", now)
	// 同文本两行：rowid 大者为最新，须取到其来源（任务派发覆盖旧用户行）。
	seedOrigin(t, dbPath, "q_o_dup_old", sid, "同一段重复文本内容", "7d11-uuid-old", "client-old", "mobile", "promoted", now)
	seedOrigin(t, dbPath, "q_o_dup_new", sid, "同一段重复文本内容", "zcode-sess_origin", "host-services-y", "", "promoted", now)

	if scid, clientID, found := promptOrigin(dbPath, sid, userText); !found || scid != "3f2a-uuid-source" || clientID != "client-abc" {
		t.Errorf("user row: (%q,%q,%v), want (3f2a-uuid-source,client-abc,true)", scid, clientID, found)
	}
	if scid, clientID, found := promptOrigin(dbPath, sid, "整理今天的候选教训"); !found || scid != "zcode-sess_origin" || clientID != "host-services-x" {
		t.Errorf("dispatch row: (%q,%q,%v), want (zcode-sess_origin,host-services-x,true)", scid, clientID, found)
	}
	if scid, clientID, found := promptOrigin(dbPath, sid, "没有意图字段的输入"); !found || scid != "" || clientID != "" {
		t.Errorf("intent-missing row: (%q,%q,%v), want both empty,true", scid, clientID, found)
	}
	if scid, _, found := promptOrigin(dbPath, sid, "同一段重复文本内容"); !found || scid != "zcode-sess_origin" {
		t.Errorf("dup text must take newest row: (%q,%v), want (zcode-sess_origin,true)", scid, found)
	}
	if _, _, found := promptOrigin(dbPath, sid, "完全不相干的内容"); found {
		t.Error("no matching row must be found=false")
	}
	if _, _, found := promptOrigin(filepath.Join(dir, "nope.sqlite"), sid, userText); found {
		t.Error("missing db must be found=false")
	}
}

// 判定矩阵（2026-11-28，15 例）：闲时任务运行中 UPS 拦用户插话、放行任务
// 自身派发（三豁免）与一切不确定（含白名单外 kind）；PostToolUse 运行中停
// 注入且零写、无票正常注入。
func TestSteerOffPeakInterrupt(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	now := time.Now().UnixMilli()

	runHome := filepath.Join(dir, "home")
	tasksDB := newTasksIndexDB(t, runHome)
	const (
		sidRun      = "sess_op_run"      // running + 用户三字段齐全行
		sidDisp     = "sess_op_disp"     // running + 任务 zcode- 行
		sidNoMatch  = "sess_op_nomatch"  // running + 无匹配行
		sidDone     = "sess_op_done"     // completed 票
		sidNoRow    = "sess_op_norow"    // 无票行
		sidHostCl   = "sess_op_hostcl"   // running + host-services- clientId
		sidNoOrigin = "sess_op_noorigin" // running + startNow 用户行（无 inputOrigin）
		sidTaskPrm  = "sess_op_taskprm"  // running + 行文本=任务原文
		sidFullUser = "sess_op_fulluser" // running + 用户行但 prompt≠任务原文
		sidStale    = "sess_op_stale"    // running + 用户行落库早于 anchorWindow
		sidCont     = "sess_op_cont"     // running + 短文本「继续」（低于匹配下限）
		sidNotif    = "sess_op_notif"    // running + 队列仅 backgroundNotification 行
		sidNotifMix = "sess_op_notifmix" // running + 通知行 + 用户 sendText 行
		promptRun   = "帮我把这个报错修掉"
		taskPrompt  = "整理今天的候选教训"
		notifText   = "<task-notification>后台命令已完成：go build ./...</task-notification>"
	)
	seedOffPeakTask(t, tasksDB, sidRun, "running", "")
	seedOffPeakTask(t, tasksDB, sidDisp, "running", "")
	seedOffPeakTask(t, tasksDB, sidNoMatch, "running", "")
	seedOffPeakTask(t, tasksDB, sidDone, "completed", "")
	seedOffPeakTask(t, tasksDB, sidHostCl, "running", "")
	seedOffPeakTask(t, tasksDB, sidNoOrigin, "running", "")
	seedOffPeakTask(t, tasksDB, sidTaskPrm, "running", taskPrompt)
	seedOffPeakTask(t, tasksDB, sidFullUser, "running", "清理临时文件并汇总日报")
	seedOrigin(t, dbPath, "q_op_user", sidRun, promptRun, "9c8b-uuid-source", "client-abc", "desktop", "promoted", now)
	// 例 2 隔离 a 豁免：scid zcode-，其余字段像用户输入（不靠 b 兜底）。
	seedOrigin(t, dbPath, "q_op_disp", sidDisp, taskPrompt, "zcode-sess_op_disp", "client-abc", "desktop", "promoted", now)
	seedOrigin(t, dbPath, "q_op_nomatch", sidNoMatch, "另一段完全不同的文本", "5a6f-uuid-source", "client-abc", "desktop", "promoted", now)
	seedOrigin(t, dbPath, "q_op_done", sidDone, promptRun, "9c8b-uuid-source", "client-abc", "desktop", "promoted", now)
	// 例 8 隔离 b 豁免：clientId host-services-，scid 普通 UUID、inputOrigin 齐全。
	seedOrigin(t, dbPath, "q_op_hostcl", sidHostCl, "host 派发文本内容", "8e7d-uuid-source", "host-services-abc", "desktop", "promoted", now)
	// 例 9 正向拦：startNow 用户行（普通 UUID + client-* + 无 inputOrigin，
	// 真库 2058/2058 该形态）——豁免 c 已删除，必须拦，不得再凭无 inputOrigin 放行。
	seedOrigin(t, dbPath, "q_op_noorigin", sidNoOrigin, "无来源字段的输入内容", "6f5e-uuid-source", "client-abc", "", "promoted", now)
	// 例 10 隔离 d 豁免：行列特征全像用户输入，prompt 与任务原文匹配。
	seedOrigin(t, dbPath, "q_op_taskprm", sidTaskPrm, taskPrompt, "4d3c-uuid-source", "client-abc", "desktop", "promoted", now)
	// 例 11 正向拦：任务存在但原文不同，行列特征全像用户输入。
	seedOrigin(t, dbPath, "q_op_fulluser", sidFullUser, promptRun, "2b1a-uuid-source", "client-abc", "desktop", "promoted", now)
	// 例 12：落库早于 anchorWindow（queue 排水可晚于落库任意久，turn 时长
	// 决定）——时间窗已移除，rowid 倒序仍须命中并拦。
	seedOffPeakTask(t, tasksDB, sidStale, "running", "")
	seedOrigin(t, dbPath, "q_op_stale", sidStale, "两小时前落库的插话文本", "1a9f-uuid-source", "client-abc", "desktop", "promoted", now-2*60*60*1000)
	// 例 13（已知缺口，非回归）：短文本「继续」低于 promptMatches 全等下限
	// （4 rune）→ 匹配不到行 → fail-open 放行。记录现状，不视为本次判据缺陷。
	seedOffPeakTask(t, tasksDB, sidCont, "running", "")
	seedOrigin(t, dbPath, "q_op_cont", sidCont, "继续", "0c8e-uuid-source", "client-abc", "", "promoted", now)
	// 例 14/15：kind 白名单——backgroundNotification 行 payload 无 intent
	// （{originMeta,taskId,text}），若参与判定会把后台完成通知误当插话拦下。
	notifPayload, err := json.Marshal(map[string]any{
		"originMeta": map[string]any{"tool": "Bash"},
		"taskId":     "task_bg_1",
		"text":       notifText,
	})
	if err != nil {
		t.Fatal(err)
	}
	seedOffPeakTask(t, tasksDB, sidNotif, "running", "")
	seedRawInput(t, dbPath, "q_op_notif", sidNotif, "backgroundNotification", string(notifPayload), "promoted", now)
	seedOffPeakTask(t, tasksDB, sidNotifMix, "running", "")
	seedRawInput(t, dbPath, "q_op_notif_mix", sidNotifMix, "backgroundNotification", string(notifPayload), "promoted", now)
	seedOrigin(t, dbPath, "q_op_notif_user", sidNotifMix, "用户插话混在通知后", "0e9d-uuid-source", "client-abc", "", "promoted", now)

	cases := []struct {
		name    string
		home    string
		sid     string
		prompt  string
		wantRC  int
		wantBlk bool
	}{
		{"1 running+user uuid matches -> block", runHome, sidRun, promptRun, 2, true},
		{"2 running+zcode- dispatch matches -> pass", runHome, sidDisp, taskPrompt, 0, false},
		{"3 running+no matching row -> fail-open", runHome, sidNoMatch, "未出现过的文本内容", 0, false},
		{"4a completed ticket -> pass", runHome, sidDone, promptRun, 0, false},
		{"4b no ticket row -> pass", runHome, sidNoRow, promptRun, 0, false},
		{"5 tasks-index missing -> fail-open", filepath.Join(dir, "nohome"), sidRun, promptRun, 0, false},
		{"8 host-services clientId -> pass", runHome, sidHostCl, "host 派发文本内容", 0, false},
		{"9 startNow user row without inputOrigin -> block", runHome, sidNoOrigin, "无来源字段的输入内容", 2, true},
		{"10 prompt equals task prompt -> pass", runHome, sidTaskPrm, taskPrompt, 0, false},
		{"11 full user shape, prompt != task prompt -> block", runHome, sidFullUser, promptRun, 2, true},
		{"12 user row older than anchorWindow -> block", runHome, sidStale, "两小时前落库的插话文本", 2, true},
		{"13 short prompt below match floor -> fail-open (known gap)", runHome, sidCont, "继续", 0, false},
		{"14 backgroundNotification only -> fail-open", runHome, sidNotif, notifText, 0, false},
		{"15 notification + user sendText -> block user", runHome, sidNotifMix, "用户插话混在通知后", 2, true},
		{"P3 empty home -> fail-open (skip offpeak)", "", sidRun, promptRun, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc, stdout, stderr := runPromptSubmitHome(t, dbPath, tc.home, tc.sid, "UserPromptSubmit", tc.prompt)
			if rc != tc.wantRC {
				t.Errorf("%s: rc=%d, want %d (stderr=%q)", tc.name, rc, tc.wantRC, stderr)
			}
			if gotBlk := strings.Contains(stderr, "闲时任务运行中"); gotBlk != tc.wantBlk {
				t.Errorf("%s: stderr block msg=%v, want %v (%q)", tc.name, gotBlk, tc.wantBlk, stderr)
			}
			if stdout != "" {
				t.Errorf("%s: UserPromptSubmit stdout must stay empty, got %q", tc.name, stdout)
			}
		})
	}

	// 例 6：PostToolUse + running 票 + 队列有 admitted 留言 → 零注入、零写
	// （留言留队列，任务结束后正常排水）。
	t.Run("6 PostToolUse running skips injection", func(t *testing.T) {
		const sidPostRun = "sess_op_post"
		seedOffPeakTask(t, tasksDB, sidPostRun, "running", "")
		seedInput(t, dbPath, "q_op_post_run", sidPostRun, "运行中排队留言不得注入", "admitted")
		stateRun := seedState(t, t.TempDir(), sidPostRun)
		before, err := os.ReadFile(stateRun)
		if err != nil {
			t.Fatal(err)
		}
		rc, stdout, stderr := runSteerHome(t, dbPath, stateRun, runHome, sidPostRun)
		if rc != 0 {
			t.Errorf("PostToolUse running: rc=%d, want 0 (stderr=%q)", rc, stderr)
		}
		if stdout != "" {
			t.Errorf("PostToolUse running: stdout must stay empty, got %q", stdout)
		}
		if st, _, _ := rowStatus(t, dbPath, "q_op_post_run"); st != "admitted" {
			t.Errorf("PostToolUse running: queued row status=%s, want admitted (not marked)", st)
		}
		// 跳过分支必须在打开/推进水位之前返回：状态文件字节须与运行前一致
		// （防将来有人在跳过分支前插水位推进，留言被静默标脏/跳过）。
		after, err := os.ReadFile(stateRun)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("state file must be untouched on offpeak skip: before=%q after=%q", before, after)
		}
	})

	// 例 7（回归）：PostToolUse 无 running 票 → 正常注入并标记 cancelled。
	t.Run("7 PostToolUse no ticket injects normally", func(t *testing.T) {
		const sidPostFree = "sess_op_postfree"
		seedInput(t, dbPath, "q_op_post_free", sidPostFree, "普通会话留言正常注入", "admitted")
		stateFree := seedState(t, t.TempDir(), sidPostFree)
		rc, stdout, stderr := runSteerHome(t, dbPath, stateFree, filepath.Join(dir, "nohome"), sidPostFree)
		if rc != 0 {
			t.Errorf("PostToolUse no ticket: rc=%d, want 0 (stderr=%q)", rc, stderr)
		}
		if !strings.Contains(stdout, "additionalContext") || !strings.Contains(stdout, "普通会话留言正常注入") {
			t.Errorf("PostToolUse no ticket: expected injection, got %q", stdout)
		}
		if st, reason, _ := rowStatus(t, dbPath, "q_op_post_free"); st != "admitted" || reason != "zb-steer-injected" {
			t.Errorf("PostToolUse no ticket: status=%s reason=%q, want admitted/zb-steer-injected", st, reason)
		}
	})

	// P3：home 空（UserHomeDir 失败）→ 闲时判据整体跳过（防 tasks-index 退化为
	// CWD 相对路径），PostToolUse 照常注入。
	t.Run("P3 empty home skips offpeak check", func(t *testing.T) {
		const sidEmptyHome = "sess_op_emptyhome"
		seedInput(t, dbPath, "q_op_emptyhome", sidEmptyHome, "空 home 正常注入", "admitted")
		statePath := seedState(t, t.TempDir(), sidEmptyHome)
		rc, stdout, stderr := runSteerHome(t, dbPath, statePath, "", sidEmptyHome)
		if rc != 0 || !strings.Contains(stdout, "additionalContext") {
			t.Errorf("empty home: rc=%d stdout=%q stderr=%q, want 0 + injection", rc, stdout, stderr)
		}
	})
}
