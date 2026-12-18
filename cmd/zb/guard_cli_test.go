// guard 子命令 IO 壳测试：构造 stdin JSON 走 guardRun（不 exec 进程），
// 断言 deny=exit 2+stderr / ask=exit 0+stdout 单行严格 JSON / allow=exit 0
// 空 stdout；留痕 JSONL 写入与 fail-open 矩阵；环境变量 t.Setenv 假根隔离。
package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"zb/internal/guard"
	"zb/internal/ops"
)

func guardTestEnv(t *testing.T) (proj, data string) {
	t.Helper()
	t.Setenv("USERPROFILE", filepath.Join(t.TempDir(), "home"))
	t.Setenv("HOME", "")
	t.Setenv("TEMP", filepath.Join(t.TempDir(), "tmp"))
	t.Setenv("TMP", filepath.Join(t.TempDir(), "tmp"))
	return filepath.ToSlash(t.TempDir()), filepath.ToSlash(filepath.Join(t.TempDir(), "data"))
}

// hitLine 读 <数据根>/guard-hits.jsonl 的第 want 行（1 基）并解码。
func hitLine(t *testing.T, data string, want int) map[string]any {
	t.Helper()
	p := filepath.Join(filepath.Dir(data), "guard-hits.jsonl")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("留痕文件不可读：%v", err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) < want {
		t.Fatalf("留痕应至少 %d 行，得 %d（%q）", want, len(lines), string(b))
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[want-1]), &rec); err != nil {
		t.Fatalf("留痕行非法 JSON：%v（%q）", err, lines[want-1])
	}
	return rec
}

func TestGuardRunAsk(t *testing.T) {
	proj, data := guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf /e/data/x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 {
		t.Fatalf("ask 应 exit 0，得 %d（stderr=%q）", code, errBuf.String())
	}
	// stdout 契约：单行严格 JSON，三键精确（hookEventName 恒 PreToolUse）。
	s := strings.TrimRight(out.String(), "\n")
	if out.String() != s+"\n" || strings.Contains(s, "\n") {
		t.Fatalf("ask stdout 必须单行，得 %q", out.String())
	}
	var got struct {
		HookSpecificOutput struct {
			HookEventName string `json:"hookEventName"`
			Decision      string `json:"permissionDecision"`
			Reason        string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(s), &got); err != nil {
		t.Fatalf("ask stdout 非法 JSON：%v（%q）", err, s)
	}
	if got.HookSpecificOutput.HookEventName != "PreToolUse" || got.HookSpecificOutput.Decision != "ask" {
		t.Fatalf("ask 决策字段不符：%q", s)
	}
	if !strings.Contains(got.HookSpecificOutput.Reason, "/e/data/x") {
		t.Fatalf("ask reason 缺违规路径：%q", got.HookSpecificOutput.Reason)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("ask 路径 stderr 应空，得 %q", errBuf.String())
	}
	// 留痕：一行 ask 记录，字段齐。
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-del" || rec["action"] != "ask" || rec["project"] != proj {
		t.Fatalf("ask 留痕字段不符：%v", rec)
	}
	if cmd, _ := rec["cmd"].(string); !strings.Contains(cmd, "rm -rf /e/data/x") {
		t.Fatalf("ask 留痕 cmd 不符：%v", rec["cmd"])
	}
	if paths, _ := rec["paths"].([]any); len(paths) != 1 || paths[0] != "/e/data/x" {
		t.Fatalf("ask 留痕 paths 不符：%v", rec["paths"])
	}
	// T3（2026-09-19）：cwd 字段记 stdin 原值；字段序=serve 解析契约，
	// cwd 尾加——守卫原文行 cwd 键必须出现在 cmd 键之后（禁插中间）。
	if cwd, _ := rec["cwd"].(string); cwd != proj {
		t.Fatalf("ask 留痕 cwd 应为 stdin 原值 %q，得 %v", proj, rec["cwd"])
	}
	raw, rerr := os.ReadFile(filepath.Join(filepath.Dir(data), "guard-hits.jsonl"))
	if rerr != nil {
		t.Fatalf("留痕读回失败：%v", rerr)
	}
	if i, j := strings.Index(string(raw), `"cmd":`), strings.Index(string(raw), `"cwd":`); i < 0 || j < i {
		t.Fatalf("留痕字段序破坏：cwd 必须尾加于 cmd 之后，cmd@%d cwd@%d（%q）", i, j, string(raw))
	}
}

func TestGuardRunDeny(t *testing.T) {
	proj, data := guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"taskkill //IM node.exe"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 2 {
		t.Fatalf("deny 应 exit 2，得 %d", code)
	}
	if out.Len() != 0 {
		t.Fatalf("deny 路径 stdout 必须空（通道不可混用），得 %q", out.String())
	}
	for _, sub := range []string{"taskkill", "taskkill //PID", "建议"} {
		if !strings.Contains(errBuf.String(), sub) {
			t.Fatalf("deny stderr 缺 %q：%q", sub, errBuf.String())
		}
	}
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-taskkill" || rec["action"] != "deny" {
		t.Fatalf("deny 留痕字段不符：%v", rec)
	}
}

