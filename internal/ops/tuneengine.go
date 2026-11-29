// tuneengine.go：tune 任务的确定性规则引擎（设计终态 B，2026-09-14）。
// 零模型调用：读 ops-export 的 input.json → 阈值规则 → 结构化建议落
// pending/tune-suggest-<date>.json（复用 D2c「采纳/忽略」页面闭环）+
// 自包含 HTML 报告。原 headless agent 的 tune 逻辑由本引擎整体替代。
//
// 职责红线：只产建议不应用（agents/skills/global 文件面不变）；candidate
// 表自动审核 2026-11-12 经用户授权放开（candreview.go，走 store 既有写通
// 道）（应用在采纳路由：guard-rule 已有确定性合入先例，agent-rule 由 T6
// 接入）。
// fail-closed：input 缺失/坏 JSON → error（调用方记 failed）；规则全不
// 命中 → 空建议+EmptyReason，不是错误（致命项 3）。
package ops

import (
	"encoding/json"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zb/internal/store"
)

// TuneEngineConfig 是确定性 tune 引擎的全部输入（T6 runner 从 Dirs+config
// 组装；路径均为绝对路径，引擎不自解析数据根——保持纯数据进纯建议出，
// 可测性优先）。Today 格式 YYYY-MM-DD 由调用方保证（runner 侧恒 Format
// 产物，同 SuggestPath 的 date 契约）。
type TuneEngineConfig struct {
	InputPath       string // workdir/input.json（RunExport 产物）
	SuggestPath     string // pending/tune-suggest-<date>.json（D2c 数据契约）
	ReportPath      string // reports/tune-<date>.html（在线展开兼容）
	GlobalAgentsDir string // 全局 agents 定义目录（判重扫描；空串=跳过）
	GlobalSkillsDir string // 全局 skills 目录（判重扫描；空串=跳过）
	Today           string // YYYY-MM-DD（建议 ID 前缀与文件名日期）
	DataDir         string // zkb 数据根（store.Open 用，integrate 引擎同口径）；空=跳过 lessons 陈旧检测
}

// TuneEngineResult 是引擎产出摘要（报告口径对齐用）。Applied 恒 0——
// 本引擎不应用建议（应用在采纳路由），字段预留防报告层二次判断。
type TuneEngineResult struct {
	Suggestions int    // 生成建议数（判重跳过的不计）
	Applied     int    // 恒 0（见上）
	ReportPath  string // 生成的 HTML 报告路径
	EmptyReason string // 规则不命中/全被判重时的人类可读说明（非错误）
}

// 保守阈值（计划「残留风险」开放项：上线后按真实 statistics 校准）。
// 2026-09-20 拍板：计数与占比由 AND 改 OR 组合——同族错误分裂成多类时
// 单类占比必低（取证：163 条仅 28% 居首），纯 AND 是结构性盲区；绝对
// 计数≥80 本身即强信号，不再要求同时高占比。
const (
	tuneErrMinCount    = 10      // 规则一：单错误类别最小计数（≥，硬下限）
	tuneErrMinShare    = 0.30    // 规则一：占 errors 总数比例下限（>）
	tuneErrAbsCount    = 80      // 规则一：大量绝对计数旁路（≥，占比不达也命中）
	tuneCandBacklogMax = 20      // 规则二：待审候选积压上限（>）
	tuneDedupMaxBytes  = 2 << 20 // 判重扫描单文件字节上限（防病态大文件拖慢引擎）
)

// 建议类别（路由判据=Category，不新增 kind 字段——与 guard-rule 确定性
// 合入同构；T6 采纳路由按 Category 分派：agent-rule=确定性文本段追加，
// source-idea 等走 impl 链）。
const (
	SuggestCatAgentRule   = "agent-rule"   // agents/skills 防护规则建议
	SuggestCatSourceIdea  = "source-idea"  // 流程增强建议（impl 链评估）
	SuggestCatStaleLesson = "stale-lesson" // lessons 陈旧检测（待审制：绝不自动删）
	SuggestCatStaleEnv    = "stale-env"    // env 陈旧检测（已退役主机名/IP，待审制同上）
)

