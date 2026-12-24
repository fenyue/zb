package httpapi

// 台账 Web 只读端点 + /projects 页路由数据面（2026-11-16 REQ-001，裁决 11）：
//   - GET /api/ledger/projects           项目列表（扫目录惰性 ro 短开，
//                                        fail-soft 单库 error 占位+孤儿标记）
//   - GET /api/ledger/projects/{id}      单项目 meta+reqs+bugs+events≤50 倒序
//   - GET /api/ledger/projects/{id}/events?limit=&item=   事件流
//   - GET /api/ledger/projects/{id}/checkpoint            最新续接点（M4）
//   - GET /api/ledger/pending            跨项目未决（P0→P3 再 updated_at）
//   - GET /projects                      页面（projects.html，token 注入）
// 全只读零写端点（写走 zb ledger CLI 单入口，三路同判）。

import (
	"net/http"
	"path/filepath"
	"strconv"

	"zb/internal/ledger"
)

// ledgerProjectJSON /api/ledger/projects 行（契约=mock.js 对齐面）。
type ledgerProjectJSON struct {
	ID           string `json:"id"`
	Root         string `json:"root"`
	Orphan       bool   `json:"orphan"`
	ReqsOpen     int    `json:"reqs_open"`
	BugsOpen     int    `json:"bugs_open"`
	ReqsTotal    int    `json:"reqs_total"`
	BugsTotal    int    `json:"bugs_total"`
	TestsTotal   int    `json:"tests_total"`
	TestsFail    int    `json:"tests_fail"`
	IntakesOpen  int    `json:"intakes_open"`
	GateStatus   string `json:"gate_status"`
	LastActivity string `json:"last_activity"`
	Error        string `json:"error,omitempty"`
}

// ledgerDir 台账库目录（dataDir 缺省=serve 未接 store，端点 503）。
func (a *API) ledgerDir() string {
	if a.dataDir == "" {
		return ""
	}
	return ledger.Dir(a.dataDir)
}

// handleLedgerProjects GET /api/ledger/projects。
func (a *API) handleLedgerProjects(w http.ResponseWriter, r *http.Request) {
	if a.ledgerDir() == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据目录未配置"})
		return
	}
	sums, err := ledger.ScanProjects(a.dataDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]ledgerProjectJSON, 0, len(sums))
	for _, s := range sums {
		out = append(out, ledgerProjectJSON{
			ID: s.ID, Root: s.Root, Orphan: s.Orphan,
			ReqsOpen: s.ReqOpen, BugsOpen: s.BugOpen,
			ReqsTotal: s.ReqTotal, BugsTotal: s.BugTotal,
			TestsTotal: s.TestTotal, TestsFail: s.TestFail,
			IntakesOpen: s.IntakeOpen, GateStatus: s.GateStatus,
			LastActivity: s.LastAct, Error: s.ErrText,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": out})
}

// handleLedgerProject GET /api/ledger/projects/{id}：meta+reqs+bugs+events≤50。
// 库缺失 404；库坏 fail-soft 200+error 占位（页面渲染错误态而非白屏）。
func (a *API) handleLedgerProject(w http.ResponseWriter, r *http.Request) {
	dbPath := a.ledgerDBPath(w, r)
	if dbPath == "" {
		return
	}
	snap, err := ledger.ReadSnapshot(dbPath, 50)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "error": err.Error()})
		return
	}
	resp := map[string]any{
		"id":              r.PathValue("id"),
		"root":            snap.Root,
		"created_at":      snap.CreatedAt,
		"schema_version":  snap.SchemaVer,
		"migrated_at":     snap.MigratedAt,
		"last_backup_sha": snap.LastBackup,
		"reqs":            snap.Reqs,
		"bugs":            snap.Bugs,
		"events":          snap.Events,
		"tests":           []ledger.TestCase{},
		"intakes":         []ledger.TraceIntake{},
		"snapshots":       []ledger.TraceWebSnapshot{},
		"gate":            nil,
	}
	// 追踪数据（schema v4/v5）；读失败 fail-soft：主表照出，错误透给页面
	if td, terr := ledger.ReadTraceData(dbPath); terr == nil {
		resp["tests"] = td.Tests
		resp["intakes"] = td.Intakes
		resp["snapshots"] = td.Snapshots
		resp["gate"] = td.Gate
	} else {
		resp["trace_error"] = terr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleLedgerEvents GET /api/ledger/projects/{id}/events?limit=&item=。
func (a *API) handleLedgerEvents(w http.ResponseWriter, r *http.Request) {
	dbPath := a.ledgerDBPath(w, r)
	if dbPath == "" {
		return
	}
	limit := 100 // 缺省上限（防一次拖全事件流）
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit 须为 1~1000 整数"})
			return
		}
		limit = n
	}
	evs, err := ledger.ReadEvents(dbPath, limit, r.URL.Query().Get("item"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error(), "events": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evs})
}

