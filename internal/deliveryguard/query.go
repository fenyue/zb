// query.go：ZCode 客户端库取数（2026-11-08）。复用 analyze.RoDSN 转义形态
// （本地拷贝——hook 一次性进程保持小依赖面，不 import analyze）。只读：
// mode=ro + busy_timeout 400ms（2027-01-01 收紧，见 roBusyTimeoutMs），绝不写库。
package deliveryguard

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // driver 注册（store/steer/guard 同款 blank import）
)

// DefaultDBPath 是 ZCode 客户端库（session_input/part 所在）缺省路径
// （steer.defaultDBPath 同款；install 形态固定 ~/.zcode/cli/db/db.sqlite）。
func DefaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
}

// roBusyTimeoutMs 只读查询锁等待上限（毫秒）。2027-01-01 2000→400：Stop 链
// 一次 RunGates 单趟最多 5 条只读查询（queryTurn 2 + RunEmptyReply 3；schema
// 窗口重试时 queryTurn 多跑一趟共 7 条），每条各等满 2s 时最坏 ~10~14s，
// 越过 stopProbeBudget（7.2s）乃至 8s 注册超时——收紧到 400ms 后单趟
// ~2.0s、重试 ~2.8s；WAL 下只读查询本就极少等锁，等满即 fail-open 放行
// （绝不卡会话）。
const roBusyTimeoutMs = 400

// roDSN 只读 DSN（analyze.RoDSN 同款转义与参数）。
func roDSN(path string) string {
	p := filepath.ToSlash(path)
	p = strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(p)
	return "file:" + p + "?mode=ro&_pragma=busy_timeout(" + strconv.Itoa(roBusyTimeoutMs) + ")"
}

// UserTurnMessage 取本回合用户消息：session_input 最新 promoted 行的
// payload.text 与 time_created（毫秒，作回合起点——part 无 turn 列且
// 用户/助手 text 同形态不可分，promoted 用户输入是权威回合起点，
// 2026-11-08 探针实证）。无 promoted 行 → sql.ErrNoRows。
func UserTurnMessage(db *sql.DB, sessionID string) (string, int64, error) {
	var payload string
	var createdMs int64
	err := db.QueryRow(`SELECT payload, time_created FROM session_input
		WHERE session_id = ? AND status = 'promoted'
		ORDER BY time_created DESC LIMIT 1`, sessionID).Scan(&payload, &createdMs)
	if err != nil {
		return "", 0, err
	}
	var pl struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(payload), &pl); err != nil {
		return "", 0, fmt.Errorf("session_input payload 非 JSON: %w", err)
	}
	return pl.Text, createdMs, nil
}

// TurnTextSegs 取回合起点（sinceMs）以来的 text 段，时间升序。LIKE 预筛
// （analyze loadToolErrorsIn 同款形态）+ json 解析后精确滤 type=='text'
// 且 synthetic!=true——hint/guard 注入行落 part synthetic=true，排除即免
// 自我污染（领域致命项 3）。
func TurnTextSegs(db *sql.DB, sessionID string, sinceMs int64) ([]TextSeg, error) {
	rows, err := db.Query(`SELECT data, time_created FROM part
		WHERE session_id = ? AND time_created >= ? AND data LIKE '%"type":"text"%'
		ORDER BY time_created, sequence`, sessionID, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TextSeg
	for rows.Next() {
		var data string
		var ms int64
		if err := rows.Scan(&data, &ms); err != nil {
			return nil, err
		}
		var p struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			Synthetic bool   `json:"synthetic"`
		}
		if err := json.Unmarshal([]byte(data), &p); err != nil ||
			p.Type != "text" || p.Synthetic || p.Text == "" {
			continue // 非 text/注入行/空文本：跳过该行不弃整查
		}
		out = append(out, TextSeg{Text: p.Text, TimeMs: ms})
	}
	return out, rows.Err()
}

// schemaWindowErr 识别 WAL 并发读偶发的 schema 窗口错（analyze/sessionquery
// 同款：关连接重开即恢复）。
func schemaWindowErr(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "no such table")
}

// queryTurn 打开库跑两查询完毕即关（retryZCode 形态：不缓存连接——hook
// 一次性进程无复用价值；schema 窗口错重开重试一次，其余错误立即返回；
// busy_timeout 400ms（roBusyTimeoutMs）兜并发锁）。
func queryTurn(dbPath, sessionID string) (string, []TextSeg, error) {
	const attempts = 2
	var lastErr error
	for i := 0; i < attempts; i++ {
		db, err := sql.Open("sqlite", roDSN(dbPath))
		if err != nil {
			return "", nil, err
		}
		userText, sinceMs, err := UserTurnMessage(db, sessionID)
		if err == nil {
			var segs []TextSeg
			segs, err = TurnTextSegs(db, sessionID, sinceMs)
			if err == nil {
				db.Close()
				return userText, segs, nil
			}
		}
		db.Close()
		lastErr = err
		if !schemaWindowErr(err) {
			break
		}
	}
	return "", nil, lastErr
}

// queryTurnFn 是 queryTurn 的包内间接层（测试注入 panic 验证 Run 层
// recover 防护；生产恒指向 queryTurn，未导出零开销）。
var queryTurnFn = queryTurn

// MatchUserTurn 是 hint 侧门 A 组合：本回合用户消息命中词表。一切异常
// false（fail-open——hint 静默无害）。
func MatchUserTurn(dbPath, sessionID string) bool {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(dbPath) == "" {
		return false
	}
	db, err := sql.Open("sqlite", roDSN(dbPath))
	if err != nil {
		return false
	}
	defer db.Close()
	text, _, err := UserTurnMessage(db, sessionID)
	if err != nil {
		return false
	}
	return MatchRequestPhrase(text)
}
