// tmpclean.go 实现 C1 tmp 清理（integrate 每日任务末尾步骤）：扫
// repo_dir/tmp/ 与 ops workdir/ 两处——且仅两处（领域致命项 7：禁扫其他
// 目录）——删除 mtime 早于保留期的文件，以及清空后变空的目录。S1 收尾
// 扩展（2026-09-21）：单文件压缩会话锚定状态 guard-roots.jsonl。全程
// fail-open：任何失败只记日志，绝不影响任务状态。
package ops

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zb/internal/guard"
)

// tmpCleanMaxAge 是清理保留期（用户拍板 2026-09-14：保留一个月）。
// mtime 早于 now-tmpCleanMaxAge 的文件视为超期可删。
const tmpCleanMaxAge = 30 * 24 * time.Hour

// guardRootsFile 会话锚定状态文件名（数据根下，与 guard-hits.jsonl 同级，
// guard.AnchorSessionRoot 的 O_APPEND 目标）——取 guard 包导出常量，
// 与 cmd/zb guardRun 同一事实源，禁再写字面量。
const guardRootsFile = guard.RootsFile

// guardHitsFile 围栏命中留痕文件名（数据根下，30 天行压缩目标）——取
// guard 包导出常量（HitsFile），与写侧 RecordHit 同一事实源。
const guardHitsFile = guard.HitsFile

// tmpClean 执行 C1 清理并返回删除条目数（文件+目录+S1 压缩剔除行数）。
// roots 恒为两处：ops workdir（r.Dirs.WorkDir）与 repo_dir/tmp
// （DetectRepoDir 解析；探测失败/目录不存在=该处跳过，属正常空态）。
// root 本身永不删（workdir 是 ops 布局契约、tmp/ 是 .gitignore 引用的
// 固定目录，两者须稳定存在）。
func (r *Runner) tmpClean(cfg Config, now time.Time) int {
	roots := []string{r.Dirs.WorkDir}
	if repo := DetectRepoDir(cfg.RepoDir); repo != "" {
		roots = append(roots, filepath.Join(repo, "tmp"))
	}
	deleted := 0
	for _, root := range roots {
		n, err := cleanStaleTree(root, now)
		if err != nil {
			if !os.IsNotExist(err) {
				r.logger().Printf("tmp 清理 %s 失败（fail-open 跳过）: %v", root, err)
			}
			continue
		}
		deleted += n
	}
	// S1 收尾扩展：压缩会话锚定状态单文件（数据根/guard-roots.jsonl）。
	// 数据根=ops root 之父（与 guardBump 同推导）；单文件目标不能走
	// cleanStaleTree（那是目录树 mtime 逻辑，此处的判据是行内 ts）。
	if r.Dirs.Root != "" {
		logf := func(f string, v ...any) { r.logger().Printf(f, v...) }
		deleted += compressGuardRoots(filepath.Join(filepath.Dir(r.Dirs.Root), guardRootsFile), now, logf)
		// 留痕 30 天行压缩（2026-11-11 治理：RecordHit 纯 O_APPEND 无界
		// 增长，实测 1.4MB；/review 读侧每请求全文件扫描，越早压越小）。
		// 30 天窗口远大于 guardBump 的当日聚合窗，bump 语义零影响。
		deleted += compressGuardHits(filepath.Join(filepath.Dir(r.Dirs.Root), guardHitsFile), now, logf)
		// 提案 #10（2026-11-16）：数据根顶层 *.bak 超期清理（仅顶层不
		// 递归，同 30 天窗）——backup/ 等子目录与 ~/.zcode 均不在范围。
		deleted += cleanStaleBaks(filepath.Dir(r.Dirs.Root), now, logf)
	}
	return deleted
}

