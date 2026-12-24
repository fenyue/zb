package inject

// 需求-用例追踪状态注入段（2026-12-24，task/2026-12-24-追踪自动化触发.md）：
// SessionStart 追加待处理用户点/需求覆盖率/用例通过失败/回归门状态，模型与
// 用户不敲命令即可看到当前状态。fail-open：库缺失/坏库/查询失败/panic →
// ""（绝不新建库）。

import (
	"fmt"
	"os"
	"strings"

	"zb/internal/ledger"
)

// TraceStatusTail 追踪状态注入段（空=不注入）。
func TraceStatusTail(dataDir, dir string) (out string) {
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
		return ""
	}
	st, err := ledger.ReadTraceStatusAt(dbPath)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# 需求-用例追踪状态（自动注入；查看用 zb trace list/status）\n")
	fmt.Fprintf(&b, "- 待处理用户点: %d 条", st.OpenIntakes)
	if st.OpenIntakes > 0 {
		b.WriteString("（zb trace add-req --from-intake N / zb trace intake dismiss N）")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "- 需求 %d（覆盖 %d）；用例 %d（通过 %d / 失败 %d）\n", st.Reqs, st.Covered, st.Tests, st.Pass, st.Fail)
	gate := "未运行"
	switch st.GateStatus {
	case "pass":
		gate = "通过 @" + shortCommit(st.GateCommit)
	case "fail":
		gate = "未通过"
	}
	fmt.Fprintf(&b, "- 回归门: %s\n", gate)
	return b.String()
}

func shortCommit(s string) string {
	if s == "" {
		return "-"
	}
	if len(s) > 7 {
		return s[:7]
	}
	return s
}
