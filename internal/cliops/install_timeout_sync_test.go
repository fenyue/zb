package cliops

import (
	"path/filepath"
	"testing"
)

// TestInstallSyncsHookTimeout 2027-01-01：已存在 zb hook 条目的 timeoutMs 由
// install 同步为当前 hookTimeoutMs（Stop/UserPromptSubmit 走
// upsertEventHookArgs 的路径），用户追加的 args 原样保留。
func TestInstallSyncsHookTimeout(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-timeout-sync")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	if _, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	}
	// 模拟旧版安装留下的 5s 超时 + 用户给 steer 追加参数
	cfg := loadFakeCfg(t, home)
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	for _, ev := range []string{"Stop", "UserPromptSubmit"} {
		groups, _ := events[ev].([]any)
		for _, g := range groups {
			for _, h := range g.(map[string]any)["hooks"].([]any) {
				hm := h.(map[string]any)
				hm["timeoutMs"] = float64(5000)
				if samePath(cmdString(hm["command"]), exe) {
					args, _ := hm["args"].([]any)
					if len(args) > 0 && args[0] == "steer" {
						hm["args"] = []any{"steer", "--state", "D:/custom/s.json"}
					}
				}
			}
		}
	}
	saveFakeCfg(t, home, cfg)
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.HookStopState != "updated" {
		t.Fatalf("旧 timeoutMs 被同步改写时 Stop 状态应报 updated，得 %q", rep.HookStopState)
	}
	cfg = loadFakeCfg(t, home)
	events = cfg["hooks"].(map[string]any)["events"].(map[string]any)
	for _, ev := range []string{"Stop", "UserPromptSubmit"} {
		groups, _ := events[ev].([]any)
		for _, g := range groups {
			for _, h := range g.(map[string]any)["hooks"].([]any) {
				hm := h.(map[string]any)
				if !samePath(cmdString(hm["command"]), exe) {
					continue
				}
				if hm["timeoutMs"] != float64(hookTimeoutMs) {
					t.Fatalf("%s 条目 timeoutMs 未同步为 %d: %v", ev, hookTimeoutMs, hm)
				}
				if ev == "UserPromptSubmit" {
					args := hm["args"].([]any)
					if len(args) != 3 || args[1] != "--state" {
						t.Fatalf("用户追加 args 被覆盖: %v", args)
					}
				}
			}
		}
	}
	// 全同重跑：不改写任何字段 → 如实报 exists
	if rep2, err := Install(home, exe, data); err != nil {
		t.Fatal(err)
	} else if rep2.HookStopState != "exists" {
		t.Fatalf("全同重跑 Stop 状态应报 exists，得 %q", rep2.HookStopState)
	}

	// 重复条目收敛（tester 2027-01-01 P3）：首条合规(8000)+次条旧超时(5000)
	// → 丢弃次条并如实报 updated（原实现只看首条 timeout 返回 exists）。
	cfg = loadFakeCfg(t, home)
	events = cfg["hooks"].(map[string]any)["events"].(map[string]any)
	dupDone := false
	for _, g := range events["Stop"].([]any) {
		gm := g.(map[string]any)
		hs := gm["hooks"].([]any)
		for i, h := range hs {
			hm := h.(map[string]any)
			if samePath(cmdString(hm["command"]), exe) && sameHookSubcommand(hm, HookStopArgs()) {
				dup := map[string]any{"type": "process", "command": hm["command"], "args": hm["args"], "timeoutMs": float64(5000)}
				gm["hooks"] = append(append(append([]any{}, hs[:i+1]...), dup), hs[i+1:]...)
				dupDone = true
				break
			}
		}
		if dupDone {
			break
		}
	}
	if !dupDone {
		t.Fatal("未找到本 exe Stop 条目以构造重复夹具")
	}
	saveFakeCfg(t, home, cfg)
	rep3, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep3.HookStopState != "updated" {
		t.Fatalf("丢弃重复 Stop 条目应如实报 updated，得 %q", rep3.HookStopState)
	}
	stopSub, _ := HookStopArgs()[0].(string)
	if n := len(ownHooks(hookEvents(loadFakeCfg(t, home)), "Stop", stopSub, exe)); n != 1 {
		t.Fatalf("重复 Stop 条目应收敛为 1 条，得 %d", n)
	}
}
