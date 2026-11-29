// tools_test.go：五件套工具集测试——沙箱白名单（含 ../ 逃逸与 Windows
// 大小写变体）、敏感文件黑名单、edit_file 锚点唯一性、bash guard 集成
// （deny/ask/内置规则/留痕/连续 deny 熔断与清零/规则加载 fail-closed/
// 超时/输出尾部截断）、glob 截断。零真实环境：t.TempDir() 假目录+假
// guard-rules.json fixture（手法同 internal/guard rulesfile_test.go）。
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 假规则 fixture：版本 1 合法骨架；deny/ask 用户规则按工具面整串正则。
const (
	fixtureRulesAllow = `{"version":1}`
	fixtureRulesDeny  = `{"version":1,"user_rules":[{"id":"U-001","kind":"deny","tool":"bash","pattern":"deny-marker","reason":"测试 deny 用户规则","enabled":true,"source":"manual","created":""}]}`
	fixtureRulesAsk   = `{"version":1,"user_rules":[{"id":"U-002","kind":"ask","tool":"bash","pattern":"ask-marker","reason":"测试 ask 用户规则","enabled":true,"source":"manual","created":""}]}`
)

// writeRulesFixture 在假数据根落一份可加载的 guard-rules.json。
func writeRulesFixture(t *testing.T, dataDir, rules string) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "guard-rules.json"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testToolConfig 零真实环境构造：WorkDir/ProjectRoot=假工作目录，
// DataDir=假数据根（调用方决定是否落 fixture），TempDirs=假临时区。
func testToolConfig(t *testing.T, work, dataDir string) ToolConfig {
	t.Helper()
	return ToolConfig{
		WorkDir:     work,
		AllowWrite:  []string{work},
		ProjectRoot: work,
		DataDir:     dataDir,
		TempDirs:    []string{t.TempDir()},
	}
}

// runTool 以 map 入参跑一次工具（marshal 成 json.RawMessage）。
func runTool(t *testing.T, tl Tool, in any) ToolResult {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("测试入参序列化失败: %v", err)
	}
	return tl.Run(context.Background(), b)
}

func toolByName(t *testing.T, tools []Tool, name string) Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("工具 %s 不在集合中", name)
	return nil
}

// lastHit 读 guard-hits.jsonl 末行并解析为 map。
func lastHit(t *testing.T, dataDir string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataDir, "guard-hits.jsonl"))
	if err != nil {
		t.Fatalf("读 guard-hits.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[len(lines)-1]) == "" {
		t.Fatal("guard-hits.jsonl 为空：deny 应留痕")
	}
	var h map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &h); err != nil {
		t.Fatalf("留痕行非法 JSON: %v", err)
	}
	return h
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNewToolsFivePieceShape(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow)
	tools, bash := NewTools(testToolConfig(t, work, data))
	if bash == nil {
		t.Fatal("NewTools 须返回 BashTool 指针供熔断查询")
	}
	if bash.Aborted() {
		t.Fatal("初始态不应熔断")
	}
	want := []string{"read_file", "write_file", "edit_file", "bash", "glob"}
	if len(tools) != len(want) {
		t.Fatalf("五件套数量 %d != %d", len(tools), len(want))
	}
	for i, name := range want {
		if tools[i].Name() != name {
			t.Fatalf("工具[%d] 名 %s != %s", i, tools[i].Name(), name)
		}
		sv := tools[i].Schema()
		if sv["type"] != "object" {
			t.Fatalf("%s schema.type 应为 object，得 %v", name, sv["type"])
		}
		props, ok := sv["properties"].(map[string]any)
		if !ok || len(props) == 0 {
			t.Fatalf("%s schema.properties 缺失或为空", name)
		}
		req, ok := sv["required"].([]string)
		if !ok || len(req) == 0 {
			t.Fatalf("%s schema.required 缺失或为空", name)
		}
		for _, k := range req {
			if _, ok := props[k]; !ok {
				t.Fatalf("%s required 字段 %s 不在 properties 中", name, k)
			}
		}
	}
}

