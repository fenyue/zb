// handle.go：entry_id 的短句柄（handle）生成与解析（T4）。
//
// 背景：schema v2 起 lesson 的 ref 允许重复（展示序号），人读/人用的寻址改由
// entry_id 承担。但 entry_id（zb_<host4>_<unixms>_<rand4hex>，约 30 字符）打字
// 成本高，故取其「最短唯一后缀」作为句柄（如 ce1e）。
//
// 定义与比较口径：
//   - 归一化：去首尾空白、去前导 '#'、删除全部 '_'、转小写（大小写与下划线不敏感）；
//   - 最小长度 4 字符（字符，非字节），撞车自动加长至全 ID；
//   - 「唯一」按后缀比较：handle 的归一化后缀只能命中一个 entry_id 的归一化形态。
//
// 注意 canonical handle 的选取必须检查「是其它条目的后缀」而不只是同长度后缀：
// 若 A 的后缀 ce1e 与 B 的更长后缀 7ce1e 共存，只看 4 位会误判 ce1e 唯一，
// 而 ResolveHandle("ce1e") 会同时命中 A 与 B（B 也以 ce1e 结尾）→ 永久歧义。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// minHandleLen 是 handle 最小长度（字符）。
const minHandleLen = 4

// normalizeHandle 统一 handle/entry_id 的比较形态：trim、去前导 '#'、去 '_'、小写。
// 例："#CE1E" → "ce1e"；"zb_host_1789063371767_ce1e" → "zbhost1789063371767ce1e"。
func normalizeHandle(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimPrefix(h, "#")
	h = strings.ReplaceAll(h, "_", "")
	return strings.ToLower(h)
}

// HandleMap 一次全表取 entry_id 并返回 entryID → 最短唯一后缀（canonical handle）。
// 批量渲染（query 输出、错误候选清单）用它替代逐条解析，避免 N 次全表扫。
func (s *Store) HandleMap() (map[string]string, error) {
	rows, err := s.index.Query(`SELECT entry_id FROM entry`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return shortestHandles(ids), nil
}

// shortestHandles 计算每条的 canonical handle：最短后缀 s（≥minHandleLen）使 s
// 不是任何其它条目的后缀。全库几百条量级，O(条目数×ID长度) 的表构建足够。
// 归一化后仍无法与其它 ID 区分（理论边界：不同 entry_id 去 '_' 后同形）时
// 退回完整原 ID——ResolveHandle 对其会 fail-closed 列出候选，不静默选一条。
func shortestHandles(ids []string) map[string]string {
	norm := make([]string, len(ids))
	// suffixCount[s] = 归一化形态以 s 结尾的条目数（每条每长度计一次）。
	suffixCount := make(map[string]int, len(ids)*8)
	for i, id := range ids {
		n := normalizeHandle(id)
		norm[i] = n
		for l := minHandleLen; l <= len(n); l++ {
			suffixCount[n[len(n)-l:]]++
		}
	}
	out := make(map[string]string, len(ids))
	for i, id := range ids {
		n := norm[i]
		h := ""
		for l := minHandleLen; l <= len(n); l++ {
			if suffixCount[n[len(n)-l:]] == 1 {
				h = n[len(n)-l:]
				break
			}
		}
		if h == "" {
			h = id
		}
		out[id] = h
	}
	return out
}

// ResolveHandle 把用户输入的 handle（或完整 entry_id）解析为唯一条目。
// 归一化后长度 <4 直接拒绝；后缀匹配 0 命中报错、>1 命中列全部候选 entry_id
// 并报错（fail-closed：禁任取一条）。
func (s *Store) ResolveHandle(h string) (Entry, error) {
	norm := normalizeHandle(h)
	if norm == "" {
		return Entry{}, fmt.Errorf("handle 不能为空（给 entry_id 的最短唯一后缀，如 ce1e）")
	}
	if utf8.RuneCountInString(norm) < minHandleLen {
		return Entry{}, fmt.Errorf("handle 至少 %d 字符（得 %q，归一化后 %d 个字符）",
			minHandleLen, h, utf8.RuneCountInString(norm))
	}

	rows, err := s.index.Query(`SELECT ` + entryCols + ` FROM entry ORDER BY id`)
	if err != nil {
		return Entry{}, err
	}
	defer rows.Close()
	var matches []Entry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return Entry{}, err
		}
		if strings.HasSuffix(normalizeHandle(e.EntryID), norm) {
			matches = append(matches, e)
		}
	}
	if err := rows.Err(); err != nil {
		return Entry{}, err
	}

	switch len(matches) {
	case 0:
		return Entry{}, fmt.Errorf("handle %q 无匹配条目（不是任何 entry_id 的后缀；用 zb query 查看 handle=）", norm)
	case 1:
		return matches[0], nil
	}
	// 多命中：列完整 entry_id（附 canonical handle 便于直接复制加长形态）。
	handles, err := s.HandleMap()
	if err != nil {
		return Entry{}, err
	}
	cands := make([]string, 0, len(matches))
	for _, e := range matches {
		cands = append(cands, fmt.Sprintf("%s=%s", handles[e.EntryID], e.EntryID))
	}
	sort.Strings(cands)
	return Entry{}, fmt.Errorf("handle %q 命中 %d 条（%s）：请加长 handle 或用完整 entry_id",
		norm, len(matches), strings.Join(cands, "、"))
}

// BumpEntryID 按 entry_id（唯一身份）bump lesson/knowledge/env 的 hit_count。
// 与 BumpLesson 同一写通道（PutEntry 单事务单入口不变量不变）；
// 其余 kind 拒绝（hit_count 服务于 lessons 注入排序与 knowledge/env 命中闭环）。
func (s *Store) BumpEntryID(entryID string, today time.Time) error {
	e, err := scanEntry(s.index.QueryRow(`SELECT `+entryCols+` FROM entry WHERE entry_id=?`, entryID))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("条目 entry_id=%s 不存在", entryID)
	}
	if err != nil {
		return err
	}
	if e.Kind != KindLesson && e.Kind != KindKnowledge && e.Kind != KindEnv {
		return fmt.Errorf("entry_id=%s 是 %s 条目，bump 只支持 lesson/knowledge/env", entryID, e.Kind)
	}
	_, err = s.bumpEntry(e, today)
	return err
}
