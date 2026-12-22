package subagentguard

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestParseBackgroundLaunch 纯解析（保留原覆盖并扩到多 marker/灵活
// run_in_background/大小写与空白变体）：合法后台 Bash、artifactPath 回退、
// 非后台/非 tool 跳过、坏 JSON 报错、无 exec id 跳过。
func TestParseBackgroundLaunch(t *testing.T) {
	const execID = "exec_487defca-fdd9-4a80-99be-248803b32e66"
	valid := `{"type":"tool","tool":"Bash","state":{"status":"completed",` +
		`"input":{"command":"go test ./...","description":"全仓测试","run_in_background":true},` +
		`"output":"Command running in background with ID: ` + execID +
		`. Output is being written to: /tmp/bg-1.output. You will be notified when it completes."}}`

	got, err := ParseBackgroundLaunches("sess_sub", valid, 2000)
	if err != nil || len(got) != 1 {
		t.Fatalf("合法后台 part 应解析成功: n=%d err=%v", len(got), err)
	}
	l := got[0]
	if l.SessionID != "sess_sub" || l.ExecID != execID || l.LaunchMs != 2000 {
		t.Fatalf("基础字段不符: %+v", l)
	}
	if l.Command != "go test ./..." || l.Description != "全仓测试" {
		t.Fatalf("命令/描述不符: %+v", l)
	}
	if l.OutputFile != "/tmp/bg-1.output" {
		t.Fatalf("输出文件提取不符: %q", l.OutputFile)
	}

	// 仅 metadata.serialization.artifactPath（output 无输出文件提示）。
	artifact := `{"type":"tool","tool":"Bash","state":{"input":{"command":"sleep 1","run_in_background":true},` +
		`"output":"Command running in background with ID: ` + execID + `.","metadata":{"serialization":{"artifactPath":"C:\\\\tmp\\\\bg-2.output"}}}}`
	got, err = ParseBackgroundLaunches("sess_sub", artifact, 3000)
	if err != nil || len(got) != 1 {
		t.Fatalf("artifactPath 形态应解析成功: n=%d err=%v", len(got), err)
	}
	if got[0].OutputFile != `C:\\tmp\\bg-2.output` {
		t.Fatalf("artifactPath 提取不符: %q", got[0].OutputFile)
	}

	// run_in_background=false → 非目标。
	noBg := `{"type":"tool","tool":"Bash","state":{"input":{"command":"ls","run_in_background":false},` +
		`"output":"Command running in background with ID: ` + execID + `. Output is being written to: /tmp/x."}}`
	if got, err := ParseBackgroundLaunches("sess_sub", noBg, 1); len(got) != 0 || err != nil {
		t.Fatalf("run_in_background=false 应跳过: n=%d err=%v", len(got), err)
	}

	// 合法 JSON 但非布尔 true（"true"/1/"yes"）→ 跳过不报错（不 fail-open 整轮）。
	for _, badVal := range []string{`"true"`, `1`, `"yes"`, `null`} {
		nonBool := `{"type":"tool","tool":"Bash","state":{"input":{"run_in_background":` + badVal + `},` +
			`"output":"Command running in background with ID: ` + execID + `."}}`
		if got, err := ParseBackgroundLaunches("sess_sub", nonBool, 1); len(got) != 0 || err != nil {
			t.Fatalf("run_in_background=%s 应静默跳过: n=%d err=%v", badVal, len(got), err)
		}
	}

	// 非 tool 类型 → 跳过。
	textPart := `{"type":"text","text":"Command running in background with ID: ` + execID + `"}`
	if got, err := ParseBackgroundLaunches("sess_sub", textPart, 1); len(got) != 0 || err != nil {
		t.Fatalf("非 tool part 应跳过: n=%d err=%v", len(got), err)
	}

	// 坏 JSON → 报错（调用方 fail-open）。
	if _, err := ParseBackgroundLaunches("sess_sub", `{"type":"tool"`, 1); err == nil {
		t.Fatal("坏 JSON 应返回错误")
	}
	// 合法 JSON 但顶层非对象 → 跳过不报错。
	if got, err := ParseBackgroundLaunches("sess_sub", `[1,2,3]`, 1); len(got) != 0 || err != nil {
		t.Fatalf("顶层非对象应跳过: n=%d err=%v", len(got), err)
	}

	// output 缺 exec id → 跳过。
	noExec := `{"type":"tool","tool":"Bash","state":{"input":{"run_in_background":true},` +
		`"output":"Command running in background with ID: not-an-id"}}`
	if got, err := ParseBackgroundLaunches("sess_sub", noExec, 1); len(got) != 0 || err != nil {
		t.Fatalf("无 exec id 应跳过: n=%d err=%v", len(got), err)
	}
}

