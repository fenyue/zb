// detect_test.go：项目类型标签探测与解析——各特征命中/无命中（假根目录树）、
// 平台标签运行时叠加、首会话自动落库+事件、fail-open 降级。
package inject

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectProjectTags(t *testing.T) {
	cases := []struct {
		name  string
		setup func(dir string)
		want  []string
	}{
		{"golang", func(d string) { touch(t, filepath.Join(d, "go.mod")) }, []string{"golang"}},
		{"cpp-cmake", func(d string) { touch(t, filepath.Join(d, "CMakeLists.txt")) }, []string{"cpp"}},
		{"cpp-vcpkg", func(d string) { touch(t, filepath.Join(d, "vcpkg.json")) }, []string{"cpp"}},
		{"cpp-vcxproj", func(d string) { touch(t, filepath.Join(d, "app.vcxproj")) }, []string{"cpp"}},
		{"rust", func(d string) { touch(t, filepath.Join(d, "Cargo.toml")) }, []string{"rust"}},
		{"python", func(d string) {
			touch(t, filepath.Join(d, "requirements.txt"))
			touch(t, filepath.Join(d, "main.py"))
		}, []string{"python"}},
		{"python-no-py", func(d string) { touch(t, filepath.Join(d, "requirements.txt")) }, nil},
		{"webui-vue", func(d string) {
			touch(t, filepath.Join(d, "package.json"))
			touch(t, filepath.Join(d, "src", "App.vue"))
		}, []string{"webui"}},
		{"webui-index", func(d string) {
			touch(t, filepath.Join(d, "package.json"))
			touch(t, filepath.Join(d, "index.html"))
		}, []string{"webui"}},
		{"webui-pkg-only", func(d string) { touch(t, filepath.Join(d, "package.json")) }, nil},
		{"golang-beats-cpp", func(d string) {
			touch(t, filepath.Join(d, "go.mod"))
			touch(t, filepath.Join(d, "CMakeLists.txt"))
		}, []string{"golang"}}, // 语言维度按优先级互斥取一
		// 功能维度内容关键词叠加（补丁：语言互斥无叠加通道丢自家教训）。
		{"golang-zb-agents", func(d string) {
			touch(t, filepath.Join(d, "go.mod"))
			os.WriteFile(filepath.Join(d, "AGENTS.md"), []byte("# 本仓\n\n开发 zb 工具链。"), 0o644)
		}, []string{"golang", "zb"}},
		{"golang-plain-docs-no-stack", func(d string) {
			touch(t, filepath.Join(d, "go.mod"))
			os.WriteFile(filepath.Join(d, "AGENTS.md"), []byte("# 普通项目说明，无功能关键词"), 0o644)
		}, []string{"golang"}}, // 纯语言无关键词→单标签不叠加
		{"zb-standalone-word", func(d string) {
			touch(t, filepath.Join(d, "go.mod"))
			os.WriteFile(filepath.Join(d, "README.md"), []byte("用 zb 管理知识库"), 0o644)
		}, []string{"golang", "zb"}}, // \bzb\b 独立词命中
		{"empty", func(d string) { touch(t, filepath.Join(d, "notes.txt")) }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(dir)
			got := DetectProjectTags(dir)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("DetectProjectTags=%v want %v", got, tc.want)
			}
		})
	}
	// IO 异常（目录不存在）→ 空标签 fail-open，不 panic。
	if got := DetectProjectTags(filepath.Join(t.TempDir(), "nope")); got != nil {
		t.Errorf("不存在目录应 nil: %v", got)
	}
}

// TestDetectWalkLimit：深度 ≤2、文件数 ≤500 截断——超限不炸不挂，且
// 字典序排在第 500 名之后的特征文件确实不被收录（截断区分度）。
func TestDetectWalkLimit(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 600; i++ {
		touch(t, filepath.Join(dir, fmt.Sprintf("a%03d.txt", i)))
	}
	// go.mod 字典序在 a* 之后：600 文件先耗尽配额，go.mod（第 601 项）被截断。
	touch(t, filepath.Join(dir, "go.mod"))
	names, ok := shallowNames(dir)
	if !ok {
		t.Fatal("walk 应成功（截断非失败）")
	}
	if len(names) > detectWalkLimit {
		t.Fatalf("收集数 %d 超上限 %d", len(names), detectWalkLimit)
	}
	if names["go.mod"] {
		t.Fatal("go.mod 排在第 500 名之后，不应被收录（截断区分度失效）")
	}
	if got := DetectProjectTags(dir); got != nil {
		t.Errorf("截断后特征文件不命中应 nil: %v", got)
	}
}

