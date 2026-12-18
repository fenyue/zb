package opensync

import (
	"regexp"
	"strings"

	"zb/internal/guard"
)

const (
	snippetHeadRunes = 4
	redactedToken    = "[REDACTED]"
)

// urlCredentialRe 匹配 http/https 地址中 `://` 之后到最后一个 `@` 之前的用
// 户与口令部分：口令里含未编码的 @ 时仍整体覆盖（重复匹配以 @ 结尾的段直到
// 边界前最后一个 @），边界为斜杠、空白、引号与尖括号；ssh/git 协议不动。
var urlCredentialRe = regexp.MustCompile(`(?i)(https?://)(?:[^/\s"'<>@]*@)+`)

// redactURLCredentials 把网址里的用户与口令整体替换为占位符，保留协议、
// 主机与路径；ssh://、git:// 等非 http(s) 地址与无凭据地址不匹配。
func redactURLCredentials(text string) string {
	if !strings.Contains(text, "://") {
		return text
	}
	return urlCredentialRe.ReplaceAllString(text, "${1}"+redactedToken+"@")
}

// MaskSnippet 把命中内容打码为「最多前 4 个字符加省略号」；命中内容长度
// <= 4 时用等长 * 遮掩后再加省略号，保证完整原文绝不原样打出。
func MaskSnippet(match string) string {
	runes := []rune(match)
	if len(runes) == 0 {
		return "..."
	}
	if len(runes) <= snippetHeadRunes {
		return strings.Repeat("*", len(runes)) + "..."
	}
	return string(runes[:snippetHeadRunes]) + "..."
}

// RedactSecrets 把文本中的密钥形态替换为占位符（统一脱敏出口：CLI 错误、
// git 调用错误与检查报告共用；复用 guard.FindSecretHits 同一份判定）。
// 重叠的命中区间先合并再替换，避免内层命中的尾部残留明文。
func RedactSecrets(text string) string {
	text = redactURLCredentials(text)
	hits := guard.FindSecretHits(text)
	if len(hits) == 0 {
		return text
	}
	// FindSecretHits 已按 Start 升序返回：裁剪越界后合并重叠（含相接）区间。
	spans := make([][2]int, 0, len(hits))
	for _, h := range hits {
		start, end := h.Start, h.End
		if start < 0 {
			start = 0
		}
		if end > len(text) {
			end = len(text)
		}
		if start >= end {
			continue
		}
		if n := len(spans); n > 0 && start <= spans[n-1][1] {
			if end > spans[n-1][1] {
				spans[n-1][1] = end
			}
			continue
		}
		spans = append(spans, [2]int{start, end})
	}
	var b strings.Builder
	last := 0
	for _, sp := range spans {
		start, end := sp[0], sp[1]
		if start < last {
			start = last
		}
		if start >= end {
			continue
		}
		b.WriteString(text[last:start])
		b.WriteString(redactedToken)
		last = end
	}
	b.WriteString(text[last:])
	return b.String()
}
