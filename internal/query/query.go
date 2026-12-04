// Package query 实现 zb query 检索：词元按 Unicode 空白切分，单 token 沿用
// FTS trigram（≥3 rune）或 LIKE 兜底（<3 rune）；多 token 以最长可检索词为
// 种子取候选，其余词在 Go 侧按 title/summary/aliases 做 AND 过滤（整串包成
// 一个 FTS 短语会要求词在原文中连续，多词不连续必 0 命中）。handle（# 前缀
// 最短唯一后缀或可解析的纯 hex）直接解析为条目并按 kind 隔离；空查询维持
// LIKE '%%' 全量。
package query

import (
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"zb/internal/parser"
	"zb/internal/store"
)

// Search 是检索后端（Run / mcp / httpapi 共用）：单 token ≥3 rune 走 FTS
// trigram MATCH（FTSPhrase 已按 FTS5 规则转义双引号），<3 rune 走 LIKE 兜底
// （EscapeLike 转义通配符）；多 token 按 AND 语义命中（见 searchTokens）；
// 空查询维持 LIKE '%%' 全量。kind 合法性在此前置校验（契约先行）。
func Search(s *store.Store, kind, q string) ([]store.Entry, error) {
	if err := checkKind(kind); err != nil {
		return nil, err
	}
	tokens := splitTokens(q)
	if len(tokens) == 0 {
		return s.SearchLike(kind, "%%")
	}
	return searchTokens(s, kind, tokens, 0)
}

// checkKind 前置校验检索 kind（Run 另有 --kind 文案，语义相同）。
func checkKind(kind string) error {
	if kind != store.KindLesson && kind != store.KindKnowledge && kind != store.KindEnv {
		return fmt.Errorf("非法 kind %q（lesson|knowledge|env）", kind)
	}
	return nil
}

// splitTokens 按 Unicode 空白（含全角空格 U+3000）切分查询词元。
func splitTokens(q string) []string {
	return strings.FieldsFunc(q, unicode.IsSpace)
}

// token 是查询词元的解析结果：普通词参与字段 AND 过滤；handle 已由
// store.ResolveHandle 解析为唯一条目（entry_id 约束优先于字段匹配）。
type token struct {
	text   string
	handle bool
	entry  store.Entry
}

// searchTokens 执行词元检索：limit≤0=全量（id 序）；>0=宽命中截断口径
// （种子走 *Top，过滤后截 limit）。单 token 非 handle 路径保持历史逐字节
// 兼容；多 token 的 FTS/LIKE 表达式只由种子单 token 经 FTSPhrase/EscapeLike
// 构造，用户输入不裸拼进 MATCH。
func searchTokens(s *store.Store, kind string, raw []string, limit int) ([]store.Entry, error) {
	if len(raw) == 1 {
		return searchOne(s, kind, raw[0], limit)
	}
	ts, err := parseTokens(s, raw)
	if err != nil {
		return nil, err
	}
	// 全 handle：AND 语义要求各词元指向同一条目。不同句柄不可能同时命中，
	// allHandles 返回 false 后因无普通词种子而返回空。
	if h, ok := allHandles(ts); ok {
		return kindEntries(h, kind), nil
	}
	seed, ok := pickSeed(ts)
	if !ok {
		return nil, nil
	}
	var entries []store.Entry
	shortSeed := utf8.RuneCountInString(seed) < 3 // trigram 只索引 ≥3 字符
	if shortSeed {
		pattern := "%" + store.EscapeLike(seed) + "%"
		if limit > 0 {
			entries, err = s.SearchLikeTop(kind, pattern, topWindow(limit))
		} else {
			entries, err = s.SearchLike(kind, pattern)
		}
	} else {
		expr := store.FTSPhrase(seed)
		if limit > 0 {
			entries, err = s.SearchMatchTop(kind, expr, topWindow(limit))
		} else {
			entries, err = s.SearchMatch(kind, expr)
		}
	}
	if err != nil {
		return nil, err
	}
	kept := entries[:0]
	for _, e := range entries {
		if matchAllFields(e, ts, seed) {
			kept = append(kept, e)
		}
	}
	if limit > 0 && len(kept) > limit {
		kept = kept[:limit]
	}
	return kept, nil
}