// RunTuneDeterministic 执行确定性 tune：读 input → 规则求值 →
// agents/skills 判重过滤 → 建议原子落盘 → HTML 报告原子落盘。
// 建议文件整文件覆盖写（同日重跑语义，与 headless 契约一致——用户决策
// 在独立 tune-status 文件，不受覆盖影响）。
func RunTuneDeterministic(cfg TuneEngineConfig) (TuneEngineResult, error) {
	raw, err := os.ReadFile(cfg.InputPath)
	if err != nil {
		return TuneEngineResult{}, fmt.Errorf("tune 引擎读 input: %w", err)
	}
	var doc ExportDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return TuneEngineResult{}, fmt.Errorf("tune 引擎解析 input %s: %w", cfg.InputPath, err)
	}

	hits := tuneEvalRules(&doc)

	// 判重：核心句已存在于 agents/skills 定义 → 跳过（建议被采纳应用后，
	// 同句不再重复建议，防建议轰炸）。
	kept := make([]TuneSuggestItem, 0, len(hits))
	deduped := 0
	for _, h := range hits {
		if tuneCoreExists(cfg.GlobalAgentsDir, cfg.GlobalSkillsDir, h.core) {
			deduped++
			continue
		}
		kept = append(kept, h.item)
	}

	// lessons 陈旧检测（2026-11-16，待审制附加规则）：命中才追加一条
	// stale-lesson 建议，无命中不追加（保持建议文件干净）。不参与 agents/
	// skills 判重——它是数据侧死条目清单，与定义面判重无关；DataDir 空=
	// 数据源未配置，直接跳过（runner 侧 IndexDB 缺席即此形态）。
	if cfg.DataDir != "" {
		if stale, ok := tuneStaleLessonHit(cfg.DataDir); ok {
			kept = append(kept, stale)
		}
		// env 陈旧检测（2026-11-18 kind=env 全链）：同款 fail-open 待审制，
		// 不参与 agents/skills 判重（数据侧死条目清单）。
		if stale, ok := tuneStaleEnvHit(cfg.DataDir); ok {
			kept = append(kept, stale)
		}
	}

	// ID/TS 统一在落盘前填充：ID 沿用 promptTune 既有惯例 <today>-NN
	// （NN 两位序号 01 起，与 headless 产物同形）；TS 与状态文件同格式。
	now := time.Now().Format("2006-01-02 15:04:05")
	for i := range kept {
		kept[i].ID = fmt.Sprintf("%s-%02d", cfg.Today, i+1)
		kept[i].TS = now
	}
	suggest := TuneSuggest{Date: cfg.Today, Items: kept}
	data, err := json.MarshalIndent(suggest, "", "  ")
	if err != nil {
		return TuneEngineResult{}, err
	}
	if err := atomicWrite(cfg.SuggestPath, append(data, '\n'), 0o644); err != nil {
		return TuneEngineResult{}, fmt.Errorf("tune 引擎写建议: %w", err)
	}

	empty := ""
	if len(kept) == 0 {
		if deduped > 0 {
			empty = fmt.Sprintf("%d 条规则命中，但建议核心句已存在于 agents/skills 定义（判重跳过，防重复建议）", deduped)
		} else {
			empty = tuneMissReason(&doc)
		}
	}
	report := tuneRenderReport(cfg.Today, &doc, suggest, empty)
	if err := atomicWrite(cfg.ReportPath, []byte(report), 0o644); err != nil {
		return TuneEngineResult{}, fmt.Errorf("tune 引擎写报告: %w", err)
	}
	return TuneEngineResult{
		Suggestions: len(kept),
		Applied:     0, // 本引擎不应用（红线：应用在采纳路由）
		ReportPath:  cfg.ReportPath,
		EmptyReason: empty,
	}, nil
}

// tuneRuleHit 是规则求值的中间产物：core=判重核心句（Suggestion 的稳定
// 子串，不含计数/占比等每日变化的数字——否则判重永不命中），item 为
// 建议主体（ID/TS 由落盘前统一填充）。
type tuneRuleHit struct {
	core string
	item TuneSuggestItem
}

