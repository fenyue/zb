package sessionexport

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const fixtureSessionID = "session_b7cd13818fc84480f987d960c4c3ae2f"

// newFixtureDB 手建 mini 三表 fixture（真实 schema 收窄版）：
// user 1 条 → 助手连续 2 条（归并）→ hidden 两条（system_reminder 与
// uiVisibility 各一）→ 助手带 tool part（3000 字符输出，截断）→
// 助手带 reasoning + step-start（details/跳过）→ 白名单外两条（semantics
// 缺失与未知 kind，fail-closed 不导出）→ 坏 JSON 各一（容错）。
func newFixtureDB(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT, directory TEXT,
			time_created INTEGER, time_updated INTEGER, time_deleted INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`INSERT INTO session VALUES ('` + fixtureSessionID + `', '测试会话 导出', 'F:/code/proj',
			1730000000000, 1730003600000, NULL)`,
		`INSERT INTO message VALUES ('m1', '` + fixtureSessionID + `', 1730000000000, 1730000000000,
			'{"role":"user","semantics":{"kind":"user_prompt"}}', 1)`,
		`INSERT INTO part VALUES ('p1', 'm1', '` + fixtureSessionID + `', 1730000000000, 1730000000000,
			'{"type":"text","text":"你好，帮我看看这个函数"}', 1)`,
		`INSERT INTO message VALUES ('m2', '` + fixtureSessionID + `', 1730000060000, 1730000060000,
			'{"role":"assistant","modelId":"glm-5.3-flash","semantics":{"kind":"assistant_response"}}', 2)`,
		`INSERT INTO part VALUES ('p2', 'm2', '` + fixtureSessionID + `', 1730000060000, 1730000060000,
			'{"type":"text","text":"第一段回答"}', 1)`,
		`INSERT INTO message VALUES ('m3', '` + fixtureSessionID + `', 1730000120000, 1730000120000,
			'{"role":"assistant","semantics":{"kind":"assistant_response"}}', 3)`,
		`INSERT INTO part VALUES ('p3', 'm3', '` + fixtureSessionID + `', 1730000120000, 1730000120000,
			'{"type":"text","text":"第二段回答"}', 1)`,
		`INSERT INTO message VALUES ('m4', '` + fixtureSessionID + `', 1730000180000, 1730000180000,
			'{"role":"user","semantics":{"kind":"system_reminder","uiVisibility":"hidden"}}', 4)`,
		`INSERT INTO part VALUES ('p4', 'm4', '` + fixtureSessionID + `', 1730000180000, 1730000180000,
			'{"type":"text","text":"SYSTEM-REMINDER-SECRET 不应出现"}', 1)`,
		`INSERT INTO message VALUES ('m5', '` + fixtureSessionID + `', 1730000240000, 1730000240000,
			'{"role":"user","semantics":{"kind":"user_prompt","uiVisibility":"hidden"}}', 5)`,
		`INSERT INTO part VALUES ('p5', 'm5', '` + fixtureSessionID + `', 1730000240000, 1730000240000,
			'{"type":"text","text":"HIDDEN-SECRET 也不应出现"}', 1)`,
		`INSERT INTO message VALUES ('m6', '` + fixtureSessionID + `', 1730000300000, 1730000300000,
			'{"role":"assistant","semantics":{"kind":"assistant_response"}}', 6)`,
		`INSERT INTO message VALUES ('m7', '` + fixtureSessionID + `', 1730000360000, 1730000360000,
			'{"role":"assistant","semantics":{"kind":"assistant_response"}}', 7)`,
		`INSERT INTO part VALUES ('p7', 'm7', '` + fixtureSessionID + `', 1730000360000, 1730000360000,
			'{"type":"reasoning","text":"内部思考 ABC"}', 1)`,
		`INSERT INTO part VALUES ('p8', 'm7', '` + fixtureSessionID + `', 1730000360000, 1730000360000,
			'{"type":"step-start"}', 2)`,
		// 白名单外 fail-closed：semantics 缺失（m9）与未知 kind（m10）不导出
		`INSERT INTO message VALUES ('m9', '` + fixtureSessionID + `', 1730000480000, 1730000480000,
			'{"role":"assistant"}', 9)`,
		`INSERT INTO part VALUES ('p10', 'm9', '` + fixtureSessionID + `', 1730000480000, 1730000480000,
			'{"type":"text","text":"NO-SEMANTICS-SECRET 不应出现"}', 1)`,
		`INSERT INTO message VALUES ('m10', '` + fixtureSessionID + `', 1730000540000, 1730000540000,
			'{"role":"assistant","semantics":{"kind":"tool_result"}}', 10)`,
		`INSERT INTO part VALUES ('p11', 'm10', '` + fixtureSessionID + `', 1730000540000, 1730000540000,
			'{"type":"text","text":"UNKNOWN-KIND-SECRET 不应出现"}', 1)`,
		// 容错：坏 JSON 的 message 与 part 各一，装载须跳过不报错
		`INSERT INTO message VALUES ('m8', '` + fixtureSessionID + `', 1730000420000, 1730000420000,
			'{"role":"assistant"坏JSON', 8)`,
		`INSERT INTO part VALUES ('p9', 'm1', '` + fixtureSessionID + `', 1730000000000, 1730000000000,
			'{"type":"text"坏JSON', 2)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("fixture: %v\n%s", err, s)
		}
	}
	// tool part（3000 字符输出）参数化插入，免拼接转义。
	bigOut := strings.Repeat("A", 3000)
	toolPart := fmt.Sprintf(`{"type":"tool","tool":"Bash","state":{"status":"completed",
		"input":{"command":"go test ./...","description":"跑测试"},"output":"%s"}}`, bigOut)
	if _, err := db.Exec(`INSERT INTO part VALUES ('p6', 'm6', ?, 1730000300000, 1730000300000, ?, 1)`,
		fixtureSessionID, toolPart); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

// toolSuffix 截断注（与 truncateRunes 文案一致）。
func toolSuffix(total int) string {
	return fmt.Sprintf("\n…(截断，共 %d 字符)", total)
}

func TestLoadSessionAndMarkdown(t *testing.T) {
	dbPath := newFixtureDB(t)
	doc, err := LoadSession(dbPath, fixtureSessionID)
	if err != nil {
		t.Fatal(err)
	}
	// 归并：user 1 轮 + assistant（m2/m3/m6/m7 连续同角色）1 轮。
	if len(doc.Turns) != 2 {
		t.Fatalf("轮次归并失败: got %d turns, want 2", len(doc.Turns))
	}
	if doc.Turns[0].Role != "user" || doc.Turns[1].Role != "assistant" {
		t.Fatalf("角色不符: %q / %q", doc.Turns[0].Role, doc.Turns[1].Role)
	}
	// assistant 轮块：text,text,tool,reasoning（step-start 跳过、坏 part 跳过）。
	if len(doc.Turns[1].Blocks) != 4 {
		t.Fatalf("assistant 块数: got %d, want 4", len(doc.Turns[1].Blocks))
	}
	if doc.Model != "glm-5.3-flash" {
		t.Fatalf("Model 提取: got %q", doc.Model)
	}
	// 截断：3000 字符输出 → 2000 + 截断注，Truncated=true。
	tb, ok := doc.Turns[1].Blocks[2].(ToolBlock)
	if !ok {
		t.Fatalf("Blocks[2] 类型: %T", doc.Turns[1].Blocks[2])
	}
	if !tb.Truncated {
		t.Fatal("ToolBlock.Truncated = false, want true")
	}
	if got, want := utf8.RuneCountInString(tb.Output), 2000+utf8.RuneCountInString(toolSuffix(3000)); got != want {
		t.Fatalf("output 长度: got %d, want %d", got, want)
	}
	if !strings.HasSuffix(tb.Output, toolSuffix(3000)) {
		t.Fatalf("截断注缺失: %q", tb.Output[len(tb.Output)-30:])
	}
	if tb.Command != "go test ./..." || tb.Tool != "Bash" || tb.Desc != "跑测试" {
		t.Fatalf("tool 字段提取: %+v", tb)
	}

	md := RenderMarkdown(doc, DefaultOpts())
	// 引用行整行期望由 doc 字段拼装（时间本地时区，禁硬编码绝对时刻）。
	quote := fmt.Sprintf("> 会话 `%s` · %s · 模型 %s · 目录 %s",
		doc.SessionID, doc.CreatedAt.Format("2006-01-02 15:04"), doc.Model, doc.Directory)
	for _, want := range []string{
		"# 测试会话 导出",
		quote,
		"## 🧑 用户",
		"## 🤖 助手",
		"你好，帮我看看这个函数",
		"第一段回答",
		"<details><summary>💭 思考过程</summary>",
		"内部思考 ABC",
		"```bash\ngo test ./...\n```",
		toolSuffix(3000),
	} {
		if !strings.Contains(md, want) {
			t.Errorf("md 缺 %q", want)
		}
	}
	if n := strings.Count(md, "## 🧑 用户"); n != 1 {
		t.Errorf("用户标题数: got %d, want 1", n)
	}
	if n := strings.Count(md, "## 🤖 助手"); n != 1 {
		t.Errorf("助手标题数: got %d, want 1（连续同角色归并）", n)
	}
	for _, banned := range []string{"不应出现", "system_reminder", "HIDDEN-SECRET",
		"NO-SEMANTICS-SECRET", "UNKNOWN-KIND-SECRET"} {
		if strings.Contains(md, banned) {
			t.Errorf("泄漏: md 含 %q", banned)
		}
	}
	// -no-reasoning 路径：思考块不渲染。
	mdNoRe := RenderMarkdown(doc, Opts{ToolOutputLimit: 2000, IncludeReasoning: false})
	if strings.Contains(mdNoRe, "内部思考") {
		t.Error("IncludeReasoning=false 仍渲染思考块")
	}
}

func TestRenderHTML(t *testing.T) {
	dbPath := newFixtureDB(t)
	doc, err := LoadSession(dbPath, fixtureSessionID)
	if err != nil {
		t.Fatal(err)
	}
	h := RenderHTML(doc, DefaultOpts())
	if !strings.Contains(h, "<details>") || strings.Contains(h, "<details open") {
		t.Error("HTML 缺省 details 应无 open 属性")
	}
	if !strings.Contains(h, "<h2>") || !strings.Contains(h, "<blockquote>") ||
		!strings.Contains(h, "<hr>") || !strings.Contains(h, "<pre") {
		t.Error("HTML 结构元素缺失（h2/blockquote/hr/pre）")
	}
	if !strings.Contains(h, "内部思考 ABC") || !strings.Contains(h, "go test ./...") {
		t.Error("HTML 正文内容缺失")
	}
	open := RenderHTML(doc, Opts{ToolOutputLimit: 2000, IncludeReasoning: true, ExpandDetails: true})
	if !strings.Contains(open, "<details open") {
		t.Error("ExpandDetails=true 未加 open 属性")
	}
}

func TestFindSessions(t *testing.T) {
	dbPath := newFixtureDB(t)
	// 空 ref=最近列表。
	all, err := FindSessions(dbPath, "", 10)
	if err != nil || len(all) != 1 || all[0].ID != fixtureSessionID {
		t.Fatalf("空 ref: %v %+v", err, all)
	}
	if all[0].Title != "测试会话 导出" || all[0].UpdatedAt.IsZero() {
		t.Fatalf("清单字段: %+v", all[0])
	}
	for _, ref := range []string{"session_b7cd", "b7cd1381", "测试"} {
		rows, err := FindSessions(dbPath, ref, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("ref %q: err=%v rows=%d", ref, err, len(rows))
		}
	}
	if rows, _ := FindSessions(dbPath, "不存在xyz", 10); len(rows) != 0 {
		t.Fatalf("无命中应空列表: %+v", rows)
	}
	// LIKE 通配符按字面匹配：id 含 13818，未转义的 "1%" 会膨胀命中。
	if rows, _ := FindSessions(dbPath, "1%", 10); len(rows) != 0 {
		t.Fatalf("LIKE 通配符未转义: %+v", rows)
	}
}

func TestLoadSessionNotFound(t *testing.T) {
	dbPath := newFixtureDB(t)
	_, err := LoadSession(dbPath, "session_nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("应包装 ErrNotFound sentinel: %v", err)
	}
}

func TestKeepLastRounds(t *testing.T) {
	mk := func(role, txt string) Turn {
		return Turn{Role: role, Blocks: []Block{TextBlock{Text: txt}}}
	}
	doc := &Doc{Turns: []Turn{
		mk("user", "q1"), mk("assistant", "a1"),
		mk("user", "q2"), mk("assistant", "a2"),
		mk("user", "q3"), mk("assistant", "a3"),
	}}
	KeepLastRounds(doc, 2)
	if len(doc.Turns) != 4 {
		t.Fatalf("keep 2: got %d turns, want 4", len(doc.Turns))
	}
	if got := doc.Turns[0].Blocks[0].(TextBlock).Text; got != "q2" {
		t.Fatalf("起点错位: got %q, want q2", got)
	}
	if doc.Turns[3].Blocks[0].(TextBlock).Text != "a3" {
		t.Fatal("尾轮内容不符")
	}
	KeepLastRounds(doc, 99) // 用户轮不多于 n：原样
	if len(doc.Turns) != 4 {
		t.Fatal("n 超量应原样")
	}
	KeepLastRounds(doc, 0) // n<=0：no-op
	if len(doc.Turns) != 4 {
		t.Fatal("n=0 应 no-op")
	}
}

func TestBrowserDetectAndFileURL(t *testing.T) {
	if _, err := findBrowserFrom(nil); err == nil ||
		!strings.Contains(err.Error(), "未找到 Edge/Chrome") ||
		!strings.Contains(err.Error(), "--browser") {
		t.Fatalf("找不到浏览器错误文案不符: %v", err)
	}
	switch runtime.GOOS {
	case "windows", "darwin":
		cands := browserCandidates()
		if len(cands) == 0 {
			t.Fatal("候选列表为空")
		}
		for _, c := range cands {
			if !filepath.IsAbs(c) {
				t.Errorf("候选非绝对路径: %s", c)
			}
		}
	}
	// URL 元字符：#/? 截断 URL、裸 % 被误读为编码开头（RoDSN 同款口径）。
	if runtime.GOOS == "windows" {
		got := fileURLFor(`C:\a b\目录 x.html`)
		if !strings.HasPrefix(got, "file:///c:/") || !strings.Contains(got, "a%20b") {
			t.Fatalf("file URL: got %q", got)
		}
		got = fileURLFor(`C:\x\p#1?q=2%3f.html`)
		if !strings.HasSuffix(got, "p%231%3Fq=2%253f.html") {
			t.Fatalf("file URL 元字符转义: got %q", got)
		}
	} else {
		got := fileURLFor("/tmp/a b.html")
		if got != "file:///tmp/a%20b.html" {
			t.Fatalf("file URL: got %q", got)
		}
		if got := fileURLFor("/tmp/p#1?q=2%3f.html"); got != "file:///tmp/p%231%3Fq=2%253f.html" {
			t.Fatalf("file URL 元字符转义: got %q", got)
		}
	}
}

