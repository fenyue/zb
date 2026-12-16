package mcp

// exec_windows.go：结构化执行通道的 Windows 平台层（薄封装）。
//
// 进程树生命周期（Job Object）的单一实现见 internal/proctree；本文件只保留
// package mcp 既有调用面的薄包壳，exec.go / search.go 的调用序列与语义不变。
// 树杀原 taskkill /T 会在孙进程父链断裂时逃逸，现由 Job Object 整树击杀，
// taskkill 仅作兜底（细节见 internal/proctree/proctree_windows.go）。

import (
	"os/exec"

	"zb/internal/proctree"
)

// platformSetup：Windows 无进程组概念，无需预处理（杀树走 Job Object）。
func platformSetup(cmd *exec.Cmd) { proctree.Configure(cmd) }

// procTree 是 *proctree.Tree 的包内薄包壳：保留既有 nil 返回约定与 close()
// 方法名，生命周期委托 proctree（nil 接收者全方法安全）。
type procTree struct{ tree *proctree.Tree }

// attachProcessTree 在 cmd.Start 成功后、等待前调用：Attach Job Object；
// 失败返回 nil（fail-open），killTree 走 taskkill / Process.Kill 兜底。
func attachProcessTree(cmd *exec.Cmd) *procTree {
	tr := proctree.Attach(cmd)
	if tr == nil {
		return nil
	}
	return &procTree{tree: tr}
}

// close 关 job 句柄（KILL_ON_JOB_CLOSE 顺带结束后代）；nil 安全。
func (t *procTree) close() {
	if t == nil {
		return
	}
	t.tree.Close()
}

// killTree 杀进程及其子树：Job 整树击杀→taskkill→Process.Kill 的回落链在
// proctree.Tree.Kill；本层沿用 void 调用面（错误不向 mcp 调用方扩散）。
func killTree(t *procTree, cmd *exec.Cmd) {
	var tr *proctree.Tree
	if t != nil {
		tr = t.tree
	}
	tr.Kill(cmd) // 既有 void 语义：Kill 内部已走完兜底链，最终失败不改变返回结构
}
