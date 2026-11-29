// Package templates 内置模板库（//go:embed 随 exe 分发，2026-11-29）：
// 计划/探针/知识/记忆四类骨架的唯一源，根治新建项目与 Mac 上「缺模板」——
// 落盘走 zb template init（cmd/zb/template_cli.go），plan-check 兜底直接
// 用 plan（cmd/zb/guard_workflow.go），不再维护两份内容。
//
// 不变量：assets/ 下每个文件都必须在 infos+assetFiles 登记，且登记项都有
// 对应文件——templates_test.go 用 embed.FS ReadDir 断言双向一致，防新增
// 模板漏登记或登记名漂移。
package templates

import (
	"embed"
)

//go:embed assets/*
var assets embed.FS

// Info 模板元数据（List 固定顺序返回，CLI list/init 共用）。
type Info struct {
	Name       string // 模板名（zb template init <name> 的参数）
	Desc       string // 一句话说明
	DefaultRel string // 默认落位（相对 --dir；<ts> 由 init 替换为时间戳）
}

// infos 模板登记表：顺序即 CLI 展示顺序（固定 plan/probe/knowledge/memory）。
var infos = []Info{
	{Name: "plan", Desc: "计划骨架（plan-check 门禁节名严格一致）", DefaultRel: "task/_TEMPLATE.md"},
	{Name: "probe", Desc: "Python 探针（UTF-8/argv/traceback/结果 JSON 落盘/输入预检）", DefaultRel: "tmp/probe-<ts>.py"},
	{Name: "knowledge", Desc: "知识条目骨架（适用条件/证据/结论/坑）", DefaultRel: "knowledge/_TEMPLATE.md"},
	{Name: "memory", Desc: "记忆条目 frontmatter（name/description/metadata.type）", DefaultRel: "memory-entry.md"},
}

// assetFiles 模板名 → embed 内文件名（扩展名随类型不同，显式映射不猜）。
var assetFiles = map[string]string{
	"plan":      "assets/plan.md",
	"probe":     "assets/probe.py",
	"knowledge": "assets/knowledge.md",
	"memory":    "assets/memory.md",
}

// List 全部模板元数据（返回副本，调用方改不坏登记表）。
func List() []Info {
	return append([]Info(nil), infos...)
}

// Get 按名取模板正文；未知名字 ok=false（读 embed 失败同形，登记表与
// assets 漂移由单测兜住）。
func Get(name string) ([]byte, bool) {
	f, ok := assetFiles[name]
	if !ok {
		return nil, false
	}
	b, err := assets.ReadFile(f)
	if err != nil {
		return nil, false
	}
	return b, true
}

// MustGet 按名取模板正文，缺失 panic（仅程序内常量名使用；CLI 用户输入
// 必须先 Get 校验再落盘）。
func MustGet(name string) []byte {
	b, ok := Get(name)
	if !ok {
		panic("templates: 未知模板名 " + name)
	}
	return b
}
