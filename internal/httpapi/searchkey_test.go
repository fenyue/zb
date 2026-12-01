// searchkey_test.go：搜索 key 端点与子代理 tools 自适应矩阵（假根
// t.TempDir 作 home，零真实环境纪律；key 全部已知测试值，指纹断言不含
// 完整 key 出口）。覆盖：syncAgentTools 四态（加/剔/幂等×2/缺失跳过）、
// exa 读改写（其余键保留/url 一字不差/清除）、tavily 写入清除、
// install 集成判定、API GET/POST 红绿含 token 拒绝。
package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testExaKey    = "test-exa-key-1234567890abcdef"
	testTavilyKey = "tvly-0000000000000000000000000000000000000000000000abcd"
	// wantExaURL 刻意不复用 exaServerURL 常量：一字不差断言防常量漂移
	//（?tools= 缺一个参数即 highlights-only 功能退化，dynamicHighlights
	// 缺失丢 beta 动态摘录的 -44% 上下文收益）。
	wantExaURL = "https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa&dynamicHighlights=true"
)

// writeAgentFile 写假根 agents 文件（frontmatter+tools 行+正文），返回路径。
func writeAgentFile(t *testing.T, home, name, toolsLine string) string {
	t.Helper()
	dir := filepath.Join(home, ".zcode", "agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + strings.TrimSuffix(name, ".md") + "\n" + toolsLine + "\n---\n\n正文内容\n"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// agentToolsLine 读回代理文件中 tools 行（断言锚）。
func agentToolsLine(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(ln, "tools:") {
			return ln
		}
	}
	t.Fatalf("%s 无 tools 行", path)
	return ""
}

// seedConfig 写假根 config.json（含 must-retain 的其余键：顶层/plugins/
// 其他 mcp 键/其他 server），返回路径。
func seedConfig(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, ".zcode", "cli", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"top":42,"plugins":{"enabled":true},"note":"keep","mcp":{"other":1,"servers":{"zb":{"command":"C:/x/zb.exe","args":["serve"],"timeoutMs":620000}}}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertRetained 校验 setExaKey 后其余键逐字保留（读改写契约核心）。
func assertRetained(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("config 非法 JSON: %v", err)
	}
	if cfg["top"] != float64(42) || cfg["note"] != "keep" {
		t.Fatalf("顶层键丢失: %v", cfg)
	}
	if _, ok := cfg["plugins"].(map[string]any); !ok {
		t.Fatalf("plugins 键丢失: %v", cfg)
	}
	mcp := cfg["mcp"].(map[string]any)
	if mcp["other"] != float64(1) {
		t.Fatalf("mcp.other 丢失: %v", mcp)
	}
	servers := mcp["servers"].(map[string]any)
	zb, ok := servers["zb"].(map[string]any)
	if !ok || zb["command"] != "C:/x/zb.exe" || zb["timeoutMs"] != float64(620000) {
		t.Fatalf("mcp.servers.zb 被扰动: %v", servers)
	}
}

// TestSyncAgentToolsEnable 四态之「加」：无 exa → WebSearch 后插入两项；
// 附部分态（只有 search）收敛补齐 fetch。
func TestSyncAgentToolsEnable(t *testing.T) {
	cases := []struct{ name, before, want string }{
		{"标准插入", "tools: [Read, Bash, WebFetch, WebSearch, mcp__zb__lessons_query]",
			"tools: [Read, Bash, WebFetch, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa, mcp__zb__lessons_query]"},
		{"部分态补齐", "tools: [Read, WebSearch, mcp__exa__web_search_exa]",
			"tools: [Read, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := writeAgentFile(t, home, "scout.md", tc.before)
			writeAgentFile(t, home, "architect.md", tc.before)
			if err := syncAgentTools(home, true); err != nil {
				t.Fatalf("syncAgentTools: %v", err)
			}
			if got := agentToolsLine(t, path); got != tc.want {
				t.Fatalf("tools 行不符\nwant: %s\ngot:  %s", tc.want, got)
			}
		})
	}
}

// TestSyncAgentToolsDisable 四态之「剔」：exa 混排剔除+逗号清理，其余项
// 保序保留。
func TestSyncAgentToolsDisable(t *testing.T) {
	home := t.TempDir()
	before := "tools: [Read, mcp__exa__web_search_exa, WebSearch, mcp__exa__web_fetch_exa, mcp__zb__knowledge_query]"
	want := "tools: [Read, WebSearch, mcp__zb__knowledge_query]"
	path := writeAgentFile(t, home, "architect.md", before)
	if err := syncAgentTools(home, false); err != nil {
		t.Fatalf("syncAgentTools: %v", err)
	}
	if got := agentToolsLine(t, path); got != want {
		t.Fatalf("tools 行不符\nwant: %s\ngot:  %s", want, got)
	}
}

