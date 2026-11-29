// guardrules_test.go：/api/guard/rules 端点矩阵。假根 fixture
// （guard-rules.json 手工构造，不触真实数据根）；写接口鉴权 401。
// （tune 建议 guard-rule「采纳即合入」链测试已随通道退役删除，
// 2026-09-14 拍板，见 guardrules.go 尾注。）
package httpapi

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"zb/internal/guard"
	"zb/internal/ops"
)

// newGuardRulesServer 起带 ops 的测试服务（无 ZCode fixture——本面只关心
// ops 布局推导的数据根与 token）。
func newGuardRulesServer(t *testing.T) (*httptest.Server, ops.Dirs) {
	t.Helper()
	root := t.TempDir()
	dirs := ops.NewDirs(root)
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	runner := ops.NewRunner(dirs, "")
	runner.Timeout = 300 * time.Millisecond
	ts := httptest.NewServer(newTestAPITok(t, seedStore(t),
		createTokenFile(t, testToken), WithOps(dirs, runner)).Handler())
	t.Cleanup(ts.Close)
	return ts, dirs
}

// assertNoImplRun 断言 runs.jsonl 无 impl 行（确定性通道不拉 agent 的
// 进程内等价断言——替代已退役的 fake Execer 计数）。
func assertNoImplRun(t *testing.T, dirs ops.Dirs) {
	t.Helper()
	runs, err := ops.ListRuns(dirs)
	if err != nil {
		t.Fatal(err)
	}
	for _, rc := range runs {
		if rc.Task == ops.TaskImpl {
			t.Fatalf("确定性通道不应拉 impl（runs 已有 impl 行）: %+v", rc)
		}
	}
}

