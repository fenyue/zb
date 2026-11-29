// zb verify 的五项对账检查（计划 T2）。
// ① entry 计数 ② content_hash↔正文 sha256 ③ counts 计数↔hit_count
// ④ FTS 中文抽查 ⑤ 特殊符号条目与源文件逐字节往返。
package importer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"zb/internal/parser"
	"zb/internal/store"
)

// 计数下限基线（2026-09-10 迁移时 lessons=66 / knowledge=5 / 总 71）。库随
// 使用只增不减；无 --lessons-src 时检查①只做 >= 下限校验——冻结精确计数
// 对演化中的源是假 FAIL（终验 P1-1：真实源已到 67 条）。与 cutover 预检
// 的 cutoverMin* 同口径。
const (
	MinLessonTotal    = 66
	MinKnowledgeTotal = 5
	MinEntryTotal     = 71
)

// VerifyResult 汇总各检查项的可读结果（PASS 行供 CLI 打印）。
type VerifyResult struct {
	Lines []string
}

func (v *VerifyResult) pass(format string, args ...any) {
	v.Lines = append(v.Lines, "PASS "+fmt.Sprintf(format, args...))
}

// warn 记录非致命降级项（与 PASS 同一输出面、前缀可区分；不改变退出码）。
func (v *VerifyResult) warn(format string, args ...any) {
	v.Lines = append(v.Lines, "WARN "+fmt.Sprintf(format, args...))
}

