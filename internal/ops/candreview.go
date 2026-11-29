// candreview.go：tune 任务的 candidate 自动审核引擎（2026-11-12 用户授权
// 「能自动处理的就自动处理掉，该删删该加加」）。两段流水：
//
//	Stage A 确定性：summary/root_cause/fix 三字段 trim 后全空的残缺聚类壳
//	  直接 dismiss（无入库材料，无判断空间）；
//	Stage B 模型：按准入四问逐条单轮评审（非 agent loop），promote 走
//	  PromoteCandidate 既有写通道入库，reject 走 dismiss 可恢复通道。
//
// reject 刻意不走 RejectCandidate 终态（status=rejected）：rejected 语义是
// 人审终判，模型判断可错——dismissed 是自动处置的可恢复通道，误删可由人审
// 翻案重新 promote（写通道仍是 store 既有 API，无旁路 SQL）。
//
// fail-safe 方向（领域致命项）：一切 draft 解析/模型调用/输出解析/写库异常
// 归 manual 留人工，宁积压勿误删；写库错（含 ErrNotCandidateState/ErrConflict
// 状态竞争哨兵）逐条记 manual 继续下一条，不中断整批。模型面（Model/BaseURL/
// APIKey 任一空）禁用 → 队列全部 manual 且不视为失败。
package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"zb/internal/agent"
	"zb/internal/store"
)

// candReviewMaxPerRun 是单批评审上限缺省值：单条 30s 硬超时串行执行，
// 30 条已贴近 runner 单坑的分钟级预算，超出留次日。
const candReviewMaxPerRun = 30

// candJudgeTimeout 是单条模型评审的硬超时（client 内部重试受 ctx 约束，
// 取消即中止不吃退避）。
const candJudgeTimeout = 30 * time.Second

// candReasonMax 是 Detail.Reason 与留痕 note 的 rune 上限（报告口径）。
const candReasonMax = 120

// CandReviewConfig 是 candidate 自动审核的全部输入。
type CandReviewConfig struct {
	Store     *store.Store
	Model     string    // 空串=模型面禁用（Stage B 全 manual）
	BaseURL   string    // anthropic 兼容端点（同 impl）
	APIKey    string    // 空=模型面禁用
	MaxPerRun int       // 每批评审上限（<=0 时取默认 30）
	Now       time.Time // 零值=内部取 time.Now
}

// CandReviewResult 审核产出（报告口径）。
type CandReviewResult struct {
	Promoted  []int64            // Stage B 模型判收（已落库）
	Dismissed []int64            // Stage A 残缺壳 + Stage B 模型判删（均走 dismiss 可恢复通道）
	Manual    []int64            // 留人工（fail-safe 一切异常归此）
	Details   []CandReviewDetail // 每条一记录（id/verdict/reason 摘要）
}

// CandReviewDetail 单条候选的审核记录。
type CandReviewDetail struct {
	ID      int64
	Stage   string // "A" | "B"
	Verdict string // "promote" | "reject" | "manual"
	Reason  string // ≤120 rune
}

// candEntry 是单条候选的 Stage B 评审材料（模型输入与 mock 注入点）。
// Date 不进模型输入（json:"-"），仅供 promote 落库取 draft.first_seen。
type candEntry struct {
	ID        int64  `json:"id"`
	Shard     string `json:"shard"`
	Summary   string `json:"summary"`
	RootCause string `json:"root_cause"`
	Fix       string `json:"fix"`
	Date      string `json:"-"`
}

// candSystemPrompt 是 Stage B 评审系统提示词（用户 2026-11-12 定稿，一字
// 不差——改动即偏离验收契约）。
const candSystemPrompt = `你是 zkb 错误教训库的候选审核员。对给定条目按准入四问判定：
①是否平台/API/工具行为事实或跨会话可复用模式（单次调试叙事、域内调参结论不算）；
②root_cause 是否机理说明而非表象复述；
③fix 是否可执行动作而非「注意/小心」类泛词；
④正文价值是否足以让未来会话检索受益。
严格输出单个 JSON 对象（无其他文本）：{"verdict":"promote|reject|manual","reason":"≤60字理由"}
promote=四问全过应入库；reject=明确不合格（写明哪问不过）；manual=存疑留人工（如与已有知识部分重叠、价值边界模糊）。`

