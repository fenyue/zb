// drift.go —— posttool 挂点状态提醒单轨（对所有会话生效）：B3 同错漂移
// （tool_usage 最近 3 条同签名失败，围栏拦截除外）。原 B2 上下文水位轨
// （主 30 万/子 20 万，2026-11-02 起）于 2026-11-27 补删——11-24 退役
// ctxguard 的决策按实现文件划界漏掉了本文件同功能轨；用户定案 zb 不再
// 注入任何上下文水位/新开会话/时间类提醒，上下文上限由 provider_config
// 安装侧统一承担（自动压缩，无提示）。契约：返回文案或空串，db/状态任何
// 错误 fail-open 静默；去重落 stale-state.json（drift: 键前缀，与缓存轨
// 退役前裸 session_id 键互不干扰）。

package stale

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	// driftLookback 同错判定的回看条数（tool_usage 最近 N 条）。
	driftLookback = 3
	// driftSigChars error_message 签名比对前缀长度（字符，中文安全）。
	driftSigChars = 120
	// fencePrefix 围栏拦截消息前缀：guard 拦截是故意止损而非漂移——连续
	// 命中围栏属规则正常工作，注入漂移提醒反而诱导绕过围栏。
	fencePrefix = "【zb 围栏】"
)

// 注入文案（动态位仅签名摘要）。2026-11-27 用户拍板：提醒文案禁三类内容
// ——新开会话（闲时票绑定会话，新会话不继承票，等于任务终止）/ 上下文
// 水位 / 时间数字；漂移建议一律收敛到「写计划文件进度段+会话内换路径」。
const (
	driftErrorText = `【zb 状态漂移警示】同一错误已连续 3 次（签名：%s）。重复失败多为状态漂移而非能力问题。把当前问题与已试路径写进项目 task/ 计划文件进度段，换未试过的路径继续——这比例行重试更有效。`
)

// driftFailure tool_usage 单行的签名投影（查询序=started_at 倒序，seq[0]
// 为最新一条）。
type driftFailure struct {
	status  string
	sigType string
	sigMsg  string // error_message 前 driftSigChars 字符
	summary string // 注入文案用的签名摘要（≤60 字符）
}

// driftErrorMsg B3 同错漂移轨：本会话最近 3 条 tool_usage 全部非 completed
// 且签名同源（error_type 全同，或 error_message 前 120 字符全同），且无一
// 条以「【zb 围栏】」开头（围栏=故意止损，整窗不判漂移）→ 提醒。键
// drift:<sid>，60min 去重窗与缓存轨同语义。
func driftErrorMsg(db *sql.DB, sid, statePath string, logf func(string, ...any)) string {
	rows, err := db.Query(
		`SELECT status, error_type, error_message FROM tool_usage WHERE session_id=? ORDER BY started_at DESC LIMIT 3`,
		sid)
	if err != nil {
		logf("drift query: %v", err)
		return ""
	}
	defer rows.Close()

	var seq []driftFailure
	for rows.Next() {
		var status string
		var et, em sql.NullString
		if err := rows.Scan(&status, &et, &em); err != nil {
			logf("drift scan: %v", err)
			return ""
		}
		errType, errMsg := "", ""
		if et.Valid {
			errType = et.String
		}
		if em.Valid {
			errMsg = em.String
		}
		if strings.HasPrefix(errMsg, fencePrefix) {
			return "" // 围栏拦截=故意止损：整窗不判漂移
		}
		seq = append(seq, driftFailure{
			status:  status,
			sigType: strings.TrimSpace(errType),
			sigMsg:  truncateRunes(errMsg, driftSigChars),
			summary: errSummary(errType, errMsg),
		})
	}
	if err := rows.Err(); err != nil {
		logf("drift rows: %v", err)
		return ""
	}
	if len(seq) < driftLookback {
		return "" // 不足 3 条：无从判定
	}
	sameSig := func(get func(driftFailure) string) bool {
		first := get(seq[0])
		if first == "" {
			return false // 空签名（type/消息全空）退化不算同源
		}
		for _, f := range seq[1:] {
			if get(f) != first {
				return false
			}
		}
		return true
	}
	if !sameSig(func(f driftFailure) string { return f.sigType }) &&
		!sameSig(func(f driftFailure) string { return f.sigMsg }) {
		return "" // 签名不同源：非同一错误
	}
	for _, f := range seq {
		if f.status == "completed" {
			return "" // 窗内有成功：非连续失败
		}
	}

	key := "drift:" + sid
	st, err := loadState(statePath)
	if err != nil {
		logf("load state: %v", err)
		return ""
	}
	if last, ok := st[key]; ok && time.Since(time.UnixMilli(last)) < dedupWindow {
		return "" // 60min 内提醒过：去重静默
	}
	st[key] = time.Now().UnixMilli()
	if err := saveState(statePath, st); err != nil {
		logf("save state: %v", err)
	}
	return fmt.Sprintf(driftErrorText, seq[0].summary)
}

// errSummary 错误签名摘要（注入文案引用，硬截 60 字符）：error_type 打头、
// error_message 截断补充。
func errSummary(errType, errMsg string) string {
	s := strings.TrimSpace(errType)
	if s != "" {
		s += ": "
	}
	return truncateRunes(s+strings.TrimSpace(errMsg), 60)
}

// truncateRunes 按字符数截断（中文安全），超长以省略号收尾。
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
