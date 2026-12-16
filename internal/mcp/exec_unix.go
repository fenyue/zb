//go:build !windows

package mcp

// exec_unix.go：结构化执行通道的 Unix/macOS 平台层（薄封装）。
//
// 进程树生命周期（进程组）的单一实现见 internal/proctree；本文件只保留
// package mcp 既有调用面的薄包壳，exec.go / search.go 的调用序列与语义不变。

import (
	"os/exec"

	"zb/internal/proctree"
)

// platformSetup：自成进程组，超时可整组收割（kill -pgid 不留孤儿子进程）。
func platformSetup(cmd *exec.Cmd) { proctree.Configure(cmd) }

// procTree 是 *proctree.Tree 的包内薄包壳：Unix Attach 恒 nil，与 Windows
// 侧同签名同方法面，exec.go / search.go 零平台分支。
type procTree struct{ tree *proctree.Tree }

// attachProcessTree：Unix 无 Job Object 等价物，proctree.Attach 恒 nil。
func attachProcessTree(cmd *exec.Cmd) *procTree {
	tr := proctree.Attach(cmd)
	if tr == nil {
		return nil
	}
	return &procTree{tree: tr}
}

// close 无句柄资源，no-op（与 Windows 版 RAII 语义对称）；nil 安全。
func (t *procTree) close() {
	if t == nil {
		return
	}
	t.tree.Close()
}

// killTree 杀进程组（Setpgid 后组 id=pid，负号即整组）→ Process.Kill 回落
// 在 proctree.Tree.Kill；本层沿用 void 调用面。
func killTree(t *procTree, cmd *exec.Cmd) {
	var tr *proctree.Tree
	if t != nil {
		tr = t.tree
	}
	tr.Kill(cmd) // 既有 void 语义：Kill 内部已走完兜底链，最终失败不改变返回结构
}