// searchOne 单 token 检索：显式 #handle 解析失败即报错（fail-closed，含
// 歧义）；纯 hex 解析成功才按句柄处理，失败回退普通词；其余走历史分流
// （≥3 rune FTS，<3 rune LIKE），limit>0 时走对应 *Top 变体。
func searchOne(s *store.Store, kind, t string, limit int) ([]store.Entry, error) {
	if isExplicitHandle(t) {
		e, err := s.ResolveHandle(t)
		if err != nil {
			return nil, err
		}
		return kindEntries(e, kind), nil
	}
	if isPlainHex(t) {
		if e, err := s.ResolveHandle(t); err == nil {
			return kindEntries(e, kind), nil
		}
	}
	if utf8.RuneCountInString(t) >= 3 {
		if limit > 0 {
			return s.SearchMatchTop(kind, store.FTSPhrase(t), limit)
		}
		return s.SearchMatch(kind, store.FTSPhrase(t))
	}
	pattern := "%" + store.EscapeLike(t) + "%"
	if limit > 0 {
		return s.SearchLikeTop(kind, pattern, limit)
	}
	return s.SearchLike(kind, pattern)
}

// parseTokens 分类词元：显式 #handle 解析失败直接返回 ResolveHandle 的可读
// 错误；无 # 的纯 hex 可能是句柄也可能是普通词——解析成功才按句柄处理，
// 失败回退普通词，禁让普通查询因形态像 hex 而报错。
func parseTokens(s *store.Store, raw []string) ([]token, error) {
	out := make([]token, 0, len(raw))
	for _, t := range raw {
		if isExplicitHandle(t) {
			e, err := s.ResolveHandle(t)
			if err != nil {
				return nil, err
			}
			out = append(out, token{text: t, handle: true, entry: e})
			continue
		}
		if isPlainHex(t) {
			if e, err := s.ResolveHandle(t); err == nil {
				out = append(out, token{text: t, handle: true, entry: e})
				continue
			}
		}
		out = append(out, token{text: t})
	}
	return out, nil
}

// isExplicitHandle 判定显式句柄形态：'#' 前缀且归一化后为 ≥MinHandleLen 的
// 纯 hex。形态不符的 # 词（如字面量 "#issue"）保守按普通词检索——不能把
// 所有 # 开头词都判成句柄，否则会吞掉含 # 的正常查询。
func isExplicitHandle(t string) bool {
	if !strings.HasPrefix(t, "#") {
		return false
	}
	n := normalizeToken(t)
	return len(n) >= store.MinHandleLen && isHex(n)
}

// isPlainHex 判定纯 hex 句柄候选（≥MinHandleLen）；能否按句柄处理取决于
// ResolveHandle 是否唯一命中。
func isPlainHex(t string) bool {
	return len(t) >= store.MinHandleLen && isHex(t)
}

// normalizeToken 与 store 侧 handle 归一化同口径（去前导 '#'、去 '_'、小写），
// 仅用于形态预判；最终解析仍交给 store.ResolveHandle。
func normalizeToken(t string) string {
	t = strings.TrimPrefix(t, "#")
	t = strings.ReplaceAll(t, "_", "")
	return strings.ToLower(t)
}

// isHex 判定 ASCII 十六进制串（空串不算）。
func isHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// allHandles 判定是否全为 handle 词元且指向同一条目；指向不同条目时 AND
// 不可能命中，返回 false（调用方随后因无普通词种子返回空）。
func allHandles(ts []token) (store.Entry, bool) {
	var h store.Entry
	for i, t := range ts {
		if !t.handle {
			return store.Entry{}, false
		}
		if i == 0 {
			h = t.entry
			continue
		}
		if t.entry.EntryID != h.EntryID {
			return store.Entry{}, false
		}
	}
	return h, len(ts) > 0
}

