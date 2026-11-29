// matcher 升级不双注册测试（2026-11-03 全流程节点强化领域致命项 1）：
// 旧 matcher 注册（上一版 zb install 遗留形态）后跑新 install，断言同事件
// 本 exe 条目收敛单组单条目、matcher 归位新值、幂等重跑不增。
package cliops

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// seedOldMatcherConfig 写入旧 matcher 形态的 PreToolUse 注册（模拟升级前
// 遗留），返回 config 路径。路径 ToSlash：JSON 串里 Windows 反斜杠是非法
// 转义（\U），正斜杠 JSON 合法且 hookEqual 读回同值。
func seedOldMatcherConfig(t *testing.T, home, exe, data string) string {
	t.Helper()
	exe, data = filepath.ToSlash(exe), filepath.ToSlash(data)
	oldMatcher := `^(Bash|Write|Edit|ApplyPatch|OffPeakCreate)$`
	raw := `{
  "hooks": {"enabled": true, "timeoutMs": 5000, "events": {"PreToolUse": [
    {"matcher": "` + oldMatcher + `", "hooks": [
      {"type": "process", "command": "` + exe + `", "args": ["guard", "--data", "` + data + `"], "timeoutMs": 5000}
    ]}
  ]}}
}`
	path := ConfigPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstallMatcherUpgradeNoDup(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fakehome-mm")
	exe := fakeExe(t)
	data := filepath.Join(t.TempDir(), "db")
	path := seedOldMatcherConfig(t, home, exe, data)

	// 旧 matcher 遗留 → 新 install：原位归位，单组单条目，不双注册。
	rep, err := Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadJSON(t, path)
	groups := preToolUseGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("升级后 PreToolUse 应恰 1 组（防双注册），得 %d", len(groups))
	}
	g := groups[0].(map[string]any)
	if g["matcher"] != guardMatcher {
		t.Fatalf("matcher 应归位新值 %s，得 %v", guardMatcher, g["matcher"])
	}
	if hs := g["hooks"].([]any); len(hs) != 1 {
		t.Fatalf("升级后本 exe 条目应恰 1 个，得 %d", len(hs))
	}
	if rep.PreToolUseDupRemoved != 0 {
		t.Fatalf("单组场景不应收敛任何条目，得 %d", rep.PreToolUseDupRemoved)
	}

	// 幂等重跑：组数/条目数不增，状态 exists。
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseState != "exists" {
		t.Fatalf("幂等重跑期望 exists，得 %s", rep.PreToolUseState)
	}
	cfg = loadJSON(t, path)
	if got := len(preToolUseGroupsOf(t, cfg)); got != 1 {
		t.Fatalf("幂等重跑后组数=%d（期望仍 1）", got)
	}

	// 多组残留场景（历史版本/手工配置）：再造第二组含本 exe 条目，install
	// 应收敛到首组（dup removed=1），他人条目不受影响面无他人可验。
	cfg = loadJSON(t, path)
	events := cfg["hooks"].(map[string]any)["events"].(map[string]any)
	base := events["PreToolUse"].([]any)
	dupGroup := map[string]any{
		"matcher": `^(Bash|Write|Edit|ApplyPatch|OffPeakCreate)$`,
		"hooks": []any{map[string]any{
			"type": "process", "command": exe,
			"args": []any{"guard", "--data", data}, "timeoutMs": float64(5000),
		}},
	}
	events["PreToolUse"] = append(append([]any{}, base...), dupGroup)
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err = Install(home, exe, data)
	if err != nil {
		t.Fatal(err)
	}
	if rep.PreToolUseDupRemoved != 1 {
		t.Fatalf("多组残留应收敛 1 条，得 %d", rep.PreToolUseDupRemoved)
	}
	cfg = loadJSON(t, path)
	groups = preToolUseGroupsOf(t, cfg)
	if len(groups) != 1 {
		t.Fatalf("收敛后应恰 1 组，得 %d", len(groups))
	}
	g = groups[0].(map[string]any)
	if g["matcher"] != guardMatcher {
		t.Fatalf("收敛后 matcher 应为新值，得 %v", g["matcher"])
	}
	if hs := g["hooks"].([]any); len(hs) != 1 {
		t.Fatalf("收敛后本 exe 条目应恰 1 个，得 %d", len(hs))
	}
}