// tuneEvalRules 对 doc 施加全部确定性规则（当前两条；命中顺序即建议序）。
func tuneEvalRules(doc *ExportDoc) []tuneRuleHit {
	var hits []tuneRuleHit
	if h, ok := tuneRuleErrConcentration(doc); ok {
		hits = append(hits, h)
	}
	if h, ok := tuneRuleCandidateBacklog(doc); ok {
		hits = append(hits, h)
	}
	return hits
}

// tuneErrSlice 取错误聚合源：tune 节优先（tune 任务专用节，与 statistics
// 同源），缺省回退 statistics 节；两节均缺席=无数据。
func tuneErrSlice(doc *ExportDoc) []ExportStatErr {
	if doc.Tune != nil && len(doc.Tune.TopErrors) > 0 {
		return doc.Tune.TopErrors
	}
	if doc.Statistics != nil {
		return doc.Statistics.TopErrors
	}
	return nil
}

// tuneRuleErrConcentration 规则一：top_errors 某类别 count≥tuneErrMinCount
// 且（占比>tuneErrMinShare 或 count≥tuneErrAbsCount）→ 建议 agents/skills
// 加防护规则。多类别同时命中只取计数最高的一条（保守，防一次报告轰炸
// 多条同类建议）；证据字段引用数字与来源节（与报告同口径）。
func tuneRuleErrConcentration(doc *ExportDoc) (tuneRuleHit, bool) {
	errs := tuneErrSlice(doc)
	total := 0
	for _, e := range errs {
		total += e.Count
	}
	if total <= 0 {
		return tuneRuleHit{}, false
	}
	best := -1
	for i, e := range errs {
		share := float64(e.Count) / float64(total)
		if e.Count >= tuneErrMinCount && (share > tuneErrMinShare || e.Count >= tuneErrAbsCount) &&
			(best < 0 || e.Count > errs[best].Count) {
			best = i
		}
	}
	if best < 0 {
		return tuneRuleHit{}, false
	}
	e := errs[best]
	share := float64(e.Count) / float64(total)
	window := ""
	if st := doc.Statistics; st != nil {
		window = fmt.Sprintf("（窗口 %d 天，generated_at %s）", st.WindowDays, st.GeneratedAt)
	}
	core := "【错误集中防护】" + e.Category + " 类错误高频复发时，先核对工具调用前置条件"
	return tuneRuleHit{
		core: core,
		item: TuneSuggestItem{
			Title:    "高频错误防护：" + e.Category,
			Level:    "高",
			Category: SuggestCatAgentRule,
			Evidence: fmt.Sprintf("statistics.top_errors：%s 类错误 %d 次，占 errors 总数 %.1f%%%s",
				e.Category, e.Count, share*100, window),
			Suggestion: core + fmt.Sprintf(
				"。建议在 agents/skills 定义追加防护规则：%s 类错误在统计窗口内 %d 次（占比 %.1f%%），调用相关工具前先检查参数与前置条件，命中已知教训则按教训纠正后重试。",
				e.Category, e.Count, share*100),
			Status: SuggestProposed,
		},
	}, true
}

// tuneCandBacklog 返回待审候选积压数（candidates 节保留条数+截断省略数，
// 恰为全局待审集总量）；节缺席返回 -1 区分「无数据」与「零积压」。
// 口径说明：任务原文「tune 节 recent_pending」的括注意图为待审候选积压，
// 而 recent_pending 实为 integrate 优化点文件（exporter 截 ≤5 个，恒不可
// 超 20）；真正的积压信号在 candidates 节（全局待审集+截断省略计数）。
func tuneCandBacklog(doc *ExportDoc) int {
	if doc.Candidates == nil {
		return -1
	}
	return len(*doc.Candidates) + doc.CandidatesOmitted
}

