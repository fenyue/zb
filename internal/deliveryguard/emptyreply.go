// emptyreply.go：空响应续跑守卫（2026-12-29，
// task/2026-12-29-停止守卫空响应与拍板词表补漏.md）。
//
// 背景：上游流中断（new-api `scanner error: unexpected EOF`）时 ZCode 收到的
// stop 事件对应一个只有 reasoning/step-finish、没有任何可见正文与工具调用的
// assistant 回合（2026-12-29 Win sess_d355e3fc 10:21:46、Mac sess_c988c4d7
// 11:15:31 实测），会话就此停住、任务未完成。Stop hook 在既有链上补这道守卫：
// 最新一条 assistant 消息既无可见正文也无工具调用 → block 续跑一次，要求模型
// 接着做或确实完成时给出正常文字汇报。纪律同拍板守卫：纯逻辑与 IO 分离；
// 一切异常/缺表/坏 JSON/panic 一律 fail-open 放行（Stop hook 铁律：绝不卡死
// 会话、绝不覆盖既有命中）。
package deliveryguard

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// EmptyReplyBlockReason 是空响应守卫的续跑 reason（单行——stdout 单行 JSON 契约；
// 含「空响应」与「继续」字样）。
const EmptyReplyBlockReason = "【空响应续跑】你上一轮结束时没有任何正文输出（只有未完成的思考/空步骤，通常是上游流中断），任务并没有结束。请接着刚才的进度继续执行（改代码→验证→提交），完成后给出完整汇报与证据；若确实已经完成，也请用一段正常文字说明结果，不要以空回复结束。"

// ShouldBlockEmptyReply 空响应纯判定：既无可见正文也无工具调用 → block。
func ShouldBlockEmptyReply(hasVisibleText, hasTool bool) bool {
	return !hasVisibleText && !hasTool
}

// assistantLookupLimit 找最新 assistant 消息时最多回看的 message 行数（含
// 非 assistant 行；通常最新一两行即命中，封顶防超大会话全表扫+逐行反序列化）。
const assistantLookupLimit = 64

// replyHasError 判断 message.data.error 是否表示回合以错误结束：非 null 即
// 视为错误回合（上游取消/额度上限/认证失败等会被记成 error，这种回合不是
// 「流中断空响应」，必须放行；空串/false 等非 null 值同样按错误处理）。
// 真实库 2026-12-29 实测 411 条 error 非 null（如
// {"name":"AiSdkModelAdapterError","code":"model_request_cancelled"}）。
func replyHasError(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return len(s) > 0 && s != "null"
}

// LastAssistantReplyState 探测 session 最新一条 assistant 消息的输出形态：
//   - found=false：本会话没有可判定的 assistant 消息（message.data 坏 JSON
//     立即 fail-open 返回，不回看更旧消息——防把已被坏行掩盖的状态误判成空响应）；
//   - 该消息 data.finish 存在且 != "stop"，或 data.error 非空：上游仍在跑、
//     待工具结果或回合以错误结束，不算空响应（hasVisibleText 置 true，使
//     ShouldBlockEmptyReply 放行）；
//   - 否则按 part 判定：任一 type=="text" 且去空白非空且 synthetic!=true →
//     hasVisibleText=true；任一 type=="tool" → hasTool=true。
//
// part 侧用 SQLite json_valid/json_extract 预筛 type（带空格 JSON 如
// `{"type": "text"}` 也能识别；坏 JSON 行不报错、SQL 层即跳过），正文行再
// json 解析校验 text/synthetic；tool part 只需 SQL 存在性判定，不解析 data
// （tool part 的 input/output 可能很大）。
func LastAssistantReplyState(db *sql.DB, sessionID string) (hasVisibleText, hasTool, found bool, err error) {
	rows, err := db.Query(`SELECT id, data FROM message
		WHERE session_id = ?
		ORDER BY time_created DESC, sequence DESC, rowid DESC
		LIMIT ?`, sessionID, assistantLookupLimit)
	if err != nil {
		return false, false, false, err
	}
	var msgID string
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			rows.Close()
			return false, false, false, err
		}
		var m struct {
			Role   string          `json:"role"`
			Finish string          `json:"finish"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			rows.Close()
			return false, false, false, nil // 坏 JSON 直接 fail-open，不回看旧行
		}
		if m.Role != "assistant" {
			continue // 非 assistant（用户消息等）不是判定对象
		}
		found = true
		msgID = id
		if (m.Finish != "" && m.Finish != "stop") || replyHasError(m.Error) {
			rows.Close()
			return true, false, true, nil
		}
		break
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, false, false, err
	}
	rows.Close()
	if !found {
		return false, false, false, nil
	}
	hasVisibleText, err = assistantHasVisibleText(db, msgID)
	if err != nil {
		return false, false, false, err
	}
	hasTool, err = assistantHasTool(db, msgID)
	if err != nil {
		return false, false, false, err
	}
	return hasVisibleText, hasTool, true, nil
}

// assistantHasVisibleText 消息是否含可见正文 part：type=="text" 且去空白非空
// 且 synthetic!=true（synthetic 是 hint/guard 注入行，排除即免自我污染）。
// json_valid 守卫脏行（json_extract 对坏 JSON 会报错）；坏 JSON 行跳过不弃整查。
func assistantHasVisibleText(db *sql.DB, messageID string) (bool, error) {
	rows, err := db.Query(`SELECT data FROM part
		WHERE message_id = ?
		  AND CASE WHEN json_valid(data) THEN json_extract(data,'$.type') END = 'text'
		ORDER BY time_created, sequence`, messageID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return false, err
		}
		var p struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			Synthetic bool   `json:"synthetic"`
		}
		if err := json.Unmarshal([]byte(data), &p); err != nil {
			continue
		}
		if p.Type == "text" && !p.Synthetic && strings.TrimSpace(p.Text) != "" {
			return true, nil
		}
	}
	return false, rows.Err()
}

// assistantHasTool 消息是否含任一 tool part（只需存在性，SQL LIMIT 1 不解析
// data——tool part 的 input/output 可能很大）。json_valid 守卫脏行。
func assistantHasTool(db *sql.DB, messageID string) (bool, error) {
	var one int
	err := db.QueryRow(`SELECT 1 FROM part
		WHERE message_id = ?
		  AND CASE WHEN json_valid(data) THEN json_extract(data,'$.type') END = 'tool'
		LIMIT 1`, messageID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// RunEmptyReply 是空响应守卫的取数+判定（先例同 RunApproval：空参短路、recover
// fail-open、roDSN 只读开关库）。任何错误/缺表/坏 JSON 返回 (false,"")。
func RunEmptyReply(dbPath, sessionID string) (blocked bool, reason string) {
	defer func() {
		if recover() != nil {
			blocked, reason = false, ""
		}
	}()
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(dbPath) == "" {
		return false, ""
	}
	db, err := sql.Open("sqlite", roDSN(dbPath))
	if err != nil {
		return false, ""
	}
	defer db.Close()
	hasVisibleText, hasTool, found, err := LastAssistantReplyState(db, sessionID)
	if err != nil || !found {
		return false, ""
	}
	if ShouldBlockEmptyReply(hasVisibleText, hasTool) {
		return true, EmptyReplyBlockReason
	}
	return false, ""
}

// runEmptyReplyFn 是 RunEmptyReply 的包内间接层（测试注入空响应命中/异常验证
// RunGates 合并与 fail-open；生产恒指向 RunEmptyReply，未导出零开销）。
var runEmptyReplyFn = RunEmptyReply