// TestSyncAgentToolsIdempotent 四态之「幂等」：目标态重跑 ×2 内容不变且
// mtime 不动（未写盘的强断言，双向各验一次）。
func TestSyncAgentToolsIdempotent(t *testing.T) {
	for _, dir := range []struct {
		name   string
		enable bool
	}{
		{"enable", true}, {"disable", false},
	} {
		t.Run(dir.name, func(t *testing.T) {
			home := t.TempDir()
			start := "tools: [Read, Bash, WebFetch, WebSearch]"
			if !dir.enable {
				start = "tools: [Read, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
			}
			path := writeAgentFile(t, home, "scout.md", start)
			if err := syncAgentTools(home, dir.enable); err != nil {
				t.Fatalf("首次同步: %v", err)
			}
			after1, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			st1, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := syncAgentTools(home, dir.enable); err != nil {
					t.Fatalf("重跑 %d: %v", i+1, err)
				}
			}
			after2, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after1) != string(after2) {
				t.Fatalf("重跑后内容漂移:\n%s\n---\n%s", after1, after2)
			}
			st2, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !st2.ModTime().Equal(st1.ModTime()) {
				t.Fatalf("目标态重跑仍写盘（mtime 变更 %v → %v）", st1.ModTime(), st2.ModTime())
			}
		})
	}
}

// TestSyncAgentToolsSkip 四态之「缺失/缺形态跳过」：agents 目录缺失、
// 文件缺失、无 frontmatter、frontmatter 无 tools 行——全部 nil 且不写盘。
func TestSyncAgentToolsSkip(t *testing.T) {
	t.Run("目录缺失", func(t *testing.T) {
		if err := syncAgentTools(t.TempDir(), true); err != nil {
			t.Fatalf("缺目录应 fail-open nil: %v", err)
		}
	})
	t.Run("文件缺失", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".zcode", "agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syncAgentTools(home, true); err != nil {
			t.Fatalf("缺文件应 fail-open nil: %v", err)
		}
	})
	t.Run("无 frontmatter", func(t *testing.T) {
		home := t.TempDir()
		dir := filepath.Join(home, ".zcode", "agents")
		os.MkdirAll(dir, 0o755)
		path := filepath.Join(dir, "scout.md")
		body := "# 无 frontmatter\n\ntools: [Read]\n"
		os.WriteFile(path, []byte(body), 0o644)
		if err := syncAgentTools(home, true); err != nil {
			t.Fatalf("无 frontmatter 应跳过 nil: %v", err)
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != body {
			t.Fatal("跳过态不应写盘")
		}
	})
	t.Run("frontmatter 无 tools 行", func(t *testing.T) {
		home := t.TempDir()
		path := writeAgentFile(t, home, "architect.md", "color: purple")
		if err := syncAgentTools(home, true); err != nil {
			t.Fatalf("无 tools 行应跳过 nil: %v", err)
		}
		raw, _ := os.ReadFile(path)
		if strings.Contains(string(raw), "mcp__exa") {
			t.Fatal("跳过态不应写入 exa 引用")
		}
	})
}