func TestGuardRulesAPI(t *testing.T) {
	t.Parallel()
	ts, dirs := newGuardRulesServer(t)
	dataRoot := filepath.Dir(dirs.Root)

	// 文件缺失：GET 返回内置清单（8 条，R-secret 2026-10-21 入列）+空
	// user/hints（fail-open）。
	code, m := getJSON(t, ts.URL+"/api/guard/rules")
	if code != 200 {
		t.Fatalf("GET code=%d", code)
	}
	builtin, _ := m["builtin"].([]any)
	if len(builtin) != 16 { // 9 条命令围栏（+R-sleep 2026-11-15）+ 4 条流程拦截器 + 执行纪律强制化三条（2026-11-16）；R-dispatch-cli 已于 2026-11-26 随 zb dispatch 退役
		t.Fatalf("内置规则应 16 条: %v", builtin)
	}
	if b0, _ := builtin[0].(map[string]any); b0["enabled"] != true || b0["kind"] != "deny" {
		t.Fatalf("内置首条缺省应启用+deny: %v", b0)
	}
	// 已退役规则不得再入清单。
	for _, b := range builtin {
		if bm, _ := b.(map[string]any); bm["id"] == "R-dispatch-cli" {
			t.Fatalf("已退役 R-dispatch-cli 不得入清单: %v", bm)
		}
	}
	if ur, _ := m["user_rules"].([]any); len(ur) != 0 {
		t.Fatalf("文件缺失时 user_rules 应空: %v", ur)
	}

	// POST 鉴权：无 token 401（withWriteToken 统一拦截）。
	if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", "",
		map[string]any{"action": "toggle_builtin", "id": "R-pyc", "enabled": false}); code != 401 {
		t.Fatalf("无 token 应 401: %d %v", code, m)
	}

	// toggle_builtin：未知 id 400；合法→落盘回显。
	if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "toggle_builtin", "id": "R-nope", "enabled": false}); code != 400 {
		t.Fatalf("未知内置 id 应 400: %d %v", code, m)
	}
	code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "toggle_builtin", "id": "R-pyc", "enabled": false})
	if code != 200 {
		t.Fatalf("toggle_builtin 应 200: %d %v", code, m)
	}
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatalf("落盘后 LoadRules: %v", err)
	}
	if o, ok := rf.BuiltinOverrides["R-pyc"]; !ok || o.Enabled {
		t.Fatalf("R-pyc 应已关闭（enabled=false）: %+v", rf.BuiltinOverrides)
	}
	if len(rf.UserRules) != 0 {
		t.Fatalf("骨架起步 user_rules 应空: %v", rf.UserRules)
	}

	// add_user：非法矩阵 400（kind/pattern 空/正则非法/reason 空）。
	for _, bad := range []map[string]any{
		{"action": "add_user", "rule": map[string]any{"kind": "bogus", "tool": "bash", "pattern": "x", "reason": "r"}},
		{"action": "add_user", "rule": map[string]any{"kind": "deny", "tool": "bash", "pattern": "", "reason": "r"}},
		{"action": "add_user", "rule": map[string]any{"kind": "deny", "tool": "bash", "pattern": "(unclosed", "reason": "r"}},
		{"action": "add_user", "rule": map[string]any{"kind": "deny", "tool": "bash", "pattern": "x", "reason": ""}},
	} {
		if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken, bad); code != 400 {
			t.Fatalf("非法规则应 400: %d %v", code, m)
		}
	}
	// 合法 add_user：id 缺省自动分配 U-001，source 补 manual。
	code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "add_user", "rule": map[string]any{
			"kind": "ask", "tool": "any", "pattern": `rsync\s+--delete`, "reason": "确认方向"}})
	if code != 200 {
		t.Fatalf("add_user 应 200: %d %v", code, m)
	}
	urs, _ := m["user_rules"].([]any)
	if len(urs) != 1 {
		t.Fatalf("回显应含 1 条用户规则: %v", m)
	}
	ur0, _ := urs[0].(map[string]any)
	if ur0["id"] != "U-001" || ur0["source"] != "manual" || ur0["enabled"] != true {
		t.Fatalf("add_user 补默认不符: %v", ur0)
	}

	// toggle_user：不存在 404；合法→开关翻转落盘。
	if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "toggle_user", "id": "U-999", "enabled": false}); code != 404 {
		t.Fatalf("toggle_user 不存在应 404: %d %v", code, m)
	}
	if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "toggle_user", "id": "U-001", "enabled": false}); code != 200 {
		t.Fatalf("toggle_user 应 200: %d %v", code, m)
	}
	rf, err = guard.LoadRules(dataRoot)
	if err != nil || rf.UserRules[0].Enabled {
		t.Fatalf("toggle_user 未落盘: %+v %v", rf.UserRules, err)
	}

	// remove_user：不存在 404；合法→删除后文件只剩空数组。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "remove_user", "id": "U-001"}); code != 200 {
		t.Fatalf("remove_user 应 200")
	}
	rf, err = guard.LoadRules(dataRoot)
	if err != nil || len(rf.UserRules) != 0 {
		t.Fatalf("remove 后 user_rules 应空: %+v %v", rf.UserRules, err)
	}

	// 未知 action 400。
	if code, _ := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "bogus"}); code != 400 {
		t.Fatal("未知 action 应 400")
	}
	assertNoImplRun(t, dirs)
}

// TestGuardRulesAPIBadFile：文件存在但坏 JSON——GET 照常（内置清单），
// POST 拒绝覆盖（fail-closed 500）。
func TestGuardRulesAPIBadFile(t *testing.T) {
	t.Parallel()
	ts, dirs := newGuardRulesServer(t)
	dataRoot := filepath.Dir(dirs.Root)
	if err := os.WriteFile(guard.RulesFilePath(dataRoot), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, m := getJSON(t, ts.URL+"/api/guard/rules")
	if code != 200 {
		t.Fatalf("坏文件 GET 应 200（fail-open 内置清单）: %d", code)
	}
	if b, _ := m["builtin"].([]any); len(b) != 16 {
		t.Fatalf("坏文件 GET 仍应含 16 内置: %v", b)
	}
	if code, m := doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
		map[string]any{"action": "toggle_builtin", "id": "R-pyc", "enabled": false}); code != 500 {
		t.Fatalf("坏文件 POST 应 500 拒绝覆盖: %d %v", code, m)
	}
}