func TestReadFileBasicAndRelative(t *testing.T) {
	work := t.TempDir()
	mustWriteFile(t, filepath.Join(work, "a.txt"), "hello 中文")
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	rf := toolByName(t, tools, "read_file")

	r := runTool(t, rf, map[string]string{"path": "a.txt"}) // 相对路径以 WorkDir 为基
	if r.IsError || r.Content != "hello 中文" {
		t.Fatalf("相对路径读: %+v", r)
	}
	r = runTool(t, rf, map[string]string{"path": filepath.Join(work, "a.txt")})
	if r.IsError || r.Content != "hello 中文" {
		t.Fatalf("绝对路径读: %+v", r)
	}
	r = runTool(t, rf, map[string]string{"path": filepath.Join(work, "missing.txt")})
	if !r.IsError {
		t.Fatalf("缺失文件应 error: %+v", r)
	}
	r = runTool(t, rf, map[string]string{"path": ""})
	if !r.IsError {
		t.Fatalf("空 path 应 error: %+v", r)
	}
	r = rf.Run(context.Background(), json.RawMessage(`{bad json`))
	if !r.IsError || !strings.Contains(r.Content, "解析失败") {
		t.Fatalf("坏入参应 error: %+v", r)
	}
}

func TestReadFileSensitiveBlacklist(t *testing.T) {
	work := t.TempDir()
	safe := filepath.Join(work, "safe")
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	rf := toolByName(t, tools, "read_file")

	for _, name := range []string{
		"api_key.txt", "apikey.txt", "api-key.txt", ".env", "prod.env",
		"secret.txt", "my-credential.json", "token.pem", "TOKEN.JSON", "Api_Key.dat",
	} {
		mustWriteFile(t, filepath.Join(safe, name), "pretend-secret-value")
		r := runTool(t, rf, map[string]string{"path": filepath.Join(safe, name)})
		if !r.IsError || !strings.Contains(r.Content, "敏感文件禁读") {
			t.Fatalf("%s 应禁读: %+v", name, r)
		}
	}
	// 路径段含 secret 目录（基名本身不敏感）。
	mustWriteFile(t, filepath.Join(work, "secret", "notes.md"), "x")
	if r := runTool(t, rf, map[string]string{"path": filepath.Join(work, "secret", "notes.md")}); !r.IsError {
		t.Fatalf("secret 目录应禁读: %+v", r)
	}
	// 良性文件不受黑名单影响。
	mustWriteFile(t, filepath.Join(safe, "readme.md"), "ok")
	if r := runTool(t, rf, map[string]string{"path": filepath.Join(safe, "readme.md")}); r.IsError || r.Content != "ok" {
		t.Fatalf("良性文件应可读: %+v", r)
	}
}

func TestReadFileTruncateAndUTF8Tolerance(t *testing.T) {
	work := t.TempDir()
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	rf := toolByName(t, tools, "read_file")

	big := filepath.Join(work, "big.txt")
	mustWriteFile(t, big, strings.Repeat("A", 300*1024))
	r := runTool(t, rf, map[string]string{"path": big})
	if r.IsError {
		t.Fatalf("大文件读不应 error: %+v", r)
	}
	if !strings.Contains(r.Content, "截断") {
		t.Fatalf("超限应注明截断: %q…", r.Content[:80])
	}
	if len(r.Content) > maxReadBytes+200 {
		t.Fatalf("截断后长度 %d 超上限+注脚", len(r.Content))
	}
	if !strings.HasPrefix(r.Content, strings.Repeat("A", 100)) {
		t.Fatal("截断应保留头部")
	}

	inv := filepath.Join(work, "inv.bin")
	mustWriteFile(t, inv, "") // 占位再写字节
	if err := os.WriteFile(inv, append([]byte{0xff, 0xfe}, []byte("中文ok")...), 0o644); err != nil {
		t.Fatal(err)
	}
	r = runTool(t, rf, map[string]string{"path": inv})
	if r.IsError || !strings.Contains(r.Content, "中文ok") || !strings.Contains(r.Content, utf8Replacement) {
		t.Fatalf("非法 UTF-8 应容错替换: %+v", r)
	}
}