// TestGuardRunVarHeadDeny R1 语义重构（2026-09-18）：写/删目标首段即未展开
// 变量（cp 目标 $MYDATA/x）→ deny——CLI 通道契约=deny 面：exit 2+stderr
// 纯文本（含全路径展开指引），stdout 恒空（两通道禁混），留痕 action=deny。
func TestGuardRunVarHeadDeny(t *testing.T) {
	proj, data := guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"cp a $MYDATA/x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 2 {
		t.Fatalf("首段变量 deny 应 exit 2，得 %d（stderr=%q）", code, errBuf.String())
	}
	if out.Len() != 0 {
		t.Fatalf("deny 路径 stdout 必须空（通道不可混用），得 %q", out.String())
	}
	for _, sub := range []string{"$MYDATA", "全路径展开", "tmp/..."} {
		if !strings.Contains(errBuf.String(), sub) {
			t.Fatalf("deny stderr 缺 %q：%q", sub, errBuf.String())
		}
	}
	if strings.Contains(errBuf.String(), "permissionDecision") {
		t.Fatalf("deny stderr 必须纯文本（非 ask JSON）：%q", errBuf.String())
	}
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-write" || rec["action"] != "deny" {
		t.Fatalf("首段变量 deny 留痕不符：%v", rec)
	}
}

func TestGuardRunAllowNoHit(t *testing.T) {
	proj, data := guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf `+proj+`/build"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || errBuf.Len() != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("项目内 allow 应 exit 0+allow 决策 JSON（2026-11-15 三策免审批），得 code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	// 放行不留痕：留痕文件不得存在。
	if _, err := os.Stat(filepath.Join(filepath.Dir(data), "guard-hits.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("allow 不应产生留痕文件：%v", err)
	}
}

// Write/Edit 工具：file_path 项目外 deny（2026-10-21 ask→deny 化；含字段
// 变体与留痕）、项目内放行。
func TestGuardRunWriteEdit(t *testing.T) {
	proj, data := guardTestEnv(t)

	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"/e/out/x.txt","content":"hi"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("Write 项目外应 ask JSON exit 0（主会话三策），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	for _, sub := range []string{"需批准", "不要因此停止", "zb rule allow add"} {
		if !strings.Contains(out.String(), sub) {
			t.Fatalf("Write ask reason 缺 %q：%q", sub, out.String())
		}
	}
	rec := hitLine(t, data, 1)
	if rec["rule"] != "R-write" || rec["action"] != "ask" {
		t.Fatalf("Write deny 留痕不符：%v", rec)
	}
	// Write/Edit 无命令面：留痕 cmd 记目标路径。
	if cmd, _ := rec["cmd"].(string); cmd != "/e/out/x.txt" {
		t.Fatalf("Write 留痕 cmd 应为目标路径，得 %v", rec["cmd"])
	}

	// path 字段变体（查证结论 2：客户端候选表次序）。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Edit","tool_input":{"path":"/e/out/y.txt","old_string":"a","new_string":"b"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("Edit path 变体项目外应 ask JSON（主会话三策），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 项目内 Edit：放行。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Edit","tool_input":{"file_path":"`+proj+`/a.go","old_string":"a","new_string":"b"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("Edit 项目内应 allow JSON（三策免审批），code=%d out=%q", code, out.String())
	}
}

// Edit 的 new_string 是落盘内容：密钥形态必须与 content 同样进 R-secret
// （2026-12-17 tester 第九轮找到的既有缺口）。假 key 用拼接写法。
func TestGuardRunEditNewStringSecret(t *testing.T) {
	proj, data := guardTestEnv(t)
	fake := "sk-" + "ab12cd34ef56gh78ij90kl12"
	for _, field := range []string{"file_path", "path"} {
		for _, contentField := range []string{"new_string", "newString", "new_text"} {
			var out, errBuf bytes.Buffer
			code := guardRun(
				[]string{"--data", data, "--dir", proj},
				strings.NewReader(`{"tool_name":"Edit","tool_input":{"`+field+`":"`+proj+`/a.go","old_string":"a","`+contentField+`":"key=`+fake+`"},"cwd":"`+proj+`"}`),
				&out, &errBuf, guard.AnalyzeSession,
			)
			if code != 2 || !strings.Contains(errBuf.String()+out.String(), "secret/") {
				t.Fatalf("Edit %s 含密钥形态应 R-secret 拒绝（%s）：code=%d out=%q", contentField, field, code, out.String())
			}
		}
	}
	// new_string 无密钥形态：项目内 Edit 照旧放行。
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Edit","tool_input":{"file_path":"`+proj+`/a.go","old_string":"a","new_string":"b"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("Edit 无密钥应 allow：code=%d out=%q", code, out.String())
	}
}

