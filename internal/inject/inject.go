// Package inject 实现 SessionStart hook 的 lessons 注入文本生成。
// 选择逻辑复刻 lessons.py:79-102（top10→top20 v2 提额 + 近 7 天保底），
// 叠加字节预算硬截断。
package inject

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"zb/internal/parser"
	"zb/internal/store"
)

// DefaultBudget 是注入文本的 UTF-8 字节预算缺省值（8000，2026-11-03 指令
// 减量从 12000 调降：top20 名额内实装高分 ~10-13 条，保底段前置摘要行化
// 保住新教训首周触达，全量走 zb query）。
const DefaultBudget = 8000

// envBlockBudget 是 env 块的独立字节预算（仿 kbBlockBudget 三处同构：此处
// 常量、BuildInjection 内 lessonsAvail 扣减、块内截断）——env 不挤占 lessons
// 预算。env 条目少而短，1500B ≈ 8-10 行速查。
const envBlockBudget = 1500

// TruncationNote 是预算截断时的末尾提示（N=预算值）。
func TruncationNote(budget int) string {
	return fmt.Sprintf("（已按预算 %d 截断，zb query 查全量）", budget)
}

var profileTagRe = regexp.MustCompile(`<!--\s*zb-profile:\s*(.*?)\s*-->`)

// userAgentsPath 返回用户级指令文件 <home>/.zcode/AGENTS.md（home 解析失败
// 返回空串=不做跳过）。该文件是给会话注入的全局指令，不是任何项目的配置；
// 其正文若提及 zb-profile 标签（如 cutover 写入的说明文案），只是文档示例
// 而非生效配置——检测必须跳过它继续向上（自污染修复，2026-09-11）。
func userAgentsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".zcode", "AGENTS.md")
}

