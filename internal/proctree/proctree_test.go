package proctree

// proctree_test.go：跨平台基本行为（nil 接收者/未启动/空 Cmd 安全路径）；
// 平台专属断言见 proctree_windows_test.go / proctree_unix_test.go。

import (
	"os/exec"
	"testing"
)

func TestNilReceiverAndUnstartedSafety(t *testing.T) {
	var nilTree *Tree
	nilTree.Close()

	if err := nilTree.Kill(nil); err != nil {
		t.Fatalf("nil Tree + nil Cmd Kill 应返回 nil: %v", err)
	}
	if err := nilTree.Kill(&exec.Cmd{}); err != nil {
		t.Fatalf("nil Tree + Process=nil Kill 应返回 nil: %v", err)
	}

	unstarted := exec.Command("zb-proctree-nonexistent-binary")
	Configure(unstarted)
	if tree := Attach(unstarted); tree != nil {
		tree.Close()
		t.Fatalf("未启动命令（Process=nil）Attach 应返回 nil")
	}
	if tree := Attach(nil); tree != nil {
		tree.Close()
		t.Fatalf("Attach(nil) 应返回 nil")
	}
	if err := nilTree.Kill(unstarted); err != nil {
		t.Fatalf("未启动命令 Kill 应返回 nil: %v", err)
	}
}

func TestConfigureNilSafe(t *testing.T) {
	Configure(nil)
}
