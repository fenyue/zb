// posttool_failure_test.go：PostToolUseFailure 分流（2026-11-26）。失败载荷
// 形态取自 ZCode 本体（zcode.cjs createCompatibleHookStdin）：工具失败事件
// 只带 error（字符串）/error_details（{message,type}）与 tool_name/
// tool_input，无 tool_response。断言面：①事件判定与 hint 匹配面副本；
// ②分发（记录器注入：成功载荷六调用全到且保序、失败载荷只到 hint+stale）；
// ③端到端真实源（hint 命中注入+留痕 / 台账与宿主事件零副作用）；④steer/
// stale/delivery 三源对失败载荷的源内行为（取舍依据）。全假根，零真实环境
// （生产源的端到端用例一律不带 session_id——steer/stale 无会话键即静默）。
package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
	"zb/internal/stale"
	"zb/internal/steer"
)

// failureEditErr Edit 锚点失效的真实错误文本（ZCode db tool_usage 实弹形态）。
const failureEditErr = `String to replace not found in file. String: "old`

// TestHintResponseTextEditLikeFallback Edit/Write 成功对象响应不兜底
// （12-06 审计 A3：originalFile 等全文字段进 8KB 匹配窗=31.5% hint 误命中
// 源）；其他工具对象响应兜底行为不变；失败 string 响应与 content 数组通道
// 两态都不受影响。
func TestHintResponseTextEditLikeFallback(t *testing.T) {
	editOK := `{"filePath":"a.go","originalFile":"package a\n// gbk 乱码样本 not been read yet","oldString":"x","newString":"y","structuredPatch":[]}`
	otherOK := `{"customField":"gbk not been read yet"}`
	cases := []struct {
		name      string
		resp      string
		tool      string
		wantSub   string
		wantEmpty bool
	}{
		{"Edit 成功对象不兜底", editOK, "Edit", "", true},
		{"小写 write 同门控", editOK, "write", "", true},
		{"Edit 失败 string 不受影响", `"has been modified since read."`, "Edit", "has been modified", false},
		{"其他工具对象仍兜底", otherOK, "Bash", "gbk", false},
		{"Edit 对象 content 数组通道保留", `{"content":[{"type":"text","text":"真实提示文本"}]}`, "Edit", "真实提示文本", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := hintResponseText(json.RawMessage(c.resp), c.tool)
			if c.wantEmpty {
				if got != "" {
					t.Fatalf("应返回空，得 %q", got)
				}
				return
			}
			if !strings.Contains(got, c.wantSub) {
				t.Fatalf("应含 %q，得 %q", c.wantSub, got)
			}
		})
	}
}

// failurePayload 失败载荷构造（sessionID 空=不带键）。键序与 camelCase 展开
// 细节无关紧要——分流只认 hook_event_name 与 error/error_details。
func failurePayload(sessionID string) string {
	sid := ""
	if sessionID != "" {
		sid = `,"session_id":"` + sessionID + `"`
	}
	return `{"hook_event_name":"PostToolUseFailure","tool_name":"Edit","cwd":"F:/proj"` + sid +
		`,"tool_input":{"file_path":"F:/proj/a.go"},"error":` + mustJSON(failureEditErr) +
		`,"error_details":{"message":` + mustJSON(failureEditErr) + `,"type":"tool_execution_failed"}}`
}

func mustJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestToolFailed(t *testing.T) {
	yes := map[string]string{
		"失败事件": failurePayload("sess-dg"),
		"仅事件键": `{"hook_event_name":"PostToolUseFailure"}`,
	}
	for name, in := range yes {
		if !toolFailed([]byte(in)) {
			t.Fatalf("%s：应判为失败载荷，得 false（%s）", name, in)
		}
	}
	no := map[string]string{
		"成功事件":      `{"hook_event_name":"PostToolUse","tool_name":"Edit"}`,
		"无事件键":      `{"tool_name":"Edit"}`,
		"空载荷":       ``,
		"畸形 JSON":   `{broken`,
		"仅 camel 键": `{"hookEventName":"PostToolUseFailure"}`,
		"事件类型非字符串":  `{"hook_event_name":1}`,
	}
	for name, in := range no {
		if toolFailed([]byte(in)) {
			t.Fatalf("%s：不应判为失败载荷（%s）", name, in)
		}
	}
}