// Verify 依序执行五项检查，任一失败返回 error（携带 FAIL 详情）。
// lessonsSrc/knowledgeSrc 为空时跳过依赖源目录的深度检查（①降级为下限
// 校验、③降级为 changelog↔DB 对账、⑤跳过）并显式说明。
func Verify(s *store.Store, lessonsSrc, knowledgeSrc string) (*VerifyResult, error) {
	v := &VerifyResult{}
	// changelog 是否含 delete 事件：zb remove 后带源精确对账必失配（源文件
	// 不随库删除变化），差异输出需附口径提示（A 节规格）。读取失败保持
	// false——对账失败会在后续检查中自然暴露，此处 fail-open 不扩面。
	hasDelete := false
	if lessonsSrc != "" || knowledgeSrc != "" {
		if evs, err := s.ReadEvents(); err == nil {
			for _, ev := range evs {
				if ev.Op == store.OpDelete {
					hasDelete = true
					break
				}
			}
		}
	}

	// ① entry 计数。带源=解析源得期望值逐分片精确对账（随源演化）；
	// 无源=下限校验。
	counts, err := s.CountEntries()
	if err != nil {
		return v, err
	}
	lessonTotal, kbTotal := 0, 0
	for _, n := range counts[store.KindLesson] {
		lessonTotal += n
	}
	for _, n := range counts[store.KindKnowledge] {
		kbTotal += n
	}
	var srcLessons map[string]int // 源各分片条目数（⑤复用，避免二次解析）
	if lessonsSrc != "" {
		srcLessons, err = sourceLessonCounts(lessonsSrc)
		if err != nil {
			return v, fmt.Errorf("解析 lessons 源 %s: %w", lessonsSrc, err)
		}
		got := counts[store.KindLesson]
		for shard, want := range srcLessons {
			if got[shard] != want {
				return v, withRemoveHint(fmt.Errorf("FAIL ① entry 计数: lessons 分片 %s=%d（源 %d）", shard, got[shard], want), hasDelete)
			}
		}
		for shard := range got {
			if _, ok := srcLessons[shard]; !ok {
				return v, withRemoveHint(fmt.Errorf("FAIL ① entry 计数: DB 分片 %s 在源目录中不存在", shard), hasDelete)
			}
		}
	} else if lessonTotal < MinLessonTotal {
		return v, fmt.Errorf("FAIL ① entry 计数（下限校验）: lessons=%d（基线 ≥%d）", lessonTotal, MinLessonTotal)
	}
	if knowledgeSrc != "" {
		want, err := sourceKnowledgeCount(knowledgeSrc)
		if err != nil {
			return v, fmt.Errorf("读 knowledge 源 %s: %w", knowledgeSrc, err)
		}
		if kbTotal != want {
			return v, withRemoveHint(fmt.Errorf("FAIL ① entry 计数: knowledge=%d（源 %d）", kbTotal, want), hasDelete)
		}
	} else if kbTotal < MinKnowledgeTotal {
		return v, fmt.Errorf("FAIL ① entry 计数（下限校验）: knowledge=%d（基线 ≥%d）", kbTotal, MinKnowledgeTotal)
	}
	if lessonTotal+kbTotal < MinEntryTotal {
		return v, fmt.Errorf("FAIL ① entry 计数（下限校验）: 总数=%d（基线 ≥%d）", lessonTotal+kbTotal, MinEntryTotal)
	}
	switch {
	case lessonsSrc != "" && knowledgeSrc != "":
		v.pass("① entry 计数: lessons=%d（%s）knowledge=%d，与源目录逐分片精确对账", lessonTotal, formatShardCounts(counts[store.KindLesson]), kbTotal)
	case lessonsSrc != "":
		v.pass("① entry 计数: lessons=%d（%s）与源精确对账；knowledge=%d 下限校验（≥%d）", lessonTotal, formatShardCounts(counts[store.KindLesson]), kbTotal, MinKnowledgeTotal)
	default:
		v.pass("① entry 计数（下限校验，未提供 --lessons-src）: lessons=%d（≥%d，%s）knowledge=%d（≥%d）总=%d（≥%d）",
			lessonTotal, MinLessonTotal, formatShardCounts(counts[store.KindLesson]), kbTotal, MinKnowledgeTotal, lessonTotal+kbTotal, MinEntryTotal)
	}

	// ② content_hash ↔ content 库正文 sha256 对账 + 双库行数守恒。
	if err := verifyHash(s, v); err != nil {
		return v, err
	}

	// ③ counts 计数 ↔ hit_count。
	if lessonsSrc != "" {
		if err := verifyCountsAgainstSource(s, v, lessonsSrc); err != nil {
			return v, withRemoveHint(err, hasDelete)
		}
	} else {
		if err := verifyCountsAgainstChangelog(s, v); err != nil {
			return v, err
		}
	}

	// ④ FTS 中文抽查。CJK 探针词从库内 knowledge 条目自取样（取首个有标题
	// 条目的标题前 2 rune，必走 LIKE 路径且必命中）——项目词表过滤
	// （2026-10-11）后包内条目随词表演化，硬编码词会假红（实测某探针词被剔
	// 致 verify FAIL）。knowledge 无标题条目可取样则跳过该子项。
	// lesson 侧 "MSYS" 硬编码走 MATCH 路径（工具链教训，与项目词表正交）。
	probeCJK := ""
	if entries, err := s.SearchLike(store.KindKnowledge, "%_%"); err != nil {
		return v, err
	} else {
		for _, en := range entries {
			if en.Title != "" {
				r := []rune(en.Title)
				probeCJK = string(r[:min(2, len(r))])
				break
			}
		}
	}
	for _, probe := range []struct {
		q    string
		kind string
		like bool
	}{
		{q: probeCJK, kind: store.KindKnowledge, like: true},
		{q: "MSYS", kind: store.KindLesson, like: false},
	} {
		if probe.q == "" {
			v.pass("④ FTS 抽查: kind=%s 无可取样条目，跳过", probe.kind)
			continue
		}
		var hits int
		if probe.like {
			pattern := "%" + store.EscapeLike(probe.q) + "%"
			entries, err := s.SearchLike(probe.kind, pattern)
			if err != nil {
				return v, err
			}
			hits = len(entries)
		} else {
			entries, err := s.SearchMatch(probe.kind, store.FTSPhrase(probe.q))
			if err != nil {
				return v, err
			}
			hits = len(entries)
		}
		if hits == 0 {
			return v, fmt.Errorf("FAIL ④ FTS 抽查: kind=%s q=%q 零命中", probe.kind, probe.q)
		}
		v.pass("④ FTS 抽查: kind=%s q=%q 命中 %d 条", probe.kind, probe.q, hits)
	}

	// ⑤ 特殊符号条目与源文件逐字节往返。
	if lessonsSrc != "" && knowledgeSrc != "" {
		if err := verifyRoundtrip(s, v, lessonsSrc, knowledgeSrc, srcLessons); err != nil {
			return v, withRemoveHint(err, hasDelete)
		}
	} else {
		v.pass("⑤ 源文件逐字节往返: 跳过（未提供 --lessons-src/--knowledge-src）")
	}

	v.pass("全部检查通过")
	return v, nil
}

