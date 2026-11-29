// deliveryguard_test.go：双门纯判定表驱动 + 假 db fixture（t.TempDir，
// 零真实环境）。核心不变量：t76 形态拦（reason 含「折叠」）；末段有
// fence/词表未中/无段全放行；IO 异常 fail-open 放行。
package deliveryguard

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// newFixtureDB 假根库（真库 DDL 等价子集：session_input 抄 steer fixture
// 2026-10-11 实库 sqlite_master 形态；part 抄 analyze fixture）。
// userText 落 promoted session_input；part 三行=中段 fence(1001) / synthetic
// fence(1002，须被滤)/ 末段 finalText(1003)。
func newFixtureDB(t *testing.T, userText, finalText string) string {
	t.Helper()
	return newFixtureDBSegs(t, userText, []string{
		"跑法：\n```bash\necho hi\n```",
		"注入提示：```bash\necho x\n```",
		finalText,
	}, map[int]bool{1: true})
}

// newFixtureDBSegs 自定义段集 fixture（同毫秒 tiebreaker/用户自贴回声等
// 用例用）：parts 依序落 part 行，time_created=1001+i、sequence=i+1，
// synthetic 索引集内行带 synthetic:true；parts 为 nil 即只有 session_input。
func newFixtureDBSegs(t *testing.T, userText string, parts []string, synthetic map[int]bool) string {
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
		VALUES ('u1', 'sess-fix', 'sendText', 'queue', ?, 1, 'promoted', 1000, 1000)`,
		string(payload)); err != nil {
		t.Fatal(err)
	}
	for i, text := range parts {
		b, err := json.Marshal(text) // JSON 字符串转义统一走标准库，禁手拼
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		sb.WriteString(`{"type":"text"`)
		if synthetic[i] {
			sb.WriteString(`,"synthetic":true`)
		}
		sb.WriteString(`,"text":`)
		sb.Write(b)
		sb.WriteString(`}`)
		if _, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data, sequence)
			VALUES (?, 'm1', 'sess-fix', ?, ?, ?)`, fmt.Sprintf("p%d", i), int64(1001+i), sb.String(), int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	return dbPath
}

func seg(text string, ms int64) TextSeg { return TextSeg{Text: text, TimeMs: ms} }

// TestShouldBlock 双门纯判定表驱动：t76 形态拦/末段有 fence 放/词表未中
// 放/无段放/中段无 fence 放/stdin 快照不参与判定。
func TestDeliveryShouldBlock(t *testing.T) {
	cases := []struct {
		name       string
		user       string
		stdinFinal string
		segs       []TextSeg
		want       bool
	}{
		{"t76 形态拦", "给我命令", "见上一条",
			[]TextSeg{seg("跑法：\n```bash\necho hi\n```", 1), seg("命令见上一条。", 2)}, true},
		{"末段已含代码块→放", "给我命令", "",
			[]TextSeg{seg("```bash\necho hi\n```", 1), seg("完整命令：\n```bash\necho hi\n```", 2)}, false},
		{"词表未中→放", "帮我看看这段日志", "",
			[]TextSeg{seg("```bash\necho hi\n```", 1), seg("见上一条。", 2)}, false},
		{"无 text 段→放", "给我命令", "", nil, false},
		{"中段无代码块→放", "跑一下", "",
			[]TextSeg{seg("分析结论如下。", 1), seg("见上一条。", 2)}, false},
		{"仅末段无中段→放", "给我命令", "", []TextSeg{seg("见上一条。", 1)}, false},
		{"stdin 快照截断不参与判定", "验证一下", "命令见上",
			[]TextSeg{seg("```bash\necho hi\n```", 1), seg("命令见上一条消息。", 2)}, true},
		{"空词表文本→放", "", "", []TextSeg{seg("```bash\nx\n```", 1), seg("完。", 2)}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason := ShouldBlock(c.user, c.segs, c.stdinFinal)
			if got != c.want {
				t.Fatalf("ShouldBlock=%v，期望 %v（reason=%q）", got, c.want, reason)
			}
			if c.want && !strings.Contains(reason, "折叠") {
				t.Fatalf("拦停 reason 须含「折叠」，得 %q", reason)
			}
		})
	}
}