func TestWriteFileSandbox(t *testing.T) {
	work, repo, outside := t.TempDir(), t.TempDir(), t.TempDir()
	cfg := testToolConfig(t, work, t.TempDir())
	cfg.AllowWrite = []string{work, repo}
	tools, _ := NewTools(cfg)
	wf := toolByName(t, tools, "write_file")

	// 白名单内：嵌套目录自动创建+内容落盘。
	r := runTool(t, wf, map[string]string{"path": filepath.Join(work, "n1", "n2", "f.txt"), "content": "CONTENT-1"})
	if r.IsError {
		t.Fatalf("白名单内写应成功: %+v", r)
	}
	got, err := os.ReadFile(filepath.Join(work, "n1", "n2", "f.txt"))
	if err != nil || string(got) != "CONTENT-1" {
		t.Fatalf("落盘内容不符: %q err=%v", got, err)
	}
	// 相对路径（WorkDir 是沙箱成员）。
	r = runTool(t, wf, map[string]string{"path": "rel.txt", "content": "REL"})
	if r.IsError {
		t.Fatalf("相对路径写应成功: %+v", r)
	}
	// 白名单外：error 且注明允许范围。
	r = runTool(t, wf, map[string]string{"path": filepath.Join(outside, "y.txt"), "content": "x"})
	if !r.IsError || !strings.Contains(r.Content, "白名单") || !strings.Contains(r.Content, work) {
		t.Fatalf("白名单外写应 error 并注明范围: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(outside, "y.txt")); !os.IsNotExist(err) {
		t.Fatal("白名单外不应产生文件")
	}
}

func TestWriteFileEscapeAndCase(t *testing.T) {
	work := t.TempDir()
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	wf := toolByName(t, tools, "write_file")

	// ../ 逃逸（相对形态）。
	r := runTool(t, wf, map[string]string{"path": filepath.Join(work, "..", "escaped.txt"), "content": "x"})
	if !r.IsError {
		t.Fatal("绝对 ../ 逃逸应被沙箱拒绝")
	}
	r = runTool(t, wf, map[string]string{"path": "..\\escaped.txt", "content": "x"})
	if !r.IsError {
		t.Fatal("相对 ..\\ 逃逸应被沙箱拒绝")
	}
	if _, err := os.Stat(filepath.Join(work, "..", "escaped.txt")); !os.IsNotExist(err) {
		t.Fatal("逃逸路径不应产生文件")
	}
	// Windows FS 大小写不敏感：大小写变体须命中白名单（POSIX 收紧为精确
	// 比较，POSIX 上同名异 case 是真实不同路径=逃逸面，见 pathEqualFold）。
	if runtime.GOOS == "windows" {
		r = runTool(t, wf, map[string]string{"path": filepath.Join(strings.ToUpper(work), "case.txt"), "content": "CASE-OK"})
		if r.IsError {
			t.Fatalf("Windows 大小写变体应放行: %+v", r)
		}
		got, err := os.ReadFile(filepath.Join(work, "case.txt"))
		if err != nil || string(got) != "CASE-OK" {
			t.Fatalf("大小写变体落盘不符: %q err=%v", got, err)
		}
	}
}

// TestWriteEditSensitiveBlacklist 沙箱内敏感文件禁写（T9 终审 2：repo
// secret/ 目录在白名单根内，仅沙箱判定拦不住——write/edit 须追加黑名单
// 收口；edit 的检查在 ReadFile 之前，防敏感正文经错误通道回流模型）。
func TestWriteEditSensitiveBlacklist(t *testing.T) {
	work := t.TempDir()
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	wf, ef := toolByName(t, tools, "write_file"), toolByName(t, tools, "edit_file")

	keyFile := filepath.Join(work, "secret", "api_key.txt")
	mustWriteFile(t, keyFile, "pretend-key-do-not-leak")
	// write 覆盖被拒。
	r := runTool(t, wf, map[string]string{"path": keyFile, "content": "OVERWRITTEN"})
	if !r.IsError || !strings.Contains(r.Content, "敏感文件禁写") {
		t.Fatalf("敏感文件写应 error: %+v", r)
	}
	// edit 被拒且错误文本不含原内容（禁读先于编辑）。
	r = runTool(t, ef, map[string]string{"path": keyFile, "old_string": "pretend", "new_string": "X"})
	if !r.IsError || !strings.Contains(r.Content, "敏感文件禁写") {
		t.Fatalf("敏感文件编辑应 error: %+v", r)
	}
	if strings.Contains(r.Content, "pretend-key-do-not-leak") {
		t.Fatal("错误文本不得回流敏感文件内容")
	}
	if got, _ := os.ReadFile(keyFile); string(got) != "pretend-key-do-not-leak" {
		t.Fatalf("敏感文件内容不得被改动: %q", got)
	}
	// 基名变体（大小写/.env）同拒且不产生文件。
	for _, name := range []string{"TOKEN.JSON", ".env"} {
		p := filepath.Join(work, name)
		if r := runTool(t, wf, map[string]string{"path": p, "content": "x"}); !r.IsError {
			t.Fatalf("%s 应禁写: %+v", name, r)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s 不应产生文件", name)
		}
	}
	// 良性文件不受影响（同沙箱写+编辑照常）。
	if r := runTool(t, wf, map[string]string{"path": filepath.Join(work, "plain.txt"), "content": "v1"}); r.IsError {
		t.Fatalf("良性文件写应成功: %+v", r)
	}
	if r := runTool(t, ef, map[string]string{"path": filepath.Join(work, "plain.txt"), "old_string": "v1", "new_string": "v2"}); r.IsError {
		t.Fatalf("良性文件编辑应成功: %+v", r)
	}
}

func TestEditFileAnchors(t *testing.T) {
	work, outside := t.TempDir(), t.TempDir()
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	ef := toolByName(t, tools, "edit_file")
	target := filepath.Join(work, "edit.txt")

	reset := func() { mustWriteFile(t, target, "aa bb aa cc") }

	// 多命中不 replace_all。
	reset()
	r := runTool(t, ef, map[string]any{"path": target, "old_string": "aa", "new_string": "XX"})
	if !r.IsError || !strings.Contains(r.Content, "2") || !strings.Contains(r.Content, "不唯一") {
		t.Fatalf("多命中应 error 列计数: %+v", r)
	}
	// 0 命中。
	reset()
	r = runTool(t, ef, map[string]any{"path": target, "old_string": "zzz", "new_string": "XX"})
	if !r.IsError || !strings.Contains(r.Content, "0") {
		t.Fatalf("0 命中应 error: %+v", r)
	}
	// 唯一锚点替换。
	reset()
	r = runTool(t, ef, map[string]any{"path": target, "old_string": "bb", "new_string": "XX"})
	if r.IsError {
		t.Fatalf("唯一锚点应成功: %+v", r)
	}
	if got, _ := os.ReadFile(target); string(got) != "aa XX aa cc" {
		t.Fatalf("替换结果不符: %q", got)
	}
	// replace_all 全替换。
	reset()
	r = runTool(t, ef, map[string]any{"path": target, "old_string": "aa", "new_string": "YY", "replace_all": true})
	if r.IsError || !strings.Contains(r.Content, "2 处") {
		t.Fatalf("replace_all 应全替换: %+v", r)
	}
	if got, _ := os.ReadFile(target); string(got) != "YY bb YY cc" {
		t.Fatalf("全替换结果不符: %q", got)
	}
	// 空锚点拒绝。
	r = runTool(t, ef, map[string]any{"path": target, "old_string": "", "new_string": "X"})
	if !r.IsError {
		t.Fatal("空 old_string 应拒绝")
	}
	// 沙箱外拒绝。
	r = runTool(t, ef, map[string]any{"path": filepath.Join(outside, "e.txt"), "old_string": "a", "new_string": "b"})
	if !r.IsError || !strings.Contains(r.Content, "白名单") {
		t.Fatalf("沙箱外编辑应 error: %+v", r)
	}
	// 文件不存在。
	r = runTool(t, ef, map[string]any{"path": filepath.Join(work, "nope.txt"), "old_string": "a", "new_string": "b"})
	if !r.IsError {
		t.Fatal("编辑缺失文件应 error")
	}
}

func TestBashAllowExecutes(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow)
	tools, _ := NewTools(testToolConfig(t, work, data))
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": "echo hello-zb-agent"})
	if r.IsError || !strings.Contains(r.Content, "hello-zb-agent") {
		t.Fatalf("放行命令应执行: %+v", r)
	}
}