// sourceLessonCounts 解析 lessons 源目录得各分片条目数（检查①/⑤的动态
// 期望值，与 ImportLessons 的分片枚举同口径：只收含条目行的 md）。
func sourceLessonCounts(lessonsSrc string) (map[string]int, error) {
	files, err := listShardFiles(lessonsSrc)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(files))
	for shard, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		items, err := parser.ParseLessonsShard(shard, string(content))
		if err != nil {
			return nil, err
		}
		out[shard] = len(items)
	}
	return out, nil
}

// sourceKnowledgeCount 数 knowledge 源目录条目 md（排除 INDEX/_TEMPLATE，
// 与 ImportKnowledge 同口径）。
func sourceKnowledgeCount(knowledgeSrc string) (int, error) {
	entries, err := os.ReadDir(knowledgeSrc)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") ||
			e.Name() == "INDEX.md" || e.Name() == "_TEMPLATE.md" {
			continue
		}
		n++
	}
	return n, nil
}

func formatShardCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, "/")
}

func verifyHash(s *store.Store, v *VerifyResult) error {
	entries, err := s.ListEntries("") // 空 kind = 全量（见 ListEntries 实现说明）
	if err != nil {
		return err
	}
	contentCount, err := s.ContentCount()
	if err != nil {
		return err
	}
	if contentCount != len(entries) {
		return fmt.Errorf("FAIL ② 双库行数: entry=%d content=%d", len(entries), contentCount)
	}
	if missing, _ := s.EntryIDsMissingBody(); len(missing) > 0 { //nolint:errcheck // 对账只关心集合
		return fmt.Errorf("FAIL ② content 缺正文: %v", missing)
	}
	for _, e := range entries {
		body, ok, err := s.GetBody(e.EntryID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("FAIL ② entry %s 无正文", e.EntryID)
		}
		if got := store.HashBody(body); got != e.ContentHash {
			return fmt.Errorf("FAIL ② hash 不符: entry %s（%s/%s）", e.EntryID, e.Kind, e.Shard)
		}
	}
	v.pass("② content_hash 对账: %d 条全符，双库行数守恒", len(entries))
	return nil
}

// verifyCountsAgainstSource: counts.json 值 ↔ DB hit_count 逐条对账（含集合双向）。
func verifyCountsAgainstSource(s *store.Store, v *VerifyResult, lessonsSrc string) error {
	if err := importForCheck(s, v, lessonsSrc); err != nil {
		return err
	}
	v.pass("③ counts↔hit_count: 与源 counts.json 逐条一致（含集合对账）")
	return nil
}

// withRemoveHint 给带源对账失败附加口径提示：zb remove 删除的条目在源目录
// 中仍然存在，带源精确对账必然失配——此时以 changelog 口径（无源 verify 的
// ③ changelog↔DB 对账）为准。changelog 无 delete 事件时原样返回（真实失配）。
func withRemoveHint(err error, hasDelete bool) error {
	if err == nil || !hasDelete {
		return err
	}
	return fmt.Errorf("%w（提示：changelog 含 delete 事件，如发生过 zb remove，带源对账不适用，以 changelog 口径为准）", err)
}

