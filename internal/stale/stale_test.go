package stale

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

// newFixtureDB 假根 db：手写最小 DDL（实库列裁剪）。model_usage 在 B2 水位
// 轨删除（2026-11-27）后仅供「零注入回归钉」用例播种大会话行；tool_usage
// 为 B3 漂移轨消费面（status/error_type/error_message）。
func newFixtureDB(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "db.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(
		`CREATE TABLE model_usage(id TEXT PRIMARY KEY, session_id TEXT, started_at INTEGER, completed_at INTEGER, status TEXT, input_tokens INTEGER, agent TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`CREATE TABLE tool_usage(id TEXT PRIMARY KEY, session_id TEXT, started_at INTEGER, status TEXT, error_type TEXT, error_message TEXT)`); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// seedUsage 插一条 model_usage（completedAtMS=unix ms；0=NULL 模拟在途
// 请求的未完成行）。
func seedUsage(t *testing.T, dbPath, sessionID string, completedAtMS int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var completed any
	if completedAtMS != 0 {
		completed = completedAtMS
	}
	id := fmt.Sprintf("mu_%s_%d", sessionID, time.Now().UnixNano())
	if _, err := db.Exec(
		`INSERT INTO model_usage(id, session_id, started_at, completed_at) VALUES(?,?,?,?)`,
		id, sessionID, completedAtMS, completed); err != nil {
		t.Fatal(err)
	}
}

// stdinFor 构造 hook stdin（camel=true 用 sessionId 键名，验证键名兼容）。
func stdinFor(sessionID string, camel bool) string {
	key := "session_id"
	if camel {
		key = "sessionId"
	}
	return fmt.Sprintf(`{%q:%q,"hook_event_name":"UserPromptSubmit"}`, key, sessionID)
}

func readStateMap(t *testing.T, path string) map[string]int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]int64{}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// posttool 挂点 fail-open：只读打开失败（库缺失）静默 exit 0 空 stdout。
// 原缓存轨同名用例 2026-11-26 随缓存提醒退役，改挂 posttool 事件保留
// fail-open 覆盖。
func TestProcessDBMissingFailOpen(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, stateFile)
	rc, stdout, _ := runStaleEvent(t, filepath.Join(dir, "nope.sqlite"), statePath, stdinFor("sess_x", false), eventPostTool)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0 (hook 禁抛错)", rc)
	}
	if stdout != "" {
		t.Fatalf("fail-open 应静默，得 %q", stdout)
	}
}

// sessionId 键名兼容：camel 键在 posttool 挂点同样被 stdin 解码链接受
// （键名兼容是各轨共用管道）。2026-11-27 B2 水位轨删除后普通会话零注入
// ——320K 大会话行也不得再触发任何提醒（B2 删除回归钉）。
func TestProcessSessionIDCamelKey(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_camel"
	statePath := filepath.Join(dir, stateFile)
	seedModelRow(t, dbPath, sid, "zcode-agent", 320_000, time.Now().UnixMilli())

	rc, stdout, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, true), eventPostTool)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if stdout != "" {
		t.Fatalf("B2 删除后普通会话应零注入（含 camel 键），得 %q", stdout)
	}
}

// 状态剪枝：saveState 保存时剪除超 stateTTL 的条目，新鲜条目与新写入条目
// 保留（缓存提醒与水位轨退役后 loadState/saveState 仅剩 drift.go 单轨消费，
// 故直调 saveState 断言）。
func TestSaveStatePrunesStale(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, stateFile)
	old := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	if err := os.WriteFile(statePath,
		[]byte(fmt.Sprintf(`{"sess_old":%d,"sess_fresh":%d}`, old, time.Now().UnixMilli())), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := loadState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	st["drift:sess_new"] = time.Now().UnixMilli()
	if err := saveState(statePath, st); err != nil {
		t.Fatal(err)
	}
	got := readStateMap(t, statePath)
	if _, ok := got["sess_old"]; ok {
		t.Fatalf("超龄条目应被剪除: %v", got)
	}
	for _, k := range []string{"sess_fresh", "drift:sess_new"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("条目 %s 应保留: %v", k, got)
		}
	}
}

// Run 装配面：posttool 进程内实际传参形态 --data <db目录> --db <路径> --event
// posttool 下，--data 的父目录正确解析为状态位置（flag 名写错=hook 全静默，
// 装配面必须有测试）；--event 缺省即 posttool（裸 Run 同样命中）。2026-11-27
// 闲时提醒轨退役后正例改走 B3 漂移轨：3 条同签名 tool_usage 失败经 Run 照发
// 漂移警示，去重状态落 --data 父目录。
func TestRunFlagPlumbing(t *testing.T) {
	cases := []struct {
		name string
		args func(dataDir, dbPath string) []string
	}{
		{"explicit-posttool", func(dataDir, dbPath string) []string {
			return []string{"--data", dataDir, "--db", dbPath, "--event", "posttool"}
		}},
		{"default-event", func(dataDir, dbPath string) []string {
			return []string{"--data", dataDir, "--db", dbPath}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath := newFixtureDB(t, dir)
			dataDir := filepath.Join(dir, "db") // 数据根=dir，状态落 dir/stale-state.json
			const sid = "sess_run"
			base := time.Now().Add(-time.Hour).UnixMilli()
			seedToolRow(t, dbPath, sid, base, "error", "exec_fail", "command not found: foobar")
			seedToolRow(t, dbPath, sid, base+1000, "error", "exec_fail", "command not found: foobar (exit 127)")
			seedToolRow(t, dbPath, sid, base+2000, "timeout", "exec_fail", "command not found: foobar (after 30s)")

			var outBuf bytes.Buffer
			rc := Run(tc.args(dataDir, dbPath), strings.NewReader(stdinFor(sid, false)), &outBuf)
			if rc != 0 {
				t.Fatalf("rc=%d, want 0 (stdout=%q)", rc, outBuf.String())
			}
			if ctxText := decodeCtx(t, outBuf.String()); !strings.Contains(ctxText, "状态漂移") {
				t.Fatalf("Run 应经 --data/--db 装配照发漂移警示，得 %q", outBuf.String())
			}
			if _, err := os.Stat(filepath.Join(dir, stateFile)); err != nil {
				t.Fatalf("漂移去重状态应落 --data 父目录: %v", err)
			}
		})
	}
}

// runStaleEvent 带 event 参数的进程核直调变体（posttool 分流测试用）。
func runStaleEvent(t *testing.T, dbPath, statePath, stdinJSON, event string) (rc int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	rc = process(strings.NewReader(stdinJSON), &outBuf, &errBuf, dbPath, statePath, false, event)
	return rc, outBuf.String(), errBuf.String()
}

// --event posttool 分流（2026-10-20；缓存提醒轨 2026-11-26 退役）：>30min
// 的旧会话在 posttool 挂点无漂移命中即恒静默、零写副作用（漂移轨只看
// tool_usage，旧间隔本身不触发）。
func TestProcessPostToolSkipsCacheTrack(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_posttool"
	statePath := filepath.Join(dir, stateFile)
	seedUsage(t, dbPath, sid, time.Now().Add(-45*time.Minute).UnixMilli())

	rc, stdout, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if stdout != "" {
		t.Fatalf("posttool 挂点应跳过缓存轨静默，得 %q", stdout)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("posttool 静默路径不应写状态文件: %v", err)
	}
}

// Run 装配面 --event posttool：flag 直通 process 分流（flag 名/值写错=
// 分流失效，装配面必须有测试）。
func TestRunEventFlagPlumbing(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	dataDir := filepath.Join(dir, "db")
	const sid = "sess_run_pt"
	seedUsage(t, dbPath, sid, time.Now().Add(-45*time.Minute).UnixMilli())

	var outBuf bytes.Buffer
	rc := Run([]string{"--data", dataDir, "--db", dbPath, "--event", "posttool"},
		strings.NewReader(stdinFor(sid, false)), &outBuf)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if outBuf.String() != "" {
		t.Fatalf("--event posttool 应静默（缓存轨跳过、tasks-index 不存在 fail-open）,得 %q", outBuf.String())
	}
}

// —— B3 posttool 单轨（drift.go，2026-11-02；B2 水位 2026-11-27 补删，
// 原四例随删除，零注入回归钉见 TestProcessSessionIDCamelKey）——

// seedModelRow 插一条带 status/input_tokens/agent 的 model_usage（回归钉
// 播种大会话行用；completedAtMS=0 时置空 status 模拟在途行）。
func seedModelRow(t *testing.T, dbPath, sessionID, agent string, inputTokens, completedAtMS int64) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	status := "completed"
	var completed any
	if completedAtMS == 0 {
		status = ""
	} else {
		completed = completedAtMS
	}
	id := fmt.Sprintf("mu_%s_%d", sessionID, time.Now().UnixNano())
	if _, err := db.Exec(
		`INSERT INTO model_usage(id, session_id, started_at, completed_at, status, input_tokens, agent) VALUES(?,?,?,?,?,?,?)`,
		id, sessionID, completedAtMS, completed, status, inputTokens, agent); err != nil {
		t.Fatal(err)
	}
}

// seedToolRow 插一条 tool_usage（B3 数据源；startedAtMS 递增控制
// 「最近 3 条」的倒序语义）。
func seedToolRow(t *testing.T, dbPath, sessionID string, startedAtMS int64, status, errType, errMsg string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := fmt.Sprintf("tu_%s_%d", sessionID, time.Now().UnixNano())
	if _, err := db.Exec(
		`INSERT INTO tool_usage(id, session_id, started_at, status, error_type, error_message) VALUES(?,?,?,?,?,?)`,
		id, sessionID, startedAtMS, status, errType, errMsg); err != nil {
		t.Fatal(err)
	}
}

// decodeCtx 解 stdout 单行 JSON 取 additionalContext（B3 文案断言用）。
func decodeCtx(t *testing.T, stdout string) string {
	t.Helper()
	var out struct {
		AdditionalContext string `json:"additionalContext"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &out); err != nil {
		t.Fatalf("stdout 非合法 JSON: %v (%q)", err, stdout)
	}
	return out.AdditionalContext
}