// TestSetExaKeyRegisterAndClear：注册（其余键保留+url 一字不差+形态字段）
// → 换 key 仅动 headers → 同 key 幂等不写盘 → 清除删条目保其他 server →
// 重复清除幂等。
func TestSetExaKeyRegisterAndClear(t *testing.T) {
	home := t.TempDir()
	path := seedConfig(t, home)

	changed, err := setExaKey(path, testExaKey)
	if err != nil || !changed {
		t.Fatalf("注册: changed=%v err=%v", changed, err)
	}
	assertRetained(t, path)
	raw, _ := os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(raw, &cfg)
	entry := cfg["mcp"].(map[string]any)["servers"].(map[string]any)["exa"].(map[string]any)
	if entry["type"] != "http" {
		t.Fatalf("type=%v", entry["type"])
	}
	if got := entry["url"].(string); got != wantExaURL {
		t.Fatalf("url 一字不差断言失败\nwant: %s\ngot:  %s", wantExaURL, got)
	}
	if entry["timeoutMs"] != float64(60000) {
		t.Fatalf("timeoutMs=%v", entry["timeoutMs"])
	}
	if got := entry["headers"].(map[string]any)["x-api-key"]; got != testExaKey {
		t.Fatalf("key 未写入: %v", got)
	}

	// 换 key：仅 headers 更新，url/timeoutMs 保留。
	changed, err = setExaKey(path, "second-key-9999")
	if err != nil || !changed {
		t.Fatalf("换 key: changed=%v err=%v", changed, err)
	}
	raw, _ = os.ReadFile(path)
	json.Unmarshal(raw, &cfg)
	entry = cfg["mcp"].(map[string]any)["servers"].(map[string]any)["exa"].(map[string]any)
	if entry["url"].(string) != wantExaURL || entry["timeoutMs"] != float64(60000) {
		t.Fatalf("换 key 扰动了其他字段: %v", entry)
	}
	if got := entry["headers"].(map[string]any)["x-api-key"]; got != "second-key-9999" {
		t.Fatalf("换 key 未生效: %v", got)
	}

	// 同 key 重存：幂等不写盘（mtime 不变）。
	st1, _ := os.Stat(path)
	changed, err = setExaKey(path, "second-key-9999")
	if err != nil || changed {
		t.Fatalf("同 key 应 changed=false: changed=%v err=%v", changed, err)
	}
	st2, _ := os.Stat(path)
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("同 key 重存不应写盘")
	}

	// 清除：删 exa 条目、保 zb；重复清除幂等不写盘。
	changed, err = setExaKey(path, "")
	if err != nil || !changed {
		t.Fatalf("清除: changed=%v err=%v", changed, err)
	}
	raw, _ = os.ReadFile(path)
	json.Unmarshal(raw, &cfg)
	servers := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if _, has := servers["exa"]; has {
		t.Fatal("清除后 exa 条目仍在")
	}
	if _, has := servers["zb"]; !has {
		t.Fatal("清除误删了 zb")
	}
	st3, _ := os.Stat(path)
	changed, err = setExaKey(path, "")
	if err != nil || changed {
		t.Fatalf("重复清除应幂等: changed=%v err=%v", changed, err)
	}
	st4, _ := os.Stat(path)
	if !st4.ModTime().Equal(st3.ModTime()) {
		t.Fatal("重复清除不应写盘")
	}
}

