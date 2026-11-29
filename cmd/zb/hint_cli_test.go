// hint 子命令 IO 壳测试（A8）：构造 stdin JSON 走 hintRun（不 exec 进程），
// 断言恒 exit 0（纯注入不阻断）/命中 stdout 单行严格 {"additionalContext":...}/
// 无命中与异常路径静默空 stdout/留痕 action=hint；tool_response 三态兼容
// （string/content 数组/stdout 对象）。假根隔离（同 guardTestEnv 口径）。
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/guard"
)

// hintFixture 在假数据根放一条签名 hint + 一条停用 hint。
func hintFixture(t *testing.T) string {
	t.Helper()
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	rf := guard.RulesFile{
		Version: 1,
		Hints: []guard.Hint{
			{ID: "H-001", Signature: "no such column", Context: "SQL 别名限定。zb query --kind lesson --q \"no such column\"", Enabled: true},
			{ID: "H-002", Signature: "never", Context: "停用条目", Enabled: false},
		},
	}
	if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
		t.Fatal(err)
	}
	return data
}

// hintRunOutput 断言 stdout 恰为单行 {"additionalContext":"<want>"}（严格
// schema：多余键/多行都会被 ZCode 拒——A8 查证结论 2）。
func hintRunOutput(t *testing.T, stdout *bytes.Buffer, want string) {
	t.Helper()
	s := strings.TrimRight(stdout.String(), "\n")
	if stdout.String() != s+"\n" && stdout.Len() > 0 {
		t.Fatalf("stdout 必须单行收尾，得 %q", stdout.String())
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(s), &got); err != nil {
		t.Fatalf("stdout 非法 JSON：%v（%q）", err, s)
	}
	if len(got) != 1 || got["additionalContext"] != want {
		t.Fatalf("stdout 应恰为 {additionalContext:%q}，得 %v", want, got)
	}
}

func TestHintRunHitStringResponse(t *testing.T) {
	data := hintFixture(t)
	var out, errBuf bytes.Buffer
	code := hintRun([]string{"--data", data},
		strings.NewReader(`{"tool_name":"Bash","tool_response":"sql: no such column: e.name","cwd":"F:/proj"}`),
		&out)
	if code != 0 {
		t.Fatalf("hint 恒 exit 0，得 %d", code)
	}
	hintRunOutput(t, &out, "SQL 别名限定。zb query --kind lesson --q \"no such column\"")
	if errBuf.Len() != 0 {
		t.Fatalf("命中路径 stderr 应空，得 %q", errBuf.String())
	}
	// 留痕：action=hint、rule=H-001、cmd 含匹配文本、project=cwd。
	rec := hitLine(t, data, 1)
	if rec["action"] != "hint" || rec["rule"] != "H-001" {
		t.Fatalf("留痕字段不符: %v", rec)
	}
	if !strings.Contains(rec["cmd"].(string), "no such column") {
		t.Fatalf("留痕 cmd 应含匹配文本: %v", rec["cmd"])
	}
	if rec["project"] != "F:/proj" {
		t.Fatalf("留痕 project 应取 cwd: %v", rec["project"])
	}
}

// TestHintRunResponseShapes：tool_response 三态兼容（content 数组/stdout
// 对象）均命中同一 hint。
func TestHintRunResponseShapes(t *testing.T) {
	for name, payload := range map[string]string{
		"content 数组": `{"tool_name":"Bash","tool_response":[{"type":"text","text":"Error: no such column"},{"type":"image","data":"x"}]}`,
		"stdout 对象":  `{"tool_name":"Bash","tool_response":{"stdout":"","stderr":"Fatal: no such column: b","exit_code":1}}`,
	} {
		var out bytes.Buffer
		if code := hintRun([]string{"--data", hintFixture(t)}, strings.NewReader(payload), &out); code != 0 {
			t.Fatalf("%s: exit %d", name, code)
		}
		if !strings.Contains(out.String(), "additionalContext") {
			t.Fatalf("%s: 应命中注入，得 %q", name, out.String())
		}
	}
}

