// hintdedup.go：hint 按会话去重状态（M3，2026-12-18）。hint 是 hook 附在
// 工具响应上的提醒文本，无去重时同会话同一条每周可重复注入上千次——每
// 会话每条 hint 最多发射 2 次，之后静默。状态落数据根下 hint-seen.json
// 小文件（与 guard-hits.jsonl 同级；与 delivery hint 的 hint-state.json
// 无关，命名错开防混用）：读写全 fail-open（任何打开/解析/写错误按「未
// 去重」照常发射，绝不阻塞 hint 或 hook 主流程）；有界（条目上限 512，
// 超限丢 last_seen 最旧）+ 单条 7 天过期（写入时顺带清理）；并发 hook 起
// 多进程用「读-改-写+同目录临时文件原子替换」，不做文件锁——并发竞态可
// 整批超发（实测 6 并发 6/6 全发，状态计数只记 1~2），方向=宁多勿漏，由
// fail-open 语义兜底；要精确计数需文件锁，代价不值。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"zb/internal/guard"
)

const (
	// hintSeenFile 状态文件名（数据根下）。
	hintSeenFile = "hint-seen.json"
	// hintSeenMaxEmit 每会话每条 hint 的发射次数上限（此后抑制）。
	hintSeenMaxEmit = 2
	// hintSeenMaxEntries 状态条目上限：(session,hint) 键总数，超限丢最旧。
	hintSeenMaxEntries = 512
	// hintSeenTTL 单条过期时长：7 天未发射即清（写入时顺带清理）。
	hintSeenTTL = 7 * 24 * time.Hour
	// hintSeenKeySep 键内分隔符（ASCII 单元分隔符）：session_id 是 UUID/
	// 哈希形态不会出现控制字符，避开 "|" 等常见字面量防键歧义。
	hintSeenKeySep = "\x1f"
)

// hintSeenEntry 单条 (session,hint) 发射计数；last_seen（RFC3339）是过期
// 与淘汰的唯一基准（抑制不刷新它——TTL 从最近一次发射起算）。
type hintSeenEntry struct {
	Count    int    `json:"count"`
	LastSeen string `json:"last_seen"`
}

// hintSeenState 全量状态；entries 键 = session_id + sep + hint ID。
type hintSeenState struct {
	Entries map[string]hintSeenEntry `json:"entries"`
}

// hintSeenPath 状态文件路径（dataRoot=数据根，hintRun 已做 Dir 换算）。
func hintSeenPath(dataRoot string) string {
	return filepath.Join(dataRoot, hintSeenFile)
}

// loadHintSeen 读状态：文件不存在=空状态常态；任何解析错误→空状态
// （fail-open：按未去重处理，写回时自愈覆盖）。
func loadHintSeen(path string) hintSeenState {
	empty := hintSeenState{Entries: map[string]hintSeenEntry{}}
	b, err := os.ReadFile(path)
	if err != nil {
		return empty
	}
	var st hintSeenState
	if err := json.Unmarshal(b, &st); err != nil {
		return empty
	}
	if st.Entries == nil {
		st.Entries = map[string]hintSeenEntry{}
	}
	return st
}

// hintSeenExpired 单条是否过期（last_seen 解析失败视同陈旧，防御畸形）。
func hintSeenExpired(e hintSeenEntry) bool {
	ts, err := time.Parse(time.RFC3339, e.LastSeen)
	return err != nil || time.Since(ts) > hintSeenTTL
}

// saveHintSeen 原子写状态：先清理（过期条目删除+超限丢最旧），再经同目录
// 临时文件+rename 替换（并发进程各用各的临时名，rename 原子；无文件锁）。
// 任何错误显式返回，由调用方决定是否忽略（hint 出口恒忽略=fail-open）。
func saveHintSeen(path string, st hintSeenState) error {
	// 过期清理：写入时顺带清（读侧 hintAllowEmit 对目标键独立判过期，
	// 抑制路径不落盘也不残留脏条目）。
	for k, e := range st.Entries {
		if hintSeenExpired(e) {
			delete(st.Entries, k)
		}
	}
	// 有界：超上限丢 last_seen 最旧（解析失败=零值时间=最旧优先淘汰）。
	if len(st.Entries) > hintSeenMaxEntries {
		seenAt := func(e hintSeenEntry) time.Time {
			ts, err := time.Parse(time.RFC3339, e.LastSeen)
			if err != nil {
				return time.Time{}
			}
			return ts
		}
		keys := make([]string, 0, len(st.Entries))
		for k := range st.Entries {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			return seenAt(st.Entries[keys[i]]).Before(seenAt(st.Entries[keys[j]]))
		})
		for _, k := range keys[:len(st.Entries)-hintSeenMaxEntries] {
			delete(st.Entries, k)
		}
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "hint-seen-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// hintDedupKey 单条 hint 的去重身份键：ID + 规则指纹（Signature/Context/
// On/Tool 短哈希）。同 ID 的两条不同规则（种子/用户自定义撞 ID）各有独立
// 发射额度，不再互相吞掉计数（tester 2026-12-18 F4：A 发 2 次后 B 永静默）。
// 各字段先各自 sha256 再喂外层哈希（定长分帧）：字段内嵌分隔符时不同
// 组合不会拼出同一串（tester 2027-01-02 P3-2）。
func hintDedupKey(h guard.Hint) string {
	hsh := sha256.New()
	for _, f := range []string{h.Signature, h.Context, h.On, h.Tool} {
		s := sha256.Sum256([]byte(f))
		hsh.Write(s[:])
	}
	return h.ID + hintSeenKeySep + hex.EncodeToString(hsh.Sum(nil)[:4])
}

// hintAllowEmit 去重门：true=本次应发射（状态计数+1 落盘）；false=已达
// 上限应静默。hintKey 传 hintDedupKey(h)（含规则指纹，同 ID 双规则不互吞）。
// 读侧任何错误按空状态（发射）；写侧失败不回滚已放行的发射决策
// （fail-open：宁可多发射，禁漏注入）。
func hintAllowEmit(path, sessionID, hintKey string) bool {
	st := loadHintSeen(path)
	key := sessionID + hintSeenKeySep + hintKey
	// 未过期且已达上限→抑制；过期条目不抑制（重置计数，落盘时顺带清理）。
	if e, ok := st.Entries[key]; ok && !hintSeenExpired(e) && e.Count >= hintSeenMaxEmit {
		return false
	}
	e := st.Entries[key]
	if hintSeenExpired(e) {
		e.Count = 0 // 过期重置：重新从 1 起算，复用陈旧计数会永压上限
	}
	e.Count++
	e.LastSeen = time.Now().Format(time.RFC3339)
	st.Entries[key] = e
	_ = saveHintSeen(path, st) // 写失败=下次按未去重照常发射（fail-open）
	return true
}
