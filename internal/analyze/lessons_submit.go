// lessons_submit.go 是教训提交入队的共用通道（MCP lessons_submit 工具与
// CLI add --pending 双入口单点，防两处分头实现漂移）：校验（默认 fail-closed
// 严格校验标签；仅 MCP 入口传 DropUnknownTags: true 放宽为丢弃未知标签并提示）
// → 平台标注自动补 → 签名查重三态 → 构造 Candidate 落待审（不入库）。
// 普通标签仍入候选待人工终审；tags 含 wontfix（已知不处理：上游 bug/偶发/
// 不修）时 InsertCandidate 后立即 PromoteCandidate 直入库（AI 自助闭环，
// 2026-12-03）——失败不返回 error（候选已入队，重试会撞 pending duplicate），
// 以 Warning 如实透出半成功状态，人工可补 promote。
package analyze

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"zb/internal/parser"
	"zb/internal/store"
)

// lessonSubmitMaxFieldRunes 是 summary/root_cause/fix 单字段 rune 上限
// （防超长垃圾回流待审列表；存量条目单字段实测最长 ~200 rune，500 留足
// 余量）。rune 计数防按字节误判中文（knowledgeMinBodyRunes 同纪律）。
const lessonSubmitMaxFieldRunes = 500

// LessonSubmitInput 是教训提交入参（双入口共用；字段原样传入，函数内
// 统一 TrimSpace）。
type LessonSubmitInput struct {
	Shard           string
	Date            string // 可空=当天；MM-DD / YYYY-MM-DD 均可（与 promote 同口径）
	Summary         string
	RootCause       string
	Fix             string
	Tags            []string // 受控 slug（可空）；恰含 windows/macos 之一时触发平台前缀自动补
	Source          string   // 来源标识（"mcp" / "cli"），入 candidate 的 note 与 draft.Sessions
	DropUnknownTags bool     // 零值 false=fail-closed 严格 ValidateTags（CLI 默认）；true=FilterTags 丢弃未知标签并提示（MCP）
}

// LessonSubmitResult 是提交结果（校验/存储错误走 error 返回；查重命中与
// 入队成功走本结构，Duplicate 空=入队成功）。
type LessonSubmitResult struct {
	CandidateID int64    // 入队成功=新候选 id；pending 撞车=既有候选 id
	Duplicate   string   // "incoming"（签名已入库）| "pending"（同签名待审中）
	Ref         int64    // duplicate=incoming 时的 promoted candidate id（已入库线索）
	Message     string   // 拒绝说明（Duplicate 非空时）
	Tags        []string // 词表过滤后保留的合法标签（空/全未知时为 nil）
	DroppedTags []string // 词表外被丢弃的标签（无未知标签时为 nil）
	Warning     string   // 丢弃未知标签时的提示文案（无未知标签时为空）
	Promoted    bool     // true=tags 含 wontfix 已直接入库（免人工 promote）
	EntryID     string   // 直入库条目 id（Promoted 时非空）
	EntryRef    string   // 直入库引用 "shard#ref"（Promoted 时非空）
}

// hasTag 报告 tags 是否含 want（大小写不敏感；tags 已由 FilterTags/ValidateTags 归一化）。
func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if strings.EqualFold(t, want) {
			return true
		}
	}
	return false
}

