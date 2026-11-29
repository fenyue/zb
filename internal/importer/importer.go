// Package importer 实现 lessons/knowledge 源目录到 ZKB 双库的导入与对账。
// 对账纪律（领域致命项 1：迁移丢条目）：先全量解析与对账，全部通过才落库；
// 任何不匹配（条目数/计数键/正文）导入整体失败（fail-closed）。
package importer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"zb/internal/parser"
	"zb/internal/store"
)

// Stats 是一次导入的操作统计。
type Stats struct {
	Adds, Updates, Noops int
}

func (st *Stats) record(op string) {
	switch op {
	case store.OpAdd:
		st.Adds++
	case store.OpUpdate:
		st.Updates++
	case "noop":
		st.Noops++
	}
}

// refKey 是一条 md 行在本批导入内的消费记账键（kind+shard+ref）。
type refKey struct{ kind, shard, ref string }

// consumedLedger 记录本批导入已实际落到的 entry_id。
//
// 存在理由（P0）：schema v2 起 lesson 的 ref 允许重复，含重复号的库导出成 md
// 后会出现两行同号。逐行 PutEntry 时第二行仍是「1 条命中 → 按 ref 更新」，
// 会把第一行刚写入的那条覆盖掉——导入口径静默丢条目。故本批已消费的
// entry_id 必须从后续同号行的候选中剔除。
//
// 过滤口径按 kind+ref 取全分片并集：EntriesByRef 本身不含 shard，跨分片同号
// 时若只看本行 shard，会把别的分片本批新增的行当成唯一候选并改掉它的 shard
// （同样是静默覆盖）。
type consumedLedger map[refKey]map[string]bool

func newConsumedLedger() consumedLedger { return make(consumedLedger) }

// mark 记录一行实际落到的 entry_id。
func (l consumedLedger) mark(kind, shard, ref, entryID string) {
	k := refKey{kind: kind, shard: shard, ref: ref}
	ids := l[k]
	if ids == nil {
		ids = make(map[string]bool, 1)
		l[k] = ids
	}
	ids[entryID] = true
}

// consumed 报告 entryID 是否已被本批其它行消费（同 kind+ref 任一分片）。
func (l consumedLedger) consumed(kind, ref, entryID string) bool {
	for k, ids := range l {
		if k.kind == kind && k.ref == ref && ids[entryID] {
			return true
		}
	}
	return false
}

// putResolved 按 schema v2 身份语义落库一条导入条目（(kind,ref) 去唯一化后
// ref 可重复，导入须自行消歧，禁任取首行、禁静默覆盖）：
//   - 候选 = EntriesByRef(kind, ref) 剔除本批已消费的 entry_id；
//   - 0 条 → 新增（允许重复号）；
//   - 1 条 → 按 ref 更新该条（「改 md 再导入即更新」的既有工作流）；EntryID
//     显式指定——本批已消费的同号行仍在库中，按 (kind,ref) 定位会看到多行
//     而误报歧义；
//   - >1 条 → content_hash 二次匹配：恰好 1 条同正文 → 按该 entry_id 精确
//     更新（字段全同即 noop）；0 条 → 新增并保持该 ref（允许重复号）；≥2 条
//     同 hash（正文完全相同的重复条目）→ fail-closed 列候选。
//
// 返回实际落到的 (op, entry_id)：调用方须记入 consumedLedger（批内防覆盖）。
func putResolved(s *store.Store, p store.Payload, used consumedLedger) (string, string, error) {
	cands, err := s.EntriesByRef(p.Kind, p.Ref)
	if err != nil {
		return "", "", err
	}
	avail := make([]store.Entry, 0, len(cands))
	for _, c := range cands {
		if !used.consumed(p.Kind, p.Ref, c.EntryID) {
			avail = append(avail, c)
		}
	}
	if len(avail) == 0 {
		id, err := s.AddEntry(p)
		if err != nil {
			return "", "", err
		}
		return store.OpAdd, id, nil
	}
	if len(avail) == 1 {
		p.EntryID = avail[0].EntryID // 唯一候选：按它更新（等价旧「1 条命中」语义）
		op, id, err := s.PutEntry(p)
		return op, id, err
	}
	hash := store.HashBody(p.Body)
	var hits []store.Entry
	for _, c := range avail {
		if c.ContentHash == hash {
			hits = append(hits, c)
		}
	}
	switch len(hits) {
	case 0:
		id, err := s.AddEntry(p)
		if err != nil {
			return "", "", err
		}
		return store.OpAdd, id, nil
	case 1:
		p.EntryID = hits[0].EntryID // 精确身份：同 ref 多条时的消歧键
		op, id, err := s.PutEntry(p)
		return op, id, err
	}
	ids := make([]string, len(hits))
	for i := range hits {
		ids[i] = hits[i].EntryID
	}
	return "", "", failClosed("%s %s#%s 命中 %d 条同正文条目（entry_id=%s），无法消歧",
		p.Kind, p.Shard, p.Ref, len(hits), strings.Join(ids, ", "))
}

