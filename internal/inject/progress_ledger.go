package inject

// 进度台账注入段（2026-11-28 M3，task/2026-11-28-zb进度台账db化.md）：
// SessionStart 追加 db 最近 8 条进度（与 zb progress sync 共用 ledger 渲染
// 出口）。fail-open：db 缺失/坏库/查询失败/panic → ""（调用方零追加，stdout
// 严格单行 JSON 契约不变）——严禁为注入新建 db。

import (
	"os"
	"strings"

	"zb/internal/ledger"
)

// ProgressLedgerTail 进度台账注入段（空=不注入）。
func ProgressLedgerTail(dataDir, dir string) (out string) {
	defer func() {
		if recover() != nil {
			out = ""
		}
	}()
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(dir) == "" {
		return ""
	}
	dbPath := ledger.DBPath(dataDir, dir)
	if _, err := os.Stat(dbPath); err != nil {
		return "" // 库不存在=零副作用（绝不为注入建库）
	}
	entries, err := ledger.ReadProgressAt(dbPath, ledger.ProgressFilter{Limit: ledger.ProgressRenderMax})
	if err != nil {
		return ""
	}
	return ledger.RenderProgressBlock(entries)
}