// tuneRuleCandidateBacklog 规则二：待审候选积压>tuneCandBacklogMax →
// 建议增强 candidate 清理流程（source-idea，走 impl 链评估实现）。
func tuneRuleCandidateBacklog(doc *ExportDoc) (tuneRuleHit, bool) {
	n := tuneCandBacklog(doc)
	if n <= tuneCandBacklogMax {
		return tuneRuleHit{}, false
	}
	core := fmt.Sprintf("【候选清理】待审候选积压超过 %d 条，建议增强 candidate 清理流程", tuneCandBacklogMax)
	return tuneRuleHit{
		core: core,
		item: TuneSuggestItem{
			Title:    fmt.Sprintf("待审候选积压：%d 条", n),
			Level:    "中",
			Category: SuggestCatSourceIdea,
			Evidence: fmt.Sprintf("candidates 节：待审候选 %d 条（另有截断省略 %d 条），总计 %d，超过阈值 %d",
				len(*doc.Candidates), doc.CandidatesOmitted, n, tuneCandBacklogMax),
			Suggestion: core +
				"：提高每日 integrate 审核吞吐（对明确重复签名自动 reject），并在 /kb 页定期人工终审消化积压。",
			Status: SuggestProposed,
		},
	}, true
}

// staleLessonKeywords 是已退役功能关键词清单（lessons 陈旧检测，2026-11-16
// 架构提案 #3，待审制）：功能退役后仍引用其名的 lesson 是死条目（照做必然
// 失败），由 tune 每日确定性扫描出清单交人工终审——只产建议，绝不自动删。
// 维护口径：功能退役（代码/文件物理删除）时把其用户可见名字加进本切片；
// 匹配为 title+summary+body 子串包含，新增词须足够特异防误报。
var staleLessonKeywords = []string{
	"挂链",            // commit 覆盖检查挂链提醒（2026-11-16 整支退役）
	"guard-rule",    // guard-rule 起草（2026-09-14 拍板退役，函数已物理删除）
	"LEDGER.md",     // 台账文件形态（2026-11-16 db 化后归档只读）
	".zcode-permit", // 会话临时白名单 permit 文件（已退役）
	"宿主子会话",         // 宿主通道派发（2026-11-16 拍板弃用，原生 spawn 唯一）
}

// staleLessonMaxHits 是单条 stale-lesson 建议的命中明细上限（防单条建议
// 膨胀；超出截断，总数在 title/evidence/suggestion 注明）。
const staleLessonMaxHits = 20

// StaleLessonHit 是 stale-lesson 建议的单条命中明细（TuneSuggestItem.Hits
// 数组元素；shard/entryID 定位条目，keyword 说明死因）。
type StaleLessonHit struct {
	Shard   string `json:"shard"`
	EntryID string `json:"entryID"`
	Title   string `json:"title"`
	Keyword string `json:"keyword"`
}

// tuneStaleLessonHit 扫描数据根全部 lessons，命中已退役功能关键词的条目
// 聚成一条 stale-lesson 建议。fail-open：开库/列条目失败按无命中处理
// （陈旧检测是附加诊断，不阻塞 tune 主产物建议+报告）；无命中返回
// ok=false（调用方不追加条目）。单条目命中多个关键词时只记清单序最先的
// 一个（清单序=维护序，一条死条目一次陈述足够）。
func tuneStaleLessonHit(dataDir string) (TuneSuggestItem, bool) {
	st, err := store.Open(dataDir)
	if err != nil {
		return TuneSuggestItem{}, false
	}
	defer st.Close()
	entries, err := st.ListEntries(store.KindLesson)
	if err != nil {
		return TuneSuggestItem{}, false
	}
	var hits []StaleLessonHit
	for _, e := range entries {
		body, _, _ := st.GetBody(e.EntryID) // 正文缺失按空串扫（title 仍可命中）
		text := e.Title + "\n" + e.Summary + "\n" + body
		for _, kw := range staleLessonKeywords {
			if strings.Contains(text, kw) {
				hits = append(hits, StaleLessonHit{
					Shard: e.Shard, EntryID: e.EntryID, Title: e.Title, Keyword: kw,
				})
				break
			}
		}
	}
	if len(hits) == 0 {
		return TuneSuggestItem{}, false
	}
	total := len(hits)
	trunc := ""
	if total > staleLessonMaxHits {
		hits = hits[:staleLessonMaxHits]
		trunc = fmt.Sprintf("（明细截断为前 %d 条）", staleLessonMaxHits)
	}
	kws := make([]string, 0, len(staleLessonKeywords))
	for _, kw := range staleLessonKeywords {
		kws = append(kws, kw)
	}
	detail := make([]string, 0, len(hits))
	for _, h := range hits {
		detail = append(detail, fmt.Sprintf("%s#%s《%s》[%s]", h.Shard, h.EntryID, h.Title, h.Keyword))
	}
	return TuneSuggestItem{
		Title:    fmt.Sprintf("lessons 陈旧检测：%d 条引用已退役功能", total),
		Level:    "低",
		Category: SuggestCatStaleLesson,
		Evidence: fmt.Sprintf("lessons 全库扫描命中已退役功能关键词（%s）共 %d 条%s；明细：%s",
			strings.Join(kws, "/"), total, trunc, strings.Join(detail, "；")),
		Suggestion: fmt.Sprintf("共 %d 条 lesson 仍引用已退役功能（死条目，照做必然失败）%s：确认已退役可整条删除或改写去引用。",
			total, trunc),
		Status: SuggestProposed,
		Hits:   hits,
	}, true
}

