// integrate_engine.go：integrate 任务的确定性 candidate 粗筛引擎（设计终态
// A，2026-09-14）。零模型调用：两层 dup 粗筛（同签名重复 / 与已入库教训
// 重复）→ likely-dup 自动 reject（走 RejectCandidate 既有写通道，reason
// 落留痕），其余不动状态标 needs-review——绝不自动 promote（语义价值判断
// 留人工 /kb 终审，计划 A 节钉死）。原 headless agent 的 candidate 审核
// 与增量会话提取环节由本引擎整体替代；报告=确定性 HTML 组装。
//
// fail-closed：store 打开/查询/reject 失败 → error（调用方记 failed）；
// 零 candidate 不是错误（Reviewed=0 正常产报告，致命项 3 同款口径）。
package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"zb/internal/store"
)

// IntegrateEngineConfig 是确定性 integrate 引擎的全部输入（T6 runner 从
// Dirs+IndexDB 组装；路径均为绝对路径）。Today 格式 YYYY-MM-DD 由调用方
// 保证（报告标题与 reason 留痕前缀，同 runner 的 reportPath 日期契约）。
type IntegrateEngineConfig struct {
	DataDir    string // zkb 数据根（store.Open 用）
	InputPath  string // workdir/input.json（统计摘要进报告；空串/缺席容错）
	ReportPath string // reports/integrate-<date>.html（在线展开兼容）
	Today      string // YYYY-MM-DD
}

// IntegrateEngineResult 是引擎产出摘要（报告口径同源）。
type IntegrateEngineResult struct {
	Reviewed     int    // 粗筛处理的 candidate 数（本次全量待审集）
	AutoRejected int    // 自动 reject 的 likely-dup 数
	NeedReview   int    // 留待人工数（不动状态）
	ReportPath   string // 生成的 HTML 报告路径
}

// 粗筛展示常量：signature 聚类键最长 120 rune（analyze signatureOf 截断），
// reason 与报告展示截前缀即可供人工比对；representative 摘要同款限长。
const (
	integSigPrefixRunes = 40
	integTitleRunes     = 80
)

// integrateReject 是一条自动 reject 决策（reason 即 RejectCandidate 留痕，
// 报告明细与库内 note 同源——单一事实防两处漂移）。
type integrateReject struct {
	id     int64
	sig    string
	reason string
}

// integratePending 是一条 needs-review 条目（报告列表用；title 取
// draft.representative 摘要，解析失败容错为空）。
type integratePending struct {
	id    int64
	title string
}

// RunIntegrateDeterministic 执行确定性 integrate 粗筛：全量 candidate 态
// → 两层 dup 粗筛 → likely-dup reject（单入口）→ HTML 报告原子落盘。
// 幂等语义天然成立：reject 后状态翻转为 rejected，重跑不再进入待审集。
func RunIntegrateDeterministic(cfg IntegrateEngineConfig) (IntegrateEngineResult, error) {
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return IntegrateEngineResult{}, fmt.Errorf("integrate 引擎开库: %w", err)
	}
	defer st.Close()

	cands, err := st.ListCandidates(store.CandStatusCandidate)
	if err != nil {
		return IntegrateEngineResult{}, fmt.Errorf("integrate 引擎列候选: %w", err)
	}
	promoted, err := st.LessonSignatures()
	if err != nil {
		return IntegrateEngineResult{}, fmt.Errorf("integrate 引擎读已入库签名: %w", err)
	}

	rejects, pending := integrateScreen(cands, promoted)

	// 执行 reject：竞态窗口内（List 之后）条目被人工/其他通道处理时
	// RejectCandidate 报 ErrNotCandidateState——人工决策优先，引擎不覆盖，
	// 跳过且不计入 AutoRejected（报告摘要行留痕说明）。
	raced := 0
	for _, r := range rejects {
		if err := st.RejectCandidate(r.id, r.reason); err != nil {
			if errors.Is(err, store.ErrNotCandidateState) {
				raced++
				continue
			}
			return IntegrateEngineResult{}, fmt.Errorf("integrate 引擎拒绝候选 %d: %w", r.id, err)
		}
	}

	res := IntegrateEngineResult{
		Reviewed:     len(cands),
		AutoRejected: len(rejects) - raced,
		NeedReview:   len(pending),
		ReportPath:   cfg.ReportPath,
	}
	report := integrateRenderReport(cfg.Today, res, rejects, raced, pending, integrateStatLine(cfg.InputPath))
	if err := atomicWrite(cfg.ReportPath, []byte(report), 0o644); err != nil {
		return IntegrateEngineResult{}, fmt.Errorf("integrate 引擎写报告: %w", err)
	}
	return res, nil
}

