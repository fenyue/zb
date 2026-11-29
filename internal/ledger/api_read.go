package ledger

// 只读 API 数据面（裁决 11：Web 全只读零写端点，写走 CLI 单入口）。
// ro 短开 + fail-soft（httpapi 层把 error 占位透给页面）。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"time"
)

// ProjectSnapshot 单项目只读快照（/api/ledger/projects/{id} 数据面）。
type ProjectSnapshot struct {
	Root       string
	CreatedAt  string
	SchemaVer  string
	MigratedAt string
	LastBackup string
	Reqs       []Req
	Bugs       []Bug
	Events     []Event // 倒序 ≤eventLimit
}

// idPattern project-id 形态守卫（12 hex）——路径穿越防线（API 层第一道）。
var idPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ValidID 报告 id 是否合法 project-id 形态。
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ReadSnapshot 单项目只读快照（meta+reqs+bugs+事件倒序）。ro 短开，
// 调用方对错误 fail-soft。
func ReadSnapshot(dbPath string, eventLimit int) (*ProjectSnapshot, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	snap := &ProjectSnapshot{}
	meta := func(key string) string {
		var v string
		if err := db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v); err != nil {
			return ""
		}
		return v
	}
	snap.Root = meta("project_root")
	if snap.Root == "" {
		return nil, errors.New("meta.project_root 缺失（非台账库或库损坏）")
	}
	snap.CreatedAt = meta("created_at")
	snap.SchemaVer = meta("schema_version")
	snap.MigratedAt = meta("migrated_at")
	snap.LastBackup = meta("last_backup_sha")
	q := func(query string, scan func(*sql.Rows) error, args ...any) error {
		rows, err := db.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	if err := q(`SELECT id,title,source,status,deliverable,detail,created_at,updated_at FROM reqs ORDER BY id`,
		func(rows *sql.Rows) error {
			var r Req
			if err := rows.Scan(&r.ID, &r.Title, &r.Source, &r.Status, &r.Deliverable, &r.Detail, &r.CreatedAt, &r.UpdatedAt); err != nil {
				return err
			}
			snap.Reqs = append(snap.Reqs, r)
			return nil
		}); err != nil {
		return nil, err
	}
	if err := q(`SELECT id,title,severity,found,status,detail,created_at,updated_at FROM bugs ORDER BY id`,
		func(rows *sql.Rows) error {
			var b Bug
			if err := rows.Scan(&b.ID, &b.Title, &b.Severity, &b.Found, &b.Status, &b.Detail, &b.CreatedAt, &b.UpdatedAt); err != nil {
				return err
			}
			snap.Bugs = append(snap.Bugs, b)
			return nil
		}); err != nil {
		return nil, err
	}
	eq := `SELECT seq,ts,kind,item_id,session_id,source,ref,payload FROM events ORDER BY seq DESC`
	if eventLimit > 0 {
		eq += " LIMIT ?"
		if err := q(eq, func(rows *sql.Rows) error {
			var e Event
			if err := rows.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.SessionID, &e.Source, &e.Ref, &e.Payload); err != nil {
				return err
			}
			snap.Events = append(snap.Events, e)
			return nil
		}, eventLimit); err != nil {
			return nil, err
		}
	} else if err := q(eq, func(rows *sql.Rows) error {
		var e Event
		if err := rows.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.SessionID, &e.Source, &e.Ref, &e.Payload); err != nil {
			return err
		}
		snap.Events = append(snap.Events, e)
		return nil
	}); err != nil {
		return nil, err
	}
	return snap, nil
}

// ReadEvents 单项目事件流（/api/ledger/projects/{id}/events）：item 非空=
// 条目过滤；limit<=0=全部。
func ReadEvents(dbPath string, limit int, item string) ([]Event, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	q := `SELECT seq,ts,kind,item_id,session_id,source,ref,payload FROM events`
	args := []any{}
	if item != "" {
		q += ` WHERE item_id=?`
		args = append(args, item)
	}
	q += ` ORDER BY seq DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.SessionID, &e.Source, &e.Ref, &e.Payload); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PendingItem 跨项目未决项（/api/ledger/pending）。
type PendingItem struct {
	Kind        string `json:"kind"` // "req"|"bug"
	ProjectID   string `json:"project_id"`
	ProjectRoot string `json:"project_root"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	Severity    string `json:"severity,omitempty"`
	Status      string `json:"status"`
	UpdatedAt   string `json:"updated_at"`
}