// candJudge 是「调模型拿判定」的包级注入点：生产=agent.Client 单轮
// Complete（复用重试/超时/脱敏面，不经 agent 循环）；测试注入 mock 不真
// 连网。verdict 值域 promote|reject|manual；err!=nil 时前两值无意义（调用
// 方归 manual）。
var candJudge = func(ctx context.Context, cfg CandReviewConfig, e candEntry) (verdict, reason string, err error) {
	c := agent.NewClient(cfg.BaseURL, cfg.APIKey, cfg.Model)
	ctx, cancel := context.WithTimeout(ctx, candJudgeTimeout)
	defer cancel()
	raw, err := c.Complete(ctx, candSystemPrompt, candEntryJSON(e), 1024)
	if err != nil {
		return "", "", err
	}
	return parseCandVerdict(raw)
}

// ReviewCandidates 对全部 pending candidate 跑两段自动审核，返回逐条记录。
// 整批级失败仅缺 Store 与 ListCandidates 出错；其余异常一律逐条归 manual。
func ReviewCandidates(cfg CandReviewConfig) (CandReviewResult, error) {
	var res CandReviewResult
	if cfg.Store == nil {
		return res, fmt.Errorf("ops: candidate 审核缺 store 句柄")
	}
	now := cfg.Now
	if now.IsZero() {
		now = time.Now()
	}
	pending, err := cfg.Store.ListCandidates(store.CandStatusCandidate)
	if err != nil {
		return res, fmt.Errorf("ops: 列举 pending candidate: %w", err)
	}

	// Stage A：确定性剔残缺壳。knowledge 候选材料形态不同（title/body 五
	// 字段，summary 常空），不能按 lesson 三字段判残缺——整类留人工。
	var queue []candEntry
	for _, c := range pending {
		if c.Kind == store.KindKnowledge {
			res.add(c.ID, "A", "manual", "knowledge 候选走人审通道")
			continue
		}
		var d store.CandidateDraft
		if jerr := json.Unmarshal([]byte(c.Draft), &d); jerr != nil {
			res.add(c.ID, "A", "manual", truncateRunes("draft 解析失败: "+jerr.Error(), candReasonMax))
			continue
		}
		if strings.TrimSpace(d.Summary) == "" &&
			strings.TrimSpace(d.RootCause) == "" &&
			strings.TrimSpace(d.Fix) == "" {
			if serr := cfg.Store.SetCandidateStatusGuarded(c.ID, store.CandStatusDismissed,
				candNoteSingle("auto-review: 残缺聚类壳无正文")); serr != nil {
				res.add(c.ID, "A", "manual", candWriteErr(serr))
				continue
			}
			res.add(c.ID, "A", "reject", "残缺聚类壳无正文")
			continue
		}
		queue = append(queue, candEntry{
			ID: c.ID, Shard: d.SuggestedShard, Summary: d.Summary,
			RootCause: d.RootCause, Fix: d.Fix, Date: d.FirstSeen,
		})
	}

	// Stage B：模型评审。模型面禁用（任一配置空）→ 全 manual 不失败；
	// 超单批上限 → manual 留次日（pending 留库，同日重跑留痕不丢）。
	modelOn := cfg.Model != "" && cfg.BaseURL != "" && cfg.APIKey != ""
	maxRun := cfg.MaxPerRun
	if maxRun <= 0 {
		maxRun = candReviewMaxPerRun
	}
	for i, e := range queue {
		if !modelOn {
			res.add(e.ID, "B", "manual", "模型未配置")
			continue
		}
		if i >= maxRun {
			res.add(e.ID, "B", "manual", "超过单批上限留次日")
			continue
		}
		verdict, reason, jerr := candJudge(context.Background(), cfg, e)
		if jerr != nil {
			res.add(e.ID, "B", "manual", truncateRunes("模型评审失败: "+jerr.Error(), candReasonMax))
			continue
		}
		switch verdict {
		case "promote":
			shard := strings.TrimSpace(e.Shard)
			if shard == "" {
				shard = "general"
			}
			date := strings.TrimSpace(e.Date)
			if date == "" {
				date = now.Format("2006-01-02")
			}
			if _, perr := cfg.Store.PromoteCandidate(store.PromoteInput{
				ID: e.ID, Shard: shard, Summary: e.Summary, RootCause: e.RootCause,
				Fix: e.Fix, Date: date, Now: now,
				Note: candNoteSingle("auto-review: " + reason),
			}); perr != nil {
				// 状态竞争（并发人审先行）/校验拒绝/写库错一律 manual，
				// 继续下一条不中断——宁积压勿误判。
				res.add(e.ID, "B", "manual", candWriteErr(perr))
				continue
			}
			res.add(e.ID, "B", "promote", reason)
		case "reject":
			// 走 dismiss 可恢复通道而非 RejectCandidate 终态——why 见文件
			// 头；note 落模型理由供人审翻案回溯。守卫版 UPDATE：评审窗口内
			// 人工已定终态（promoted/rejected）→ ErrNotCandidateState 归
			// manual，不覆盖人工决策（reviewer P1）。
			if serr := cfg.Store.SetCandidateStatusGuarded(e.ID, store.CandStatusDismissed,
				candNoteSingle("auto-review: "+reason)); serr != nil {
				res.add(e.ID, "B", "manual", candWriteErr(serr))
				continue
			}
			res.add(e.ID, "B", "reject", reason)
		default: // "manual"
			res.add(e.ID, "B", "manual", reason)
		}
	}
	return res, nil
}