func TestBashNonZeroExit(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow)
	tools, _ := NewTools(testToolConfig(t, work, data))
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": "exit 3"})
	if !r.IsError || !strings.Contains(r.Content, "退出码 3") {
		t.Fatalf("非零退出码应 error 并带码: %+v", r)
	}
}

func TestBashGuardDenyUserRule(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesDeny)
	tools, bash := NewTools(testToolConfig(t, work, data))
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": "echo deny-marker"})
	if !r.IsError || !strings.Contains(r.Content, "U-001") || !strings.Contains(r.Content, "guard 拒绝") {
		t.Fatalf("用户 deny 规则应拒绝执行: %+v", r)
	}
	if bash.Aborted() {
		t.Fatal("单次 deny 不应熔断")
	}
	// 留痕断言：规则/动作/命令/项目字段。
	h := lastHit(t, data)
	if h["rule"] != "U-001" || h["action"] != "deny" {
		t.Fatalf("留痕 rule/action 不符: %v", h)
	}
	if cmd, _ := h["cmd"].(string); !strings.Contains(cmd, "deny-marker") {
		t.Fatalf("留痕 cmd 应含命令: %v", h)
	}
	if h["project"] != work {
		t.Fatalf("留痕 project 应为项目根: %v", h)
	}
}

