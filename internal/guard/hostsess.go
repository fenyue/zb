// 宿主会话事件留痕与判定（2026-11-16，宿主子会话围栏待遇）：
// CreateSession/RenameSession 的 PostToolUse 留痕落数据根
// host-subsessions.jsonl，供两处消费——①IsHostSubsession：宿主编排子会话
// 在 guard 白名单链失去 allow_paths 豁免（父会话 parent_id 为空，ZCode db
// 查不到子会话身份，IsSubagent 判不了，只能靠事件留痕）；②zb audit-sessions
// 规范命名核查。全部 IO 失败 fail-open（判定面按非宿主、审计面降级空清单）。
package guard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// hostSessionsFile 数据根下的宿主会话事件文件；行=单条 HostEvent JSON。
const hostSessionsFile = "host-subsessions.jsonl"

// hostEventTTL 事件行保留期：AppendHostEvent 写前惰性清理超龄行（超龄行对
// 判定/核查均已无意义——guard 判定只看当前会话、audit 默认只看 7 天——清理
// 只防文件膨胀）。
const hostEventTTL = 30 * 24 * time.Hour

// HostEvent 单行事件记录；字段序即 JSON 输出序（契约固定，新增字段尾加禁
// 插中间）。Ts 由 json.Marshal 按 RFC3339（Nano）带本地时区偏移输出、
// Unmarshal 往返。
type HostEvent struct {
	Ts        time.Time `json:"ts"`
	Event     string    `json:"event"` // "create" | "rename"
	SessionID string    `json:"session_id"`
	Extra     string    `json:"extra"` // create=prompt 首行截 80 rune；rename=title
}

// hostSessionsPath 事件文件路径（dataRoot 为空=无法定位，调用方判空）。
func hostSessionsPath(dataRoot string) string {
	return filepath.Join(dataRoot, hostSessionsFile)
}

// AppendHostEvent 追加一条宿主会话事件：读写全程持同目录 O_EXCL 锁（并发
// 安全，详见函数内注释）；锁内读全文件丢弃 ts 距今 >30 天的行（坏行同弃——
// 无法核验年龄即视为陈旧，保守收敛），有丢弃则整文件重写（CreateTemp 唯一
// 临时名+rename 原子替换），无丢弃纯追加（O_APPEND 单行写，常态路径）；
// 抢锁失败降级无锁纯追加兜底（宁可不清理不可丢行）。dataRoot 空返回错误
// （调用方 fail-open：posttool 只 stderr 一行）。
func AppendHostEvent(dataRoot, event, sessionID, extra string) error {
	if strings.TrimSpace(dataRoot) == "" {
		return os.ErrInvalid
	}
	ev := HostEvent{Ts: time.Now(), Event: event, SessionID: sessionID, Extra: extra}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataRoot, 0o755); err != nil {
		return err
	}
	path := hostSessionsPath(dataRoot)
	// 读写全程持锁（2026-11-16 审计 P1-1）：重写与纯追加共用同一把 O_EXCL
	// 锁——若仅重写加锁，「无丢弃判纯追加」的锁外读会与持锁者 rename 竞态
	// （读者判 dropped=false 后无锁追加，持锁者锁内 load 早于该追加、rename
	// 晚于它 → 追加行被整文件覆盖抹掉；24 并发实测丢 1 行）。锁内 load 后
	// 决策重写或追加，与一切并发写互斥；有丢弃=整文件重写（清理，rename 覆盖
	// 已存在文件，Windows 走 MoveFileEx REPLACE_EXISTING），无=O_APPEND 追加。
	unlock, lerr := lockHostRewrite(filepath.Join(dataRoot, hostSessionsFile+".lock"))
	if lerr == nil {
		defer unlock()
		kept, dropped := loadHostEvents(path, time.Now())
		if !dropped {
			return appendHostLine(path, append(b, '\n'))
		}
		kept = append(kept, ev)
		var sb strings.Builder
		for _, e := range kept {
			jb, merr := json.Marshal(e)
			if merr != nil {
				continue
			}
			sb.Write(jb)
			sb.WriteByte('\n')
		}
		tf, err := os.CreateTemp(dataRoot, hostSessionsFile+".tmp")
		if err != nil {
			return err
		}
		tmp := tf.Name()
		_, werr := tf.WriteString(sb.String())
		cerr := tf.Close()
		if werr != nil || cerr != nil {
			os.Remove(tmp)
			if werr != nil {
				return werr
			}
			return cerr
		}
		defer os.Remove(tmp) // rename 成功后为 no-op；失败时防残留
		return os.Rename(tmp, path)
	}
	// 抢锁失败（~2s 超时/文件系统错）兜底降级：无锁纯追加，本事件必须落盘
	// ——宁可不清理不可丢 create 行（fail-open 语义）。
	return appendHostLine(path, append(b, '\n'))
}

