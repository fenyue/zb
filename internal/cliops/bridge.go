// bridge.go：`zb bridge adopt|detach|status` 的配置层（internal/cliops）。
//
// 只维护 config.json 的 mcp.servers.<name> 一个条目：读改写复用 install.go
// 的 loadConfig / saveConfigAtomic（其余键与其它 server 条目原样保留），
// 桥接条目的形态与 env 编解码全在 internal/mcpbridge/entry.go，本文件不
// 复制协议知识。adopt 写盘前滚动备份 config.json.bridge.bak-<时间戳>，
// 只保留最近 3 份（照 httpapi backupSettingsFile 范式；本包禁 import httpapi）。
package cliops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"zb/internal/mcpbridge"
)

const (
	// bridgeBackupKeep 是 adopt/detach 前配置备份的滚动保留份数。
	bridgeBackupKeep = 3
)

// ErrBridgeEntryNotFound 表示 adopt 的目标 server 条目不存在（名字打错或新机
// 尚未配置）：CLI 据此按「先配置」报错而不是静默成功。
var ErrBridgeEntryNotFound = errors.New("mcp.servers 中不存在该条目")

// bridgeWarmPolicy 是 adopt 预热缓存使用的策略；生产=DefaultPolicy，
// 测试替换为毫秒级副本避免真实等待。
var bridgeWarmPolicy = mcpbridge.DefaultPolicy()

// BridgeStatus 是单个 MCP server 条目的桥接状态（`zb bridge status` 与
// doctor 共用）。
type BridgeStatus struct {
	Name           string        // mcp.servers 的键
	State          string        // bridged | direct | absent
	ExePath        string        // 桥接条目的 command（非桥接为空）
	ExeExists      bool          // ExePath 是否存在且不是目录
	CommandMatches bool          // ExePath 是否等于本次调用方的 exe
	CacheAge       time.Duration // 缓存文件年龄；无缓存为 0
}

// BridgeAdopt 把 mcp.servers.<name> 从 http 形态切到桥接形态；已是桥接形态
// 时把 command/args 刷成当前 exe 与数据目录（env 损坏则显式报错）。
// 条目不存在返回 ErrBridgeEntryNotFound（名字打错不能被当成成功）。
// 写盘前备份 config.json（滚动保留 3 份）；保存成功后预热缓存（失败只告警）。
func BridgeAdopt(cfgPath, exePath, dbDir, name string) (changed bool, err error) {
	if name == "" {
		return false, fmt.Errorf("桥接服务器名不能为空")
	}
	if !filepath.IsAbs(dbDir) {
		return false, fmt.Errorf("数据目录必须绝对：%s", dbDir)
	}
	cfg, _, err := loadConfig(cfgPath)
	if err != nil {
		return false, err
	}
	// 写盘前自证基准：本次改写只允许动 mcp.servers.<name> 这一个键。
	before, err := bridgeConfigSnapshot(cfg, name)
	if err != nil {
		return false, err
	}
	serversOf := bridgeServers(cfg)
	entry, ok := serversOf[name].(map[string]any)
	if !ok {
		return false, fmt.Errorf("%w: mcp.servers.%s（先配置该 server 再 adopt）", ErrBridgeEntryNotFound, name)
	}
	// 先在副本上完整构造，确认条目可安全切换后再备份与原地改写
	//（备份只在确定要写时产生；BuildBridged 的校验失败不落任何文件）。
	probe, err := bridgeEntryCopy(entry)
	if err != nil {
		return false, err
	}
	if perr := mcpbridge.BuildBridged(probe, exePath, dbDir, name); perr != nil {
		if mcpbridge.IsBridged(entry) {
			return false, fmt.Errorf("mcp.servers.%s 已是桥接形态但 env 损坏: %w（修复 env，或从 config.json.bridge.bak-* 手工恢复）", name, perr)
		}
		return false, fmt.Errorf("mcp.servers.%s 不能切换为桥接形态: %w", name, perr)
	}
	if reflect.DeepEqual(probe, entry) {
		return false, nil // 已桥接且 exe/数据目录均为最新：不写盘
	}
	if err := backupConfigRolling(cfgPath); err != nil {
		return false, err
	}
	if err := mcpbridge.BuildBridged(entry, exePath, dbDir, name); err != nil {
		return false, fmt.Errorf("mcp.servers.%s 不能切换为桥接形态: %w", name, err)
	}
	if err := assertOnlyEntryChanged(cfgPath, cfg, before, name); err != nil {
		return false, err
	}
	if err := saveConfigAtomic(cfgPath, cfg); err != nil {
		return false, err
	}
	warmBridgeCache(dbDir, name, entry)
	return true, nil
}