// TestQueryFixture 假库上验两查询：promoted payload.text 取原文、回合
// 起点毫秒正确；段列表时间升序且 synthetic 注入行被滤。
func TestDeliveryQueryFixture(t *testing.T) {
	dbPath := newFixtureDB(t, "给我命令", "命令见上一条消息。")
	db, err := sql.Open("sqlite", roDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	userText, sinceMs, err := UserTurnMessage(db, "sess-fix")
	if err != nil {
		t.Fatalf("UserTurnMessage: %v", err)
	}
	if userText != "给我命令" || sinceMs != 1000 {
		t.Fatalf("userText=%q sinceMs=%d，期望 给我命令/1000", userText, sinceMs)
	}
	segs, err := TurnTextSegs(db, "sess-fix", sinceMs)
	if err != nil {
		t.Fatalf("TurnTextSegs: %v", err)
	}
	if len(segs) != 2 {
		t.Fatalf("synthetic 注入行应被滤，期望 2 段得 %d 段: %+v", len(segs), segs)
	}
	if !strings.Contains(segs[0].Text, Fence) || segs[0].TimeMs != 1001 {
		t.Fatalf("中段不符: %+v", segs[0])
	}
	if segs[1].Text != "命令见上一条消息。" || segs[1].TimeMs != 1003 {
		t.Fatalf("末段不符: %+v", segs[1])
	}
	if _, _, err := UserTurnMessage(db, "sess-none"); err == nil {
		t.Fatal("无 promoted 行应报错（fail-open 由调用方收口）")
	}
}

// TestRun 组合面：t76 形态拦（reason 含「折叠」）/无 session/空 db 路径/
// db 文件缺失/损坏文件全 fail-open 放行；末段双源不一致只记 stderr 仍拦。
func TestDeliveryRun(t *testing.T) {
	dbPath := newFixtureDB(t, "给我命令", "命令见上一条消息。")
	blocked, reason := Run(dbPath, "sess-fix", "命令见上一条消息。", io.Discard)
	if !blocked || !strings.Contains(reason, "折叠") {
		t.Fatalf("t76 形态应拦，blocked=%v reason=%q", blocked, reason)
	}
	if blocked, _ := Run(dbPath, "sess-none", "", io.Discard); blocked {
		t.Fatal("无 promoted 行应放行")
	}
	if blocked, _ := Run("", "sess-fix", "", io.Discard); blocked {
		t.Fatal("空 db 路径应短路放行")
	}
	if blocked, _ := Run(dbPath, "  ", "", io.Discard); blocked {
		t.Fatal("空 session 应短路放行")
	}
	if blocked, _ := Run(filepath.Join(t.TempDir(), "nope.sqlite"), "sess-fix", "", io.Discard); blocked {
		t.Fatal("db 文件缺失应 fail-open 放行")
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.sqlite")
	if err := os.WriteFile(corrupt, []byte("not a sqlite file at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if blocked, _ := Run(corrupt, "sess-fix", "", io.Discard); blocked {
		t.Fatal("损坏 db 应 fail-open 放行")
	}
	// 双源不一致：stdin 快照与 part 末段互不包含 → 仍以 part 为准拦停，
	// stderr 记一行诊断。
	var errBuf bytes.Buffer
	blocked, _ = Run(dbPath, "sess-fix", "完全无关的快照文本", &errBuf)
	if !blocked {
		t.Fatal("双源不一致仍应以 part 末段为准拦停")
	}
	if !strings.Contains(errBuf.String(), "不一致") {
		t.Fatalf("双源不一致应记 stderr，得 %q", errBuf.String())
	}
	// 一致（子串容差）时不记诊断。
	var quiet bytes.Buffer
	Run(dbPath, "sess-fix", "命令见上一条消息。", &quiet)
	if quiet.Len() != 0 {
		t.Fatalf("双源一致不应记 stderr，得 %q", quiet.String())
	}
}

// TestMatchUserTurn hint 侧门 A 组合：命中/未中/异常全态。
func TestDeliveryMatchUserTurn(t *testing.T) {
	dbPath := newFixtureDB(t, "给我命令", "")
	if !MatchUserTurn(dbPath, "sess-fix") {
		t.Fatal("门 A 应命中")
	}
	miss := newFixtureDB(t, "帮我看看日志", "")
	if MatchUserTurn(miss, "sess-fix") {
		t.Fatal("词表未中应 false")
	}
	if MatchUserTurn(filepath.Join(t.TempDir(), "nope.sqlite"), "sess-fix") {
		t.Fatal("db 缺失应 fail-open false")
	}
	if MatchUserTurn(dbPath, "") {
		t.Fatal("空 session 应 false")
	}
}

// TestDeliveryRunPanicFailOpen P1：sqlite 调用链 panic 被 Run 的 defer
// recover 兜成放行（hookStopRun 层另有二道 recover，见 cmd/zb 测试）。
func TestDeliveryRunPanicFailOpen(t *testing.T) {
	orig := queryTurnFn
	queryTurnFn = func(string, string) (string, []TextSeg, error) { panic("boom") }
	defer func() { queryTurnFn = orig }()
	blocked, reason := Run("db.sqlite", "sess-fix", "", io.Discard)
	if blocked || reason != "" {
		t.Fatalf("panic 应兜成放行，得 blocked=%v reason=%q", blocked, reason)
	}
}

// TestDeliveryRunSkipUserEcho P2-1：用户自贴代码块的 part 镜像首段不作
// 门 B 依据——全等首段剔除后中段无 fence → 放行；前缀相似（模型复述）
// 不剔除 → 仍拦。
func TestDeliveryRunSkipUserEcho(t *testing.T) {
	echo := "给我命令，我自己找到的：\n```bash\necho hi\n```"
	echoDB := newFixtureDBSegs(t, echo, []string{
		echo,      // 首段=用户原话 part 镜像（全等，含 fence）
		"分析过程如下。", // 中段无 fence
		"见上一条。",   // 末段无 fence
	}, nil)
	if blocked, _ := Run(echoDB, "sess-fix", "见上一条。", io.Discard); blocked {
		t.Fatal("用户自贴代码块不应开门 B，应放行")
	}
	// 前缀相似非全等（模型复述开头+自己的 fence）：不剔除，门 B 照开。
	prefix := echo[:strings.Index(echo, "\n")] // "给我命令，我自己找到的："（无 fence 前缀）
	nearDB := newFixtureDBSegs(t, echo, []string{
		prefix + "\n复述与展开：\n```bash\necho x\n```",
		"中间说明。",
		"见上一条。",
	}, nil)
	if blocked, _ := Run(nearDB, "sess-fix", "见上一条。", io.Discard); !blocked {
		t.Fatal("前缀相似非全等不应剔除，仍应拦停")
	}
}

// TestDeliveryQuerySegTiebreak P2-2：同毫秒并列时按 sequence 升序定序
// （构造 sequence 与插入 rowid 反序——只按 time_created 排序时顺序未定义，
// 加 tiebreaker 后必为 seq 序）。
func TestDeliveryQuerySegTiebreak(t *testing.T) {
	dbPath := newFixtureDBSegs(t, "给我命令", nil, nil)
	// 插入用写句柄，查询重开生产同款 ro 句柄（两段生命周期分明）。
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	insertPart := func(id, text string, seq int64) {
		t.Helper()
		b, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO part (id, message_id, session_id, time_created, data, sequence)
			VALUES (?, 'm1', 'sess-fix', 1001, ?, ?)`, id, `{"type":"text","text":`+string(b)+`}`, seq); err != nil {
			t.Fatal(err)
		}
	}
	insertPart("pA", "后插先排", 2) // rowid 在前、sequence 在后
	insertPart("pB", "先插后排", 1) // rowid 在后、sequence 在前
	db.Close()
	ro, err := sql.Open("sqlite", roDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	segs, err := TurnTextSegs(ro, "sess-fix", 1000)
	if err != nil {
		t.Fatalf("TurnTextSegs: %v", err)
	}
	if len(segs) != 2 || segs[0].Text != "先插后排" || segs[1].Text != "后插先排" {
		t.Fatalf("同毫秒应按 sequence 升序: %+v", segs)
	}
}