// integrateScreen 对全量 candidate 态条目施加两层确定性 dup 粗筛，返回
// reject 决策与 needs-review 清单（纯函数，不触库——可测性优先）。
//
// 判据与顺序（层2 优先：整组命中不遗留同签名残条）：
//   - 层2：signature 已入库为 lesson（promoted 基线）→ 组内全部 reject，
//     reason 注明 promoted candidate id（与库内既有教训重复）。
//   - 层1：组内多条同签名 → 保留 id 最小者 needs-review，reject 其余。
//     确定性选择依据：candidate 表无 signature UNIQUE 约束，历史缺陷或
//     并发可生重复行；id 最小=最早落库=draft 材料累计窗口最长，钉死
//     「reject 较大 id」避免同组决策随遍历序漂移。
//
// 其余（单条且签名未入库）needs-review——语义价值判断留人工，绝不自动
// promote（红线）。
func integrateScreen(cands []store.Candidate, promoted map[string]int64) (rejects []integrateReject, pending []integratePending) {
	// 按 signature 分组（组内 id 升序——ListCandidates 已按 id 排序）。
	groups := make(map[string][]store.Candidate, len(cands))
	order := make([]string, 0, len(cands)) // 组序稳定=字典序输出稳定
	for _, c := range cands {
		if _, ok := groups[c.Signature]; !ok {
			order = append(order, c.Signature)
		}
		groups[c.Signature] = append(groups[c.Signature], c)
	}
	sort.Strings(order)

	for _, sig := range order {
		g := groups[sig]
		if pid, ok := promoted[sig]; ok {
			// 层2：签名已入库为 lesson（promoted candidate id=pid）。
			for _, c := range g {
				rejects = append(rejects, integrateReject{
					id:  c.ID,
					sig: sig,
					reason: fmt.Sprintf("auto: duplicate signature %q，签名已入库为 lesson（promoted candidate id=%d）",
						integrateSigPrefix(sig), pid),
				})
			}
			continue
		}
		keep := g[0] // 层1 保留 id 最小者（组内升序首位）
		pending = append(pending, integratePending{id: keep.ID, title: integrateDraftTitle(keep.Draft)})
		for _, c := range g[1:] {
			rejects = append(rejects, integrateReject{
				id:  c.ID,
				sig: sig,
				reason: fmt.Sprintf("auto: duplicate signature %q，同签名保留 id=%d（确定性去重：reject 较大 id）",
					integrateSigPrefix(sig), keep.ID),
			})
		}
	}
	return rejects, pending
}

// integrateSigPrefix 截签名前 n rune（超长加省略号）——reason 禁换行且
// 120 rune 全签名在留痕与报告中过长，前缀足以人工比对聚类键。
func integrateSigPrefix(sig string) string {
	if utf8.RuneCountInString(sig) <= integSigPrefixRunes {
		return sig
	}
	rs := []rune(sig)
	return string(rs[:integSigPrefixRunes]) + "…"
}

// integrateDraftTitle 解析 draft JSON 取 representative 摘要（≤n rune）。
// 解析失败/空值容错返回空串——报告展示字段，不 fail-closed。
func integrateDraftTitle(draft string) string {
	var d store.CandidateDraft
	if err := json.Unmarshal([]byte(draft), &d); err != nil {
		return ""
	}
	if utf8.RuneCountInString(d.Representative) <= integTitleRunes {
		return d.Representative
	}
	rs := []rune(d.Representative)
	return string(rs[:integTitleRunes]) + "…"
}

