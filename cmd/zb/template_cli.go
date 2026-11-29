// template_cli.go：zb template 子命令族（2026-11-29 内置模板库）——plan/
// probe/knowledge/memory 四类骨架随 exe 分发（internal/templates），
// list/show 只读，init 落盘到任意项目（--dir 缺省 cwd）。
//
// 退出码：0 成功 / 2 参数错误或目标已存在（未加 --force） / 1 IO 错误。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"zb/internal/templates"
)

// templateUsage 是 zb template 的帮助文本。
const templateUsage = `zb template — 内置模板库（plan/probe/knowledge/memory，随 exe 分发）

用法:
  zb template list                                列出模板（名称/说明/默认落位）
  zb template show <name>                         原样输出模板正文
  zb template init <name> [--dir <root>] [--force]
                                                  落盘模板到 <root>（缺省当前工作
                                                  目录；父目录自动创建；目标已存在
                                                  默认 exit 2，--force 才覆盖）

退出码：0 成功 / 2 参数错误或目标已存在 / 1 IO 错误
`

// cmdTemplate 是 zb template 入口（main.go 单行注册，自带退出码语义）。
func cmdTemplate(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, templateUsage)
		return 2
	}
	switch args[0] {
	case "list":
		return cmdTemplateList(args[1:])
	case "show":
		return cmdTemplateShow(args[1:])
	case "init":
		return cmdTemplateInit(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, templateUsage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "未知 template 子命令: %s（可用: list/show/init）\n", args[0])
	return 2
}

// cmdTemplateList 文本表：name/说明/默认落位（顺序固定）。
func cmdTemplateList(args []string) int {
	if len(args) != 0 {
		fmt.Fprintf(os.Stderr, "zb template list 不接受参数: %v\n", args)
		return 2
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\t说明\t默认落位")
	for _, it := range templates.List() {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", it.Name, it.Desc, it.DefaultRel)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	return 0
}

// cmdTemplateShow 原样输出模板正文（不追加/裁剪换行，可管道 diff）。
func cmdTemplateShow(args []string) int {
	if len(args) != 1 {
		fmt.Fprint(os.Stderr, "用法: zb template show <name>\n")
		return 2
	}
	body, ok := templates.Get(args[0])
	if !ok {
		fmt.Fprintf(os.Stderr, "未知模板名: %s（可用: %s）\n", args[0], strings.Join(templateNames(), "/"))
		return 2
	}
	if _, err := os.Stdout.Write(body); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 输出模板正文: %v\n", err)
		return 1
	}
	return 0
}

// cmdTemplateInit 落盘模板：目标已存在默认拒写（exit 2，防覆盖用户文件），
// --force 才覆盖；父目录 MkdirAll，文件 0o644。
func cmdTemplateInit(args []string) int {
	fs := flag.NewFlagSet("template init", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, templateUsage) }
	dir := fs.String("dir", "", "落盘根目录（缺省当前工作目录）")
	force := fs.Bool("force", false, "目标已存在时覆盖")
	// flag 包在首个位置参数处停止解析：init 形态是 <name> 在前、flag 在后，
	// 复用同包 progressReorderArgs 把交错 flag 提前（两种顺序都可解析）。
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprint(os.Stderr, "用法: zb template init <name> [--dir <root>] [--force]\n")
		return 2
	}
	name := rest[0]
	info, ok := templateInfo(name)
	if !ok {
		fmt.Fprintf(os.Stderr, "未知模板名: %s（可用: %s）\n", name, strings.Join(templateNames(), "/"))
		return 2
	}
	root := strings.TrimSpace(*dir)
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 取当前目录: %v\n", err)
			return 1
		}
		root = wd
	}
	target := filepath.Join(root, templateTargetRel(info, time.Now()))
	if _, err := os.Stat(target); err == nil && !*force {
		fmt.Fprintf(os.Stderr, "目标已存在: %s（确认覆盖请加 --force）\n", target)
		return 2
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 建目录 %s: %v\n", filepath.Dir(target), err)
		return 1
	}
	if err := os.WriteFile(target, templates.MustGet(name), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 写 %s: %v\n", target, err)
		return 1
	}
	fmt.Printf("已生成 %s（模板 %s）\n", target, name)
	return 0
}

// templateInfo 按名查登记表（CLI 用户输入入口，禁 MustGet）。
func templateInfo(name string) (templates.Info, bool) {
	for _, it := range templates.List() {
		if it.Name == name {
			return it, true
		}
	}
	return templates.Info{}, false
}

// templateNames 合法名清单（未知名的 stderr 指路）。
func templateNames() []string {
	infos := templates.List()
	names := make([]string, 0, len(infos))
	for _, it := range infos {
		names = append(names, it.Name)
	}
	return names
}

// templateTargetRel 展开默认落位：<ts> → yyyymmdd-HHMMSS 本地时间（探针
// 带时间戳防同名互撞）。
func templateTargetRel(info templates.Info, now time.Time) string {
	return strings.ReplaceAll(info.DefaultRel, "<ts>", now.Format("20060102-150405"))
}