// verifyCountsAgainstChangelog: changelog 事件末态 ↔ DB（③的降级形态：
// 无源目录时校验事件日志与库状态一致，兜住写路径漂移）。
func verifyCountsAgainstChangelog(s *store.Store, v *VerifyResult) error {
	events, err := s.ReadEvents()
	if err != nil {
		return err
	}
	final := make(map[string]store.Payload) // entry_id → 末态
	for _, ev := range events {
		switch ev.Op {
		case store.OpAdd, store.OpUpdate:
			final[ev.EntryID] = ev.Payload
		case store.OpDelete:
			// zb remove 的删除投影：末态=不在库中。delete 因此是有效计数事件。
			delete(final, ev.EntryID)
		default:
			return fmt.Errorf("FAIL ③ changelog 含未支持 op=%q", ev.Op)
		}
	}
	entries, err := s.ListEntries("")
	if err != nil {
		return err
	}
	if len(final) != len(entries) {
		return fmt.Errorf("FAIL ③ changelog 末态=%d 条 vs DB=%d 条", len(final), len(entries))
	}
	for _, e := range entries {
		p, ok := final[e.EntryID]
		if !ok {
			return fmt.Errorf("FAIL ③ DB 条目 %s 不在 changelog 末态中", e.EntryID)
		}
		if p.HitCount != e.HitCount || p.ContentHash != e.ContentHash || p.Title != e.Title {
			return fmt.Errorf("FAIL ③ changelog↔DB 字段漂移: entry %s", e.EntryID)
		}
	}
	v.pass("③ counts↔hit_count: changelog 末态↔DB 一致（%d 条；深度对账需 --lessons-src）", len(entries))
	return nil
}

// verifyRoundtrip: DB 正文 ↔ 源文件逐字节比对（lesson=条目行，knowledge=全文）。
// lesson 侧按 (ref, body) 多重集计数比对（schema v2 起同号多条合法，
// 按 ref 单值映射会误判重复号库），knowledge 侧按 ref 单文件。
// srcLessons 为源各分片条目数（检查①已算好，分片集合与期望条数随源演化）。
func verifyRoundtrip(s *store.Store, v *VerifyResult, lessonsSrc, knowledgeSrc string, srcLessons map[string]int) error {
	checked := 0
	for shard, want := range srcLessons {
		entries, err := s.ListShard(shard)
		if err != nil {
			return err
		}
		if len(entries) != want {
			return fmt.Errorf("FAIL ⑤ 分片 %s=%d 条（期望 %d）", shard, len(entries), want)
		}
		content, err := os.ReadFile(filepath.Join(lessonsSrc, shard+".md"))
		if err != nil {
			return err
		}
		srcItems, err := parser.ParseLessonsShard(shard, string(content))
		if err != nil {
			return err
		}
		// 多重集比对（ref, body）计数：schema v2 起同分片可有多条同号条目，
		// 按 ref 单值映射（末行胜）会把「同号不同正文」误判 FAIL ⑤。计数法
		// 与行序无关，正文仍逐字节原样比较；条目数守恒由上方 len 对账保证。
		srcBodies := make(map[string]map[string]int, len(srcItems))
		for _, it := range srcItems {
			byBody := srcBodies[it.Ref]
			if byBody == nil {
				byBody = make(map[string]int, 1)
				srcBodies[it.Ref] = byBody
			}
			byBody[it.Body]++
		}
		for _, e := range entries {
			body, ok, err := s.GetBody(e.EntryID)
			if err != nil {
				return err
			}
			byBody, hasRef := srcBodies[e.Ref]
			if !ok || !hasRef || byBody[body] <= 0 {
				return fmt.Errorf("FAIL ⑤ lessons %s#%s 往返不一致（含转义竖线/特殊符号条目）", shard, e.Ref)
			}
			byBody[body]--
			checked++
		}
	}
	kbEntries, err := s.ListEntries(store.KindKnowledge)
	if err != nil {
		return err
	}
	for _, e := range kbEntries {
		raw, err := os.ReadFile(filepath.Join(knowledgeSrc, e.Ref+".md"))
		if err != nil {
			return fmt.Errorf("FAIL ⑤ 源文件缺失: %s.md: %w", e.Ref, err)
		}
		body, ok, err := s.GetBody(e.EntryID)
		if err != nil {
			return err
		}
		if !ok || body != string(raw) {
			return fmt.Errorf("FAIL ⑤ knowledge %s 全文往返不一致", e.Ref)
		}
		checked++
	}
	v.pass("⑤ 源文件逐字节往返: %d 条全等（lesson 条目行 + knowledge 全文）", checked)
	return nil
}

