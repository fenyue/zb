package mcpbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// CacheFileName 是缓存文件名；目录由调用方指定（约定 <数据根>/bridge/<name>）。
// 导出给 doctor/status 判定缓存年龄（三处共用，避免字面量漂移）。
const CacheFileName = "cache.json"

// cacheFile 是 cache.json 的磁盘形态；字段名是跨版本契约，勿改名。
type cacheFile struct {
	InitializeAt     string          `json:"initialize_at,omitempty"`
	InitializeResult json.RawMessage `json:"initialize_result,omitempty"`
	ToolsAt          string          `json:"tools_at,omitempty"`
	ToolsResult      json.RawMessage `json:"tools_result,omitempty"`
}

// Cache 是上游 initialize 结果与工具清单的磁盘缓存（单文件 <dir>/cache.json，
// 临时文件 + Sync + Rename 原子写）。所有方法并发安全；缓存损坏一律按空缓存
// 处理（fail-open：桥接宁可重新请求上游，也不因缓存文件坏了拒绝服务）。
type Cache struct {
	path string

	mu      sync.RWMutex
	init    json.RawMessage
	initAt  time.Time
	tools   json.RawMessage
	toolsAt time.Time
}

// OpenCache 读缓存；文件缺失或损坏一律视为空缓存（返回可用的 *Cache，不报错），
// 只有目录无法创建才报错。
func OpenCache(dir string) (*Cache, error) {
	if dir == "" {
		return nil, errors.New("缓存目录为空")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建缓存目录: %w", err)
	}
	c := &Cache{path: filepath.Join(dir, CacheFileName)}
	b, err := os.ReadFile(c.path)
	if err != nil {
		// 缺失或不可读都按空缓存处理：桥接启动不因缓存降级而失败。
		return c, nil
	}
	var f cacheFile
	if err := json.Unmarshal(b, &f); err != nil {
		return c, nil
	}
	if init := cacheRaw(f.InitializeResult); init != nil {
		c.init = init
		c.initAt = cacheTime(f.InitializeAt)
	}
	if tools := cacheRaw(f.ToolsResult); tools != nil {
		c.tools = tools
		c.toolsAt = cacheTime(f.ToolsAt)
	}
	return c, nil
}

// cacheRaw 校验并复制一段缓存原文；缺失/null/非法 JSON 一律视为没有该缓存项。
func cacheRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" || !json.Valid(raw) {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// cacheTime 解析缓存时间戳。解析失败返回零值——零值在新鲜度判定里等同「无时间
// 信息」，按过期处理触发刷新（fail-open 方向），不把损坏的时间当新缓存。
func cacheTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// InitializeResult 返回缓存的上游 initialize result；没有缓存时 ok=false。
func (c *Cache) InitializeResult() (json.RawMessage, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.init == nil {
		return nil, false
	}
	return append(json.RawMessage(nil), c.init...), true
}

// ToolsList 返回缓存的 tools/list result 与写入时间；没有缓存时 ok=false。
func (c *Cache) ToolsList() (tools json.RawMessage, at time.Time, ok bool) {
	if c == nil {
		return nil, time.Time{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.tools == nil {
		return nil, time.Time{}, false
	}
	return append(json.RawMessage(nil), c.tools...), c.toolsAt, true
}

// state 返回四项快照，供 bridge 一次加锁判定新鲜度。返回值只读：写入方总是整体
// 替换切片，不会原地修改已返回的内容。
func (c *Cache) state() (init, tools json.RawMessage, initAt, toolsAt time.Time) {
	if c == nil {
		return nil, nil, time.Time{}, time.Time{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.init, c.tools, c.initAt, c.toolsAt
}

// Put 原子落盘；init 或 tools 为 nil 表示该项本次不更新（保留旧值）。
func (c *Cache) Put(init, tools json.RawMessage, now time.Time) error {
	if c == nil {
		return errors.New("缓存未初始化")
	}
	if init != nil && !json.Valid(init) {
		return errors.New("initialize 结果不是合法 JSON")
	}
	if tools != nil && !json.Valid(tools) {
		return errors.New("工具清单不是合法 JSON")
	}
	// 持锁写盘：保证并发 Put 的落盘顺序与内存状态一致，读者不会看到回退的旧值。
	c.mu.Lock()
	defer c.mu.Unlock()
	if init != nil {
		c.init = append(json.RawMessage(nil), init...)
		c.initAt = now
	}
	if tools != nil {
		c.tools = append(json.RawMessage(nil), tools...)
		c.toolsAt = now
	}
	f := cacheFile{}
	if c.init != nil {
		f.InitializeResult = c.init
		f.InitializeAt = c.initAt.UTC().Format(time.RFC3339Nano)
	}
	if c.tools != nil {
		f.ToolsResult = c.tools
		f.ToolsAt = c.toolsAt.UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("序列化缓存: %w", err)
	}
	if err := writeFileAtomic(c.path, b, 0o644); err != nil {
		return fmt.Errorf("写缓存: %w", err)
	}
	return nil
}

// writeFileAtomic 在目标同目录写临时文件、Sync 后 Rename，保证读者看到的是完整
// 的旧文件或完整的新文件（崩溃不留半截 JSON）。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".cache-*.tmp")
	if err != nil {
		return fmt.Errorf("创建缓存临时文件: %w", err)
	}
	name := tmp.Name()
	fail := func(op string, cause error) error {
		// 关闭与删除都尽力而为：主错误优先，辅助错误附在文本里便于排查。
		if cerr := tmp.Close(); cerr != nil {
			cause = fmt.Errorf("%w；关闭临时文件: %v", cause, cerr)
		}
		if rerr := os.Remove(name); rerr != nil {
			cause = fmt.Errorf("%w；删除临时文件: %v", cause, rerr)
		}
		return fmt.Errorf("%s: %w", op, cause)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail("写缓存临时文件", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("同步缓存临时文件", err)
	}
	if err := tmp.Close(); err != nil {
		if rerr := os.Remove(name); rerr != nil {
			return fmt.Errorf("关闭缓存临时文件: %w；删除: %v", err, rerr)
		}
		return fmt.Errorf("关闭缓存临时文件: %w", err)
	}
	if err := os.Chmod(name, perm); err != nil {
		if rerr := os.Remove(name); rerr != nil {
			return fmt.Errorf("设置缓存权限: %w；删除: %v", err, rerr)
		}
		return fmt.Errorf("设置缓存权限: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		if rerr := os.Remove(name); rerr != nil {
			return fmt.Errorf("替换缓存文件: %w；删除: %v", err, rerr)
		}
		return fmt.Errorf("替换缓存文件: %w", err)
	}
	return nil
}
