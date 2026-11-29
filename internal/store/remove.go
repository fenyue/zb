// remove.go：zb remove 的写路径（OpDelete 事件）。与 PutEntry 共享
// 「changelog 是唯一权威源」的不变量，但事务序相反（见 RemoveEntry 注释）。
package store

import "fmt"

// RemoveEntry 按数字 id 删除条目，返回被删 Entry（CLI 打印摘要用）。
// 步骤：读全量快照（entry 全字段+Body，正文缺失 fail-closed）→ 追加
// OpDelete 事件（payload=快照，可手工恢复）→ 删三表投影（applyDelete）。
//
// 事务序=先记事件后删行，与 PutEntry（先库后日志）刻意相反：崩溃窗口落在
// 「事件已记、行未删」时 rebuild/sync 重放会补删（applyDelete 幂等）；
// 反序崩溃则会留下「行已删、事件未记」，rebuild 重放 add 会复活已删条目。
// 代价是 appendEvent 成功而 applyDelete 失败时返回错误但事件已在——
// 该中间态由下次 sync-apply/rebuild 收敛，不构成数据损失。
func (s *Store) RemoveEntry(id int64) (Entry, error) {
	e, err := s.GetEntryByID(id)
	if err != nil {
		return Entry{}, err
	}
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil {
		return Entry{}, err
	}
	if !ok {
		return Entry{}, fmt.Errorf("条目 id=%d（entry_id=%s）正文缺失，双库不一致：拒绝构造删除快照（先 rebuild 修复）", id, e.EntryID)
	}
	// content_hash 恒由 body 现算（与事件流既有不变量一致，不信任行内字段）。
	p := Payload{
		Kind: e.Kind, Shard: e.Shard, Ref: e.Ref, Title: e.Title,
		Summary: e.Summary, Aliases: e.Aliases, DateRaw: e.DateRaw,
		DateNorm: e.DateNorm, HitCount: e.HitCount, LastHit: e.LastHit,
		ContentHash: HashBody(body), Tags: e.Tags, Basic: e.Basic, Body: body,
	}
	if err := s.appendEvent(OpDelete, e.EntryID, p); err != nil {
		return Entry{}, err
	}
	if err := s.applyDelete(e.EntryID); err != nil {
		return Entry{}, err
	}
	return e, nil
}
