package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testdataKnowledge = "../../testdata/knowledge"

func readKB(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testdataKnowledge, name))
	if err != nil {
		t.Fatalf("读 testdata: %v", err)
	}
	return string(data)
}

// TestParseKnowledgeRealFiles 真实样本：变体 A（--- 围栏）与变体 B（裸式）各至少一个。
func TestParseKnowledgeRealFiles(t *testing.T) {
	// 变体 A。
	docA, err := ParseKnowledge("agent-script-vs-compiled-tools.md", readKB(t, "agent-script-vs-compiled-tools.md"))
	if err != nil {
		t.Fatalf("变体 A 解析失败: %v", err)
	}
	if !strings.Contains(docA.Title, "工具选型") {
		t.Errorf("变体 A 标题=%q", docA.Title)
	}
	if !strings.Contains(docA.Aliases, "golang") || !strings.Contains(docA.Aliases, "探针") {
		t.Errorf("变体 A aliases=%q", docA.Aliases)
	}
	if len(docA.AliasesList) < 5 || docA.AliasesList[0] != "python" {
		t.Errorf("aliases 切分=%v", docA.AliasesList)
	}

	// 变体 B（含中文文件名与 wikilink）。
	docB, err := ParseKnowledge("log-rotation.md", readKB(t, "log-rotation.md"))
	if err != nil {
		t.Fatalf("变体 B 解析失败: %v", err)
	}
	if !strings.Contains(docB.Title, "日志") {
		t.Errorf("变体 B 标题=%q", docB.Title)
	}
	if !strings.Contains(docB.Aliases, "轮转") {
		t.Errorf("变体 B aliases=%q", docB.Aliases)
	}

	// 全部 5 个条目文件都必须解析成功（两变体并存，缺一会丢条目——领域致命项）。
	for _, name := range []string{
		"agent-script-vs-compiled-tools.md",
		"log-rotation.md",
		"http-retry-backoff.md",
		"windows-coff-import-library-generation.md",
		"zcodecli-usage-db-analysis.md",
	} {
		if _, err := ParseKnowledge(name, readKB(t, name)); err != nil {
			t.Errorf("条目 %s 解析失败: %v", name, err)
		}
	}
}

func TestParseKnowledgeSpecialChars(t *testing.T) {
	content := "# 标题含 `反引号` 与 \"双引号\" 与 🚀\r\n\r\naliases: termA, 中文别名`x`\"y\", last\r\n\r\n## 适用条件\r\n正文 \\| 竖线\r\n"
	doc, err := ParseKnowledge("special.md", content)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Title != `标题含 `+"`反引号`"+` 与 "双引号" 与 🚀` {
		t.Errorf("特殊符号标题=%q", doc.Title)
	}
	if doc.AliasesList[1] != `中文别名`+"`x`"+`"y"` {
		t.Errorf("特殊符号别名=%v", doc.AliasesList)
	}
}

func TestParseKnowledgeErrors(t *testing.T) {
	if _, err := ParseKnowledge("noalias.md", "# 标题\n\n正文\n"); err == nil {
		t.Error("缺 aliases 应报错")
	}
	if _, err := ParseKnowledge("notitle.md", "正文直接开始\n"); err == nil {
		t.Error("缺 H1 标题应报错")
	}
	if _, err := ParseKnowledge("unclosed.md", "---\naliases: a, b\n正文\n"); err == nil {
		t.Error("围栏未闭合应报错")
	}
	if _, err := ParseKnowledge("empty.md", ""); err == nil {
		t.Error("空文件应报错")
	}
}

func TestParseKnowledgeIndex(t *testing.T) {
	index := ParseKnowledgeIndex(readKB(t, "INDEX.md"))
	if len(index) == 0 {
		t.Fatal("INDEX.md 零条目")
	}
	coff, ok := index["windows-coff-import-library-generation.md"]
	if !ok {
		t.Fatal("INDEX 缺 windows-coff 条目")
	}
	if coff.Domain != "交叉编译与构建" {
		t.Errorf("windows-coff 域=%q", coff.Domain)
	}
	if !strings.HasPrefix(coff.Summary, "自写 MSVC COFF") {
		t.Errorf("windows-coff summary=%q", coff.Summary)
	}
	if strings.Contains(coff.Summary, "验证") {
		t.Errorf("summary 未剥离尾部验证标注: %q", coff.Summary)
	}
	// 本机 5 条目文件必须全部在 INDEX 中有域与一句话。
	for _, name := range []string{
		"agent-script-vs-compiled-tools.md",
		"log-rotation.md",
		"http-retry-backoff.md",
		"zcodecli-usage-db-analysis.md",
	} {
		ie, ok := index[name]
		if !ok || ie.Domain == "" || ie.Summary == "" {
			t.Errorf("INDEX 条目 %s 不完整: %+v", name, ie)
		}
	}
	// 引用块（> 开头）的文件名不应被当成条目（INDEX 头部引用块含文件名列表）。
	if _, ok := index["INDEX.md"]; ok {
		t.Error("引用块内容被误认为条目")
	}
}
