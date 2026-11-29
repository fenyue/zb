// draft.go 实现 POST /api/candidates/{id}/draft（v14 F2）：candidate 卡
// 「AI 起草」按钮后端——用 ops 同一份 config/secret 起一次单轮 agent
// （Tools:nil 无工具、MaxTurns:1/BudgetTokens:20000 显式硬顶），让模型
// 依据候选上下文产出 {summary,root_cause,fix} 三字段中文草稿，前端填入
// 入库表单。key 只进内存与 HTTP 头（agent 包契约：错误文本永不回显 key）。
package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"zb/internal/agent"
	"zb/internal/ops"
	"zb/internal/store"
)

// draft 硬顶与超时（单轮小任务，预算刻意远小于 impl 的 500K——起草
// 只需 ~2K 输出，防失控成本）。
const (
	draftTimeout     = 60 * time.Second
	draftMaxTurns    = 1
	draftBudget      = 20000
	draftMaxTokens   = 2000
	draftErrMaxRunes = 300 // 502 回显原文的 rune 截断（展示面控制）
	draftMaxSessions = 3   // prompt 附带会话样本上限
)

// draftSystem 是起草 agent 的 system 提示（输出契约钉死三字段严格 JSON）。
const draftSystem = "你是错误教训库编辑。根据给出的错误候选信息起草一条错误教训。" +
	"只输出一个严格 JSON 对象（三个字段，内容全部中文，不要输出 JSON 以外的任何文字）：" +
	`{"summary":"一句话标题摘要（40 字内）","root_cause":"技术根因一句话",` +
	`"fix":"可执行的正确模式一句话"}`

// draftPrompt 组装候选上下文（id/建议分片/代表错误全文/签名/次数/首末见/
// 会话样本最多 3 条）。
func draftPrompt(id int64, sig string, d store.CandidateDraft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "错误候选 #%d（建议分片: %s）\n", id, d.SuggestedShard)
	fmt.Fprintf(&b, "代表错误（出现最多的原文）：\n%s\n", d.Representative)
	fmt.Fprintf(&b, "签名：%s\n", sig)
	fmt.Fprintf(&b, "出现次数：%d；首见：%s；末见：%s\n", d.Count, d.FirstSeen, d.LastSeen)
	if n := len(d.Sessions); n > 0 {
		sessions := d.Sessions
		if n > draftMaxSessions {
			sessions = sessions[:draftMaxSessions]
		}
		fmt.Fprintf(&b, "会话样本（最多 %d 条）：%s\n", draftMaxSessions, strings.Join(sessions, "、"))
	}
	b.WriteString("请起草该错误的三字段 JSON 教训（中文）。")
	return b.String()
}

// stripJSONFence 剥 ```json/``` 围栏（模型输出常带围栏，解析前容错）：
// 无围栏原样返回；带围栏取首行围栏头与尾围栏之间的内容。
func stripJSONFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:] // 剥整行围栏头（```json / ``` 等语言标注任意）
	} else {
		// 单行围栏（```{"a":1}```）：剥首部围栏标记。
		s = strings.TrimPrefix(s, "```json")
		s = strings.TrimPrefix(s, "```")
	}
	if j := strings.LastIndex(s, "```"); j >= 0 {
		s = s[:j]
	}
	return strings.TrimSpace(s)
}

// draftResult 是 200 响应体（前端直接填入摘要/根因/正确模式三输入框）。
type draftResult struct {
	Summary   string `json:"summary"`
	RootCause string `json:"root_cause"`
	Fix       string `json:"fix"`
}

// handleDraft 是 POST /api/candidates/{id}/draft（withWriteToken 包裹，
// 未带 token 401 由中间件先行拦截）：单轮 agent 起草 lesson 候选草稿。
// 失败语义：无 key 400（指路 /review 齿轮浮窗，可操作中文提示）；模型/
// 网络/解析失败 502（带截断原文，可归因）；非 candidate 状态 409。
func (a *API) handleDraft(w http.ResponseWriter, r *http.Request) {
	svc := a.requireOps(w)
	if svc == nil {
		return
	}
	id, c, ok := a.candidateByID(w, r)
	if !ok {
		return
	}
	if c.Status != store.CandStatusCandidate {
		writeJSON(w, http.StatusConflict, map[string]string{"error": fmt.Sprintf(
			"candidate %d 状态=%q，仅待审核候选可起草", id, c.Status)})
		return
	}
	d, err := parseDraft(c.Draft)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if d.Kind == store.KindKnowledge {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "knowledge 候选已含入库材料，不适用 AI 起草"})
		return
	}
	cfg, err := ops.LoadConfig(svc.dirs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	sec, err := ops.LoadSecret(svc.dirs)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if sec.APIKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未配置 API 密钥：请到 /review 页右上角齿轮浮窗配置 API 密钥后重试"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), draftTimeout)
	defer cancel()
	res, err := agent.Run(ctx, agent.NewClient(cfg.BaseURL, sec.APIKey, cfg.Model), agent.RunRequest{
		System:    draftSystem,
		Prompt:    draftPrompt(id, c.Signature, d),
		Tools:     nil, // 单轮无工具形态（v14 探针实证：请求 wire 无 tools 字段）
		Limits:    agent.Limits{MaxTurns: draftMaxTurns, BudgetTokens: draftBudget},
		MaxTokens: draftMaxTokens,
	})
	if err != nil {
		// agent 包错误文本只含 URL/HTTP 状态/响应片段，不含 key（致命项 3）。
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "AI 起草失败: " + err.Error()})
		return
	}
	if res.FinalText == "" {
		reason := res.TruncateReason
		if reason == "" {
			reason = "空响应"
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "AI 起草无输出（" + reason + "）"})
		return
	}
	var out draftResult
	if err := json.Unmarshal([]byte(stripJSONFence(res.FinalText)), &out); err != nil ||
		strings.TrimSpace(out.Summary) == "" || strings.TrimSpace(out.RootCause) == "" ||
		strings.TrimSpace(out.Fix) == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "AI 起草输出不可解析（须三字段非空 JSON）: " + truncateRunes(res.FinalText, draftErrMaxRunes)})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// truncateRunes 按 rune 截断（中文安全）。
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
