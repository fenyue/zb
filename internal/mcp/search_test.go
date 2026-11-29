// grep/glob 工具测试：参数校验、上限钳制、截断、退出码语义、rg 缺失、真实冒烟。
// 依赖真实 rg 的用例在 rg 不可用时 t.Skip 并说明原因（不假绿）。
package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func jsonUnmarshalLines(line string, v any) error { return json.Unmarshal([]byte(line), v) }

// jsonStr 生成 JSON 字符串字面量（路径/正则含反斜杠与引号时的安全嵌入）。
func jsonStr(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// realRG 返回可用 rg 路径；不可用时让用例 Skip（并清掉可能指向无效路径的
// ZB_RG，保证 findRG 真走通）。
func realRG(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("测试环境 PATH 上找不到 ripgrep，无法做真实调用验证（未执行≠通过）")
	}
	t.Setenv("ZB_RG", p)
	return p
}

// callSearch 经完整 JSON-RPC 通道调用工具，返回 (content 文本, isError)。
func callSearch(t *testing.T, name, argsJSON string) (string, bool) {
	t.Helper()
	sv := New(nil, "t")
	lines := runFeedWith(t, sv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+argsJSON+`}}`+"\n")
	if len(lines) != 1 {
		t.Fatalf("响应行数=%d", len(lines))
	}
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := jsonUnmarshalLines(lines[0], &resp); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, lines[0])
	}
	if len(resp.Result.Content) == 0 {
		t.Fatalf("响应无 content: %s", lines[0])
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestGrepParamValidation(t *testing.T) {
	realRG(t)
	for _, c := range []struct{ name, args, want string }{
		{"grep", `{}`, "pattern 必填"},
		{"grep", `{"pattern":"   "}`, "pattern 必填"},
		{"glob", `{}`, "pattern 必填"},
		{"grep", `{"pattern":"x","mode":"bogus"}`, "mode 仅支持"},
	} {
		text, isErr := callSearch(t, c.name, c.args)
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%s(%s) = (%q, isError=%v)，期望 isError 且含 %q", c.name, c.args, text, isErr, c.want)
		}
	}
	// 参数校验先于 rg 查找：即便 ZB_RG 无效也是参数错误（不启动进程）。
	t.Setenv("ZB_RG", filepath.Join(t.TempDir(), "nope-rg"))
	if _, isErr := callSearch(t, "grep", `{}`); !isErr {
		t.Error("缺 pattern 应 isError")
	}
}

func TestGrepGlobLimitClamp(t *testing.T) {
	cases := []struct{ got, want int }{
		{clampMax(0, rgDefaultGrep, rgMaxGrep), rgDefaultGrep},
		{clampMax(-5, rgDefaultGrep, rgMaxGrep), rgDefaultGrep},
		{clampMax(50, rgDefaultGrep, rgMaxGrep), 50},
		{clampMax(999999, rgDefaultGrep, rgMaxGrep), rgMaxGrep},
		{clampMax(0, rgDefaultGlob, rgMaxGlob), rgDefaultGlob},
		{clampMax(999999, rgDefaultGlob, rgMaxGlob), rgMaxGlob},
		{clampMax(5000, rgDefaultGlob, rgMaxGlob), rgMaxGlob},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("clampMax=%d，期望 %d", c.got, c.want)
		}
	}
}

func TestGrepRGMissing(t *testing.T) {
	t.Setenv("ZB_RG", filepath.Join(t.TempDir(), "not-exist", "rg"))
	for _, name := range []string{"grep", "glob"} {
		text, isErr := callSearch(t, name, `{"pattern":"x"}`)
		if !isErr {
			t.Errorf("%s: rg 缺失应 isError，实得 %q", name, text)
		}
		if !strings.Contains(text, "ZB_RG") {
			t.Errorf("%s: 错误应指明可用 ZB_RG 指定，实得 %q", name, text)
		}
	}
	// 目录也不算可执行文件。
	t.Setenv("ZB_RG", t.TempDir())
	if text, isErr := callSearch(t, "grep", `{"pattern":"x"}`); !isErr || strings.Contains(text, "无命中") {
		t.Errorf("ZB_RG=目录 应 isError 且禁伪装成无命中: %q", text)
	}
}

