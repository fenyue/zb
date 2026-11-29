// Package query 实现 zb query：FTS trigram（≥3 rune）+ LIKE 兜底（<3 rune）检索。
package query

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"zb/internal/parser"
	"zb/internal/store"
)

// Search 是检索后端（Run / mcp / httpapi 共用）：≥3 rune 走 FTS trigram MATCH
// （FTSPhrase 已按 FTS5 规则转义双引号），否则 LIKE 兜底（EscapeLike 转义通配符）。
// kind 合法性在此前置校验（契约先行）。
func Search(s *store.Store, kind, q string) ([]store.Entry, error) {
	if kind != store.KindLesson && kind != store.KindKnowledge && kind != store.KindEnv {
		return nil, fmt.Errorf("非法 kind %q（lesson|knowledge|env）", kind)
	}
	if utf8.RuneCountInString(q) >= 3 {
		return s.SearchMatch(kind, store.FTSPhrase(q)) // 查询词内双引号已按 FTS5 规则转义
	}
	return s.SearchLike(kind, "%"+store.EscapeLike(q)+"%")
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

// SearchTop 宽命中（命中数 >limit）的相关性截断检索：≥3 rune 走 FTS5 rank
// （bm25），<3 rune 的 LIKE 无 bm25 维持 id 序取前 limit——与 store 侧
// SearchMatchTop/SearchLikeTop 语义一致（mcp 层 searchTop 同构，此处为
// CLI 面复用而收敛进本包）。
func SearchTop(s *store.Store, kind, q string, limit int) ([]store.Entry, error) {
	if utf8.RuneCountInString(q) >= 3 {
		return s.SearchMatchTop(kind, store.FTSPhrase(q), limit)
	}
	return s.SearchLikeTop(kind, "%"+store.EscapeLike(q)+"%", limit)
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
