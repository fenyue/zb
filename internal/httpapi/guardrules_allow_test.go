// guardrules_allow_test.go：/api/guard/rules 的 allow_paths 面——GET 空态
// 回显空数组、add_allow|remove_allow|update_allow 三动作（token 401/相对
// 路径 400/判重 400/不存在 404/目录与文件身份区分/自动目录识别/update
// 原位改写）、落盘经 SaveRules 单入口（LoadRules 读回核验）、管理面零
// headless 拉起。
package httpapi

import (
	"os"
	"path/filepath"
	"testing"

	"zb/internal/guard"
)

func TestGuardRulesAllowPathsAPI(t *testing.T) {
	t.Parallel()
	ts, dirs := newGuardRulesServer(t)
	dataRoot := filepath.Dir(dirs.Root)

	// GET 空态：allow_paths 恒为数组（空）。
	code, m := getJSON(t, ts.URL+"/api/guard/rules")
	if code != 200 {
		t.Fatalf("GET code=%d", code)
	}
	if ap, _ := m["allow_paths"].([]any); ap == nil || len(ap) != 0 {
		t.Fatalf("GET allow_paths 应空数组：%v", m["allow_paths"])
	}

	// 无 token 401（withWriteToken 统一拦截）。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", "",
		map[string]any{"action": "add_allow", "path": `E:\x\`}); code != 401 {
		t.Fatal("无 token 应 401")
	}

	// 相对路径/空路径/盘相对形态一律 400（管理面只收绝对与 ~/ 形态）。
	for _, bad := range []string{"rel/sub", "", `C:x`} {
		if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
			map[string]any{"action": "add_allow", "path": bad}); code != 400 {
			t.Fatalf("非法路径 %q 应 400: %d %v", bad, code, m)
		}
	}
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "remove_allow", "path": ""}); code != 400 {
		t.Fatal("remove_allow 空 path 应 400")
	}

	// add_allow 家目录形态 → 200 + 回显 + 落盘。
	code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_allow", "path": "~/notes/"})
	if code != 200 {
		t.Fatalf("add_allow 应 200: %d %v", code, m)
	}
	if ap, _ := m["allow_paths"].([]any); len(ap) != 1 || ap[0] != "~/notes/" {
		t.Fatalf("回显 allow_paths 不符：%v", m["allow_paths"])
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil || len(rf.AllowPaths) != 1 || rf.AllowPaths[0] != "~/notes/" {
		t.Fatalf("add_allow 落盘不符：%v %v", rf.AllowPaths, err)
	}

	// add_allow 绝对路径 + 文件/目录身份区分（E:\t\ 与 E:\t 并存）。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_allow", "path": `E:\t\`}); code != 200 {
		t.Fatal("add_allow 目录形态应 200")
	}
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_allow", "path": `E:\t`}); code != 200 {
		t.Fatal("add_allow 文件身份应与目录身份并存")
	}
	// 判重（normalize 等价形态）→ 400。
	if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_allow", "path": "e:/T/"}); code != 400 {
		t.Fatalf("normalize 等价条目应 400: %d %v", code, m)
	}

	// remove_allow 不存在 → 404；存在（等价形态定位）→ 200 + 落盘核验。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "remove_allow", "path": `X:\nope\`}); code != 404 {
		t.Fatal("remove_allow 不存在应 404")
	}
	if code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "remove_allow", "path": "~/notes/"}); code != 200 {
		t.Fatalf("remove_allow 应 200: %d %v", code, m)
	}
	rf, err = guard.LoadRules(dataRoot)
	if err != nil || len(rf.AllowPaths) != 2 {
		t.Fatalf("remove 后应剩 2 条：%v %v", rf.AllowPaths, err)
	}
	if ap, _ := m["allow_paths"].([]any); len(ap) != 2 {
		t.Fatalf("回显应剩 2 条：%v", m["allow_paths"])
	}
	assertNoImplRun(t, dirs)
}

// TestGuardRulesAllowUpdateAutoDir：update_allow 原位改写 + add/update 的
// 自动目录识别（2026-11-18 UI 诉求「免手动加 /、加错可改」）。真目录/文件
// 用 t.TempDir 构造（系统临时目录在模块根外，不进 testcache 输入键）。
func TestGuardRulesAllowUpdateAutoDir(t *testing.T) {
	t.Parallel()
	ts, dirs := newGuardRulesServer(t)
	dataRoot := filepath.Dir(dirs.Root)

	// 自动目录识别：真目录不带尾分隔符 → 补 `\`；真文件 → 原样不补。
	var code int
	var m map[string]any
	realDir := t.TempDir()
	code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_allow", "path": realDir})
	if code != 200 {
		t.Fatalf("add 真目录应 200: %d %v", code, m)
	}
	wantDir := realDir + `\`
	if ap, _ := m["allow_paths"].([]any); len(ap) != 1 || ap[0] != wantDir {
		t.Fatalf("真目录应自动补尾分隔符：%v", m["allow_paths"])
	}
	realFile := filepath.Join(realDir, "f.txt")
	if err := os.WriteFile(realFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_allow", "path": realFile})
	if code != 200 {
		t.Fatalf("add 真文件应 200: %d %v", code, m)
	}
	if ap, _ := m["allow_paths"].([]any); len(ap) != 2 || ap[1] != realFile {
		t.Fatalf("真文件应原样不补：%v", m["allow_paths"])
	}

	// update_allow：缺参 400 / 不存在 404 / 撞现有身份 400 / 原位改写 200。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "update_allow", "path": realFile}); code != 400 {
		t.Fatal("update 缺 new_path 应 400")
	}
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "update_allow", "path": `X:\nope`, "new_path": realDir}); code != 404 {
		t.Fatal("update 不存在应 404")
	}
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "update_allow", "path": realFile, "new_path": wantDir}); code != 400 {
		t.Fatal("update 撞现有目录身份应 400")
	}
	code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "update_allow", "path": realFile, "new_path": `E:\new\place\`})
	if code != 200 {
		t.Fatalf("update 原位改写应 200: %d %v", code, m)
	}
	if ap, _ := m["allow_paths"].([]any); len(ap) != 2 || ap[1] != `E:\new\place\` {
		t.Fatalf("update 应原位替换第 2 条：%v", m["allow_paths"])
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil || len(rf.AllowPaths) != 2 || rf.AllowPaths[1] != `E:\new\place\` {
		t.Fatalf("update 落盘不符：%v %v", rf.AllowPaths, err)
	}

	// 等价自身身份改写（e:/NEW/Place/ ≡ E:\new\place\）→ 200（判重排除自身）。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "update_allow", "path": "e:/NEW/Place/", "new_path": `E:\new\place\`}); code != 200 {
		t.Fatal("update 等价身份改写应 200")
	}
	assertNoImplRun(t, dirs)
}