// TestFailureHintPayload hint 匹配面副本：取材序与原样返回边界。断言经
// hintRun 的真实读法（hintResponseText(tool_response)）回读错误文本，其余
// 键语义原样保留。
func TestFailureHintPayload(t *testing.T) {
	cases := []struct {
		name       string
		in         string
		wantResp   string // 期望 tool_response 回读值
		wantChange bool   // false=应原样返回
	}{
		{"error 字符串优先",
			`{"hook_event_name":"PostToolUseFailure","tool_name":"Edit","tool_input":{"file_path":"a.go"},"error":"has been modified since read.","error_details":{"message":"DETAIL","type":"x"}}`,
			"has been modified since read.", true},
		{"error 空串→error_details.message",
			`{"error":"","error_details":{"message":"String to replace not found in file.","type":"tool_execution_failed"}}`,
			"String to replace not found in file.", true},
		{"error 为对象→error_details.message",
			`{"error":{"message":"OBJ"},"error_details":{"message":"DET","type":"t"}}`,
			"DET", true},
		{"error_details 无 message→整体 JSON",
			`{"error":null,"error_details":{"code":7}}`,
			`{"code":7}`, true},
		{"全空→原样", `{"hook_event_name":"PostToolUseFailure","tool_name":"Edit"}`, "", false},
		{"畸形→原样", `{broken`, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := failureHintPayload([]byte(c.in))
			if !c.wantChange {
				if string(got) != c.in {
					t.Fatalf("应原样返回，得 %q", got)
				}
				return
			}
			var m map[string]json.RawMessage
			if err := json.Unmarshal(got, &m); err != nil {
				t.Fatalf("副本应为合法 JSON: %v（%q）", err, got)
			}
			if hintResponseText(m["tool_response"], "Edit") != c.wantResp {
				t.Fatalf("tool_response 回读应 %q，得 %q", c.wantResp, hintResponseText(m["tool_response"], "Edit"))
			}
			var orig map[string]any
			if err := json.Unmarshal([]byte(c.in), &orig); err != nil {
				t.Fatal(err)
			}
			delete(orig, "tool_response")
			var back map[string]any
			if err := json.Unmarshal(got, &back); err != nil {
				t.Fatal(err)
			}
			delete(back, "tool_response")
			if !reflect.DeepEqual(orig, back) {
				t.Fatalf("其余键应语义原样保留:\n原 %v\n得 %v", orig, back)
			}
		})
	}
}