// cleanStaleBaks 删除数据根顶层 mtime 早于保留期的 *.bak 文件，返回删除数。
// 仅 os.ReadDir 单层不递归（子目录如 ops/backup/<时间戳>/ 内的 .bak 永不
// 碰）；目录即使名带 .bak 也跳过（只删文件）。~/.zcode 下任何文件禁碰
// （领域致命项：config.json.pre-deploy.bak 在 ~/.zcode/cli/，不在数据根，
// 天然不受影响）。os.Remove 而非 RemoveAll 与 cleanStaleTree 同理：竞态
// 新写入保留。fail-open：读目录/删单文件失败只记日志，不影响其余条目。
func cleanStaleBaks(dataRoot string, now time.Time, logf func(string, ...any)) int {
	entries, err := os.ReadDir(dataRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			logf("清数据根 .bak %s 失败（fail-open 跳过）: %v", dataRoot, err)
		}
		return 0 // 数据根缺失=空态（与 cleanStaleTree 语义一致）
	}
	stale := now.Add(-tmpCleanMaxAge)
	deleted := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".bak") {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue // ReadDir 与 Info 间竞态消失，留待下轮
		}
		if !info.ModTime().Before(stale) {
			continue
		}
		p := filepath.Join(dataRoot, e.Name())
		if rerr := os.Remove(p); rerr != nil {
			logf("删超期备份 %s 失败（fail-open 跳过）: %v", p, rerr)
			continue
		}
		deleted++
	}
	return deleted
}

// compressGuardRoots 压缩会话锚定状态：剔除 ts 距 now 超 30 天的行
// （解析失败行一并丢弃——AnchorSessionRoot 读侧本就跳过坏行），有剔除
// 才原子重写（atomicWrite=tmp+rename，防崩溃留半份）。与 guard append
// 的窗口竞争=丢锚后下次重锚（root 相同则无害），fail-open 已文档化，
// 不引入锁（领域致命项 4）。失败只记日志返回 0。
func compressGuardRoots(path string, now time.Time, logf func(string, ...any)) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0 // 缺失=空态；不可读属 fail-open（下次再压）
	}
	stale := now.Add(-tmpCleanMaxAge)
	var kept bytes.Buffer
	removed := 0
	for _, line := range strings.Split(string(b), "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) == 0 {
			continue // 空行（含尾部换行残余）
		}
		var rec struct {
			Ts string `json:"ts"`
		}
		// 坏行（Unmarshal 失败/ts 非法）按超期处理剔除：读侧本就跳过，
		// 压缩路径顺带清污。
		if json.Unmarshal([]byte(trimmed), &rec) != nil {
			removed++
			continue
		}
		ts, terr := time.Parse(time.RFC3339, rec.Ts)
		if terr != nil || ts.Before(stale) {
			removed++
			continue
		}
		kept.WriteString(trimmed)
		kept.WriteByte('\n')
	}
	if removed == 0 {
		return 0 // 全保留不动（避免无谓写放大）
	}
	if err := atomicWrite(path, kept.Bytes(), 0o644); err != nil {
		logf("压缩 %s 失败（fail-open 跳过）: %v", path, err)
		return 0
	}
	return removed
}

// hitCompressMinKeep 是 guard-hits 压缩的保留下限（行）：窗口过滤后保留
// 行数不足时，从被剔行按文件序回补最新行至下限——防 ts 字段形态漂移
// （如未来改毫秒时间戳）后整文件被误判超期一次性清空（fail-safe 宁多勿丢）。
const hitCompressMinKeep = 1000

