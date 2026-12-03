// lessons_submit.go 实现 MCP 工具 lessons_submit：普通标签提交落 candidate
// 待审（/kb 人工终审）；tags 含 wontfix 时共享层直入库（已知问题库自助闭环，
// 2026-12-03）。共享逻辑在 analyze.SubmitLesson（CLI add --pending 同源），
// 本文件只做参数解码与三态结果 JSON 组装。
package mcp

import (
	"encoding/json"
	"time"

	"zb/internal/analyze"
)

// descLessonsSubmit 工具描述（契约原文；2026-12-03 改 wontfix 直入库：
// 面向 AI 决策，写明已知不处理问题免人工终审）。
const descLessonsSubmit = "提交教训入库。tags 含 wontfix=已知不处理(上游bug/偶发/不修)问题: 直接入库,工具失败时自动注入处置,免人工终审;其余标签入待审队列。服务端自动判重,无需先查。summary/root_cause/fix 必填单行。典型请求:『把这条教训记下来』『这个错确认不修,记为已知问题』。"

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
// 成功 {ok:true,candidate_id}（wontfix 直入库时附 promoted/entry_ref）；
// 查重命中 {ok:false,duplicate,ref|candidate_id,message}；
// 校验/存储失败 {ok:false,error}。存在被丢弃的词表外标签或直入库失败时附加
// dropped_tags 与 warning；普通成功路径不新增任何字段，输出与旧形态逐字节一致。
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
	if res.Promoted {
		out["promoted"] = true
		out["entry_ref"] = res.EntryRef
	}
	if res.Warning != "" {
		out["warning"] = res.Warning
	}
	if len(res.DroppedTags) > 0 {
		out["dropped_tags"] = res.DroppedTags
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