func TestBashGuardAskTreatedAsDeny(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAsk)
	tools, _ := NewTools(testToolConfig(t, work, data))
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": "echo ask-marker"})
	if !r.IsError || !strings.Contains(r.Content, "无人值守") {
		t.Fatalf("ask 应视同 deny 并注明无人值守: %+v", r)
	}
	h := lastHit(t, data)
	if h["rule"] != "U-002" || h["action"] != "ask" {
		t.Fatalf("留痕应如实记 ask: %v", h)
	}
}

func TestBashBuiltinSedDeny(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow) // 内置规则不依赖用户规则
	tools, _ := NewTools(testToolConfig(t, work, data))
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": `sed -i 's/a/b/' file.go`})
	if !r.IsError || !strings.Contains(r.Content, "guard 拒绝") {
		t.Fatalf("内置 R-sed 应拒绝: %+v", r)
	}
	if h := lastHit(t, data); h["rule"] != "R-sed" || h["action"] != "deny" {
		t.Fatalf("内置规则留痕不符: %v", h)
	}
}

// TestBashSensitivePathDenied 敏感路径扫描（T9 终审 1：guard 只拦写/删
// 路径，type/cat 等读命令引用 key 文件静默通过——key 全文随输出进模型
// 上下文）。命中视同 deny：不执行、R-sensitive-path 留痕、计入连续计数。
// 每变体独立工具实例（共享实例会因 denyStreak 累计在第 3 次熔断，遮蔽
// 变体矩阵的拦截文案断言）。
func TestBashSensitivePathDenied(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow) // guard 全放行——敏感层独立拦截
	mustWriteFile(t, filepath.Join(data, "ops", "secret.json"), `{"api_key":"pretend-key-zzz"}`)
	show := "cat"
	if runtime.GOOS == "windows" {
		show = "type"
	}

	secret := filepath.Join(data, "ops", "secret.json")
	// 变体矩阵：精确路径原样/正斜杠/大小写（走路径归一层）+ 敏感基名与
	// 相对形态（走文件名正则层）。
	variants := []string{
		show + " " + secret,
		show + " " + strings.ReplaceAll(secret, "\\", "/"),
		show + " " + strings.ToUpper(secret),
		show + " " + filepath.Join(work, "token.txt"),
		"cat .env",
	}
	for i, cmd := range variants {
		tools, bash := NewTools(testToolConfig(t, work, data))
		r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": cmd})
		if !r.IsError || !strings.Contains(r.Content, "命令引用敏感文件路径") || !strings.Contains(r.Content, sensitiveHitRule) {
			t.Fatalf("变体 %d 应被拒并注明规则: %q -> %+v", i, cmd, r)
		}
		if strings.Contains(r.Content, "pretend-key-zzz") {
			t.Fatalf("敏感命令不得执行（key 泄漏）: %q", cmd)
		}
		if bash.Aborted() {
			t.Fatalf("变体 %d 单次拦截不应熔断", i)
		}
	}
	// 留痕断言：rule/action/cmd 如实记录（用首变体，cmd 含 secret.json）。
	tools, _ := NewTools(testToolConfig(t, work, data))
	runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": variants[0]})
	h := lastHit(t, data)
	if h["rule"] != sensitiveHitRule || h["action"] != "deny" {
		t.Fatalf("留痕 rule/action 不符: %v", h)
	}
	if cmd, _ := h["cmd"].(string); !strings.Contains(cmd, "secret.json") {
		t.Fatalf("留痕 cmd 应含命令: %v", h)
	}
	// 良性命令（含普通文件路径）不受影响：照常执行且输出可见。
	plain := filepath.Join(work, "plain.txt")
	mustWriteFile(t, plain, "plain-marker-42")
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": show + " " + plain})
	if r.IsError || !strings.Contains(r.Content, "plain-marker-42") {
		t.Fatalf("含普通文件路径的合法命令应执行: %+v", r)
	}
	// 敏感拦截计入连续 deny：3 次熔断（与 guard deny 共用任务级语义）。
	tools2, bash2 := NewTools(testToolConfig(t, work, data))
	bt2 := toolByName(t, tools2, "bash")
	for i := 1; i <= 3; i++ {
		r := runTool(t, bt2, map[string]string{"command": "cat .env"})
		if !r.IsError {
			t.Fatalf("第 %d 次敏感拦截应 error", i)
		}
	}
	if !bash2.Aborted() {
		t.Fatal("连续 3 次敏感拦截应熔断")
	}
}

