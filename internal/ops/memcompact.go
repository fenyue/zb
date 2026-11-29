// memcompact.go：integrate 收尾的记忆索引自动压缩（2026-11-28 记忆治理
// B3）。与 SessionStart hook 共用 internal/memory.CompactFileIfNeeded 的
// 阈值（22000 字符/180 行触发，目标 24000）与写盘路径（归档先行、原子
// 替换、备份）。
//
// 全程 fail-open：repo 探测失败/不是 ZCode 项目/压缩出错都只返 note（或空
// 串），绝不影响任务 success 判定——对齐 tmpClean/archiveTasks 先例。
package ops

import (
	"fmt"
	"os"

	"zb/internal/memory"
)

// compactMemoryIndexStep 压缩当前 repo 对应 ZCode 项目的 MEMORY.md 索引，
// 返回 note（有产出才非空）。repo_dir 沿用 DetectRepoDir 既有解析；pid 从
// repo 根向上匹配客户端记忆目录，匹配不到=该 repo 无记忆索引，跳过（绝不
// 扫全盘其他项目）。错误记 logger + note，不阻断任务。
func (r *Runner) compactMemoryIndexStep(cfg Config) string {
	repo := DetectRepoDir(cfg.RepoDir)
	if repo == "" {
		return "" // 探测失败=正常空态（降级不阻断）
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	path := memory.FindProjectIndex(home, repo)
	if path == "" {
		return ""
	}
	rep, changed, cerr := memory.CompactFileIfNeeded(path)
	if cerr != nil {
		r.logger().Printf("MEMORY 索引压缩失败（fail-open）: %v", cerr)
		return "memory-compact-error: " + cerr.Error()
	}
	if !changed {
		return ""
	}
	note := fmt.Sprintf("memory-compacted: %d→%d 字符", rep.BeforeChars, rep.AfterChars)
	if rep.ArchiveName != "" {
		note += "（归档 " + rep.ArchiveName + "）"
	}
	return note
}