// SubmitLesson 校验并提交一条教训入待审队列。查重三态：
//   - 新签名 → InsertCandidate 落待审（CandidateID>0，Duplicate 空）；
//   - 签名命中已入库（LessonSignatures=promoted 行签名集）→ 拒，
//     Duplicate=incoming + Ref；
//   - 签名命中待审 candidate → 拒，Duplicate=pending + CandidateID。
//     rejected/dismissed 的既有行不算撞车——终态是人的决定，重提产生
//     新候选重审（与 integrate 层2 只比 promoted 行同口径）。
//
// 查重语义（须如实透出到工具描述，禁静默假装强去重）：SignatureOf 对本
// 通道 summary 求签名，与「同接口重复提交」「同 pending 候选」保证可比；
// 对存量 analyze 错误文本聚类教训是不同输入域（错误原文 vs 摘要句式）的
// 尽力匹配，不承诺强查重——integrate 每日粗筛兜底。
func SubmitLesson(st *store.Store, in LessonSubmitInput, now time.Time) (LessonSubmitResult, error) {
	shard := strings.TrimSpace(in.Shard)
	summary := strings.TrimSpace(in.Summary)
	rootCause := strings.TrimSpace(in.RootCause)
	fix := strings.TrimSpace(in.Fix)
	date := strings.TrimSpace(in.Date)
	source := strings.TrimSpace(in.Source)
	if source == "" {
		source = "manual"
	}
	if !store.LessonShards[shard] {
		return LessonSubmitResult{}, fmt.Errorf("shard %q 不在白名单（general/cpp/windows/toolchain/zcode/experiment）", shard)
	}
	if summary == "" || rootCause == "" || fix == "" {
		return LessonSubmitResult{}, fmt.Errorf("summary/root_cause/fix 三者必填非空")
	}
	// 条目=单行不变量（promote 同款校验前置到提交口，/kb 列表单行展示）。
	for _, f := range []string{summary, rootCause, fix} {
		if strings.ContainsAny(f, "\n\r") {
			return LessonSubmitResult{}, fmt.Errorf("字段禁换行，多段内容用分号/①②连接: %q", f)
		}
	}
	for name, f := range map[string]string{"summary": summary, "root_cause": rootCause, "fix": fix} {
		if n := utf8.RuneCountInString(f); n > lessonSubmitMaxFieldRunes {
			return LessonSubmitResult{}, fmt.Errorf("%s 过长（%d rune > 上限 %d）", name, n, lessonSubmitMaxFieldRunes)
		}
	}
	dateNorm := now.Format("2006-01-02")
	if date != "" {
		norm, ok := parser.ParseLessonDate(date, now)
		if !ok {
			return LessonSubmitResult{}, fmt.Errorf("date %q 非法（须 MM-DD 或 YYYY-MM-DD）", date)
		}
		dateNorm = norm
	}
	// tags 校验：默认 fail-closed 严格调用 ValidateTags（CLI add --pending 等）；
	// 仅 DropUnknownTags=true（MCP lessons_submit）按受控词表分流，丢弃词表外未知项
	// 并透出 DroppedTags/Warning，避免模型自拟 slug 导致整次提交被拒白费一轮。
	rawTags := make([]string, 0, len(in.Tags))
	for _, t := range in.Tags {
		if v := strings.TrimSpace(t); v != "" {
			rawTags = append(rawTags, v)
		}
	}
	var tags, dropped []string
	var warning string
	if in.DropUnknownTags {
		var err error
		tags, dropped, err = st.FilterTags(strings.Join(rawTags, ","))
		if err != nil {
			return LessonSubmitResult{}, err
		}
		if len(dropped) > 0 {
			// 词表运行时生成（内部仓/开源仓词表不同，禁写死）；ListTags 失败
			// 回退旧文案，绝不因此让提交失败。
			validSlugs := []string{}
			if all, lerr := st.ListTags(); lerr == nil {
				for _, t := range all {
					validSlugs = append(validSlugs, t.Slug)
				}
			}
			if len(validSlugs) > 0 {
				warning = fmt.Sprintf("已忽略词表外标签: %s；合法词表: %s（无需重提，下次直接用这些 slug）",
					strings.Join(dropped, ", "), strings.Join(validSlugs, ","))
			} else {
				warning = fmt.Sprintf("已忽略词表外标签: %s（zb tags 查词表），无需重提", strings.Join(dropped, ", "))
			}
		}
	} else {
		if err := st.ValidateTags(strings.Join(rawTags, ",")); err != nil {
			return LessonSubmitResult{}, err
		}
		if len(rawTags) > 0 {
			tags = rawTags
		}
	}
	summary = annotatePlatform(summary, tags)

	sig := SignatureOf(summary)
	sigs, err := st.LessonSignatures()
	if err != nil {
		return LessonSubmitResult{}, err
	}
	if id, ok := sigs[sig]; ok {
		return LessonSubmitResult{
			Duplicate:   "incoming",
			Ref:         id,
			Message:     fmt.Sprintf("同签名教训已入库（promoted candidate #%d），勿重复提交；如需补充请走 bump", id),
			Tags:        tags,
			DroppedTags: dropped,
			Warning:     warning,
		}, nil
	}
	existing, ok, err := st.GetPendingCandidateBySignature(sig)
	if err != nil {
		return LessonSubmitResult{}, err
	}
	if ok && existing.Status == store.CandStatusCandidate {
		return LessonSubmitResult{
			Duplicate:   "pending",
			CandidateID: existing.ID,
			Message:     fmt.Sprintf("同签名教训已在待审队列（candidate #%d），勿重复入队", existing.ID),
			Tags:        tags,
			DroppedTags: dropped,
			Warning:     warning,
		}, nil
	}
	// 材料持久化（打回修正）：提交方已写好的 summary/root_cause/fix 完整
	// 存入 draft 三字段（Summary 不经 representative 的 300 rune 截断），
	// /kb 详情随 candDetail 下发、前端预填 promote 表单人审复用——提交完
	// 即消失的会话上下文就此落库。原文存 JSON 不转义（竖线转义是 promote
	// 拼行时的事，PromoteCandidate 统一 EscapePipes）。
	draft, err := json.Marshal(store.CandidateDraft{
		Representative: truncateRunes(summary, representMaxRunes),
		Sessions:       []string{source},
		Count:          1,
		FirstSeen:      dateNorm,
		LastSeen:       dateNorm,
		SuggestedShard: shard,
		WindowCounts:   map[string]int{dateNorm: 1},
		Summary:        summary,
		RootCause:      rootCause,
		Fix:            fix,
		Tags:           tags,
	})
	if err != nil {
		return LessonSubmitResult{}, fmt.Errorf("序列化 draft: %w", err)
	}
	id, err := st.InsertCandidate(store.Candidate{
		SourceSession: source, Signature: sig, Draft: string(draft),
		Created: now.Format(time.RFC3339), Kind: store.KindLesson,
		Note: "lessons_submit 入队（来源 " + source + "）",
	})
	if err != nil {
		return LessonSubmitResult{}, err
	}
	res := LessonSubmitResult{CandidateID: id, Tags: tags, DroppedTags: dropped, Warning: warning}
	if !hasTag(tags, store.TagWontfix) {
		return res, nil
	}
	pr, perr := st.PromoteCandidate(store.PromoteInput{
		ID: id, Shard: shard, Summary: summary, RootCause: rootCause, Fix: fix,
		Date: dateNorm, Tags: strings.Join(tags, ","),
		Note: "wontfix 直入库（来源 " + source + "）", Now: now,
	})
	if perr != nil {
		// 候选已入队：不返回 error（调用方重试会撞 pending duplicate），
		// 以 Warning 如实透出半成功状态，人工可补 promote。
		failWarn := fmt.Sprintf("直入库失败(%v)，已留待审队列，可人工 promote", perr)
		if res.Warning != "" {
			res.Warning += "；" + failWarn
		} else {
			res.Warning = failWarn
		}
		return res, nil
	}
	res.Promoted = true
	res.EntryID = pr.EntryID
	res.EntryRef = pr.Shard + "#" + pr.Ref
	return res, nil
}

// annotatePlatform 平台标注自动补：tags 恰含 windows/macos 之一且 summary
// 缺该平台前缀（「仅 Windows」「[仅Windows]」两存量形态，大小写不敏感）
// 时补「仅 Windows: 」/「仅 macOS: 」（与库内存量条目主形态对齐）；两者
// 都在=跨平台不补，都不在=无平台语义不补。
func annotatePlatform(summary string, tags []string) string {
	hasWin, hasMac := false, false
	for _, t := range tags {
		switch strings.ToLower(t) {
		case "windows":
			hasWin = true
		case "macos":
			hasMac = true
		}
	}
	if hasWin == hasMac {
		return summary
	}
	plat, mark := "", ""
	if hasWin {
		plat, mark = "仅 Windows", "仅 windows"
	} else {
		plat, mark = "仅 macOS", "仅 macos"
	}
	low := strings.ToLower(summary)
	if strings.HasPrefix(low, mark) || strings.HasPrefix(low, "["+strings.ReplaceAll(mark, " ", "")+"]") {
		return summary
	}
	return plat + ": " + summary
}
