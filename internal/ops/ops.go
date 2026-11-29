// Package ops 实现定时整理任务（需求 7）的持久化与触发链：配置/密钥/
// 游标/执行记录落在数据根 ops/ 目录（全部运行时解析，禁编译期绝对路径），
// ops-export 增量导出 + headless ZCode Agent 拉起 + 报告扫描回填。
// 全程 fail-open：整理失败只记 runs.jsonl，绝不影响 serve。
//
// 目录布局（NewDirs 从数据根推导）：
//
//	<root>/ops/config.json   {"tasks":[{"name":"integrate",...},...]} 页面可改
//	<root>/ops/secret.json   {"api_key":"..."}                 页面写、永不回显
//	<root>/ops/workdir/      headless cwd（zcode.json+input.json 由 zb 生成）
//	<root>/ops/reports/      agent 产出 HTML 报告（<task>-YYYY-MM-DD.html）
//	<root>/ops/pending/      agent 优化点建议（<task>-YYYY-MM-DD.md）
//	<root>/ops/backup/       agents 定义修改前备份（<时间戳>/）
//	<root>/ops/runs.jsonl    执行记录（事件追加，唯一权威历史；行含 task 字段）
//	<root>/ops/state.json    增量游标（last_success=上次成功整理时刻）
package ops

import (
	"os"
	"path/filepath"
)

// Dirs 是 ops 子目录布局（值类型，构造后只读）。
type Dirs struct {
	Root    string // <root>/ops
	WorkDir string // <root>/ops/workdir（headless cwd）
	Reports string // <root>/ops/reports
	Pending string // <root>/ops/pending
	Backup  string // <root>/ops/backup
}

// NewDirs 从数据根推导布局。root 应为数据根本身（--data 目录的父目录，
// 与 backup/ export/ 同级）；只计算路径不创建（创建见 Ensure）。
func NewDirs(root string) Dirs {
	base := filepath.Join(root, "ops")
	return Dirs{
		Root:    base,
		WorkDir: filepath.Join(base, "workdir"),
		Reports: filepath.Join(base, "reports"),
		Pending: filepath.Join(base, "pending"),
		Backup:  filepath.Join(base, "backup"),
	}
}

// Ensure 创建全部子目录（幂等，0755；secret.json 的 0600 在写入时设置）。
func (d Dirs) Ensure() error {
	for _, p := range []string{d.Root, d.WorkDir, d.Reports, d.Pending, d.Backup} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// 文件名约定（目录布局的文件级契约）。
const (
	configFile = "config.json"
	secretFile = "secret.json"
	stateFile  = "state.json"
	runsFile   = "runs.jsonl"
)

func (d Dirs) configPath() string { return filepath.Join(d.Root, configFile) }
func (d Dirs) secretPath() string { return filepath.Join(d.Root, secretFile) }
func (d Dirs) statePath() string  { return filepath.Join(d.Root, stateFile) }
func (d Dirs) runsPath() string   { return filepath.Join(d.Root, runsFile) }

// atomicWrite 临时文件+rename 原子落盘（崩溃不留半份 JSON；Windows 的
// rename-over-existing 语义由 os.Rename 保证）。perm 控制目标权限
// （secret.json 0600——Windows 上 no-op，语义留给 POSIX 端）。
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // rename 成功后此处 ENOENT 无害；失败路径兜底清残
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	return os.Rename(name, path)
}