// TestGuardRulesAPIRetiredBuiltinHidden 存量规则文件含已退役内置规则的孤儿
// 覆盖键（R-dispatch-cli，2026-11-26 随 zb dispatch 代码删除）：GET 照常
// 200、清单不含已退役 id、同文件其余规则的显式关闭照常外显、GET 不改写
// 用户文件（孤儿键原样保留）。
func TestGuardRulesAPIRetiredBuiltinHidden(t *testing.T) {
	t.Parallel()
	ts, dirs := newGuardRulesServer(t)
	dataRoot := filepath.Dir(dirs.Root)
	if err := guard.SaveRules(dataRoot, guard.RulesFile{BuiltinOverrides: map[string]guard.BuiltinOverride{
		"R-dispatch-cli": {Enabled: false}, // 生产存量形态：旧版 zb rule disable 写下的条目
		"R-pyc":          {Enabled: false},
	}}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	if rf, err := guard.LoadRules(dataRoot); err != nil {
		t.Fatalf("孤儿键不得致规则文件不可读: %v", err)
	} else if _, ok := rf.BuiltinOverrides["R-dispatch-cli"]; !ok {
		t.Fatalf("夹具应含孤儿覆盖键: %s", before)
	}
	code, m := getJSON(t, ts.URL+"/api/guard/rules")
	if code != 200 {
		t.Fatalf("GET code=%d", code)
	}
	builtin, _ := m["builtin"].([]any)
	if len(builtin) != 16 {
		t.Fatalf("内置规则应 16 条: %v", builtin)
	}
	var pyc map[string]any
	for _, b := range builtin {
		bm, _ := b.(map[string]any)
		if bm["id"] == "R-dispatch-cli" {
			t.Fatalf("已退役规则不得外显: %v", bm)
		}
		if bm["id"] == "R-pyc" {
			pyc = bm
		}
	}
	if pyc == nil || pyc["enabled"] != false {
		t.Fatalf("R-pyc 显式关闭应照常外显: %v", pyc)
	}
	after, err := os.ReadFile(guard.RulesFilePath(dataRoot))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("GET 不得改写规则文件（孤儿键原样保留）")
	}
}

// TestGuardRulesPostConcurrent：8 路 goroutine 并发 POST（4 路 add_user +
// 4 路 toggle_builtin 交替）——guardRulesMu 全临界区下终态无丢失（v7
// tune-status 同型教训的回归锚点，修复轮 1）。
func TestGuardRulesPostConcurrent(t *testing.T) {
	t.Parallel()
	ts, dirs := newGuardRulesServer(t)
	dataRoot := filepath.Dir(dirs.Root)

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			var code int
			var m map[string]any
			if i%2 == 0 {
				code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
					map[string]any{"action": "add_user", "rule": map[string]any{
						"kind": "deny", "tool": "bash", "pattern": fmt.Sprintf("pat-%d", i), "reason": "r"}})
			} else {
				code, m = doReq(t, "POST", ts.URL+"/api/guard/rules", testToken,
					map[string]any{"action": "toggle_builtin", "id": "R-pyc", "enabled": i%4 == 1})
			}
			if code != 200 {
				errs <- fmt.Errorf("goroutine %d: code=%d %v", i, code, m)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	// 终态断言：4 条 add_user 全部落盘（无丢失）；override 恰存在（值可为
	// true/false——4 路奇数 toggle 的最后写入者胜，但键必须在）。
	rf, err := guard.LoadRules(dataRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(rf.UserRules) != 4 {
		t.Fatalf("并发后用户规则应恰 4 条（无丢失），得 %d: %+v", len(rf.UserRules), rf.UserRules)
	}
	pats := map[string]bool{}
	ids := map[string]bool{}
	for _, u := range rf.UserRules {
		pats[u.Pattern] = true
		ids[u.ID] = true
	}
	for i := 0; i < n; i += 2 {
		if !pats[fmt.Sprintf("pat-%d", i)] {
			t.Fatalf("pattern pat-%d 丢失: %+v", i, rf.UserRules)
		}
	}
	if len(ids) != 4 {
		t.Fatalf("4 条规则 id 应互异（NextUserID 并发无重号），得 %v", ids)
	}
	if _, ok := rf.BuiltinOverrides["R-pyc"]; !ok {
		t.Fatal("toggle_builtin 并发后 override 键应存在")
	}
	// 首建骨架种子注入（修复轮 2 serve 侧路径）：并发 POST 首写文件时
	// hints 应含 5 条种子。
	if len(rf.Hints) != len(guard.SeedHints()) {
		t.Fatalf("serve 首建骨架应注入 %d 条种子 hints，得 %d", len(guard.SeedHints()), len(rf.Hints))
	}
}
