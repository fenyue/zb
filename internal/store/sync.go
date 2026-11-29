// sync.go：双机增量同步（zb sync-apply，T8）。另一台机器 git pull 后
// changelog.jsonl 领先本地库，重放缺失/陈旧事件。
//
// 对账模型（先全量校验后应用，临时事务理念）：
//   - 事件按 entry_id 分组（文件序）；每个 entry 的历史 payload 序列构成
//     状态链 states[0..n-1]；
//   - 库内状态若命中 states[k]（k<n-1）= 陈旧，从 k+1 重放；命中最终态 =
//     已最新跳过；命中任何状态都不是 = 本地有 changelog 之外的修改 →
//     冲突 fail-closed（清单输出，零写入）；
//   - 身份 = entry_id。(kind,shard,ref) 自 schema v2 起不再是身份（ref 只是
//     展示序号）：lesson 两机各自新增同 (kind,shard,ref) 的条目 = 两条不同
//     entry_id 的条目，合并后共存，不算冲突。
//   - **knowledge 例外**：ref 是人写 slug，写入路径（PutEntry/importer）保留
//     (kind,shard,ref) 唯一，重放不得绕过——incoming 的 knowledge entry 在库
//     中缺席、但同 (kind,shard,ref) 已挂别的 entry_id = identity 冲突，
//     同样 fail-closed（清单输出，零写入）。
//
// 重放不走 PutEntry：PutEntry 会生成新 entry_id 并追加 changelog 事件，
// 而 sync-apply 的目标恰是保持 entry_id 与 git 侧 changelog 逐字节一致
// （应用零追加——重放的事件本就在 changelog 里）。content_hash 恒由
// payload.Body 现算（与 PutEntry 同口径，不信任行内字段）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// SyncConflict 一条对账冲突（CLI 清单输出用）。
type SyncConflict struct {
	EntryID string
	DBHash  string // 库内 content_hash（diverged 时=本地库侧状态）
	LogHash string // changelog 最终事件 payload.Body 现算 hash
	// Reason：diverged=同 entry_id 但库状态不在 changelog 状态链上；
	// identity=knowledge 的 (kind,shard,ref) 在库中已挂别的 entry_id（slug 唯一
	// 兜底；lesson 同 ref 多条目是合法共存，不出此类冲突）。
	Reason string
}

// SyncReport 是一次 sync-apply 的结果摘要。
type SyncReport struct {
	Applied   int            // 实际重放的事件条数
	Skipped   int            // 已最新/已反映而跳过的事件条数
	Conflicts []SyncConflict // 非空=零写入，须人工裁决
}

// syncPlan 是单 entry 的重放计划。
type syncPlan struct {
	skip    bool // 已最新：全部事件跳过
	missing bool // 库缺该 entry（首事件须 add）
	from    int  // 从第 from 个事件起（含）重放；前缀已反映在库中
}

