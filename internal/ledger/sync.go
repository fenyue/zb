package ledger

// sync.go 双机同步（2026-11-16 台账二期）：jsonl 载体导出/导入。
//
// 载体形态（每行一 JSON 对象，首行必为 meta 头）：
//   {"table":"meta","row":{"source_pid":"...","exported_at":"RFC3339","zb_schema":"v2"}}
//   {"table":"req","row":{...reqs 全字段...}} / "bug" / "event"（含 dedup_key）
// 两机 repo 路径不同 → pid 不同：export 导出当前 cwd 项目库，apply 导入当前
// cwd 项目库，载体不带任何路径假设。
//
// apply 语义：
//   - events：ON CONFLICT(dedup_key) DO NOTHING——只补缺，不改既有行；
//   - reqs/bugs：id 缺 → INSERT；updated_at 载体重 → UPDATE 覆盖（LWW），
//     载体轻 → 跳过；同刻且内容互异 → 冲突清单（整个事务回滚，CLI exit 3
//     人工裁决：zb ledger update 手动合并后重跑）；
//   - 载体损坏（JSON 失败/未知 table/关键字段缺失/时间戳非法）→ fail-closed
//     零写入（os.ErrInvalid 包裹，CLI exit 2）。
//
// 时间戳可比性：全库 created_at/updated_at/ts 单一出口 formatRFC3339（定长
// UTC 9 位小数，字典序=时间序），LWW 字典序比较成立；解析层 time.Parse 严
// 校验，非该形态一律判损坏（防异源载体混入后 LWW 判定失真）。

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// syncCarrierSchema 载体 schema 标记（与库 schemaVersion 对应的载体形态代）。
const syncCarrierSchema = "v2"

// rfc3339Layout formatRFC3339 同款 layout（store.go 单一出口；此处仅校验用）。
const rfc3339Layout = "2006-01-02T15:04:05.000000000Z07:00"

// ErrSyncConflict 同 id 条目时间戳同刻且内容互异（不可判定谁新）——事务已
// 回滚零写入，清单由错误文本携带，CLI 映射 exit 3。
var ErrSyncConflict = errors.New("台账同步冲突（人工裁决后重跑）")

// syncHeader 载体头行 row。
type syncHeader struct {
	SourcePID  string `json:"source_pid"`
	ExportedAt string `json:"exported_at"`
	ZbSchema   string `json:"zb_schema"`
}

// syncEventRow 事件全字段（读路径 Event 不含 dedup_key；同步必须带幂等键）。
// seq 仅随载体保留溯源信息，apply 忽略（目标库 AUTOINCREMENT 自行取号）。
type syncEventRow struct {
	Seq       int64  `json:"seq"`
	Ts        string `json:"ts"`
	Kind      string `json:"kind"`
	ItemID    string `json:"item_id"`
	SessionID string `json:"session_id"`
	Source    string `json:"source"`
	Ref       string `json:"ref"`
	DedupKey  string `json:"dedup_key"`
	Payload   string `json:"payload"`
}

// syncLine 载体行封套（解析侧：Row 保持原始字节延迟反序列化）。
type syncLine struct {
	Table string          `json:"table"`
	Row   json.RawMessage `json:"row"`
}

// syncLineOut 载体行封套（导出侧：Row 直接受任意行值 marshal）。
type syncLineOut struct {
	Table string `json:"table"`
	Row   any    `json:"row"`
}

// SyncStats apply 结果计数（CLI 打印/测试断言）。
type SyncStats struct {
	ReqsNew, ReqsOver, ReqsSkip int
	BugsNew, BugsOver, BugsSkip int
	EventsNew, EventsDup        int
	Conflicts                   []string
}

