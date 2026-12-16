//go:build !windows

package proctree

// proctree_unix_test.go：Unix 下 Configure/Attach/Kill/Close 的进程组基本行为。

import (
	"os/exec"
	"testing"
)

func TestUnixConfigureSetsPgid(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	Configure(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("Configure 应设置 Setpgid: %+v", cmd.SysProcAttr)
	}
}

func TestUnixAttachNilAndKillGroup(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	Configure(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 sleep: %v", err)
	}
	tree := Attach(cmd)
	if tree != nil {
		tree.Close()
		t.Fatal("Unix Attach 应返回 nil")
	}
	if err := tree.Kill(cmd); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("Kill 返回错误: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("Kill 后 Wait 应返回非 nil")
	}
	tree.Close()
	tree.Close()
	var nilTree *Tree
	nilTree.Close()
}
