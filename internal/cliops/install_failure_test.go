// install_failure_test.go：PostToolUseFailure 注册（2026-11-26）。与
// PostToolUse 同 command/args/timeout、同无 matcher；幂等重跑、旧安装升级补
// 齐、他人条目逐字保留、用户追加参数保留、旧 zb 路径残留清理、Uninstall
// 清除。全假根（fakeExe/seedConfig 夹具），不触真实 ~/.zcode。
package cliops

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// postToolUseFailureGroupsOf 取 events.PostToolUseFailure 组数组（缺失=空）。
func postToolUseFailureGroupsOf(t *testing.T, cfg map[string]any) []any {
	t.Helper()
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	g, _ := events["PostToolUseFailure"].([]any)
	return g
}

// failureHookOf 断言 PostToolUseFailure 下恰 1 组、组内恰 1 条、组无
// matcher，返回该 hook。
func failureHookOf(t *testing.T, cfg map[string]any) map[string]any {
	t.Helper()
	groups := postToolUseFailureGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("PostToolUseFailure 应恰好 1 组，得 %d: %v", len(groups), groups)
	}
	g, ok := groups[0].(map[string]any)
	if !ok {
		t.Fatalf("组形态非法: %v", groups[0])
	}
	if _, has := g["matcher"]; has {
		t.Fatalf("PostToolUseFailure 组不应带 matcher（与 PostToolUse 同为全匹配），得 %v", g["matcher"])
	}
	hs, ok := g["hooks"].([]any)
	if !ok || len(hs) != 1 {
		t.Fatalf("组内应恰 1 条 hook，得 %v", g["hooks"])
	}
	hm, ok := hs[0].(map[string]any)
	if !ok {
		t.Fatalf("hook 形态非法: %v", hs[0])
	}
	return hm
}

// TestInstallPostToolUseFailureRegistered 注册形态与幂等：条目与 PostToolUse
// 条目逐字段同构；重跑 exists、组数不增、config 字节不变。
func TestInstallPostToolUseFailureRegistered(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-failure")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	path := seedConfig(t, home)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseFailureState != "registered" {
		t.Fatalf("首次 install PostToolUseFailure 期望 registered，得 %s", rep.PostToolUseFailureState)
	}
	cfg := loadJSON(t, path)
	hm := failureHookOf(t, cfg)
	// 与 PostToolUse 条目逐字段同构（command/args/timeoutMs/type）。
	pt := postToolUseGroupsOf(t, cfg)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if len(hm) != len(pt) || !reflect.DeepEqual(hm, pt) {
		t.Fatalf("PostToolUseFailure 条目应与 PostToolUse 条目同构:\nfailure=%v\nposttool=%v", hm, pt)
	}
	// 显式字段（同构之外的独立断言，防两侧同时漂移）。
	if hm["command"] != exe || hm["type"] != "process" || hm["timeoutMs"] != float64(hookTimeoutMs) {
		t.Fatalf("PostToolUseFailure hook 形态不符: %v", hm)
	}
	if !reflect.DeepEqual(hm["args"], PostToolArgs(data)) {
		t.Fatalf("args 应为 PostToolArgs(data)，得 %v", hm["args"])
	}

	// 幂等重跑：exists、组数不增、config 字节不变。
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseFailureState != "exists" {
		t.Fatalf("幂等重跑 PostToolUseFailure 期望 exists，得 %s", rep.PostToolUseFailureState)
	}
	if got := len(postToolUseFailureGroupsOf(t, loadJSON(t, path))); got != 1 {
		t.Fatalf("幂等重跑后 PostToolUseFailure 组数=%d（期望仍 1）", got)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("幂等重跑不应改写 config（字节应不变）:\n前 %s\n后 %s", before, after)
	}
}

