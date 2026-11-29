package httpapi

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// buildExportFixture 建导出端点专用 mini ZCode db：sessionexport 按真实
// schema 查询（message/part 均按 sequence 列排序），buildZCodeFixture 的
// message 表无 sequence 列会直接 SQL 报错，故独立建表不动共用夹具。
// 内容：user 一轮 + 助手一轮（含 reasoning）+ hidden 系统注入一条。
func buildExportFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	db, err := sql.Open("sqlite", path) // driver 经 store 包 blank import 注册
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const sid = "sess_export_e2f8"
	stmts := []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, title TEXT, directory TEXT,
			time_created INTEGER, time_updated INTEGER, time_deleted INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
			time_created INTEGER, time_updated INTEGER, data TEXT, sequence INTEGER)`,
		`INSERT INTO session VALUES ('` + sid + `', '导出端点冒烟会话', 'F:/code/proj',
			1730000000000, 1730003600000, NULL)`,
		`INSERT INTO message VALUES ('m1', '` + sid + `', 1, 1,
			'{"role":"user","semantics":{"kind":"user_prompt"}}', 1)`,
		`INSERT INTO part VALUES ('p1', 'm1', '` + sid + `', 1, 1,
			'{"type":"text","text":"你好，导出这个会话"}', 1)`,
		`INSERT INTO message VALUES ('m2', '` + sid + `', 2, 2,
			'{"role":"assistant","modelId":"GLM-5.3","semantics":{"kind":"assistant_response"}}', 2)`,
		`INSERT INTO part VALUES ('p2', 'm2', '` + sid + `', 2, 2,
			'{"type":"text","text":"这是助手回答"}', 1)`,
		`INSERT INTO part VALUES ('p3', 'm2', '` + sid + `', 2, 2,
			'{"type":"reasoning","text":"端点内部思考痕迹"}', 2)`,
		`INSERT INTO message VALUES ('m3', '` + sid + `', 3, 3,
			'{"role":"user","semantics":{"kind":"system_reminder","uiVisibility":"hidden"}}', 3)`,
		`INSERT INTO part VALUES ('p4', 'm3', '` + sid + `', 3, 3,
			'{"type":"text","text":"SECRET-HIDDEN-MARKER 不得外泄"}', 1)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("fixture: %v\n%s", err, s)
		}
	}
	return path
}

// TestSessionExport 导出主路径：200 + 三头 + md 体（轮标题在、hidden 不在、
// reasoning 随缺省导出——DefaultOpts 与 CLI 口径一致）。
func TestSessionExport(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildExportFixture(t))).Handler())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + "/api/sessions/sess_export_e2f8/export?fmt=md")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export code=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("Content-Type=%q", ct)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options=%q", resp.Header.Get("X-Content-Type-Options"))
	}
	cd := resp.Header.Get("Content-Disposition")
	if !strings.Contains(cd, `attachment; filename="session-ort_e2f8.md"`) {
		t.Errorf("Content-Disposition 缺 ASCII 回退段（id 后 8 位）: %q", cd)
	}
	if !strings.Contains(cd, "filename*=UTF-8''") {
		t.Errorf("Content-Disposition 缺 RFC5987 中文段: %q", cd)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	md := string(body)
	if !strings.Contains(md, "## 🧑 用户") || !strings.Contains(md, "## 🤖 助手") {
		t.Errorf("缺角色轮标题:\n%s", md)
	}
	if strings.Contains(md, "SECRET-HIDDEN-MARKER") {
		t.Errorf("hidden/system_reminder 消息泄漏进导出物")
	}
	if !strings.Contains(md, "端点内部思考痕迹") {
		t.Errorf("reasoning 应随缺省导出（DefaultOpts.IncludeReasoning）")
	}
}

// TestSessionExportErrors 错误分支：fmt 非法 400、不存在会话 404、
// ZCode db 未配置 500（同族 handleSessionAnomalies 口径——export 必须直读
// ZCode db，无徽标端点那样的替代数据源）。
func TestSessionExportErrors(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(newTestAPI(t, seedStore(t),
		WithZCodeDB(buildExportFixture(t))).Handler())
	t.Cleanup(ts.Close)

	if resp, err := http.Get(ts.URL + "/api/sessions/sess_export_e2f8/export?fmt=pdf"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("fmt=pdf 应 400，实得 %d", resp.StatusCode)
		}
	}
	if resp, err := http.Get(ts.URL + "/api/sessions/sess_none/export"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("不存在会话应 404，实得 %d", resp.StatusCode)
		}
	}

	// 显式 WithZCodeDB("")：New 无选项时会用 UserHomeDir 兜底填充真实
	// 家目录 db 路径（httpapi.go），空值分支仅显式空串可达（零真实环境）。
	ts2 := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB("")).Handler())
	t.Cleanup(ts2.Close)
	resp, err := http.Get(ts2.URL + "/api/sessions/sess_export_e2f8/export")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("zcodeDB 未配置应 500，实得 %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "ZCode db 路径未配置") {
		t.Errorf("错误文案异常: %s", b)
	}
}

// TestExportSlug slug 规则正例+反例（程序化自验，禁肉眼）：空白压连字符、
// 控制符与文件名非法符号剔除、全符号标题返回空、40 字节预算按 rune 截断。
func TestExportSlug(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"大上下文会话", "大上下文会话"},
		{"a b/c:d", "a-bcd"}, // 空白→'-'，符号剔除不留空档
		{"???", ""},          // 全符号 → 空（端点只留 ASCII 回退段）
		{"  两端空白  ", "两端空白"},
		{"控制\x00符", "控制符"},
		{"连--字符_", "连--字符_"},
	}
	for _, c := range cases {
		if got := exportSlug(c.in); got != c.want {
			t.Errorf("exportSlug(%q)=%q want %q", c.in, got, c.want)
		}
	}
	// 40 字节预算 + rune 边界：20 个 CJK（60 字节）截到 ≤40 字节且合法 UTF-8。
	got := exportSlug(strings.Repeat("会", 20))
	if len(got) > 40 || !utf8.ValidString(got) || got != strings.Repeat("会", 13) {
		t.Errorf("40 字节截断异常: len=%d valid=%v got=%q", len(got), utf8.ValidString(got), got)
	}
}

// TestExportDisposition 双段文件名组装：ASCII 回退段恒在（id 后 8 位非
// 文件名字符压下划线），中文标题走 RFC5987 filename*；全符号标题只有回退段。
func TestExportDisposition(t *testing.T) {
	t.Parallel()
	d := exportDisposition("sess_export_e2f8", "大 上下文/会话")
	if !strings.HasPrefix(d, `attachment; filename="session-ort_e2f8.md"`) {
		t.Errorf("ASCII 段异常: %q", d)
	}
	if !strings.Contains(d, `filename*=UTF-8''`+url.PathEscape("大-上下文会话")+".md") {
		t.Errorf("RFC5987 段异常: %q", d)
	}
	if d2 := exportDisposition("sess_export_e2f8", "???"); strings.Contains(d2, "filename*") {
		t.Errorf("全符号标题不应有 filename* 段: %q", d2)
	}
}