// TestSetExaKeyLegacyURLMigration：存量 exa.ai 旧形态 URL 重存 key 自动
// 规范化到标准 URL（含 dynamicHighlights beta）；自托管变体不碰；已规范
// 形态幂等不置 changed（restart_required 不虚发）。
func TestSetExaKeyLegacyURLMigration(t *testing.T) {
	legacyURL := "https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa"
	// writeExa 写假根 config（预置 old-key），返回 config 路径。
	writeExa := func(t *testing.T, home, rawURL string) string {
		t.Helper()
		path := filepath.Join(home, ".zcode", "cli", "config.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		body := `{"mcp":{"servers":{"exa":{"type":"http","url":"` + rawURL + `","headers":{"x-api-key":"old-key"}}}}}`
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	readURL := func(t *testing.T, path string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		entry := cfg["mcp"].(map[string]any)["servers"].(map[string]any)["exa"].(map[string]any)
		return entry["url"].(string)
	}

	t.Run("存量旧形态重存自动规范化", func(t *testing.T) {
		home := t.TempDir()
		path := writeExa(t, home, legacyURL)
		changed, err := setExaKey(path, testExaKey)
		if err != nil || !changed {
			t.Fatalf("重存应 changed=true: changed=%v err=%v", changed, err)
		}
		if got := readURL(t, path); got != wantExaURL {
			t.Fatalf("存量 url 未规范化\nwant: %s\ngot:  %s", wantExaURL, got)
		}
	})
	t.Run("自托管变体不碰", func(t *testing.T) {
		home := t.TempDir()
		selfURL := "https://exa-gw.example.internal/mcp?x=1"
		path := writeExa(t, home, selfURL)
		changed, err := setExaKey(path, testExaKey)
		if err != nil || !changed {
			t.Fatalf("自托管重存（key 变更）应 changed=true: changed=%v err=%v", changed, err)
		}
		if got := readURL(t, path); got != selfURL {
			t.Fatalf("自托管 url 被改写: %s", got)
		}
	})
	t.Run("已规范形态幂等不changed", func(t *testing.T) {
		home := t.TempDir()
		path := writeExa(t, home, wantExaURL)
		// 第一步换 key 写入（changed=true 仅因 key 不同）；第二步同 key
		// 重存——url 已规范+key 相同，必须 changed=false（不写盘）。
		if changed, err := setExaKey(path, testExaKey); err != nil || !changed {
			t.Fatalf("换 key 应 changed=true: changed=%v err=%v", changed, err)
		}
		st1, _ := os.Stat(path)
		changed, err := setExaKey(path, testExaKey)
		if err != nil || changed {
			t.Fatalf("已规范形态重存应 changed=false: changed=%v err=%v", changed, err)
		}
		st2, _ := os.Stat(path)
		if !st2.ModTime().Equal(st1.ModTime()) {
			t.Fatal("幂等重存不应写盘")
		}
	})
}

// TestSetTavilyKey：写入（目录自动建+内容契约）→ 清除删文件 → 重复清除
// 幂等。
func TestSetTavilyKey(t *testing.T) {
	home := t.TempDir()
	if err := setTavilyKey(home, testTavilyKey); err != nil {
		t.Fatalf("写入: %v", err)
	}
	raw, err := os.ReadFile(tavilyConfigPath(home))
	if err != nil {
		t.Fatalf("凭据文件缺失: %v", err)
	}
	var v struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.APIKey != testTavilyKey {
		t.Fatalf("内容不符: %q err=%v", raw, err)
	}
	if err := setTavilyKey(home, ""); err != nil {
		t.Fatalf("清除: %v", err)
	}
	if _, err := os.Stat(tavilyConfigPath(home)); !os.IsNotExist(err) {
		t.Fatalf("清除后文件应不存在: %v", err)
	}
	if err := setTavilyKey(home, ""); err != nil {
		t.Fatalf("重复清除应幂等: %v", err)
	}
	// 同 key 幂等：mtime 不变（与 setExaKey 语义对齐——真机联调实证过缺失场景）
	if err := setTavilyKey(home, testTavilyKey); err != nil {
		t.Fatalf("重写: %v", err)
	}
	fi, err := os.Stat(tavilyConfigPath(home))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	before := fi.ModTime()
	time.Sleep(20 * time.Millisecond) // 拉开间隔防时间戳粒度假绿（实现若写盘 mtime 必变）
	if err := setTavilyKey(home, testTavilyKey); err != nil {
		t.Fatalf("同 key 重设: %v", err)
	}
	if fi2, err := os.Stat(tavilyConfigPath(home)); err != nil || !fi2.ModTime().Equal(before) {
		t.Fatalf("同 key 应不写盘: err=%v mtime %v -> %v", err, before, fi2)
	}
}

// TestSyncAgentToolsForInstall：install 集成判定——config 无 exa → 剔除；
// 注册后 → 保持（含）。
func TestSyncAgentToolsForInstall(t *testing.T) {
	home := t.TempDir()
	path := seedConfig(t, home)
	withExa := "tools: [Read, Bash, WebFetch, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
	scout := writeAgentFile(t, home, "scout.md", withExa)
	writeAgentFile(t, home, "architect.md", withExa)

	on, err := SyncAgentToolsForInstall(home)
	if err != nil || on {
		t.Fatalf("无 exa 应 on=false: on=%v err=%v", on, err)
	}
	want := "tools: [Read, Bash, WebFetch, WebSearch]"
	if got := agentToolsLine(t, scout); got != want {
		t.Fatalf("install 未剔除\nwant: %s\ngot:  %s", want, got)
	}

	if _, err := setExaKey(path, testExaKey); err != nil {
		t.Fatal(err)
	}
	on, err = SyncAgentToolsForInstall(home)
	if err != nil || !on {
		t.Fatalf("有 exa 应 on=true: on=%v err=%v", on, err)
	}
	want = "tools: [Read, Bash, WebFetch, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
	if got := agentToolsLine(t, scout); got != want {
		t.Fatalf("install 未恢复引用\nwant: %s\ngot:  %s", want, got)
	}
}

// TestCheckAgentToolsDrift：drift 判定矩阵——一致态（启用/未启用两向）、
// 双向漂移、agents 文件缺失不报错、config 非法 JSON 不确定态。
func TestCheckAgentToolsDrift(t *testing.T) {
	t.Run("一致启用：有引用+有条目", func(t *testing.T) {
		home := t.TempDir()
		path := seedConfig(t, home)
		if _, err := setExaKey(path, testExaKey); err != nil {
			t.Fatal(err)
		}
		withExa := "tools: [Read, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
		writeAgentFile(t, home, "scout.md", withExa)
		writeAgentFile(t, home, "architect.md", withExa)
		drift, detail, err := CheckAgentToolsDrift(home)
		if err != nil || drift {
			t.Fatalf("一致态应 drift=false: drift=%v err=%v", drift, err)
		}
		if !strings.Contains(detail, "含 exa 引用且 config 有 exa 条目") {
			t.Fatalf("detail 应描述一致态: %q", detail)
		}
	})
	t.Run("一致未启用：无引用+无条目", func(t *testing.T) {
		home := t.TempDir()
		seedConfig(t, home) // servers 仅 zb，无 exa 条目
		writeAgentFile(t, home, "scout.md", "tools: [Read, WebSearch]")
		writeAgentFile(t, home, "architect.md", "tools: [Read, WebSearch]")
		if drift, _, err := CheckAgentToolsDrift(home); err != nil || drift {
			t.Fatalf("一致态应 drift=false: drift=%v err=%v", drift, err)
		}
	})
	t.Run("漂移：有引用+无条目", func(t *testing.T) {
		home := t.TempDir()
		withExa := "tools: [Read, WebSearch, mcp__exa__web_search_exa]"
		writeAgentFile(t, home, "scout.md", withExa)
		writeAgentFile(t, home, "architect.md", withExa)
		drift, detail, err := CheckAgentToolsDrift(home)
		if err != nil || !drift {
			t.Fatalf("漂移态应 drift=true: drift=%v err=%v", drift, err)
		}
		if !strings.Contains(detail, "config 无 exa 条目") {
			t.Fatalf("detail 应指明失衡方向: %q", detail)
		}
	})
	t.Run("漂移：有条目+无引用（agents 文件缺失不报错）", func(t *testing.T) {
		home := t.TempDir()
		path := seedConfig(t, home)
		if _, err := setExaKey(path, testExaKey); err != nil {
			t.Fatal(err)
		}
		// 不写任何 agents 文件：缺失视为无引用，err 必须为 nil。
		drift, detail, err := CheckAgentToolsDrift(home)
		if err != nil {
			t.Fatalf("agents 缺失不应报错: %v", err)
		}
		if !drift || !strings.Contains(detail, "无 exa 引用") {
			t.Fatalf("应 drift=true 且指明引用侧缺失: drift=%v detail=%q", drift, detail)
		}
	})
	t.Run("正文提到 exa 工具名不算引用（2026-12-01 误报修复）", func(t *testing.T) {
		home := t.TempDir()
		seedConfig(t, home) // 无 exa 条目
		// tools 行无 exa；正文搜索路由文案提到 mcp__exa__ 工具名——
		// 判定面只认 frontmatter，正文不构成引用（目标机 doctor 假 FAIL 实证）。
		dir := filepath.Join(home, ".zcode", "agents")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\nname: scout\ntools: [Read, WebSearch]\n---\n\n" +
			"联网搜索：英文深研→Exa（`mcp__exa__web_search_exa`），已知 URL→Exa fetch。\n"
		if err := os.WriteFile(filepath.Join(dir, "scout.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		drift, detail, err := CheckAgentToolsDrift(home)
		if err != nil || drift {
			t.Fatalf("正文工具名不应构成引用: drift=%v err=%v detail=%q", drift, err, detail)
		}
		if !strings.Contains(detail, "无 exa 引用") {
			t.Fatalf("detail 应为无引用一致态: %q", detail)
		}
	})
	t.Run("config 非法 JSON=不确定态", func(t *testing.T) {
		home := t.TempDir()
		cfgPath := filepath.Join(home, ".zcode", "cli", "config.json")
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte("{broken"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, err := CheckAgentToolsDrift(home); err == nil {
			t.Fatal("非法 JSON 应返回 err（不确定态）")
		}
	})
}

// TestCheckExaEntryURL：URL 形态判据矩阵——exa.ai 托管端点缺 ?tools= 判
// 不健康（工具集残缺只回摘要）；带全参数/其他域名/条目不存在不误报；
// 缺 dynamicHighlights=true（beta 动态摘录）非阻断 ok=true 仅回提示
// detail。
func TestCheckExaEntryURL(t *testing.T) {
	// writeRaw 写仅含 exa 条目的假根 config（URL 可指定，构造各形态）。
	writeRaw := func(t *testing.T, home, exaURL string) {
		t.Helper()
		path := filepath.Join(home, ".zcode", "cli", "config.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		body := `{"mcp":{"servers":{"exa":{"type":"http","url":"` + exaURL + `"}}}}`
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("exa.ai 缺 ?tools= 不健康", func(t *testing.T) {
		home := t.TempDir()
		writeRaw(t, home, "https://mcp.exa.ai/mcp")
		ok, detail, err := CheckExaEntryURL(home)
		if err != nil || ok {
			t.Fatalf("旧形态应 ok=false: ok=%v err=%v", ok, err)
		}
		for _, want := range []string{"?tools=", "摘要", "齿轮"} {
			if !strings.Contains(detail, want) {
				t.Fatalf("detail 缺 %q: %q", want, detail)
			}
		}
		if strings.Contains(detail, "zb install") {
			t.Fatalf("URL 形态修法是齿轮浮窗重存，不得指向 zb install: %q", detail)
		}
	})
	t.Run("exa.ai 带全参数健康", func(t *testing.T) {
		home := t.TempDir()
		writeRaw(t, home, wantExaURL)
		ok, detail, err := CheckExaEntryURL(home)
		if err != nil || !ok {
			t.Fatalf("正确 URL 应 ok=true: ok=%v err=%v", ok, err)
		}
		if detail != "" {
			t.Fatalf("完整形态不应有提示 detail: %q", detail)
		}
	})
	t.Run("exa.ai 带 tools 缺 dynamic 非阻断提示", func(t *testing.T) {
		home := t.TempDir()
		writeRaw(t, home, "https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa")
		ok, detail, err := CheckExaEntryURL(home)
		if err != nil || !ok {
			t.Fatalf("缺 dynamicHighlights 应 ok=true 非阻断: ok=%v err=%v", ok, err)
		}
		if !strings.Contains(detail, "动态摘录") {
			t.Fatalf("detail 缺「动态摘录」: %q", detail)
		}
	})
	t.Run("其他域名无参数不误报", func(t *testing.T) {
		home := t.TempDir()
		writeRaw(t, home, "https://self-hosted.example.com/mcp")
		if ok, _, err := CheckExaEntryURL(home); err != nil || !ok {
			t.Fatalf("自托管变体应 ok=true: ok=%v err=%v", ok, err)
		}
	})
	t.Run("条目不存在不误报", func(t *testing.T) {
		home := t.TempDir()
		seedConfig(t, home) // servers 仅 zb，无 exa 条目
		if ok, _, err := CheckExaEntryURL(home); err != nil || !ok {
			t.Fatalf("无 exa 条目应 ok=true: ok=%v err=%v", ok, err)
		}
	})
}

// newSearchKeyServer 起带假根注入的最小测试服务（无 ops——搜索 key 端点
// 不依赖 ops 数据源；token 走全局 withWriteToken）。
func newSearchKeyServer(t *testing.T, home string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newTestAPITok(t, seedStore(t),
		createTokenFile(t, testToken), WithHomeDir(home)).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// TestSearchKeysAPI：GET 红态（双 null）→ token 拒绝 → POST 设置（指纹+
// 落盘+tools 行联动）→ POST 清除 → 空体不动。
func TestSearchKeysAPI(t *testing.T) {
	home := t.TempDir()
	writeAgentFile(t, home, "scout.md", "tools: [Read, WebSearch]")
	writeAgentFile(t, home, "architect.md", "tools: [Read, WebSearch, mcp__exa__web_search_exa]")
	ts := newSearchKeyServer(t, home)

	// GET 红态：未配置 → configured=false + fingerprint=null。
	code, body := doReq(t, "GET", ts.URL+"/api/ops/searchkeys", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET status=%d body=%v", code, body)
	}
	for _, k := range []string{"exa", "tavily"} {
		st, ok := body[k].(map[string]any)
		if !ok || st["configured"] != false || st["fingerprint"] != nil {
			t.Fatalf("GET %s 红态不符: %v", k, body[k])
		}
	}

	// POST 无 token/错 token → 401。
	code, _ = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", "",
		map[string]any{"exa_key": testExaKey})
	if code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401: got %d", code)
	}
	code, _ = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", "wrong-token",
		map[string]any{"exa_key": testExaKey})
	if code != http.StatusUnauthorized {
		t.Fatalf("错 token 应 401: got %d", code)
	}

	// POST 设置双 key：200、ok、restart_required=true、指纹正确、落盘、
	// tools 行联动含 exa。
	code, body = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", testToken,
		map[string]any{"exa_key": testExaKey, "tavily_key": testTavilyKey})
	if code != http.StatusOK || body["ok"] != true || body["restart_required"] != true {
		t.Fatalf("POST 设置: status=%d body=%v", code, body)
	}
	if fp := body["exa"].(map[string]any)["fingerprint"]; fp != "test…cdef" {
		t.Fatalf("exa 指纹不符: %v", fp)
	}
	if fp := body["tavily"].(map[string]any)["fingerprint"]; fp != "tvly…abcd" {
		t.Fatalf("tavily 指纹不符: %v", fp)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".zcode", "cli", "config.json"))
	if err != nil || !strings.Contains(string(raw), testExaKey) {
		t.Fatalf("config.json 未落 key: err=%v", err)
	}
	if _, err := os.Stat(tavilyConfigPath(home)); err != nil {
		t.Fatalf("tavily 文件缺失: %v", err)
	}
	want := "tools: [Read, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
	if got := agentToolsLine(t, filepath.Join(home, ".zcode", "agents", "scout.md")); got != want {
		t.Fatalf("POST 后 scout tools 未联动\nwant: %s\ngot:  %s", want, got)
	}

	// POST 清除 exa：restart_required=true、回显未配置、tools 行剔除。
	code, body = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", testToken,
		map[string]any{"exa_key": ""})
	if code != http.StatusOK || body["restart_required"] != true {
		t.Fatalf("POST 清除 exa: status=%d body=%v", code, body)
	}
	if st := body["exa"].(map[string]any); st["configured"] != false {
		t.Fatalf("清除后 exa 仍 configured: %v", st)
	}
	if got := agentToolsLine(t, filepath.Join(home, ".zcode", "agents", "scout.md")); got != "tools: [Read, WebSearch]" {
		t.Fatalf("清除后 tools 未剔除: %s", got)
	}

	// POST 仅清 tavily：exa 无变动 → restart_required=false。
	code, body = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", testToken,
		map[string]any{"tavily_key": ""})
	if code != http.StatusOK || body["restart_required"] != false {
		t.Fatalf("POST 仅清 tavily: status=%d body=%v", code, body)
	}
	if _, err := os.Stat(tavilyConfigPath(home)); !os.IsNotExist(err) {
		t.Fatalf("tavily 清除未删文件: %v", err)
	}

	// POST 空体：全不动。
	code, body = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", testToken,
		map[string]any{})
	if code != http.StatusOK || body["ok"] != true || body["restart_required"] != false {
		t.Fatalf("POST 空体: status=%d body=%v", code, body)
	}

	// POST 短键（review P2-3）：落盘且 configured=true，但 <12 字符指纹
	// 不回显（近全量暴露防泄漏）。
	code, body = doReq(t, "POST", ts.URL+"/api/ops/searchkeys", testToken,
		map[string]any{"exa_key": "short-key-1"})
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("POST 短键: status=%d body=%v", code, body)
	}
	if st := body["exa"].(map[string]any); st["configured"] != true || st["fingerprint"] != nil {
		t.Fatalf("短键应 configured=true + fingerprint=null: %v", st)
	}
}