// TestHintRunSilent：无命中/停用条目/畸形 stdin/无 --data/规则文件缺失——
// 全部静默 exit 0 空 stdout（fail-open，A8 契约 3）。
func TestHintRunSilent(t *testing.T) {
	data := hintFixture(t)
	cases := map[string]struct {
		args   []string
		stdin  string
		settle func(t *testing.T)
	}{
		"无命中":             {[]string{"--data", data}, `{"tool_name":"Bash","tool_response":"all good"}`, nil},
		"停用条目":            {[]string{"--data", data}, `{"tool_name":"Bash","tool_response":"never fires"}`, nil},
		"畸形 stdin":        {[]string{"--data", data}, `{broken`, nil},
		"无 tool_response": {[]string{"--data", data}, `{"tool_name":"Bash"}`, nil},
		"缺 --data":        {nil, `{"tool_response":"no such column"}`, nil},
		"规则文件缺失":          {[]string{"--data", filepath.ToSlash(filepath.Join(t.TempDir(), "db2"))}, `{"tool_response":"no such column"}`, nil},
	}
	for name, c := range cases {
		var out bytes.Buffer
		if code := hintRun(c.args, strings.NewReader(c.stdin), &out); code != 0 {
			t.Fatalf("%s: 应静默 exit 0，得 %d（stdout=%q）", name, code, out.String())
		}
		if out.Len() != 0 {
			t.Fatalf("%s: 应空 stdout，得 %q", name, out.String())
		}
	}
}

// TestHintWindowTruncation：超 8KB 输出只匹配前 8KB（签名在窗口外不命中）。
func TestHintWindowTruncation(t *testing.T) {
	data := hintFixture(t)
	pad := strings.Repeat("x", hintWindowBytes)
	var out bytes.Buffer
	// 签名恰在窗口外（8KB 之后）——不命中。
	if code := hintRun([]string{"--data", data},
		strings.NewReader(`{"tool_response":"`+pad+` no such column"}`), &out); code != 0 || out.Len() != 0 {
		t.Fatalf("窗口外签名应不命中: code=%d out=%q", code, out.String())
	}
	// 窗口内（前缀）命中。
	out.Reset()
	if code := hintRun([]string{"--data", data},
		strings.NewReader(`{"tool_response":"no such column `+pad+`"}`), &out); code != 0 || out.Len() == 0 {
		t.Fatalf("窗口内签名应命中: code=%d", code)
	}
}

// cmdHintFixture 在假数据根放一条命令面 hint（On=command，签名与 H-006 同
// 款）——命令面 IO 壳测试专用。
func cmdHintFixture(t *testing.T) string {
	t.Helper()
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	rf := guard.RulesFile{
		Version: 1,
		Hints: []guard.Hint{
			{ID: "H-006", Signature: `(?i)\bdocker(\s+container)?\s+(run|start)\b`,
				Context: "Docker/VM 用完即关（硬纪律）：容器 stop+rm、compose down、VM 关机。",
				Enabled: true, On: guard.HintOnCommand},
		},
	}
	if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
		t.Fatal(err)
	}
	return data
}

// TestHintRunCommandFaceHit：stdin 带 tool_input.command 且命中命令面签名
// → 注入 additionalContext；留痕行含 H-006 与命令文本（命中面溯源）。
func TestHintRunCommandFaceHit(t *testing.T) {
	data := cmdHintFixture(t)
	var out bytes.Buffer
	code := hintRun([]string{"--data", data},
		strings.NewReader(`{"tool_name":"Bash","tool_response":"a1b2c3d4e5f6","tool_input":{"command":"docker run -d nginx --name probe"},"cwd":"F:/proj"}`),
		&out)
	if code != 0 {
		t.Fatalf("hint 恒 exit 0，得 %d", code)
	}
	hintRunOutput(t, &out, "Docker/VM 用完即关（硬纪律）：容器 stop+rm、compose down、VM 关机。")
	rec := hitLine(t, data, 1)
	if rec["action"] != "hint" || rec["rule"] != "H-006" {
		t.Fatalf("留痕字段不符: %v", rec)
	}
	if cmd, _ := rec["cmd"].(string); !strings.Contains(cmd, "docker run -d nginx") {
		t.Fatalf("留痕 cmd 应含命中命令文本: %v", rec["cmd"])
	}
}

// TestHintRunCommandFaceIsolation：命令面规则对面隔离——response 含签名
// 文本不触发（docker run 的响应只是容器 hash 的反面：hash 无从鉴别，签名
// 只认 command 面）；stdin 无 tool_input（ZCode 不发的安全形态）恒不注入。
func TestHintRunCommandFaceIsolation(t *testing.T) {
	data := cmdHintFixture(t)
	cases := map[string]string{
		"response 含签名不触发":      `{"tool_name":"Bash","tool_response":"docker run usage printed here","tool_input":{"command":"cat help.txt"}}`,
		"无 tool_input 不注入":     `{"tool_name":"Bash","tool_response":"container hash a1b2c3"}`,
		"tool_input 无 command": `{"tool_name":"Bash","tool_response":"ok","tool_input":{"file_path":"a.txt","content":"docker run"}}`,
		"查询类命令不注入":             `{"tool_name":"Bash","tool_response":"CONTAINER ID ...","tool_input":{"command":"docker ps -a"}}`,
	}
	for name, stdin := range cases {
		var out bytes.Buffer
		if code := hintRun([]string{"--data", data}, strings.NewReader(stdin), &out); code != 0 || out.Len() != 0 {
			t.Fatalf("%s: 应静默不注入，得 code=%d out=%q", name, code, out.String())
		}
	}
}