// compressGuardHits 压缩围栏命中留痕：剔除 ts 距 now 超 30 天的行（字段
// 形态=hitRecord.Ts，RFC3339；读侧 guardhits.go/guardbump.go 同式解析）。
// 与 guard-roots 压缩（compressGuardRoots）两点差异：
//   - 坏行（Unmarshal 失败/ts 缺失或非法）一律保留不删——hits 是不可再生
//     的观测留痕（roots 是可重锚状态，坏行可清），宁多勿丢；
//   - 保留下限 hitCompressMinKeep 回补（见上注）。
//
// 与 guard hook 进程 O_APPEND 的并发窗口与 guard-roots 先例相同：原子重写
// （atomicWrite=tmp+rename 换 inode）与并发追加交错可能丢刚追加的最后
// 几行留痕。该窗口自 guard-roots 压缩上线即存在：hook 每次判定至多追加
// 一行、压缩每日一次，交错概率与单行价值都极低，量级可忽略，不引入锁
// （对齐 guard-roots 的领域致命项 4 决策）。失败只记日志返回 0（fail-open）。
func compressGuardHits(path string, now time.Time, logf func(string, ...any)) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0 // 缺失=围栏从未命中的正常空态；不可读属 fail-open
	}
	stale := now.Add(-tmpCleanMaxAge)
	var kept, removedOld []string
	for _, line := range strings.Split(string(b), "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) == 0 {
			continue // 空行（含尾部换行残余）
		}
		var rec struct {
			Ts string `json:"ts"`
		}
		ts, perr := func() (time.Time, error) {
			if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
				return time.Time{}, err
			}
			return time.Parse(time.RFC3339, rec.Ts)
		}()
		if perr != nil {
			kept = append(kept, trimmed) // 坏行保留（fail-safe 宁多勿丢）
			continue
		}
		if ts.Before(stale) {
			removedOld = append(removedOld, trimmed) // 超期好行：候选删除
			continue
		}
		kept = append(kept, trimmed)
	}
	// 保留下限回补：文件序≈时间序（append-only），从尾部回补=保最新。
	// 回补行 append 到 kept 尾部后整体重写，文件序不再是严格时间序——
	// 读侧（guardBump/obsreport）按行独立 ts 判定，无顺序依赖。
	for len(kept) < hitCompressMinKeep && len(removedOld) > 0 {
		kept = append(kept, removedOld[len(removedOld)-1])
		removedOld = removedOld[:len(removedOld)-1]
	}
	if len(removedOld) == 0 {
		return 0 // 无可剔行不动文件（避免无谓写放大；含全回补极端态）
	}
	keptBytes := []byte(strings.Join(kept, "\n") + "\n")
	if err := atomicWrite(path, keptBytes, 0o644); err != nil {
		logf("压缩 %s 失败（fail-open 跳过）: %v", path, err)
		return 0
	}
	return len(removedOld)
}

// cleanStaleTree 删除 root 下超期文件与变空目录（root 自身保留），返回
// 删除条目数。目录删除条件（两条件防误删在用目录）：
//   - 已为空（原本为空或子项刚被本次清理删光）；
//   - 且（快照 mtime 超期，或本次有子项被删——删除子项会刷新父目录
//     mtime 为 now，实时 mtime 永远不超期，须以 WalkDir 时的快照判断）。
//
// 删除走 os.Remove 而非计划契约字面的 os.RemoveAll：条目删前已判空/判
// 超期，Remove 在「判空→删除」的竞态窗口（agent 并发写入新文件）失败
// 保留，而 RemoveAll 会把竞态新写入一并删掉——违反「只删 30 天前」边界。
func cleanStaleTree(root string, now time.Time) (int, error) {
	type entry struct {
		path  string
		dir   bool
		mtime time.Time
	}
	var entries []entry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err // root 不可读等：整树跳过（调用方 fail-open）
		}
		if p == root {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		entries = append(entries, entry{path: p, dir: d.IsDir(), mtime: info.ModTime()})
		return nil
	})
	if err != nil {
		return 0, err
	}

	stale := now.Add(-tmpCleanMaxAge)
	deleted := 0
	childDeleted := map[string]bool{} // 本次清理中有直接子项被删的目录
	// 倒序遍历（WalkDir 父先子后 → 倒序即子先父后）：文件先清，目录在
	// 全部子项处理完后判空。
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.dir {
			sub, rerr := os.ReadDir(e.path)
			if rerr != nil || len(sub) > 0 {
				continue // 非空或不可读：不动（只删"已变空"的目录）
			}
			if !childDeleted[e.path] && !e.mtime.Before(stale) {
				continue // 原本为空但未超期：可能是在用的新目录（如刚建的 workdir/impl）
			}
			if os.Remove(e.path) == nil {
				deleted++
				childDeleted[filepath.Dir(e.path)] = true
			}
			continue
		}
		if !e.mtime.Before(stale) {
			continue
		}
		if os.Remove(e.path) == nil {
			deleted++
			childDeleted[filepath.Dir(e.path)] = true
		}
	}
	return deleted, nil
}