// TestParseBackgroundLaunchVariants marker 健壮性：小写/双空格/tab/大写
// 十六进制完整 id；一个 part 多个 marker 返回多个 launch；重复 marker 去重。
func TestParseBackgroundLaunchVariants(t *testing.T) {
	const upperID = "exec_ABCDEF01-2345-6789-ABCD-EF0123456789"
	variants := []string{
		"command running in background with id: " + upperID,
		"Command  running  in  background  with  ID:  " + upperID,
		"COMMAND\trunning\tin\tbackground\twith\tid:\t" + upperID,
	}
	for _, out := range variants {
		data := mustJSON(t, map[string]any{
			"type": "tool", "tool": "Bash",
			"state": map[string]any{
				"input":  map[string]any{"command": "echo hi", "run_in_background": true},
				"output": out + ". Output is being written to: /tmp/upper.log. You will be notified.",
			},
		})
		got, err := ParseBackgroundLaunches("sess_sub", data, 100)
		if err != nil || len(got) != 1 || got[0].ExecID != upperID {
			t.Fatalf("变体 %q 应提取 %s: got=%+v err=%v", out, upperID, got, err)
		}
		if got[0].OutputFile != "/tmp/upper.log" {
			t.Fatalf("变体输出文件不符: %q", got[0].OutputFile)
		}
	}

	// 同一 output 两个 marker：返回两个 launch，路径按各自段落提取。
	const id1 = "exec_11111111-1111-1111-1111-111111111111"
	const id2 = "exec_22222222-2222-2222-2222-222222222222"
	out := "Command running in background with ID: " + id1 +
		". Output is being written to: /tmp/one.log. You will be notified. " +
		"Command running in background with ID: " + id2 +
		". Output is being written to: /tmp/two.log. You will be notified."
	data := mustJSON(t, map[string]any{
		"type": "tool", "tool": "Bash",
		"state": map[string]any{
			"input":  map[string]any{"command": "two bgs", "run_in_background": true},
			"output": out,
		},
	})
	got, err := ParseBackgroundLaunches("sess_sub", data, 100)
	if err != nil || len(got) != 2 {
		t.Fatalf("多 marker 应返回 2 个 launch: n=%d err=%v", len(got), err)
	}
	if got[0].ExecID != id1 || got[0].OutputFile != "/tmp/one.log" {
		t.Fatalf("第一 marker 解析不符: %+v", got[0])
	}
	if got[1].ExecID != id2 || got[1].OutputFile != "/tmp/two.log" {
		t.Fatalf("第二 marker 解析不符: %+v", got[1])
	}
	// 重复同 id 去重。
	dup := out + " Command running in background with ID: " + id1 + "."
	dataDup := mustJSON(t, map[string]any{
		"type": "tool", "tool": "Bash",
		"state": map[string]any{
			"input":  map[string]any{"run_in_background": true},
			"output": dup,
		},
	})
	got, err = ParseBackgroundLaunches("sess_sub", dataDup, 100)
	if err != nil || len(got) != 2 {
		t.Fatalf("重复 marker 应按 exec id 去重为 2 个: n=%d err=%v", len(got), err)
	}
}

