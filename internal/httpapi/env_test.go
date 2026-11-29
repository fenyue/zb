// env_test.go：GET /api/env 环境速查端点契约测试——浏览排序（hit_count 降序
// + entry_id 稳定 tie-break）、行契约字段（id/handle/entry_id/tags/title/
// summary/hit_count/last_hit，full=0 时 body 整个省略）、q 检索、limit 校验
// 矩阵与回显、full=1 附全文、空库空数组、/api/stats env 计数。
package httpapi

import (
	"net/http/httptest"
	"testing"

	"zb/internal/store"
)

// seedEnv 灌入 3 条 env（hit_count 阶梯 30/20/10，tags host/network 维度），
// 排序断言的数据基础。
func seedEnv(t *testing.T, s *store.Store) {
	t.Helper()
	seed := []store.Payload{
		{Kind: store.KindEnv, Shard: "env", Ref: "env-win", EntryID: "env-win", Title: "Win11 主开发机", Tags: "host,windows",
			Summary: "Git Bash MSYS 环境", HitCount: 20, LastHit: "2026-11-17",
			Body: "# win11\n\n- shell: Git Bash\n- MSVC /utf-8"},
		{Kind: store.KindEnv, Shard: "env", Ref: "env-vm", EntryID: "env-vm", Title: "远程测试机（示例）", Tags: "host,vm",
			Summary: "LAN VM agent 端口（示例）", HitCount: 30, LastHit: "2026-11-16",
			Body: "# remote-vm\n\n- server :<port>"},
		{Kind: store.KindEnv, Shard: "env", Ref: "env-proxy", EntryID: "env-proxy", Title: "本地代理出口", Tags: "network",
			Summary: "127.0.0.1:7890", HitCount: 10,
			Body: "# proxy\n\nexport https_proxy=http://127.0.0.1:7890"},
	}
	for i, p := range seed {
		if _, _, err := s.PutEntry(p); err != nil {
			t.Fatalf("灌入 env %d: %v", i, err)
		}
	}
}

// newEnvServer 假根 store（2 lessons+1 knowledge+3 env）起测试服务器。
func newEnvServer(t *testing.T) *httptest.Server {
	t.Helper()
	s := seedStore(t)
	seedEnv(t, s)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	t.Cleanup(ts.Close)
	return ts
}

// TestEnvBrowseOrderAndShape：浏览模式 hit_count 降序、行契约七字段齐备、
// full=0 时 body 整个省略（键不存在，同 knowledgeItem 形状）。
func TestEnvBrowseOrderAndShape(t *testing.T) {
	t.Parallel()
	ts := newEnvServer(t)

	code, m := getJSON(t, ts.URL+"/api/env")
	if code != 200 {
		t.Fatalf("browse code=%d: %v", code, m)
	}
	results, _ := m["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("浏览应 3 条 env: %v", m)
	}
	// hit_count 降序：30(vm) → 20(win) → 10(proxy)
	for i, want := range []string{"env-vm", "env-win", "env-proxy"} {
		item, _ := results[i].(map[string]any)
		if item["entry_id"] != want {
			t.Errorf("第 %d 条 entry_id=%v, want %s（hit_count 降序）", i, item["entry_id"], want)
		}
	}
	first, _ := results[0].(map[string]any)
	if first["title"] != "远程测试机（示例）" || first["tags"] != "host,vm" ||
		first["summary"] != "LAN VM agent 端口（示例）" || first["hit_count"] != float64(30) ||
		first["last_hit"] != "2026-11-16" {
		t.Errorf("首行契约字段不符: %v", first)
	}
	if id, ok := first["id"].(float64); !ok || id < 1 {
		t.Errorf("id 应为正自增主键数值: %v", first["id"])
	}
	if _, ok := first["handle"]; !ok {
		t.Errorf("handle 键应存在（空串=无句柄映射）: %v", first)
	}
	if _, hasBody := first["body"]; hasBody {
		t.Errorf("full=0 时 body 应整个省略: %v", first)
	}
}

// TestEnvSearchLimitAndFull：q 检索、limit clamp+回显+校验矩阵、full=1 附全文。
func TestEnvSearchLimitAndFull(t *testing.T) {
	t.Parallel()
	ts := newEnvServer(t)

	// q=代理 唯一命中 env-proxy（FTS/LIKE 通道）
	code, m := getJSON(t, ts.URL+"/api/env?q=%E4%BB%A3%E7%90%86")
	if code != 200 {
		t.Fatalf("search code=%d: %v", code, m)
	}
	results, _ := m["results"].([]any)
	if len(results) != 1 || results[0].(map[string]any)["entry_id"] != "env-proxy" {
		t.Errorf("q=代理 应命中 env-proxy 一条: %v", m)
	}

	// limit=2 截断并回显生效 limit
	code, m = getJSON(t, ts.URL+"/api/env?limit=2")
	results, _ = m["results"].([]any)
	if code != 200 || len(results) != 2 || m["limit"] != float64(2) {
		t.Errorf("limit=2 应截 2 条并回显: code=%d limit=%v", code, m["limit"])
	}

	// limit 校验矩阵：非正整数/非数字一律 400
	for _, bad := range []string{"0", "-1", "abc"} {
		if code, m := getJSON(t, ts.URL+"/api/env?limit="+bad); code != 400 {
			t.Errorf("limit=%s 应 400, 实得 %d: %v", bad, code, m)
		}
	}

	// full=1 附非空全文
	code, m = getJSON(t, ts.URL+"/api/env?full=1&limit=1")
	results, _ = m["results"].([]any)
	first, _ := results[0].(map[string]any)
	if code != 200 || first["body"] == "" {
		t.Errorf("full=1 应附非空 body: code=%d body=%v", code, first["body"])
	}
}

// TestEnvEmptyStore：空库（无 env 条目）返回空数组而非 null（前端 settle
// 对 null 也能兜，但契约层 results 恒为数组与 lessons/knowledge 同口径）。
func TestEnvEmptyStore(t *testing.T) {
	t.Parallel()
	s := seedStore(t) // 2 lessons + 1 knowledge，无 env
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/env")
	if code != 200 {
		t.Fatalf("空库 code=%d: %v", code, m)
	}
	results, ok := m["results"].([]any)
	if !ok || len(results) != 0 {
		t.Errorf("空库应返回空数组（非 null）: %v", m)
	}
}

// TestStatsEnvCount：/api/stats 新增 env 键=kind=env 全库条目数。
func TestStatsEnvCount(t *testing.T) {
	t.Parallel()
	s := seedStore(t) // lessons=2 knowledge=1
	seedEnv(t, s)     // env=3
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/stats")
	if code != 200 || m["env"] != float64(3) {
		t.Errorf("stats env 应=3: code=%d %v", code, m)
	}
}
