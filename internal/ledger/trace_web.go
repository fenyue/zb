package ledger

// 追踪数据只读数据面（/api/ledger/projects/{id} 扩展面，2026-12-24 REQ-016）：
// 用例表 / 待处理用户点 / 提交快照 / 回归门状态。只读短开，旧库（schema<4）
// 缺表时按空返回不报错，页面照常渲染。

import (
	"database/sql"
	"encoding/json"
)

// TraceWebSnapshot 提交快照展示行（state_json 只取计数，不把整份状态推给页面）。
type TraceWebSnapshot struct {
	CommitSHA string      `json:"commit_sha"`
	Ts        string      `json:"ts"`
	Counts    TraceCounts `json:"counts"`
}

// TraceWebData 追踪数据只读聚合（/api/ledger/projects/{id} 响应扩展）。
type TraceWebData struct {
	Tests     []TestCase         `json:"tests"`
	Intakes   []TraceIntake      `json:"intakes"`
	Snapshots []TraceWebSnapshot `json:"snapshots"`
	Gate      *TraceGateState    `json:"gate"`
}

func tableExists(db *sql.DB, name string) bool {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// ReadTraceData 读单项目追踪数据（用例全部、用户点最新 60、快照最新 30、
// 回归门状态）。ro 短开；调用方对错误 fail-soft。
func ReadTraceData(dbPath string) (*TraceWebData, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	out := &TraceWebData{Tests: []TestCase{}, Intakes: []TraceIntake{}, Snapshots: []TraceWebSnapshot{}}
	if tableExists(db, "testcases") {
		rows, err := db.Query(`SELECT id,req_id,title,kind,cmd,expect,status,last_run,last_commit,created_at,updated_at FROM testcases ORDER BY id`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t TestCase
			if err := rows.Scan(&t.ID, &t.ReqID, &t.Title, &t.Kind, &t.Cmd, &t.Expect, &t.Status, &t.LastRun, &t.LastCommit, &t.CreatedAt, &t.UpdatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			out.Tests = append(out.Tests, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	if tableExists(db, "trace_intakes") {
		rows, err := db.Query(`SELECT id,ts,session_id,prompt,status,req_id,reminded,updated_at FROM trace_intakes ORDER BY id DESC LIMIT 60`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			it, err := scanIntake(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out.Intakes = append(out.Intakes, *it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	if tableExists(db, "snapshots") {
		rows, err := db.Query(`SELECT commit_sha,ts,state_json FROM snapshots ORDER BY seq DESC LIMIT 30`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sn TraceWebSnapshot
			var state string
			if err := rows.Scan(&sn.CommitSHA, &sn.Ts, &state); err != nil {
				rows.Close()
				return nil, err
			}
			var st TraceState
			if json.Unmarshal([]byte(state), &st) == nil {
				sn.Counts = st.Counts
			}
			out.Snapshots = append(out.Snapshots, sn)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	var gateRaw string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key='trace_gate'`).Scan(&gateRaw); err == nil && gateRaw != "" {
		var g TraceGateState
		if json.Unmarshal([]byte(gateRaw), &g) == nil {
			out.Gate = &g
		}
	}
	return out, nil
}