// TestExportNestedFence 嵌套围栏（致命项 5）：tool command/output 正文含
// ``` 时 md 围栏动态升级 ````（层级>3）不破栏；无嵌套的保持三反引号。
// mdFence 先做正例+反例程序化自验（禁肉眼复查），再走 fixture db 端到端。
func TestExportNestedFence(t *testing.T) {
	const fence = "```"
	for _, c := range []struct{ in, want string }{
		{"plain code", "```"},
		{"line1\nline2", "```"},
		{"~~~", "```"}, // 波浪围栏不触发升级
		{fence, "````"},
		{"```bash\necho hi\n```", "````"},
		{"前文````后文", "````"},
	} {
		if got := mdFence(c.in); got != c.want {
			t.Errorf("mdFence(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	dbPath := newFixtureDB(t)
	// 追加嵌套正文：user text part 含 ```bash 围栏；assistant 追加 tool
	// part，command 与 output 均含 ```（JSON 文本层 \n 由解析还原换行）。
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	nested := []struct{ id, mid, seq, data string }{
		{"pf1", "m1", "3",
			`{"type":"text","text":"看这段：\n` + fence + `bash\necho nested\n` + fence + `\n完毕"}`},
		{"pf2", "m6", "2",
			`{"type":"tool","tool":"Bash","state":{"status":"completed",` +
				`"input":{"command":"echo ` + fence + `","description":"嵌套命令"},` +
				`"output":"` + fence + `out` + fence + `"}}`},
	}
	for _, p := range nested {
		if _, err := db.Exec(`INSERT INTO part VALUES (?, ?, ?, 1730000000000, 1730000000000, ?, ?)`,
			p.id, p.mid, fixtureSessionID, p.data, p.seq); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadSession(dbPath, fixtureSessionID)
	if err != nil {
		t.Fatal(err)
	}
	md := RenderMarkdown(doc, DefaultOpts())
	for _, want := range []string{
		"````bash\necho ```\n````",    // command 围栏升级（层级>3）
		"````\n```out```\n````",       // output 围栏升级
		"```bash\ngo test ./...\n```", // 无嵌套不升级（反例）
	} {
		if !strings.Contains(md, want) {
			t.Errorf("md 缺 %q", want)
		}
	}
}
