// Package sessionexport 从 ZCode 本地会话库（session→message→part 三层，
// 只读）还原整段对话并渲染为 Markdown/HTML，PDF 壳出本机 Edge/Chrome
// 无头打印（render.go/pdf.go）。设计约束：
//   - ZCode db 是正被写的活库：一律 analyze.RoDSN 只读打开，禁写连接；
//   - message/part 的 data 是自由 JSON 且随 ZCode 版本演进：解析容错
//     fail-open，缺字段/类型漂移/坏 JSON 跳过该条，不 panic 不整体失败；
//   - 系统注入（system_reminder/timeline_event/hidden）含环境与密钥类
//     信息，过滤是导出正确性核心：过滤错=泄漏事故，单测含不出现断言。
package sessionexport

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"zb/internal/analyze"

	_ "modernc.org/sqlite" // sqlite 驱动注册（store/guard 同款 blank import）
)

// defaultToolOutputLimit 工具输出装载期截断缺省（rune 计）。
const defaultToolOutputLimit = 2000

// Block 会话内容块三态（渲染层同构展开为 md/HTML）。
type Block interface{ isBlock() }

// TextBlock 正文文本。
type TextBlock struct{ Text string }

// ReasoningBlock 思考过程（渲染为 details 折叠块）。
type ReasoningBlock struct{ Text string }

// ToolBlock 一次工具调用；Output 装载期已截断时 Truncated=true 且尾部附截断注。
type ToolBlock struct {
	Tool, Desc, Command, Output string
	Truncated                   bool
}

func (TextBlock) isBlock()      {}
func (ReasoningBlock) isBlock() {}
func (ToolBlock) isBlock()      {}

// Turn 同角色连续 message 归并后的一个交互轮次。
type Turn struct {
	Role   string // "user" / "assistant"（未知角色按助手渲染，探针同款）
	Blocks []Block
}

// Doc 一次会话的完整还原结果。
type Doc struct {
	Title, SessionID, Directory, Model string
	CreatedAt                          time.Time
	Turns                              []Turn
}

// SessionInfo 会话清单条目（FindSessions）。
type SessionInfo struct {
	ID, Title string
	UpdatedAt time.Time
}

// Opts 渲染选项；DefaultOpts 为 CLI/端点共用缺省。
type Opts struct {
	ToolOutputLimit  int  // 渲染期再截断上限（rune 计，≤0=不再截；装载期已按 defaultToolOutputLimit 截）
	IncludeReasoning bool // false 时渲染层丢弃思考块
	ExpandDetails    bool // details 折叠块加 open（PDF 存档全文可见）
}

// DefaultOpts 渲染缺省：截断 2000、含思考、md 折叠收起。
func DefaultOpts() Opts {
	return Opts{ToolOutputLimit: defaultToolOutputLimit, IncludeReasoning: true}
}

// KeepLastRounds 原地只保留最近 n 个用户轮：轮=一个 user Turn 起头，
// 其后的助手轮自然跟随；n<=0 或用户轮不多于 n 时原样不动。
func KeepLastRounds(doc *Doc, n int) {
	if n <= 0 {
		return
	}
	var userIdx []int
	for i := range doc.Turns {
		if doc.Turns[i].Role == "user" {
			userIdx = append(userIdx, i)
		}
	}
	if len(userIdx) <= n {
		return
	}
	doc.Turns = doc.Turns[userIdx[len(userIdx)-n]:]
}

