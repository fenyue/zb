// TestAuditStuckClassification 夹具契约（2026-12-18 M4）：临时 sqlite 自建
// 四表（真实 schema 收窄版，只建用到的列），插入六种行——C1 卡死 / C2 后台停 /
// 健康会话 / error 后 30 分钟内恢复 / error 死亡 / data 破损行——断言分类、
// skipped_rows、死亡/恢复标记与 --json 三契约键。零真实环境（不碰真实 db）。
package audit

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestAuditStuckClassification(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 基准时钟固定，所有时刻相对它偏移（毫秒 epoch 与真实库同口径）。
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.Local)
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }

	stmts := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT,
			time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE model_usage (id TEXT PRIMARY KEY, session_id TEXT,
			started_at INTEGER, completed_at INTEGER, status TEXT,
			error_type TEXT, error_message TEXT)`,
		// 会话元数据（C 带健康 completed 轮）
		`INSERT INTO session VALUES ('sess-aaaa1111', '卡死C1会话', 1, 2)`,
		`INSERT INTO session VALUES ('sess-bbbb2222', '后台停会话', 1, 2)`,
		`INSERT INTO session VALUES ('sess-cccc3333', '健康会话', 1, 2)`,
		`INSERT INTO session VALUES ('sess-dddd4444', '恢复会话', 1, 2)`,
		`INSERT INTO session VALUES ('sess-eeee5555', '死亡会话', 1, 2)`,
		`INSERT INTO session VALUES ('sess-ffff6666', '破损行会话', 1, 2)`,
		// A：C1 卡死——最新 part step-start，距今 2h
		`INSERT INTO part VALUES ('pa1', 'ma1', 'sess-aaaa1111', ` +
			i64(at(-2*time.Hour-time.Minute)) + `, ` + i64(at(-2*time.Hour-time.Minute)) + `,
			'{"type":"text","text":"旧输出"}', 1)`,
		`INSERT INTO part VALUES ('pa2', 'ma1', 'sess-aaaa1111', ` +
			i64(at(-2*time.Hour)) + `, ` + i64(at(-2*time.Hour)) + `,'{"type":"step-start"}', 2)`,
		// B：C2 后台停——末 4 条含 bg Bash 与 TaskOutput，最新 part 普通 text（非 C1）
		`INSERT INTO part VALUES ('pb1', 'mb1', 'sess-bbbb2222', ` +
			i64(at(-3*time.Hour)) + `, ` + i64(at(-3*time.Hour)) + `,
			'{"type":"tool","tool":"Bash","state":{"status":"running","input":{"command":"go test","run_in_background":true}}}', 1)`,
		`INSERT INTO part VALUES ('pb2', 'mb1', 'sess-bbbb2222', ` +
			i64(at(-2*time.Hour-55*time.Minute)) + `, ` + i64(at(-2*time.Hour-55*time.Minute)) + `,
			'{"type":"tool","tool":"TaskOutput","state":{"status":"running","input":{}}}', 2)`,
		`INSERT INTO part VALUES ('pb3', 'mb1', 'sess-bbbb2222', ` +
			i64(at(-2*time.Hour-50*time.Minute)) + `, ` + i64(at(-2*time.Hour-50*time.Minute)) + `,
			'{"type":"text","text":"等待后台任务"}', 3)`,
		`INSERT INTO part VALUES ('pb4', 'mb1', 'sess-bbbb2222', ` +
			i64(at(-2*time.Hour-45*time.Minute)) + `, ` + i64(at(-2*time.Hour-45*time.Minute)) + `,
			'{"type":"text","text":"无回应"}', 4)`,
		// C：健康——最新 part 距今 5m（未超阈）；普通 Bash（run_in_background=false 不算标记）
		`INSERT INTO part VALUES ('pc1', 'mc1', 'sess-cccc3333', ` +
			i64(at(-6*time.Minute)) + `, ` + i64(at(-6*time.Minute)) + `,
			'{"type":"tool","tool":"Bash","state":{"status":"completed","input":{"command":"ls","run_in_background":false}}}', 1)`,
		`INSERT INTO part VALUES ('pc2', 'mc1', 'sess-cccc3333', ` +
			i64(at(-5*time.Minute)) + `, ` + i64(at(-5*time.Minute)) + `,
			'{"type":"text","text":"完成了"}', 2)`,
		// D：恢复会话——最新 part 距今 30m（未超阈）
		`INSERT INTO part VALUES ('pd1', 'md1', 'sess-dddd4444', ` +
			i64(at(-30*time.Minute)) + `, ` + i64(at(-30*time.Minute)) + `,
			'{"type":"text","text":"已恢复"}', 1)`,
		// E：死亡会话——超阈（90m）但最新 part 是 text（非 C1）且无后台标记（非 C2）→ 不进卡死清单
		`INSERT INTO part VALUES ('pe1', 'me1', 'sess-eeee5555', ` +
			i64(at(-90*time.Minute)) + `, ` + i64(at(-90*time.Minute)) + `,
			'{"type":"text","text":"报错后再无下文"}', 1)`,
		// F：破损行——最新 part data 非法 JSON（skipped_rows=1）；超阈但类型未知 → 不判卡死
		`INSERT INTO part VALUES ('pf1', 'mf1', 'sess-ffff6666', ` +
			i64(at(-2*time.Hour-5*time.Minute)) + `, ` + i64(at(-2*time.Hour-5*time.Minute)) + `,
			'{"type":"text","text":"正常旧行"}', 1)`,
		`INSERT INTO part VALUES ('pf2', 'mf1', 'sess-ffff6666', ` +
			i64(at(-2*time.Hour)) + `, ` + i64(at(-2*time.Hour)) + `, '{"type":', 2)`,
		// model_usage：A 死亡（error 后无 completed）
		`INSERT INTO model_usage VALUES ('mu1', 'sess-aaaa1111', ` +
			i64(at(-2*time.Hour-5*time.Minute)) + `, ` + i64(at(-2*time.Hour)) + `,
			'error', 'api_error', 'connection reset after 123 retries')`,
		// C 健康 completed 轮
		`INSERT INTO model_usage VALUES ('mu2', 'sess-cccc3333', ` +
			i64(at(-6*time.Minute)) + `, ` + i64(at(-5*time.Minute)) + `, 'completed', NULL, NULL)`,
		// D：error 后 10 分钟有 completed 轮=恢复
		`INSERT INTO model_usage VALUES ('mu3', 'sess-dddd4444', ` +
			i64(at(-1*time.Hour)) + `, ` + i64(at(-1*time.Hour)) + `,
			'error', 'timeout_error', 'timeout waiting for model 5000ms')`,
		`INSERT INTO model_usage VALUES ('mu4', 'sess-dddd4444', ` +
			i64(at(-55*time.Minute)) + `, ` + i64(at(-50*time.Minute)) + `, 'completed', NULL, NULL)`,
		// E：同签名两轮 error，均无后续 completed=死亡（count=2）
		`INSERT INTO model_usage VALUES ('mu5', 'sess-eeee5555', ` +
			i64(at(-90*time.Minute)) + `, ` + i64(at(-90*time.Minute)) + `,
			'error', 'overloaded_error', 'rate limit exceeded 429 at 80 req')`,
		`INSERT INTO model_usage VALUES ('mu6', 'sess-eeee5555', ` +
			i64(at(-2*time.Hour)) + `, ` + i64(at(-2*time.Hour)) + `,
			'error', 'overloaded_error', 'rate limit exceeded 429 at 80 req')`,
		// 窗口外（8 天前）error 行：不得进签名
		`INSERT INTO model_usage VALUES ('mu7', 'sess-cccc3333', ` +
			i64(at(-8*24*time.Hour)) + `, ` + i64(at(-8*24*time.Hour)) + `,
			'error', 'old_error', 'legacy 900 failure')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("夹具语句失败: %v\n%s", err, s)
		}
	}

	rep, err := Run(db, Options{Now: now, Days: 7, StaleHours: 1})
	if err != nil {
		t.Fatalf("Run 应成功，得 error: %v", err)
	}

	// —— 分类：恰 A(C1) 与 B(C2) 进卡死清单，末次活动最旧在前（B -2h45m 先于 A -2h）——
	if len(rep.StaleSessions) != 2 {
		t.Fatalf("卡死会话应恰 2 个（A/B），得 %d: %+v", len(rep.StaleSessions), rep.StaleSessions)
	}
	b, a := rep.StaleSessions[0], rep.StaleSessions[1]
	if a.SessionID != "sess-aaaa1111" || a.Kind != "C1" {
		t.Fatalf("A 应为 C1（sess-aaaa1111），得 %s %s", a.SessionID, a.Kind)
	}
	if b.SessionID != "sess-bbbb2222" || b.Kind != "C2" {
		t.Fatalf("B 应为 C2（sess-bbbb2222），得 %s %s", b.SessionID, b.Kind)
	}
	if a.LastActivity != at(-2*time.Hour) || b.LastActivity != at(-2*time.Hour-45*time.Minute) {
		t.Fatalf("末次活动 A/B 应为 %d/%d，得 %d/%d",
			at(-2*time.Hour), at(-2*time.Hour-45*time.Minute), a.LastActivity, b.LastActivity)
	}
	// 死亡/恢复联动：A 的最近 error 轮=死亡
	if a.LastErrorSig != "api_error|connection reset after N retries" || a.LastErrorOut != "death" {
		t.Fatalf("A 最近错误应为 api 签名+死亡，得 %q / %q", a.LastErrorSig, a.LastErrorOut)
	}
	// C/D（新鲜）与 E/F（超阈但非 C1/C2）不得出现
	for _, s := range rep.StaleSessions {
		switch s.SessionID {
		case "sess-cccc3333", "sess-dddd4444", "sess-eeee5555", "sess-ffff6666":
			t.Fatalf("会话 %s 不应判卡死: %+v", s.SessionID, s)
		}
	}

	// —— 签名归一 + 计数 + 死亡/恢复标记 ——
	want := map[string]struct {
		count     int
		dead      int
		recovered int
	}{
		"api_error|connection reset after N retries":      {1, 1, 0},
		"timeout_error|timeout waiting for model Nms":     {1, 0, 1},
		"overloaded_error|rate limit exceeded N at N req": {2, 2, 0},
	}
	if len(rep.ErrorSignatures) != len(want) {
		t.Fatalf("签名应恰 %d 个，得 %d: %+v", len(want), len(rep.ErrorSignatures), rep.ErrorSignatures)
	}
	for _, g := range rep.ErrorSignatures {
		w, ok := want[g.Signature]
		if !ok {
			t.Fatalf("意外签名 %q", g.Signature)
		}
		if g.Count != w.count || g.Dead != w.dead || g.Recovered != w.recovered {
			t.Fatalf("签名 %q 应 count=%d dead=%d recovered=%d，得 %d/%d/%d",
				g.Signature, w.count, w.dead, w.recovered, g.Count, g.Dead, g.Recovered)
		}
	}
	if rep.ErrorSignatures[0].Signature != "overloaded_error|rate limit exceeded N at N req" {
		t.Fatalf("次数最多的签名应排首位，得 %q", rep.ErrorSignatures[0].Signature)
	}

	// —— fail-open 计数 ——
	if rep.SkippedRows != 1 {
		t.Fatalf("skipped_rows 应为 1（F 的破损行），得 %d", rep.SkippedRows)
	}
	if len(rep.CheckErrors) != 0 {
		t.Fatalf("四表齐全时不应有降级说明: %v", rep.CheckErrors)
	}

	// —— --json 契约键：恒含 stale_sessions / error_signatures / skipped_rows ——
	j, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("序列化 Report: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(j, &m); err != nil {
		t.Fatalf("反序列化 Report: %v", err)
	}
	for _, k := range []string{"stale_sessions", "error_signatures", "skipped_rows"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("--json 应恒含契约键 %q，实际键集: %v", k, m)
		}
	}
	if v, ok := m["skipped_rows"].(float64); !ok || v != 1 {
		t.Fatalf("JSON skipped_rows 应为 1，得 %v", m["skipped_rows"])
	}
}

func i64(v int64) string {
	return strconv.FormatInt(v, 10)
}