// add 落一条 Detail 并聚合计数桶（verdict 值域外归 manual 兜底）。
func (r *CandReviewResult) add(id int64, stage, verdict, reason string) {
	r.Details = append(r.Details, CandReviewDetail{ID: id, Stage: stage, Verdict: verdict, Reason: reason})
	switch verdict {
	case "promote":
		r.Promoted = append(r.Promoted, id)
	case "reject":
		r.Dismissed = append(r.Dismissed, id)
	default:
		r.Manual = append(r.Manual, id)
	}
}

// parseCandVerdict 从模型自由文本提取首个 JSON 对象（容错：首个 '{' 到末个
// '}'——模型偶发在 JSON 外带说明文字）并校验 verdict 值域；取不出/解析失败/
// 值域外 → error（调用方 fail-safe 归 manual）。
func parseCandVerdict(raw string) (verdict, reason string, err error) {
	i := strings.Index(raw, "{")
	j := strings.LastIndex(raw, "}")
	if i < 0 || j <= i {
		return "", "", fmt.Errorf("输出不含 JSON 对象: %.80s", raw)
	}
	var v struct {
		Verdict string `json:"verdict"`
		Reason  string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw[i:j+1]), &v); err != nil {
		return "", "", fmt.Errorf("JSON 解析失败: %w", err)
	}
	switch v.Verdict {
	case "promote", "reject", "manual":
	default:
		return "", "", fmt.Errorf("verdict %q 值域外", v.Verdict)
	}
	return v.Verdict, truncateRunes(v.Reason, candReasonMax), nil
}

// candEntryJSON 是 Stage B 的 user 输入（id/shard/summary/root_cause/fix；
// Date 不透出）。
func candEntryJSON(e candEntry) string {
	b, err := json.Marshal(e)
	if err != nil {
		return "{}" // 全为可序列化标量字段，marshal 恒成功——防御占位不失败
	}
	return string(b)
}

// truncateRunes 按 rune 数截断（中文逐字计数，禁按字节切出残缺序列）。
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// candNoteSingle 把留痕压成单行（candidate note 与报告 Detail 均按行展示；
// 模型 reason 可能带换行——折中文分号保持可读，孤 \r 弃）。
func candNoteSingle(s string) string {
	return strings.NewReplacer("\r\n", "；", "\n", "；", "\r", "").Replace(s)
}

// candWriteErr 是写库失败的 Detail 理由（含 ErrNotCandidateState/ErrConflict
// 状态竞争哨兵——统一归 manual，文案带错误摘要可归因）。
func candWriteErr(err error) string {
	return truncateRunes("写库失败: "+err.Error(), candReasonMax)
}