// importForCheck 以零写入方式执行 lessons 源↔DB 的只读对账：
// 分片集合双向 + 每条 hit_count 与 counts.json 逐键相等。重复号（schema v2
// 起合法）使 counts 的一对一语义失效的键降级为 warning（见核对循环）。
func importForCheck(s *store.Store, v *VerifyResult, lessonsSrc string) error {
	entries, err := s.ListEntries(store.KindLesson)
	if err != nil {
		return err
	}
	dbHit := make(map[string]map[string]int64) // shard → ref → hit（重复号取末行）
	dbDup := make(map[string]map[string]int)   // shard → ref → 行数（重复号检测）
	for _, e := range entries {
		if dbHit[e.Shard] == nil {
			dbHit[e.Shard] = make(map[string]int64)
			dbDup[e.Shard] = make(map[string]int)
		}
		dbHit[e.Shard][e.Ref] = e.HitCount
		dbDup[e.Shard][e.Ref]++
	}
	counts, err := readCounts(lessonsSrc)
	if err != nil {
		return err
	}
	files, err := listShardFiles(lessonsSrc)
	if err != nil {
		return err
	}
	// md 分片必须都被 counts 覆盖（counts 有而 md 无已在 listShardFiles 外由分片双向保证）。
	for shard := range files {
		if _, ok := counts[shard]; !ok {
			return fmt.Errorf("FAIL ③ md 有而 counts 无: 分片 %s", shard)
		}
	}
	// 分片集合双向：DB 分片 ↔ counts 键（且 listShardFiles 已保证 counts 键有 md）。
	dbShards := make(map[string]bool, len(dbHit))
	for shard := range dbHit {
		dbShards[shard] = true
	}
	for shard := range counts {
		if !dbShards[shard] {
			return fmt.Errorf("FAIL ③ counts 有而 DB 无: 分片 %s", shard)
		}
	}
	for shard := range dbShards {
		if _, ok := counts[shard]; !ok {
			return fmt.Errorf("FAIL ③ DB 有而 counts 无: 分片 %s", shard)
		}
	}
	for shard, cnt := range counts {
		if len(dbHit[shard]) != len(cnt) {
			return fmt.Errorf("FAIL ③ 分片 %s: DB=%d 条 vs counts=%d 键", shard, len(dbHit[shard]), len(cnt))
		}
		for ref, hit := range cnt {
			got, ok := dbHit[shard][ref]
			if !ok {
				return fmt.Errorf("FAIL ③ counts 有而 DB 无: %s#%s", shard, ref)
			}
			if got != hit {
				// counts 是遗留夹具（裸编号 → 一个计数），语义不适配 schema v2
				// 起合法的重复号：同 (shard,ref) 多条时 hit_count 无法一对一，
				// 降级为 warning（不改变其余对账口径）。
				if n := dbDup[shard][ref]; n > 1 {
					v.warn("③ counts 遗留夹具遇重复号 %s#%s（DB %d 条）：hit_count 无法一对一（counts=%d DB末行=%d），跳过该键",
						shard, ref, n, hit, got)
					continue
				}
				return fmt.Errorf("FAIL ③ hit_count 漂移: %s#%s DB=%d counts=%d", shard, ref, got, hit)
			}
		}
	}
	return nil
}

func readCounts(srcDir string) (map[string]map[string]int64, error) {
	raw, err := os.ReadFile(filepath.Join(srcDir, "counts.json"))
	if err != nil {
		return nil, err
	}
	var counts map[string]map[string]int64
	if err := json.Unmarshal(raw, &counts); err != nil {
		return nil, fmt.Errorf("counts.json 非法 JSON: %w", err)
	}
	return counts, nil
}
