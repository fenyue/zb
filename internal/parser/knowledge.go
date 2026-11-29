// knowledge 条目文件与 INDEX.md 解析（scout 报告 #4：frontmatter 两变体并存）。
package parser

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	aliasesLineRe = regexp.MustCompile(`^aliases:\s*(.*?)\s*$`)
	h1Re          = regexp.MustCompile(`^#\s+(.+?)\s*$`)
	indexEntryRe  = regexp.MustCompile(`^-\s+(\S+\.md)\s+—\s+(.+?)\s*$`)
	domainRe      = regexp.MustCompile(`^##\s+([^（(]+?)\s*[（(]`)
	verifyTailRe  = regexp.MustCompile(`\s*（验证[^）]*）\s*$`)
)

// KnowledgeDoc 是 knowledge 条目文件的解析产物（入库体=源文件全文，此处只提取元数据）。
type KnowledgeDoc struct {
	Title       string // H1 标题
	Aliases     string // aliases 行原始值（", " 分隔，字节原样）
	AliasesList []string
}

// ParseKnowledge 解析一个 knowledge 条目文件，兼容两种 frontmatter 变体：
//   - 变体 A（--- 围栏）：L1 "---"，围栏内 aliases 行，围栏后首个 H1 为标题；
//   - 变体 B（裸式）：L1 即 H1 标题，其后数行内出现裸 aliases 行。
//
// 标题缺失或 aliases 行缺失都视为损坏，返回错误（fail-closed）。
func ParseKnowledge(name, content string) (KnowledgeDoc, error) {
	lines := splitLogicalLines(content)
	if len(lines) == 0 {
		return KnowledgeDoc{}, fmt.Errorf("knowledge 文件 %s 为空", name)
	}
	if strings.TrimSpace(lines[0]) == "---" {
		return parseKnowledgeFenced(name, lines)
	}
	return parseKnowledgeBare(name, lines)
}

// parseKnowledgeFenced 变体 A：--- / aliases: ... / --- 围栏。
func parseKnowledgeFenced(name string, lines []string) (KnowledgeDoc, error) {
	doc := KnowledgeDoc{}
	closed := false
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			closed = true
			continue
		}
		if !closed {
			if m := aliasesLineRe.FindStringSubmatch(lines[i]); m != nil {
				doc.Aliases = m[1]
			}
		} else if m := h1Re.FindStringSubmatch(lines[i]); m != nil {
			doc.Title = m[1]
			break
		}
	}
	return validateKnowledge(name, doc, closed)
}

// parseKnowledgeBare 变体 B：L1 H1 标题 + 裸 aliases 行。
func parseKnowledgeBare(name string, lines []string) (KnowledgeDoc, error) {
	doc := KnowledgeDoc{}
	if m := h1Re.FindStringSubmatch(lines[0]); m != nil {
		doc.Title = m[1]
	}
	// aliases 行约定在文件头部（L3 附近），只扫前 10 行防误吃正文。
	for i := 1; i < len(lines) && i <= 10; i++ {
		if m := aliasesLineRe.FindStringSubmatch(lines[i]); m != nil {
			doc.Aliases = m[1]
			break
		}
	}
	return validateKnowledge(name, doc, true)
}

func validateKnowledge(name string, doc KnowledgeDoc, structureOK bool) (KnowledgeDoc, error) {
	if doc.Title == "" {
		return KnowledgeDoc{}, fmt.Errorf("knowledge 文件 %s 缺 H1 标题", name)
	}
	if !structureOK {
		return KnowledgeDoc{}, fmt.Errorf("knowledge 文件 %s 的 --- 围栏未闭合", name)
	}
	if doc.Aliases == "" {
		return KnowledgeDoc{}, fmt.Errorf("knowledge 文件 %s 缺 aliases 行", name)
	}
	doc.AliasesList = strings.Split(doc.Aliases, ", ")
	return doc, nil
}

// IndexEntry 描述 INDEX.md 中一个条目行（域 + 一句话描述）。
type IndexEntry struct {
	File    string // 条目文件名（含 .md）
	Domain  string // 所属域节标题（去关键词括号）
	Summary string // 一句话描述（去尾部 "（验证 …）"）
}

// ParseKnowledgeIndex 解析 INDEX.md：域节 `## <域名>（关键词）` + 条目行
// `- 文件名.md — 一句话（验证 YYYY-MM）`。引用块（> 开头）与格式不符的行跳过。
func ParseKnowledgeIndex(content string) map[string]IndexEntry {
	out := make(map[string]IndexEntry)
	domain := ""
	for _, raw := range splitLogicalLines(content) {
		if m := domainRe.FindStringSubmatch(raw); m != nil {
			domain = m[1]
			continue
		}
		if m := indexEntryRe.FindStringSubmatch(raw); m != nil && domain != "" {
			out[m[1]] = IndexEntry{
				File:    m[1],
				Domain:  domain,
				Summary: verifyTailRe.ReplaceAllString(m[2], ""),
			}
		}
	}
	return out
}

// splitLogicalLines 按逻辑行切分（CRLF/LF 均剥行尾，保留行内字节）。
func splitLogicalLines(content string) []string {
	lines := strings.Split(content, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	// 文件尾换行产生的末尾空串丢弃，其余空行保留（结构定位需要）。
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}