// SyncApply 对账并按需重放。events 一般来自 ReadEvents（文件正序）。
// 存在冲突时返回报告（Conflicts 非空）且不写任何数据。
func (s *Store) SyncApply(events []Event) (*SyncReport, error) {
	rep := &SyncReport{}
	if len(events) == 0 {
		return rep, nil
	}
	// 分组（保持 entry 首次出现序）+ op 白名单（未知 op fail-closed）。
	byEID := make(map[string][]Event)
	order := make([]string, 0)
	for _, ev := range events {
		switch ev.Op {
		case OpAdd, OpUpdate, OpRetire, OpDelete:
		default:
			return nil, fmt.Errorf("changelog 事件 op=%q entry_id=%s：未知操作", ev.Op, ev.EntryID)
		}
		if _, ok := byEID[ev.EntryID]; !ok {
			order = append(order, ev.EntryID)
		}
		byEID[ev.EntryID] = append(byEID[ev.EntryID], ev)
	}

	dbByEID, kbByRef, err := s.loadEntryIndex()
	if err != nil {
		return nil, err
	}

	plans := make(map[string]syncPlan, len(order))
	for _, eid := range order {
		evs := byEID[eid]
		last := evs[len(evs)-1]
		if last.Op == OpDelete {
			// 末事件 delete：状态链终点是「库中无该行」（期望缺席），而非某
			// 个可匹配的 payload 态——delete 的 payload 是被删条目快照，参与
			// sameState 匹配会把未删的行误判为已最新而跳过（矩阵测试态②锁死）。
			db, ok := dbByEID[eid]
			if !ok {
				plans[eid] = syncPlan{skip: true} // 已删/从未应用过 add 之后的链
				continue
			}
			// 行仍在：内容须命中 delete 前的状态链（k≤len-2），从 k+1 重放补删；
			// 链外修改 = diverged 冲突。
			k := matchStateChain(db, evs[:len(evs)-1])
			if k < 0 {
				rep.Conflicts = append(rep.Conflicts, SyncConflict{
					EntryID: eid, DBHash: db.ContentHash,
					LogHash: HashBody(last.Payload.Body), Reason: "diverged",
				})
				continue
			}
			plans[eid] = syncPlan{from: k + 1}
			continue
		}
		if db, ok := dbByEID[eid]; ok {
			k := matchStateChain(db, evs)
			switch {
			case k == len(evs)-1:
				plans[eid] = syncPlan{skip: true}
			case k >= 0:
				plans[eid] = syncPlan{from: k + 1}
			default:
				rep.Conflicts = append(rep.Conflicts, SyncConflict{
					EntryID: eid, DBHash: db.ContentHash,
					LogHash: HashBody(last.Payload.Body), Reason: "diverged",
				})
			}
			continue
		}
		// 库缺该 entry_id：首事件是 add 即可从零重建。
		// lesson 的同 (shard,ref) 挂别的 entry_id 是合法共存；knowledge 的 ref
		// 是人写 slug，写入路径保留唯一，重放不得绕过——同 (shard,ref) 已被
		// 别的 entry_id 占用即 identity 冲突。
		p0 := evs[0].Payload
		if p0.Kind == KindKnowledge {
			key := entryRef{shard: p0.Shard, ref: p0.Ref}
			// kbByRef 在本次规划内兼作「slug 已被占用」集合：库内行 + 已计划的
			// incoming 行——incoming 自身带同 slug 的两条也必须拦（否则重放
			// 绕过写入路径的 slug 唯一性）。
			if other, ok := kbByRef[key]; ok {
				rep.Conflicts = append(rep.Conflicts, SyncConflict{
					EntryID: eid, LogHash: HashBody(last.Payload.Body),
					Reason: fmt.Sprintf("identity: knowledge ref 唯一——同 (kind=%s,shard=%s,ref=%s) 已被 entry_id=%s 占用",
						p0.Kind, p0.Shard, p0.Ref, other),
				})
				continue
			}
			kbByRef[key] = eid
		}
		if evs[0].Op != OpAdd {
			return nil, fmt.Errorf("entry %s 首事件 op=%q 非 add，库中亦无该 entry：无法确定重放基态",
				eid, evs[0].Op)
		}
		plans[eid] = syncPlan{missing: true, from: 0}
	}

	if len(rep.Conflicts) > 0 {
		return rep, nil // fail-closed：先全量校验，有冲突零写入
	}

	for _, eid := range order {
		evs := byEID[eid]
		pl := plans[eid]
		if pl.skip {
			rep.Skipped += len(evs)
			continue
		}
		rep.Skipped += pl.from // 前缀事件已反映在库状态中
		for _, ev := range evs[pl.from:] {
			if err := s.applyEvent(ev); err != nil {
				return nil, fmt.Errorf("重放 %s %s: %w", ev.Op, ev.EntryID, err)
			}
			rep.Applied++
		}
	}
	return rep, nil
}

// loadEntryIndex 建库内 entry 的两套索引：entry_id → Entry（全 kind 的唯一
// 身份）+ knowledge 的 (shard,ref) → entry_id（slug 唯一性在重放路径的
// fail-closed 依据，lesson 不入此索引——ref 可重复）。
func (s *Store) loadEntryIndex() (byEID map[string]Entry, kbByRef map[entryRef]string, err error) {
	rows, err := s.index.Query(`SELECT ` + entryCols + ` FROM entry`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byEID = make(map[string]Entry)
	kbByRef = make(map[entryRef]string)
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, nil, err
		}
		byEID[e.EntryID] = e
		if e.Kind == KindKnowledge {
			kbByRef[entryRef{shard: e.Shard, ref: e.Ref}] = e.EntryID
		}
	}
	return byEID, kbByRef, rows.Err()
}

// entryRef 是 knowledge slug 的唯一键（kind 固定 knowledge，不入键）。
type entryRef struct{ shard, ref string }

// matchStateChain 返回库状态命中的最大事件下标 k（evs[k] 的 payload 即库
// 当前状态）；-1 = 未命中任何历史状态（本地有 changelog 外修改）。
// content_hash 恒由 payload.Body 现算；retire 事件额外要求 status=retired。
// delete 事件跳过：其 payload 是快照而非库应达状态，行存在≠该事件已应用。
func matchStateChain(db Entry, evs []Event) int {
	for k := len(evs) - 1; k >= 0; k-- {
		if evs[k].Op == OpDelete {
			continue
		}
		if sameState(db, evs[k]) {
			return k
		}
	}
	return -1
}

