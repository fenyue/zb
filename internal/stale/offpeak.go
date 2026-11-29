// offpeak.go —— 闲时票只读查询（guard 写入三档与 statusbar「闲时」段共用
// 判据）。原闲时提醒档（kickoff/心跳/final 注入+offpeak-state 去重）
// 2026-11-27 用户拍板整删：闲时与普通会话同提示不再区分，zb 不再注入任何
// 水位/时间/新开会话类提醒（上下文上限由 provider_config 安装侧承担），
// 注入面仅剩 drift.go B3 同错漂移（对所有会话生效）。本文件只读查询保留：
// guard 档 1（闲时会话项目外写=直接 deny）与 statusbar 琥珀段依赖此判据；
// 2026-11-28 起 steer 闲时插话拦截另用 OffPeakRunningTaskPrompt（下），判据
// 仍是同一张票，不改本函数契约。

package stale

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	// offPeakRunning tasks-index 中「执行中」的 status 值（历史值
	// completed/failed，2026-10-17 真库核验）。
	offPeakRunning = "running"
	// offPeakBusyTimeout 只读短等待：ZCode 客户端可能并发写 tasks-index，
	// 查询在 guard/状态条路径上，宁弃判定不长等。
	offPeakBusyTimeout = 200 * time.Millisecond
)

// OffPeakSessionRunning 只读查询（2026-11-24 围栏写入三档）：本会话是否挂着
// running 闲时票。无写副作用；库缺失 → (false, nil)；无行（普通会话）→
// (false, nil)；表缺/锁忙/坏库/其他查询错 → (false, err)——guard 侧消费时
// 任何 error 一律按 false（fail-open 走正常 ask；闲时 ask 无人应答 30s 超时
// 同样 deny，安全收敛）。
func OffPeakSessionRunning(home, sessionID string) (bool, error) {
	return offPeakRunningTicket(filepath.Join(home, ".zcode", "v2", "tasks-index.sqlite"), sessionID)
}

// offPeakRunningTicket OffPeakSessionRunning 的路径注入形态（测试隔离）。
// 名带 Ticket 避让同名常量 offPeakRunning。
func offPeakRunningTicket(dbPath, sessionID string) (bool, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil // 库缺失=普通环境常态，非错误
		}
		return false, err
	}
	db, err := offPeakOpenDB(dbPath)
	if err != nil {
		return false, err
	}
	defer db.Close()
	status, _, err := offPeakSessionState(db, sessionID)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil // 无行=普通会话
		}
		return false, err // 表缺/锁忙/坏库：上抛，消费方按 false
	}
	return status == offPeakRunning, nil
}

// OffPeakRunningTaskPrompt 只读查询：本会话最新一行的票状态与任务原文
// （steer 闲时插话拦截的豁免判据 d——本次输入与任务 prompt 匹配即任务派发，
// 放行；一次查询同时拿到 running，省掉再查一遍）。无写副作用；库缺失/无行 →
// ("", false, nil)；表缺/锁忙/坏库/其他查询错 → ("", false, err)，消费方按
// false 处理（fail-open）。
func OffPeakRunningTaskPrompt(home, sessionID string) (prompt string, running bool, err error) {
	return offPeakRunningTicketPrompt(filepath.Join(home, ".zcode", "v2", "tasks-index.sqlite"), sessionID)
}

// offPeakRunningTicketPrompt OffPeakRunningTaskPrompt 的路径注入形态（测试隔离）。
func offPeakRunningTicketPrompt(dbPath, sessionID string) (string, bool, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return "", false, nil // 库缺失=普通环境常态，非错误
		}
		return "", false, err
	}
	db, err := offPeakOpenDB(dbPath)
	if err != nil {
		return "", false, err
	}
	defer db.Close()
	var status, prompt string
	err = db.QueryRow(
		`SELECT status, COALESCE(prompt,'') FROM off_peak_tasks WHERE session_id=? ORDER BY updated_at DESC LIMIT 1`,
		sessionID).Scan(&status, &prompt)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", false, nil // 无行=普通会话
		}
		return "", false, err // 表缺/锁忙/坏库：上抛，消费方按 false
	}
	return prompt, status == offPeakRunning, nil
}

// offPeakOpenDB 只读开库（modernc sqlite ro 模式+短 busy timeout——ZCode
// 客户端可能并发写 tasks-index，宁弃判定不长等）。
func offPeakOpenDB(dbPath string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)",
		dbPath, offPeakBusyTimeout.Milliseconds()))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// offPeakSessionState 查询本会话最新一行票（status+started_at，updated_at
// 倒序取首）；无行返回 sql.ErrNoRows 由调用方裁决。
func offPeakSessionState(db *sql.DB, sessionID string) (string, sql.NullInt64, error) {
	var status string
	var startedAt sql.NullInt64
	err := db.QueryRow(
		`SELECT status, started_at FROM off_peak_tasks WHERE session_id=? ORDER BY updated_at DESC LIMIT 1`,
		sessionID).Scan(&status, &startedAt)
	return status, startedAt, err
}