func TestBashDenyStreakAbortAndReset(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesDeny)
	deny := func(tl Tool) ToolResult {
		return runTool(t, tl, map[string]string{"command": "echo deny-marker"})
	}

	// 连续 3 deny → 熔断；第 4 次任何命令直接被熔断拦截。
	tools, bash := NewTools(testToolConfig(t, work, data))
	bt := toolByName(t, tools, "bash")
	for i := 1; i <= 2; i++ {
		if r := deny(bt); !r.IsError {
			t.Fatalf("第 %d 次 deny 应 error", i)
		}
		if bash.Aborted() {
			t.Fatalf("第 %d 次 deny 不应熔断", i)
		}
	}
	r3 := deny(bt)
	if !r3.IsError || !strings.Contains(r3.Content, "熔断") {
		t.Fatalf("第 3 次 deny 应注明熔断: %+v", r3)
	}
	if !bash.Aborted() {
		t.Fatal("连续 3 deny 后应熔断")
	}
	r4 := runTool(t, bt, map[string]string{"command": "echo benign"})
	if !r4.IsError || !strings.Contains(r4.Content, "熔断") {
		t.Fatalf("熔断后良性命令也应被拒: %+v", r4)
	}

	// allow 与普通错误清零计数：deny→allow→deny→error→deny→deny 不熔断。
	tools2, bash2 := NewTools(testToolConfig(t, work, data))
	bt2 := toolByName(t, tools2, "bash")
	if r := deny(bt2); !r.IsError {
		t.Fatal("deny 应 error")
	}
	if r := runTool(t, bt2, map[string]string{"command": "echo ok-allow"}); r.IsError {
		t.Fatalf("放行命令应执行: %+v", r)
	}
	if r := deny(bt2); !r.IsError {
		t.Fatal("deny 应 error")
	}
	if r := runTool(t, bt2, map[string]string{"command": "exit 3"}); !r.IsError {
		t.Fatal("非零退出码应 error")
	}
	if r := deny(bt2); !r.IsError {
		t.Fatal("deny 应 error")
	}
	if r := deny(bt2); !r.IsError {
		t.Fatal("deny 应 error")
	}
	if bash2.Aborted() {
		t.Fatal("计数被 allow/普通错误清零，累计 2 次不应熔断")
	}
}

func TestBashRulesLoadFailClosed(t *testing.T) {
	work := t.TempDir()
	data := t.TempDir() // 无 guard-rules.json：加载失败须 fail-closed
	tools, bash := NewTools(testToolConfig(t, work, data))
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": "echo anything"})
	if !r.IsError || !strings.Contains(r.Content, "fail-closed") {
		t.Fatalf("规则加载失败应拒绝一切 bash 并说明: %+v", r)
	}
	if bash.Aborted() {
		t.Fatal("加载失败不是 deny 熔断路径，不应置熔断位")
	}
}