// ReadPending 跨项目未决聚合：bugs 按 P0→P3 再 updated_at 降序，reqs 按
// updated_at 降序排 bugs 之后；单库开库/查询失败跳过（fail-soft 聚合面），
// rows 迭代中途错误上抛（截断的未决清单≠空清单，静默吞掉=漏报）。
func ReadPending(dataDir string) ([]PendingItem, error) {
	sums, err := ScanProjects(dataDir)
	if err != nil {
		return nil, err
	}
	var out []PendingItem
	for _, s := range sums {
		if s.ErrText != "" {
			continue // 坏库占位不进聚合（列表端点已展示 error）
		}
		if err := func() error {
			db, err := OpenReadOnly(s.DBPath)
			if err != nil {
				return nil // 开库失败跳过该库（fail-soft）
			}
			defer db.Close()
			rows, err := db.Query(`SELECT id,title,severity,status,updated_at FROM bugs
				WHERE status IN ('todo','doing','fixing')`)
			if err != nil {
				return nil // 查询失败同上
			}
			for rows.Next() {
				var it PendingItem
				if err := rows.Scan(&it.ID, &it.Title, &it.Severity, &it.Status, &it.UpdatedAt); err != nil {
					// 单行 scan 失败跳过不中断整表（fail-soft 聚合面），但
					// 必须留痕——静默吞掉是与迭代错误不同层的漏报源。
					log.Printf("ledger pending: 行 scan 失败跳过（%s bugs）: %v", s.ID, err)
					continue
				}
				it.Kind = "bug"
				it.ProjectID = s.ID
				it.ProjectRoot = s.Root
				out = append(out, it)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("bugs 未决迭代失败（%s）: %w", s.ID, err)
			}
			rows.Close()
			rows, err = db.Query(`SELECT id,title,status,updated_at FROM reqs
				WHERE status IN ('todo','doing','fixing')`)
			if err != nil {
				return nil
			}
			for rows.Next() {
				var it PendingItem
				if err := rows.Scan(&it.ID, &it.Title, &it.Status, &it.UpdatedAt); err != nil {
					log.Printf("ledger pending: 行 scan 失败跳过（%s reqs）: %v", s.ID, err)
					continue
				}
				it.Kind = "req"
				it.ProjectID = s.ID
				it.ProjectRoot = s.Root
				out = append(out, it)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("reqs 未决迭代失败（%s）: %w", s.ID, err)
			}
			rows.Close()
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		// bugs 在前按 severity P0→P3，reqs 在后；同级按 updated_at 降序。
		ka, kb := pendingKey(a), pendingKey(b)
		if ka != kb {
			return ka < kb
		}
		return a.UpdatedAt > b.UpdatedAt
	})
	return out, nil
}

// pendingKey 排序键：bug=severity rank（0~3），req=100（恒排 bugs 后）。
func pendingKey(it PendingItem) int {
	if it.Kind == "bug" {
		return SeverityRank(it.Severity)
	}
	return 100
}

// ReadLatestCheckpoint 最新续接点只读面（/api/ledger/projects/{id}/checkpoint
// 数据面）：ro 短开；查无返回 (nil, nil)；坏库返回错误（httpapi 层 fail-open
// 归 null+error 字段）。解析语义与 Store.LatestCheckpoint 一致：payload v==1
// 出 Parsed，未知版本/坏 payload 降级保留 Raw 不报错（M1 既有 API 零改动，
// 本函数为纯新增只读辅助）。
func ReadLatestCheckpoint(dbPath string) (*CheckpointRow, error) {
	db, err := OpenReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var r CheckpointRow
	err = db.QueryRow(`SELECT seq,ts,session_id,dedup_key,payload FROM events
		WHERE kind='checkpoint' ORDER BY seq DESC LIMIT 1`).
		Scan(&r.Seq, &r.Ts, &r.SessionID, &r.DedupKey, &r.Raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cp checkpointPayload
	if json.Unmarshal([]byte(r.Raw), &cp) == nil && cp.V == 1 {
		ts, _ := time.Parse(time.RFC3339, r.Ts)
		r.Parsed = &Checkpoint{
			Kind: cp.Kind, Narrative: cp.Narrative, PlanPath: cp.PlanPath,
			GitHead: cp.GitHead, SessionID: r.SessionID, Dirty: cp.Dirty, Ts: ts,
		}
	}
	return &r, nil
}