// integrateStatLine 读 input.json 的 statistics 节生成报告统计摘要行。
// InputPath 空串/读失败/解析失败/节缺席一律容错降级为说明行——粗筛主
// 路径数据源是 zkb 库，统计仅报告展示（与 tune 引擎 fail-closed 读 input
// 的差异是刻意的：两者对 input 的依赖强度不同）。
func integrateStatLine(inputPath string) string {
	if inputPath == "" {
		return "input.json 未注入（统计摘要缺席）"
	}
	raw, err := os.ReadFile(inputPath)
	if err != nil {
		return "input.json 读取失败（统计摘要缺席）"
	}
	var doc ExportDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "input.json 解析失败（统计摘要缺席）"
	}
	st := doc.Statistics
	if st == nil {
		return "statistics 节缺席（统计源故障 fail-open，粗筛不受影响）"
	}
	return fmt.Sprintf("窗口 %d 天（generated_at %s）：requests=%d，输入=%d（含缓存读 %d），输出=%d，会话=%d，模型 %d 个",
		st.WindowDays, st.GeneratedAt, st.Totals.Requests, st.Totals.In, st.Totals.CacheRead, st.Totals.Out, st.Totals.Sessions, len(st.ByModel))
}

// integrateRenderReport 确定性渲染自包含 HTML 报告（对齐 tuneengine.go：
// 内联 CSS 共用 tuneReportCSS、禁外链、全部动态文本 html.EscapeString
// 转义）。章节：粗筛摘要（三数+竞态注记）+ 统计摘要行 + 自动 reject
// 明细表（id/签名前缀/判据=note 原文）+ needs-review 列表（id/标题摘要）。
func integrateRenderReport(today string, res IntegrateEngineResult, rejects []integrateReject, raced int, pending []integratePending, statLine string) string {
	esc := html.EscapeString
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html lang=\"zh\">\n<head>\n<meta charset=\"utf-8\">\n")
	b.WriteString("<title>" + esc("integrate 整理报告 "+today) + "</title>\n")
	b.WriteString(tuneReportCSS)
	b.WriteString("</head>\n<body>\n")
	b.WriteString("<h1>" + esc("integrate 整理报告 · "+today) + "</h1>\n")
	b.WriteString("<p class=\"meta\">" + esc("确定性粗筛引擎生成（零模型调用）；绝不自动入库——promote 留人工 /kb 终审") + "</p>\n")

	b.WriteString("<h2>粗筛摘要</h2>\n<ul>\n")
	b.WriteString("<li>" + esc(fmt.Sprintf("处理候选：%d", res.Reviewed)) + "</li>\n")
	b.WriteString("<li>" + esc(fmt.Sprintf("自动拒绝（likely-dup）：%d", res.AutoRejected)) + "</li>\n")
	b.WriteString("<li>" + esc(fmt.Sprintf("待人工审核：%d", res.NeedReview)) + "</li>\n")
	if raced > 0 {
		b.WriteString("<li>" + esc(fmt.Sprintf("另有 %d 条在粗筛期间被并发处理（人工决策优先，引擎跳过）", raced)) + "</li>\n")
	}
	b.WriteString("</ul>\n")

	b.WriteString("<h2>统计摘要</h2>\n<p>" + esc(statLine) + "</p>\n")

	b.WriteString("<h2>自动拒绝明细（rejected）</h2>\n")
	if len(rejects) == 0 {
		b.WriteString("<p>" + esc("本次无自动拒绝") + "</p>\n")
	} else {
		b.WriteString("<table><tr><th>候选 id</th><th>签名前缀</th><th>判据（留痕 note）</th></tr>\n")
		for _, r := range rejects {
			b.WriteString("<tr><td>" + fmt.Sprintf("%d", r.id) + "</td><td>" + esc(integrateSigPrefix(r.sig)) +
				"</td><td>" + esc(r.reason) + "</td></tr>\n")
		}
		b.WriteString("</table>\n")
	}

	b.WriteString("<h2>待人工审核（needs-review）</h2>\n")
	if len(pending) == 0 {
		b.WriteString("<p>" + esc("本次无待审候选") + "</p>\n")
	} else {
		b.WriteString("<ol>\n")
		for _, p := range pending {
			title := p.title
			if title == "" {
				title = "（draft 摘要不可解析）"
			}
			b.WriteString("<li><b>" + fmt.Sprintf("#%d", p.id) + "</b>｜" + esc(title) + "</li>\n")
		}
		b.WriteString("</ol>\n")
	}
	b.WriteString("</body>\n</html>\n")
	return b.String()
}