// staleEnvKeywords 是已退役主机名/IP 关键词清单（env 陈旧检测，2026-11-18，
// 待审制）：主机退役/IP 变更后仍引用旧名的 env 条目是死条目（照连必然失败），
// 由 tune 每日确定性扫描出清单交人工终审——只产建议，绝不自动删。
// 维护口径同 staleLessonKeywords：主机下线/换 IP 时把旧主机名或旧 IP 加进本
// 切片（具体值是本机环境事实，不预置通用词防误报）；匹配为 title+summary+
// body 子串包含，新增词须足够特异。清单为空=零命中零建议（功能就位不空转）。
var staleEnvKeywords = []string{}

// tuneStaleEnvHit 扫描数据根全部 env 条目，命中已退役主机名/IP 关键词的条目
// 聚成一条 stale-env 建议。fail-open 与复用口径同 tuneStaleLessonHit（命中
// 结构复用 StaleLessonHit：shard/entryID/title/keyword 四字段语义通用）。
func tuneStaleEnvHit(dataDir string) (TuneSuggestItem, bool) {
	if len(staleEnvKeywords) == 0 {
		return TuneSuggestItem{}, false
	}
	st, err := store.Open(dataDir)
	if err != nil {
		return TuneSuggestItem{}, false
	}
	defer st.Close()
	entries, err := st.ListEntries(store.KindEnv)
	if err != nil {
		return TuneSuggestItem{}, false
	}
	var hits []StaleLessonHit
	for _, e := range entries {
		body, _, _ := st.GetBody(e.EntryID)
		text := e.Title + "\n" + e.Summary + "\n" + body
		for _, kw := range staleEnvKeywords {
			if strings.Contains(text, kw) {
				hits = append(hits, StaleLessonHit{
					Shard: e.Shard, EntryID: e.EntryID, Title: e.Title, Keyword: kw,
				})
				break
			}
		}
	}
	if len(hits) == 0 {
		return TuneSuggestItem{}, false
	}
	total := len(hits)
	trunc := ""
	if total > staleLessonMaxHits {
		hits = hits[:staleLessonMaxHits]
		trunc = fmt.Sprintf("（明细截断为前 %d 条）", staleLessonMaxHits)
	}
	kws := make([]string, 0, len(staleEnvKeywords))
	for _, kw := range staleEnvKeywords {
		kws = append(kws, kw)
	}
	detail := make([]string, 0, len(hits))
	for _, h := range hits {
		detail = append(detail, fmt.Sprintf("%s#%s《%s》[%s]", h.Shard, h.EntryID, h.Title, h.Keyword))
	}
	return TuneSuggestItem{
		Title:    fmt.Sprintf("env 陈旧检测：%d 条引用已退役主机名/IP", total),
		Level:    "低",
		Category: SuggestCatStaleEnv,
		Evidence: fmt.Sprintf("env 全库扫描命中已退役主机名/IP 关键词（%s）共 %d 条%s；明细：%s",
			strings.Join(kws, "/"), total, trunc, strings.Join(detail, "；")),
		Suggestion: fmt.Sprintf("共 %d 条 env 条目仍引用已退役主机名/IP（死条目，照连必然失败）%s：确认主机已下线可整条删除或改写为新地址。",
			total, trunc),
		Status: SuggestProposed,
		Hits:   hits,
	}, true
}