// assertOnlyEntryChanged 复核「目标条目以外的配置逐键未变」：深拷贝快照与
// 当前 cfg 去掉目标条目后 DeepEqual，不一致即拒绝写盘（内部断言，防改写
// 误伤其它 server/顶层键）。
func assertOnlyEntryChanged(cfgPath string, cfg, before map[string]any, name string) error {
	after, err := bridgeConfigSnapshot(cfg, name)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(before, after) {
		return fmt.Errorf("内部断言失败：改写动了 mcp.servers.%s 以外的配置（%s 未写盘）", name, cfgPath)
	}
	return nil
}

// bridgeConfigSnapshot 深拷贝 config 并移除目标 server 条目，供写前比较。
func bridgeConfigSnapshot(cfg map[string]any, name string) (map[string]any, error) {
	out, err := bridgeEntryCopy(cfg)
	if err != nil {
		return nil, err
	}
	if mcp, ok := out["mcp"].(map[string]any); ok {
		if servers, ok := mcp["servers"].(map[string]any); ok {
			delete(servers, name)
		}
	}
	return out, nil
}

// warmBridgeCache 在 adopt 写盘后预热缓存；失败只向 stderr 告警（adopt 已成功，
// 桥接首启会自行同步取上游）。缓存目录 <数据根>/bridge/<name>/。
func warmBridgeCache(dbDir, name string, entry map[string]any) {
	spec, _, err := mcpbridge.ParseBridged(entry)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zb bridge: 预热缓存跳过（env 不可解析）: %v\n", err)
		return
	}
	p := bridgeWarmPolicy
	ctx := context.Background()
	if p.ControlBudget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*p.ControlBudget)
		defer cancel()
	}
	if err := mcpbridge.WarmCache(ctx, filepath.Dir(dbDir), name, spec, p); err != nil {
		fmt.Fprintf(os.Stderr, "zb bridge: 预热缓存失败（不影响 adopt）: %v\n", err)
	}
}

// BridgeDetach 从 env.ZB_BRIDGE_ORIGINAL 还原原始条目（含全部原始键）。
// 只依赖 ORIGINAL：ZB_BRIDGE_UPSTREAM 被删/改坏时仍可还原。
// timeoutMs 只在原条目本来就有该键、或桥接期间用户确实改过（值≠
// BridgeTimeoutMs 缺省注入值）时回写——避免 detach 凭空多出一个键把 ZCode
// 的 30s 缺省改成 60s。桥接期间被改过的 enabled/alwaysLoad/isolation 取当前值。
// 写盘前同样做滚动备份。条目不存在或不是桥接形态 → changed=false。
func BridgeDetach(cfgPath, name string) (changed bool, err error) {
	if name == "" {
		return false, fmt.Errorf("桥接服务器名不能为空")
	}
	cfg, _, err := loadConfig(cfgPath)
	if err != nil {
		return false, err
	}
	before, err := bridgeConfigSnapshot(cfg, name)
	if err != nil {
		return false, err
	}
	servers := bridgeServers(cfg)
	entry, ok := servers[name].(map[string]any)
	if !ok || !mcpbridge.IsBridged(entry) {
		return false, nil
	}
	original, err := restoreBridgedEntry(entry)
	if err != nil {
		return false, fmt.Errorf("无法还原 mcp.servers.%s: %w（可从 config.json.bridge.bak-* 手工恢复）", name, err)
	}
	if err := backupConfigRolling(cfgPath); err != nil {
		return false, err
	}
	servers[name] = original
	if err := assertOnlyEntryChanged(cfgPath, cfg, before, name); err != nil {
		return false, err
	}
	if err := saveConfigAtomic(cfgPath, cfg); err != nil {
		return false, err
	}
	return true, nil
}

// restoreBridgedEntry 从 ZB_BRIDGE_ORIGINAL 还原原始条目，并按规则合并桥接
// 期间用户改过的运行键：timeoutMs 只在原条目本来就有、或当前值不是 adopt
// 注入的缺省值（BridgeTimeoutMs）时回写；enabled/alwaysLoad/isolation 只要
// 当前条目存在就取当前值。detach 与 uninstall 共用（uninstall 的桥接还原
// 等价 detach）。
func restoreBridgedEntry(entry map[string]any) (map[string]any, error) {
	original, err := mcpbridge.ParseOriginal(entry)
	if err != nil {
		return nil, err
	}
	if _, had := original["timeoutMs"]; had {
		if v, has := entry["timeoutMs"]; has {
			original["timeoutMs"] = v
		}
	} else if v, has := entry["timeoutMs"]; has && v != mcpbridge.BridgeTimeoutMs {
		original["timeoutMs"] = v
	}
	for _, key := range []string{"enabled", "alwaysLoad", "isolation"} {
		if v, has := entry[key]; has {
			original[key] = v
		}
	}
	return original, nil
}