// pickSeed 选种子：最长 ≥3 rune 普通词优先（可进 FTS trigram）；全是短词
// 时取最长短词（LIKE 兜底）。handle 不参与种子——句柄不保证出现在索引列。
func pickSeed(ts []token) (string, bool) {
	best, bestLen := "", 0
	shortBest, shortLen := "", 0
	for _, t := range ts {
		if t.handle {
			continue
		}
		n := utf8.RuneCountInString(t.text)
		switch {
		case n >= 3 && n > bestLen:
			best, bestLen = t.text, n
		case n < 3 && n > shortLen:
			shortBest, shortLen = t.text, n
		}
	}
	if best != "" {
		return best, true
	}
	if shortBest != "" {
		return shortBest, true
	}
	return "", false
}

// matchAllFields 对种子之外的其余词元做 AND 过滤：字段严格限定 entry_fts
// 索引列 title/summary/aliases；ToLower 对齐 trigram 的 ASCII 大小写不敏感。
// handle 词元按 entry_id 约束；种子由 FTS/LIKE 保证故跳过。
func matchAllFields(e store.Entry, ts []token, seed string) bool {
	title := strings.ToLower(e.Title)
	summary := strings.ToLower(e.Summary)
	aliases := strings.ToLower(e.Aliases)
	for _, t := range ts {
		if t.handle {
			if e.EntryID != t.entry.EntryID {
				return false
			}
			continue
		}
		if t.text == seed {
			continue
		}
		w := strings.ToLower(t.text)
		if !strings.Contains(title, w) && !strings.Contains(summary, w) &&
			!strings.Contains(aliases, w) {
			return false
		}
	}
	return true
}

// topWindow 是多词 SearchTop 的候选窗口：先取足够宽的种子结果再 AND 过滤，
// 过滤会淘汰种子命中，窗口不足会把真实命中挤出 limit。口径与 mcp profile
// 宽窗口先例一致（窗口=MaxQueryLimit；limit 更大时取 limit）。
func topWindow(limit int) int {
	if limit < MaxQueryLimit {
		return MaxQueryLimit
	}
	return limit
}

// kindEntries 把 handle 解析结果按 kind 隔离：跨 kind 一律视为无命中
// （句柄全局唯一，但检索面必须保持 kind 边界）。
func kindEntries(e store.Entry, kind string) []store.Entry {
	if e.Kind != kind {
		return nil
	}
	return []store.Entry{e}
}

// 查询 limit 归一界（T6 补 CLI 面，与 internal/mcp/mcp.go clampLimit 同语义
// 同界）：缺省（含 ≤0 非法值）回默认值，超上限钳到上限。
const (
	DefaultQueryLimit = 20
	MaxQueryLimit     = 100
)

// ClampLimit 归一查询 limit：≤0（缺省/非法负值）回默认，超上限钳到上限。
func ClampLimit(n int) int {
	if n <= 0 {
		return DefaultQueryLimit
	}
	if n > MaxQueryLimit {
		return MaxQueryLimit
	}
	return n
}

// SearchTop 宽命中（命中数 >limit）的相关性截断检索：单 token ≥3 rune 走
// FTS5 rank（bm25），<3 rune 的 LIKE 无 bm25 维持 id 序取前 limit；多 token
// 走种子 *Top 宽窗口（topWindow）再 AND 过滤截 limit——窗口内过滤后可能
// 少于 limit（近似口径，调用方已由 Search 得到精确命中总数）。handle 词元
// 与 Search 同规则解析（显式 # 失败 fail-closed）。
func SearchTop(s *store.Store, kind, q string, limit int) ([]store.Entry, error) {
	if limit <= 0 {
		return nil, nil // 与 SQL LIMIT 0 同语义；调用方均先经 ClampLimit
	}
	tokens := splitTokens(q)
	if len(tokens) == 0 {
		return s.SearchLikeTop(kind, "%%", limit)
	}
	return searchTokens(s, kind, tokens, limit)
}