// TestPlatformTagByGOOS：平台标签由运行时决定（windows/macos 命中；其余
// 平台返回空串=不叠加）。
func TestPlatformTagByGOOS(t *testing.T) {
	switch runtime.GOOS {
	case "windows":
		if PlatformTag() != "windows" {
			t.Fatalf("windows 平台标签不符: %q", PlatformTag())
		}
	case "darwin":
		if PlatformTag() != "macos" {
			t.Fatalf("darwin 平台标签不符: %q", PlatformTag())
		}
	}
}

// TestLiveProjectTags：实时探测组合（不落库，2026-09-13 定案）——探测结果
// ∪ 平台标签；同目录重复调用结果一致（确定性=落库等价）；探测+功能叠加
// 全链生效。
func TestLiveProjectTags(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "go.mod"))
	os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("开发 zb 工具链"), 0o644)

	tags := LiveProjectTags(dir)
	want := []string{"golang", "zb"}
	if pt := PlatformTag(); pt != "" {
		want = append(want, pt)
	}
	if !reflect.DeepEqual(tags, want) {
		t.Fatalf("LiveProjectTags=%v want %v", tags, want)
	}
	// 确定性：重复调用逐字一致（实时探测=落库等价的前提）。
	if again := LiveProjectTags(dir); !reflect.DeepEqual(tags, again) {
		t.Fatalf("重复探测不一致: %v vs %v", tags, again)
	}
}

// TestReadDocsHeadUTF8Boundary：4KB 切点恰落在多字节中文字符中间时必须
// 回退到 rune 边界——否则 ToValidUTF8 把残字节换空格，跨界关键词（"示例"）
// 被空格化撕裂 → 同项目标签抖动（2026-09-13 修复回归守卫）。字节预算
// 语义下跨界内容本就不在窗口内，修复保证的是"无残缺字节形态"：前缀以
// 完整 rune 结尾，绝不产生 "隐 " 这类撕裂尾巴。
func TestReadDocsHeadUTF8Boundary(t *testing.T) {
	// 构造 A（撕裂形态区分新旧）：4091 字节 ASCII 填充后 "示" 完整在预算
	// 内（4091..4093），"例" 占 4094..4096——切点 4096 落在其第 3 字节。
	// 旧版 data[:4096] 带 "例" 残 2 字节 → ToValidUTF8 空格化 → 尾部 "示 "；
	// 修复版回退 cut=4094 → 干净的 "示" 结尾。
	dir := t.TempDir()
	doc := strings.Repeat("a", 4091) + "示例工具文档"
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readDocsHead(dir, map[string]bool{"README.md": true})
	if want := strings.Repeat("a", 4091) + "示" + "\n"; got != want {
		t.Fatalf("撕裂构造：got %q 尾部（旧版形态为 \"示 \"）want 尾部 %q",
			got[len(got)-8:], want[len(want)-8:])
	}

	// 构造 B（预算内不误伤）："示例" 完整在预算内（4088..4093），
	// 切点 4096 落在其后 "工" 中间——回退不得吃掉预算内完整关键词。
	dir2 := t.TempDir()
	doc2 := strings.Repeat("a", 4088) + "示例工具文档"
	if err := os.WriteFile(filepath.Join(dir2, "README.md"), []byte(doc2), 0o644); err != nil {
		t.Fatal(err)
	}
	head2 := readDocsHead(dir2, map[string]bool{"README.md": true})
	if !strings.Contains(head2, "示例") {
		t.Fatalf("预算内完整关键词被回退误伤: %q 尾部", head2[len(head2)-8:])
	}
}

// TestReadDocsHeadVariantStable：大小写变体并存（README.md/readme.md）时
// 按字典序取最小，禁依赖 map 遍历序（Go 随机 → 同状态探测结果抖动）。
// 注：Windows/macOS 文件系统大小写不敏感，多变体名实际打开同一文件，
// 新旧实现本机均可读通；此测试守护"排序后恒选字典序最小变体 + 多次结果
// 逐字一致"契约，在大小写敏感平台（Linux）才能真正区分新旧实现。
func TestReadDocsHeadVariantStable(t *testing.T) {
	dir := t.TempDir()
	const body = "build zb tool"
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	first := ""
	for i := 0; i < 50; i++ {
		// 每轮重建 map 强制重排遍历序（Go map 序每实例随机）。
		names := map[string]bool{"readme.md": true, "README.md": true, "Readme.md": true}
		got := readDocsHead(dir, names)
		if i == 0 {
			first = got
			continue
		}
		if got != first {
			t.Fatalf("第 %d 次探测抖动: %q vs %q", i, got, first)
		}
	}
	if !strings.Contains(first, body) {
		t.Fatalf("选中变体内容不符: %q", first)
	}
}