// webHintFixture 在假数据根写入完整种子清单（SeedHints() 动态取，与
// install 首建骨架同口径——签名/文案漂移由种子测试自守，本处只测门控
// 语义）——工具门控 IO 壳测试专用。
func webHintFixture(t *testing.T) string {
	t.Helper()
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	rf := guard.RulesFile{Version: 1, Hints: guard.SeedHints()}
	if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
		t.Fatal(err)
	}
	return data
}

// seedContextOf 从种子清单取指定 ID 的 Context（命中文案断言不硬编码，
// 随种子演化自动同步）。
func seedContextOf(t *testing.T, id string) string {
	t.Helper()
	for _, h := range guard.SeedHints() {
		if h.ID == id {
			return h.Context
		}
	}
	t.Fatalf("种子清单应含 %s", id)
	return ""
}

// TestHintRunToolGate：H-010 工具名门控 + P0 响应面种子设门实证——
// ①WebFetch 超时 response → 命中注入（留痕 rule=H-010）；②同 response+
// tool_name=run_script → 静默（同款超时文本在 Bash/MCP 工具面不触发网络
// 提示）；③WebSearch 并发超限 → 命中（竖线多值集合第二名放行）；④正常
// 网页正文（成功 response）→ 静默（防每抓一页恒税）；⑤WebSearch 搜索
// 摘要含 "no such column"（H-001 响应面签名）→ 静默（P0：六条响应面种子
// Tool=Bash|Write|Edit|ApplyPatch 设门，不再对网页正文/搜索摘要跑签名）；
// ⑥Bash 面同文本 → H-001 照常命中（设门不哑火回归面）。
func TestHintRunToolGate(t *testing.T) {
	data := webHintFixture(t)

	// ①门内工具命中注入。
	var out bytes.Buffer
	code := hintRun([]string{"--data", data},
		strings.NewReader(`{"tool_name":"WebFetch","tool_response":"Tool execution timed out after 30000ms","cwd":"F:/proj"}`),
		&out)
	if code != 0 {
		t.Fatalf("hint 恒 exit 0，得 %d", code)
	}
	hintRunOutput(t, &out, seedContextOf(t, "H-010"))
	rec := hitLine(t, data, 1)
	if rec["action"] != "hint" || rec["rule"] != "H-010" {
		t.Fatalf("留痕字段不符: %v", rec)
	}

	// ②③④⑤：工具名隔离 / 第二工具名放行 / 成功正文静默 / 响应面种子设门。
	cases := map[string]struct {
		stdin string
		hit   bool
	}{
		"同款超时 response 在 run_script 面不注入": {
			`{"tool_name":"run_script","tool_response":"Tool execution timed out after 60000ms"}`, false},
		"同款失败文本在 Bash 面不注入(H-010 门控)": {
			`{"tool_name":"Bash","tool_response":"Tool execution timed out after 60000ms"}`, false},
		"WebSearch 并发超限命中": {
			`{"tool_name":"WebSearch","tool_response":"APIError: user concurrency limit exceeded"}`, true},
		"正常网页正文不注入": {
			`{"tool_name":"WebFetch","tool_response":"Welcome to the documentation — a guide to fetching pages efficiently."}`, false},
		"WebSearch 摘要含 H-001 签名不注入(P0 设门)": {
			`{"tool_name":"WebSearch","tool_response":"Search results for \"no such column sqlite\" — 10 pages of guides"}`, false},
	}
	for name, c := range cases {
		var out2 bytes.Buffer
		if code := hintRun([]string{"--data", data}, strings.NewReader(c.stdin), &out2); code != 0 {
			t.Fatalf("%s: exit %d", name, code)
		}
		if c.hit && out2.Len() == 0 {
			t.Fatalf("%s: 应命中注入，得空 stdout", name)
		}
		if !c.hit && out2.Len() != 0 {
			t.Fatalf("%s: 应静默不注入，得 %q", name, out2.String())
		}
	}

	// ⑥Bash 面 H-001 照常命中（设门不哑火回归面：门内工具名放行）。
	var out3 bytes.Buffer
	if code := hintRun([]string{"--data", data},
		strings.NewReader(`{"tool_name":"Bash","tool_response":"sql: no such column: e.name"}`), &out3); code != 0 {
		t.Fatalf("Bash 面 H-001 应正常处理: exit %d", code)
	}
	hintRunOutput(t, &out3, seedContextOf(t, "H-001"))
}
