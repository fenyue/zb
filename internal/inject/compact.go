// compact.go：SessionStart(compact) 的减量注入（领域致命项 6）。压缩后
// 客户端以 source=compact 重跑 inject；此时只给「续接点指针」短句，不再
// 重复灌 lessons/knowledge 块（否则每压缩一次就重复一遍）。
package inject

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zb/internal/ledger"
)

// CompactMaxChars 是续接点短句的字数上限（≤200 字，任务书硬约束）。
const CompactMaxChars = 200

// SessionStartSource 从 SessionStart hook stdin JSON 提取 source；缺失/
// 空输入/非 JSON 返回 ""（调用方回退 start 语义，fail-open）。
func SessionStartSource(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var ev struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return ""
	}
	return strings.TrimSpace(ev.Source)
}

// CompactPointer 生成压缩后的续接点指针短句（≤CompactMaxChars 字）：
// 指向 dir/task 下 mtime 最新计划文件的「进度」「交接」节。无计划文件时
// 给通用短句——两种情况都不注入库内容。
func CompactPointer(dir string) string {
	msg := "上下文已压缩：task/ 下暂无计划文件，先确认上一步进度与下一步再继续。"
	if dir != "" {
		if p := newestPlanPath(dir); p != "" {
			msg = fmt.Sprintf("上下文已压缩：先读 task/%s 的「进度」「交接」节确认做到哪、下一步是什么，再继续。",
				filepath.Base(p))
		}
	}
	return truncateRunes(msg, CompactMaxChars)
}

