// taskarchive.go：M3 台账续接入库的 integrate 收尾两步（设计「配套收敛」
// 段，task/2026-11-16-台账续接入库设计.md）：
//   - 6d archiveTasks：task/ 自动归档——mtime 超阈值 且 文件名前缀月非当月
//     的 YYYY-MM-DD-*.md 移入 task/archive/<前缀所属月 YYYY-MM>/；
//   - 6e pruneCheckpointsStep：台账库机械态 checkpoint 保留策略（走
//     internal/ledger PruneCheckpointsAll 单事务幂等通道，本文件不触 SQL）。
//
// 全程 fail-open：任何失败只记日志产 note，绝不影响任务 success 判定
// （对齐 tmpClean 先例）。归档走 os.Rename（同盘原子），mv 产物属 repo
// 文档由用户 git commit（报告 note 留痕，不走 git）。
package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"zb/internal/ledger"
)

// archiveTasks 执行 task/ 自动归档并返回 note（"archived: N"，N>0 才产）。
// repo_dir 沿用 DetectRepoDir 既有解析（config 覆盖>env>盘扫）；探测失败/
// task 目录不存在=跳过返回空串（正常空态，不阻断）。双判据缺一不归档：
// mtime 距 now 超 archive_after_days 天，且文件名形如 YYYY-MM-DD-*.md 且
// 前 7 位前缀月≠当月（当月旧件保留——防「最新计划文件漂移到归档件」竞态，
// 设计致命项 5）。目标已存在同名跳过不覆盖；rename 失败（Windows 编辑器
// 锁定）跳过记日志明日重试——被锁不杀进程只跳文件。
func (r *Runner) archiveTasks(cfg Config, now time.Time) string {
	repo := DetectRepoDir(cfg.RepoDir)
	if repo == "" {
		return ""
	}
	taskDir := filepath.Join(repo, "task")
	ents, err := os.ReadDir(taskDir)
	if err != nil {
		return "" // 无 task/ 目录=正常空态（fail-open）
	}
	threshold := time.Duration(cfg.ArchiveThreshold()) * 24 * time.Hour
	curMonth := now.Format("2006-01")
	archived := 0
	for _, e := range ents {
		if e.IsDir() || filepath.Ext(e.Name()) != ".md" {
			continue // 子目录（含 archive/ 自身）与异名后缀不碰
		}
		prefix := taskPrefixMonth(e.Name()) // ""=非日期命名形态，保守跳过
		if prefix == "" || prefix == curMonth {
			continue
		}
		fi, serr := e.Info()
		if serr != nil {
			r.logger().Printf("task 归档 stat %s 失败（跳过，明日重试）: %v", e.Name(), serr)
			continue
		}
		if now.Sub(fi.ModTime()) <= threshold {
			continue // 未超阈值
		}
		dstDir := filepath.Join(taskDir, "archive", prefix)
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			r.logger().Printf("task 归档建目录 %s 失败（跳过该文件，明日重试）: %v", dstDir, err)
			continue
		}
		dst := filepath.Join(dstDir, e.Name())
		if _, err := os.Stat(dst); err == nil {
			r.logger().Printf("task 归档目标已存在 %s（跳过不覆盖）", dst)
			continue
		}
		if err := os.Rename(filepath.Join(taskDir, e.Name()), dst); err != nil {
			r.logger().Printf("task 归档 rename %s 失败（可能被编辑器锁定，跳过明日重试）: %v", e.Name(), err)
			continue
		}
		archived++
	}
	if archived == 0 {
		return ""
	}
	return fmt.Sprintf("archived: %d", archived)
}

// taskPrefixMonth 提取 YYYY-MM-DD-*.md 文件名的前缀所属月（前 7 位）；
// 形态不符返回空串（保守不归档）。逐位校验数字与分隔符+月份位 01~12
// （归档分组只依赖前缀月，日期位合法性不影响判据，不做过历法校验）。
func taskPrefixMonth(name string) string {
	if len(name) < 10 || name[4] != '-' || name[7] != '-' {
		return ""
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6} {
		if name[i] < '0' || name[i] > '9' {
			return ""
		}
	}
	if mm := name[5:7]; mm < "01" || mm > "12" {
		return ""
	}
	return name[:7]
}

// pruneCheckpointsStep 执行台账 checkpoint 保留策略并返回 note（"cp-pruned: N"，
// N>0 才产）。数据源=IndexDB 所在目录（integrate 引擎同源推导，空=跳过）；
// 每 session 机械态留最新 1 条、超 cp_retention_days 窗的清除（详见
// ledger.PruneCheckpoints）。遍历/删除失败只记日志，fail-open 不阻断。
func (r *Runner) pruneCheckpointsStep(cfg Config) string {
	if r.IndexDB == "" {
		return "" // 数据源缺失=跳过（对齐 6c pricing fail-open 口径）
	}
	deleted, err := ledger.PruneCheckpointsAll(filepath.Dir(r.IndexDB), cfg.CpRetentionWindow(), 1,
		func(f string, v ...any) { r.logger().Printf(f, v...) })
	if err != nil {
		r.logger().Printf("checkpoint 保留策略遍历失败（fail-open 跳过）: %v", err)
		return ""
	}
	if deleted == 0 {
		return "" // 零删除不产 note（天天报零是噪音，对齐 tmp-cleaned 口径）
	}
	return fmt.Sprintf("cp-pruned: %d", deleted)
}
