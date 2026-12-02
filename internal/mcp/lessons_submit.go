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

// descLessonsSubmit 工具描述（契约原文；2026-12-02 中文化：准入要点保留、
// 加「写入 vs 查询」判别式——candidate 积压治理的模型侧约束不能丢，只压缩表述）。
const descLessonsSubmit = "提交新教训入待审队列(candidate,人工终审后入库)。这是写入操作,不是查询;不需要先 lessons_query 查重,服务端会自动判重并返回已有 ref/candidate_id。summary/root_cause/fix 必填单行,tags 受控 slug。典型请求:『把这条教训提交到待审队列』。"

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
// 校验/存储失败 {ok:false,error}。存在被丢弃的词表外标签时附加 dropped_tags 与
// warning；无未知标签时不新增任何字段，输出与旧形态逐字节一致。
func (s *Server) handleLessonsSubmit(args lessonsSubmitArgs) string {
	res, err := analyze.SubmitLesson(s.store, analyze.LessonSubmitInput{
		Shard: args.Shard, Date: args.Date, Summary: args.Summary,
		RootCause: args.RootCause, Fix: args.Fix, Tags: args.Tags, Source: "mcp",
		DropUnknownTags: true,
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
		if len(res.DroppedTags) > 0 {
			out["dropped_tags"] = res.DroppedTags
			out["warning"] = res.Warning
		}
		return submitJSON(out)
	}
	out := map[string]any{"ok": true, "candidate_id": res.CandidateID}
	if len(res.DroppedTags) > 0 {
		out["dropped_tags"] = res.DroppedTags
		out["warning"] = res.Warning
	}
	return submitJSON(out)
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
