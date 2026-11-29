// memory_cli.go：zb memory 子命令族（2026-11-28 记忆治理 B）。
// `zb memory compact` 对项目 MEMORY.md 索引做确定性压缩：同 file 去重、
// 失效条目留一行标记、超长 hook 归档、仍超目标按最旧补压；原子写 + 备份。
// 退出码：0=成功（含无需压缩） 2=参数/路径错误 3=压缩后仍超目标 1=IO 错误。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"zb/internal/memory"
)

// memoryCompactUsage 是 zb memory compact 的帮助文本。
const memoryCompactUsage = `用法: zb memory compact [--file <path>] [--target 24000] [--dry-run] [--json] [--home H]

  压缩 MEMORY.md 索引（默认自动发现当前项目记忆目录）：
    1. 同一 file.md 多次出现只留最后一条
    2. 失效标记**仅认标题内的退役括注**（已退役/已废弃/已删除/已失效/已被…取代）；
       正文/hook 提到「已删除」但标题正常的不动（避免误删有效条目）
       替换为一行 ` + "`- ~~标题~~（已退役，见 [file](file)）`" + `
    3. Hook 超 700 字符 → 原行移入同目录 archived-index-<YYYYMMDD>.md，索引留指针
    4. 仍超 --target 时按最旧（行号最小）非失效条目继续移归档
  写入 = 同目录临时文件 + rename，写前备份 MEMORY.md.bak-<时间戳>；
  解析不了的行原样保留（fail-open）。
  退出码：0=成功（含无需压缩） 2=参数错误 3=压缩后仍超目标 1=IO 错误
`

// cmdMemory 是 zb memory 入口（main.go 单行注册，自带退出码语义）。
func cmdMemory(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, memoryCompactUsage)
		return 2
	}
	switch args[0] {
	case "compact":
		return cmdMemoryCompact(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, memoryCompactUsage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知 memory 子命令: %s（可用: compact）\n", args[0])
		return 2
	}
}

// cmdMemoryCompact 执行压缩。--file 缺省时自动发现；多项目下只处理当前项目
// （pid=ZCode 记忆目录命名口径），pid 匹配不到则处理全部并逐个报告。
func cmdMemoryCompact(args []string) int {
	fs := flag.NewFlagSet("memory compact", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, memoryCompactUsage) }
	file := fs.String("file", "", "MEMORY.md 路径（缺省自动发现项目记忆索引）")
	target := fs.Int("target", memory.DefaultTargetChars, "压缩后目标字符数（默认 24000，客户端硬顶 25000 留余量）")
	dryRun := fs.Bool("dry-run", false, "只输出报告，不写任何文件")
	asJSON := fs.Bool("json", false, "输出 JSON 报告")
	home := fs.String("home", "", "用户主目录（缺省 ~；仅用于 --file 缺省的自动发现）")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "多余的参数: %v\n", fs.Args())
		return 2
	}
	if *target <= 0 {
		fmt.Fprintf(os.Stderr, "非法 --target=%d（必须为正整数）\n", *target)
		return 2
	}

	explicit := *file != ""
	var files []string
	if explicit {
		files = []string{*file}
	} else {
		h, err := absHome(*home)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 解析 home: %v\n", err)
			return 2
		}
		found, note, err := discoverMemoryIndexes(h)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 自动发现记忆索引: %v\n", err)
			return 2
		}
		if len(found) == 0 {
			fmt.Fprintf(os.Stderr, "未发现 MEMORY.md（查找 %s）\n", memoryGlobPattern(h))
			return 2
		}
		if note != "" {
			fmt.Fprintln(os.Stderr, note)
		}
		files = found
	}

	reports := make([]memory.Report, 0, len(files))
	rc := 0
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 解析路径 %s: %v\n", f, err)
			rc = 1
			continue
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 读取 %s: %v\n", abs, err)
			if explicit {
				return 2
			}
			rc = 1
			continue
		}
		out, rep, cerr := memory.Compact(string(data), *target)
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 压缩 %s: %v\n", abs, cerr)
			rc = 1
			continue
		}
		rep.Path = abs
		if rep.Changed && !*dryRun {
			// 归档先落：索引指针不能指向不存在的归档内容；追加去重保证重跑
			// 不产生重复行（索引写失败时安全重试）。
			if err := memory.AppendArchive(filepath.Dir(abs), rep.ArchiveName, rep.ArchiveLines); err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
				rc = 1
				continue
			}
			if err := memory.WriteAtomic(abs, []byte(out)); err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
				rc = 1
				continue
			}
		}
		reports = append(reports, rep)
		if rep.AfterChars > *target && rc == 0 {
			rc = 3
		}
	}
	if len(reports) == 0 {
		if rc == 0 {
			rc = 1
		}
		return rc
	}

	if *asJSON {
		var payload any
		if len(reports) == 1 {
			payload = reports[0]
		} else {
			payload = reports
		}
		b, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: 编码 JSON 报告: %v\n", err)
			return 1
		}
		fmt.Println(string(b))
		return rc
	}
	for i, rep := range reports {
		if i > 0 {
			fmt.Println()
		}
		printMemoryReport(rep, *target, *dryRun)
	}
	return rc
}

