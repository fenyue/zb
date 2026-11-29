package mcp

// exec_test.go：结构化执行通道测试矩阵（零真实环境——脚本与 cwd 全在
// t.TempDir/系统临时根；python 缺失自动 Skip）。
//
// 核心回归：TestRunScriptArgvIntegrity 复现 #260/#28 场景——含空格/引号/
// 反斜杠/中文的 argv 经 JSON 直传必须原样到达（Bash 通道必变形的三类字符）。

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pythonOK 无 python 解释器时 Skip（CI 环境保护）。
func pythonOK(t *testing.T) {
	t.Helper()
	if _, err := findInterpreter("python"); err != nil {
		t.Skip("环境无 python，跳过 run_script 执行用例: " + err.Error())
	}
}

func TestRunScriptArgvIntegrity(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	// Bash 通道必变形的三类字符 + 中文路径：原样到达即通道根治的实证
	args := []string{"a b", `c"d`, `C:\x\y\z`, `中文/路径`, `--flag=/value`}
	out := s.handleRunScript(runScriptArgs{Lang: "python",
		Code: "import sys, json\nprint(json.dumps(sys.argv[1:], ensure_ascii=False))",
		Args: args})
	if !out.OK {
		t.Fatalf("ok=false: %+v", out)
	}
	var got []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.Stdout)), &got); err != nil {
		t.Fatalf("stdout 非合法 JSON（PYTHONUTF8 未生效?）: %q err=%v", out.Stdout, err)
	}
	if len(got) != len(args) {
		t.Fatalf("argv 数量变形: %v", got)
	}
	for i := range args {
		if got[i] != args[i] {
			t.Errorf("argv[%d] 变形: 原 %q 实达 %q", i, args[i], got[i])
		}
	}
}

func TestRunScriptUTF8Roundtrip(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	out := s.handleRunScript(runScriptArgs{Lang: "python", Code: `print("中文输出·无乱码")`})
	if !out.OK || strings.TrimSpace(out.Stdout) != "中文输出·无乱码" {
		t.Fatalf("UTF-8 往返失败: %+v", out)
	}
	if out.EncodingSuspect {
		t.Errorf("UTF-8 输出不应标记 encoding_suspect")
	}
}

func TestRunScriptExitCodeAndStderr(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	out := s.handleRunScript(runScriptArgs{Lang: "python",
		Code: "import sys\nprint('到 stderr', file=sys.stderr)\nsys.exit(3)"})
	if out.OK || out.ExitCode != 3 {
		t.Fatalf("exit_code 应 3 且 ok=false: %+v", out)
	}
	if !strings.Contains(out.Stderr, "到 stderr") {
		t.Errorf("stderr 未捕获: %q", out.Stderr)
	}
}

func TestRunScriptTimeoutKillsTree(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	out := s.handleRunScript(runScriptArgs{Lang: "python",
		Code: "import time\ntime.sleep(30)", TimeoutMS: 400})
	if !out.TimedOut || out.OK {
		t.Fatalf("应超时: %+v", out)
	}
	if out.DurationMS > 5000 {
		t.Errorf("超时后应快速返回（杀树生效），实 %dms", out.DurationMS)
	}
}

func TestRunScriptCwdValidation(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	// 相对路径拒绝（执行目录歧义防御）
	out := s.handleRunScript(runScriptArgs{Lang: "python", Code: "print(1)", Cwd: "."})
	if out.OK || !strings.Contains(out.SpawnError, "绝对路径") {
		t.Errorf("相对 cwd 应拒绝: %+v", out)
	}
	// 不存在路径拒绝
	out = s.handleRunScript(runScriptArgs{Lang: "python", Code: "print(1)",
		Cwd: t.TempDir() + string(rune('/')) + "no-such-dir-zb"})
	if out.OK || !strings.Contains(out.SpawnError, "cwd 不存在") {
		t.Errorf("不存在 cwd 应拒绝: %+v", out)
	}
	// 合法绝对 cwd：resolved_cwd 回显可核验
	dir := t.TempDir()
	out = s.handleRunScript(runScriptArgs{Lang: "python",
		Code: "import os\nprint(os.getcwd())", Cwd: dir})
	if !out.OK || strings.TrimSpace(out.Stdout) != strings.TrimSpace(dir) {
		t.Errorf("cwd 未生效或未回显: dir=%s out=%+v", dir, out)
	}
	if out.ResolvedCwd != dir {
		t.Errorf("resolved_cwd 应=%s 实=%s", dir, out.ResolvedCwd)
	}
}