// Run 执行检索并把结果写入 w。kind 必须是 lesson/knowledge/env；
// lesson 结果展开 根因/正确模式（解析自正文条目行），knowledge/env 可选
// --full 输出全文。
// limit 归一界见 ClampLimit（≤0 回默认 20，>100 钳 100）；命中超 limit 时按
// 相关性截断并在末尾追加提示行（对齐 mcp lessons_query/knowledge_query 先例）。
func Run(s *store.Store, kind, q string, full bool, limit int, w io.Writer) error {
	if kind != store.KindLesson && kind != store.KindKnowledge && kind != store.KindEnv {
		return fmt.Errorf("非法 --kind %q（lesson|knowledge|env）", kind)
	}
	entries, err := Search(s, kind, q)
	if err != nil {
		return err
	}
	// handle 的唯一性依赖全表（后缀比较），一次全表取后逐条复用；
	// 无条目时零行扫描开销可忽略（zb query 已至少命中一次全表检索）。
	handles, err := s.HandleMap()
	if err != nil {
		return err
	}

	limit = ClampLimit(limit)
	total := len(entries)
	truncated := false
	if total > limit {
		// 截断走相关性序（FTS bm25 / LIKE id 序），与 mcp 面 searchTop 同构；
		// 未截断的窄查询维持 Search 原序（id 序），行为逐字节不变。
		if entries, err = SearchTop(s, kind, q, limit); err != nil {
			return err
		}
		truncated = true
	}

	fmt.Fprintf(w, "共 %d 条命中（kind=%s q=%q）\n", total, kind, q)
	for i, e := range entries {
		// handle=entry_id 最短唯一后缀（zb bump/edit/remove --handle 的寻址形态）；
		// id=数字 entry.id 为 legacy（rebuild 重建投影会重排），删除/编辑前以
		// 本次 query 输出为准。
		fmt.Fprintf(w, "[%d] id=%d entry_id=%s handle=%s shard=%s ref=%s hits=%d\n",
			i+1, e.ID, e.EntryID, handles[e.EntryID], e.Shard, e.Ref, e.HitCount)
		switch kind {
		case store.KindLesson:
			root, fix := rootAndFix(s, e)
			fmt.Fprintf(w, "  摘要: %s\n", e.Title)
			fmt.Fprintf(w, "  根因: %s\n", root)
			fmt.Fprintf(w, "  正确模式: %s\n", fix)
		case store.KindKnowledge:
			fmt.Fprintf(w, "  标题: %s\n", e.Title)
			fmt.Fprintf(w, "  摘要: %s\n", e.Summary)
			if e.Aliases != "" {
				fmt.Fprintf(w, "  别名: %s\n", e.Aliases)
			}
			if full {
				body, ok, err := s.GetBody(e.EntryID)
				if err != nil {
					return err
				}
				if ok {
					fmt.Fprintf(w, "  ---- 全文 ----\n%s\n", strings.TrimRight(body, "\n"))
				}
			}
		case store.KindEnv:
			fmt.Fprintf(w, "  标题: %s\n", e.Title)
			fmt.Fprintf(w, "  摘要: %s\n", e.Summary)
			if e.Tags != "" {
				fmt.Fprintf(w, "  tags: %s\n", e.Tags)
			}
			if full {
				body, ok, err := s.GetBody(e.EntryID)
				if err != nil {
					return err
				}
				if ok {
					fmt.Fprintf(w, "  ---- 全文 ----\n%s\n", strings.TrimRight(body, "\n"))
				}
			}
		}
	}
	if truncated {
		// 提示行措辞对齐 mcp 面 knowledgeText/lessonsText（参数指向 CLI flag）。
		fmt.Fprintf(w, "提示：命中共 %d 条，已按相关性取前 %d 条；收窄查询词或传 --limit 查看更多。\n", total, len(entries))
	}
	return nil
}

// rootAndFix 从 lesson 正文条目行解析 根因/正确模式（字段 4/5）。
func rootAndFix(s *store.Store, e store.Entry) (string, string) {
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil || !ok {
		return "<正文缺失>", ""
	}
	fields := parser.SplitLessonFields(body)
	if len(fields) != 5 {
		return body, "" // 非常规条目行：退化为原样展示
	}
	return fields[3], fields[4]
}
