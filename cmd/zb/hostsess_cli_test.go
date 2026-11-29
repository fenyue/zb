// 宿主会话留痕与核查测试（2026-11-16，宿主子会话围栏待遇）：
// recordHostSessionEvent 的 create/rename 解析落盘与坏输入 fail-open；
// auditSessionsReport 聚合口径；cmdAuditSessions 恒 exit 0 冒烟。
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zb/internal/guard"
)

// TestRecordHostSessionEvent CreateSession/RenameSession 留痕：create 从
// tool_response.sessionId 定位、extra=prompt 首行截 80；rename 以
// tool_input.sessionId 为聚合键（目标会话，非发起编排的 payload session_id）、
// extra=title；坏 response 与无关工具不炸不写；response 字符串包裹形态走
// 正则兜底。
func TestRecordHostSessionEvent(t *testing.T) {
	root := t.TempDir()
	recordHostSessionEvent([]byte(`{"hook_event_name":"PostToolUse","tool_name":"CreateSession","session_id":"orch-1","cwd":"F:/proj","tool_input":{"prompt":"编码任务：修 guard 白名单\n第二行"},"tool_response":{"success":true,"sessionId":"sess_cdef12345678"}}`), root, nil)
	recordHostSessionEvent([]byte(`{"tool_name":"RenameSession","session_id":"orch-1","tool_input":{"sessionId":"sess_cdef12345678","title":"子代理coder：编码任务"}}`), root, nil)
	evs, err := guard.LoadHostEvents(root)
	if err != nil {
		t.Fatalf("LoadHostEvents: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("期望两行（create+rename），得 %d：%+v", len(evs), evs)
	}
	if evs[0].Event != "create" || evs[0].SessionID != "sess_cdef12345678" || evs[0].Extra != "编码任务：修 guard 白名单" {
		t.Fatalf("create 行不符：%+v", evs[0])
	}
	if evs[1].Event != "rename" || evs[1].SessionID != "sess_cdef12345678" || evs[1].Extra != "子代理coder：编码任务" {
		t.Fatalf("rename 行不符（聚合键须为目标会话）：%+v", evs[1])
	}

	// 坏 response：sid 不可定位→不写不炸，行数不变。
	before := len(evs)
	recordHostSessionEvent([]byte(`{"tool_name":"CreateSession","tool_response":"<html>boom</html>","tool_input":{"prompt":"p"}}`), root, nil)
	if evs2, err := guard.LoadHostEvents(root); err != nil || len(evs2) != before {
		t.Fatalf("坏 response 不应写行：%d → %d (%v)", before, len(evs2), err)
	}
	// 非 CreateSession/RenameSession 工具零写入。
	recordHostSessionEvent([]byte(`{"tool_name":"Bash","tool_input":{"command":"ls"}}`), root, nil)
	if evs3, _ := guard.LoadHostEvents(root); len(evs3) != before {
		t.Fatalf("无关工具不应写行：%d → %d", before, len(evs3))
	}
	// 正则兜底：response 为字符串包裹形态。
	recordHostSessionEvent([]byte(`{"tool_name":"CreateSession","tool_response":"created sess_abcd12345678 ok","tool_input":{"prompt":"p"}}`), root, nil)
	evs4, _ := guard.LoadHostEvents(root)
	if len(evs4) != before+1 || evs4[len(evs4)-1].SessionID != "sess_abcd12345678" {
		t.Fatalf("正则兜底应命中：%+v", evs4)
	}
	// 正则兜底收紧·回显污染（2026-11-16 审计 P1-2）：候选 sid 出现在 prompt
	// 文本中（恶意 prompt 内嵌 sess_<主会话id> 被 tool_response 回显的特征）
	// → 弃用不落注册表（宁漏记不误记，否则主会话被误判宿主子会话）。
	recordHostSessionEvent([]byte(`{"tool_name":"CreateSession","tool_response":"已创建 sess_echo99999ok（见 prompt）","tool_input":{"prompt":"请引用 sess_echo99999ok"}}`), root, nil)
	evs5, _ := guard.LoadHostEvents(root)
	if len(evs5) != len(evs4) {
		t.Fatalf("回显污染候选不应落注册表：%d → %d", len(evs4), len(evs5))
	}
}

// TestAuditSessionsReport 聚合口径：1 会话带「子代理」rename+1 会话无 rename
// → 清单只列未命名（短 id 前 8 字符）、计数 2/1；--days 窗外过滤（days=2 滤掉
// 50h 前的未命名、days=1 全滤）；全命名→0 违规；零事件→「无记录」。
func TestAuditSessionsReport(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.Local)
	events := []guard.HostEvent{
		{Ts: now.Add(-30 * time.Hour), Event: "create", SessionID: "sess_named01aaaa", Extra: "编码任务"},
		{Ts: now.Add(-29 * time.Hour), Event: "rename", SessionID: "sess_named01aaaa", Extra: "子代理coder：编码任务"},
		{Ts: now.Add(-50 * time.Hour), Event: "create", SessionID: "sess_bad02bbbb", Extra: "另一个任务"},
	}
	rep := auditSessionsReport(events, 7, now)
	if !strings.Contains(rep, "sess_bad") || strings.Contains(rep, "sess_nam") {
		t.Fatalf("清单应只列未命名会话：%q", rep)
	}
	if !strings.Contains(rep, "<未命名>") {
		t.Fatalf("无 rename 会话应标 <未命名>：%q", rep)
	}
	if !strings.Contains(rep, "2 会话，1 未按规范命名") {
		t.Fatalf("汇总行不符：%q", rep)
	}
	// 窗外过滤：days=2（窗=48h）滤掉 50h 前的未命名会话。
	if rep := auditSessionsReport(events, 2, now); !strings.Contains(rep, "1 会话，0 未按规范命名") || strings.Contains(rep, "sess_bad") {
		t.Fatalf("days=2 应滤掉窗外未命名会话：%q", rep)
	}
	// days=1（窗=24h）：全部窗外 → 无记录。
	if rep := auditSessionsReport(events, 1, now); !strings.Contains(rep, "无记录") {
		t.Fatalf("全部窗外应无记录：%q", rep)
	}
	// 全部已命名：清单为空、0 违规汇总。
	named := []guard.HostEvent{
		{Ts: now.Add(-time.Hour), Event: "create", SessionID: "sess_alln111111", Extra: "x"},
		{Ts: now.Add(-30 * time.Minute), Event: "rename", SessionID: "sess_alln111111", Extra: "子代理tester：x"},
	}
	if rep := auditSessionsReport(named, 7, now); !strings.Contains(rep, "1 会话，0 未按规范命名") || strings.Contains(rep, "sess_alln") {
		t.Fatalf("全命名汇总不符：%q", rep)
	}
	// 零事件。
	if rep := auditSessionsReport(nil, 7, now); rep != "无记录\n" {
		t.Fatalf("零事件应打印无记录：%q", rep)
	}
}