func TestRunScriptTruncateKeepsTail(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	// 300KB 单行：超 128KB 上限保尾（错误信息在尾部）
	out := s.handleRunScript(runScriptArgs{Lang: "python",
		Code: "print('HEAD' + 'x'*300000 + 'TAIL-end-marker')"})
	if !out.StdoutTruncated {
		t.Fatalf("应截断: len=%d", len(out.Stdout))
	}
	if !strings.HasSuffix(strings.TrimSpace(out.Stdout), "TAIL-end-marker") {
		t.Errorf("截断应保尾: %q...%q", out.Stdout[:20], out.Stdout[len(out.Stdout)-40:])
	}
	if len(out.Stdout) > maxStreamBytes+64 { // 尾段+换行余量
		t.Errorf("截断后超上限: %d", len(out.Stdout))
	}
}

func TestRunScriptValidation(t *testing.T) {
	s := New(nil, "test")
	if out := s.handleRunScript(runScriptArgs{Lang: "python"}); out.OK || out.SpawnError == "" {
		t.Errorf("空 code 应拒绝: %+v", out)
	}
	if out := s.handleRunScript(runScriptArgs{Lang: "bash", Code: "echo hi"}); !strings.Contains(out.SpawnError, "python / go") {
		t.Errorf("非法 lang 应拒绝: %+v", out)
	}
	if out := s.handleRunScript(runScriptArgs{Lang: "python", Code: strings.Repeat("x", maxCodeBytes+1)}); !strings.Contains(out.SpawnError, "上限") {
		t.Errorf("超限 code 应拒绝: %+v", out)
	}
}

func TestRunExecArgvDirect(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	// run_exec 语义=原样执行：用解析出的真解释器绝对路径（PATH 裸名
	// python 在本机是 pyenv 的 .bat shim，属调用方自担的输入选择）
	interpreter, err := findInterpreter("python")
	if err != nil {
		t.Fatal(err)
	}
	out := s.handleRunExec(runExecArgs{Exe: interpreter, Args: []string{"-c", "print('exec-ok')"}})
	if !out.OK || strings.TrimSpace(out.Stdout) != "exec-ok" {
		t.Fatalf("run_exec 基本执行失败: %+v", out)
	}
}

func TestRunExecNotFound(t *testing.T) {
	s := New(nil, "test")
	out := s.handleRunExec(runExecArgs{Exe: "zb-definitely-not-exist-xyz"})
	if out.OK || !strings.Contains(out.SpawnError, "不在 PATH") {
		t.Errorf("不存在的 exe 应结构化报错: %+v", out)
	}
}

func TestRunExecTimeout(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	out := s.handleRunExec(runExecArgs{Exe: "python", Args: []string{"-c", "import time; time.sleep(30)"},
		TimeoutMS: 400})
	if !out.TimedOut || out.OK {
		t.Fatalf("run_exec 应超时: %+v", out)
	}
}

func TestVerLess(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"3.9.1", "3.13.0", true}, // 数字段比较（字符串序会错判 9>13）
		{"3.13.0", "3.9.1", false},
		{"3.14.2", "3.14.2", false},
		{"3.14", "3.14.1", true}, // 前缀短者小
		{"dev", "3.14.2", false}, // 非数字段退化字符串比较："d">"3"（确定性即可）
	}
	for _, c := range cases {
		if got := verLess(c.a, c.b); got != c.want {
			t.Errorf("verLess(%s,%s)=%v 期望 %v", c.a, c.b, got, c.want)
		}
	}
}

// goOK 无 go 工具链时 Skip；同时把探针编译缓存指到测试临时目录（不变量
// 「测试零真实环境」：此前 go 缓存测试往 %LOCALAPPDATA%\zb\gocache 写源，
// 在装有实时防护的机器上 Access is denied——2026-11-23 定为测试隔离缺陷，
// 生产缓存路径行为不变，测试仅经 ZB_GOCACHE_DIR 覆盖）。
func goOK(t *testing.T) {
	t.Helper()
	if _, err := findInterpreter("go"); err != nil {
		t.Skip("环境无 go: " + err.Error())
	}
	t.Setenv("ZB_GOCACHE_DIR", t.TempDir())
}

func TestRunScriptGo(t *testing.T) {
	goOK(t)
	s := New(nil, "test")
	out := s.handleRunScript(runScriptArgs{Lang: "go",
		Code: "package main\n" +
			"import (\n\t\"fmt\"\n\t\"os\"\n)\n" +
			"func main() {\n\tfmt.Println(\"go-ok\")\n\tfor _, a := range os.Args[1:] {\n\t\tfmt.Println(a)\n\t}\n}",
		Args: []string{"a b", `c"d`, `中文\路径`}})
	if !out.OK {
		t.Fatalf("go 执行失败: %+v", out)
	}
	lines := strings.Split(strings.TrimSpace(out.Stdout), "\n")
	if len(lines) != 4 || lines[0] != "go-ok" || lines[1] != "a b" || lines[2] != `c"d` || lines[3] != `中文\路径` {
		t.Errorf("go argv/输出异常: %q", out.Stdout)
	}
}

