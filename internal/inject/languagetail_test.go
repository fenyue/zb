// LanguageTail 语言速查节恰时注入测试（2026-11-16）：tags→节映射抽取、
// 不映射标签空串、文件缺失空串、节名前缀边界、超 2000B 截断尾注。
package inject

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRef(t *testing.T, home, content string) {
	t.Helper()
	dir := filepath.Join(home, ".zcode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS-REF.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLanguageTail(t *testing.T) {
	home := t.TempDir()
	writeRef(t, home, "# 头部说明（不属任何节）\n\n## §C++\nC++ 速查内容一行\n\n## §Go\nGo 速查内容一行\n\n## §Rust\nRust 速查\n\n## §Python 长尾\npy 长尾\n\n## §杂项\n非语言节\n")

	// go 只抽 §Go（含标题行），不夹带其他节。
	out := LanguageTail(home, []string{"go"})
	if !strings.Contains(out, "## §Go") || !strings.Contains(out, "Go 速查内容一行") {
		t.Fatalf("go 应抽 §Go 含标题行：%q", out)
	}
	if strings.Contains(out, "Rust") || strings.Contains(out, "py 长尾") {
		t.Fatalf("go 不应夹带其他节：%q", out)
	}

	// cpp 映射 §C++（2026-11-29 补）。
	if out := LanguageTail(home, []string{"cpp"}); !strings.Contains(out, "## §C++") || !strings.Contains(out, "C++ 速查内容一行") {
		t.Fatalf("cpp 应抽 §C++：%q", out)
	}

	// 不映射标签（general/windows/toolchain/zcode/experiment）→ 空串。
	if out := LanguageTail(home, []string{"general", "windows", "toolchain", "zcode", "experiment"}); out != "" {
		t.Fatalf("不映射标签应为空串：%q", out)
	}

	// 前缀+边界匹配：python 命中真实标题「Python 长尾」；多节按 tags 序拼接。
	out = LanguageTail(home, []string{"rust", "python"})
	if !strings.Contains(out, "## §Rust") || !strings.Contains(out, "## §Python 长尾") || !strings.Contains(out, "py 长尾") {
		t.Fatalf("rust+python 应各抽一节：%q", out)
	}
	if i, j := strings.Index(out, "§Rust"), strings.Index(out, "§Python"); i > j {
		t.Fatalf("应按 tags 顺序拼接：%q", out)
	}

	// 文件缺失 → 空串（fail-open）；空 homeDir 同。
	if out := LanguageTail(t.TempDir(), []string{"go"}); out != "" {
		t.Fatalf("文件缺失应为空串：%q", out)
	}
	if out := LanguageTail("", []string{"go"}); out != "" {
		t.Fatalf("空 homeDir 应为空串：%q", out)
	}

	// 超上限：字节边界截断+「（截断）」尾注，总长恒 ≤languageTailMaxBytes（2026-11-16
	// 审计 P2-2：尾注计入预算预留，禁截断后再追加越界）。
	writeRef(t, home, "## §Go\n"+strings.Repeat("字", 1200)+"\n")
	out = LanguageTail(home, []string{"go"})
	if !strings.HasSuffix(out, "（截断）") {
		t.Fatalf("超长应带截断尾注：…%q", out[max(0, len(out)-40):])
	}
	if len(out) > languageTailMaxBytes {
		t.Fatalf("截断后总长应 ≤%dB，得 %d", languageTailMaxBytes, len(out))
	}

	// 三级标题非节边界（审计 P2-2）：### 行留在节内，不劈断、节名不带 #。
	writeRef(t, home, "## §Go\nGo 一级内容\n### §Go 内部小节\nGo 三级内容\n\n## §Rust\nRust 速查\n")
	out = LanguageTail(home, []string{"go"})
	if !strings.Contains(out, "### §Go 内部小节") || !strings.Contains(out, "Go 三级内容") {
		t.Fatalf("三级标题应留在 §Go 节内不劈断：%q", out)
	}
	if strings.Contains(out, "Rust 速查") {
		t.Fatalf("go 不应抽到 §Rust 节：%q", out)
	}
}
