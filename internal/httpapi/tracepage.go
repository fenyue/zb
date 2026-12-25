package httpapi

// 进度台账新只读端点（2026-12-25 REQ-019）：
//   - GET /api/ledger/projects/{id}/trace                    功能点×测试轮次整页
//   - GET /api/ledger/projects/{id}/trace/reqs/{REQ}         单功能点详情（变化记录/关联提交/轮次）
//   - GET /api/ledger/projects/{id}/trace/timeline           项目时间线（kinds 过滤 + before_ts/before_seq 游标分页）
// 读接口本身不改台账内容；唯一的副作用是整页与时间线首页会懒触发「按 git
// 历史补记缺失的提交事件」（幂等、fail-open，10 秒内同一项目只检查一次）。
// 库不存在走 404（与旧接口 ledgerDBPath 一致）；库存在但损坏/缺表/
// 旧版本一律 200 + 非空 error（顶层键齐全的空值占位），不返回 500（致命项 3：
// 页面渲染错误条而非白屏）。

import (
	"net/http"
	"strconv"
	"strings"

	"zb/internal/ledger"
)

// handleLedgerTracePage GET /api/ledger/projects/{id}/trace。
func (a *API) handleLedgerTracePage(w http.ResponseWriter, r *http.Request) {
	dbPath := a.ledgerDBPath(w, r)
	if dbPath == "" {
		return
	}
	id := r.PathValue("id")
	// 懒触发提交事件补记（10 秒内同一项目只检查一次 HEAD）：长驻的 serve 不能
	// 只靠启动时补一次，否则期间的子代理/合并提交要等重启才进时间线。
	ledger.BackfillCommitEventsIfStale(a.dataDir, dbPath)
	page, err := ledger.ReadTracePage(dbPath)
	if err != nil {
		writeJSON(w, http.StatusOK, ledger.EmptyTracePage(id, err.Error()))
		return
	}
	page.ID = id
	writeJSON(w, http.StatusOK, page)
}

// handleLedgerTraceReq GET /api/ledger/projects/{id}/trace/reqs/{req}。
func (a *API) handleLedgerTraceReq(w http.ResponseWriter, r *http.Request) {
	dbPath := a.ledgerDBPath(w, r)
	if dbPath == "" {
		return
	}
	detail, err := ledger.ReadTraceReqDetail(dbPath, r.PathValue("req"))
	if err != nil {
		writeJSON(w, http.StatusOK, ledger.EmptyTraceReqDetail(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// handleLedgerTraceTimeline GET /api/ledger/projects/{id}/trace/timeline
// ?kinds=commit,status&limit=100&before_ts=<RFC3339Nano>&before_seq=123。
// before_ts 与 before_seq 一起构成 (ts, seq) 游标；只给 before_seq 保持旧语义
// （seq < before_seq）；非法 before_ts 忽略（回落旧语义或首页）。
func (a *API) handleLedgerTraceTimeline(w http.ResponseWriter, r *http.Request) {
	dbPath := a.ledgerDBPath(w, r)
	if dbPath == "" {
		return
	}
	q := r.URL.Query()
	limit := 0 // 0=缺省（读层归一 100）
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	var beforeSeq int64
	if v := strings.TrimSpace(q.Get("before_seq")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			beforeSeq = n
		}
	}
	beforeTs := strings.TrimSpace(q.Get("before_ts"))
	if beforeTs == "" && beforeSeq == 0 {
		ledger.BackfillCommitEventsIfStale(a.dataDir, dbPath) // 只在首页检查，翻页不起 git
	}
	page, err := ledger.ReadTraceTimeline(dbPath, q.Get("kinds"), limit, beforeSeq, beforeTs)
	if err != nil {
		writeJSON(w, http.StatusOK, ledger.EmptyTraceTimelinePage(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, page)
}
