package dualdispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zb/internal/paths"
)

// PairConfig 是双派开关落盘形状（契约：三源布尔，未知键忽略）。
// 默认全关：文件缺失/JSON 损坏/版本不符/键缺失一律按 off 处理（fail-open=关）。
type PairConfig struct {
	Version   int  `json:"version"`
	Scout     bool `json:"scout"`
	Reviewer  bool `json:"reviewer"`
	Architect bool `json:"architect"`
}

// ConfigPath 返回配置落点：dataDir 非空取其下 dualdispatch/config.json
// （与 --data 同口径，即 <数据根>/db/dualdispatch/config.json）；空则回落
// paths.DBDir()（paths 无 DataDir，DBDir 即 --data 的缺省值）。
func ConfigPath(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return filepath.Join(paths.DBDir(), "dualdispatch", "config.json")
	}
	return filepath.Join(dataDir, "dualdispatch", "config.json")
}

// LoadPairConfig 读配置并归一化：文件缺失/JSON 损坏/版本不符 → 三源全关
// （Version 恒回 1）。永不返回 error——hook 热路径 fail-open=关。
func LoadPairConfig(dataDir string) PairConfig {
	off := PairConfig{Version: 1}
	b, err := os.ReadFile(ConfigPath(dataDir))
	if err != nil {
		return off
	}
	var raw PairConfig
	if json.Unmarshal(b, &raw) != nil || raw.Version != 1 {
		return off
	}
	// 只取三源布尔，未知键在 unmarshal 时已被忽略；Version 恒写 1。
	return PairConfig{Version: 1, Scout: raw.Scout, Reviewer: raw.Reviewer, Architect: raw.Architect}
}

// SavePairConfig 原子写配置：建目录 → 同目录临时文件（.tmp 后缀）→
// rename 替换；Version 强制落盘为 1。
func SavePairConfig(dataDir string, c PairConfig) error {
	p := ConfigPath(dataDir)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("建双派配置目录: %w", err)
	}
	c.Version = 1
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化双派配置: %w", err)
	}
	f, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("建临时配置: %w", err)
	}
	tmp := f.Name()
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("设临时配置权限: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写临时配置: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭临时配置: %w", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换双派配置: %w", err)
	}
	return nil
}

// Enabled 判断给定源名是否开启双派；只认 scout/reviewer/architect
// （大小写不敏感、去首尾空白），其余恒 false。
func (c PairConfig) Enabled(src string) bool {
	switch strings.ToLower(strings.TrimSpace(src)) {
	case "scout":
		return c.Scout
	case "reviewer":
		return c.Reviewer
	case "architect":
		return c.Architect
	}
	return false
}

// SourceOf 返回 agent 所属的双派源名：agent 本身是源，或它是某源的副本
// （twins 值列表命中）。不是任何源/副本 → 空串。
func SourceOf(agent string, twins map[string][]string) string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return ""
	}
	if _, ok := twins[agent]; ok {
		return agent
	}
	for src, list := range twins {
		for _, t := range list {
			if t == agent {
				return src
			}
		}
	}
	return ""
}
