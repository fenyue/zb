package mcpbridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestCachePutOpenRoundTrip：Put 原子写后重新 OpenCache 能读回全部字段。
func TestCachePutOpenRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bridge", "exa")
	c, err := OpenCache(dir)
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	if _, ok := c.InitializeResult(); ok {
		t.Error("新目录不应有 initialize 缓存")
	}
	if _, _, ok := c.ToolsList(); ok {
		t.Error("新目录不应有工具清单缓存")
	}

	initRes := json.RawMessage(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}}}`)
	toolsRes := json.RawMessage(`{"tools":[{"name":"web_search_exa"}]}`)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	if err := c.Put(initRes, toolsRes, now); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// 磁盘形态：四个约定字段齐全，工具清单是 {"tools":[…]} 对象。
	b, err := os.ReadFile(filepath.Join(dir, "cache.json"))
	if err != nil {
		t.Fatalf("读 cache.json: %v", err)
	}
	var f map[string]any
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("cache.json 不是合法 JSON: %v", err)
	}
	for _, key := range []string{"initialize_at", "initialize_result", "tools_at", "tools_result"} {
		if _, ok := f[key]; !ok {
			t.Errorf("cache.json 缺字段 %s: %s", key, b)
		}
	}
	if _, ok := f["tools_result"].(map[string]any)["tools"]; !ok {
		t.Errorf("tools_result 不是 {tools:[…]} 形态: %s", b)
	}
	// 目录里不得残留临时文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读缓存目录: %v", err)
	}
	for _, e := range entries {
		if e.Name() != "cache.json" {
			t.Errorf("缓存目录残留文件 %q", e.Name())
		}
	}

	c2, err := OpenCache(dir)
	if err != nil {
		t.Fatalf("重新 OpenCache: %v", err)
	}
	gotInit, ok := c2.InitializeResult()
	if !ok || !sameJSON(gotInit, initRes) {
		t.Errorf("initialize 缓存 = %s（ok=%v）, want %s", gotInit, ok, initRes)
	}
	gotTools, at, ok := c2.ToolsList()
	if !ok || !sameJSON(gotTools, toolsRes) {
		t.Errorf("tools 缓存 = %s（ok=%v）, want %s", gotTools, ok, toolsRes)
	}
	if !at.Equal(now) {
		t.Errorf("tools_at = %s, want %s", at, now)
	}
}

// TestCacheCorruptTreatedAsEmpty：损坏文件视为空缓存，不报错且可被 Put 覆盖修复。
func TestCacheCorruptTreatedAsEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "cache.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("准备损坏缓存: %v", err)
	}
	c, err := OpenCache(dir)
	if err != nil {
		t.Fatalf("OpenCache 损坏文件: %v", err)
	}
	if _, ok := c.InitializeResult(); ok {
		t.Error("损坏文件不应读出 initialize 缓存")
	}
	if _, _, ok := c.ToolsList(); ok {
		t.Error("损坏文件不应读出工具清单缓存")
	}
	toolsRes := json.RawMessage(`{"tools":[]}`)
	if err := c.Put(nil, toolsRes, time.Now()); err != nil {
		t.Fatalf("覆盖损坏缓存: %v", err)
	}
	c2, err := OpenCache(dir)
	if err != nil {
		t.Fatalf("重新 OpenCache: %v", err)
	}
	if got, _, ok := c2.ToolsList(); !ok || !sameJSON(got, toolsRes) {
		t.Errorf("修复后的工具缓存 = %s（ok=%v）, want %s", got, ok, toolsRes)
	}
}

// TestCachePutNilKeepsItems：Put 某参数为 nil 时保留对应旧值（含时间戳）。
func TestCachePutNilKeepsItems(t *testing.T) {
	c, err := OpenCache(t.TempDir())
	if err != nil {
		t.Fatalf("OpenCache: %v", err)
	}
	init1 := json.RawMessage(`{"protocolVersion":"v1"}`)
	tools1 := json.RawMessage(`{"tools":[{"name":"a"}]}`)
	tools2 := json.RawMessage(`{"tools":[{"name":"b"}]}`)
	init2 := json.RawMessage(`{"protocolVersion":"v2"}`)
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)

	if err := c.Put(init1, tools1, t1); err != nil {
		t.Fatalf("Put#1: %v", err)
	}
	if err := c.Put(nil, tools2, t2); err != nil {
		t.Fatalf("Put#2: %v", err)
	}
	gotInit, ok := c.InitializeResult()
	if !ok || !sameJSON(gotInit, init1) {
		t.Errorf("Put(nil, tools) 后 initialize = %s, want %s", gotInit, init1)
	}
	gotTools, at, ok := c.ToolsList()
	if !ok || !sameJSON(gotTools, tools2) || !at.Equal(t2) {
		t.Errorf("Put(nil, tools) 后 tools = %s at=%s, want %s at=%s", gotTools, at, tools2, t2)
	}
	if err := c.Put(init2, nil, t3); err != nil {
		t.Fatalf("Put#3: %v", err)
	}
	gotTools, at, ok = c.ToolsList()
	if !ok || !sameJSON(gotTools, tools2) || !at.Equal(t2) {
		t.Errorf("Put(init, nil) 后 tools 应保留旧值: %s at=%s", gotTools, at)
	}
	gotInit, ok = c.InitializeResult()
	if !ok || !sameJSON(gotInit, init2) {
		t.Errorf("Put(init, nil) 后 initialize = %s, want %s", gotInit, init2)
	}
}

// TestCacheNilReceiver：nil *Cache 的读方法安全（Config.Cache 可为 nil），Put 报错。
func TestCacheNilReceiver(t *testing.T) {
	var c *Cache
	if _, ok := c.InitializeResult(); ok {
		t.Error("nil Cache.InitializeResult ok = true, want false")
	}
	if _, _, ok := c.ToolsList(); ok {
		t.Error("nil Cache.ToolsList ok = true, want false")
	}
	if err := c.Put(json.RawMessage(`{}`), nil, time.Now()); err == nil {
		t.Error("nil Cache.Put 应为错误")
	}
}
