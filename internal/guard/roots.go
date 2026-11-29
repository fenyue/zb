// roots.go：会话根锚定（S1）。
// ${ZCODE_PROJECT_DIR} 展开值可能跟随 Bash cd 漂移（历史多次同型事件），
// guard 按会话首见固化 --dir 为基线，后续漂移不改基线。三条回退路径（无
// --session / session 字面量未展开 / 状态文件坏）全部退到调用方现行为
// （fail-open，领域致命项 2/6）。

package guard

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RootsFile 锚定状态文件名（单一事实源，与 guard-hits.jsonl 同放数据根）；
// cmd/zb guardRun 与 ops compressGuardRoots 两端引用，禁再内联字面量。
const RootsFile = "guard-roots.jsonl"

// rootRecord 单行锚定记录。追加式 O_APPEND 单行 JSONL——与 hits.go 同模式
// （领域致命项 3：禁读改写全量覆盖，并发多进程首见会互踩丢锚）；并发首见
// 各 append 一行，读取取最后匹配行（last-match-wins）。同 session 双行
// 分叉仅在 tmpclean 压缩 rename 窗口内 ReadFile 失败误判无锚后以漂移值
// 重锚的极端形态可达——此时读到漂移值=退化为修复前行为，fail-safe 方向，
// 计划文件残留风险已文档化，不设锁。
type rootRecord struct {
	Ts      string `json:"ts"`
	Session string `json:"session"`
	Root    string `json:"root"`
}

// sessionUnusable 报告 session 值不可信：TrimSpace 后空，或含 "${"/"}"
// （模板未展开形态——ZCode 对未定义变量的展开行为未核验，禁信任上游
// 展开成功，领域致命项 6）。
func sessionUnusable(session string) bool {
	if strings.TrimSpace(session) == "" {
		return true
	}
	return strings.Contains(session, "${") || strings.Contains(session, "}")
}

// AnchorSessionRoot 返回 session 的锚定基线。
// session 无效（空/含 "${"/含 "}"）或 dir 空 → 原样返回 dir（调用方走
// 现行为）；有锚 → 返回锚定 root（扫最后一条 session 匹配行）；无锚 →
// append 首见行后返回 dir；任何读写错误静默 fail-open 返回 dir。
// 读取每 guard 进程一次（与 LoadRules 同级开销，微秒级，性能红线）。
func AnchorSessionRoot(rootsPath, session, dir string, now time.Time) string {
	if sessionUnusable(session) || strings.TrimSpace(dir) == "" {
		return dir
	}
	sid := strings.TrimSpace(session)
	if b, err := os.ReadFile(rootsPath); err == nil {
		anchored := ""
		for _, line := range bytes.Split(b, []byte{'\n'}) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			var rec rootRecord
			if json.Unmarshal(line, &rec) != nil {
				continue // 坏行跳过（fail-open；tmpclean 压缩路径负责清）
			}
			if rec.Session == sid && rec.Root != "" {
				anchored = rec.Root // 取最后一条匹配行（并发首见多行时值必相同）
			}
		}
		if anchored != "" {
			return anchored
		}
	}
	// 无锚：追加首见行。MkdirAll 静默补目录（与 RecordHit 同策：新机首次
	// hook 先于 install 预建数据根）；写失败静默 fail-open 返回 dir。
	b, err := json.Marshal(rootRecord{Ts: now.Format(time.RFC3339), Session: sid, Root: dir})
	if err != nil {
		return dir
	}
	_ = os.MkdirAll(filepath.Dir(rootsPath), 0o755)
	f, err := os.OpenFile(rootsPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return dir
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
	return dir
}
