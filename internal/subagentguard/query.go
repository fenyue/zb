// query.go：子代理未决后台 Bash 守卫的只读查询与 Run 入口（2026-12-22）。
//
// 只读铁律：tasks-index 与 ZCode 两个库均 mode=ro + 短 busy_timeout（≤800ms）；
// 不写库、不建表、不删文件。任何错误/缺表/坏 part JSON/超时/panic 一律
// fail-open 返回 (false, "")——Stop hook 不可卡死会话；整轮查询同时受调用方
// context deadline 与包内默认 1s 单一时限约束。解析/判定/文案在 guard.go。
package subagentguard

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // driver 注册（deliveryguard/steer/store 同款 blank import）
)

const (
	// DefaultTimeout 单次 Run/RunContext 的包内总时限上限（≤1s；Stop 链
	// 调用方还会再按剩余预算 bud.left() 收紧）。
	DefaultTimeout = time.Second
	// guardBusyTimeoutMs 只读短等待（≤800ms；Stop 预算硬封顶要求）。
	guardBusyTimeoutMs = 500
	// maxPartBytes 单条 part.data 解析字节上限（真实库最大 part 实测
	// 98,922B，留 10 倍余量）：超限视为异常输入快速返回 error（fail-open），
	// 避免超大 JSON 解析越过 1s/ctx deadline。
	maxPartBytes = 1 << 20
	// maxNoticeBytes 单条 message/session_input 通知字节上限：超限直接跳过
	// 该行（summary 类大消息可能含 exec id；保守保留未决，不误放行）。
	maxNoticeBytes = 1 << 20
)