// TestInstallPostToolUseFailureUpgradeKeepsOthers 旧安装升级补齐：整键缺失
// → registered，其余事件条目 exists 不重建；键下他人条目逐字保留；旧 zb
// 路径残留清掉后指向当前 exe；用户追加参数保留（参数归用户）。
func TestInstallPostToolUseFailureUpgradeKeepsOthers(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-failure-up")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	seedConfig(t, home)
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	// 回退到旧安装形态：整键缺失，键下塞他人条目与旧 zb 路径残留。
	cfg := loadJSON(t, ConfigPath(home))
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	delete(events, "PostToolUseFailure")
	other := map[string]any{"type": "process", "command": "C:/other/tool.exe", "args": []any{"--x"}, "timeoutMs": float64(1000)}
	oldZb := filepath.Join(t.TempDir(), "old", zbBinName())
	staleHook := func() map[string]any {
		return map[string]any{"type": "process", "command": oldZb,
			"args": []any{"posttool", "--data", "D:/old/db"}, "timeoutMs": float64(5000)}
	}
	events["PostToolUseFailure"] = []any{
		map[string]any{"hooks": []any{other, staleHook()}}, // 他人+旧残留同组
		map[string]any{"hooks": []any{staleHook()}},        // 旧残留独占一组（删空整组移除）
	}
	writeConfig(t, home, cfg)

	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseFailureState != "registered" {
		t.Fatalf("旧安装升级应 registered，得 %s", rep.PostToolUseFailureState)
	}
	for name, state := range map[string]string{
		"SessionStart": rep.HookState, "PreToolUse": rep.PreToolUseState,
		"PostToolUse": rep.PostToolUseState, "UserPromptSubmitSteer": rep.UserPromptSubmitSteerState,
		"Stop": rep.HookStopState,
	} {
		if state != "exists" {
			t.Fatalf("升级不应重建既有事件条目：%s 得 %s", name, state)
		}
	}
	if rep.RemovedStaleHooks != 2 {
		t.Fatalf("应清掉 2 条旧 zb 路径残留，得 %d", rep.RemovedStaleHooks)
	}
	// 键下此时=他人条目组+本 exe 新组（他人条目独占的组不在「恰 1 组」
	// 口径内，逐条展开断言）。
	cfg = loadJSON(t, ConfigPath(home))
	events = cfg["hooks"].(map[string]any)["events"].(map[string]any)
	var own map[string]any
	others := 0
	for _, g := range events["PostToolUseFailure"].([]any) {
		for _, h := range g.(map[string]any)["hooks"].([]any) {
			hmap := h.(map[string]any)
			switch hmap["command"] {
			case exe:
				own = hmap
			case other["command"]:
				others++
				if !reflect.DeepEqual(hmap, other) {
					t.Fatalf("他人条目应逐字保留，得 %v", hmap)
				}
			default:
				t.Fatalf("不应残留其它条目: %v", hmap)
			}
		}
	}
	if own == nil {
		t.Fatal("升级后应有指向当前 exe 的 PostToolUseFailure 条目")
	}
	if !reflect.DeepEqual(own, map[string]any{
		"type": "process", "command": exe, "args": PostToolArgs(data), "timeoutMs": float64(hookTimeoutMs),
	}) {
		t.Fatalf("升级补齐的条目形态不符: %v", own)
	}
	if others != 1 {
		t.Fatalf("他人条目应恰保留 1 条，得 %d", others)
	}

	// 用户追加参数保留：同子命令命中即 exists，不覆盖用户的 args（own 是
	// cfg 内的原位 map，改它即改 config）。
	userArgs := []any{"posttool", "--data", data, "--debug"}
	own["args"] = userArgs
	writeConfig(t, home, cfg)
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PostToolUseFailureState != "exists" {
		t.Fatalf("用户追加参数的条目应 exists，得 %s", rep.PostToolUseFailureState)
	}
	cfg = loadJSON(t, ConfigPath(home))
	others = 0
	var ownArgs []any
	for _, g := range postToolUseFailureGroupsOf(t, cfg) {
		for _, h := range g.(map[string]any)["hooks"].([]any) {
			hmap := h.(map[string]any)
			if hmap["command"] == other["command"] {
				others++
			} else if hmap["command"] == exe {
				ownArgs, _ = hmap["args"].([]any)
			}
		}
	}
	if others != 1 || !reflect.DeepEqual(ownArgs, userArgs) {
		t.Fatalf("重跑后他人条目=%d、本 exe args=%v（应保留用户参数 %v）", others, ownArgs, userArgs)
	}
}

// TestUninstallRemovesPostToolUseFailure 卸载清除：本 exe 条目删除；只剩
// 他人条目时事件键保留、他人条目逐字保留；config 仅有本 exe 的
// PostToolUseFailure 注册时也视为「有自己的注册」并重写清除。
func TestUninstallRemovesPostToolUseFailure(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-failure-un")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "d")
	seedConfig(t, home)
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	// 键下追加一条他人条目（独立组）。
	path := ConfigPath(home)
	cfg := loadJSON(t, path)
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	other := map[string]any{"type": "process", "command": "C:/other/tool.exe", "args": []any{"--x"}, "timeoutMs": float64(1000)}
	events["PostToolUseFailure"] = append(events["PostToolUseFailure"].([]any), map[string]any{"hooks": []any{other}})
	writeConfig(t, home, cfg)

	urep, err := Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.PostToolUseFailureRemoved {
		t.Fatalf("Uninstall 应移除 PostToolUseFailure hook: %+v", urep)
	}
	cfg = loadJSON(t, path)
	events = cfg["hooks"].(map[string]any)["events"].(map[string]any)
	groups, _ := events["PostToolUseFailure"].([]any)
	if len(groups) != 1 {
		t.Fatalf("他人条目在时事件键应保留且只剩其 1 组，得 %v", events["PostToolUseFailure"])
	}
	if got := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any); !reflect.DeepEqual(got, other) {
		t.Fatalf("他人条目应逐字保留，得 %v", got)
	}

	// 仅 PostToolUseFailure 含本 exe 注册：仍重写清除（判定条件纳入新字段，
	// 否则误走「没有自己的注册：不重写文件」分支把注册漏在 config 里）。
	solo := map[string]any{
		"plugins": map[string]any{"cache": map[string]any{"dir": "C:/plugins", "enabled": true}},
		"hooks": map[string]any{"enabled": true, "events": map[string]any{
			"PostToolUseFailure": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "process", "command": exe, "args": PostToolArgs(data), "timeoutMs": float64(hookTimeoutMs),
			}}}},
		}},
	}
	writeConfig(t, home, solo)
	urep, err = Uninstall(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	if !urep.PostToolUseFailureRemoved {
		t.Fatal("仅此一处注册时 Uninstall 也应报告移除")
	}
	cfg = loadJSON(t, path)
	events = cfg["hooks"].(map[string]any)["events"].(map[string]any)
	if _, still := events["PostToolUseFailure"]; still {
		t.Fatalf("删空应移除事件键，得 %v", events["PostToolUseFailure"])
	}
	if cfg["plugins"].(map[string]any)["cache"].(map[string]any)["dir"] != "C:/plugins" {
		t.Fatalf("无关顶层键应原样保留: %v", cfg["plugins"])
	}
}