// TestPosttoolFailureDispatch 分发断言（记录器）：成功载荷六调用全到且保
// host→ledger→steer→hint→delivery→stale 序、各源收到的都是原载荷；Bash
// git commit 成功载荷在 stale 之后多调 sensitive（第五源）；失败载荷只有
// hint 与 stale 被调——hint 收到的是带 tool_response 的副本，stale 收到
// 原载荷。
func TestPosttoolFailureDispatch(t *testing.T) {
	type call struct{ name, stdin string }
	recorder := func(calls *[]call) posttoolSrcs {
		viaStdin := func(name string) func(stdin io.Reader, stdout io.Writer) int {
			return func(stdin io.Reader, stdout io.Writer) int {
				b, err := io.ReadAll(stdin)
				if err != nil {
					t.Errorf("%s: read stdin: %v", name, err)
				}
				*calls = append(*calls, call{name, string(b)})
				return 0
			}
		}
		return posttoolSrcs{
			host: func(raw []byte, _ string, _ io.Writer) {
				*calls = append(*calls, call{"host", string(raw)})
			},
			ledger: func(raw []byte, _ string, _ io.Writer, _ time.Time) {
				*calls = append(*calls, call{"ledger", string(raw)})
			},
			steer: viaStdin("steer"),
			hint:  func(_ []string, stdin io.Reader, stdout io.Writer) int { return viaStdin("hint")(stdin, stdout) },
			knownIssue: func(_ []string, stdin io.Reader, stdout io.Writer) int {
				return viaStdin("knownIssue")(stdin, stdout)
			},
			delivery: func(stdin io.Reader, stdout io.Writer, _, _ string, _ time.Time) int {
				return viaStdin("delivery")(stdin, stdout)
			},
			stale: func(_ []string, stdin io.Reader, stdout io.Writer) int { return viaStdin("stale")(stdin, stdout) },
			sensitive: func(raw []byte, _ io.Writer, _ string) int {
				*calls = append(*calls, call{"sensitive", string(raw)})
				return 0
			},
		}
	}
	names := func(calls []call) string {
		ss := make([]string, 0, len(calls))
		for _, c := range calls {
			ss = append(ss, c.name)
		}
		return strings.Join(ss, ",")
	}
	data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
	success := `{"hook_event_name":"PostToolUse","session_id":"sess-dg","tool_name":"Edit","cwd":"F:/proj","tool_response":"ok"}`

	// 成功载荷：六调用全到、保序、各收原载荷。
	var calls []call
	var out bytes.Buffer
	if code := posttoolRunWith(recorder(&calls), []string{"--data", data}, strings.NewReader(success), &out); code != 0 {
		t.Fatalf("成功载荷恒 exit 0，得 %d", code)
	}
	if want := "host,ledger,steer,hint,delivery,stale"; names(calls) != want {
		t.Fatalf("成功载荷调用序应 %q，得 %q", want, names(calls))
	}
	for _, c := range calls {
		if c.stdin != success {
			t.Fatalf("成功载荷下 %s 应收到原载荷，得 %q", c.name, c.stdin)
		}
	}

	// 失败载荷：hint、knownIssue 与 stale（knownIssue 在 hint 之后）。
	failed := failurePayload("sess-dg")
	calls = nil
	out.Reset()
	if code := posttoolRunWith(recorder(&calls), []string{"--data", data}, strings.NewReader(failed), &out); code != 0 {
		t.Fatalf("失败载荷恒 exit 0，得 %d", code)
	}
	if want := "hint,knownIssue,stale"; names(calls) != want {
		t.Fatalf("失败载荷应调 hint、knownIssue 与 stale，得 %q", names(calls))
	}
	var hintIn map[string]json.RawMessage
	if err := json.Unmarshal([]byte(calls[0].stdin), &hintIn); err != nil {
		t.Fatalf("hint 收到的应为合法 JSON: %v", err)
	}
	if got := hintResponseText(hintIn["tool_response"], "Edit"); got != failureEditErr {
		t.Fatalf("hint 应收到错误文本合成的 tool_response，得 %q", got)
	}
	if string(hintIn["hook_event_name"]) != `"PostToolUseFailure"` {
		t.Fatalf("副本应保留原事件键，得 %s", hintIn["hook_event_name"])
	}
	if calls[1].stdin != failed {
		t.Fatalf("knownIssue 应收到原失败载荷，得 %q", calls[1].stdin)
	}
	if calls[2].stdin != failed {
		t.Fatalf("stale 应收到原失败载荷，得 %q", calls[2].stdin)
	}
	if out.Len() != 0 {
		t.Fatalf("记录器不产出时应零输出，得 %q", out.String())
	}

	// 成功载荷 Bash git commit：sensitive 第五源在 stale 之后被调用（dual 非
	// Agent/Task 不进入），即聚合输出前的最后一段。
	commitPayload := `{"hook_event_name":"PostToolUse","session_id":"sess-dg","tool_name":"Bash","cwd":"F:/proj","tool_input":{"command":"git commit -m x"},"tool_response":"[main abc] x"}`
	calls = nil
	out.Reset()
	if code := posttoolRunWith(recorder(&calls), []string{"--data", data}, strings.NewReader(commitPayload), &out); code != 0 {
		t.Fatalf("成功载荷恒 exit 0，得 %d", code)
	}
	if want := "host,ledger,steer,hint,delivery,stale,sensitive"; names(calls) != want {
		t.Fatalf("Bash commit 载荷调用序应 %q，得 %q", want, names(calls))
	}
	if calls[len(calls)-1].stdin != commitPayload {
		t.Fatalf("sensitive 应收到原载荷，得 %q", calls[len(calls)-1].stdin)
	}
	if out.Len() != 0 {
		t.Fatalf("记录器不产出时应零输出，得 %q", out.String())
	}
}