// Edit 内容字段 camel/Pascal 补档回归（2026-12-17 评审缺陷 1）：newText/
// NewText/NewString 此前漏并入 R-secret 匹配面，换字段名的密钥写入绕过
// 拦截。假 key 用 github_pat_ 拼接写法（形态逼真非真实凭据）。
func TestGuardRunEditNewTextSecret(t *testing.T) {
	proj, data := guardTestEnv(t)
	fake := "github_pat_" + "Ab12cd34Ef56Gh78Ij90Kl12Mn34Op56"
	for _, contentField := range []string{"newText", "NewText", "NewString"} {
		var out, errBuf bytes.Buffer
		code := guardRun(
			[]string{"--data", data, "--dir", proj},
			strings.NewReader(`{"tool_name":"Edit","tool_input":{"file_path":"`+proj+`/a.go","old_string":"a","`+contentField+`":"key=`+fake+`"},"cwd":"`+proj+`"}`),
			&out, &errBuf, guard.AnalyzeSession,
		)
		if code != 2 || !strings.Contains(errBuf.String()+out.String(), "secret/") {
			t.Fatalf("Edit %s 含密钥形态应 R-secret 拒绝：code=%d out=%q stderr=%q", contentField, code, out.String(), errBuf.String())
		}
	}
}

// 保护名单命中：ask reason 含专门标注（原 deny 断言改 ask 后保留）。
func TestGuardRunProtectAsk(t *testing.T) {
	proj, data := guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf `+filepath.ToSlash(filepath.Dir(data))+`"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 {
		t.Fatalf("保护名单删除应 ask exit 0，得 %d（stderr=%q）", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "ask") {
		t.Fatalf("应输出 ask JSON：%q", out.String())
	}
	for _, sub := range []string{"保护名单", "项目关键资源"} {
		if !strings.Contains(out.String(), sub) {
			t.Fatalf("ask reason 缺 %q：%q", sub, out.String())
		}
	}
}