// B2 删除回归钉（2026-11-27）：主/子代理大会话行（原 30 万/20 万水位线
// 之上）一律零注入、零写副作用——zb 不再输出任何上下文水位提醒，上下文
// 上限由 provider_config 安装侧统一承担。
func TestPostToolCtxWaterTrackRemoved(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	statePath := filepath.Join(dir, stateFile)
	seedModelRow(t, dbPath, "sess_wm_main", "zcode-agent", 320_000, time.Now().UnixMilli())
	seedModelRow(t, dbPath, "sess_wm_sub", "Explore", 210_000, time.Now().UnixMilli())

	for _, sid := range []string{"sess_wm_main", "sess_wm_sub"} {
		rc, stdout, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
		if rc != 0 {
			t.Fatalf("%s rc=%d, want 0", sid, rc)
		}
		if stdout != "" {
			t.Fatalf("%s 水位轨已删应零注入，得 %q", sid, stdout)
		}
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("水位轨删除后不应写状态文件: %v", err)
	}
}

// B3 正例：最近 3 条同 error_type 全失败（消息各异）→ 注入漂移警示（签名
// 摘要取最新一条），状态落 drift: 键。
func TestPostToolDriftTrigger(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_drift_hit"
	statePath := filepath.Join(dir, stateFile)
	base := time.Now().Add(-time.Hour).UnixMilli()
	seedToolRow(t, dbPath, sid, base, "error", "exec_fail", "command not found: foobar")
	seedToolRow(t, dbPath, sid, base+1000, "error", "exec_fail", "command not found: foobar (exit 127)")
	seedToolRow(t, dbPath, sid, base+2000, "timeout", "exec_fail", "command not found: foobar (after 30s)")

	rc, stdout, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	ctxText := decodeCtx(t, stdout)
	if !strings.Contains(ctxText, "状态漂移") || !strings.Contains(ctxText, "连续 3 次") {
		t.Fatalf("文案缺漂移要点: %q", ctxText)
	}
	if !strings.Contains(ctxText, "exec_fail: command not found") {
		t.Fatalf("文案缺签名摘要: %q", ctxText)
	}
	st := readStateMap(t, statePath)
	if _, ok := st["drift:"+sid]; !ok {
		t.Fatalf("应写 drift: 去重键: %v", st)
	}
}

