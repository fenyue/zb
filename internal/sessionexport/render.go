package sessionexport

import (
	"fmt"
	"html"
	"strings"
)

// RenderMarkdown 渲染为 Markdown（details 折叠块默认收起，查看器可交互
// 展开；结构：# 标题 → 引用行元信息 → 每轮 `---` + 角色标题 + 块序列）。
func RenderMarkdown(doc *Doc, o Opts) string {
	title := doc.Title
	if title == "" {
		title = doc.SessionID
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	model := doc.Model
	if model == "" {
		model = "?"
	}
	fmt.Fprintf(&b, "> 会话 `%s` · %s · 模型 %s · 目录 %s\n\n",
		doc.SessionID, doc.CreatedAt.Format("2006-01-02 15:04"), model, doc.Directory)
	for _, t := range doc.Turns {
		b.WriteString("---\n\n")
		b.WriteString("## " + roleLabel(t.Role) + "\n\n")
		var blocks []string
		for _, blk := range t.Blocks {
			if s := renderBlockMD(blk, o); s != "" {
				blocks = append(blocks, s)
			}
		}
		if len(blocks) > 0 {
			b.WriteString(strings.Join(blocks, "\n\n") + "\n\n")
		}
	}
	return b.String()
}

// renderBlockMD 单块 Markdown 渲染；IncludeReasoning=false 或空块返回 ""。
func renderBlockMD(blk Block, o Opts) string {
	switch v := blk.(type) {
	case TextBlock:
		return v.Text
	case ReasoningBlock:
		if !o.IncludeReasoning {
			return ""
		}
		return fmt.Sprintf("<details%s><summary>💭 思考过程</summary>\n\n%s\n\n</details>",
			detailsOpen(o), v.Text)
	case ToolBlock:
		return renderToolMD(v, o)
	}
	return ""
}

// renderToolMD 工具块：<details> 摘要（工具名+desc 截摘要）+command 的
// bash 围栏 +output 的无语言围栏。
func renderToolMD(tb ToolBlock, o Opts) string {
	summary := "🔧 工具 `" + tb.Tool + "`"
	if d := summarize(tb.Desc, 120); d != "" {
		summary += " " + d
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<details%s><summary>%s</summary>\n\n", detailsOpen(o), html.EscapeString(summary))
	if tb.Command != "" {
		f := mdFence(tb.Command)
		fmt.Fprintf(&b, "%sbash\n%s\n%s\n\n", f, tb.Command, f)
	}
	out := tb.Output
	if !tb.Truncated {
		// 装载期未截断（不限或未超限）时渲染期兜底再截（Opts 独立可用）。
		out, _ = truncateRunes(out, o.ToolOutputLimit)
	}
	if out != "" {
		f := mdFence(out)
		fmt.Fprintf(&b, "%s\n%s\n%s\n\n", f, out, f)
	}
	b.WriteString("</details>")
	return b.String()
}

// RenderHTML 渲染为自包含 HTML 文档（UTF-8 + 内联样式，供 PDF 无头打印
// 与浏览器直开）；ExpandDetails=true 时 details 带 open（存档全文可见）。
func RenderHTML(doc *Doc, o Opts) string {
	title := doc.Title
	if title == "" {
		title = doc.SessionID
	}
	model := doc.Model
	if model == "" {
		model = "?"
	}
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html><head><meta charset=\"utf-8\"><title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</title><style>" + htmlCSS + "</style></head><body>\n")
	fmt.Fprintf(&b, "<h1>%s</h1>\n", html.EscapeString(title))
	fmt.Fprintf(&b, "<blockquote>会话 <code>%s</code> · %s · 模型 %s · 目录 %s</blockquote>\n",
		html.EscapeString(doc.SessionID), doc.CreatedAt.Format("2006-01-02 15:04"),
		html.EscapeString(model), html.EscapeString(doc.Directory))
	for _, t := range doc.Turns {
		b.WriteString("<hr>\n<h2>" + html.EscapeString(roleLabel(t.Role)) + "</h2>\n")
		for _, blk := range t.Blocks {
			if s := renderBlockHTML(blk, o); s != "" {
				b.WriteString(s + "\n")
			}
		}
	}
	b.WriteString("</body></html>\n")
	return b.String()
}

// renderBlockHTML 单块 HTML 渲染；IncludeReasoning=false 或空块返回 ""。
func renderBlockHTML(blk Block, o Opts) string {
	switch v := blk.(type) {
	case TextBlock:
		if strings.TrimSpace(v.Text) == "" {
			return ""
		}
		return `<p class="text">` + html.EscapeString(v.Text) + "</p>"
	case ReasoningBlock:
		if !o.IncludeReasoning {
			return ""
		}
		return fmt.Sprintf("<details%s><summary>💭 思考过程</summary><div class=\"reasoning\">%s</div></details>",
			detailsOpen(o), html.EscapeString(v.Text))
	case ToolBlock:
		return renderToolHTML(v, o)
	}
	return ""
}

// renderToolHTML 工具块：details 摘要 + command/output 各一个 pre>code。
func renderToolHTML(tb ToolBlock, o Opts) string {
	summary := "🔧 工具 <code>" + html.EscapeString(tb.Tool) + "</code>"
	if d := summarize(tb.Desc, 120); d != "" {
		summary += " " + html.EscapeString(d)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<details%s><summary>%s</summary>", detailsOpen(o), summary)
	if tb.Command != "" {
		fmt.Fprintf(&b, "<pre class=\"cmd\"><code>%s</code></pre>", html.EscapeString(tb.Command))
	}
	out := tb.Output
	if !tb.Truncated {
		out, _ = truncateRunes(out, o.ToolOutputLimit)
	}
	if out != "" {
		fmt.Fprintf(&b, "<pre><code>%s</code></pre>", html.EscapeString(out))
	}
	b.WriteString("</details>")
	return b.String()
}

// roleLabel 角色标题（未知角色按助手，探针同款）。
func roleLabel(role string) string {
	if role == "user" {
		return "🧑 用户"
	}
	return "🤖 助手"
}

// detailsOpen ExpandDetails=true 时返回 " open" 属性。
func detailsOpen(o Opts) string {
	if o.ExpandDetails {
		return " open"
	}
	return ""
}

// mdFence 围栏选型：内容含 ``` 时升级四反引号防破栏。
func mdFence(content string) string {
	if strings.Contains(content, "```") {
		return "````"
	}
	return "```"
}

// summarize 摘要压行限长（desc 进 details 摘要行用）。
func summarize(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	r := []rune(s)
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// htmlCSS 内联样式（PDF 打印与直开共用，够用即可不追求排版完美）。
const htmlCSS = `body{font-family:"Microsoft YaHei",system-ui,sans-serif;max-width:900px;` +
	`margin:24px auto;padding:0 16px;line-height:1.6;color:#111}` +
	`blockquote{color:#555;border-left:3px solid #ccc;margin:8px 0;padding:2px 12px;background:#f7f7f8}` +
	`details{border:1px solid #ddd;border-radius:6px;padding:6px 10px;margin:8px 0;background:#fafafa}` +
	`summary{cursor:pointer;font-weight:600}` +
	`pre{background:#f2f2f4;padding:10px;border-radius:6px;overflow:auto;font-size:13px}` +
	`code{font-family:Consolas,Menlo,monospace}` +
	`p.text{white-space:pre-wrap}` +
	`.reasoning{white-space:pre-wrap;color:#444}` +
	`hr{border:none;border-top:1px solid #ddd;margin:20px 0}`