// ImportLessons 导入 lessons 目录：6 分片 md + counts.json（两层
// {"片段":{"裸编号":int}}），counts 计数并入 entry.hit_count。
//
// 对账断言：每个片段 md 条目编号集合 == counts.json 键集合（双向），
// counts 有而 md 无（或反之）均导致整体失败；README.md 等非分片文件跳过。
func ImportLessons(s *store.Store, srcDir string, today time.Time) (Stats, error) {
	var st Stats

	countsRaw, err := os.ReadFile(filepath.Join(srcDir, "counts.json"))
	if err != nil {
		return st, fmt.Errorf("读 counts.json: %w", err)
	}
	var counts map[string]map[string]int64
	if err := json.Unmarshal(countsRaw, &counts); err != nil {
		return st, fmt.Errorf("counts.json 非法 JSON: %w", err)
	}

	shardFiles, err := listShardFiles(srcDir)
	if err != nil {
		return st, err
	}

	// 阶段一：全量解析 + 对账（此阶段零写入）。
	type shardData struct {
		items  []parser.LessonItem
		counts map[string]int64
	}
	parsed := make(map[string]shardData)
	shards := make([]string, 0, len(counts)+len(shardFiles))
	for shard := range counts {
		shards = append(shards, shard)
	}
	for shard := range shardFiles {
		if _, dup := counts[shard]; !dup {
			shards = append(shards, shard)
		}
	}
	sort.Strings(shards)

	for _, shard := range shards {
		file, hasFile := shardFiles[shard]
		cnt, hasCounts := counts[shard]
		if !hasFile {
			return st, failClosed("counts 有而 md 无：缺 %s.md", shard)
		}
		content, err := os.ReadFile(file)
		if err != nil {
			return st, err
		}
		items, err := parser.ParseLessonsShard(shard, string(content))
		if err != nil {
			return st, failClosed("lessons 分片 %s 解析失败: %w", shard, err)
		}
		if !hasCounts {
			return st, failClosed("md 有而 counts 无：分片 %s（%d 条）", shard, len(items))
		}
		// 双向集合对账：md 编号集合 == counts 键集合。schema v2 起 lesson 的
		// ref 是展示序号而非身份，同号多行合法——集合口径下同号算一个键
		// （counts 是遗留夹具，不适配重复号；hit_count 一致性交 verify ③ 按
		// 重复号口径降级 warning）。
		mdRefs := make(map[string]bool, len(items))
		for _, it := range items {
			mdRefs[it.Ref] = true
		}
		var onlyMD, onlyCounts []string
		for ref := range mdRefs {
			if _, ok := cnt[ref]; !ok {
				onlyMD = append(onlyMD, ref)
			}
		}
		for ref := range cnt {
			if !mdRefs[ref] {
				onlyCounts = append(onlyCounts, ref)
			}
		}
		if len(onlyMD) > 0 || len(onlyCounts) > 0 {
			return st, failClosed("分片 %s 对账失败：md=%d 条 counts=%d 键；md 有 counts 无 %v；counts 有 md 无 %v",
				shard, len(items), len(cnt), onlyMD, onlyCounts)
		}
		parsed[shard] = shardData{items: items, counts: cnt}
	}

	// 阶段二：对账全过，落库。used 记本批已消费的 entry_id：重复号的多行
	// 逐行落库时互不覆盖（P0），跨行序稳定。
	used := newConsumedLedger()
	for _, shard := range shards {
		data := parsed[shard]
		for _, it := range data.items { // 文件行序
			dateNorm, _ := parser.ParseLessonDate(it.Date, today)
			op, entryID, err := putResolved(s, store.Payload{
				Kind:     store.KindLesson,
				Shard:    shard,
				Ref:      it.Ref,
				Title:    it.Title,
				DateRaw:  it.Date,
				DateNorm: dateNorm,
				HitCount: data.counts[it.Ref],
				Body:     it.Body,
			}, used)
			if err != nil {
				return st, fmt.Errorf("写入 %s#%s: %w", shard, it.Ref, err)
			}
			used.mark(store.KindLesson, shard, it.Ref, entryID)
			st.record(op)
		}
	}
	return st, nil
}