// TestPosttoolFailureHintInjected 端到端（真实 hint 源）：失败载荷经合成
// 后命中响应面规则 → 单行注入 + guard-hits 留痕一行；对照组把同一失败
// 载荷直接喂 hintRun（不经合成）不命中——合成是失败面提示的必要条件。
func TestPosttoolFailureHintInjected(t *testing.T) {
	newRoot := func() string {
		t.Helper()
		data := filepath.ToSlash(filepath.Join(t.TempDir(), "db"))
		if err := os.MkdirAll(data, 0o755); err != nil {
			t.Fatal(err)
		}
		rf := guard.RulesFile{
			Version: 1,
			Hints: []guard.Hint{
				{ID: "H-005", Signature: "String to replace not found", Context: "Edit 锚点失效：先 Read 目标窗口核对锚点。", Enabled: true, Tool: "Edit"},
			},
		}
		if err := guard.SaveRules(filepath.Dir(data), rf); err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := newRoot()
	var out bytes.Buffer
	if code := posttoolRun([]string{"--data", data}, strings.NewReader(failurePayload("")), &out); code != 0 {
		t.Fatalf("失败载荷恒 exit 0，得 %d", code)
	}
	hintRunOutput(t, &out, "Edit 锚点失效：先 Read 目标窗口核对锚点。")
	hits, err := os.ReadFile(filepath.Join(filepath.Dir(data), guard.HitsFile))
	if err != nil {
		t.Fatalf("失败面命中应留痕: %v", err)
	}
	if n := strings.Count(strings.TrimSpace(string(hits)), "\n") + 1; n != 1 {
		t.Fatalf("留痕应恰一行，得 %d 行:\n%s", n, hits)
	}
	if !strings.Contains(string(hits), "H-005") || !strings.Contains(string(hits), "String to replace not found") {
		t.Fatalf("留痕应含规则 ID 与命中面（错误文本）:\n%s", hits)
	}

	var raw bytes.Buffer
	data2 := newRoot()
	if code := hintRun([]string{"--data", data2}, strings.NewReader(failurePayload("")), &raw); code != 0 || raw.Len() != 0 {
		t.Fatalf("对照组：不经合成的失败载荷无 tool_response，不应命中（code=%d out=%q）", code, raw.String())
	}
}

// TestPosttoolFailureLedgerNotRecorded 端到端（真实台账源）：失败的 deploy
// 与失败的 commit 都不入账；对照的成功形态（同命令、response 无 FAIL/
// ERROR）照常入账——证明零新增来自分流跳过而非夹具失效。
func TestPosttoolFailureLedgerNotRecorded(t *testing.T) {
	dataDir, repo := newLedgerGitRepo(t, "sess-f")
	repoJSON := strings.ReplaceAll(filepath.ToSlash(repo), `/`, `/`)
	mk := func(event, tail string) string {
		return `{"hook_event_name":"` + event + `","tool_name":"Bash","cwd":"` + repoJSON + `"` + tail + `}`
	}
	deployCmd := `,"tool_input":{"command":"bash scripts/deploy-e.cmd"}`
	var out bytes.Buffer

	// 失败的 deploy：无 tool_response，error 文本不含 FAIL/ERROR——若误走
	// recordLedgerCommit 会被当成成功部署入账。
	if code := posttoolRun([]string{"--data", dataDir},
		strings.NewReader(mk("PostToolUseFailure", deployCmd+`,"error":"deploy aborted: exe missing"`)), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir, repo); len(kinds) != 1 {
		t.Fatalf("失败的 deploy 不应入账，实得 %v", kinds)
	}

	// 失败的 commit：窗内恰有一笔他处产生的未入账提交，误走留痕会把它记
	// 到本次调用名下。
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, nil, "add", ".")
	gitIn(t, repo, nil, "commit", "-q", "-m", "second")
	if code := posttoolRun([]string{"--data", dataDir},
		strings.NewReader(mk("PostToolUseFailure", `,"tool_input":{"command":"git commit -m second"},"error":"nothing to commit"`)), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir, repo); len(kinds) != 1 {
		t.Fatalf("失败的 commit 不应入账，实得 %v", kinds)
	}

	// 对照（独立夹具）：成功形态照常入账——证明零新增来自分流跳过而非夹具
	// 或载荷构造失效。独立夹具让对照不背前两段的 git 状态；对照段依赖真实
	// git（recordLedgerCommit 重执行 git log 取权威值），机器高负载下 git 偶发
	// 失败会让它不入账——届时把捕获的 stderr 一并打出便于判别。
	dataDir2, repo2 := newLedgerGitRepo(t, "sess-f")
	payload := `{"hook_event_name":"PostToolUse","tool_name":"Bash","cwd":"` + filepath.ToSlash(repo2) + `"` +
		deployCmd + `,"tool_response":"deploy done 8 PASS"}`
	code := 0
	stderr := captureStderr(t, func() {
		code = posttoolRun([]string{"--data", dataDir2}, strings.NewReader(payload), &out)
	})
	if code != 0 {
		t.Fatalf("code=%d", code)
	}
	if kinds := ledgerEventKinds(t, dataDir2, repo2); len(kinds) != 2 {
		t.Fatalf("成功形态的 deploy 应入账（对照），实得 %v\nstderr:\n%s", kinds, stderr)
	}
}

