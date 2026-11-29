// suggest.go：tune 任务结构化建议（内容+状态双文件）读写闭环。
// 内容文件 pending/tune-suggest-<date>.json 由 headless agent 按
// promptTune 契约产出（纯建议内容，无 status）；状态文件
// pending/tune-status-<date>.json 只由本包写入（{id:status} 映射，页面
// 采纳/忽略按钮的唯一落点）。双文件分离保证同日重跑 tune 只覆盖内容、
// 用户已流转状态永不丢（代码保证优于 prompt 契约）。命名必须 tune-
// suggest-/tune-status- 前缀：collectTunePending 只收 integrate-<date>.md
// （前缀+扩展双闸），两文件均不被误收为 tune 任务输入（防自引用）。
package ops

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// suggestMu 串行化状态文件的读-改-写全临界区：双 POST 并发（同日不同 id）
// 时，无锁下 Windows 的 rename 目标竞争会 500 "Access is denied"，或两个
// 都 200 但败者以旧内容覆盖胜者（静默丢更新）。SaveConfig 同通道理论竞态
// 本次不动（schedule 写频极低，历史无事故；如需同款治理另开任务）。
var suggestMu sync.Mutex

// implLockMu 串行化 impl 锁文件的检查+创建（两步必须原子——并发 POST 下
// 双双通过"锁不存在"检查=双拉起）。锁内容="<RFC3339> <token>"：ts 判
// TTL，token 是本次占锁的唯一凭据（删除按归属校验——A 跑超 15min 锁陈化
// 被 B 覆盖后，A 退出 defer 不得误删 B 的锁再放 C 进来双跑）。存在且
// <ImplLockTTL=在跑（新 accepted 只入队），>TTL 陈锁覆盖（崩溃残留兜底，
// 禁永久死锁——领域致命项 8）；内容不可解析视同陈锁。
const ImplLockTTL = 15 * time.Minute

var (
	implLockMu  sync.Mutex
	implLockSeq int64 // token 唯一序号（同 now 两次占锁也互异）
)

// implLockPath 是锁文件路径（pending/tune-impl.lock）。
func implLockPath(d Dirs) string { return filepath.Join(d.Pending, "tune-impl.lock") }

// parseImplLock 解析锁内容；旧格式（纯 RFC3339 无 token）/坏内容=不 ok
// （视同陈锁，升级残留 15min 内自然过期或被覆盖）。
func parseImplLock(raw []byte) (ts time.Time, token string, ok bool) {
	parts := strings.Fields(strings.TrimSpace(string(raw)))
	if len(parts) != 2 {
		return
	}
	t, err := time.Parse(time.RFC3339, parts[0])
	if err != nil {
		return
	}
	return t, parts[1], true
}

// TryAcquireImplLock 尝试占锁：已持且未过期=失败（在跑）；无锁/陈锁
// （含内容坏）=写入时刻+新 token。返回 (token, true)=占锁成功（token 是
// Release/Refresh 的归属凭据，调用方必须持有到进程退出）。
func TryAcquireImplLock(d Dirs, now time.Time) (string, bool) {
	implLockMu.Lock()
	defer implLockMu.Unlock()
	if raw, err := os.ReadFile(implLockPath(d)); err == nil {
		if ts, _, ok := parseImplLock(raw); ok && now.Sub(ts) < ImplLockTTL {
			return "", false
		}
		// 陈锁（超时/内容坏/旧格式）覆盖——上次 impl 崩溃未释放的兜底。
	}
	token := fmt.Sprintf("%d-%d", now.UnixNano(), atomic.AddInt64(&implLockSeq, 1))
	if err := atomicWrite(implLockPath(d), []byte(now.Format(time.RFC3339)+" "+token), 0o644); err != nil {
		return "", false // 写失败不拉起（fail-closed：宁可不跑不可双跑）
	}
	return token, true
}