// newestPlanPath 返回 dir/task 下 mtime 最新、非 _ 开头（模板/归档除外）
// 的 .md 计划文件；无则空串。
func newestPlanPath(dir string) string {
	matches, err := filepath.Glob(filepath.Join(dir, "task", "*.md"))
	if err != nil {
		return ""
	}
	best := ""
	var bestMod int64
	for _, p := range matches {
		if strings.HasPrefix(filepath.Base(p), "_") {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		if m := fi.ModTime().UnixNano(); best == "" || m > bestMod {
			best, bestMod = p, m
		}
	}
	return best
}

// truncateRunes 按字符（非字节）截断，防多字节内容超限。
func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

// ---- M2 续接链（2026-11-16，task/2026-11-16-台账续接入库设计.md 读路径）----

// SessionStartSessionID 从 SessionStart stdin JSON 提取 session_id（snake_
// case 优先 camelCase 兜底——cmd/zb/hookstop.go 双形态键同款；缺失/非
// JSON/空返回 ""，调用方以 anon 语义兜底）。
func SessionStartSessionID(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var ev struct {
		SessionID      string `json:"session_id"`
		SessionIDCamel string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &ev); err != nil {
		return ""
	}
	if ev.SessionID != "" {
		return ev.SessionID
	}
	return ev.SessionIDCamel
}

// compactMaxLines compact 注入全文行数硬上限（设计验收 3：≤15 行）。
const compactMaxLines = 15

// CompactCheckpoint compact 源注入文本（M2 续接链升级）：①先尽力写一条
// compact 机械 checkpoint（短锁窗+分钟 dedup 键，fail-open——库不存在/
// 锁占用/任何失败静默，写不进不影响输出）；②优先渲染台账库最新 checkpoint
// 全文（Parsed 优先，仅 Raw 注原文+「payload 版本未知」注；≤15 行截断）。
// db 文件不存在/打开失败/查无 → 回落 CompactPointer 文件指针形态——严禁
// 为注入新建 db（OpenExisting 判存+只读面，绝不触发建库 DDL）。
func CompactCheckpoint(dataDir, dir, session string, warn io.Writer) string {
	recordCompactCheckpoint(dataDir, dir, session, warn)
	if row := LatestForInject(dataDir, dir); row != nil {
		if s := CheckpointFull(row); s != "" {
			return s
		}
	}
	return CompactPointer(dir)
}

// recordCompactCheckpoint compact 机械态落库（设计写路径 3）：Kind=compact、
// Narrative 空，dedup=CompactDedupKey(session, now) 同分钟收敛，短锁窗
// WriteCheckpointHook。全 fail-open：panic recover 兜底，失败 stderr 一行+
// meta 失败计数（写不进就算了）。
func recordCompactCheckpoint(dataDir, dir, session string, warn io.Writer) {
	defer func() {
		if recover() != nil {
			warnLine(warn, "zb inject: compact checkpoint 落库异常（fail-open）")
		}
	}()
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(dir) == "" {
		return
	}
	st, err := ledger.OpenExisting(dataDir, dir)
	if errors.Is(err, os.ErrNotExist) {
		return // 未建库=零副作用（posttool「未建库静默」同款）
	}
	if err != nil {
		warnLine(warn, "zb inject: 台账库打开失败（fail-open）: "+err.Error())
		return
	}
	defer st.Close()
	now := time.Now()
	cp := ledger.Checkpoint{Kind: "compact", SessionID: session, Ts: now}
	if err := st.WriteCheckpointHook(cp, ledger.CompactDedupKey(session, now)); err != nil {
		warnLine(warn, "zb inject: compact checkpoint 写入放弃（fail-open）: "+err.Error())
		_ = st.NoteCheckpointWriteFailure() // doctor 失败计数面
	}
}

// LatestForInject 最新续接点只读面（SessionStart 普通路径尾段+compact 渲染
// 共用）：db 文件存在才打开（os.Stat 短路——严禁为注入新建 db），坏库/
// 查无/任何异常 → nil（fail-open：续接链回落纯文件指针形态）。recover 兜
// 底 sqlite 转译层 panic，保 stdout 严格单行 JSON 契约。
func LatestForInject(dataDir, dir string) (row *ledger.CheckpointRow) {
	defer func() {
		if recover() != nil {
			row = nil
		}
	}()
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(dir) == "" {
		return nil
	}
	dbPath := ledger.DBPath(dataDir, dir)
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	r, err := ledger.ReadLatestCheckpoint(dbPath)
	if err != nil {
		return nil
	}
	return r
}

// CheckpointFull 最新续接点全文注入段（compact 源）：v1 Parsed 渲染为元
// 信息+叙事尾 10 行+git+计划；仅 Raw（未知 payload 版本/坏 payload）降级
// 原文+「payload 版本未知」注（不炸不丢）；总行数 ≤15 硬截断。ts 取 UTC
// 定形（金样跨机确定性）。row 为 nil 或仅头行返回 ""（调用方回落文件
// 指针）。纯函数零 IO——金样测试锚点。
func CheckpointFull(row *ledger.CheckpointRow) string {
	if row == nil {
		return ""
	}
	var lines []string
	if row.Parsed != nil {
		p := row.Parsed
		lines = append(lines, "# 续接点（台账库最新；注入≠已读，先按此恢复上下文）")
		lines = append(lines, fmt.Sprintf("#%d %s kind=%s",
			row.Seq, p.Ts.UTC().Format("2006-01-02 15:04"), p.Kind))
		if p.Narrative != "" {
			lines = append(lines, cpLines(p.Narrative, 10)...)
		}
		if p.GitHead != "" {
			lines = append(lines, fmt.Sprintf("git: %s（脏文件 %d）", head8(p.GitHead), p.Dirty))
		}
		if p.PlanPath != "" {
			lines = append(lines, "计划: "+filepath.Base(p.PlanPath))
		}
	} else {
		lines = append(lines, "# 续接点（台账库最新；payload 版本未知，原文如下；注入≠已读）")
		lines = append(lines, row.Raw)
	}
	if len(lines) <= 1 {
		return ""
	}
	return strings.Join(capLines(lines, compactMaxLines), "\n")
}

// cpLines 按行切（CRLF 归一）并取尾部 ≤n 行（注入尾部=最新进度）。
func cpLines(s string, n int) []string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// capLines 总行数硬截断（≤limit，注入预算纪律）。
func capLines(lines []string, limit int) []string {
	if len(lines) > limit {
		return lines[len(lines)-limit:]
	}
	return lines
}

// head8 sha 前 8 位（注入短形与 dedup 键形态约定；不足原样）。
func head8(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// warnLine stderr 一行（warn 为 nil 时静默——测试注入 io.Discard 口径）。
func warnLine(warn io.Writer, msg string) {
	if warn != nil {
		fmt.Fprintln(warn, msg)
	}
}
