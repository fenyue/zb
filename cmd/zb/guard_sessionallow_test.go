// guard_sessionallow_test.go：会话临时白名单退役回归（2026-11-26，假根零
// 真实环境）——guard 带 --session 时 R-write 文案不再出现会话加白指引、
// 改指路固定白名单由用户本人添加；rule allow add/remove 带 --session 报错
// 且规则文件零触碰；固定白名单 add（不带 --session）行为不变。文件名沿用。
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/guard"
)

// TestGuardSessionAllowHintRetired 会话临时白名单退役回归：guard 带 --session
// （＝调用方在尝试已移除的机制）时，R-write ask 文案尾不再追加「zb rule
// allow add --session <sid>」会话加白指引（模型照抄即自行加白的出口已整体
// 移除），改指路固定白名单由用户本人添加；不带 --session 的普通拦截文案与
// 改动前逐字一致（判定层原文直接渲染，不追加任何指路行）。--session 本身
// 仍被 guardRun 识别（根锚定用途不在本用例范围，见 TestGuardSessionRootAnchoring）。
func TestGuardSessionAllowHintRetired(t *testing.T) {
	proj, data := guardTestEnv(t)
	target := "/e/outside/x.txt"
	run := func(session string) string {
		var out, errBuf bytes.Buffer
		args := []string{"--data", data, "--dir", proj}
		if session != "" {
			args = append(args, "--session", session)
		}
		code := guardRun(args,
			strings.NewReader(`{"tool_name":"Write","tool_input":{"file_path":"`+target+`","content":"hi"},"cwd":"`+proj+`"}`),
			&out, &errBuf, guard.AnalyzeSession)
		if code != 0 || !strings.Contains(out.String(), `"permissionDecision":"ask"`) {
			t.Fatalf("session=%q：项目外写应 ask JSON（主会话三策），得 %d out=%q（err=%q）", session, code, out.String(), errBuf.String())
		}
		return out.String()
	}

	// 带 --session：尾行指路固定白名单由用户本人添加；会话加白指引零残留。
	withSession := run("sess-abc123")
	for _, sub := range []string{"zb 设置页", "用户本人", "会话不得自行加白"} {
		if !strings.Contains(withSession, sub) {
			t.Fatalf("带 --session：ask reason 应指路固定白名单由用户本人添加，缺 %q：%q", sub, withSession)
		}
	}
	for _, banned := range []string{"--session", "核验用户原话", "临时白名单仅本会话"} {
		if strings.Contains(withSession, banned) {
			t.Fatalf("带 --session：ask reason 不应残留会话加白指引 %q：%q", banned, withSession)
		}
	}

	// 不带 --session：与改动前逐字一致——stdout 恰为「判定层原文经 AskVerdict
	// 渲染」（guardRun 内部同参调用 AnalyzeSession；规则文件不存在=零值），
	// 不追加任何指路行。
	want := guard.AnalyzeSession("Write", "", target, "", proj, proj, "",
		guard.EnvTempDirs(), guard.ProtectDirs(data), guard.RulesFile{})
	if want.Decision != guard.DecisionAsk || want.Rule != "R-write" {
		t.Fatalf("夹具前提：判定层应对该目标给出 R-write ask，得 %v/%s", want.Decision, want.Rule)
	}
	wantJS, ok := guard.AskVerdict(want.Reason)
	if !ok {
		t.Fatal("AskVerdict 构造失败")
	}
	noSession := run("")
	if noSession != wantJS+"\n" {
		t.Fatalf("不带 --session：文案应与改动前逐字一致（判定层原文直接渲染）\n got=%q\nwant=%q", noSession, wantJS+"\n")
	}
	for _, banned := range []string{"临时白名单", "zb 设置页", "用户本人"} {
		if strings.Contains(noSession, banned) {
			t.Fatalf("不带 --session：文案不应含 %q：%q", banned, noSession)
		}
	}
}