// ExportSync 当前项目库全量导出为 jsonl 载体。三次查询在写锁内取一致
// 快照（审计 P3-8 2026-11-24：无锁可导出撕裂快照——并发写者在两查询间
// 提交时 reqs/bugs 与 events 口径错位，sync-apply 侧判 conflict/丢行）；
// 锁内只做 SELECT（不调 writeTx，无重入加锁面），不改库不写备份。
func ExportSync(st *Store) (string, error) {
	var reqs []Req
	var bugs []Bug
	var evs []syncEventRow
	if err := withLock(st.dbPath+".lock", cliLockTimeout, func() error {
		var err error
		if reqs, err = st.ListReqs(nil); err != nil {
			return err
		}
		if bugs, err = st.ListBugs(nil); err != nil {
			return err
		}
		evs, err = st.eventsSync()
		return err
	}); err != nil {
		return "", err
	}
	var b strings.Builder
	head, err := json.Marshal(syncLineOut{Table: "meta", Row: syncHeader{
		SourcePID:  ProjectID(st.Root()),
		ExportedAt: nowRFC3339(),
		ZbSchema:   syncCarrierSchema,
	}})
	if err != nil {
		return "", err
	}
	b.Write(head)
	b.WriteByte('\n')
	emit := func(table string, row any) error {
		line, merr := json.Marshal(syncLineOut{Table: table, Row: row})
		if merr != nil {
			return merr
		}
		b.Write(line)
		return b.WriteByte('\n')
	}
	for _, r := range reqs {
		if err := emit("req", r); err != nil {
			return "", err
		}
	}
	for _, bg := range bugs {
		if err := emit("bug", bg); err != nil {
			return "", err
		}
	}
	for _, e := range evs {
		if err := emit("event", e); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// eventsSync 事件全字段按 seq 升序（导出专用；读路径 Events 不含 dedup_key）。
func (s *Store) eventsSync() ([]syncEventRow, error) {
	rows, err := s.db.Query(`SELECT seq,ts,kind,item_id,session_id,source,ref,dedup_key,payload FROM events ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []syncEventRow
	for rows.Next() {
		var e syncEventRow
		if err := rows.Scan(&e.Seq, &e.Ts, &e.Kind, &e.ItemID, &e.SessionID,
			&e.Source, &e.Ref, &e.DedupKey, &e.Payload); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// syncCorrupt 载体损坏错误（os.ErrInvalid 包裹 → CLI exit 2，零写入）。
func syncCorrupt(line int, why string) error {
	if line > 0 {
		return fmt.Errorf("%w: 载体第 %d 行损坏: %s", os.ErrInvalid, line, why)
	}
	return fmt.Errorf("%w: 载体损坏: %s", os.ErrInvalid, why)
}

// parseSync 全量解析+校验载体（损坏即拒，不进事务——fail-closed 前置）。
func parseSync(r io.Reader) (*syncPayload, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024) // detail/payload 长行容面
	p := &syncPayload{}
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" {
			continue // 容忍尾随空行
		}
		var ln syncLine
		if err := json.Unmarshal([]byte(raw), &ln); err != nil {
			return nil, syncCorrupt(lineNo, "JSON 解析失败: "+err.Error())
		}
		switch ln.Table {
		case "meta":
			if p.hasHead {
				return nil, syncCorrupt(lineNo, "重复 meta 头行")
			}
			var h syncHeader
			if err := json.Unmarshal(ln.Row, &h); err != nil {
				return nil, syncCorrupt(lineNo, "meta 头解析失败: "+err.Error())
			}
			if h.SourcePID == "" || h.ExportedAt == "" {
				return nil, syncCorrupt(lineNo, "meta 头缺 source_pid/exported_at")
			}
			if h.ZbSchema != syncCarrierSchema {
				return nil, syncCorrupt(lineNo, fmt.Sprintf("载体 zb_schema=%q 不支持（当前 %s）", h.ZbSchema, syncCarrierSchema))
			}
			p.header, p.hasHead = h, true
		case "req", "bug":
			if !p.hasHead {
				return nil, syncCorrupt(lineNo, "数据行前缺 meta 头行")
			}
			var row Req
			if ln.Table == "bug" {
				var bg Bug
				if err := json.Unmarshal(ln.Row, &bg); err != nil {
					return nil, syncCorrupt(lineNo, "bug 行解析失败: "+err.Error())
				}
				if err := validateSyncItem(bg.ID, bg.Title, bg.CreatedAt, bg.UpdatedAt); err != nil {
					return nil, err
				}
				p.bugs = append(p.bugs, bg)
				continue
			}
			if err := json.Unmarshal(ln.Row, &row); err != nil {
				return nil, syncCorrupt(lineNo, "req 行解析失败: "+err.Error())
			}
			if err := validateSyncItem(row.ID, row.Title, row.CreatedAt, row.UpdatedAt); err != nil {
				return nil, err
			}
			p.reqs = append(p.reqs, row)
		case "event":
			if !p.hasHead {
				return nil, syncCorrupt(lineNo, "数据行前缺 meta 头行")
			}
			var e syncEventRow
			if err := json.Unmarshal(ln.Row, &e); err != nil {
				return nil, syncCorrupt(lineNo, "event 行解析失败: "+err.Error())
			}
			if e.Kind == "" || e.DedupKey == "" {
				return nil, syncCorrupt(lineNo, "event 缺 kind/dedup_key")
			}
			if _, err := time.Parse(rfc3339Layout, e.Ts); err != nil {
				return nil, syncCorrupt(lineNo, fmt.Sprintf("event ts 非法 %q: %v", e.Ts, err))
			}
			p.events = append(p.events, e)
		default:
			return nil, syncCorrupt(lineNo, "未知 table "+ln.Table)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, syncCorrupt(lineNo, "读取载体: "+err.Error())
	}
	if !p.hasHead {
		return nil, syncCorrupt(0, "载体为空或缺 meta 头行")
	}
	return p, nil
}

// validateSyncItem 条目行关键字段校验（id 形态/title/时间戳形态——LWW 判定
// 依赖字典序可比，非 formatRFC3339 形态一律拒）。
func validateSyncItem(id, title, createdAt, updatedAt string) error {
	if !idRe.MatchString(id) {
		return syncCorrupt(0, fmt.Sprintf("条目 id 非法 %q（形态 REQ-001/BUG-001）", id))
	}
	if strings.TrimSpace(title) == "" {
		return syncCorrupt(0, fmt.Sprintf("%s 缺 title", id))
	}
	for _, ts := range []string{createdAt, updatedAt} {
		if _, err := time.Parse(rfc3339Layout, ts); err != nil {
			return syncCorrupt(0, fmt.Sprintf("%s 时间戳非法 %q: %v", id, ts, err))
		}
	}
	return nil
}

// syncPayload 解析后的载体（校验已过）。
type syncPayload struct {
	header  syncHeader
	hasHead bool
	reqs    []Req
	bugs    []Bug
	events  []syncEventRow
}

// ApplySync 单事务导入载体到当前项目库：任何冲突 → 整体回滚零写入，
// 错误 ErrSyncConflict 包裹冲突清单；锁/备份走 writeBatch 既有写路径
// （锁内单事务+提交后备份轮转）。
func ApplySync(st *Store, r io.Reader) (SyncStats, error) {
	p, err := parseSync(r)
	if err != nil {
		return SyncStats{}, err
	}
	var stats SyncStats
	var conflicts []string
	werr := st.writeBatch(func(tx *sql.Tx) error {
		for _, row := range p.reqs {
			cur, err := getReqTx(tx, row.ID)
			if err != nil {
				return err
			}
			switch {
			case cur == nil:
				if _, err := tx.Exec(`INSERT INTO reqs(id,title,source,status,deliverable,detail,created_at,updated_at)
					VALUES(?,?,?,?,?,?,?,?)`, row.ID, row.Title, row.Source, row.Status, row.Deliverable, row.Detail, row.CreatedAt, row.UpdatedAt); err != nil {
					return err
				}
				stats.ReqsNew++
			case row.UpdatedAt > cur.UpdatedAt:
				if err := putReqTx(tx, row); err != nil {
					return err
				}
				stats.ReqsOver++
			case row.UpdatedAt < cur.UpdatedAt:
				stats.ReqsSkip++
			default: // 同刻：内容等=no-op，互异=冲突（时间不可判）
				if row == *cur {
					stats.ReqsSkip++
				} else {
					conflicts = append(conflicts, fmt.Sprintf("%s: 本地(title=%q,status=%s,updated_at=%s) vs 载体(title=%q,status=%s,updated_at=%s)",
						row.ID, cur.Title, cur.Status, cur.UpdatedAt, row.Title, row.Status, row.UpdatedAt))
				}
			}
		}
		for _, row := range p.bugs {
			cur, err := getBugTx(tx, row.ID)
			if err != nil {
				return err
			}
			switch {
			case cur == nil:
				if _, err := tx.Exec(`INSERT INTO bugs(id,title,severity,found,status,detail,created_at,updated_at)
					VALUES(?,?,?,?,?,?,?,?)`, row.ID, row.Title, row.Severity, row.Found, row.Status, row.Detail, row.CreatedAt, row.UpdatedAt); err != nil {
					return err
				}
				stats.BugsNew++
			case row.UpdatedAt > cur.UpdatedAt:
				if err := putBugTx(tx, row); err != nil {
					return err
				}
				stats.BugsOver++
			case row.UpdatedAt < cur.UpdatedAt:
				stats.BugsSkip++
			default:
				if row == *cur {
					stats.BugsSkip++
				} else {
					conflicts = append(conflicts, fmt.Sprintf("%s: 本地(title=%q,status=%s,severity=%s,updated_at=%s) vs 载体(title=%q,status=%s,severity=%s,updated_at=%s)",
						row.ID, cur.Title, cur.Status, cur.Severity, cur.UpdatedAt, row.Title, row.Status, row.Severity, row.UpdatedAt))
				}
			}
		}
		for _, e := range p.events {
			ok, err := insertEventTx(tx, e.Ts, e.Kind, e.ItemID, e.SessionID, e.Source, e.Ref, e.DedupKey, e.Payload)
			if err != nil {
				return err
			}
			if ok {
				stats.EventsNew++
			} else {
				stats.EventsDup++
			}
		}
		if len(conflicts) > 0 {
			return ErrSyncConflict // 触发 writeBatch Rollback（零写入）
		}
		return nil
	})
	if werr != nil {
		if len(conflicts) > 0 {
			stats.Conflicts = conflicts
			return stats, fmt.Errorf("%w:\n%s", ErrSyncConflict, strings.Join(conflicts, "\n"))
		}
		return stats, werr
	}
	return stats, nil
}

// getReqTx 事务内读单条需求（不存在=nil,nil）。
func getReqTx(tx *sql.Tx, id string) (*Req, error) {
	var r Req
	err := tx.QueryRow(`SELECT id,title,source,status,deliverable,detail,created_at,updated_at FROM reqs WHERE id=?`, id).
		Scan(&r.ID, &r.Title, &r.Source, &r.Status, &r.Deliverable, &r.Detail, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// getBugTx 事务内读单条缺陷。
func getBugTx(tx *sql.Tx, id string) (*Bug, error) {
	var b Bug
	err := tx.QueryRow(`SELECT id,title,severity,found,status,detail,created_at,updated_at FROM bugs WHERE id=?`, id).
		Scan(&b.ID, &b.Title, &b.Severity, &b.Found, &b.Status, &b.Detail, &b.CreatedAt, &b.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// putReqTx/putBugTx LWW 覆盖全列（列名硬编码防错位，值全参数化）。
func putReqTx(tx *sql.Tx, r Req) error {
	_, err := tx.Exec(`UPDATE reqs SET title=?,source=?,status=?,deliverable=?,detail=?,created_at=?,updated_at=? WHERE id=?`,
		r.Title, r.Source, r.Status, r.Deliverable, r.Detail, r.CreatedAt, r.UpdatedAt, r.ID)
	return err
}

func putBugTx(tx *sql.Tx, b Bug) error {
	_, err := tx.Exec(`UPDATE bugs SET title=?,severity=?,found=?,status=?,detail=?,created_at=?,updated_at=? WHERE id=?`,
		b.Title, b.Severity, b.Found, b.Status, b.Detail, b.CreatedAt, b.UpdatedAt, b.ID)
	return err
}
