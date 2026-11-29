// ops_adversarial_test.go：tester 对抗补充（2026-09-14 复验）——F4 验收
// 矩阵外的错误路径：SaveConfig 失败时 POST /api/ops/schedule 必须保持旧
// 错误语义（500+error），不得被 fillScheduleDerived 污染成 200 派生响应。
//
// 失败注入（零真实环境，按平台分支）：
//   - Windows：chmod config.json 只读——MoveFileEx(REPLACE_EXISTING) 覆写
//     只读目标失败（atomicWrite 的 rename 步报错）；
//   - Unix：chmod 数据根 0500——CreateTemp 落临时文件失败。
package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOpsSchedulePostSaveFailsKeepsErrorSemantics(t *testing.T) {
	t.Parallel()
	ts, dirs, _ := newOpsServer(t)

	// 前置：成功保存一次，确保 config.json 存在且可正常加载（后续失败
	// 必须来自保存阶段而非读取阶段）。
	if code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"time": "10:30"}); code != 200 {
		t.Fatalf("前置保存应成功: code=%d %v", code, m)
	}
	cfgPath := filepath.Join(dirs.Root, "config.json")
	if runtime.GOOS == "windows" {
		if err := os.Chmod(cfgPath, 0o444); err != nil {
			t.Skipf("置只读属性失败（环境不支持，跳过）: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o644) })
	} else {
		if err := os.Chmod(dirs.Root, 0o500); err != nil {
			t.Skipf("收紧目录权限失败（环境不支持，跳过）: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dirs.Root, 0o755) })
	}

	code, m := doReq(t, "POST", ts.URL+"/api/ops/schedule", testToken,
		map[string]any{"time": "11:30"})
	if code != http.StatusInternalServerError {
		t.Fatalf("SaveConfig 失败应保持旧错误语义 500, got %d %v", code, m)
	}
	if m["error"] == nil || m["error"] == "" {
		t.Fatalf("500 响应应含非空 error 字段: %v", m)
	}
	if _, has := m["api_key_set"]; has {
		t.Fatalf("错误响应不得混入派生字段（helper 污染响应）: %v", m)
	}
}