// lockHostRewrite 抢重写互斥锁（O_CREATE|O_EXCL 独占创建锁文件）：抢不到
// 50ms 间隔重试至 ~2s；锁文件 mtime 超 10s 视为持锁进程崩溃残留（正常持锁
// 毫秒级，2s 等待窗远小于 10s 不会误伤活锁），删后重抢。抢到返回删锁的解锁
// 函数；~2s 超时或文件系统错（目录不可写等）返回错误——调用方降级纯追加，
// 不吞原事件。
func lockHostRewrite(lockPath string) (func(), error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			if cerr := f.Close(); cerr != nil {
				os.Remove(lockPath) // Close 败=锁态不可靠：清场降级
				return nil, cerr
			}
			return func() { os.Remove(lockPath) }, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if fi, serr := os.Stat(lockPath); serr == nil && time.Since(fi.ModTime()) > 10*time.Second {
			os.Remove(lockPath) // 死锁接管：删残留锁立即重抢
			continue
		}
		if time.Now().After(deadline) {
			return nil, os.ErrDeadlineExceeded
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// appendHostLine 纯追加单行（O_APPEND 多进程追加原子）：Close 错与 Write 错
// 一视同仁上抛（2026-11-16 审计 P2-4——缓冲未刷成功即数据可能未落盘，吞
// Close 错等于假成功）。
func appendHostLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(line)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// loadHostEvents 读全部事件行；dropped=本次读出中已丢弃行数（超龄/坏行）。
// 文件缺失返回 (nil, false)——首写走纯追加路径，不算丢弃。
func loadHostEvents(path string, now time.Time) (events []HostEvent, dropped bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	for _, ln := range strings.Split(string(data), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var e HostEvent
		if err := json.Unmarshal([]byte(ln), &e); err != nil {
			dropped = true // 坏行无法核验年龄：同超龄行清理
			continue
		}
		if now.Sub(e.Ts) > hostEventTTL {
			dropped = true
			continue
		}
		events = append(events, e)
	}
	return events, dropped
}

// IsHostSubsession 报告 sessionID 是否宿主编排子会话（任一 event=create 行
// 命中；rename 行不参与——改名不改会话身份）。空 id/文件缺失/任何 IO 错一律
// false——fail-open 按非宿主处理（误判主会话最坏多一次 ask，不误伤工作流，
// 同 IsSubagent 温和口径）。
func IsHostSubsession(dataRoot, sessionID string) bool {
	if strings.TrimSpace(dataRoot) == "" || strings.TrimSpace(sessionID) == "" {
		return false
	}
	events, _ := loadHostEvents(hostSessionsPath(dataRoot), time.Now())
	for _, e := range events {
		if e.Event == "create" && e.SessionID == sessionID {
			return true
		}
	}
	return false
}

// LoadHostEvents 读全部有效事件行（zb audit-sessions 数据源）：文件缺失返回
// 空切片+nil（调用方按 len==0 打印「无记录」）；坏行跳过（审计面容错）；
// 其他 IO 错误原样上抛。
func LoadHostEvents(dataRoot string) ([]HostEvent, error) {
	if strings.TrimSpace(dataRoot) == "" {
		return nil, os.ErrInvalid
	}
	data, err := os.ReadFile(hostSessionsPath(dataRoot))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var events []HostEvent
	for _, ln := range strings.Split(string(data), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		var e HostEvent
		if err := json.Unmarshal([]byte(ln), &e); err != nil {
			continue
		}
		events = append(events, e)
	}
	return events, nil
}