// listShardFiles 枚举 srcDir 下的分片 md（文件主名=片段名）。
// README.md 是机制说明文档、非分片，显式跳过；counts.json/lessons.py 非 md 自然排除。
// 只收录"含条目行"的 md：空壳/草稿文件不参与对账也不报错。
func listShardFiles(srcDir string) (map[string]string, error) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return nil, fmt.Errorf("读目录 %s: %w", srcDir, err)
	}
	out := make(map[string]string)
	for _, e := range entries {
		if e.IsDir() || e.Name() == "README.md" || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		path := filepath.Join(srcDir, e.Name())
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		items, err := parser.ParseLessonsShard(strings.TrimSuffix(e.Name(), ".md"), string(content))
		if err != nil {
			return nil, failClosed("lessons 分片 %s 解析失败: %w", e.Name(), err)
		}
		if len(items) > 0 {
			out[strings.TrimSuffix(e.Name(), ".md")] = path
		}
	}
	return out, nil
}

// ImportKnowledge 导入 knowledge 目录：条目 md（两变体 frontmatter）+ INDEX.md
// 域/一句话映射。INDEX.md 与 _TEMPLATE.md 是索引/模板，跳过不导入。
// 入库体 = 源文件全文（含 frontmatter，字节精确）；shard = INDEX 域名（缺=未分类），
// summary = INDEX 一句话（缺=title）。
func ImportKnowledge(s *store.Store, srcDir string) (Stats, error) {
	var st Stats

	indexContent, err := os.ReadFile(filepath.Join(srcDir, "INDEX.md"))
	if err != nil {
		return st, fmt.Errorf("读 INDEX.md: %w", err)
	}
	index := parser.ParseKnowledgeIndex(string(indexContent))

	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return st, fmt.Errorf("读目录 %s: %w", srcDir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		if e.Name() == "INDEX.md" || e.Name() == "_TEMPLATE.md" {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)

	// 阶段一：全量解析（零写入）。
	type kbItem struct {
		payload store.Payload
	}
	items := make([]kbItem, 0, len(names))
	seen := make(map[string]bool)
	for _, name := range names {
		ref := strings.TrimSuffix(name, ".md")
		if seen[ref] {
			return st, failClosed("knowledge 条目 %q 重复", ref)
		}
		seen[ref] = true
		raw, err := os.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			return st, err
		}
		doc, err := parser.ParseKnowledge(name, string(raw))
		if err != nil {
			return st, failClosed("knowledge 文件 %s 解析失败: %w", name, err)
		}
		p := store.Payload{
			Kind:    store.KindKnowledge,
			Ref:     ref,
			Title:   doc.Title,
			Aliases: doc.Aliases,
			Body:    string(raw),
		}
		if ie, ok := index[name]; ok {
			p.Shard = ie.Domain
			p.Summary = ie.Summary
		} else {
			p.Shard = "未分类"
			p.Summary = doc.Title
		}
		items = append(items, kbItem{payload: p})
	}

	// 阶段二：落库（同 ref 多条时 putResolved 按 content_hash 消歧；used 记
	// 本批已消费的 entry_id，防批内同号互相覆盖）。
	used := newConsumedLedger()
	for _, it := range items {
		op, entryID, err := putResolved(s, it.payload, used)
		if err != nil {
			return st, fmt.Errorf("写入 knowledge %s: %w", it.payload.Ref, err)
		}
		used.mark(store.KindKnowledge, it.payload.Shard, it.payload.Ref, entryID)
		st.record(op)
	}
	return st, nil
}

func failClosed(format string, args ...any) error {
	return fmt.Errorf("[fail-closed] "+format, args...)
}