// —— review findings 修复轮（2026-10-17）补充测试 ——

// TestSyncAgentToolsFormGuard（review P1-1）：裸 tools: 块列表/行内注释/
// 无方括号三形态非「内联方括号」形态，一律跳过不写盘（拒损坏性重写，
// fail-open）。
func TestSyncAgentToolsFormGuard(t *testing.T) {
	cases := []struct{ name, toolsLine string }{
		{"裸块列表形态", "tools:\n  - Read\n  - WebSearch"},
		{"行内注释形态", "tools: [Read, WebSearch] # 内置先兜底"},
		{"无方括号形态", "tools: Read, WebSearch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := writeAgentFile(t, home, "scout.md", tc.toolsLine)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := syncAgentTools(home, true); err != nil {
				t.Fatalf("非方括号形态应跳过 nil: %v", err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Fatalf("跳过态不应写盘\nbefore: %q\nafter:  %q", before, after)
			}
		})
	}
}

// TestSyncAgentToolsForInstallVariants（review P1-2）：exa 条目存在但无
// x-api-key 头（Authorization 变体注册）→ 仍判启用不剔除；config 非法
// JSON（读失败不确定态）→ 返回 err 且 agents 文件不动。
func TestSyncAgentToolsForInstallVariants(t *testing.T) {
	t.Run("变体注册仍启用", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, ".zcode", "cli", "config.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgBody := `{"mcp":{"servers":{"exa":{"type":"http","url":"https://mcp.exa.ai/mcp?tools=web_search_exa,web_fetch_exa,web_search_advanced_exa","headers":{"Authorization":"Bearer abc"}}}}}`
		if err := os.WriteFile(path, []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		withExa := "tools: [Read, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
		scout := writeAgentFile(t, home, "scout.md", withExa)
		on, err := SyncAgentToolsForInstall(home)
		if err != nil || !on {
			t.Fatalf("变体注册应 on=true: on=%v err=%v", on, err)
		}
		if got := agentToolsLine(t, scout); got != withExa {
			t.Fatalf("变体注册被误剔\nwant: %s\ngot:  %s", withExa, got)
		}
	})
	t.Run("config读失败返回错误", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, ".zcode", "cli", "config.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{not-json"), 0o644); err != nil {
			t.Fatal(err)
		}
		withExa := "tools: [Read, WebSearch, mcp__exa__web_search_exa, mcp__exa__web_fetch_exa]"
		scout := writeAgentFile(t, home, "scout.md", withExa)
		before, err := os.ReadFile(scout)
		if err != nil {
			t.Fatal(err)
		}
		on, err := SyncAgentToolsForInstall(home)
		if err == nil {
			t.Fatal("config 读失败应返回 err")
		}
		if on {
			t.Fatal("读失败应 on=false")
		}
		after, err := os.ReadFile(scout)
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(after) {
			t.Fatal("不确定态不应动 agents 文件")
		}
	})
}