func TestGrepRGRunNoMatchExit1(t *testing.T) {
	rg := realRG(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runRG(context.Background(), rg, []string{"-n", "-e", "zzz_no_such_token_zzz", "--", dir}, 10)
	if res.Err != "" {
		t.Fatalf("无命中不应报错: %q", res.Err)
	}
	if len(res.Lines) != 0 || res.Truncated {
		t.Fatalf("无命中应零行且未截断: %+v", res)
	}
	text, isErr := callSearch(t, "grep", `{"pattern":"zzz_no_such_token_zzz","path":`+jsonStr(dir)+`}`)
	if isErr || strings.TrimSpace(text) != noMatchText {
		t.Fatalf("退出码 1 应返回「%s」(非错误)，实得 (%q, isError=%v)", noMatchText, text, isErr)
	}
	text, isErr = callSearch(t, "glob", `{"pattern":"*.nothing","path":`+jsonStr(dir)+`}`)
	if isErr || strings.TrimSpace(text) != noMatchText {
		t.Fatalf("glob 无命中应返回「%s」，实得 (%q, isError=%v)", noMatchText, text, isErr)
	}
}

func TestGrepRGRunTruncation(t *testing.T) {
	rg := realRG(t)
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 60; i++ {
		b.WriteString("needle line\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runRG(context.Background(), rg, []string{"-n", "-e", "needle", "--", dir}, 7)
	if res.Err != "" {
		t.Fatalf("截断不是错误: %q", res.Err)
	}
	if len(res.Lines) != 7 || !res.Truncated {
		t.Fatalf("应恰好 7 行且 truncated，实得 %d 行 truncated=%v", len(res.Lines), res.Truncated)
	}
	out := renderLines(res.Lines, res.Truncated)
	if !strings.Contains(out, "…已截断（仅显示前 7 条）") {
		t.Fatalf("缺截断标记: %q", out)
	}
	if n := strings.Count(out, "\n"); n != 8 { // 7 行 + 1 行标记
		t.Fatalf("输出应为 7 行+标记共 8 行，实得 %d", n)
	}

	// 工具层：max_results 超上限被钳到 1000；glob 超限同样截断。
	text, isErr := callSearch(t, "grep", `{"pattern":"needle","path":`+jsonStr(dir)+`,"max_results":3}`)
	if isErr || !strings.Contains(text, "已截断（仅显示前 3 条）") || strings.Count(text, "\n") != 4 {
		t.Fatalf("grep max_results=3 截断异常: (%q, %v)", text, isErr)
	}
	for i := 0; i < 25; i++ {
		if err := os.WriteFile(filepath.Join(dir, "f"+string(rune('a'+i))+".txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	text, isErr = callSearch(t, "glob", `{"pattern":"*.txt","path":`+jsonStr(dir)+`,"max_results":5}`)
	if isErr || !strings.Contains(text, "已截断（仅显示前 5 条）") {
		t.Fatalf("glob 截断异常: (%q, %v)", text, isErr)
	}
}

func TestGrepRGRunErrorExit2(t *testing.T) {
	rg := realRG(t)
	// 非法正则 → rg 退出码 2；必须报错，禁伪装成「无命中」。
	text, isErr := callSearch(t, "grep", `{"pattern":"a("}`)
	if !isErr || strings.Contains(text, noMatchText) {
		t.Fatalf("非法正则应 isError 且禁伪装成无命中: (%q, %v)", text, isErr)
	}
	// 路径不存在 → rg 退出码 2。
	text, isErr = callSearch(t, "grep", `{"pattern":"x","path":`+jsonStr(filepath.Join(t.TempDir(), "ghost"))+`}`)
	if !isErr || strings.Contains(text, noMatchText) {
		t.Fatalf("路径不存在应 isError: (%q, %v)", text, isErr)
	}
	res := runRG(context.Background(), rg, []string{"-e", "a(", "--", "."}, 10)
	if !strings.HasPrefix(res.Err, "rg 异常退出（码 2）") {
		t.Fatalf("错误文本应含退出码与 stderr 首行: %q", res.Err)
	}
}

// TestGrepGlobSmoke 在仓库自身 internal/mcp 目录上真实调用（测试 cwd 即包目录）。
func TestGrepGlobSmoke(t *testing.T) {
	realRG(t)
	text, isErr := callSearch(t, "grep", `{"pattern":"ParseToolSet","path":".","mode":"files"}`)
	if isErr {
		t.Fatalf("冒烟 grep 报错: %q", text)
	}
	if !strings.Contains(text, "mcp.go") || !strings.Contains(text, "tools_filter_test.go") {
		t.Fatalf("files 模式应含 mcp.go 与 tools_filter_test.go: %q", text)
	}
	// 输出不带 "./" 前缀。
	if strings.Contains(text, "./") {
		t.Fatalf("路径不应带 ./ 前缀: %q", text)
	}

	// 列数上限 200 → 单行不会失控；行形态 path:line:text。glob 限定单文件：
	// rg 多文件并行输出顺序不定（本测试文件自身也含该字面量），限定后首行确定。
	lineRe := regexp.MustCompile(`^mcp\.go:\d+:func ParseToolSet`)
	text, isErr = callSearch(t, "grep", `{"pattern":"func ParseToolSet","path":".","mode":"content","glob":"mcp.go"}`)
	if isErr {
		t.Fatalf("冒烟 grep content 报错: %q", text)
	}
	first := strings.Split(text, "\n")[0]
	if !lineRe.MatchString(first) || len(first) > 260 {
		t.Fatalf("content 首行应为 path:line:text 且受 200 列约束: %q", first)
	}

	text, isErr = callSearch(t, "grep", `{"pattern":"ParseToolSet","path":".","mode":"count","glob":"*.go"}`)
	if isErr || !strings.Contains(text, "mcp.go:") {
		t.Fatalf("count 模式应含 mcp.go:<n>: (%q, %v)", text, isErr)
	}
	if strings.Contains(text, "func ParseToolSet") {
		t.Fatalf("count 模式不应带行内容: %q", text)
	}

	text, isErr = callSearch(t, "glob", `{"pattern":"*_test.go","path":"."}`)
	if isErr {
		t.Fatalf("冒烟 glob 报错: %q", text)
	}
	got := strings.Fields(text)
	if !sortedStrings(got) {
		t.Fatalf("glob 结果应排序: %q", text)
	}
	want := map[string]bool{"search_test.go": false, "tools_filter_test.go": false, "mcp_test.go": false}
	for _, f := range got {
		if _, ok := want[f]; ok {
			want[f] = true
		}
	}
	for f, ok := range want {
		if !ok {
			t.Errorf("glob 结果缺 %s: %q", f, text)
		}
	}

	// glob 的 ** 形态（仍限定在包目录内，避免上级目录条数超限引入不确定性）。
	text, isErr = callSearch(t, "glob", `{"pattern":"**/*_test.go","path":"."}`)
	if isErr || !strings.Contains(text, "search_test.go") || !strings.Contains(text, "tools_filter_test.go") {
		t.Fatalf("glob ** 形态异常: (%q, %v)", text, isErr)
	}
	// 忽略大小写：pattern 运行时拼接，保证大/小写字面量都不以连续形态存在于
	// 本测试源码里（否则测试文件自身会被搜到）。
	upper, camel := "FUNC PARSE"+"TOOLSET", "func Parse"+"ToolSet"
	text, isErr = callSearch(t, "grep", `{"pattern":`+jsonStr(upper)+`,"path":".","mode":"files","ignore_case":true}`)
	if isErr || !strings.Contains(text, "mcp.go") {
		t.Fatalf("ignore_case 异常: (%q, %v)", text, isErr)
	}
	text, isErr = callSearch(t, "grep", `{"pattern":`+jsonStr(camel)+`,"path":".","mode":"files"}`)
	if isErr || !strings.Contains(text, "mcp.go") {
		t.Fatalf("驼峰原文应命中 mcp.go: (%q, %v)", text, isErr)
	}
	text, isErr = callSearch(t, "grep", `{"pattern":`+jsonStr(upper)+`,"path":".","mode":"files"}`)
	if isErr || strings.TrimSpace(text) != noMatchText {
		t.Fatalf("默认大小写敏感应无命中: (%q, %v)", text, isErr)
	}
}

// TestGrepSpecialCharsPattern 验证 argv 直传：含引号/反斜杠/$ 的正则原样到达 rg。
func TestGrepSpecialCharsPattern(t *testing.T) {
	realRG(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.txt"), []byte(`a "quoted" $HOME C:\x\y end`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, pat := range []string{`"quoted"`, `\$HOME`, `C:\\x\\y`, `a "q.*\$`} {
		text, isErr := callSearch(t, "grep", `{"pattern":`+jsonStr(pat)+`,"path":`+jsonStr(dir)+`,"mode":"files"}`)
		if isErr || !strings.Contains(text, "s.txt") {
			t.Errorf("正则 %q 应命中 s.txt（argv 直传），实得 (%q, %v)", pat, text, isErr)
		}
	}
}

func TestParseToolSetAcceptsGrepGlob(t *testing.T) {
	got, err := ParseToolSet("grep, glob")
	if err != nil || len(got) != 2 || got[0] != "grep" || got[1] != "glob" {
		t.Fatalf("ParseToolSet(\"grep, glob\")=%v, %v", got, err)
	}
	// 空串/all 仍为全量。
	for _, spec := range []string{"", "all"} {
		if g, err := ParseToolSet(spec); err != nil || g != nil {
			t.Fatalf("ParseToolSet(%q)=%v, %v，期望 nil,nil", spec, g, err)
		}
	}
	// 白名单实例：list 与 call 双门。
	sv := NewWithTools(nil, "t", []string{"grep"})
	lines := runFeedWith(t, sv, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n")
	if names := toolNamesOf(toolsOf(t, lines[0])); len(names) != 1 || names[0] != "grep" {
		t.Fatalf("--tools=grep 的 tools/list=%v", names)
	}
	lines = runFeedWith(t, sv, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"glob","arguments":{"pattern":"x"}}}`+"\n")
	if !strings.Contains(lines[0], "tool disabled: glob") {
		t.Fatalf("未启用的 glob 应被拒: %s", lines[0])
	}
}

func sortedStrings(a []string) bool {
	for i := 1; i < len(a); i++ {
		if a[i-1] > a[i] {
			return false
		}
	}
	return true
}