// TestStrictNotificationParsing 严格通知解析：只认 task_notification 开头
// 的 inputPresentation + metadata.originMeta.workId；普通正文/summary.body
// 含 exec id 不认；backgroundNotification 只认 taskId/originMeta.workId。
func TestStrictNotificationParsing(t *testing.T) {
	const execID = "exec_3c0b0d37-fea3-4f49-ba49-93a201cade4d"
	msgCases := []struct {
		name string
		data string
		want string
	}{
		{
			name: "顶层 inputPresentation task_notification_steer",
			data: `{"inputPresentation":"task_notification_steer","metadata":{"originMeta":{"workId":"` + execID + `","backgroundSource":"bash"}}}`,
			want: execID,
		},
		{
			name: "metadata.inputPresentation task_notification",
			data: `{"metadata":{"inputPresentation":"task_notification","originMeta":{"workId":"` + execID + `"}}}`,
			want: execID,
		},
		{
			name: "普通正文含 exec id",
			data: `{"role":"assistant","parts":[{"type":"text","text":"结果 ` + execID + ` 已完成"}]}`,
			want: "",
		},
		{
			name: "summary.body 含 exec id",
			data: `{"summary":{"body":"总结 ` + execID + `"},"metadata":{"originMeta":{"workId":"` + execID + `"}}}`,
			want: "",
		},
		{
			name: "inputPresentation 非字符串",
			data: `{"inputPresentation":123,"metadata":{"originMeta":{"workId":"` + execID + `"}}}`,
			want: "",
		},
		{
			name: "workId 缺失",
			data: `{"inputPresentation":"task_notification","metadata":{"originMeta":{}}}`,
			want: "",
		},
		{
			name: "坏 JSON",
			data: `{"inputPresentation":"task_notification","metadata":`,
			want: "",
		},
	}
	for _, c := range msgCases {
		t.Run("message/"+c.name, func(t *testing.T) {
			got, ok := ParseTaskNotificationMessage(c.data)
			if c.want == "" {
				if ok || got != "" {
					t.Fatalf("应不认作严格通知: got=%q ok=%v", got, ok)
				}
				return
			}
			if !ok || got != c.want {
				t.Fatalf("应解析出 %q: got=%q ok=%v", c.want, got, ok)
			}
		})
	}

	inputCases := []struct {
		name    string
		payload string
		want    []string
	}{
		{
			name:    "taskId+originMeta.workId",
			payload: `{"text":"任务 <task-id>` + execID + `</task-id> 已完成","taskId":"` + execID + `","originMeta":{"workId":"` + execID + `"}}`,
			want:    []string{execID},
		},
		{
			name:    "仅 originMeta.workId",
			payload: `{"text":"done","originMeta":{"workId":"` + execID + `"}}`,
			want:    []string{execID},
		},
		{
			name:    "仅 taskId",
			payload: `{"text":"done","taskId":"` + execID + `"}`,
			want:    []string{execID},
		},
		{
			name:    "仅文本含 exec id 不算",
			payload: `{"text":"` + execID + ` 完成"}`,
			want:    nil,
		},
		{
			name:    "字段类型不符不算",
			payload: `{"taskId":123,"originMeta":{"workId":456}}`,
			want:    nil,
		},
		{
			name:    "坏 JSON",
			payload: `{"taskId":`,
			want:    nil,
		},
	}
	for _, c := range inputCases {
		t.Run("input/"+c.name, func(t *testing.T) {
			got := ParseBackgroundNotification(c.payload)
			if len(got) != len(c.want) {
				t.Fatalf("ids=%v want=%v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("ids=%v want=%v", got, c.want)
				}
			}
		})
	}
}

