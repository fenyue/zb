// Package checkpoint 提供 Stop hook 的输出契约与计划文件定位面。2026-11-16
// M2 退役 commit 覆盖检查分支（b6f7648 误拦源）：ShouldCheckpoint/State/
// Reason/ReadHead/ExecGit 判定面整支删除，进度留痕改由 cmd/zb/hookstop.go
// 链末自动机械态承接（模型零负担）；本包收敛为两件事——
//   - ContinueOutput/DecisionBlock：续跑 JSON 严格两键契约（stdout 多一键
//     即校验失败）；
//   - OSFiles.NewestPlan：task/ 下 mtime 最新计划文件定位（_ 模板/归档
//     除外），机械态 PlanPath 数据源。
package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
)

// DecisionBlock 是 Stop hook 请求续跑的 decision 值。
const DecisionBlock = "block"

// ContinueOutput 是续跑 JSON 的唯一输出形态。官方 hook stdout 是严格
// schema（多一个键即校验失败），因此只允许这两个键；实弹若客户端不认
// decision，改本结构一处即可（回退候选 additionalContext / exit 2）。
type ContinueOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

// PlanFile 是最新计划文件的路径与修改时间（UnixNano，仅比较用）。
type PlanFile struct {
	Path    string
	ModTime int64
}

// OSFiles 是计划文件定位的生产实现。
type OSFiles struct{}

// NewestPlan 返回 cwd/task 下 mtime 最新的计划文件；无 task 目录/无 .md
// 返回 false。_ 开头（模板/归档）不参与。
func (OSFiles) NewestPlan(cwd string) (PlanFile, bool) {
	matches, err := filepath.Glob(filepath.Join(cwd, "task", "*.md"))
	if err != nil {
		return PlanFile{}, false
	}
	var best PlanFile
	for _, p := range matches {
		if strings.HasPrefix(filepath.Base(p), "_") {
			continue // _TEMPLATE.md / 归档：不是会话计划文件
		}
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		m := fi.ModTime().UnixNano()
		if best.Path == "" || m > best.ModTime {
			best = PlanFile{Path: p, ModTime: m}
		}
	}
	if best.Path == "" {
		return PlanFile{}, false
	}
	return best, true
}
