// knowledge_submit.go 是知识入库双模式 HTTP 端点（POST，均经 withWriteToken）：
// submit=提交（approve 缺省进候选 / auto 直入），approve=人审采纳入库。
// 校验器与写通道全部下沉 store（knowledge_channel.go），本层只做请求体
// 解码、mode 分发与哨兵错误→状态码映射（复用 promoteErrStatus——两通道
// 哨兵集相同：NotFound 404 / NotCandidateState+Conflict 409 / Input 400）。
package httpapi

import (
	"net/http"
	"time"

	"zb/internal/store"
)

// submitKnowledgeReq 是 POST /api/knowledge/submit 请求体（mode 缺省
// approve=提交待审；auto=直接入库——显式选择，不绕过校验器）。
type submitKnowledgeReq struct {
	Title   string `json:"title"`
	Shard   string `json:"shard"`
	Aliases string `json:"aliases"`
	Summary string `json:"summary"`
	Body    string `json:"body"`
	Mode    string `json:"mode"`
}

// handleKnowledgeSubmit 是知识提交双模式入口：
//   - approve（缺省）：校验器→InsertKnowledgeCandidate 挂起候选，
//     响应 {ok, op:"pending", candidate_id}；
//   - auto：校验器→AddKnowledgeDirect 直入（ref=kb-<n> 自动取号，冲突
//     ErrConflict→409），响应 {ok, op:"added", entry_id, ref}。
func (a *API) handleKnowledgeSubmit(w http.ResponseWriter, r *http.Request) {
	var req submitKnowledgeReq
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = "approve"
	}
	if mode != "approve" && mode != "auto" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mode 须为 approve（提交待审）或 auto（直接入库）"})
		return
	}
	in := store.KnowledgeInput{Title: req.Title, Shard: req.Shard,
		Aliases: req.Aliases, Summary: req.Summary, Body: req.Body}
	if mode == "auto" {
		ref, entryID, err := a.store.AddKnowledgeDirect(in)
		if err != nil {
			writeJSON(w, promoteErrStatus(err), map[string]string{"error": err.Error()})
			return
		}
		// op 字面量 "added"（计划契约：{ok, op:"pending"|"added"}），区别于
		// changelog 事件 OpAdd——两者语义域不同（本字段=本次请求的落点模式）。
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "op": "added", "entry_id": entryID, "ref": ref})
		return
	}
	id, err := a.store.InsertKnowledgeCandidate(in, time.Now().Format(time.RFC3339))
	if err != nil {
		writeJSON(w, promoteErrStatus(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "op": "pending", "candidate_id": id})
}

// approveKnowledgeReq 是 POST /api/knowledge/approve 请求体：id 必填，
// 其余五字段可编辑覆盖（缺省/空串=回落候选 draft 原值），采纳前统一过
// 共用校验器（人审编辑不豁免详细度门槛）。
type approveKnowledgeReq struct {
	ID      int64  `json:"id"`
	Title   string `json:"title"`
	Shard   string `json:"shard"`
	Aliases string `json:"aliases"`
	Summary string `json:"summary"`
	Body    string `json:"body"`
}

// handleKnowledgeApprove 是知识候选人审采纳：入库（ref=kb-<n>）+候选状态
// 翻转（promoted）单事务原子完成；重复采纳/非 candidate 态 409（幂等守卫），
// lesson 候选误入本端点 400（须走 /api/candidates/{id}/promote）。
func (a *API) handleKnowledgeApprove(w http.ResponseWriter, r *http.Request) {
	var req approveKnowledgeReq
	if err := decodeJSONBody(w, r, &req); err != nil {
		return
	}
	if req.ID < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id 须为正整数"})
		return
	}
	res, err := a.store.ApproveKnowledgeCandidate(store.KnowledgeApproveInput{
		ID: req.ID, Title: req.Title, Shard: req.Shard, Aliases: req.Aliases,
		Summary: req.Summary, Body: req.Body, Now: time.Now(),
	})
	if err != nil {
		writeJSON(w, promoteErrStatus(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "op": "added", "id": req.ID, "status": store.CandStatusPromoted,
		"entry": map[string]any{
			"entry_id": res.EntryID, "shard": res.Shard, "ref": res.Ref, "title": res.Title,
		},
	})
}