// B3 正例（签名「或」分支）：error_type 各异但 error_message 前 120 字符
// 全同 → 仍触发。
func TestPostToolDriftMsgPrefixSignature(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_drift_msgsig"
	statePath := filepath.Join(dir, stateFile)
	msg := strings.Repeat("连接被对端重置 ", 30) // 240 字符，前 120 全同
	base := time.Now().Add(-time.Hour).UnixMilli()
	seedToolRow(t, dbPath, sid, base, "error", "net_a", msg+"A")
	seedToolRow(t, dbPath, sid, base+1000, "error", "net_b", msg+"B")
	seedToolRow(t, dbPath, sid, base+2000, "timeout", "net_c", msg+"C")

	rc, stdout, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
	if rc != 0 || !strings.Contains(stdout, "状态漂移") {
		t.Fatalf("消息前缀同签名应触发: rc=%d stdout=%q", rc, stdout)
	}
}

// B3 反例五路：最新一条成功 / 最新一条围栏拦截 / 签名不同源 / 不足 3 条 /
// 全空签名退化——全静默、零写副作用。
func TestPostToolDriftNotTriggered(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	statePath := filepath.Join(dir, stateFile)
	base := time.Now().Add(-time.Hour).UnixMilli()

	// 第 3 条（最新）成功：签名相同但非连续失败（走 status 拦截路径）。
	seedToolRow(t, dbPath, "sess_ok3", base, "error", "exec_fail", "boom one")
	seedToolRow(t, dbPath, "sess_ok3", base+1000, "error", "exec_fail", "boom two")
	seedToolRow(t, dbPath, "sess_ok3", base+2000, "completed", "exec_fail", "boom three")

	// 最新一条围栏拦截：故意止损不算漂移。
	seedToolRow(t, dbPath, "sess_fence", base, "denied", "guard", "旧错一")
	seedToolRow(t, dbPath, "sess_fence", base+1000, "denied", "guard", "旧错二")
	seedToolRow(t, dbPath, "sess_fence", base+2000, "denied", "guard", "【zb 围栏】项目外写入被拒绝: E:/outside.txt")

	// 签名不同源（type 与消息前缀都不同）。
	seedToolRow(t, dbPath, "sess_mixed", base, "error", "type_a", "失败原因甲")
	seedToolRow(t, dbPath, "sess_mixed", base+1000, "error", "type_b", "失败原因乙")
	seedToolRow(t, dbPath, "sess_mixed", base+2000, "timeout", "type_c", "失败原因丙")

	// 不足 3 条。
	seedToolRow(t, dbPath, "sess_two", base, "error", "exec_fail", "boom")
	seedToolRow(t, dbPath, "sess_two", base+1000, "error", "exec_fail", "boom")

	// 全空签名退化（type/消息皆空）不算同源。
	seedToolRow(t, dbPath, "sess_blank", base, "error", "", "")
	seedToolRow(t, dbPath, "sess_blank", base+1000, "error", "", "")
	seedToolRow(t, dbPath, "sess_blank", base+2000, "timeout", "", "")

	for _, sid := range []string{"sess_ok3", "sess_fence", "sess_mixed", "sess_two", "sess_blank"} {
		rc, stdout, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
		if rc != 0 {
			t.Fatalf("%s rc=%d, want 0", sid, rc)
		}
		if stdout != "" {
			t.Fatalf("%s 应静默，得 %q", sid, stdout)
		}
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("静默路径不应写状态文件: %v", err)
	}
}