// RefreshImplLock 续期本人锁（链式补拉每轮 exec 前调用——长任务全程持锁，
// 防锁陈化被新拉起覆盖）；他人锁/无锁/坏锁一律不动（无归属不写）。
func RefreshImplLock(d Dirs, token string, now time.Time) {
	implLockMu.Lock()
	defer implLockMu.Unlock()
	raw, err := os.ReadFile(implLockPath(d))
	if err != nil {
		return
	}
	if _, tok, ok := parseImplLock(raw); !ok || tok != token {
		return
	}
	_ = atomicWrite(implLockPath(d), []byte(now.Format(time.RFC3339)+" "+token), 0o644)
}

// ReleaseImplLock 删除锁（impl agent 返回后 defer 调用——进程退出即释放）。
// 归属校验：仅锁内 token 与本人一致才删（防误删覆盖者的新锁=blocker
// 场景 A 退出删 B 锁放 C 双跑）；他人锁/无锁=不删不报错。
func ReleaseImplLock(d Dirs, token string) {
	implLockMu.Lock()
	defer implLockMu.Unlock()
	raw, err := os.ReadFile(implLockPath(d))
	if err != nil {
		return // 无锁（已被覆盖后释放）=无事可做
	}
	if _, tok, ok := parseImplLock(raw); !ok || tok != token {
		return // 他人锁/坏锁不动
	}
	if err := os.Remove(implLockPath(d)); err != nil && !os.IsNotExist(err) {
		// 删失败只剩陈锁覆盖兜底（15min 后自动可拉起），不 panic。
		_ = err
	}
}

// ImplRunning 报告 impl 任务是否在跑（锁存在且未过期）——GET 建议列表
// 顶层 impl_running 的数据源（前端「处理中」徽标）。
func ImplRunning(d Dirs, now time.Time) bool {
	implLockMu.Lock()
	defer implLockMu.Unlock()
	raw, err := os.ReadFile(implLockPath(d))
	if err != nil {
		return false
	}
	ts, _, ok := parseImplLock(raw)
	return ok && now.Sub(ts) < ImplLockTTL
}