func TestGuardRunFailOpenMatrix(t *testing.T) {
	proj, data := guardTestEnv(t)
	cases := []struct {
		name      string
		args      []string
		stdin     string
		wantAllow bool // 三策第二条（2026-11-15）：非受管工具/无判定面 → allow JSON；畸形输入仍静默 fail-open
	}{
		{"stdin 畸形 JSON", []string{"--data", data, "--dir", proj}, `{"tool_name":`, false},
		{"tool_name 非受管", []string{"--data", data, "--dir", proj},
			`{"tool_name":"Read","tool_input":{"command":"rm -rf /e/data/x"},"cwd":"` + proj + `"}`, true},
		{"command 与 file_path 均空", []string{"--data", data, "--dir", proj},
			`{"tool_name":"Bash","tool_input":{"command":""},"cwd":"` + proj + `"}`, true},
		{"--dir 缺失", []string{"--data", data},
			`{"tool_name":"Bash","tool_input":{"command":"rm -rf /e/data/x"},"cwd":"` + proj + `"}`, false},
		{"flag 解析失败", []string{"--no-such-flag"},
			`{"tool_name":"Bash","tool_input":{"command":"rm -rf /e/data/x"},"cwd":"` + proj + `"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := guardRun(tc.args, strings.NewReader(tc.stdin), &out, &errBuf, guard.AnalyzeSession)
			if code != 0 || errBuf.Len() != 0 {
				t.Fatalf("fail-open 应 exit 0 无 stderr，得 code=%d out=%q err=%q", code, out.String(), errBuf.String())
			}
			if tc.wantAllow != strings.Contains(out.String(), `"permissionDecision":"allow"`) {
				t.Fatalf("allow 决策与预期不符（wantAllow=%v），得 out=%q", tc.wantAllow, out.String())
			}
		})
	}
}

// 留痕失败（hits 路径是目录，OpenFile 必败）不得影响判定：deny 仍 exit 2。
func TestGuardRunHitWriteFailureDoesNotAffectVerdict(t *testing.T) {
	proj := filepath.ToSlash(t.TempDir())
	dataRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(dataRoot, "guard-hits.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := filepath.ToSlash(filepath.Join(dataRoot, "db"))
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"sed -i s/a/b/ x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 2 {
		t.Fatalf("留痕失败不得改变 deny 语义，得 %d", code)
	}
	if !strings.Contains(errBuf.String(), "sed") {
		t.Fatalf("deny stderr 缺理由：%q", errBuf.String())
	}
}

// --data 缺省：判定照常、留痕跳过（不落盘到 cwd）。
func TestGuardRunNoDataNoHit(t *testing.T) {
	proj := filepath.ToSlash(t.TempDir())
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"taskkill //IM x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 2 {
		t.Fatalf("无 --data 仍应 deny exit 2，得 %d", code)
	}
}

// 留痕读写跨侧守卫（warning 修复⑤）：cmd 写侧（guardRun=Dir(dbDir)/
// guard-hits.jsonl）与 httpapi 读侧（guardhits.go=Dir(ops root)/
// guard-hits.jsonl，ops root=数据根/ops）必须解析到同一文件——任一侧
// 单方改推导即失配（防观测闭环静默断裂；读侧公式按 guardhits.go 复刻，
// 其 guardHitsPath 未导出不 import）。
func TestGuardRunHitsCrossSidePath(t *testing.T) {
	proj, data := guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"taskkill //IM x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 2 {
		t.Fatalf("deny exit=%d want 2", code)
	}
	writerPath := filepath.Join(filepath.Dir(data), "guard-hits.jsonl") // guardRun 写侧公式
	readerPath := filepath.Join(filepath.Dir(ops.NewDirs(filepath.Dir(data)).Root), "guard-hits.jsonl")
	if w, r := filepath.Clean(writerPath), filepath.Clean(readerPath); w != r {
		t.Fatalf("写侧 %s 与读侧 %s 推导不一致（观测闭环断裂）", w, r)
	}
	b, err := os.ReadFile(writerPath)
	if err != nil {
		t.Fatalf("跨侧读回失败：%v", err)
	}
	if !strings.Contains(string(b), `"rule":"R-taskkill"`) || !strings.Contains(string(b), `"action":"deny"`) {
		t.Fatalf("跨侧读回内容不符：%q", string(b))
	}
}

// --dir 语义变更（缺口 A 修复，推翻早期上探语义）：--dir=${ZCODE_PROJECT_DIR}
// =会话打开的项目根，优先直接作白名单
// 基准（项目=会话打开根）——gitRootUpward 上探曾在嵌套子仓库场景把基准
// 收窄（历史实证）。本测试固化
// 新语义：--dir=repo 子目录（tmp/subproj）时基准即该子目录，写 git 根下
// task/（子目录外）→ ask。gitRootUpward 退居 --dir 全空白时的兜底
// （TestGitRootUpward 单测保留）。fixture 只建 .git 目录形态，不依赖真 git。
func TestGuardRunDirGitRootUpward(t *testing.T) {
	// 先取 t.TempDir()（基目录惰性锚定须在换 TEMP 前），再假根隔离
	// TEMP/USERPROFILE：t.TempDir() 落在真实 %TEMP% 白名单区内，不隔离
	// 则 tempDirs 放行掩盖 roots 判定（新语义 ask 用例被误放行）。
	base := t.TempDir()
	t.Setenv("USERPROFILE", `X:\fake-home`)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", `X:\fake-temp`)
	t.Setenv("TMP", `X:\fake-temp`)
	repo := filepath.Join(base, "repo")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(repo, "task"), filepath.Join(repo, "tmp", "subproj")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sub := filepath.Join(repo, "tmp", "subproj")

	// 新语义正例：--dir=子目录 → 基准=子目录，写 git 根下 task/
	//（repo 内、子目录外）→ deny（2026-10-21 ask→deny 化；原上探语义曾
	// 放行，语义反转点）。
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--dir", sub},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"`+
			filepath.ToSlash(filepath.Join(repo, "task", "2026-09-15-plan.md"))+`"},"cwd":"`+filepath.ToSlash(sub)+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("--dir=子目录写子目录外应 ask JSON（主会话三策，基准=--dir），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 负例（基准不过扩）：写 repo 外目标 → 仍 deny。目标用 /e/ 盘形态——
	// t.TempDir() 在 %TEMP% 白名单区内作目标会被 tempDirs 放行，不能当
	// 「项目外」用例。
	out.Reset()
	errBuf.Reset()
	code = guardRun([]string{"--dir", sub},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"/e/guard-test-outside-repo/x.md"},"cwd":"`+filepath.ToSlash(sub)+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("repo 外写入应 ask JSON（主会话三策），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 负例（无 .git 保持现状）：无 .git 目录树，子目录写上级 → 仍 deny。
	outer := t.TempDir()
	plain := filepath.Join(outer, "plain", "sub")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = guardRun([]string{"--dir", plain},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"/e/guard-test-outside/x.txt"},"cwd":"`+filepath.ToSlash(plain)+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("无 .git 时项目外写入应 ask JSON（主会话三策），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// T2 缺口 A 正向锚：--dir=主仓库根 + cwd 在嵌套子仓库
// （tmp/nested-repo 自带 .git）内 + 相对路径回写主仓库文件 →
// 放行不 ask——「项目=会话打开根」语义下 cwd 在子仓库不收窄基准。
func TestGuardRunDirPreferredNestedRepo(t *testing.T) {
	// 同 TestGuardRunDirGitRootUpward：先锚定 t.TempDir() 基目录再隔离
	// tempDirs，保证放行真因是 roots（--dir=主仓库）命中而非 %TEMP% 白名单。
	base := t.TempDir()
	t.Setenv("USERPROFILE", `X:\fake-home`)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", `X:\fake-temp`)
	t.Setenv("TMP", `X:\fake-temp`)
	repo := filepath.Join(base, "repo")
	nested := filepath.Join(repo, "tmp", "nested", "repo")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(repo, "task"), filepath.Join(nested, ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--dir", filepath.ToSlash(repo)},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"../../../task/a.txt"},"cwd":"`+filepath.ToSlash(nested)+`"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 || errBuf.Len() != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("--dir=主仓库+cwd=嵌套子仓库内相对路径写主仓库应 allow JSON（三策免审批），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// T2 缺口 B（2026-09-19）：stdin cwd 为 MSYS 盘符形态（/f/proj/sub）+
// 相对路径写项目内 → 放行（修复前 cwd 保持 MSYS 形态，与盘符形态 roots
// prefixMatch 必失败 → 项目内相对路径误弹 ask）。判定是纯字符串运算，
// 假根 F:\proj 不必真实存在。
func TestGuardRunMSYSCwdRelativePath(t *testing.T) {
	guardTestEnv(t)
	var out, errBuf bytes.Buffer
	code := guardRun([]string{"--dir", `F:\proj`},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"echo x > ../out.txt"},"cwd":"/f/proj/sub"}`),
		&out, &errBuf, guard.AnalyzeSession)
	if code != 0 || errBuf.Len() != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("MSYS 形态 cwd+项目内相对路径应 allow JSON（三策免审批），code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// gitRootUpward 单元：.git 目录/文件（worktree 指针）两形态命中、无 .git
// 回退原值、空串与深链上限。
func TestGitRootUpward(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitRootUpward(sub); filepath.Clean(got) != filepath.Clean(repo) {
		t.Fatalf(".git 目录形态：got %q want %q", got, repo)
	}
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	gitFile := filepath.Join(repo, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: ../elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := gitRootUpward(sub); filepath.Clean(got) != filepath.Clean(repo) {
		t.Fatalf(".git 文件形态：got %q want %q", got, repo)
	}
	// 无 .git：原值返回（含尾分隔符原样保真）。
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitRootUpward(plain); got != plain {
		t.Fatalf("无 .git 应回退原值：got %q want %q", got, plain)
	}
	if got := gitRootUpward(""); got != "" {
		t.Fatalf("空串应原样返回：got %q", got)
	}
	// 深链超上探上限：回退原值（防病态深目录无谓循环）。
	deep := base
	for i := 0; i < maxGitUpwardLevels+8; i++ {
		deep = filepath.Join(deep, "dd")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := gitRootUpward(deep); got != deep {
		t.Fatalf("超上限深链应回退原值：got %q want %q", got, deep)
	}
}

// 分析器 panic 必须 fail-open=exit 0（修复轮 ⑤：guardRun 提取可注入
// analyzeFn，注入 panic 分析器实证 defer recover 归 0，围栏故障不挡会话）。
func TestGuardRunPanicFailOpen(t *testing.T) {
	proj, data := guardTestEnv(t)
	panicky := func(toolName, command, filePath, content, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf guard.RulesFile) guard.Verdict {
		panic("injected analyzer failure")
	}
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf /e/data/x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, panicky,
	)
	if code != 0 {
		t.Fatalf("分析器 panic 应 fail-open exit 0，得 %d", code)
	}
	if out.Len() != 0 || errBuf.Len() != 0 {
		t.Fatalf("panic 路径应静默放行，stdout=%q stderr=%q", out.String(), errBuf.String())
	}
}

// S1 会话根锚定（测试矩阵 1-9）：${ZCODE_PROJECT_DIR} 展开值
// 跟随 Bash cd 漂移（历史实证）——guard 按 session 首见固化
// --dir 为基线，漂移不改基线；三条回退路径（无 --session / 字面量未展开
// / 状态文件坏）全退现行为。fixture 只建 .git 目录形态，不依赖真 git。
func TestGuardSessionRootAnchoring(t *testing.T) {
	// 同 TestGuardRunDirGitRootUpward：先锚定 t.TempDir() 基目录再隔离
	// tempDirs，保证放行/拦截真因是锚定判定而非 %TEMP% 白名单。
	base := t.TempDir()
	t.Setenv("USERPROFILE", `X:\fake-home`)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", `X:\fake-temp`)
	t.Setenv("TMP", `X:\fake-temp`)
	repo := filepath.ToSlash(filepath.Join(base, "repo"))
	nested := repo + "/tmp/nested-repo" // 嵌套仓库形态：漂移目标自带 .git
	drift := repo + "/subdir"           // 普通漂移形态（子目录、无 .git）
	for _, d := range []string{
		filepath.Join(base, "repo", ".git"),
		filepath.Join(base, "repo", "task"),
		filepath.Join(base, "repo", "tmp", "nested-repo", ".git"),
		filepath.Join(base, "repo", "材料"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var out, errBuf bytes.Buffer
	run := func(args []string, stdin string) (int, string, string) {
		out.Reset()
		errBuf.Reset()
		code := guardRun(args, strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
		return code, out.String(), errBuf.String()
	}

	// 矩阵 1 首见锚定：--session s1 --dir repo，写 repo 根内 task/ →
	// 放行 + guard-roots.jsonl 新增 s1→repo 一行。dataN 一律
	// <独立 TempDir>/db：--data 是 db 目录、数据根=其父——裸 t.TempDir()
	// 同测试多次调用同父（001/002 编号目录），数据根会互相污染锚定文件。
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	rootsPath := filepath.Join(filepath.Dir(data), "guard-roots.jsonl")
	code, o, e := run([]string{"--data", data, "--session", "s1", "--dir", repo},
		`{"tool_name":"Write","tool_input":{"file_path":"`+repo+`/task/a.txt"},"cwd":"`+repo+`"}`)
	if code != 0 || e != "" || !strings.Contains(o, `"permissionDecision":"allow"`) {
		t.Fatalf("首见写项目根内应 allow JSON（三策免审批），code=%d out=%q err=%q", code, o, e)
	}
	rb, rerr := os.ReadFile(rootsPath)
	if rerr != nil {
		t.Fatalf("锚定文件应新增行：%v", rerr)
	}
	if !strings.Contains(string(rb), `"session":"s1"`) || !strings.Contains(string(rb), `"root":"`+repo+`"`) {
		t.Fatalf("首见锚定行不符：%q", string(rb))
	}

	// 矩阵 2 二见漂移（漂移修复断言）：--dir 漂到 repo/subdir，基线仍 repo
	// → 写 repo 根内 task/ 放行（修复前基线随漂移收窄误弹 ask）。
	code, o, e = run([]string{"--data", data, "--session", "s1", "--dir", drift},
		`{"tool_name":"Write","tool_input":{"file_path":"`+repo+`/task/b.txt"},"cwd":"`+drift+`"}`)
	if code != 0 || e != "" || !strings.Contains(o, `"permissionDecision":"allow"`) {
		t.Fatalf("漂移后写项目根内应 allow JSON（三策免审批，锚定基线=repo），code=%d out=%q err=%q", code, o, e)
	}

	// 矩阵 3 漂移后写项目外 → deny（2026-10-21 ask→deny 化；反向漏判面
	// 堵死：cd 出去后外部文件判外）。
	code, o, e = run([]string{"--data", data, "--session", "s1", "--dir", drift},
		`{"tool_name":"Write","tool_input":{"file_path":"/e/guard-drift-outside/x.md"},"cwd":"`+drift+`"}`)
	if code != 0 || !strings.Contains(o, `"permissionDecision":"ask"`) {
		t.Fatalf("漂移后写项目外应 ask JSON（主会话三策），code=%d out=%q err=%q", code, o, e)
	}

	// 矩阵 9 留痕 deny 行含 session 与 dir_raw（漂移证据：dir_raw≠project；
	// 前两步常规放行零留痕，此 deny 即首行）。
	rec := hitLine(t, data, 1)
	if rec["session"] != "s1" {
		t.Fatalf("留痕 session 应 s1：%v", rec["session"])
	}
	if rec["dir_raw"] != drift || rec["project"] != repo {
		t.Fatalf("漂移留痕不符：dir_raw=%v project=%v（应不同值）", rec["dir_raw"], rec["project"])
	}

	// 矩阵 4 嵌套仓库形态：--dir 漂进 repo/tmp/nested-repo（自带 .git），
	// 相对路径回写主仓库 task/ → 放行（锚定值直接覆盖，无需上探）。
	// nested=repo 下两层（tmp/nested-repo），上溯两级回 repo。
	code, o, e = run([]string{"--data", data, "--session", "s1", "--dir", nested},
		`{"tool_name":"Write","tool_input":{"file_path":"../../task/c.txt"},"cwd":"`+nested+`"}`)
	if code != 0 || e != "" || !strings.Contains(o, `"permissionDecision":"allow"`) {
		t.Fatalf("嵌套仓库形态漂移后写主仓库应 allow JSON（三策免审批），code=%d out=%q err=%q", code, o, e)
	}

	// 矩阵 5 无 --session → 现行为：--dir=子目录，写子目录外（repo 根
	// task/）→ deny（deny 化）；且不落锚定文件。
	data2 := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	code, o, e = run([]string{"--data", data2, "--dir", drift},
		`{"tool_name":"Write","tool_input":{"file_path":"`+repo+`/task/d.md"},"cwd":"`+drift+`"}`)
	if code != 0 || !strings.Contains(o, `"permissionDecision":"ask"`) {
		t.Fatalf("无 session 应走现行为 ask（主会话三策），code=%d out=%q err=%q", code, o, e)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(data2), "guard-roots.jsonl")); !os.IsNotExist(err) {
		t.Fatal("无 session 禁落锚定文件")
	}

	// 矩阵 6 --session 字面量 ${CLAUDE_SESSION_ID}（未展开形态）→ 回退
	// 现行为，禁落锚定文件（领域致命项 6）。
	data3 := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	code, o, e = run([]string{"--data", data3, "--session", "${CLAUDE_SESSION_ID}", "--dir", drift},
		`{"tool_name":"Write","tool_input":{"file_path":"`+repo+`/task/e.md"},"cwd":"`+drift+`"}`)
	if code != 0 || !strings.Contains(o, `"permissionDecision":"ask"`) {
		t.Fatalf("字面量 session 应回退现行为 ask（主会话三策），code=%d out=%q err=%q", code, o, e)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(data3), "guard-roots.jsonl")); !os.IsNotExist(err) {
		t.Fatal("字面量 session 禁落锚定文件")
	}

	// 矩阵 7 roots 坏 JSON → fail-open 回退现行为（读侧跳坏行→无锚→
	// 返回即时 dir）。
	data4 := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	if err := os.WriteFile(filepath.Join(filepath.Dir(data4), "guard-roots.jsonl"),
		[]byte("not-json-at-all\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, o, e = run([]string{"--data", data4, "--session", "s7", "--dir", drift},
		`{"tool_name":"Write","tool_input":{"file_path":"`+repo+`/task/f.md"},"cwd":"`+drift+`"}`)
	if code != 0 || !strings.Contains(o, `"permissionDecision":"ask"`) {
		t.Fatalf("坏锚定文件应 fail-open 回退现行为 ask（主会话三策），code=%d out=%q err=%q", code, o, e)
	}

	// 矩阵 8 --dir 空 + --session 合法 → 不记锚（guardRun 对空 --dir 早退
	// 放行，锚定代码不可达=现行为），无锚定文件。
	data5 := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	code, o, _ = run([]string{"--data", data5, "--session", "s8", "--dir", ""},
		`{"tool_name":"Write","tool_input":{"file_path":"/e/guard-any/x.md"},"cwd":"`+repo+`"}`)
	if code != 0 || o != "" {
		t.Fatalf("空 --dir 应早退放行（现行为），code=%d out=%q", code, o)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(data5), "guard-roots.jsonl")); !os.IsNotExist(err) {
		t.Fatal("空 --dir 禁记锚")
	}
}

// TestGuardCLINonStringFileNameKey M1 ①⑤：tool_input 单键类型违例不再整包
// 静默放行，且 filename/file 键进入 filePath 候选。改前任一字段
// number/bool/array/object → 整包 Unmarshal 失败 → return 0（new_string 真
// 密钥+content:123 同包跳过 R-secret；项目外 file_path 连 R-write ask 都不
// 发）。容错解码后：字符串键照常提取、非字符串键按缺失；tool_input 级非对
// 象保持 return 0 fail-open（改前同语义）。命名对齐计划验收契约
// （-run 'NonString' / 'FileNameKey' 须真实匹配到本测试）。
func TestGuardCLINonStringFileNameKey(t *testing.T) {
	proj, data := guardTestEnv(t)
	fake := "sk-" + "ab12cd34ef56gh78ij90kl12"

	// 断言 1：new_string 真密钥形态 + content:123 同包 → R-secret deny。
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Edit","tool_input":{"file_path":"`+proj+`/a.go","new_string":"key=`+fake+`","content":123},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 2 || !strings.Contains(errBuf.String()+out.String(), "secret/") {
		t.Fatalf("content:123 不应整包放行（R-secret 应命中）：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 断言 2：项目外 file_path + content:123 → R-write ask（改前连 ask 都不发）。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"/e/out/x.txt","content":123},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("content:123 项目外写应 R-write ask：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 断言 3：file_path:123 + content 正常 → 路径按缺失走现行语义（无判定面
	// → allow JSON 放行）。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":123,"content":"hi"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("file_path:123 应按缺失路径走 allowOut：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 断言 4：tool_input 级非对象（number）→ 保持 return 0 静默 fail-open。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Write","tool_input":123,"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || out.String() != "" {
		t.Fatalf("tool_input 非对象应静默 fail-open：code=%d out=%q", code, out.String())
	}

	// 断言 5：filename 第三方 MCP 写通道键（M1 ⑤）经 mcp__ 工具面判外。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"mcp__third__save","tool_input":{"filename":"E:\\outside\\x.bin"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("mcp filename 写通道键应判外 ask：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 断言 6（评审 2026-12-18 warning 回归锁）：裸 file 键不收——zb 自有
	// mcp__zb__log 用 file 传项目外日志路径（只读），跨项目读日志不弹 ask。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"mcp__zb__log","tool_input":{"file":"E:\\outside\\app.log","tail":50},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"allow"`) {
		t.Fatalf("zb log 只读 file 键应放行（裸 file 键已摘除）：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 断言 7（修 8）：非规范大小写键恢复改前语义——encoding/json 结构体解码
	// 对键大小写不敏感，FILE_PATH/CONTENT 此前会被分析；自定义 map 解码后
	// 丢失该语义（deny→allow 方向收窄），toolStr 大小写回退补回。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(`{"tool_name":"Write","tool_input":{"FILE_PATH":"E:/outside/x.txt","CONTENT":"x"},"cwd":"`+proj+`"}`),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("大写键 FILE_PATH 应恢复改前分析语义（项目外 ask）：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// TestGuardRunOffPeakTicketWriteDeny M1 ⑧：offPeak 票注入+分流。tasks-index
// running 票命中 → 「项目外∧白名单外写」ask 折 deny+闲时文案（exit 2）；
// 无票会话同输入走正常 ask（exit 0+ask JSON）。查询失败 fail-open 与既有
// TestGuardRunWriteEdit 常规态互为对照。
func TestGuardRunOffPeakTicketWriteDeny(t *testing.T) {
	proj, data := guardTestEnv(t)
	// 假根票库：guardTestEnv 已把 USERPROFILE 指向临时目录，重建
	// <home>/.zcode/v2/tasks-index.sqlite（off_peak_tasks 最小 DDL，列名与
	// internal/stale/offpeak_test.go 同源：2026-10-17 真库 PRAGMA 核验）。
	home := os.Getenv("USERPROFILE")
	dbDir := filepath.Join(home, ".zcode", "v2")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dbDir, "tasks-index.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE off_peak_tasks(
		off_peak_task_id TEXT PRIMARY KEY, session_id TEXT, status TEXT,
		started_at INTEGER, updated_at INTEGER, prompt TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`INSERT INTO off_peak_tasks(off_peak_task_id, session_id, status, started_at, updated_at)
		 VALUES('opt_ticket_1', 's-offpeak-m1', 'running', ?, ?)`,
		time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	payload := func(sid string) string {
		return `{"tool_name":"Write","tool_input":{"file_path":"/e/out/x.txt","content":"hi"},"session_id":"` + sid + `","cwd":"` + proj + `"}`
	}
	// 票命中：ask 折 deny（exit 2 + 闲时文案）。
	var out, errBuf bytes.Buffer
	code := guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(payload("s-offpeak-m1")),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 2 || !strings.Contains(errBuf.String(), "闲时任务禁止写入") {
		t.Fatalf("offPeak 票命中应折 deny+闲时文案：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	// 分流：无票会话同输入走正常 ask（exit 0+ask JSON）。
	out.Reset()
	errBuf.Reset()
	code = guardRun(
		[]string{"--data", data, "--dir", proj},
		strings.NewReader(payload("s-normal-m1")),
		&out, &errBuf, guard.AnalyzeSession,
	)
	if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
		t.Fatalf("无票会话同输入应正常 ask：code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
}

// TestGuardRunMultiEditNotebookEdit 修 7 B3：guardRun 工具名分流此前缺
// MultiEdit/NotebookEdit（ZCode 真实工具），default→allowOut 双绕——项目外
// 写与密钥内容全漏。补 MultiEdit（file_path+edits[]）与 NotebookEdit
// （notebook_path+new_source）后：项目外 → ask（主会话三策）；真形态密钥
// （项目内）→ R-secret deny（tester B3 实证面）。
func TestGuardRunMultiEditNotebookEdit(t *testing.T) {
	proj, data := guardTestEnv(t)
	fake := "sk-" + "ab12cd34ef56gh78ij90kl12"

	cases := []struct {
		name  string
		stdin string
		want  int
		dec   string
	}{
		{"MultiEdit 项目外 → ask", `{"tool_name":"MultiEdit","tool_input":{"file_path":"E:/outside/x.txt","edits":[{"old_string":"a","new_string":"b"}]},"cwd":"` + proj + `"}`, 0, "ask"},
		{"MultiEdit edits 密钥项目内 → deny", `{"tool_name":"MultiEdit","tool_input":{"file_path":"` + proj + `/a.go","edits":[{"old_string":"a","new_string":"key=` + fake + `"}]},"cwd":"` + proj + `"}`, 2, ""},
		{"NotebookEdit 项目外 → ask", `{"tool_name":"NotebookEdit","tool_input":{"notebook_path":"E:/outside/n.ipynb","new_source":"x"},"cwd":"` + proj + `"}`, 0, "ask"},
		{"NotebookEdit new_source 密钥项目内 → deny", `{"tool_name":"NotebookEdit","tool_input":{"notebook_path":"` + proj + `/n.ipynb","new_source":"key=` + fake + `"},"cwd":"` + proj + `"}`, 2, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := guardRun([]string{"--data", data, "--dir", proj}, strings.NewReader(tc.stdin),
				&out, &errBuf, guard.AnalyzeSession)
			if code != tc.want {
				t.Fatalf("exit=%d want=%d（out=%q err=%q）", code, tc.want, out.String(), errBuf.String())
			}
			if tc.dec != "" && !strings.Contains(out.String(), `"permissionDecision":"`+tc.dec+`"`) {
				t.Fatalf("应 %s JSON：%q err=%q", tc.dec, out.String(), errBuf.String())
			}
			if tc.want == 2 && !strings.Contains(errBuf.String()+out.String(), "secret/") {
				t.Fatalf("密钥面应 R-secret 拒绝：out=%q err=%q", out.String(), errBuf.String())
			}
		})
	}
}
