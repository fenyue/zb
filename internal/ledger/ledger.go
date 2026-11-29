// Package ledger 项目台账存储层（2026-11-16 REQ-001 db 化）。
//
// 每项目一个 SQLite 库 <data>/ledger/<project-id>.db（project-id=项目根
// 路径规范形的 sha256 短哈希，meta.project_root 存全路径强校验防错库写入）。
// 表：reqs（需求）/ bugs（缺陷）/ events（全类事件，通用 dedup_key 幂等）。
// 设计源=tmp/pilot-ledger-verdict.md（14 项定案）：journal_mode=DELETE（字
// 节拷贝备份免 checkpoint）、状态英文 slug 七态落库（中文是 CLI 别名+展示层
// 映射）、severity P0~P3、TEXT PK WITHOUT ROWID、events seq AUTOINCREMENT
// 排序恒按 seq、写后三备份轮转、SQL 全参数化。
//
// 并发模型：同目录 O_EXCL 锁文件串行化全部写者（guard.lockHostRewrite 同款
// 语义，复制以最小侵入为准）；读侧 mode=ro+busy_timeout 兜底 EXCLUSIVE 瞬窗。
// 多进程写安全，跨机同步/GUI git 提交捕获/时钟精度不保证（显式失效边界）。
package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 状态英文 slug 七态（裁决 2：落库恒 slug，中文只作 CLI 别名与展示层映射）。
const (
	StatusTodo      = "todo"
	StatusDoing     = "doing"
	StatusFixing    = "fixing"
	StatusDelivered = "delivered"
	StatusAccepted  = "accepted"
	StatusShelved   = "shelved"
	StatusVoid      = "void"
)

// statusSlugs 全量合法 slug（枚举校验单一来源）。
var statusSlugs = []string{StatusTodo, StatusDoing, StatusFixing,
	StatusDelivered, StatusAccepted, StatusShelved, StatusVoid}

// statusAlias 中文 CLI 别名（LEDGER.md 既有状态枚举）+大小写宽容的 slug 形态。
// 「已修复/观察不修」是本仓缺陷表既有数据形态（2026-11-16 迁移实测）：
// 已修复=终态归 delivered（fixing 是进行中的修复中，不是完成态）、
// 观察不修=挂起归 shelved——只扩别名不改七 slug 契约（裁决 2 不变量）。
var statusAlias = map[string]string{
	"待办": StatusTodo, "进行": StatusDoing, "进行中": StatusDoing,
	"修复中": StatusFixing, "已交付": StatusDelivered, "已验收": StatusAccepted,
	"搁置": StatusShelved, "作废": StatusVoid,
	"已修复": StatusDelivered, "观察不修": StatusShelved,
	// 英文 slug 原样（NormalizeStatus 先查 alias 再查 slug 枚举，此表不必重复）
}

// IsPending 未决口径（裁决 2）：todo/doing/fixing。
func IsPending(status string) bool {
	return status == StatusTodo || status == StatusDoing || status == StatusFixing
}

// NormalizeStatus 归一状态输入：中文别名/大小写宽容 slug → slug；非法返回 false。
func NormalizeStatus(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if v, ok := statusAlias[s]; ok {
		return v, true
	}
	for _, slug := range statusSlugs {
		if strings.EqualFold(s, slug) {
			return slug, true
		}
	}
	return "", false
}

// StatusLabel slug→中文展示标签（页面/CLI 列表/export 共用映射）。
func StatusLabel(slug string) string {
	switch slug {
	case StatusTodo:
		return "待办"
	case StatusDoing:
		return "进行"
	case StatusFixing:
		return "修复中"
	case StatusDelivered:
		return "已交付"
	case StatusAccepted:
		return "已验收"
	case StatusShelved:
		return "搁置"
	case StatusVoid:
		return "作废"
	}
	return slug // 未知 slug 原样透出（不臆造标签）
}

// severity P0~P3（裁决 3：沿用既有数据形态；reqs 不设 priority 列）。
var severities = []string{"P0", "P1", "P2", "P3"}

// NormalizeSeverity 归一级别输入（p1/P1 均收）；非法返回 false。
func NormalizeSeverity(s string) (string, bool) {
	s = strings.TrimSpace(strings.ToUpper(s))
	for _, v := range severities {
		if s == v {
			return v, true
		}
	}
	return "", false
}

// SeverityRank 排序键（pending 聚合 P0→P3）；未知级别排最后。
func SeverityRank(s string) int {
	for i, v := range severities {
		if s == v {
			return i
		}
	}
	return len(severities)
}

// Dir 台账库目录（数据根下 ledger/ 子目录）。
func Dir(dataDir string) string { return filepath.Join(dataDir, "ledger") }

// CanonicalRoot 项目根规范形：绝对路径+Clean+小写（Windows/macOS 大小写
// 不敏感文件系统下，大小写差异的 cwd 必须落到同一 project-id）。
func CanonicalRoot(root string) string {
	if root == "" {
		return ""
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = filepath.Clean(root)
	}
	return strings.ToLower(abs)
}

// ProjectID 项目短哈希（12 hex=48bit）：同根唯一、目录名不同必不同；
// 碰撞由 meta.project_root 全路径强校验兜底（致命项 5）。
func ProjectID(root string) string {
	sum := sha256.Sum256([]byte(CanonicalRoot(root)))
	return hex.EncodeToString(sum[:])[:12]
}

// DBPath 项目库文件路径。
func DBPath(dataDir, root string) string {
	return filepath.Join(Dir(dataDir), ProjectID(root)+".db")
}

// sha16 行字段指纹前 16 hex（migrate rowhash / note 幂等键）。
func sha16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

// nowRFC3339 事件时间戳单一出口：UTC 定长 9 位小数——字典序=时间序
// （events 排序恒按 seq，此格式仅供展示与人读比对；RFC3339Nano 变长
// 小数会使整秒与亚秒字典序反转，禁用）。
func nowRFC3339() string { return formatRFC3339(time.Now()) }

// formatRFC3339 定长 RFC3339 UTC（nowRFC3339/checkpoint ts 共用单一出口）。
func formatRFC3339(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
}

// fileExists 报告路径存在且为普通文件（db 缺失/孤儿判定共用）。
func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

// DBExists 报告台账库文件存在（Web API 判存出口）。
func DBExists(path string) bool { return fileExists(path) }

// sentinel 错误（CLI 映射退出码用；errors.Is 判定）。
var (
	// ErrLockTimeout 锁排队超时（CLI exit 3 / hook 放弃）。
	ErrLockTimeout = fmt.Errorf("台账锁排队超时")
	// ErrAllLoss 当前库与三份备份全损（restore exit 4）。
	ErrAllLoss = fmt.Errorf("台账库与备份全损")
	// ErrHealthyNeedsForce 当前库健康，还原须 --force 显式确认（exit 2）。
	ErrHealthyNeedsForce = fmt.Errorf("当前库健康，还原须 --force")
	// ErrProjectMismatch meta.project_root 与请求根不一致（防错库写入）。
	ErrProjectMismatch = fmt.Errorf("project-id 命中他项目库")
	// ErrBackupRotateAfterCommit 写事务已提交但备份轮转失败：数据已落库，
	// add 类 CLI 命中后以 0 退出+stderr 告警（重试=重复条目），hook/其余
	// 调用方维持原错误语义自行呈现；下次写轮转自愈。
	ErrBackupRotateAfterCommit = fmt.Errorf("备份轮转失败（写已提交）")
)
