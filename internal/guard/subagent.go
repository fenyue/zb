package guard

import (
	"database/sql"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// IsSubagentFunc 子会话判定的注入点（测试替换；生产=默认 ZCode db 查询）。
var IsSubagentFunc = defaultIsSubagent

// IsSubagent 判定 hook 所属会话是否为子会话（session.parent_id 非空=
// CreateSession 宿主通道子代理或 CLI 无头会话）。通道差异化策略的判定面
// （2026-11-15 用户拍板：宿主子会话项目外直接拒绝、手动主会话项目外 ask
// 手动主会话项目外 ask 弹窗，引擎补丁默认 1 分钟超时自动拒绝并继续）。一切
// 失败（空 id/db 缺失/查询错误/行不存在）=false 按主会话处理——fail-open
// 温和面：误判主会话最坏多一次 ask 弹窗等待，
// 不误伤工作流。每次工具调用只读单主键查询（~ms 级，WAL 并发读安全，
// 与 steer/stale 同库同模式）。
func IsSubagent(sessionID string) bool {
	if IsSubagentFunc == nil {
		return defaultIsSubagent(sessionID)
	}
	return IsSubagentFunc(sessionID)
}

func defaultIsSubagent(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	dbPath := filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		return false
	}
	defer db.Close()
	var parent sql.NullString
	if err := db.QueryRow("SELECT parent_id FROM session WHERE id=?", sessionID).Scan(&parent); err != nil {
		return false
	}
	return parent.Valid && parent.String != ""
}
