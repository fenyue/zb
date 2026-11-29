// lessons_submit.go 实现 MCP 工具 lessons_submit：教训提交落 candidate
// 待审（不入库），/kb 人工终审走既有 promote 通道。共享逻辑在
// analyze.SubmitLesson（CLI add --pending 同源），本文件只做参数解码与
// 三态结果 JSON 组装。
package mcp

import (
	"encoding/json"
	"time"

	"zb/internal/analyze"
)

// descLessonsSubmit 工具描述（契约原文；对齐既有工具风格精炼，避免注入税）。
// 2026-11-03 加准入四问：candidate 积压 84 条人审 41% 被拒（域内叙事/同族
// 重复/单次事件），在提交侧前置门槛比事后人审便宜——描述即模型侧唯一约束面。
const descLessonsSubmit = "提交错误教训入待审队列(candidate，/kb 人审终审后入库，不直接写库)。准入四问全过才提交：①平台/API/工具行为事实或跨会话可复用模式（单次调试叙事/域内调参结论不算）②lessons_query 查过无同族（同根因即同族，表象不同也算重复）③root_cause=机理非表象复述④fix=可执行动作非「注意/小心」。shard/summary/root_cause/fix 必填；tags 含 windows/macos 自动补「仅 Windows/仅 macOS」前缀。同签名已入库或在待审则拒(对历史错误聚类教训为尽力匹配非强去重)"

// lessonsSubmitArgs 是 lessons_submit 的入参（schema 见 toolDefs）。
type lessonsSubmitArgs struct {
	Shard     string   `json:"shard"`
	Summary   string   `json:"summary"`
	RootCause string   `json:"root_cause"`
	Fix       string   `json:"fix"`
	Tags      []string `json:"tags"`
	Date      string   `json:"date"`
}

// handleLessonsSubmit 执行提交并把三态结果序列化为 JSON 文本：
// 成功 {ok:true,candidate_id}；查重命中 {ok:false,duplicate,ref|candidate_id,message}；
// 校验/存储失败 {ok:false,error}。
func (s *Server) handleLessonsSubmit(args lessonsSubmitArgs) string {
	res, err := analyze.SubmitLesson(s.store, analyze.LessonSubmitInput{
		Shard: args.Shard, Date: args.Date, Summary: args.Summary,
		RootCause: args.RootCause, Fix: args.Fix, Tags: args.Tags, Source: "mcp",
	}, time.Now())
	if err != nil {
		return submitJSON(map[string]any{"ok": false, "error": err.Error()})
	}
	if res.Duplicate != "" {
		out := map[string]any{"ok": false, "duplicate": res.Duplicate, "message": res.Message}
		if res.Ref != 0 {
			out["ref"] = res.Ref
		}
		if res.CandidateID != 0 {
			out["candidate_id"] = res.CandidateID
		}
		return submitJSON(out)
	}
	return submitJSON(map[string]any{"ok": true, "candidate_id": res.CandidateID})
}

// submitJSON 序列化三态结果；map[string]any{string/int64} 实际不可失败，
// 兜底串保证调用侧恒得合法 JSON。
func submitJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"ok":false,"error":"序列化失败"}`
	}
	return string(b)
}