func sameState(e Entry, ev Event) bool {
	p := ev.Payload
	if e.Kind != p.Kind || e.Shard != p.Shard || e.Ref != p.Ref ||
		e.Title != p.Title || e.Summary != p.Summary || e.Aliases != p.Aliases ||
		e.DateRaw != p.DateRaw || e.DateNorm != p.DateNorm ||
		e.HitCount != p.HitCount || e.LastHit != p.LastHit ||
		e.ContentHash != HashBody(p.Body) ||
		e.Tags != p.Tags || e.Basic != p.Basic {
		return false
	}
	if ev.Op == OpRetire && e.Status != StatusRetired {
		return false
	}
	return true
}

// applyEvent 把一条 changelog 事件落库（不追加 changelog、不换 entry_id）。
func (s *Store) applyEvent(ev Event) error {
	p := ev.Payload
	p.ContentHash = HashBody(p.Body)
	switch ev.Op {
	case OpAdd:
		tx, err := s.index.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// entry_id 沿用事件内的（唯一身份）；撞 UNIQUE(entry_id) 是对账阶段
		// 漏检，交给约束报错 fail-closed。ref 可重复，无 ref 唯一约束兜底。
		if _, err := insertEntryTx(tx, ev.EntryID, p); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return s.putContent(ev.EntryID, p.Body)
	case OpUpdate:
		return s.updateEntryByID(ev.EntryID, p, "")
	case OpRetire:
		// retire 语义 = 状态下线（payload 内容字段不动，见 sameState 对齐）。
		return s.updateEntryByID(ev.EntryID, p, StatusRetired)
	case OpDelete:
		return s.applyDelete(ev.EntryID)
	default:
		return fmt.Errorf("未知 op %q", ev.Op)
	}
}

// applyDelete 幂等删三表投影：entry+fts（index 库单事务）与 content 行。
// entry 行不存在=已删（rebuild 重放/崩溃窗口补删场景），直接成功——幂等是
// delete 重放的核心语义。content 删放 index 事务前：两库无跨文件事务，先清
// 从属侧再删主侧，任一中间崩溃都由下一次重放收敛（content 兜底清理不受
// entry 行缺席短路）。
func (s *Store) applyDelete(entryID string) error {
	if _, err := s.content.Exec(`DELETE FROM content WHERE entry_id=?`, entryID); err != nil {
		return err
	}
	tx, err := s.index.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id FROM entry WHERE entry_id=?`, entryID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // 幂等：行已删
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM entry WHERE id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM entry_fts WHERE rowid=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// updateEntryByID 是重放版 PutEntry update 分支：按 entry_id 定位（不生成
// 新 id）、全字段覆盖（hit_count/last_hit/content 按行内字段）、fts 重建、
// 正文落 content 库；newStatus 非空时一并更新 status。零 changelog 追加。
func (s *Store) updateEntryByID(entryID string, p Payload, newStatus string) error {
	tx, err := s.index.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var id int64
	var status string
	err = tx.QueryRow(`SELECT id, status FROM entry WHERE entry_id=?`, entryID).Scan(&id, &status)
	if err != nil {
		return fmt.Errorf("库中无 entry_id=%s（changelog 乱序，update 先于 add）: %w", entryID, err)
	}
	if newStatus == "" {
		newStatus = status
	}
	if _, err := tx.Exec(
		`UPDATE entry SET shard=?, title=?, summary=?, aliases=?, date_raw=?, date_norm=?,
		 hit_count=?, last_hit=?, content_hash=?, tags=?, basic=?, status=? WHERE id=?`,
		p.Shard, p.Title, p.Summary, p.Aliases, p.DateRaw, p.DateNorm, p.HitCount,
		p.LastHit, p.ContentHash, p.Tags, p.Basic, newStatus, id); err != nil {
		// 重放无 PutEntry 式友好预检：entry_id 是唯一身份，这里的失败只可能
		// 是约束异常或 update 先于 add（对账阶段已拦截），硬失败 fail-closed。
		// shard 迁移撞旧 (kind,shard,ref) 唯一约束的路径随 schema v2 消失。
		return err
	}
	if _, err := tx.Exec(`DELETE FROM entry_fts WHERE rowid=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO entry_fts(rowid, entry_id, title, summary, aliases) VALUES (?,?,?,?,?)`,
		id, entryID, p.Title, p.Summary, p.Aliases); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.putContent(entryID, p.Body)
}