// TestPosttoolFailureHostEventNotRecorded 端到端（真实宿主事件源）：失败的
// RenameSession 不留痕——rename 的 sid 取自 tool_input（不看执行结果），
// 不分流会把一次失败的改名记成事实；成功形态照常留痕。
func TestPosttoolFailureHostEventNotRecorded(t *testing.T) {
	data := posttoolFixture(t)
	hostFile := filepath.Join(filepath.Dir(data), "host-subsessions.jsonl")
	rename := func(event string) string {
		return `{"hook_event_name":"` + event + `","tool_name":"RenameSession","cwd":"F:/p","tool_input":{"sessionId":"sess_child","title":"worker"}}`
	}
	var out bytes.Buffer
	if code := posttoolRun([]string{"--data", data}, strings.NewReader(rename("PostToolUseFailure")), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	if _, err := os.Stat(hostFile); !os.IsNotExist(err) {
		t.Fatalf("失败的 RenameSession 不应留痕（stat err=%v）", err)
	}
	if code := posttoolRun([]string{"--data", data}, strings.NewReader(rename("PostToolUse")), &out); code != 0 {
		t.Fatalf("code=%d", code)
	}
	got, err := os.ReadFile(hostFile)
	if err != nil {
		t.Fatalf("成功的 RenameSession 应留痕（对照）: %v", err)
	}
	if !strings.Contains(string(got), "sess_child") || !strings.Contains(string(got), "worker") {
		t.Fatalf("对照留痕内容不符: %s", got)
	}
}

// TestSteerSourceIgnoresFailureEvent steer 源内行为：非 PostToolUse 事件在
// 打开 db/状态文件之前就 exit 0 返回（带 session_id 也零副作用）——posttool
// 失败分支不调它，等价且省一次进程内空转。
func TestSteerSourceIgnoresFailureEvent(t *testing.T) {
	root := t.TempDir()
	statePath := filepath.Join(root, "steer-state.json")
	dbPath := filepath.Join(root, "nope.sqlite")
	var out bytes.Buffer
	if code := steer.Run([]string{"--state", statePath, "--db", dbPath},
		strings.NewReader(failurePayload("sess-dg")), &out); code != 0 || out.Len() != 0 {
		t.Fatalf("steer 对失败事件应 exit 0 零输出，得 code=%d out=%q", code, out.String())
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("steer 对失败事件不应触状态文件（stat err=%v）", err)
	}
}

// TestStaleSourceSameOnFailureEvent stale 源内行为：--event posttool 三轨只
// 读 session_id，不区分事件名——失败载荷与成功载荷同样 exit 0（db 指向
// 不存在的临时路径，三轨静默）。
func TestStaleSourceSameOnFailureEvent(t *testing.T) {
	root := t.TempDir()
	args := []string{"--data", filepath.Join(root, "db"), "--event", "posttool", "--db", filepath.Join(root, "nope.sqlite")}
	success := `{"hook_event_name":"PostToolUse","session_id":"sess-dg","tool_name":"Edit","tool_response":"ok"}`
	for name, in := range map[string]string{"失败载荷": failurePayload("sess-dg"), "成功载荷": success} {
		var out bytes.Buffer
		if code := stale.Run(args, strings.NewReader(in), &out); code != 0 || out.Len() != 0 {
			t.Fatalf("%s：stale 应 exit 0 静默，得 code=%d out=%q", name, code, out.String())
		}
	}
}

// TestDeliveryHintSourceWouldFireOnFailure delivery hint 源内行为：只读
// session_id，失败载荷同样门 A 命中并写节流状态——失败边沿若不跳过，会把
// 30min 节流窗消耗在错误处理时刻（失败分支跳过它的依据）。
func TestDeliveryHintSourceWouldFireOnFailure(t *testing.T) {
	dbPath := newDeliveryDB(t, "给我命令", "命令见上一条消息。")
	statePath := filepath.Join(t.TempDir(), "hint-state.json")
	now := time.Now()
	var first bytes.Buffer
	if code := deliveryHintRun(strings.NewReader(failurePayload("sess-dg")), &first, dbPath, statePath, now); code != 0 || first.Len() == 0 {
		t.Fatalf("失败载荷同样会触发交付提醒（code=%d out=%q）", code, first.String())
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("失败载荷同样会写节流状态: %v", err)
	}
	var second bytes.Buffer
	if code := deliveryHintRun(strings.NewReader(failurePayload("sess-dg")), &second, dbPath, statePath, now.Add(time.Minute)); code != 0 || second.Len() != 0 {
		t.Fatalf("窗内第二次应静默（节流窗确被消耗），得 code=%d out=%q", code, second.String())
	}
}