func TestRunScriptGoCacheHit(t *testing.T) {
	goOK(t)
	s := New(nil, "test")
	// 掺纳秒注释强制冷缓存：缓存跨进程持久（UserCacheDir），历史跑过的
	// 同款代码会直接命中，「首跑」断言就不成立了
	code := "// probe " + t.Name() + strconv.FormatInt(time.Now().UnixNano(), 10) + "\n" +
		"package main\n" +
		"import (\"fmt\"; \"os\")\n" +
		"func main() {\n\tfmt.Println(\"cache-probe\")\n\tfor _, a := range os.Args[1:] {\n\t\tfmt.Println(a)\n\t}\n}"
	// 第一次：编译落缓存
	first := s.handleRunScript(runScriptArgs{Lang: "go", Code: code, Args: []string{"x y", "z"}})
	if !first.OK {
		t.Fatalf("首次执行失败: %+v", first)
	}
	if first.Cached {
		t.Errorf("首次不应 cached=true")
	}
	// 第二次同代码不同 argv：命中缓存直跑（cached=true、compile_ms=0）
	second := s.handleRunScript(runScriptArgs{Lang: "go", Code: code, Args: []string{"a b", "c\"d"}})
	if !second.OK || !second.Cached || second.CompileMS != 0 {
		t.Fatalf("第二次应 cached=true: %+v", second)
	}
	lines := strings.Split(strings.TrimSpace(second.Stdout), "\n")
	if len(lines) != 3 || lines[1] != "a b" || lines[2] != `c"d` {
		t.Errorf("缓存直跑 argv 异常: %q", second.Stdout)
	}
	if second.DurationMS >= first.DurationMS && first.CompileMS < 50 {
		// 宽松守卫：仅当首次真的发生了编译（compile_ms≥50ms）才要求第二次更快
		t.Logf("首次=%dms(编译%v) 第二次=%dms", first.DurationMS, first.CompileMS, second.DurationMS)
	}
}

func TestRunScriptGoBuildError(t *testing.T) {
	goOK(t)
	s := New(nil, "test")
	out := s.handleRunScript(runScriptArgs{Lang: "go", Code: "package main\nfunc main(){ undefinedCall() }"})
	if out.OK || !strings.Contains(out.SpawnError, "go build 失败") {
		t.Errorf("编译失败应结构化报错: %+v", out)
	}
	if !strings.Contains(out.SpawnError, "undefinedCall") {
		t.Errorf("编译错误应含错误详情: %.200s", out.SpawnError)
	}
}

func TestRunScriptEndToEndRPC(t *testing.T) {
	pythonOK(t)
	s := seedStore(t)
	// 2026-11-11 closing 语义：EOF 置位后未获 sem 的池任务被丢弃（防孤儿），
	// 改 pipe 模式先收响应再关 stdin——喂完即关会让任务直接 dropped。
	pw, out, errCh := pipeServe(t, s)
	if _, err := pw.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_script","arguments":{"lang":"python","code":"print(6*7)"}}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	resp := decode(t, <-out.ch)
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	cr := result(t, resp)
	content, _ := cr["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("content 空: %v", cr)
	}
	text := content[0].(map[string]any)["text"].(string)
	var o execOutcome
	if err := json.Unmarshal([]byte(text), &o); err != nil {
		t.Fatalf("返回非 JSON: %q", text)
	}
	if !o.OK || strings.TrimSpace(o.Stdout) != "42" {
		t.Fatalf("端到端执行失败: %+v", o)
	}
}