// FindSessions 按 ref 检索会话（time_deleted IS NULL，time_updated DESC）：
// ref 空=最近 limit 条；否则 id 前缀（session_ 前缀或裸 hex 均可，前缀匹配）
// 或标题子串。LIKE 通配符按字面转义，ref 含 %/_ 不膨胀匹配面。多命中由
// 调用方列清单裁决。
func FindSessions(dbPath, ref string, limit int) ([]SessionInfo, error) {
	if limit <= 0 {
		limit = 20
	}
	db, err := openRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ref = strings.TrimSpace(ref)
	var rows *sql.Rows
	if ref == "" {
		rows, err = db.Query(`SELECT id, COALESCE(title,''), time_updated FROM session
			WHERE time_deleted IS NULL ORDER BY time_updated DESC LIMIT ?`, limit)
	} else {
		// id 前缀双形态：完整 id 前缀或 session_ 之后的裸 hex 前缀。
		rows, err = db.Query(`SELECT id, COALESCE(title,''), time_updated FROM session
			WHERE time_deleted IS NULL AND (id LIKE ? ESCAPE '\' OR id LIKE ? ESCAPE '\'
				OR title LIKE ? ESCAPE '\')
			ORDER BY time_updated DESC LIMIT ?`,
			likePrefix(ref), likePrefix("session_"+ref), likeContains(ref), limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionInfo
	for rows.Next() {
		var s SessionInfo
		var ms sql.NullInt64
		if err := rows.Scan(&s.ID, &s.Title, &ms); err != nil {
			return nil, err
		}
		if ms.Valid {
			s.UpdatedAt = time.UnixMilli(ms.Int64)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ErrNotFound 会话未命中 sentinel（LoadSession/LoadSessionWithLimit 以
// %w 包装返回；调用方 errors.Is 判 404，禁按错误文案前缀匹配）。
var ErrNotFound = errors.New("会话不存在")

// LoadSession 装载会话（工具输出按缺省 2000 字符截断）。
func LoadSession(dbPath, sessionID string) (*Doc, error) {
	return LoadSessionWithLimit(dbPath, sessionID, defaultToolOutputLimit)
}

// LoadSessionWithLimit 装载会话并拼 message→part 树。toolLimit=工具输出
// 截断长度（rune 计，≤0=不限）。坏 JSON/形态漂移的 message（连其 part）/
// part 跳过不报错（fail-open）；semantics.kind 白名单
// {user_prompt,assistant_response} 之外（含 kind 缺失/未知）或
// uiVisibility=hidden 的 message 整条不导出（fail-closed，防系统注入泄漏
// 进导出物——见包注释与 exportable）；连续同角色 message 归并同一 Turn；
// Model 取首条带 modelId 的 message。
func LoadSessionWithLimit(dbPath, sessionID string, toolLimit int) (*Doc, error) {
	db, err := openRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	doc := &Doc{SessionID: sessionID}
	var createdMS sql.NullInt64
	err = db.QueryRow(`SELECT COALESCE(title,''), COALESCE(directory,''), time_created
		FROM session WHERE id = ?`, sessionID).Scan(&doc.Title, &doc.Directory, &createdMS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, sessionID)
	}
	if err != nil {
		return nil, err
	}
	if createdMS.Valid {
		doc.CreatedAt = time.UnixMilli(createdMS.Int64)
	}
	msgs, err := db.Query(`SELECT id, data FROM message WHERE session_id = ?
		ORDER BY sequence, time_created`, sessionID)
	if err != nil {
		return nil, err
	}
	defer msgs.Close()
	for msgs.Next() {
		var mid, raw string
		if err := msgs.Scan(&mid, &raw); err != nil {
			continue // 单行读败不拖垮整体（fail-open）
		}
		var m msgData
		if json.Unmarshal([]byte(raw), &m) != nil {
			continue // 坏 JSON：跳过该 message 及其 part
		}
		if m.ModelID != "" && doc.Model == "" {
			doc.Model = m.ModelID
		}
		if !m.exportable() {
			continue
		}
		var turn *Turn
		if n := len(doc.Turns); n > 0 && doc.Turns[n-1].Role == m.Role {
			turn = &doc.Turns[n-1]
		} else {
			doc.Turns = append(doc.Turns, Turn{Role: m.Role})
			turn = &doc.Turns[len(doc.Turns)-1]
		}
		doc.appendParts(db, turn, mid, toolLimit)
	}
	return doc, msgs.Err()
}

// appendParts 装载一条 message 的 part 序列并转换为内容块。
func (doc *Doc) appendParts(db *sql.DB, turn *Turn, messageID string, toolLimit int) {
	parts, err := db.Query(`SELECT data FROM part WHERE message_id = ?
		ORDER BY sequence, time_created`, messageID)
	if err != nil {
		return // fail-open：part 读败只丢该条
	}
	defer parts.Close()
	for parts.Next() {
		var raw string
		if parts.Scan(&raw) != nil {
			continue
		}
		var p partData
		if json.Unmarshal([]byte(raw), &p) != nil {
			continue // 坏 JSON：跳过该块
		}
		p.appendBlock(turn, toolLimit)
	}
}

// msgData message.data 自由 JSON 的窄提取（形态漂移时零值安全）。
type msgData struct {
	Role      string `json:"role"`
	ModelID   string `json:"modelId"`
	Semantics *struct {
		Kind         string `json:"kind"`
		UIVisibility string `json:"uiVisibility"`
	} `json:"semantics"`
}

// exportKinds 可导出的 semantics.kind 白名单（reviewer 已对活库核验：现存
// 全部可导出消息只有这两种 kind）。语义域 fail-closed：kind 缺失/未知一律
// 不导出——宁可少导不可泄漏（导出泄漏防线，见包注释；denylist 时代
// semantics 缺失即放行，泄漏方向错误，已废）。
var exportKinds = map[string]bool{
	"user_prompt":        true,
	"assistant_response": true,
}

// exportable 白名单判定：kind 命中且非 hidden 才可导出。
func (m *msgData) exportable() bool {
	return m.Semantics != nil && exportKinds[m.Semantics.Kind] &&
		m.Semantics.UIVisibility != "hidden"
}

// partData part.data 自由 JSON 的窄提取。
type partData struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Tool  string `json:"tool"`
	State *struct {
		Status string         `json:"status"`
		Input  map[string]any `json:"input"`
		Output any            `json:"output"`
	} `json:"state"`
}

// appendBlock 按 part.type 分派为内容块；step-start/step-finish/timeline
// 及未知类型跳过（fail-open）。
func (p *partData) appendBlock(turn *Turn, toolLimit int) {
	switch p.Type {
	case "text":
		t := strings.TrimRight(p.Text, " \t\r\n")
		if strings.TrimSpace(t) == "" {
			return
		}
		turn.Blocks = append(turn.Blocks, TextBlock{Text: t})
	case "reasoning":
		t := strings.TrimSpace(p.Text)
		if t == "" {
			return
		}
		turn.Blocks = append(turn.Blocks, ReasoningBlock{Text: t})
	case "tool":
		name := p.Tool
		if name == "" {
			name = "?"
		}
		tb := ToolBlock{Tool: name}
		if p.State == nil {
			turn.Blocks = append(turn.Blocks, tb)
			return
		}
		tb.Desc = firstString(p.State.Input, "description", "prompt", "file_path")
		tb.Command = firstString(p.State.Input, "command")
		out := ""
		if p.State.Output != nil {
			if s, ok := p.State.Output.(string); ok {
				out = s
			} else if b, err := json.Marshal(p.State.Output); err == nil {
				out = string(b) // 非字符串输出（对象/数组）回 JSON 形态
			}
		}
		tb.Output, tb.Truncated = truncateRunes(out, toolLimit)
		turn.Blocks = append(turn.Blocks, tb)
	}
}

// firstString 依次取 input 中首个非空字符串字段（desc 摘要/command 提取）。
func firstString(input map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := input[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// truncateRunes 按 rune 数截断并附截断注（探针同款文案，N=原始全长）；
// 未超限或 limit≤0（不限）原样返回。
func truncateRunes(s string, limit int) (string, bool) {
	if limit <= 0 {
		return s, false
	}
	r := []rune(s)
	if len(r) <= limit {
		return s, false
	}
	return string(r[:limit]) + fmt.Sprintf("\n…(截断，共 %d 字符)", len(r)), true
}

// likeEscape LIKE 通配符按字面转义（ESCAPE '\'）。
func likeEscape(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func likePrefix(s string) string   { return likeEscape(s) + "%" }
func likeContains(s string) string { return "%" + likeEscape(s) + "%" }

// openRO 只读打开 ZCode 会话库（RoDSN：mode=ro + busy_timeout，绝不写）。
func openRO(dbPath string) (*sql.DB, error) {
	return sql.Open("sqlite", analyze.RoDSN(dbPath))
}