// samePath 报告两条绝对路径是否指向同一文件（Windows 盘符/大小写不敏感）。
func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// DetectProfile 从 dir 逐级向上找 AGENTS.md 中的 `<!-- zb-profile: a b c -->`
// 标签（正则容错空白），最近命中者胜；全部未命中返回 ["general"]。
// 用户级 <home>/.zcode/AGENTS.md 不参与检测（见 userAgentsPath）。
func DetectProfile(dir string) ([]string, error) {
	cur, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	userAgents := userAgentsPath()
	for {
		p := filepath.Join(cur, "AGENTS.md")
		if userAgents == "" || !samePath(p, userAgents) {
			data, err := os.ReadFile(p)
			if err == nil {
				if m := profileTagRe.FindStringSubmatch(string(data)); m != nil {
					// 标签规范为空格分隔（<!-- zb-profile: a b c -->），逗号做宽容处理。
					inner := strings.ReplaceAll(m[1], ",", " ")
					if shards := dedupe(strings.Fields(inner)); len(shards) > 0 {
						return shards, nil
					}
				}
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur { // 文件系统根：到顶
			break
		}
		cur = parent
	}
	return []string{"general"}, nil
}

// ParseExplicitProfile 解析 --profile 显式参数（逗号分隔）；空串/全空白返回 nil
// （调用方以 len==0 判定"未显式给出"并走检测路径）。
func ParseExplicitProfile(s string) []string {
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return dedupe(out)
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// ---- 语言速查节恰时注入（2026-11-16，宿主子会话围栏待遇任务）----

// languageTailSections profile 标签 → AGENTS-REF.md 节名映射：general/
// windows/toolchain/zcode/experiment 无对应语言速查节，不映射（缺席即跳过）。
var languageTailSections = map[string]string{
	"cpp":        "§C++",
	"go":         "§Go",
	"rust":       "§Rust",
	"python":     "§Python",
	"shell":      "§Shell gotcha",
	"powershell": "§PowerShell",
}

// languageTailMaxBytes 拼接结果总长上限：超限截断加「（截断）」尾注（防速查
// 节挤占注入预算——注入主通道有自身预算契约）。2026-11-29 由 2000 提到
// 3000：cpp+go+shell 三节实测合计 2130B 已超旧顶，混合项目会截掉 §Shell 尾行。
const languageTailMaxBytes = 3000

// refSection 单节：name=标题行 `## §` 后至行尾（trim 空白），text=含标题行
// 的节全文（到下一个 `## ` 行止，不含）。
type refSection struct {
	name string
	text string
}

// splitRefSections 切 `## ` 标题节（任何二级标题都是边界；只保留 § 命名节）。
func splitRefSections(md string) []refSection {
	var out []refSection
	var cur refSection
	var body []string
	flush := func() {
		if cur.name != "" {
			cur.text = strings.TrimRight(cur.text+strings.Join(body, "\n"), " \t\n")
			out = append(out, cur)
		}
	}
	for _, line := range strings.Split(md, "\n") {
		tl := strings.TrimSpace(line)
		// 恰两井号才劈节：显式排除 `### ` 三级标题（2026-11-16 审计 P2-2，
		// 三级标题非节边界，误劈会产出带 # 的节名永不命中映射）。
		if strings.HasPrefix(tl, "## ") && !strings.HasPrefix(tl, "### ") {
			flush()
			cur = refSection{name: strings.TrimSpace(strings.TrimPrefix(tl, "## ")), text: tl + "\n"}
			body = nil
			continue
		}
		if cur.name != "" {
			body = append(body, line)
		}
	}
	flush()
	return out
}

// refSectionMatch 报告节名是否命中映射节名 name（前缀+边界：命中处之后须为
// 行尾或非 ASCII 字母数字——「Go」不误中「Gopher」，而「Python」可中真实
// 标题「Python 长尾」）。
func refSectionMatch(heading, name string) bool {
	if !strings.HasPrefix(heading, name) {
		return false
	}
	rest := heading[len(name):]
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
}

// truncateUTF8 按 UTF-8 字节边界截断（不劈 rune）。
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// LanguageTail 读 <homeDir>/.zcode/AGENTS-REF.md 按 projectTags 映射节名抽节
// 拼接（含节标题行，按 tags 顺序，重复节去重），供 SessionStart 恰时注入语言
// 速查。文件/节缺失/任何异常返回空串（fail-open：注入通道不因速查节失败中
// 断）；总长 >2000B 按字节边界截断并追加「（截断）」尾注——尾注长度预先从
// 预算中扣除，总长恒 ≤2000B（2026-11-16 审计 P2-2）。
func LanguageTail(homeDir string, projectTags []string) (out string) {
	defer func() {
		if recover() != nil {
			out = "" // fail-open：解析异常静默降级为无速查节
		}
	}()
	if strings.TrimSpace(homeDir) == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(homeDir, ".zcode", "AGENTS-REF.md"))
	if err != nil {
		return ""
	}
	sections := splitRefSections(string(data))
	var picked []string
	seen := map[string]bool{}
	for _, tag := range projectTags {
		name, ok := languageTailSections[strings.ToLower(strings.TrimSpace(tag))]
		if !ok || seen[name] {
			continue
		}
		seen[name] = true
		for _, s := range sections {
			if s.name == name || refSectionMatch(s.name, name) {
				picked = append(picked, s.text)
				break
			}
		}
	}
	if len(picked) == 0 {
		return ""
	}
	out = strings.Join(picked, "\n")
	if len(out) > languageTailMaxBytes {
		tail := "\n（截断）"
		// 尾注长度预先从预算扣除（2026-11-16 审计 P2-2：截断后再追加尾注会
		// 使总长越 2000B 字面上限）。
		out = truncateUTF8(out, languageTailMaxBytes-len(tail)) + tail
	}
	return out
}

// shardState 是分片间轮转取条阶段的单分片状态机：peek 产出下一行（top
// 正文行此时才 GetBody 并缓存——修复对全分片逐条点查的 N+1），accept 落选
// 并推进游标；被拒（预算/保护帽）不推进，pending 留作下次窥视零重复点查。
type shardState struct {
	name    string
	header  string // 分片头行（纯元数据渲染）
	recentH string // 保底段头行（无保底段=空串）
	recent  []store.Entry
	top     []store.Entry
	phase   int // shardXxx 游标
	iRec    int
	iTop    int
	pending string // peek 缓存的 top 行（含 GetBody 结果）
	lines   []string
	used    int  // 本分片累计字节（含分片头/保底行；保护帽计量）
	hold    bool // 单分片保护帽触发：让出轮转（粘性）
}

// 单分片状态机游标（peek/accept 推进）。
const (
	shardHead       = iota // 分片头
	shardRecentHead        // 保底段头
	shardRecentLine        // 保底摘要行（纯元数据）
	shardTopLine           // top 正文行（此时才 GetBody）
	shardDone              // 取尽
)

// peek 产出下一行（不动游标）；phase==shardDone 返回空串。
func (st *shardState) peek(s *store.Store, handles map[string]string) (string, error) {
	if st.pending != "" {
		return st.pending, nil
	}
	switch st.phase {
	case shardHead:
		return st.header, nil
	case shardRecentHead:
		return st.recentH, nil
	case shardRecentLine:
		e := st.recent[st.iRec]
		h := e.EntryID
		if handles != nil {
			if v, ok := handles[e.EntryID]; ok {
				h = v
			}
		}
		// lessons 语义：Title=一句话摘要（knowledge 的 Summary 字段不适用）
		return fmt.Sprintf("#%s %s | %s", h, e.DateNorm, e.Title), nil
	case shardTopLine:
		e := st.top[st.iTop]
		body, ok, err := s.GetBody(e.EntryID)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("分片 %s 条目 %s 缺正文", st.name, e.EntryID)
		}
		st.pending = renderBodyLine(handles, e.EntryID, body)
		return st.pending, nil
	}
	return "", nil
}

// accept 落选一行并推进游标。
func (st *shardState) accept(line string) {
	st.lines = append(st.lines, line)
	st.used += len(line) + 1
	switch st.phase {
	case shardHead:
		if len(st.recent) > 0 {
			st.phase = shardRecentHead
		} else {
			st.phase = shardTopLine
		}
	case shardRecentHead:
		st.phase = shardRecentLine
	case shardRecentLine:
		st.iRec++
		if st.iRec == len(st.recent) {
			st.phase = shardTopLine
		}
	case shardTopLine:
		st.iTop++
		st.pending = ""
		if st.iTop == len(st.top) {
			st.phase = shardDone
		}
	}
}

// BuildInjection 生成 SessionStart 注入文本（2026-11-11 三缺陷修复重写：
// 分片韧性化 + 分片间轮转取条 + GetBody 只查选中条目）。
// 逻辑（复刻 lessons.py top + 项目标签双注入 v2）：
//   - 分片韧性化：分片零条目不再报错——白名单外（profile 写错）stderr 一行
//     警告并跳过，白名单内（空库新机）静默跳过；显式 shards 全为未知名才
//     回退 general。白名单外但库中有条目的分片照常注入（外部数据兼容）；
//   - eligible 过滤：entry.tags 空=通用恒入选；非空须与 projectTags 任一
//     交集（旧库回填后 tags 是叠加过滤，shard 路径继续生效）；
//   - 每分片按 (-basic, -hit_count, -last_hit, 编号首数字) 稳定排序：basic
//     基础席是第一键（库小时无感、库大时保底，零额外选取逻辑）；hit_count
//     平局时 last_hit 近者优先（空最末——add/import 未 bump 过无该值），
//     再平局按编号首数字升序。排序与选型只用 ListShard 元数据；
//   - 分片间轮转取条（round-robin，每轮每分片取一行）：分片顺序=profile
//     声明顺序在前、general 恒最后（profile 分片更相关）；单分片保护帽：
//     ≥2 个分片有内容时任一分片占用 ≤ lessons 可用预算的 70%（防 general
//     长正文吃满预算后 profile 分片/knowledge 全饿死）；近 7 天保底段仍前
//     置且与 top 共享同一预算；
//   - ranked[:topN]（topN=20）为 top 池，ranked[topN:] 中 date_norm ≥
//     TODAY-7d 者保底（date_norm 空=复合/非法日期，不参与）；
//   - 输出段序不变：lessons 各分片块（声明序、general 最后）→ knowledge →
//     截断提示；每分片块内行序=分片头、保底段、top 正文，块间空行分隔；
//   - knowledge 块：eligible 同过滤，每条摘要+指针一行（不注全文，纯元数
//     据），双上限 5 行/3000 字节。
//
// 字节预算：UTF-8 字节累计（含头部），追加任一行前检查，装不下即整体停止
// 并置 truncated=true（末尾补截断提示行，提示行本身不计入预算）。knowledge
// 非空时预留：lessons 可用 = budget − kbBlockBudget，kb 块恒有余量、不再因
// lessons 截断被整块跳过；knowledge 为空时不预留（原语义）。
func BuildInjection(s *store.Store, shards []string, projectTags []string, budget int, today time.Time) (text string, truncated bool, err error) {
	if budget <= 0 {
		budget = DefaultBudget
	}
	cutoff := today.AddDate(0, 0, -7).Format("2006-01-02")

	// 展示层句柄渲染（T5）：一次取全表 entry_id→handle 映射。失败 fail-open——
	// 注入是每会话固定成本通道，新功能不得因取句柄失败而中断（退化为原 body）。
	handles, herr := s.HandleMap()
	if herr != nil {
		handles = nil
	}

	// 分片韧性化（原「未知/零条目=硬错误」改为跳过）：零条目分片不再炸——
	// 白名单外=profile 写错，stderr 一行警告；白名单内=空库新机，静默跳过。
	type shardData struct {
		name    string
		entries []store.Entry
	}
	var picked []shardData
	anyKnown := false
	for _, shard := range shards {
		if store.LessonShards[shard] {
			anyKnown = true
		}
		entries, err := s.ListShard(shard)
		if err != nil {
			return "", false, err
		}
		if len(entries) == 0 {
			if !store.LessonShards[shard] {
				fmt.Fprintf(os.Stderr, "zb inject: 跳过未知 lessons 分片 %q（profile 名错误；合法分片 general/cpp/windows/toolchain/zcode/experiment）\n", shard)
			}
			continue
		}
		picked = append(picked, shardData{name: shard, entries: entries})
	}
	if len(picked) == 0 && !anyKnown && len(shards) > 0 {
		// 显式 shards 全为未知名：回退 general（profile 整段写错的兜底）。
		if entries, err := s.ListShard("general"); err != nil {
			return "", false, err
		} else if len(entries) > 0 {
			picked = append(picked, shardData{name: "general", entries: entries})
		}
	}
	// 轮转与输出分片顺序：profile 声明顺序在前、general 恒最后。
	ordered := make([]shardData, 0, len(picked))
	for _, p := range picked {
		if p.name != "general" {
			ordered = append(ordered, p)
		}
	}
	for _, p := range picked {
		if p.name == "general" {
			ordered = append(ordered, p)
			break
		}
	}

	// knowledge 块先行元数据选型（不注全文，零 GetBody）——同时决定预算预留：
	// 非空时给 lessons 的可用预算 = budget − kbBlockBudget（kb 不被挤死）。
	kbEntries, err := s.ListEntries(store.KindKnowledge)
	if err != nil {
		return "", false, err
	}
	var kbEligible []store.Entry
	for _, e := range kbEntries {
		if store.MatchTags(e.Tags, projectTags) {
			kbEligible = append(kbEligible, e)
		}
	}
	sort.SliceStable(kbEligible, func(i, j int) bool {
		if kbEligible[i].HitCount != kbEligible[j].HitCount {
			return kbEligible[i].HitCount > kbEligible[j].HitCount
		}
		li, lj := kbEligible[i].LastHit, kbEligible[j].LastHit
		if li != lj {
			if li == "" {
				return false
			}
			if lj == "" {
				return true
			}
			return li > lj
		}
		return kbEligible[i].ID < kbEligible[j].ID
	})
	const kbMaxLines = 5
	const kbBlockBudget = 3000
	if len(kbEligible) > kbMaxLines {
		kbEligible = kbEligible[:kbMaxLines]
	}
	lessonsAvail := budget
	if len(kbEligible) > 0 {
		lessonsAvail -= kbBlockBudget
		if lessonsAvail < 0 {
			lessonsAvail = 0
		}
	}

	// env 块选取（kind=env 环境速查，2026-11-18）：按注入上下文平台集过滤
	// （本机 GOOS 映射 win/mac ∪ any；tags 空=通用恒入选），hit_count desc、
	// id asc 取 top。独立预算仿 kbBlockBudget 三处同构：常量、此处 lessonsAvail
	// 扣减（有 env 条目才扣，不挤占 lessons）、块内截断。env 为空=零成本跳过。
	envEntries, err := s.ListEntries(store.KindEnv)
	if err != nil {
		return "", false, err
	}
	var envPicked []store.Entry
	if len(envEntries) > 0 {
		envPicked = envEligibleEntries(envEntries, envContextTags())
	}
	if len(envPicked) > 0 {
		lessonsAvail -= envBlockBudget
		if lessonsAvail < 0 {
			lessonsAvail = 0
		}
	}

	// 每分片：eligible 过滤 → 元数据排序（禁 GetBody）→ 轮转状态机。
	lead := func(e store.Entry) int {
		n, err := parser.LeadingNum(e.Ref)
		if err != nil {
			return 0 // 解析保护：识别正则保证有前导数字，理论不可达
		}
		return n
	}
	var states []*shardState
	for _, p := range ordered {
		eligible := make([]store.Entry, 0, len(p.entries))
		for _, e := range p.entries {
			if store.MatchTags(e.Tags, projectTags) {
				eligible = append(eligible, e)
			}
		}
		if len(eligible) == 0 {
			continue // 有条目但无匹配项目类型：静默跳过（非错误）
		}
		ranked := eligible
		sort.SliceStable(ranked, func(i, j int) bool { //nolint:gocritic // 稳定排序复刻 Python sorted
			// basic 第一键（降序）：基础席=库大时保底注入，优先于频次。
			if ranked[i].Basic != ranked[j].Basic {
				return ranked[i].Basic
			}
			ci, cj := ranked[i].HitCount, ranked[j].HitCount
			if ci != cj {
				return ci > cj
			}
			// hit 平局二级键：last_hit 近者优先（YYYY-MM-DD 字典序=时间序）；
			// 空串（从未 bump）恒排最末（领域致命项 4）。
			li, lj := ranked[i].LastHit, ranked[j].LastHit
			if li != lj {
				if li == "" {
					return false
				}
				if lj == "" {
					return true
				}
				return li > lj
			}
			return lead(ranked[i]) < lead(ranked[j])
		})
		// top20（v2 提额）；ranked[topN:] 中近 7 天者进保底段（与 top 共享
		// 同一预算，前置摘要行化保证新教训首周触达）。
		topN := 20
		if len(ranked) < topN {
			topN = len(ranked)
		}
		var recent []store.Entry
		for _, e := range ranked[topN:] {
			if e.DateNorm != "" && e.DateNorm >= cutoff {
				recent = append(recent, e)
			}
		}
		st := &shardState{
			name:   p.name,
			header: fmt.Sprintf("## lessons·%s（top %d / 共 %d 条）", p.name, topN, len(ranked)),
			recent: recent,
			top:    ranked[:topN],
		}
		if len(recent) > 0 {
			st.recentH = fmt.Sprintf("## lessons·%s 新增近7天·保底注入 %d 条（计数未进top%d）", p.name, len(recent), topN)
		}
		states = append(states, st)
	}

	// 分片间轮转取条：每轮按序每分片取一行；预算装不下即整体停止（原语义），
	// 保护帽触发只让出该分片（其余分片继续，防单分片吃满后其他全饿死）。
	shardCap := -1
	if len(states) >= 2 {
		shardCap = lessonsAvail * 7 / 10
	}
	used := 0
	stopAll := false
	for !stopAll {
		progressed := false
		for _, st := range states {
			if st.phase == shardDone || st.hold {
				continue
			}
			line, perr := st.peek(s, handles)
			if perr != nil {
				return "", false, perr
			}
			if line == "" {
				st.phase = shardDone // 防御式兜底（正常由 accept 推进）
				continue
			}
			n := len(line) + 1
			if shardCap >= 0 && st.used+n > shardCap {
				st.hold = true
				continue
			}
			if used+n > lessonsAvail {
				truncated, stopAll = true, true
				break
			}
			st.accept(line)
			used += n
			progressed = true
		}
		if !progressed {
			break // 全部取尽或全部被保护帽挡住
		}
	}
	for _, st := range states {
		if st.phase != shardDone {
			truncated = true // 保护帽挡下的内容也属「有料未注」，如实提示走 zb query
		}
	}

	// 输出：段序=lessons 各分片（声明序、general 最后）→ knowledge → 截断
	// 提示；字节已在选型阶段核对，这里只落盘。
	var b strings.Builder
	for _, st := range states {
		if len(st.lines) == 0 {
			continue
		}
		for _, line := range st.lines {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		if st.phase != shardDone && !st.hold {
			continue // 预算拦腰截断的块：不补块间空行（原语义）
		}
		if used+1 > lessonsAvail {
			truncated = true
			break
		}
		b.WriteByte('\n') // 分片块间空行（复刻 lessons.py 每分片后 print()）
		used++
	}

	// knowledge 块：lessons 已让位预留，恒有余量；块内双上限 5 行 / 3000
	// 字节，同时计入总预算（预算兜底截断）。
	if len(kbEligible) > 0 {
		kbUsed := 0
		kbLine := func(line string) bool {
			n := len(line) + 1
			if kbUsed+n > kbBlockBudget {
				return false
			}
			if used+n > budget {
				return false
			}
			b.WriteString(line)
			b.WriteByte('\n')
			used += n
			kbUsed += n
			return true
		}
		if !kbLine(fmt.Sprintf("## knowledge·按项目类型（%d 条）", len(kbEligible))) {
			truncated = true
		} else {
			for _, e := range kbEligible {
				if !kbLine(knowledgeLine(e.Title, e.Summary)) {
					truncated = true
					break
				}
			}
		}
	}

	// env 块：lessons 已让位预留，恒有余量；块内双上限 envBlockBudget 字节 +
	// 总预算兜底（同 kb 块双上限形态）。独立标题「环境速查（env）」。
	if len(envPicked) > 0 {
		envUsed := 0
		envLine := func(line string) bool {
			n := len(line) + 1
			if envUsed+n > envBlockBudget {
				return false
			}
			if used+n > budget {
				return false
			}
			b.WriteString(line)
			b.WriteByte('\n')
			used += n
			envUsed += n
			return true
		}
		if !envLine(fmt.Sprintf("## 环境速查（env·%d 条）", len(envPicked))) {
			truncated = true
		} else {
			for _, e := range envPicked {
				if !envLine(envEntryLine(e.Title, e.Tags, e.Summary)) {
					truncated = true
					break
				}
			}
		}
	}

	if truncated {
		b.WriteString(TruncationNote(budget))
		b.WriteByte('\n')
	}
	return b.String(), truncated, nil
}

// renderBodyLine 生成注入展示行：handles 非 nil 时把正文首字段编号替换为短句柄；
// handles 为 nil（HandleMap 失败）时原样返回 body——fail-open 降级路径，
// 注入形态退回旧版而不是因新功能失败。
func renderBodyLine(handles map[string]string, entryID, body string) string {
	if handles == nil {
		return body
	}
	return parser.DisplayLessonBody(handles[entryID], body)
}

// knowledgeLine 生成单条 knowledge 注入行：标题 — 摘要截 80 字 + 全文指针
// （标题内引号降级为单引号、换行压空格——单行不变量）。
func knowledgeLine(title, summary string) string {
	clean := func(s string) string {
		s = strings.ReplaceAll(s, `"`, `'`)
		s = strings.ReplaceAll(s, "\r", " ")
		s = strings.ReplaceAll(s, "\n", " ")
		return strings.TrimSpace(s)
	}
	title, summary = clean(title), clean(summary)
	if r := []rune(summary); len(r) > 80 {
		summary = string(r[:80]) + "…"
	}
	return fmt.Sprintf("- [kb] %s — %s（全文: zb query %q）", title, summary, title)
}

// envContextTags 返回注入上下文的消费侧平台集：本机 GOOS 映射 win/mac，恒含
// any（通用条目）。tags 语义=消费侧平台——在哪台机器上工作时适用（与
// cmd/zb envTagsAllowed 同一契约："从 Win 连 Mac 的方法" tag=win 而非 mac）。
func envContextTags() []string {
	tag := "win"
	if runtime.GOOS == "darwin" {
		tag = "mac"
	}
	return []string{tag, "any"}
} // envEligibleEntries 按 ctx 平台集过滤并排序 env 条目：MatchTags 语义
// （tags 空=通用恒入选；非空与 ctx 任一交集即入选）。排序契约=hit_count
// desc、id asc（env 命中由 env_query/zb bump 回写；不引入 last_hit 平局级——
// env 条目量小，两级足够且契约简单）。
func envEligibleEntries(entries []store.Entry, ctx []string) []store.Entry {
	var out []store.Entry
	for _, e := range entries {
		if store.MatchTags(e.Tags, ctx) {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].HitCount != out[j].HitCount {
			return out[i].HitCount > out[j].HitCount
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// envEntryLine 生成单条 env 注入行：标题（tags）→ 摘要 + 全文指针（单行
// 清洗同 knowledgeLine；tags 空=通用显示 any）。
func envEntryLine(title, tags, summary string) string {
	clean := func(s string) string {
		s = strings.ReplaceAll(s, `"`, `'`)
		s = strings.ReplaceAll(s, "\r", " ")
		s = strings.ReplaceAll(s, "\n", " ")
		return strings.TrimSpace(s)
	}
	title, summary = clean(title), clean(summary)
	if tags == "" {
		tags = "any"
	}
	if r := []rune(summary); len(r) > 80 {
		summary = string(r[:80]) + "…"
	}
	return fmt.Sprintf("- [env] %s（%s）→ %s（全文: zb query --kind env --q %q）", title, tags, summary, title)
}
