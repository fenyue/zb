// syncgit_prefix_test.go：prefixStillHolds 单测（审计 P2 2026-11-24 TOCTOU
// 最小修）——覆写前对最新 local 重检前缀；非前缀 fail-closed 报错。
package cliops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zb/internal/store"
)

func TestPrefixStillHolds(t *testing.T) {
	dataDir := t.TempDir()
	logPath := filepath.Join(dataDir, store.LogFile)
	incoming := []byte("a\nb\nc\n")

	// local 不存在（首同步）→ 空 local 恒前缀 → 放行。
	if err := prefixStillHolds(dataDir, incoming); err != nil {
		t.Fatalf("local 缺失应放行: %v", err)
	}

	// local=incoming 的前缀 → 放行。
	if err := os.WriteFile(logPath, []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	if err := prefixStillHolds(dataDir, incoming); err != nil {
		t.Fatalf("前缀应放行: %v", err)
	}

	// 检查-覆写窗口内 serve 追加了本地事件（a 后多了 x 行）→ 非前缀 →
	// 拒绝覆盖（fail-closed，报错须含「拒绝覆盖」指路语义）。
	if err := os.WriteFile(logPath, []byte("a\nx-local-only\n"), 0o644); err != nil {
		t.Fatalf("write local: %v", err)
	}
	err := prefixStillHolds(dataDir, incoming)
	if err == nil {
		t.Fatal("非 incoming 前缀必须拒绝")
	}
	if !strings.Contains(err.Error(), "拒绝覆盖") {
		t.Fatalf("报错应含「拒绝覆盖」语义，got %v", err)
	}
}