// TestSetTavilyKeyReadModifyWrite（review P2-1）：读改写保其余键、原子写
// 无临时文件残留、损坏 JSON 报错不静默覆盖。
func TestSetTavilyKeyReadModifyWrite(t *testing.T) {
	home := t.TempDir()
	tavDir := filepath.Join(home, ".tavily")
	if err := os.MkdirAll(tavDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"api_key":"old-key-12345678","note":"keep","nested":{"a":1}}`
	if err := os.WriteFile(tavilyConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setTavilyKey(home, testTavilyKey); err != nil {
		t.Fatalf("读改写: %v", err)
	}
	raw, err := os.ReadFile(tavilyConfigPath(home))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("更新后非法 JSON: %v", err)
	}
	if m["note"] != "keep" {
		t.Fatalf("其余键丢失: %v", m)
	}
	if nested, ok := m["nested"].(map[string]any); !ok || nested["a"] != float64(1) {
		t.Fatalf("嵌套键丢失: %v", m["nested"])
	}
	if m["api_key"] != testTavilyKey {
		t.Fatalf("api_key 未更新: %v", m["api_key"])
	}
	entries, err := os.ReadDir(tavDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("原子写应无临时文件残留: %v", entries)
	}

	// 损坏 JSON：报错不静默覆盖（覆盖=毁掉用户仅存配置）。
	if err := os.WriteFile(tavilyConfigPath(home), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setTavilyKey(home, testTavilyKey); err == nil {
		t.Fatal("损坏 JSON 应报错不覆盖")
	}
}

// TestSearchKeysAPIPartialFailure（review P2-2）：tavily 写失败但 exa 已
// 保存——200 + ok=false + error 含 Tavily + exa 状态回显已配置+落盘。
func TestSearchKeysAPIPartialFailure(t *testing.T) {
	home := t.TempDir()
	ts := newSearchKeyServer(t, home)
	// 故障注入：.tavily 建成普通文件 → setTavilyKey 的 MkdirAll 必败。
	if err := os.WriteFile(filepath.Join(home, ".tavily"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body := doReq(t, "POST", ts.URL+"/api/ops/searchkeys", testToken,
		map[string]any{"exa_key": testExaKey, "tavily_key": testTavilyKey})
	if code != http.StatusOK || body["ok"] != false {
		t.Fatalf("部分失败应 200+ok=false: status=%d body=%v", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "Tavily") {
		t.Fatalf("error 应含 Tavily: %v", body["error"])
	}
	exa, ok := body["exa"].(map[string]any)
	if !ok || exa["configured"] != true || exa["fingerprint"] == nil {
		t.Fatalf("exa 已保存应回显配置态: %v", body["exa"])
	}
	raw, err := os.ReadFile(filepath.Join(home, ".zcode", "cli", "config.json"))
	if err != nil || !strings.Contains(string(raw), testExaKey) {
		t.Fatalf("exa key 应已落盘: err=%v", err)
	}
}

// TestFingerprintShortKey（review P2-3）：<12 字符（含空串）返回 nil 只回
// configured；≥12 正常 4+…+4 指纹。
func TestFingerprintShortKey(t *testing.T) {
	if got := fingerprint(""); got != nil {
		t.Fatalf("空串应 nil: %q", *got)
	}
	if got := fingerprint("shortkey123"); got != nil { // len=11
		t.Fatalf("短键应 nil: %q", *got)
	}
	if got := fingerprint("shortkey1234"); got == nil || *got != "shor…1234" { // len=12
		t.Fatalf("12 字符应回指纹 shor…1234: %v", got)
	}
	if got := fingerprint(testExaKey); got == nil || *got != "test…cdef" {
		t.Fatalf("常规键指纹漂移: %v", got)
	}
}