// checkpointJSON /api/ledger/projects/{id}/checkpoint 数据面（契约=mock.js
// 对齐面）：parsed=true 表示 payload v==1 已结构化解析；false=未知版本/坏
// payload 降级，结构字段零值、raw 保留原文（不炸不丢，M1 读端语义）。
type checkpointJSON struct {
	Seq       int64  `json:"seq"`
	Ts        string `json:"ts"`
	SessionID string `json:"session_id"`
	Kind      string `json:"kind,omitempty"`
	Narrative string `json:"narrative,omitempty"`
	PlanPath  string `json:"plan_path,omitempty"`
	GitHead   string `json:"git_head,omitempty"`
	Dirty     int    `json:"dirty"`
	Parsed    bool   `json:"parsed"`
	Raw       string `json:"raw"`
}

// handleLedgerCheckpoint GET /api/ledger/projects/{id}/checkpoint：最新续接
// 点。无 checkpoint → 200 {"checkpoint":null}（不报错，页面渲染「从未」）；
// 坏库 fail-open → 200 {"checkpoint":null,"error":...}（对齐详情端点
// fail-soft 语义，页面出错误态而非白屏）。
func (a *API) handleLedgerCheckpoint(w http.ResponseWriter, r *http.Request) {
	dbPath := a.ledgerDBPath(w, r)
	if dbPath == "" {
		return
	}
	row, err := ledger.ReadLatestCheckpoint(dbPath)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"checkpoint": nil, "error": err.Error()})
		return
	}
	if row == nil {
		writeJSON(w, http.StatusOK, map[string]any{"checkpoint": nil})
		return
	}
	cj := checkpointJSON{Seq: row.Seq, Ts: row.Ts, SessionID: row.SessionID, Raw: row.Raw, Parsed: row.Parsed != nil}
	if row.Parsed != nil {
		cj.Kind = row.Parsed.Kind
		cj.Narrative = row.Parsed.Narrative
		cj.PlanPath = row.Parsed.PlanPath
		cj.GitHead = row.Parsed.GitHead
		cj.Dirty = row.Parsed.Dirty
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkpoint": cj})
}

// handleLedgerPending GET /api/ledger/pending：跨项目未决聚合。
func (a *API) handleLedgerPending(w http.ResponseWriter, r *http.Request) {
	if a.ledgerDir() == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据目录未配置"})
		return
	}
	items, err := ledger.ReadPending(a.dataDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pending": items})
}

// ledgerDBPath 校验 {id} 形态并解析库路径；非法/缺失直接写响应并返回 ""。
func (a *API) ledgerDBPath(w http.ResponseWriter, r *http.Request) string {
	if a.ledgerDir() == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "数据目录未配置"})
		return ""
	}
	id := r.PathValue("id")
	if !ledger.ValidID(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "project-id 非法（12 hex）"})
		return ""
	}
	dbPath := filepath.Join(a.ledgerDir(), id+".db")
	if !ledger.DBExists(dbPath) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "台账库不存在: " + id})
		return ""
	}
	return dbPath
}