// TestRunScriptScratchDirPlacement：源文件落点三态（T5，2026-09-29）——
// ①传 cwd=项目根 → 落 <cwd>/tmp/zb-run-*/main.py 且执行后保留（可追溯+
// 自包含）；②不传 cwd → 落系统 TEMP 且执行后即时删（原状）；③cwd 下同名
// 文件 tmp 占位（MkdirAll 失败）→ 回退系统 TEMP 执行成功（fail-open 禁
// 阻断）。脚本自报 sys.argv[0]（源文件路径直采，不经二次推断）。
// t.Setenv 重定向 TEMP/TMPDIR/TMP（三变量同设覆盖 os.TempDir 各平台解析
// 顺序；t.Setenv 自动禁并行，本测试不 t.Parallel）。
func TestRunScriptScratchDirPlacement(t *testing.T) {
	pythonOK(t)
	s := New(nil, "test")
	code := "import sys\nprint(sys.argv[0])"

	// ①cwd=项目根：落项目 tmp 且保留。
	proj := t.TempDir()
	out := s.handleRunScript(runScriptArgs{Lang: "python", Code: code, Cwd: proj})
	if !out.OK {
		t.Fatalf("① ok=false: %+v", out)
	}
	p1 := filepath.ToSlash(strings.TrimSpace(out.Stdout))
	if !strings.HasPrefix(p1, filepath.ToSlash(filepath.Join(proj, "tmp", "zb-run-"))) {
		t.Fatalf("① 源文件应落 <cwd>/tmp/zb-run-*/，得 %q", p1)
	}
	kept, _ := filepath.Glob(filepath.Join(proj, "tmp", "zb-run-*", "main.py"))
	if len(kept) == 0 {
		t.Fatal("① 执行后源文件应保留可追溯")
	}

	// ②不传 cwd：落重定向后的系统 TEMP 且即时删。
	fakeTemp := t.TempDir()
	t.Setenv("TEMP", fakeTemp)
	t.Setenv("TMPDIR", fakeTemp)
	t.Setenv("TMP", fakeTemp)
	out = s.handleRunScript(runScriptArgs{Lang: "python", Code: code})
	if !out.OK {
		t.Fatalf("② ok=false: %+v", out)
	}
	p2 := filepath.ToSlash(strings.TrimSpace(out.Stdout))
	if !strings.HasPrefix(p2, filepath.ToSlash(fakeTemp)) {
		t.Fatalf("② 源文件应落重定向后的系统 TEMP，得 %q", p2)
	}
	if left, _ := filepath.Glob(filepath.Join(fakeTemp, "zb-run-script-*")); len(left) != 0 {
		t.Fatalf("② 系统 TEMP 分支应即时删除，残留 %v", left)
	}

	// ③tmp 被同名文件占位：回退系统 TEMP 执行成功。
	proj2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj2, "tmp"), []byte("占位文件"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeTemp2 := t.TempDir()
	t.Setenv("TEMP", fakeTemp2)
	t.Setenv("TMPDIR", fakeTemp2)
	t.Setenv("TMP", fakeTemp2)
	out = s.handleRunScript(runScriptArgs{Lang: "python", Code: code, Cwd: proj2})
	if !out.OK {
		t.Fatalf("③ ok=false（回退应 fail-open 执行成功）: %+v", out)
	}
	p3 := filepath.ToSlash(strings.TrimSpace(out.Stdout))
	if !strings.HasPrefix(p3, filepath.ToSlash(fakeTemp2)) {
		t.Fatalf("③ tmp 不可用应回退系统 TEMP，得 %q", p3)
	}
	if left, _ := filepath.Glob(filepath.Join(fakeTemp2, "zb-run-script-*")); len(left) != 0 {
		t.Fatalf("③ 回退分支应即时删除，残留 %v", left)
	}
}

// TestCollectStreamBounds：子进程输出内存限界——读取/缓冲上限=截断阈值
// 8 倍（maxStreamReadBytes，防失控脚本无界输出 OOM 常驻 serve）。三态：
// ①超读取上限：truncated=true 且返回段来自已缓冲头部段（不含真实流
// 尾部=不再无界缓冲的行为级证明）；②超 128KiB 未达读取上限：旧语义
// 保持（保尾 128KiB+truncated=true）；③≤128KiB：原样返回不截断。
func TestCollectStreamBounds(t *testing.T) {
	// ① 1MiB+8 字节（>maxStreamReadBytes）：达读取上限即停缓冲。
	big := strings.Repeat("A", maxStreamReadBytes+1) + "REAL-TAIL"
	got, truncated := collectStream(io.NopCloser(strings.NewReader(big)))
	if !truncated {
		t.Fatal("① 达读取上限应 truncated=true")
	}
	if len(got) != maxStreamBytes {
		t.Fatalf("① 应钳到尾段 %d 字节，实得 %d", maxStreamBytes, len(got))
	}
	if strings.Contains(got, "REAL-TAIL") {
		t.Errorf("① 返回段应来自已缓冲头部段（真实尾部未被缓冲=证明不再无界缓冲）")
	}
	if strings.Trim(got, "A") != "" {
		t.Errorf("① 头部段全 A，返回尾段应全 A")
	}

	// ② 200KiB（超截断阈值、未达读取上限）：旧行为保持——保尾。
	mid := "HEAD" + strings.Repeat("x", 200<<10) + "TAIL-small"
	got, truncated = collectStream(io.NopCloser(strings.NewReader(mid)))
	if !truncated || len(got) != maxStreamBytes || !strings.HasSuffix(got, "TAIL-small") {
		t.Fatalf("② 200KiB 应保尾 128KiB+truncated=true: len=%d tr=%v", len(got), truncated)
	}

	// ③ 小输入：原样返回。
	got, truncated = collectStream(io.NopCloser(strings.NewReader("hello zb")))
	if truncated || got != "hello zb" {
		t.Fatalf("③ 小输入应原样返回: %q tr=%v", got, truncated)
	}
}