// B3 去重：60min 窗口内二次静默；状态回拨 61min 后窗口过期再提醒（与缓存
// 轨同语义）。
func TestPostToolDriftDedup(t *testing.T) {
	dir := t.TempDir()
	dbPath := newFixtureDB(t, dir)
	const sid = "sess_drift_dedup"
	statePath := filepath.Join(dir, stateFile)
	base := time.Now().Add(-time.Hour).UnixMilli()
	for i := int64(0); i < 3; i++ {
		seedToolRow(t, dbPath, sid, base+i*1000, "error", "exec_fail", "boom")
	}

	rc1, out1, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
	if rc1 != 0 || !strings.Contains(out1, "additionalContext") {
		t.Fatalf("首轮应提醒: rc=%d stdout=%q", rc1, out1)
	}
	rc2, out2, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
	if rc2 != 0 || out2 != "" {
		t.Fatalf("60min 窗口内应去重静默: rc=%d out=%q", rc2, out2)
	}

	// 回拨 drift 条目到 61min 前：窗口过期恢复提醒能力。
	st := readStateMap(t, statePath)
	st["drift:"+sid] = time.Now().Add(-61 * time.Minute).UnixMilli()
	body, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	rc3, out3, _ := runStaleEvent(t, dbPath, statePath, stdinFor(sid, false), eventPostTool)
	if rc3 != 0 || !strings.Contains(out3, "additionalContext") {
		t.Fatalf("去重窗口过期后应再提醒: rc=%d out=%q", rc3, out3)
	}
}