// TestIsResolvedTiming 已解决判定：message 严格晚于启动、session_input
// 不早于启动、exec id 精确相等。
func TestIsResolvedTiming(t *testing.T) {
	const execID = "exec_3c0b0d37-fea3-4f49-ba49-93a201cade4d"
	launch := BackgroundLaunch{ExecID: execID, LaunchMs: 2000}

	if IsResolved(launch, nil, nil) {
		t.Fatal("无通知不应解决")
	}
	if IsResolved(launch, []TimedExec{{TimeMs: 2000, ExecID: execID}}, nil) {
		t.Fatal("message 与启动同毫秒不应解决（要求严格晚于）")
	}
	if !IsResolved(launch, []TimedExec{{TimeMs: 2001, ExecID: execID}}, nil) {
		t.Fatal("message 晚于启动应解决")
	}
	if IsResolved(launch, nil, []TimedExec{{TimeMs: 1999, ExecID: execID}}) {
		t.Fatal("session_input 早于启动不应解决")
	}
	if !IsResolved(launch, nil, []TimedExec{{TimeMs: 2000, ExecID: execID}}) {
		t.Fatal("session_input 与启动同毫秒应解决（>=）")
	}
	if IsResolved(launch, []TimedExec{{TimeMs: 3000, ExecID: "exec_other"}}, nil) {
		t.Fatal("其它 exec id 不应解决")
	}
}

// TestFormatReasonTruncation 文案边界：空列表空串；含必需关键词/动作、
// 最多 5 条、≤2000 rune、非法 UTF-8 输入输出仍合法；5000 rune 超长
// session id 截断后首条仍含完整 exec id。
func TestFormatReasonTruncation(t *testing.T) {
	if got := FormatReason(nil); got != "" {
		t.Fatalf("空列表应返回空串: %q", got)
	}
	items := make([]BackgroundLaunch, 0, 8)
	for i := 0; i < 8; i++ {
		items = append(items, BackgroundLaunch{
			SessionID:  "sess_sub",
			ExecID:     "exec_" + strings.Repeat("ab", i+1),
			Command:    strings.Repeat("长命令", 100) + string([]byte{0xff, 0xfe}),
			OutputFile: "/tmp/" + strings.Repeat("p", 500),
			LaunchMs:   int64(1000 + i),
		})
	}
	reason := FormatReason(items)
	if !utf8.ValidString(reason) {
		t.Fatal("reason 应为合法 UTF-8")
	}
	if n := utf8.RuneCountInString(reason); n > maxReasonRunes {
		t.Fatalf("reason rune 数 %d 超上限 %d", n, maxReasonRunes)
	}
	for _, want := range []string{"子代理", "Stop 拦截", "不要结束回合", "mcp__zb__wait", "Read 输出文件"} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason 缺关键词 %q: %s", want, reason)
		}
	}
	if n := strings.Count(reason, "未决后台命令"); n > maxListed || n == 0 {
		t.Fatalf("应列出 1..%d 条，实得 %d: %s", maxListed, n, reason)
	}
	if strings.Contains(reason, strings.Repeat("长命令", 100)) {
		t.Fatal("超长命令应被截断")
	}

	// 5000 rune session id：字段级截断，首条完整含 exec id 且总长仍受控。
	const execID = "exec_487defca-fdd9-4a80-99be-248803b32e66"
	huge := FormatReason([]BackgroundLaunch{{
		SessionID:  strings.Repeat("s", 5000),
		ExecID:     execID,
		Command:    "go test ./...",
		OutputFile: "/tmp/out.log",
		LaunchMs:   1,
	}})
	if !utf8.ValidString(huge) {
		t.Fatal("超长 session id 下 reason 应为合法 UTF-8")
	}
	if n := utf8.RuneCountInString(huge); n > maxReasonRunes {
		t.Fatalf("超长 session id 下 reason %d rune 超上限 %d", n, maxReasonRunes)
	}
	if !strings.Contains(huge, execID) || !strings.Contains(huge, "mcp__zb__wait") {
		t.Fatalf("首条应保留完整 exec id 与动作指令: %s", huge)
	}
	if strings.Contains(huge, strings.Repeat("s", 5000)) {
		t.Fatal("超长 session id 应被截断")
	}
}
