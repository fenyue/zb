// syncgit.go：zb sync-push / sync-pull —— changelog 与 git repo 解耦后的
// 同步桥。数据权威在数据根 <root>/db/changelog.jsonl；repo 内 data/
// changelog.jsonl 只是 git 同步中转载体（.gitignore 反排除，双库仍忽略）。
//
//	push：数据根 → repo/data/（用户随后 git add/commit/push）；
//
// pull：repo/data/ → 数据根，前置"本地 changelog 是 incoming 的行前缀"
//
//	检查（本地有未推送事件时拒绝覆盖，fail-closed），先 SyncApply 对账
//	重放、成功后才覆写 changelog（2026-10-21 原子性修复：原时序先覆写
//	后 apply，apply 冲突 fail-closed 时文件已被改而报「未写入任何数据」
//	——报告失真且把后续改号版卡进前缀检查死锁，Mac 双机同步实锤）。
//	apply 成功而覆写失败的窗口：db 先行、文件旧——下次 pull 前缀检查
//	通过重覆写，SyncApply 幂等全 skip 收敛。
package cliops

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"zb/internal/store"
)

// RepoLogPath 返回 repo 内中转副本路径 <repo>/data/changelog.jsonl。
func RepoLogPath(repo string) string { return filepath.Join(repo, "data", "changelog.jsonl") }

// SyncPush 把数据根 changelog 拷入 repo 中转副本（目录不存在则建）。
// 返回中转副本路径。
func SyncPush(logPath, repo string) (string, error) {
	if _, err := os.Stat(logPath); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("数据根 changelog 不存在 %s（先在数据根产生写入）", logPath)
		}
		return "", err
	}
	dst := RepoLogPath(repo)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	if err := copyFileAtomic(logPath, dst, ".push-tmp"); err != nil {
		return "", fmt.Errorf("拷贝 %s → %s: %w", logPath, dst, err)
	}
	return dst, nil
}

// SyncPull 用 repo 中转副本覆写数据根 changelog 并重放（返回 SyncApply 摘要）。
// dataDir=数据根 db 目录（changelog 与双库所在）。
func SyncPull(dataDir, repo string) (*store.SyncReport, error) {
	src := RepoLogPath(repo)
	incoming, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("repo 中转副本不存在 %s（先 git pull 或 zb sync-push）", src)
		}
		return nil, err
	}
	local, err := os.ReadFile(filepath.Join(dataDir, store.LogFile))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	// 前缀检查：本地 changelog 的每一行都必须逐字节出现在 incoming 的同位置
	//（changelog 只追加，前缀=本地事件已全部被 incoming 包含）。本地多出的
	// 尾部事件一旦覆写即永久丢失——fail-closed 拒绝，让用户先 push。
	if !isLinePrefix(local, incoming) {
		return nil, fmt.Errorf("本地 changelog 含未推送事件（非 incoming 前缀），拒绝覆盖——先 zb sync-push 或人工合并后再 pull")
	}
	if !bytes.Equal(local, incoming) {
		// 先对账重放、后落盘（原子性修复）：incoming 直接解析为事件送
		// SyncApply（语义=覆写后 ReadEvents 的输入，等价）；冲突/解析失败
		// 在此返回，changelog 未动——「未写入任何数据」从此对文件与 db
		// 双双成立。apply 成功才覆写文件。
		events, err := store.ParseEvents(incoming)
		if err != nil {
			return nil, fmt.Errorf("incoming changelog 解析失败（未写入任何数据）: %w", err)
		}
		s, err := store.Open(dataDir)
		if err != nil {
			return nil, err
		}
		rep, err := s.SyncApply(events)
		s.Close()
		if err != nil {
			return nil, err
		}
		if len(rep.Conflicts) > 0 {
			return rep, nil // 冲突 fail-closed：db 与 changelog 双双零副作用
		}
		// 覆写前对最新 local 重检前缀（检查-覆写窗口内 local 可能已被
		// serve 追加——TOCTOU 最小修）。apply 幂等全 skip：补 push 后重跑
		// 即收敛（审计 P2 2026-11-24）。
		if err := prefixStillHolds(dataDir, incoming); err != nil {
			return rep, fmt.Errorf("sync-apply 已完成但覆写被拒绝（db 已应用、文件未覆写）: %w", err)
		}
		if err := copyFileAtomic(src, filepath.Join(dataDir, store.LogFile), ".pull-tmp"); err != nil {
			// db 已应用而文件未落：下次 pull 前缀检查通过重覆写，apply 幂
			// 等全 skip 收敛（错误如实报告该窗口）。
			return rep, fmt.Errorf("sync-apply 已完成但覆写本地 changelog 失败（重跑 sync-pull 收敛）: %w", err)
		}
		return rep, nil
	}

	s, err := store.Open(dataDir)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	events, err := s.ReadEvents()
	if err != nil {
		return nil, err
	}
	return s.SyncApply(events)
}

// isLinePrefix 报告 local 的行序列是否为 incoming 的前缀（按行逐字节比较，
// 行尾 \n 归一；空 local 恒为前缀）。
func isLinePrefix(local, incoming []byte) bool {
	l := splitLogLines(local)
	i := splitLogLines(incoming)
	if len(l) > len(i) {
		return false
	}
	for k := range l {
		if !bytes.Equal(l[k], i[k]) {
			return false
		}
	}
	return true
}

// splitLogLines 按 \n 切行（保留 \r 供逐字节比较；去尾部空行）。
func splitLogLines(b []byte) [][]byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	if len(b) == 0 {
		return nil
	}
	return bytes.Split(b, []byte("\n"))
}

// prefixStillHolds 覆写前对最新 local changelog 重跑前缀检查（TOCTOU 最小
// 修，审计 P2 2026-11-24）：快照检查通过后、copyFileAtomic 覆写前，serve
// 的 bump/lessons_submit 可能已向 local 追加事件——无条件覆写会清除这些行
// （db 脱离 changelog 状态链，下次 pull 判 diverged fail-closed 同步卡死）。
// 违者报错，调用方不覆写（fail-closed，本地文件零副作用）。
func prefixStillHolds(dataDir string, incoming []byte) error {
	latest, err := os.ReadFile(filepath.Join(dataDir, store.LogFile))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !isLinePrefix(latest, incoming) {
		return fmt.Errorf("覆写前重检：本地 changelog 含未推送事件（非 incoming 前缀），拒绝覆盖——先 zb sync-push 或人工合并后再 pull")
	}
	return nil
}
