package paths

import (
	"os"
	"path/filepath"
	"testing"
)

// 纪律：单测只注入假盘根（t.TempDir），绝不写真盘符根（如 E:\.zcode_data）。
func TestDataRootWithFakeDrives(t *testing.T) {
	home := t.TempDir()
	fakeD := t.TempDir() // 模拟"存在的盘 D:"
	// fakeE 不创建 → 模拟"不存在的盘 E:"

	// ① 首个存在的盘根胜出。
	got := DataRootWith([]string{fakeE(fakeD), fakeD}, home)
	want := filepath.Join(fakeD, DataDirName)
	if got != want {
		t.Fatalf("DataRootWith=%s 期望 %s", got, want)
	}
	// ② 列表全不存在 → home 回退。
	got = DataRootWith([]string{fakeE(fakeD)}, home)
	want = filepath.Join(home, DataDirName)
	if got != want {
		t.Fatalf("全不存在时 DataRootWith=%s 期望 %s", got, want)
	}
	// ③ 空列表（=非 Windows 缺省）→ home 回退。
	if got = DataRootWith(nil, home); got != filepath.Join(home, DataDirName) {
		t.Fatalf("空列表 DataRootWith=%s 期望 home 回退", got)
	}
	// ④ 防劫持：盘 A 存在但无 .zcode_data、盘 B 有 .zcode_data → 存量数据
	//    优先解析到盘 B（2026-11-11 VC6 光驱盘符劫持事故的回归锚点）。
	fakeB := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fakeB, DataDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	got = DataRootWith([]string{fakeD, fakeB}, home)
	want = filepath.Join(fakeB, DataDirName)
	if got != want {
		t.Fatalf("存量优先 DataRootWith=%s 期望 %s", got, want)
	}
}

// fakeE 返回一个大概率不存在的兄弟路径（与 fakeD 同前缀，模拟下一盘符）。
func fakeE(fakeD string) string {
	return filepath.Join(filepath.Dir(fakeD), filepath.Base(fakeD)+"-no-such-drive")
}

func TestDefaultDriveRootsPlatform(t *testing.T) {
	roots := defaultDriveRoots()
	switch {
	case os.PathSeparator == '\\': // Windows
		if len(roots) != 23 || roots[0] != "D:\\" || roots[22] != "Z:\\" {
			t.Fatalf("Windows 缺省盘根列表异常: %v", roots)
		}
	default:
		if len(roots) != 0 {
			t.Fatalf("非 Windows 平台缺省盘根列表应为空: %v", roots)
		}
	}
}

func TestSubDirsAndEnsureTreeAt(t *testing.T) {
	root := t.TempDir()
	// DataRoot 依赖真实环境（可能命中真盘 D:\），测试注入空盘根列表 + 假 home，
	// 断言收敛到 <假home>/.zcode_data 下（不触碰真实盘符根）。
	saved := DefaultDriveRoots
	t.Cleanup(func() { DefaultDriveRoots = saved })
	DefaultDriveRoots = nil
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	for _, tc := range []struct{ name, got, want string }{
		{"db", DBDir(), filepath.Join(root, DataDirName, "db")},
		{"backup", BackupDir(), filepath.Join(root, DataDirName, "backup")},
	} {
		if tc.got != tc.want {
			t.Fatalf("%s=%s 期望 %s", tc.name, tc.got, tc.want)
		}
	}
	if err := EnsureTree(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"db", "backup"} {
		if fi, err := os.Stat(filepath.Join(root, DataDirName, d)); err != nil || !fi.IsDir() {
			t.Fatalf("EnsureTree 后 %s 应存在", d)
		}
	}
	// 幂等重跑。
	if err := EnsureTreeAt(filepath.Join(root, DataDirName)); err != nil {
		t.Fatal(err)
	}
}
