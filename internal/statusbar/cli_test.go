package statusbar

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestElevateCmdLineSpaces 提权命令行含空格路径回归（2026-11-25 实测
// PS5.1 ArgumentList 数组形态把 C:\Program Files 拆成 C:\Program）：所有
// 可变值必须带内嵌双引号，-FilePath 用 PS 单引号包裹。
func TestElevateCmdLineSpaces(t *testing.T) {
	cmd := elevateCmdLine(
		`C:\Program Files\ZCode\resources\bin\zb.exe`, "install",
		`C:\Program Files\ZCode\resources\app.asar`, `E:\.zcode_data\db`, 7900)
	for _, want := range []string{
		`-FilePath 'C:\Program Files\ZCode\resources\bin\zb.exe'`,
		`-ArgumentList '"statusbar" "install" "--elevated" "--asar" "C:\Program Files\ZCode\resources\app.asar" "--dataroot" "E:\.zcode_data\db" "--port" "7900"'`,
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("cmdStr 缺少片段:\n want: %s\n got:  %s", want, cmd)
		}
	}
	// 数组形态残留检测：逗号分隔的 PS 单引号元素已退役。
	if strings.Contains(cmd, "','") {
		t.Fatalf("ArgumentList 仍是数组形态（空格路径必拆）: %s", cmd)
	}
}

// TestDefaultPort 读 zb.port 正常值/缺失/坏值三路。
func TestDefaultPort(t *testing.T) {
	dir := t.TempDir()
	home := func(content string) string {
		t.Helper()
		if err := writeHomePort(t, dir, content); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	if got := DefaultPort(home("127.0.0.1:7960")); got != 7960 {
		t.Fatalf("正常端口: want 7960 got %d", got)
	}
	if got := DefaultPort(home("garbage")); got != 7900 {
		t.Fatalf("坏值兜底: want 7900 got %d", got)
	}
	if got := DefaultPort(t.TempDir()); got != 7900 { // 文件缺失
		t.Fatalf("缺失兜底: want 7900 got %d", got)
	}
}

// writeHomePort 在仿 home 布局写 ~/.zcode/zb.port。
func writeHomePort(t *testing.T, home, content string) error {
	t.Helper()
	return writeFileDeep(t, home, []string{".zcode", "zb.port"}, content)
}

// TestRunElevatedEnvelope 校验提权子进程 envelope 契约：坏 asar → error
// 字段非空且 result 为 null（父进程轮询以此判失败）。
func TestRunElevatedEnvelope(t *testing.T) {
	dataRoot := t.TempDir()
	err := runElevated("install", `C:\Program Files\nope.asar`, dataRoot, 7900)
	if err == nil {
		t.Fatal("坏 asar 应返回错误")
	}
	b, rerr := readFileDeep(t, dataRoot, []string{"statusbar", "elevated-result.json"})
	if rerr != nil {
		t.Fatalf("envelope 未落盘: %v", rerr)
	}
	var env struct {
		Op     string         `json:"op"`
		Error  string         `json:"error"`
		Result map[string]any `json:"result"`
	}
	if jerr := json.Unmarshal(b, &env); jerr != nil {
		t.Fatalf("envelope 非法 JSON: %v", jerr)
	}
	if env.Op != "install" || env.Error == "" || env.Result != nil {
		t.Fatalf("envelope 契约不符: %+v", env)
	}
}

// TestCheckDetectsStaleLoader 校验 needs_reinstall 捕捉同端口旧内容 loader
// （2026-11-25 真机形态：端口一致但 loader 是 404 旧路径，check 曾报 false）。
func TestCheckDetectsStaleLoader(t *testing.T) {
	// 已注入机器夹具带有效备份：重打前备份不可用会拒写（patch_test.go）。
	p, dataRoot := staleAsarWithBackup(t)
	out := Check(p, dataRoot, 7900)
	if out["needs_reinstall"] != true || out["state"] != "needs_reinstall" {
		t.Fatalf("旧 loader 应报 needs_reinstall: %+v", out)
	}
	// 修复后（重写为新 loader）：needs_reinstall=false
	a := mustOpen(t, p)
	if _, err := Install(a, dataRoot, 7900); err != nil {
		t.Fatalf("install: %v", err)
	}
	out2 := Check(p, dataRoot, 7900)
	if out2["needs_reinstall"] != false || out2["state"] != "injected" {
		t.Fatalf("新 loader 应报 injected: %+v", out2)
	}
}

// writeFileDeep 在根目录下按 elems 逐级建目录后写文件（测试假根专用）。
func writeFileDeep(t *testing.T, root string, elems []string, content string) error {
	t.Helper()
	path := root
	for _, e := range elems[:len(elems)-1] {
		path = filepath.Join(path, e)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(path, elems[len(elems)-1]), []byte(content), 0o644)
}

// readFileDeep 读取根目录下 elems 相对路径文件。
func readFileDeep(t *testing.T, root string, elems []string) ([]byte, error) {
	t.Helper()
	return os.ReadFile(filepath.Join(append([]string{root}, elems...)...))
}

// TestDarwinManualHint macOS 不可写分支（2026-11-25 backlog；2026-11-27
// 归因实测修正）：不启 PowerShell，提示含 App Management 授权指引+实际
// asar 路径+重跑指引；xattr 仅作启动损坏应急段保留。
func TestDarwinManualHint(t *testing.T) {
	const asar = `/Applications/ZCode.app/Contents/Resources/app.asar`
	err := darwinManualHint("install", asar)
	if err == nil {
		t.Fatal("不可写分支应返回错误")
	}
	msg := err.Error()
	for _, want := range []string{
		"App Management",
		"ssh 远程会话无法授权",
		"xattr -cr",
		`"` + asar + `"`,
		"zb statusbar install",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("提示缺少片段 %q:\n got: %s", want, msg)
		}
	}
}