func TestBashTimeoutKills(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow)
	cfg := testToolConfig(t, work, data)
	cfg.BashTimeout = 150 * time.Millisecond
	tools, _ := NewTools(cfg)
	sleepCmd := "sleep 2"
	if runtime.GOOS == "windows" {
		sleepCmd = "ping -n 2 127.0.0.1" // ~1s，远超 150ms 上限
	}
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": sleepCmd})
	if !r.IsError || !strings.Contains(r.Content, "超时") {
		t.Fatalf("超时应杀进程并 error: %+v", r)
	}
}

func TestBashOutputTailTruncated(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	writeRulesFixture(t, data, fixtureRulesAllow)
	tools, _ := NewTools(testToolConfig(t, work, data))
	bigCmd := `for i in $(seq 1 3000); do echo 0123456789abcdefgh; done`
	if runtime.GOOS == "windows" {
		bigCmd = `for /l %i in (1,1,3000) do @echo 0123456789abcdefgh`
	}
	r := runTool(t, toolByName(t, tools, "bash"), map[string]string{"command": bigCmd})
	if r.IsError {
		t.Fatalf("超长输出命令本身应成功: %+v", r)
	}
	if !strings.HasPrefix(r.Content, "[输出超长") {
		t.Fatalf("超长输出应带截断注明前缀: %q…", r.Content[:60])
	}
	if len(r.Content) > maxBashOutBytes+100 {
		t.Fatalf("输出应截至尾部 16KB，得 %d 字节", len(r.Content))
	}
	if !strings.HasSuffix(strings.TrimSpace(r.Content), "0123456789abcdefgh") {
		t.Fatal("截断应保留尾部内容")
	}
}

func TestGlobTool(t *testing.T) {
	work := t.TempDir()
	mustWriteFile(t, filepath.Join(work, "sub", "a.go"), "x")
	mustWriteFile(t, filepath.Join(work, "sub", "b.go"), "x")
	mustWriteFile(t, filepath.Join(work, "sub", "c.md"), "x")
	mustWriteFile(t, filepath.Join(work, "top.txt"), "x")
	tools, _ := NewTools(testToolConfig(t, work, t.TempDir()))
	gl := toolByName(t, tools, "glob")

	r := runTool(t, gl, map[string]string{"pattern": "sub/*.go"})
	if r.IsError || strings.Count(r.Content, "\n") != 1 ||
		!strings.Contains(r.Content, "a.go") || !strings.Contains(r.Content, "b.go") || strings.Contains(r.Content, "c.md") {
		t.Fatalf("sub/*.go 应恰中两个 go 文件: %+v", r)
	}
	r = runTool(t, gl, map[string]string{"pattern": "*.txt"})
	if r.IsError || !strings.Contains(r.Content, "top.txt") {
		t.Fatalf("*.txt 应命中: %+v", r)
	}
	r = runTool(t, gl, map[string]string{"pattern": "*.zzz"})
	if r.IsError || r.Content != "（无匹配文件）" {
		t.Fatalf("无匹配应非 error 提示: %+v", r)
	}

	// 205 条 → 截前 200+注明。
	big := filepath.Join(work, "big")
	for i := 0; i < 205; i++ {
		mustWriteFile(t, filepath.Join(big, fmt.Sprintf("f%03d.txt", i)), "x")
	}
	r = runTool(t, gl, map[string]string{"pattern": "big/*.txt"})
	if r.IsError {
		t.Fatalf("超量 glob 不应 error: %+v", r)
	}
	lines := strings.Split(strings.TrimRight(r.Content, "\n"), "\n")
	if len(lines) != maxGlobResults+1 {
		t.Fatalf("应 200 条+1 行注明，得 %d 行", len(lines))
	}
	if !strings.Contains(lines[len(lines)-1], "205") || !strings.Contains(lines[len(lines)-1], "截断") {
		t.Fatalf("末行应注明总数与截断: %q", lines[len(lines)-1])
	}
}