// tuneCoreExists 判重核心句扫描：agents/skills 两目录递归读全部常规文件，
// strings.Contains 粗判核心句是否已在现有定义文本中。目录不存在/不可读
// fail-open（返回 false——扫不到不等于不存在，宁可重复建议也不静默吞）。
func tuneCoreExists(agentsDir, skillsDir, core string) bool {
	if core == "" {
		return false
	}
	for _, dir := range []string{agentsDir, skillsDir} {
		if dir != "" && tuneDirContains(dir, core) {
			return true
		}
	}
	return false
}

// tuneDirContains 单目录递归扫描（skills 为 <name>/SKILL.md 嵌套布局，
// 必须 WalkDir 而非单层列出）。单项失败跳过不中断（fail-open）。
func tuneDirContains(dir, core string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if found {
			return filepath.SkipAll
		}
		if err != nil || d.IsDir() {
			return nil // 根目录不存在/单项失败：跳过继续（扫不出=不判重）
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > tuneDedupMaxBytes {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		if strings.Contains(string(data), core) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// tuneMissReason 生成规则全不命中的人类可读说明（result 与报告共用）：
// 每条规则给出「实际值 vs 阈值」一句话，便于上线后按真实数据校准阈值。
func tuneMissReason(doc *ExportDoc) string {
	var parts []string
	if errs := tuneErrSlice(doc); len(errs) == 0 {
		parts = append(parts, "top_errors 无数据")
	} else {
		total, bestCnt := 0, 0
		for _, e := range errs {
			total += e.Count
			if e.Count > bestCnt {
				bestCnt = e.Count
			}
		}
		parts = append(parts, fmt.Sprintf("错误类别最高计数 %d/占比 %.1f%%，未达阈值（计数≥%d 且（占比>%.0f%% 或计数≥%d），量与占比两路均未达）",
			bestCnt, float64(bestCnt)/float64(total)*100, tuneErrMinCount, tuneErrMinShare*100, tuneErrAbsCount))
	}
	if n := tuneCandBacklog(doc); n < 0 {
		parts = append(parts, "待审候选节缺席")
	} else {
		parts = append(parts, fmt.Sprintf("待审候选积压 %d 条，未超阈值 %d", n, tuneCandBacklogMax))
	}
	// 前缀带「系统正常」结论（2026-09-20 反馈：光说"规则未命中"读者不知道
	// 是好事还是坏事——未命中=系统状态正常，无需生成调优建议）
	return "规则未命中（系统状态正常，无需生成调优建议）：" + strings.Join(parts, "；")
}

// tuneReportCSS 是报告内联样式（自包含单文件契约：禁外链外部资源；
// 纯 ASCII，无动态内容）。
const tuneReportCSS = `<style>
body{font-family:"Microsoft YaHei",system-ui,sans-serif;max-width:960px;margin:24px auto;padding:0 16px;color:#1f2937;line-height:1.6}
h1{font-size:1.4em;border-bottom:2px solid #2563eb;padding-bottom:8px}
h2{font-size:1.1em;margin-top:24px;color:#1d4ed8}
.meta{color:#6b7280;font-size:.9em}
table{border-collapse:collapse;margin:8px 0}
th,td{border:1px solid #d1d5db;padding:4px 12px;text-align:left}
th{background:#eff6ff}
li{margin:8px 0}
</style>
`

// tuneRenderReport 确定性渲染自包含 HTML 报告（沿用旧 prompt 对报告的
// 形态要求：内联 CSS、禁外链）。章节：统计摘要（window/totals/by_model
// 各一行）+ top_errors 表 + 生成建议列表 + 空建议时的 EmptyReason 说明。
// 全部动态文本经 html.EscapeString 转义（数字字段为纯数字/百分号，安全）。
func tuneRenderReport(today string, doc *ExportDoc, s TuneSuggest, empty string) string {
	esc := html.EscapeString
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html lang=\"zh\">\n<head>\n<meta charset=\"utf-8\">\n")
	b.WriteString("<title>" + esc("tune 调优报告 "+today) + "</title>\n")
	b.WriteString(tuneReportCSS)
	b.WriteString("</head>\n<body>\n")
	b.WriteString("<h1>" + esc("tune 调优报告 · "+today) + "</h1>\n")
	b.WriteString("<p class=\"meta\">" + esc("确定性规则引擎生成（零模型调用）；建议文件 pending/tune-suggest-"+today+".json") + "</p>\n")

	b.WriteString("<h2>统计摘要</h2>\n<ul>\n")
	b.WriteString("<li>" + esc(fmt.Sprintf("窗口：%s ~ %s", doc.Window.Since, doc.Window.Until)) + "</li>\n")
	if st := doc.Statistics; st != nil {
		t := st.Totals
		b.WriteString("<li>" + esc(fmt.Sprintf("总计：requests=%d，输入=%d（含缓存读 %d），输出=%d，缓存读=%d，会话=%d",
			t.Requests, t.In, t.CacheRead, t.Out, t.CacheRead, t.Sessions)) + "</li>\n")
		if len(st.ByModel) > 0 {
			parts := make([]string, 0, len(st.ByModel))
			for _, m := range st.ByModel {
				parts = append(parts, fmt.Sprintf("%s（输入 %d，输出 %d，会话 %d，占比 %.1f%%）",
					m.Model, m.In, m.Out, m.Sessions, m.Share*100))
			}
			b.WriteString("<li>" + esc("模型分布："+strings.Join(parts, "；")) + "</li>\n")
		} else {
			b.WriteString("<li>" + esc("模型分布：无数据") + "</li>\n")
		}
	} else {
		b.WriteString("<li>" + esc("statistics 节缺席（统计源故障 fail-open）") + "</li>\n")
	}
	b.WriteString("</ul>\n")

	b.WriteString("<h2>错误聚合（top_errors）</h2>\n")
	if errs := tuneErrSlice(doc); len(errs) == 0 {
		b.WriteString("<p>" + esc("top_errors 无数据") + "</p>\n")
	} else {
		total := 0
		for _, e := range errs {
			total += e.Count
		}
		b.WriteString("<table><tr><th>类别</th><th>计数</th><th>占比</th></tr>\n")
		for _, e := range errs {
			b.WriteString("<tr><td>" + esc(e.Category) + "</td><td>" + fmt.Sprintf("%d", e.Count) +
				"</td><td>" + fmt.Sprintf("%.1f%%", float64(e.Count)/float64(total)*100) + "</td></tr>\n")
		}
		b.WriteString("</table>\n")
	}

	b.WriteString("<h2>生成建议</h2>\n")
	b.WriteString("<p class=\"meta\">" + esc(fmt.Sprintf("保守阈值：错误类计数≥%d 且（占比>%.0f%% 或计数≥%d）；待审候选积压>%d（计数与占比 OR 组合防同族分裂盲区，2026-09-20 起；上线后按真实 statistics 校准）",
		tuneErrMinCount, tuneErrMinShare*100, tuneErrAbsCount, tuneCandBacklogMax)) + "</p>\n")
	if len(s.Items) == 0 {
		b.WriteString("<p>" + esc(empty) + "</p>\n")
	} else {
		b.WriteString("<ol>\n")
		for _, it := range s.Items {
			b.WriteString("<li><b>" + esc(it.ID) + "</b>｜类别 " + esc(it.Category) + "｜级别 " + esc(it.Level) + "<br>\n")
			b.WriteString("建议：" + esc(it.Suggestion) + "<br>\n")
			b.WriteString("证据：" + esc(it.Evidence) + "</li>\n")
		}
		b.WriteString("</ol>\n")
	}
	b.WriteString("</body>\n</html>\n")
	return b.String()
}