// TestCmdAuditSessionsSmoke 假根端到端冒烟：写一条 create 事件→cmdAuditSessions
// 读得到且恒 exit 0（核查报告非门禁）。
func TestCmdAuditSessionsSmoke(t *testing.T) {
	data := filepath.Join(t.TempDir(), "db")
	root := filepath.Dir(data)
	if err := guard.AppendHostEvent(root, "create", "sess_smoke00001x", "冒烟"); err != nil {
		t.Fatalf("AppendHostEvent: %v", err)
	}
	if err := cmdAuditSessions([]string{"--data", data, "--days", "7"}); err != nil {
		t.Fatalf("核查命令恒 exit 0，得 err=%v", err)
	}
}

// TestGuardRunHostSubProtectDeny 宿主子会话写 ~/.zcode 记忆区全链（2026-11-16
// e2e 实证路径）：白名单撤销后落入保护名单→DecisionDeny 出口须换宿主专用
// 文案+deny-hostsub 标签（「30 秒批准」通用文案对无人值守子会话是假希望）；
// 主会话同路径白名单豁免 allow 回归。
func TestGuardRunHostSubProtectDeny(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", filepath.Join(t.TempDir(), "tmp"))
	t.Setenv("TMP", filepath.Join(t.TempDir(), "tmp"))
	data := filepath.Join(t.TempDir(), "db")
	root := filepath.Dir(data)
	if err := guard.SaveRules(root, guard.RulesFile{Version: 1,
		AllowPaths: []string{filepath.Join(home, ".zcode") + `\`}}); err != nil {
		t.Fatalf("SaveRules: %v", err)
	}
	if err := guard.AppendHostEvent(root, "create", "sess_hostx00001x", "任务"); err != nil {
		t.Fatalf("AppendHostEvent: %v", err)
	}
	mem := filepath.Join(home, ".zcode", "cli", "memories", "projects", "p", "memory", "x.md")
	proj := t.TempDir()
	stdin := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":"x"},"cwd":%q,"session_id":"sess_hostx00001x"}`, mem, proj)

	var out, errBuf strings.Builder
	code := guardRun([]string{"--data", data, "--dir", proj, "--session", "sess_hostx00001x"},
		strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
	if code != 2 || !strings.Contains(errBuf.String(), "宿主子会话") {
		t.Fatalf("宿主子会话写记忆区应 deny-hostsub 专用文案，code=%d stderr=%.200s", code, errBuf.String())
	}
	hits := filepath.Join(root, guard.HitsFile)
	last := readLastHit(t, hits)
	if last["action"] != "deny-hostsub" {
		t.Fatalf("留痕 action 应为 deny-hostsub，得 %v", last["action"])
	}

	// 主会话（不在注册表）同路径：白名单豁免 allow 回归。
	var out2, errBuf2 strings.Builder
	stdin2 := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":"x"},"cwd":%q,"session_id":"sess_main99999x"}`, mem, proj)
	code2 := guardRun([]string{"--data", data, "--dir", proj, "--session", "sess_main99999x"},
		strings.NewReader(stdin2), &out2, &errBuf2, guard.AnalyzeSession)
	if code2 != 0 || !strings.Contains(out2.String(), `"allow"`) {
		t.Fatalf("主会话写记忆区应 allow，code=%d out=%.200s", code2, out2.String())
	}
}

// TestGuardRunHostSubAskDeny 审计 P1-3：宿主子会话写项目外非保护路径（R-write
// 默认 ask 出口，与 TestGuardRunHostSubProtectDeny 的 ProtectDirs deny 出口
// 互补不重复）→ 无人值守无批准面折 deny：rc=2+宿主专用指引+留痕
// action=deny-hostsub（白名单撤销后翻 ask 的主通道）。
func TestGuardRunHostSubAskDeny(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", "")
	t.Setenv("TEMP", filepath.Join(t.TempDir(), "tmp"))
	t.Setenv("TMP", filepath.Join(t.TempDir(), "tmp"))
	data := filepath.Join(t.TempDir(), "db")
	root := filepath.Dir(data)
	if err := guard.AppendHostEvent(root, "create", "sess_hostask001x", "任务"); err != nil {
		t.Fatalf("AppendHostEvent: %v", err)
	}
	outside := filepath.Join(home, "outside-ask.txt") // 项目外且非 ProtectDirs
	proj := t.TempDir()
	stdin := fmt.Sprintf(`{"tool_name":"Write","tool_input":{"file_path":%q,"content":"x"},"cwd":%q,"session_id":"sess_hostask001x"}`, outside, proj)
	var out, errBuf strings.Builder
	code := guardRun([]string{"--data", data, "--dir", proj, "--session", "sess_hostask001x"},
		strings.NewReader(stdin), &out, &errBuf, guard.AnalyzeSession)
	if code != 2 || !strings.Contains(errBuf.String(), "宿主子会话") {
		t.Fatalf("宿主子会话项目外 ask 应折 deny-hostsub（rc=2），code=%d stderr=%.200s", code, errBuf.String())
	}
	last := readLastHit(t, filepath.Join(root, guard.HitsFile))
	if last["action"] != "deny-hostsub" {
		t.Fatalf("留痕 action 应为 deny-hostsub，得 %v", last["action"])
	}
}

// TestCmdAuditSessionsIOErrorWarn 审计 P2-3：事件文件 IO 错（非 NotExist）
// 降级为报告内 WARN 行+空清单核查，恒 exit 0 不上抛（与 usage 报告命令同口径）。
func TestCmdAuditSessionsIOErrorWarn(t *testing.T) {
	data := filepath.Join(t.TempDir(), "db")
	root := filepath.Dir(data)
	// jsonl 路径用目录占位：ReadFile 必报非 NotExist IO 错（Windows/POSIX 同）。
	if err := os.Mkdir(filepath.Join(root, "host-subsessions.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := cmdAuditSessions([]string{"--data", data, "--days", "7"})
	w.Close()
	os.Stdout = old
	outBytes, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatalf("IO 错应降级恒 exit 0，得 err=%v", runErr)
	}
	if !strings.Contains(string(outBytes), "WARN") || !strings.Contains(string(outBytes), "无记录") {
		t.Fatalf("输出应含 WARN 降级行+空清单核查：%.200s", string(outBytes))
	}
}

// readLastHit 读 guard-hits.jsonl 末行为 map（测试辅助）。
func readLastHit(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读留痕: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &m); err != nil {
		t.Fatalf("解析末行留痕: %v", err)
	}
	return m
}
