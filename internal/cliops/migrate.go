// migrate.go：zb migrate-data —— 数据根迁移（旧「exe 同级 data/」→ 新默认
// 数据根 <盘>:\.zcode_data\db 等）。流程（fail-closed，任一步失败零拷贝）：
//  1. 源三件套存在性预检（zkb-index.db / zkb-content.db / changelog.jsonl）；
//  2. 打开源库 wal_checkpoint(TRUNCATE)——.db 自包含后才可只拷三件套；
//  3. 幂等检查：目标已有库且 entry/content 计数与源一致 → 提示已迁移；
//     计数不一致 → 报错交人工裁决（不静默覆盖可能有独有数据的目标）；
//  4. 拷贝三件套（db×2+changelog，各先写 .migr-tmp 再 rename，文件级原子），
//     目标残留 -wal/-shm 先清理（陈旧 WAL 会遮蔽拷入的主库文件）；
//  5. 新位置 verify 轻量对账（entry 计数与源一致），并提示重跑 zb install。
package cliops

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"zb/internal/store"
)

// MigrateReport 是一次数据根迁移的结果摘要。
type MigrateReport struct {
	From, To string
	Already  bool     // 目标已迁移（计数一致，幂等重跑）
	Files    []string // 实际拷贝的文件名
	Entries  int      // 迁移后 index entry 总数（对账值）
	Content  int      // 迁移后 content 库行数（对账值）
}

// Lines 渲染可读输出（CLI 打印用）。
func (r *MigrateReport) Lines() []string {
	out := []string{
		"migrate-data from: " + r.From,
		"migrate-data to:   " + r.To,
	}
	if r.Already {
		out = append(out, fmt.Sprintf("目标已是迁移后状态（entry=%d content=%d），无需重复迁移。", r.Entries, r.Content))
		return out
	}
	for _, f := range r.Files {
		out = append(out, "  拷贝 "+f)
	}
	out = append(out, fmt.Sprintf("对账: entry=%d content=%d（与源一致）", r.Entries, r.Content))
	out = append(out, "请重跑 zb install 更新注册（hook/MCP 的 --data 指向新位置）。")
	return out
}

// migrateSet 是迁移的三件套（db×2 + changelog；库名单一来源=store 常量）。
var migrateSet = []string{store.IndexDBFile, store.ContentDBFile, "changelog.jsonl"}

// storeCounts 打开 dir 库并返回 (entry 总数, content 行数)。
func storeCounts(dir string) (entries, content int, err error) {
	s, err := store.Open(dir)
	if err != nil {
		return 0, 0, err
	}
	defer s.Close()
	m, err := s.CountEntries()
	if err != nil {
		return 0, 0, err
	}
	for _, shards := range m {
		for _, n := range shards {
			entries += n
		}
	}
	if content, err = s.ContentCount(); err != nil {
		return 0, 0, err
	}
	return entries, content, nil
}

// MigrateData 把 from 数据目录迁移到 to（to 可不存在，自动创建 0755）。
func MigrateData(from, to string) (*MigrateReport, error) {
	fromAbs, err := filepath.Abs(from)
	if err != nil {
		return nil, err
	}
	toAbs, err := filepath.Abs(to)
	if err != nil {
		return nil, err
	}
	if samePathCli(fromAbs, toAbs) {
		return nil, fmt.Errorf("--from 与目标相同：%s", fromAbs)
	}
	// ① 源三件套预检（缺任一即拒绝——半份数据迁移出去只会更难排查）。
	for _, f := range migrateSet {
		if _, serr := os.Stat(filepath.Join(fromAbs, f)); serr != nil {
			return nil, fmt.Errorf("源缺少 %s（%s）：%v", f, fromAbs, serr)
		}
	}

	// ② checkpoint：把源 WAL 落进主库，.db 自包含后才可只拷三件套。
	src, err := store.Open(fromAbs)
	if err != nil {
		return nil, err
	}
	if err := src.Checkpoint(); err != nil {
		src.Close()
		return nil, err
	}
	if err := src.Close(); err != nil {
		return nil, err
	}
	srcEntries, srcContent, err := storeCounts(fromAbs)
	if err != nil {
		return nil, err
	}

	// ③ 幂等：目标已有 index 库 → 计数一致=已迁移；不一致=交人工裁决。
	rep := &MigrateReport{From: fromAbs, To: toAbs}
	if _, serr := os.Stat(filepath.Join(toAbs, store.IndexDBFile)); serr == nil {
		dstEntries, dstContent, err := storeCounts(toAbs)
		if err != nil {
			return nil, err
		}
		if dstEntries == srcEntries && dstContent == srcContent {
			rep.Already, rep.Entries, rep.Content = true, dstEntries, dstContent
			return rep, nil
		}
		return nil, fmt.Errorf(
			"目标 %s 已有库且计数不一致（源 entry=%d content=%d，目标 entry=%d content=%d）——"+
				"确认以源为准请先删除目标三件套再重跑；目标可能有独有数据，拒绝静默覆盖",
			toAbs, srcEntries, srcContent, dstEntries, dstContent)
	} else if !os.IsNotExist(serr) {
		return nil, serr
	}

	// ④ 拷贝：目标 -wal/-shm 残留先清理（陈旧 WAL 遮蔽拷入的主库文件），
	// 三件套逐个 tmp+rename（文件级原子；失败可整体重跑）。
	if err := os.MkdirAll(toAbs, 0o755); err != nil {
		return nil, fmt.Errorf("创建目标目录 %s: %w", toAbs, err)
	}
	for _, f := range []string{"zkb-index.db-wal", "zkb-index.db-shm", "zkb-content.db-wal", "zkb-content.db-shm"} {
		if err := os.Remove(filepath.Join(toAbs, f)); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	for _, f := range migrateSet {
		if err := copyFileAtomic(filepath.Join(fromAbs, f), filepath.Join(toAbs, f), ".migr-tmp"); err != nil {
			return nil, fmt.Errorf("拷贝 %s: %w", f, err)
		}
		rep.Files = append(rep.Files, f)
	}

	// ⑤ 新位置轻量对账：entry/content 计数须与源一致。
	dstEntries, dstContent, err := storeCounts(toAbs)
	if err != nil {
		return nil, fmt.Errorf("目标库打开失败（迁移后校验）: %w", err)
	}
	if dstEntries != srcEntries || dstContent != srcContent {
		return nil, fmt.Errorf("迁移后对账不一致（源 entry=%d content=%d，目标 entry=%d content=%d）",
			srcEntries, srcContent, dstEntries, dstContent)
	}
	rep.Entries, rep.Content = dstEntries, dstContent
	return rep, nil
}

// copyFileAtomic 拷贝 src → dst（先写 dst+tmpSuffix 再 rename 覆盖；
// 同卷内 rename 原子，中途崩溃不留半份 dst）。权限 0644。
func copyFileAtomic(src, dst, tmpSuffix string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + tmpSuffix
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// samePathCli 报告两条绝对路径是否同一（Windows 大小写不敏感；cliops 内
// 独立小工具，避免为一条判断跨包拉依赖）。
func samePathCli(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	return os.PathSeparator == '\\' && strings.EqualFold(a, b)
}
