// ignored_store.go 提供 T3 candidate 持久忽略白名单的存取：ignored_signature
// 表（签名级主键）独立于 candidate 4 态状态机——忽略不改写任何 candidate 行
// （读侧过滤），取消忽略后存量待审行自然回审，零写路径。忽略名单属派生状态
// 不入 changelog（计划拍板：事件日志只记教训/知识条目增删）。
package store

import (
	"database/sql"
	"fmt"
	"time"
)

// ignoredSignatureDDL 是忽略白名单表的建表语句（单一事实源）：新库经
// indexSchema 直建；旧库（ensureSchema 因 schema_version 键已在而短路）由
// Open 尾部的 migrateIgnoredSignature 幂等补表（CREATE IF NOT EXISTS 自
// 幂等，双机旧库升级零手工）。
const ignoredSignatureDDL = `CREATE TABLE IF NOT EXISTS ignored_signature(
	signature TEXT PRIMARY KEY,
	created TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT ''
)`

// IgnoredSignature 是 ignored_signature 表一行。Note 是来源留痕（如
// "候选 #12（candidate）"——表键是签名无 id，靠 note 回溯触发入口）。
type IgnoredSignature struct {
	Signature string
	Created   string
	Note      string
}

// AddIgnoredSignature 加入签名级忽略白名单（幂等：签名已在保持原行不动，
// created/note 首写定档——对应 HTTP ignore 的 200 幂等契约）。空签名拒绝
// （fail-closed，防空键入表污染全表语义）。
func (s *Store) AddIgnoredSignature(signature, note string) error {
	if signature == "" {
		return fmt.Errorf("忽略签名不能为空")
	}
	if _, err := s.index.Exec(
		`INSERT OR IGNORE INTO ignored_signature(signature, created, note) VALUES (?,?,?)`,
		signature, time.Now().Format(time.RFC3339), note); err != nil {
		return fmt.Errorf("写忽略签名 %q: %w", signature, err)
	}
	return nil
}

// RemoveIgnoredSignature 删除忽略白名单行（幂等：签名不在表时 DELETE 零
// 匹配零报错——对应 HTTP unignore 的 200 幂等契约）。
func (s *Store) RemoveIgnoredSignature(signature string) error {
	if _, err := s.index.Exec(`DELETE FROM ignored_signature WHERE signature=?`, signature); err != nil {
		return fmt.Errorf("删忽略签名 %q: %w", signature, err)
	}
	return nil
}

// ListIgnoredSignatures 列举忽略名单（创建时间倒序，同刻按签名字典序稳定——
// map 迭代序不可依赖，排序保证重跑输出确定）。
func (s *Store) ListIgnoredSignatures() ([]IgnoredSignature, error) {
	rows, err := s.index.Query(
		`SELECT signature, created, note FROM ignored_signature ORDER BY created DESC, signature`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IgnoredSignature
	for rows.Next() {
		var r IgnoredSignature
		if err := rows.Scan(&r.Signature, &r.Created, &r.Note); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// IgnoredSignatureSet 返回忽略签名集合（handleCandidates/handleStats 读侧
// 过滤用）。knowledge 候选签名带 "knowledge:" 前缀天然不入本表，调用方按
// kind=lesson 过滤即无需再排除 knowledge 行（双保险仍保留 kind 判定）。
func (s *Store) IgnoredSignatureSet() (map[string]bool, error) {
	rows, err := s.index.Query(`SELECT signature FROM ignored_signature`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var sig string
		if err := rows.Scan(&sig); err != nil {
			return nil, err
		}
		out[sig] = true
	}
	return out, rows.Err()
}

// CandidateSigStats 是按签名聚合的 candidate 行统计（GET /api/candidates/
// ignored 展示用）：Pending=待审行数（取消忽略后回审条数预览），AnyRowID=
// 代表行 id（MIN(id)）——unignore 端点按 id 反查签名，此即前端撤销按钮的
// 锚点。忽略入口必经某条 candidate 行（行永不删除），故被忽略签名恒有行；
// AnyRowID=0 仅为无行防御值（前端隐藏撤销按钮）。
type CandidateSigStats struct {
	Pending  int
	AnyRowID int64
}

// CandidateStatsBySignature 一条 GROUP BY 聚合每签名的行统计：代表行取全
// 状态行 MIN(id)（只取待审行会漏掉"全部行已 dismissed"的升级忽略签名），
// 待审数按 status=candidate 计。candidate 表为空返回空 map。
func (s *Store) CandidateStatsBySignature() (map[string]CandidateSigStats, error) {
	rows, err := s.index.Query(
		`SELECT signature, MIN(id), SUM(CASE WHEN status=? THEN 1 ELSE 0 END)
		FROM candidate GROUP BY signature`, CandStatusCandidate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]CandidateSigStats)
	for rows.Next() {
		var sig string
		var rid, pending int64
		if err := rows.Scan(&sig, &rid, &pending); err != nil {
			return nil, err
		}
		out[sig] = CandidateSigStats{Pending: int(pending), AnyRowID: rid}
	}
	return out, rows.Err()
}

// migrateIgnoredSignature 为旧版 zkb-index.db 幂等补 ignored_signature 表：
// sqlite_master 只读探测，表在零写返回（保 Open 冷路径零写事务——
// migrateUsageSnapshot/migrateCandidateNote 同款纪律）；缺表才执行 DDL。
func migrateIgnoredSignature(db *sql.DB) error {
	has, err := tableExists(db, "ignored_signature")
	if err != nil {
		return fmt.Errorf("探测 ignored_signature: %w", err)
	}
	if has {
		return nil
	}
	if _, err := db.Exec(ignoredSignatureDDL); err != nil {
		return fmt.Errorf("建 ignored_signature: %w", err)
	}
	return nil
}
