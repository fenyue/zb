// rulesfile_retired_test.go：会话临时白名单退役（2026-11-26）后的存量文件
// 兼容回归——旧 exe 落盘的 temp_allows 键读取不报错、条目不再参与判定、
// 下次落盘自然消失；固定白名单 allow_paths 语义不受影响。
package guard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRetiredSessionAllowKeyIgnored(t *testing.T) {
	// 先用真实 TEMP 建数据根：guardEnv 会把 TEMP/TMP 指向不存在的假路径
	// （本包既有测试纯函数零 IO），其后首次 t.TempDir() 会落到假路径失败。
	dataRoot := t.TempDir()
	root, cwd, temps, protects := guardEnv(t)
	// 残留条目精确指向项目外目标，且 session 与判定入参一致——退役前此
	// 形态会放行；退役后必须与无该键时判定完全一致。
	outside := "/e/retired-temp-allow-outside/x.log"
	raw := `{"version":1,"allow_paths":["D:/logs/retired-app.log"],"temp_allows":[` +
		`{"path":"` + outside + `","session":"sess-retired","added_ms":1}]}`
	if err := os.WriteFile(filepath.Join(dataRoot, RulesFileName), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	rf, err := LoadRules(dataRoot)
	if err != nil {
		t.Fatalf("含残留 temp_allows 键的规则文件应读取成功：%v", err)
	}
	if len(rf.AllowPaths) != 1 || rf.AllowPaths[0] != "D:/logs/retired-app.log" {
		t.Fatalf("allow_paths 应原样读回：%v", rf.AllowPaths)
	}

	baseline := RulesFile{Version: 1, AllowPaths: []string{"D:/logs/retired-app.log"}}
	cases := []struct{ name, target string }{
		{"残留临时条目指向的项目外目标", outside},
		{"无关项目外目标", "/e/other-outside/y.log"},
		{"项目内目标", filepath.ToSlash(filepath.Join(root, "a.md"))},
	}
	for _, tc := range cases {
		got := AnalyzeSession("Write", "", tc.target, "", cwd, root, "sess-retired", temps, protects, rf)
		want := AnalyzeSession("Write", "", tc.target, "", cwd, root, "sess-retired", temps, protects, baseline)
		if got.Decision != want.Decision || got.Rule != want.Rule {
			t.Errorf("%s：带残留键判定 %v/%s，无该键 %v/%s——应一致",
				tc.name, got.Decision, got.Rule, want.Decision, want.Rule)
		}
	}
	// 固定白名单照常豁免（残留键不影响 allow_paths 匹配面）。
	if v := AnalyzeSession("Write", "", "D:/logs/retired-app.log", "", cwd, root, "sess-retired", temps, protects, rf); v.Decision != DecisionAllow {
		t.Fatalf("固定白名单条目应照常放行：%v/%s", v.Decision, v.Rule)
	}
	if !rf.AllowMatch("D:/logs/retired-app.log", root, temps) || rf.AllowMatch(outside, root, temps) {
		t.Fatal("AllowMatch 应只认 allow_paths：白名单内命中、残留临时条目不命中")
	}

	// 下次落盘自然消失：SaveRules 重新序列化，不写已退役键，allow_paths 保留。
	if err := SaveRules(dataRoot, rf); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(dataRoot, RulesFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), "temp_allows") {
		t.Fatalf("落盘后不应再含 temp_allows 键")
	}
	if !strings.Contains(string(after), `"allow_paths"`) {
		t.Fatalf("落盘后固定白名单应保留")
	}
}