// AcceptedPendingIDs 列状态文件中仍是 accepted（无终态）的待办 id
// （字典序稳定——runs 残留清单与链式补拉复查共用；读失败/坏文件=空，
// 调用方按"无残留"处理）。
func AcceptedPendingIDs(d Dirs, date string) []string {
	raw, err := os.ReadFile(SuggestStatusPath(d, date))
	if err != nil {
		return nil
	}
	m, err := parseSuggestStatus(raw)
	if err != nil {
		return nil
	}
	var ids []string
	for id, rec := range m {
		if rec.Status == SuggestAccepted {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// TuneSuggestItem 是单条建议；Status/Reason 由 Load 时从状态文件合并注入
// （缺省 proposed）——内容文件本身不含该字段（headless 契约）。Reason 是
// 终态理由（skipped 为何跳过/implemented 改动摘要，impl 任务回写）。
type TuneSuggestItem struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Level      string `json:"level"` // 高|中|低
	Category   string `json:"category"`
	Evidence   string `json:"evidence"`
	Suggestion string `json:"suggestion"`
	Status     string `json:"status"`           // proposed|accepted|ignored|implemented|skipped（合并注入）
	Reason     string `json:"reason,omitempty"` // 终态理由（implemented/skipped）
	TS         string `json:"ts"`
	// Hits 是 stale-lesson 建议（tune lessons 陈旧检测，2026-11-16）的命中
	// 明细，其余 category 恒 nil。形态选择：加 omitempty 字段而非新文件/新
	// 顶层 struct——前端对未知 JSON 字段忽略（/review 渲染零破坏），采纳路由
	// 按 Category 门控（applyAgentRuleSuggest 只认 agent-rule），stale-lesson
	// 天然只走人工终审（待审制：只产建议绝不自动删）。
	Hits []StaleLessonHit `json:"hits,omitempty"`
}

// TuneSuggest 是单个日期的建议文件形状（与 headless 产物 JSON 一致）。
type TuneSuggest struct {
	Date  string            `json:"date"`
	Items []TuneSuggestItem `json:"items"`
}

// 建议 status 合法枚举：用户流转态（proposed 初始/accepted 采纳/ignored
// 忽略——页面按钮写入）与 impl 终态（implemented 已实现/skipped 跳过——
// headless 实现任务回写）。
const (
	SuggestProposed    = "proposed"
	SuggestAccepted    = "accepted"
	SuggestIgnored     = "ignored"
	SuggestImplemented = "implemented"
	SuggestSkipped     = "skipped"
)

// ValidSuggestStatus 报告 status 是否合法枚举值（全 5 态；解析/合并层用）。
func ValidSuggestStatus(s string) bool {
	return s == SuggestProposed || s == SuggestAccepted || s == SuggestIgnored ||
		s == SuggestImplemented || s == SuggestSkipped
}

// ValidSuggestUserStatus 报告 status 是否页面按钮可写的流转态（POST 入口
// 校验——终态只准 impl 任务经状态文件回写，防用户侧伪造终态）。
func ValidSuggestUserStatus(s string) bool {
	return s == SuggestAccepted || s == SuggestIgnored
}

// SuggestStatusRec 是状态文件的单条值（D2c 升级结构）；旧格式值为纯
// 字符串（{"id":"accepted"}）由 parseSuggestStatus 容错解析（视为无
// reason/ts）。
type SuggestStatusRec struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	TS     string `json:"ts,omitempty"`
}

// suggestDateRe 是日期严格格式（防穿越：先验后拼路径，同 httpapi dateRe
// 纪律——date 内不可能再含分隔符或 ..）。suggestNameRe/suggestStatusNameRe
// 是目录扫描与读写两侧的文件名契约（与 suggestFileName 互为镜像）。
var (
	suggestDateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	suggestNameRe     = regexp.MustCompile(`^tune-suggest-(\d{4}-\d{2}-\d{2})\.json$`)
	suggestStatusName = "tune-status-%s.json"
)

// suggestFileName 是建议内容文件名（date 已过正则校验）。
func suggestFileName(date string) string { return "tune-suggest-" + date + ".json" }

// 建议/建议项缺失的哨兵错误（调用方映射 404）。
var (
	ErrSuggestNotFound     = errors.New("该日期无建议文件")
	ErrSuggestItemNotFound = errors.New("建议项不存在")
)

// SuggestPath 是 <date> 建议内容文件的完整路径；SuggestStatusPath 是
// <date> 状态文件路径（RunImpl 拼 prompt 用；date 由调用方保证格式——
// runner 侧恒 Format 产物/handler 侧已过 dateRe）。
func SuggestPath(d Dirs, date string) string {
	return filepath.Join(d.Pending, suggestFileName(date))
}

func SuggestStatusPath(d Dirs, date string) string {
	return filepath.Join(d.Pending, fmt.Sprintf(suggestStatusName, date))
}

// LoadTuneSuggests 列 pending/ 下全部建议内容文件（date 降序——最新在
// 前，前端按报告日期对齐取用），并合并状态文件注入每条 status。fail-open：
// 目录不存在=空列表；单文件坏/不可读只跳过（headless 产物缺陷与坏状态
// 文件均不阻塞页面其余日期）。状态文件中存在但内容文件没有的孤儿 id
// 忽略（重跑后建议清单变化的历史残留，无展示面）。返回恒非 nil（前端
// items 断言依赖空数组语义）。
func LoadTuneSuggests(d Dirs) ([]TuneSuggest, error) {
	entries, err := os.ReadDir(d.Pending)
	if os.IsNotExist(err) {
		return []TuneSuggest{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []TuneSuggest{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := suggestNameRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue // 非契约命名不进列表（integrate-*.md 等同目录文件）
		}
		data, rerr := os.ReadFile(filepath.Join(d.Pending, e.Name()))
		if rerr != nil {
			continue
		}
		var s TuneSuggest
		if jerr := json.Unmarshal(data, &s); jerr != nil {
			continue
		}
		statuses := loadSuggestStatus(d, m[1])
		for i := range s.Items {
			// 一律以状态文件为准（缺省 proposed）；内容文件即便带
			// status 字段也忽略（headless 契约无此字段，防脏值）。
			s.Items[i].Status = SuggestProposed
			if rec, ok := statuses[s.Items[i].ID]; ok && ValidSuggestStatus(rec.Status) {
				s.Items[i].Status = rec.Status
				s.Items[i].Reason = rec.Reason
			}
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date > out[j].Date })
	return out, nil
}

// loadSuggestStatus 读指定日期的状态文件；不存在/坏 JSON/不可读一律回
// 空 map（fail-open，对齐坏内容文件行为——状态展示缺省 proposed 而非
// 阻塞列表）。
func loadSuggestStatus(d Dirs, date string) map[string]SuggestStatusRec {
	data, err := os.ReadFile(filepath.Join(d.Pending, fmt.Sprintf(suggestStatusName, date)))
	if err != nil {
		return nil
	}
	m, err := parseSuggestStatus(data)
	if err != nil {
		return nil
	}
	return m
}

// parseSuggestStatus 解析状态文件：新结构值 {status,reason,ts}，旧结构
// 纯字符串值容错（视为无 reason/ts——D2c 升级前的历史文件）。单条值既
// 非对象也非字符串=整体坏（调用方决定 fail-open/fail-closed）。
func parseSuggestStatus(data []byte) (map[string]SuggestStatusRec, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	out := make(map[string]SuggestStatusRec, len(raw))
	for id, v := range raw {
		var rec SuggestStatusRec
		if err := json.Unmarshal(v, &rec); err == nil && rec.Status != "" {
			out[id] = rec
			continue
		}
		var legacy string
		if err := json.Unmarshal(v, &legacy); err == nil && legacy != "" {
			out[id] = SuggestStatusRec{Status: legacy}
			continue
		}
		return nil, fmt.Errorf("状态条目 %s 的值既非对象也非字符串", id)
	}
	return out, nil
}

// SetTuneSuggestStatus 流转指定日期建议项的状态（用户按钮入口，仅
// accepted/ignored）：只写状态文件（内容文件零触碰——同日重跑 tune 覆盖
// 内容也不丢用户决策），mutex 全临界区串行化读-改-写（防并发 rename 竞争
// 与静默丢更新），atomicWrite 落盘。值结构 {status,ts}（终态 reason 属
// impl 任务，用户流转不写）。内容文件/条目缺失返回哨兵错误；返回合并
// 状态后的完整建议形状（HTTP 回显契约）。
func SetTuneSuggestStatus(d Dirs, date, id, status string) (TuneSuggest, error) {
	suggestMu.Lock()
	defer suggestMu.Unlock()
	var zero TuneSuggest
	if !suggestDateRe.MatchString(date) {
		return zero, fmt.Errorf("date 须为 YYYY-MM-DD: %s", date)
	}
	if !ValidSuggestUserStatus(status) {
		return zero, fmt.Errorf("status 须为 accepted|ignored（终态由实现任务回写）: %s", status)
	}
	// 内容文件只读（存在性+条目校验+回显基底）。
	data, err := os.ReadFile(SuggestPath(d, date))
	if os.IsNotExist(err) {
		return zero, fmt.Errorf("%w: %s", ErrSuggestNotFound, suggestFileName(date))
	}
	if err != nil {
		return zero, err
	}
	var s TuneSuggest
	if err := json.Unmarshal(data, &s); err != nil {
		return zero, fmt.Errorf("解析 %s: %w", suggestFileName(date), err)
	}
	found := false
	for i := range s.Items {
		if s.Items[i].ID == id {
			found = true
			break
		}
	}
	if !found {
		return zero, fmt.Errorf("%w: %s", ErrSuggestItemNotFound, id)
	}
	// 状态文件坏 JSON（含值既非对象也非字符串）时显式报错（fail-closed）：
	// 它是用户决策的唯一载体，静默覆盖=丢弃其余条目的既有决策——与状态
	// 分离改造目标相悖。
	statusPath := SuggestStatusPath(d, date)
	raw, err := os.ReadFile(statusPath)
	if err != nil && !os.IsNotExist(err) {
		return zero, err
	}
	statuses := map[string]SuggestStatusRec{}
	if len(raw) > 0 {
		parsed, perr := parseSuggestStatus(raw)
		if perr != nil {
			return zero, fmt.Errorf("解析 %s: %w", filepath.Base(statusPath), perr)
		}
		statuses = parsed
	}
	statuses[id] = SuggestStatusRec{Status: status, TS: time.Now().Format("2006-01-02 15:04:05")}
	out, err := json.MarshalIndent(statuses, "", "  ")
	if err != nil {
		return zero, err
	}
	if err := atomicWrite(statusPath, append(out, '\n'), 0o644); err != nil {
		return zero, err
	}
	// 回显=合并后完整形状（与 LoadTuneSuggests 同口径）。
	for i := range s.Items {
		s.Items[i].Status = SuggestProposed
		s.Items[i].Reason = ""
		if rec, ok := statuses[s.Items[i].ID]; ok && ValidSuggestStatus(rec.Status) {
			s.Items[i].Status = rec.Status
			s.Items[i].Reason = rec.Reason
		}
	}
	return s, nil
}

// SetSuggestFinalStatus 回写建议项终态（implemented|skipped+reason）。
// 与 SetTuneSuggestStatus 共用 suggestMu 与状态文件格式（读-改-写全临界区）；
// 调用方是系统侧确定性路径（guard-rule 采纳即合入；impl Go agent 任务），
// 非用户按钮——故收终态枚举而非 user 态，防 HTTP 入口误用伪造终态
// （handleOpsTuneSuggestPost 只调 SetTuneSuggestStatus）。返回合并后形状。
func SetSuggestFinalStatus(d Dirs, date, id, status, reason string) (TuneSuggest, error) {
	suggestMu.Lock()
	defer suggestMu.Unlock()
	var zero TuneSuggest
	if !suggestDateRe.MatchString(date) {
		return zero, fmt.Errorf("date 须为 YYYY-MM-DD: %s", date)
	}
	if status != SuggestImplemented && status != SuggestSkipped {
		return zero, fmt.Errorf("终态仅 implemented|skipped: %s", status)
	}
	data, err := os.ReadFile(SuggestPath(d, date))
	if os.IsNotExist(err) {
		return zero, fmt.Errorf("%w: %s", ErrSuggestNotFound, suggestFileName(date))
	}
	if err != nil {
		return zero, err
	}
	var s TuneSuggest
	if err := json.Unmarshal(data, &s); err != nil {
		return zero, fmt.Errorf("解析 %s: %w", suggestFileName(date), err)
	}
	found := false
	for i := range s.Items {
		if s.Items[i].ID == id {
			found = true
			break
		}
	}
	if !found {
		return zero, fmt.Errorf("%w: %s", ErrSuggestItemNotFound, id)
	}
	statusPath := SuggestStatusPath(d, date)
	raw, err := os.ReadFile(statusPath)
	if err != nil && !os.IsNotExist(err) {
		return zero, err
	}
	statuses := map[string]SuggestStatusRec{}
	if len(raw) > 0 {
		parsed, perr := parseSuggestStatus(raw)
		if perr != nil {
			return zero, fmt.Errorf("解析 %s: %w", filepath.Base(statusPath), perr)
		}
		statuses = parsed
	}
	statuses[id] = SuggestStatusRec{Status: status, Reason: reason, TS: time.Now().Format("2006-01-02 15:04:05")}
	out, err := json.MarshalIndent(statuses, "", "  ")
	if err != nil {
		return zero, err
	}
	if err := atomicWrite(statusPath, append(out, '\n'), 0o644); err != nil {
		return zero, err
	}
	for i := range s.Items {
		s.Items[i].Status = SuggestProposed
		s.Items[i].Reason = ""
		if rec, ok := statuses[s.Items[i].ID]; ok && ValidSuggestStatus(rec.Status) {
			s.Items[i].Status = rec.Status
			s.Items[i].Reason = rec.Reason
		}
	}
	return s, nil
}