// DeriveTasksIndexPath 仅对标准布局的 ZCode db 路径派生 tasks-index：
// filepath.Clean 后末尾目录链须恰为 `.zcode/cli/db` 且文件 base 为
// `db.sqlite`，才上溯到 home 并拼 `<home>/.zcode/v2/tasks-index.sqlite`
// （保留输入分隔符风格，兼容 Windows `C:\Users\x\...` 与 Linux
// `/Users/x/...` 字面路径）。任意非标准路径（t.TempDir()/tmp 任意
// db.sqlite、R:\tmp\... 等）返回空字符串——hookstop 侧空值即不读
// tasks-index，走 sendText 回落，绝不触碰宿主 ~/.zcode。
func DeriveTasksIndexPath(dbPath string) string {
	raw := strings.TrimSpace(dbPath)
	if raw == "" {
		return ""
	}
	clean := filepath.Clean(raw)
	// 统一用 / 做目录链比较（Windows 的 filepath.Clean 会把 / 归一为 \；
	// Unix 下 Windows 反斜杠路径原样保留，ReplaceAll 后同样可识别）。
	slash := strings.ReplaceAll(clean, `\`, "/")
	const suffix = "/.zcode/cli/db/db.sqlite"
	if !strings.HasSuffix(slash, suffix) {
		return ""
	}
	home := strings.TrimSuffix(slash, suffix)
	if home == "" {
		return ""
	}
	out := home + "/.zcode/v2/tasks-index.sqlite"
	if strings.Contains(raw, `\`) {
		out = strings.ReplaceAll(out, "/", `\`)
	}
	return out
}

// roDSN 只读 DSN（deliveryguard.roDSN 同款转义 + 补齐 %→%25 先转，
// busy_timeout 按本包短等待）。
func roDSN(path string) string {
	return roDSNWithBusy(path, guardBusyTimeoutMs)
}

// roDSNWithBusy 只读 DSN，busy_timeout 毫秒可调（调用方按 ctx deadline
// 收紧，确保短 deadline 时锁等待不越过 deadline）。
func roDSNWithBusy(path string, busyMs int) string {
	p := filepath.ToSlash(path)
	p = strings.ReplaceAll(p, "%", "%25")
	p = strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(p)
	if busyMs < 1 {
		busyMs = 1
	}
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)", p, busyMs)
}

// roDSNForCtx 用 ctx 剩余时间收紧 busy_timeout（≤guardBusyTimeoutMs）。
func roDSNForCtx(ctx context.Context, path string) string {
	busy := guardBusyTimeoutMs
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			rem := int(time.Until(dl).Milliseconds())
			if rem < 1 {
				rem = 1
			}
			if rem < busy {
				busy = rem
			}
		}
	}
	return roDSNWithBusy(path, busy)
}

// Run 是保持兼容的包装：Background context + 包内默认 1s 时限。
func Run(dbPath, tasksIndexPath, sessionID string, stderr io.Writer) (blocked bool, reason string) {
	return RunContext(context.Background(), dbPath, tasksIndexPath, sessionID, stderr)
}

// RunContext 是 Stop hook 的子代理未决后台 Bash 守卫入口（带 deadline）。
//
// 语义：
//   - sessionID/dbPath 空 → 直接放行不触库；
//   - tasksIndexPath 空 → 由 dbPath 派生（DeriveTasksIndexPath，不读真实 HOME）；
//   - 总时限 = min(ctx deadline, now+DefaultTimeout)；
//   - 任何异常（缺库/缺表/坏 part JSON/超时/sqlite panic）→ fail-open。
//
// blocked=true 时 reason 为可直接写进 Stop 协议 JSON 的中文指令。
func RunContext(ctx context.Context, dbPath, tasksIndexPath, sessionID string, stderr io.Writer) (blocked bool, reason string) {
	defer func() {
		if recover() != nil {
			blocked, reason = false, "" // sqlite 转译层等 panic 兜成静默放行
		}
	}()
	_ = stderr // 静默放行契约：诊断不落 stdout，也不额外制造 stderr 噪音
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	sessionID = strings.TrimSpace(sessionID)
	dbPath = strings.TrimSpace(dbPath)
	tasksIndexPath = strings.TrimSpace(tasksIndexPath)
	if sessionID == "" || dbPath == "" {
		return false, ""
	}
	if tasksIndexPath == "" {
		tasksIndexPath = DeriveTasksIndexPath(dbPath)
	}
	if _, err := os.Stat(dbPath); err != nil {
		return false, "" // 库缺失/不可访问=静默放行
	}
	windowStart, ok := resolveWindow(ctx, tasksIndexPath, dbPath, sessionID)
	if !ok {
		return false, ""
	}
	unresolved, err := collectUnresolved(ctx, dbPath, sessionID, windowStart)
	if err != nil || len(unresolved) == 0 {
		return false, ""
	}
	return true, FormatReason(unresolved)
}

// resolveWindow 解析当前回合/闲时窗口起点：优先 tasks-index 当前运行行
// 的 started_at，取不到回落 ZCode session_input 最近 promoted sendText。
func resolveWindow(ctx context.Context, tasksIndexPath, dbPath, sessionID string) (int64, bool) {
	if ts, ok := offPeakWindowStart(ctx, tasksIndexPath, sessionID); ok {
		return ts, true
	}
	return promotedSendTextWindowStart(ctx, dbPath, sessionID)
}

// offPeakWindowStart 查 tasks-index 当前运行行的 started_at（毫秒）。
// 只认 status='running'、ended_at IS NULL、started_at>0（脏行不遮蔽）；
// 库缺失/缺表/查询错/无行 → (0, false) 由调用方回落。
func offPeakWindowStart(ctx context.Context, tasksIndexPath, sessionID string) (int64, bool) {
	if strings.TrimSpace(tasksIndexPath) == "" {
		return 0, false
	}
	if _, err := os.Stat(tasksIndexPath); err != nil {
		return 0, false
	}
	db, err := sql.Open("sqlite", roDSNForCtx(ctx, tasksIndexPath))
	if err != nil {
		return 0, false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var started int64
	err = db.QueryRowContext(ctx, `SELECT started_at FROM off_peak_tasks
		WHERE session_id = ? AND status = 'running' AND ended_at IS NULL
		  AND started_at IS NOT NULL AND started_at > 0
		ORDER BY started_at DESC LIMIT 1`, sessionID).Scan(&started)
	if err != nil {
		return 0, false
	}
	return started, true
}

// promotedSendTextWindowStart 回落窗口：session_input 最近一条
// kind='sendText' AND status='promoted' 的 time_created（毫秒）。
func promotedSendTextWindowStart(ctx context.Context, dbPath, sessionID string) (int64, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	db, err := sql.Open("sqlite", roDSNForCtx(ctx, dbPath))
	if err != nil {
		return 0, false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var ts int64
	err = db.QueryRowContext(ctx, `SELECT time_created FROM session_input
		WHERE session_id = ? AND kind = 'sendText' AND status = 'promoted'
		ORDER BY time_created DESC LIMIT 1`, sessionID).Scan(&ts)
	if err != nil {
		return 0, false
	}
	return ts, true
}

// collectUnresolved 查窗口内已终止的直接子代理会话及其未决后台 Bash。
// 任一查询失败返回 error，由 RunContext fail-open 收口。
func collectUnresolved(ctx context.Context, dbPath, sessionID string, windowStart int64) ([]BackgroundLaunch, error) {
	db, err := sql.Open("sqlite", roDSNForCtx(ctx, dbPath))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	children, err := queryTerminalChildren(ctx, db, sessionID, windowStart)
	if err != nil {
		return nil, err
	}
	if len(children) == 0 {
		return nil, nil
	}
	var unresolved []BackgroundLaunch
	for _, childID := range children {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		launches, err := queryBackgroundLaunches(ctx, db, childID, windowStart)
		if err != nil {
			return nil, err
		}
		if len(launches) == 0 {
			continue
		}
		launches = SortUnresolved(DedupeLaunches(launches))
		minMs := launches[0].LaunchMs
		// 子会话与主会话都查（主会话收到迟到通知也算已解决）。
		msgs, err := queryMessageNotices(ctx, db, childID, sessionID, minMs)
		if err != nil {
			return nil, err
		}
		inputs, err := querySessionInputNotices(ctx, db, childID, sessionID, minMs)
		if err != nil {
			return nil, err
		}
		for _, l := range launches {
			if IsResolved(l, msgs, inputs) {
				continue
			}
			unresolved = append(unresolved, l)
		}
	}
	return SortUnresolved(DedupeLaunches(unresolved)), nil
}

// queryTerminalChildren 取当前窗口内已终止的直接子代理会话：SQL 只按
// parent_id + time_updated 过滤（不触发 task_type 索引谓词），Go 侧判
// task_type=='subagent_child' 且 last_outcome 非 NULL 非空串（空串视为
// 未终止放行）。
func queryTerminalChildren(ctx context.Context, db *sql.DB, parentID string, windowStart int64) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, task_type, last_outcome, time_updated
		FROM session WHERE parent_id = ? AND time_updated >= ?
		ORDER BY id`, parentID, windowStart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id string
		var taskType, outcome sql.NullString
		var updated sql.NullInt64
		if err := rows.Scan(&id, &taskType, &outcome, &updated); err != nil {
			return nil, err
		}
		if !taskType.Valid || taskType.String != "subagent_child" {
			continue
		}
		if !outcome.Valid || strings.TrimSpace(outcome.String) == "" {
			continue
		}
		if strings.TrimSpace(id) != "" {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

// queryBackgroundLaunches 取子会话 part 中窗口内的后台 Bash 启动。
// SQL 宽预筛 run_in_background，精确形态由 Go 解析；坏 JSON 返回 error
// （fail-open 整轮放行）；合法 JSON 非目标/非 true 值静默跳过。
func queryBackgroundLaunches(ctx context.Context, db *sql.DB, sessionID string, windowStart int64) ([]BackgroundLaunch, error) {
	rows, err := db.QueryContext(ctx, `SELECT data, time_created FROM part
		WHERE session_id = ? AND time_created >= ?
		  AND data LIKE '%run_in_background%'
		ORDER BY time_created ASC`, sessionID, windowStart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BackgroundLaunch
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var data string
		var ts int64
		if err := rows.Scan(&data, &ts); err != nil {
			return nil, err
		}
		if len(data) > maxPartBytes {
			return nil, fmt.Errorf("part data 超长（%d > %d 字节）", len(data), maxPartBytes)
		}
		launches, err := ParseBackgroundLaunches(sessionID, data, ts)
		if err != nil {
			return nil, err
		}
		out = append(out, launches...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// queryMessageNotices 取子会话与主会话 message 中可能携带严格通知的行
// （time_created >= sinceMs；严格晚于启动时间的判定在 IsResolved）。
// 坏 message JSON / 非严格通知跳过该行，不影响整轮守卫。
func queryMessageNotices(ctx context.Context, db *sql.DB, childID, mainID string, sinceMs int64) ([]TimedExec, error) {
	rows, err := db.QueryContext(ctx, `SELECT time_created, data FROM message
		WHERE session_id IN (?, ?) AND time_created >= ? AND instr(data, 'exec_') > 0
		ORDER BY time_created ASC`, childID, mainID, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TimedExec
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ts int64
		var data string
		if err := rows.Scan(&ts, &data); err != nil {
			return nil, err
		}
		if len(data) > maxNoticeBytes {
			continue // 超长 summary 类消息保守跳过（保留未决）
		}
		if execID, ok := ParseTaskNotificationMessage(data); ok {
			out = append(out, TimedExec{TimeMs: ts, ExecID: execID})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// querySessionInputNotices 取子会话与主会话 session_input 中严格
// backgroundNotification（promoted）的 payload，解析 taskId/originMeta.
// workId；坏 payload 跳过该行。
func querySessionInputNotices(ctx context.Context, db *sql.DB, childID, mainID string, sinceMs int64) ([]TimedExec, error) {
	rows, err := db.QueryContext(ctx, `SELECT time_created, payload FROM session_input
		WHERE session_id IN (?, ?) AND time_created >= ?
		  AND kind = 'backgroundNotification' AND status = 'promoted'
		ORDER BY time_created ASC`, childID, mainID, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TimedExec
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var ts int64
		var payload string
		if err := rows.Scan(&ts, &payload); err != nil {
			return nil, err
		}
		if len(payload) > maxNoticeBytes {
			continue // 超长通知 payload 保守跳过（保留未决）
		}
		for _, execID := range ParseBackgroundNotification(payload) {
			out = append(out, TimedExec{TimeMs: ts, ExecID: execID})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