// TestRuleAllowSessionRejectedRetired 用例①：rule allow add/remove 带 --session
// 报错（cmdRule 返回 err=main 的 err→exit 1 路径）、文案指路固定白名单由用户
// 本人添加、规则文件零触碰（临时数据根：不存在不得被创建，已存在则字节不变）。
func TestRuleAllowSessionRejectedRetired(t *testing.T) {
	_, data := guardTestEnv(t)
	rulesPath := filepath.Join(filepath.Dir(data), guard.RulesFileName)

	// 规则文件尚不存在：三种 --session 形态（含旧 --zcode-db 残留参数）均拒绝，
	// 且不得创建文件。
	for _, form := range [][]string{
		{"allow", "add", "E:/outside/x", "--session", "sess-self"},
		{"allow", "add", "E:/outside/x", "--session=sess-self"},
		{"allow", "add", "E:/outside/x", "--session", "sess-self", "--zcode-db", "X:/nope/db.sqlite"},
	} {
		err := cmdRule(append(form, "--data", data))
		if err == nil {
			t.Fatalf("%v 应报错（会话临时白名单已移除）", form)
		}
		if !strings.Contains(err.Error(), "临时白名单已移除") || !strings.Contains(err.Error(), "zb 设置页") {
			t.Fatalf("报错应指路固定白名单由用户本人添加：%v", err)
		}
		if _, statErr := os.Stat(rulesPath); !os.IsNotExist(statErr) {
			t.Fatalf("%v 被拒后不得创建/触碰规则文件：stat=%v", form, statErr)
		}
	}

	// 固定白名单先落一条（用户本人添加，不带 --session），锁字节快照。
	if err := cmdRule([]string{"allow", "add", "E:/user-owned/dir/", "--data", data}); err != nil {
		t.Fatalf("固定白名单 add 应成功: %v", err)
	}
	before, err := os.ReadFile(rulesPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, form := range [][]string{
		{"allow", "add", "E:/outside/x", "--session", "sess-self"},
		{"allow", "remove", "E:/user-owned/dir/", "--session", "sess-self"},
		{"allow", "remove", "E:/user-owned/dir/", "--session=sess-self"},
	} {
		err := cmdRule(append(form, "--data", data))
		if err == nil {
			t.Fatalf("%v 应报错（会话临时白名单已移除）", form)
		}
		if !strings.Contains(err.Error(), "临时白名单已移除") {
			t.Fatalf("%v 报错文案不符：%v", form, err)
		}
		after, err := os.ReadFile(rulesPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatalf("%v 被拒后规则文件字节应不变", form)
		}
	}
}

// TestRuleAllowAddFixedUnchanged 用例②：固定白名单 add/remove（不带 --session）
// 行为不变——条目原样落 allow_paths、normalize 判重、remove 可删、不产生
// temp_allows 键。
func TestRuleAllowAddFixedUnchanged(t *testing.T) {
	_, data := guardTestEnv(t)
	root := filepath.Dir(data)
	if err := cmdRule([]string{"allow", "add", `E:\fixed-allow\dir`, "--data", data}); err != nil {
		t.Fatalf("固定白名单 add 应成功: %v", err)
	}
	rf, err := guard.LoadRules(root)
	if err != nil {
		t.Fatal(err)
	}
	// 条目按用户输入原样存储（固定白名单不做目录升级——与退役前一致）。
	if len(rf.AllowPaths) != 1 || rf.AllowPaths[0] != `E:\fixed-allow\dir` {
		t.Fatalf("allow_paths 落盘不符：%v", rf.AllowPaths)
	}
	raw, err := os.ReadFile(filepath.Join(root, guard.RulesFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "temp_allows") {
		t.Fatalf("固定白名单写入不得产生 temp_allows 键")
	}
	// normalize 判重：正反斜杠/大小写同身份。
	if err := cmdRule([]string{"allow", "add", "e:/FIXED-allow/dir", "--data", data}); err == nil {
		t.Fatal("重复条目应判重报错")
	}
	if err := cmdRule([]string{"allow", "remove", "E:/fixed-allow/dir", "--data", data}); err != nil {
		t.Fatalf("固定白名单 remove 应成功: %v", err)
	}
	if rf, err = guard.LoadRules(root); err != nil {
		t.Fatal(err)
	}
	if len(rf.AllowPaths) != 0 {
		t.Fatalf("remove 后 allow_paths 应空：%v", rf.AllowPaths)
	}
}
