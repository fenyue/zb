package dualdispatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"zb/internal/paths"
)

func TestConfigPath(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "db")
	want := filepath.Join(dataDir, "dualdispatch", "config.json")
	if got := ConfigPath(dataDir); got != want {
		t.Fatalf("ConfigPath(%q)=%q，期望 %q", dataDir, got, want)
	}
	// 空 dataDir 回落 paths.DBDir()（--data 缺省值）。
	wantDefault := filepath.Join(paths.DBDir(), "dualdispatch", "config.json")
	if got := ConfigPath(""); got != wantDefault {
		t.Fatalf("ConfigPath(\"\")=%q，期望 %q", got, wantDefault)
	}
	if got := ConfigPath("   "); got != wantDefault {
		t.Fatalf("ConfigPath(空白)=%q，期望 %q", got, wantDefault)
	}
}

func TestLoadPairConfigDefaults(t *testing.T) {
	write := func(t *testing.T, dataDir, body string) {
		t.Helper()
		p := ConfigPath(dataDir)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		body string // 空串=不落文件
		want PairConfig
	}{
		{"文件缺失", "", PairConfig{Version: 1}},
		{"JSON损坏", "{not json", PairConfig{Version: 1}},
		{"版本不符", `{"version":2,"scout":true,"reviewer":true,"architect":true}`, PairConfig{Version: 1}},
		{"键缺失按关", `{"version":1,"scout":true}`, PairConfig{Version: 1, Scout: true}},
		{"类型错误整体回落", `{"version":1,"scout":"yes"}`, PairConfig{Version: 1}},
		{"未知键忽略", `{"version":1,"scout":true,"bogus":true}`, PairConfig{Version: 1, Scout: true}},
		{"三项全开", `{"version":1,"scout":true,"reviewer":true,"architect":true}`,
			PairConfig{Version: 1, Scout: true, Reviewer: true, Architect: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dataDir := t.TempDir()
			if c.body != "" {
				write(t, dataDir, c.body)
			}
			if got := LoadPairConfig(dataDir); got != c.want {
				t.Fatalf("LoadPairConfig=%+v，期望 %+v", got, c.want)
			}
		})
	}
}

func TestSaveLoadPairConfig(t *testing.T) {
	dataDir := t.TempDir()
	saved := PairConfig{Scout: true, Reviewer: false, Architect: true}
	if err := SavePairConfig(dataDir, saved); err != nil {
		t.Fatalf("SavePairConfig: %v", err)
	}
	p := ConfigPath(dataDir)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("配置应落盘 %s: %v", p, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("落盘配置非合法 JSON: %v（%s）", err, raw)
	}
	if m["version"] != float64(1) || m["scout"] != true || m["reviewer"] != false || m["architect"] != true {
		t.Fatalf("落盘内容不符: %#v", m)
	}
	want := PairConfig{Version: 1, Scout: true, Reviewer: false, Architect: true}
	if got := LoadPairConfig(dataDir); got != want {
		t.Fatalf("Save-Load 往返=%+v，期望 %+v", got, want)
	}
	// 原子写：同目录只留 config.json，无 .tmp 残留。
	ents, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 || ents[0].Name() != "config.json" {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("目录应只含 config.json（无 .tmp 残留），得 %v", names)
	}
	// 二次保存覆盖且 Version 恒 1（调用方传 0 也强制落 1）。
	if err := SavePairConfig(dataDir, PairConfig{Reviewer: true}); err != nil {
		t.Fatalf("二次 SavePairConfig: %v", err)
	}
	want2 := PairConfig{Version: 1, Reviewer: true}
	if got := LoadPairConfig(dataDir); got != want2 {
		t.Fatalf("覆盖后 Load=%+v，期望 %+v", got, want2)
	}
	// 父目录不存在时自动创建。
	newDir := filepath.Join(t.TempDir(), "nested", "db")
	if err := SavePairConfig(newDir, PairConfig{Architect: true}); err != nil {
		t.Fatalf("SavePairConfig 应自动建目录: %v", err)
	}
	if got := LoadPairConfig(newDir); !got.Architect {
		t.Fatalf("嵌套目录保存后 Load=%+v，期望 architect=true", got)
	}
}

func TestPairConfigEnabled(t *testing.T) {
	all := PairConfig{Version: 1, Scout: true, Reviewer: true, Architect: true}
	cases := []struct {
		src  string
		want bool
	}{
		{"scout", true},
		{" Scout ", true},
		{"REVIEWER", true},
		{"architect", true},
		{"coder", false},
		{"", false},
		{"scout-ds", false},
	}
	for _, c := range cases {
		if got := all.Enabled(c.src); got != c.want {
			t.Errorf("全开时 Enabled(%q)=%v，期望 %v", c.src, got, c.want)
		}
	}
	onlyArch := PairConfig{Architect: true}
	if onlyArch.Enabled("scout") || onlyArch.Enabled("reviewer") || !onlyArch.Enabled("architect") {
		t.Fatalf("只开 architect 时 Enabled 判定不符: %+v", onlyArch)
	}
	if (PairConfig{}).Enabled("scout") {
		t.Fatal("零值配置应三源全关")
	}
}

func TestSourceOf(t *testing.T) {
	twins := map[string][]string{
		"scout":    {"scout-ds", "scout-alt"},
		"reviewer": {"reviewer-ds"},
	}
	cases := []struct {
		agent, want string
	}{
		{"scout", "scout"},
		{"scout-ds", "scout"},
		{"scout-alt", "scout"},
		{"reviewer-ds", "reviewer"},
		{" reviewer ", "reviewer"},
		{"coder", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := SourceOf(c.agent, twins); got != c.want {
			t.Errorf("SourceOf(%q)=%q，期望 %q", c.agent, got, c.want)
		}
	}
	if got := SourceOf("scout", nil); got != "" {
		t.Fatalf("nil twins 应返回空串，得 %q", got)
	}
}