// memoryGlobPattern 自动发现的 glob（错误提示用，口径与 doctor 一致）。
func memoryGlobPattern(home string) string {
	return filepath.Join(home, ".zcode", "cli", "memories", "projects", "*", "memory", "MEMORY.md")
}

// discoverMemoryIndexes 发现待压缩索引。多项目时按当前工作目录（含各级父目录）
// 计算 ZCode 项目 pid 精确匹配；匹配不到返回全部并附提示（逐个报告）。
func discoverMemoryIndexes(home string) (files []string, note string, err error) {
	matches, err := filepath.Glob(memoryGlobPattern(home))
	if err != nil {
		return nil, "", err
	}
	sort.Strings(matches)
	if len(matches) <= 1 {
		return matches, "", nil
	}
	if cwd, werr := os.Getwd(); werr == nil {
		for dir := cwd; ; {
			pid := memoryProjectID(dir)
			if pid != "" {
				for _, m := range matches {
					if filepath.Base(filepath.Dir(filepath.Dir(m))) == pid {
						return []string{m}, "", nil
					}
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return matches, fmt.Sprintf("未能匹配当前项目记忆目录 pid，处理全部 %d 个项目", len(matches)), nil
}

// memoryProjectID 复刻 ZCode 项目记忆目录名（实现统一在 internal/memory.
// ProjectID——CLI 自动发现与 hook/ops 自动压缩触发点共用同一口径）。
func memoryProjectID(root string) string {
	return memory.ProjectID(root)
}

// printMemoryReport 中文人读报告（与 --json 同一 Report 口径）。
func printMemoryReport(rep memory.Report, target int, dryRun bool) {
	mode := ""
	if dryRun {
		mode = "（dry-run，不写盘）"
	}
	fmt.Printf("MEMORY 索引压缩%s：%s\n", mode, rep.Path)
	fmt.Printf("  字符：%d → %d（目标 %d）\n", rep.BeforeChars, rep.AfterChars, target)
	fmt.Printf("  行数：%d → %d\n", rep.BeforeLines, rep.AfterLines)
	if rep.RemovedDuplicates+rep.Retired+rep.OverlongArchived+rep.TailArchived > 0 {
		fmt.Printf("  动作：去重 %d 条，失效标记 %d 条，超长归档 %d 条，按序补压归档 %d 条\n",
			rep.RemovedDuplicates, rep.Retired, rep.OverlongArchived, rep.TailArchived)
	}
	if rep.ArchiveName != "" {
		if dryRun {
			fmt.Printf("  归档文件：%s（dry-run 未写入）\n", rep.ArchiveName)
		} else {
			fmt.Printf("  归档文件：%s（已追加，原行全文）\n", rep.ArchiveName)
		}
	}
	switch {
	case !rep.Changed:
		fmt.Println("  结果：无需压缩（内容未变化）")
	case dryRun:
		fmt.Println("  结果：预计压缩（去掉 --dry-run 执行写盘）")
	default:
		fmt.Println("  结果：已压缩（原文件已备份为 MEMORY.md.bak-<时间戳>）")
	}
	if rep.AfterChars > target {
		fmt.Printf("  警告：压缩后仍超目标 %d 字符（已无可再移条目，需人工精简非条目内容）\n", rep.AfterChars-target)
	}
}
