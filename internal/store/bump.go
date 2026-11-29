// bump.go：lessons 命中计数递增（zb bump / 注入命中回写共用语义）。
// 写入恒走 PutEntry 唯一写路径——库先落、changelog 后记的次序由 PutEntry 保证。
package store

import (
	"fmt"
	"strings"
	"time"
)

// LessonShards 是 lessons 合法分片白名单（zb add/bump 与 HTTP promote 校验源；
// 与 httpapi.allowedShards 同集——lessons 6 分片是旧体系既定边界）。
var LessonShards = map[string]bool{
	"general": true, "cpp": true, "windows": true,
	"toolchain": true, "zcode": true, "experiment": true,
}

// BumpLesson 把 lessons 条目 (shard, ref) 的 hit_count 加一并把 last_hit
// 置为 today（YYYY-MM-DD，本地时区）。实现：读出条目全量字段与正文，构造
// Payload 走 PutEntry update 分支（显式带 EntryID 身份定位）——changelog 记
// update 事件（携带新计数），与既有 verifyCountsAgainstChangelog / 重放语义
// 零冲突。条目不存在或多条命中都返回错误（fail-closed，不静默新建/不任取
// 首行）；多条时错误里列出候选 handle+entry_id，引导改用 zb bump <handle>。
func (s *Store) BumpLesson(shard, ref string, today time.Time) (int64, error) {
	if !LessonShards[shard] {
		return 0, fmt.Errorf("shard %q 不在白名单 %v", shard, shardNames())
	}
	// Query 全取而非 QueryRow：schema v2 起同 (kind,shard,ref) 可合法多条，
	// QueryRow 会静默取首行，等于静默改错条目（领域致命项 2）。
	rows, err := s.index.Query(
		`SELECT `+entryCols+` FROM entry WHERE kind=? AND shard=? AND ref=? ORDER BY id`,
		KindLesson, shard, ref)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	found, err := collectEntries(rows)
	if err != nil {
		return 0, err
	}
	switch len(found) {
	case 0:
		return 0, fmt.Errorf("lessons %s#%s 不存在（先 zb add 或 import-lessons）", shard, ref)
	case 1:
		return s.bumpEntry(found[0], today)
	}
	handles, err := s.HandleMap()
	if err != nil {
		return 0, err
	}
	parts := make([]string, 0, len(found))
	for _, e := range found {
		parts = append(parts, fmt.Sprintf("%s（entry_id=%s）", handles[e.EntryID], e.EntryID))
	}
	return 0, fmt.Errorf("lessons %s#%s 命中 %d 条（%s）：按编号无法唯一定位，请改用 zb bump <handle>",
		shard, ref, len(found), strings.Join(parts, "、"))
}

// bumpEntry 是 BumpLesson / BumpEntryID 共用的写实现：读正文→计数+1→PutEntry。
// 恒带 EntryID 走身份定位——同 ref 多条时不会误撞他人条目（ref 不再是身份）。
func (s *Store) bumpEntry(e Entry, today time.Time) (int64, error) {
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("%s %s#%s 正文缺失（entry_id=%s，双库不一致）",
			e.Kind, e.Shard, e.Ref, e.EntryID)
	}
	newHit := e.HitCount + 1
	// tags/basic 原样回传：bump 只动计数，标签维度必须保持不变（否则 noop
	// 判定不等价、UPDATE 会把标签清空）。
	op, _, err := s.PutEntry(Payload{
		Kind: e.Kind, Shard: e.Shard, Ref: e.Ref, EntryID: e.EntryID,
		Title: e.Title, Summary: e.Summary, Aliases: e.Aliases,
		DateRaw: e.DateRaw, DateNorm: e.DateNorm,
		HitCount: newHit, LastHit: today.Format("2006-01-02"),
		Tags: e.Tags, Basic: e.Basic, Body: body,
	})
	if err != nil {
		return 0, err
	}
	if op != OpUpdate {
		return 0, fmt.Errorf("bump %s %s#%s 期望 update 实得 op=%q（计数未变？）",
			e.Kind, e.Shard, e.Ref, op)
	}
	return newHit, nil
}

func shardNames() []string {
	names := make([]string, 0, len(LessonShards))
	for k := range LessonShards {
		names = append(names, k)
	}
	return names
}