// BridgeStatuses 列出 mcp.servers 下全部对象条目的桥接状态（按名字排序）。
// config.json 不存在视为空列表。
// 命名说明：计划原稿的 type BridgeStatus 与 func BridgeStatus 在 Go 里不能
// 同名共存，函数取复数形式（返回值仍是 []BridgeStatus）。
func BridgeStatuses(cfgPath, exePath, dbDir string) ([]BridgeStatus, error) {
	cfg, _, err := loadConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	servers := bridgeServers(cfg)
	dataRoot := filepath.Dir(dbDir)
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]BridgeStatus, 0, len(names))
	for _, name := range names {
		entry, ok := servers[name].(map[string]any)
		if !ok {
			continue
		}
		st := BridgeStatus{Name: name, State: "direct"}
		if mcpbridge.IsBridged(entry) {
			st.State = "bridged"
			st.ExePath = cmdString(entry["command"])
			st.CommandMatches = samePath(st.ExePath, exePath)
			if info, serr := os.Stat(st.ExePath); serr == nil && !info.IsDir() {
				st.ExeExists = true
			}
			cachePath := filepath.Join(dataRoot, "bridge", name, mcpbridge.CacheFileName)
			if info, serr := os.Stat(cachePath); serr == nil {
				st.CacheAge = time.Since(info.ModTime())
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// refreshBridgeEntries 把已有桥接条目的 command 刷成本次 install 的 exe
// 路径（否则 removeStaleMCPServers 会把 exe 迁移后的条目当旧注册删掉）。
// args 里的 --data/--name 保持 adopt 时的值（缓存与数据目录归属不随
// install 漂移）。返回刷新条数。
func refreshBridgeEntries(servers map[string]any, exePath string) int {
	if servers == nil {
		return 0
	}
	refreshed := 0
	for _, v := range servers {
		entry, ok := v.(map[string]any)
		if !ok || !mcpbridge.IsBridged(entry) {
			continue
		}
		if samePath(cmdString(entry["command"]), exePath) {
			continue
		}
		entry["command"] = exePath
		refreshed++
	}
	return refreshed
}

// bridgeServers 取 mcp.servers；缺失或类型损坏一律返回空 map（不写 config：
// adopt 对不存在的条目就是无操作）。
func bridgeServers(cfg map[string]any) map[string]any {
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	servers, ok := mcp["servers"].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return servers
}

// bridgeEntryCopy 用 JSON 往返复制条目（校验不污染原 map）。
func bridgeEntryCopy(entry map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("序列化条目: %w", err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("反序列化条目: %w", err)
	}
	return out, nil
}

// backupConfigRolling 写前备份 config.json 原文（0600 + 时间戳文件名 +
// 滚动保留 bridgeBackupKeep 份；文件名时间戳字典序=时序）。
// 备份失败由调用方拒写（宁可拒绝也不写无备份的配置）。
func backupConfigRolling(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("读配置备份源: %w", err)
	}
	dir, base := filepath.Dir(path), filepath.Base(path)
	ts := time.Now().Format("20060102-150405.000000000")
	dst := filepath.Join(dir, base+".bridge.bak-"+ts)
	for i := 1; i <= 100; i++ {
		if _, lerr := os.Lstat(dst); os.IsNotExist(lerr) {
			break
		}
		dst = filepath.Join(dir, fmt.Sprintf("%s.bridge.bak-%s-%d", base, ts, i))
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		return fmt.Errorf("写配置备份: %w", err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return fmt.Errorf("设置配置备份权限: %w", err)
	}
	olds, err := filepath.Glob(filepath.Join(dir, base+".bridge.bak-*"))
	if err != nil {
		return nil // 滚动清理失败不阻断主写路径
	}
	sort.Strings(olds)
	for len(olds) > bridgeBackupKeep {
		if rerr := os.Remove(olds[0]); rerr != nil && !os.IsNotExist(rerr) {
			return fmt.Errorf("清理旧配置备份: %w", rerr)
		}
		olds = olds[1:]
	}
	return nil
}
