// sensitive_cli.go：zb sensitive 子命令族（2026-12-10 清单自检，D）。
//
// check 只读：定位仓库根（--dir 或缺省 cwd 上溯）、读
// <仓库根>/.zb/sensitive-paths.txt，逐条用 os.Stat 核对正向条目存在性，
// 并报告非法排除条目；不写留痕、不调用 git、不依赖数据根。
//
// 退出码：0 全部通过 / 2 有 FAIL、WARN（排除条目非法/空清单）、清单缺失
// 或参数错误 / 1 内部错误（cwd/未知状态/JSON 序列化失败）。
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const sensitiveUsage = `zb sensitive — 敏感面清单工具

用法:
  zb sensitive check [--dir <repo>] [--json]
      只读自检 <仓库根>/.zb/sensitive-paths.txt：逐条核对正向条目在仓库内
      是否存在，并报告非法排除条目（! 开头，仅支持 !<目录>/ 与 !*<后缀>）。
      不写留痕、不调用 git、不依赖数据根；--dir 缺省=当前目录向上找 git 根。
      输出 OK/FAIL/WARN 行；--json 为结构化结果。
      退出码：0 全部通过 / 2 有缺失或 WARN（排除非法/空清单）或清单缺失
               / 1 内部错误
`

// cmdSensitive 是 zb sensitive 入口（main.go 单行注册，自带退出码语义）。
func cmdSensitive(args []string) int {
	return cmdSensitiveWith(args, os.Stdout, os.Stderr)
}

// cmdSensitiveWith 与进程壳分离的 IO 核（测试注入 stdout/stderr）。
func cmdSensitiveWith(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, sensitiveUsage)
		return 2
	}
	switch args[0] {
	case "check":
		return cmdSensitiveCheck(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stderr, sensitiveUsage)
		return 0
	}
	fmt.Fprintf(stderr, "未知 sensitive 子命令: %s（可用: check）\n", args[0])
	return 2
}

// 检查状态/条目类型常量（--json 输出面；具名防手写字面量漂移）。
const (
	sensitiveCheckOK   = "ok"
	sensitiveCheckFail = "fail"
	sensitiveCheckWarn = "warn"

	sensitiveKindInclude  = "include"
	sensitiveKindExclude  = "exclude"
	sensitiveKindManifest = "manifest"
)

// sensitiveCheckItem 单条检查结果（--json 输出面）。
type sensitiveCheckItem struct {
	Entry  string `json:"entry"`
	Kind   string `json:"kind"`   // include | exclude | manifest
	Status string `json:"status"` // ok | fail | warn
	Detail string `json:"detail,omitempty"`
}

// sensitiveCheckReport check 的完整结果（--json 输出面；字段名冻结供脚本消费）。
type sensitiveCheckReport struct {
	Root     string               `json:"root"`
	Manifest string               `json:"manifest"`
	Present  bool                 `json:"present"`
	Items    []sensitiveCheckItem `json:"items"`
	Includes int                  `json:"includes"`
	Excludes int                  `json:"excludes"`
	Failures int                  `json:"failures"`
	Warnings int                  `json:"warnings"`
	OK       bool                 `json:"ok"`
}

// cmdSensitiveCheck 只读核对清单：正向条目必须真实存在（文件或目录），
// 排除条目只校验语法（! 到路径存在性不参与判定）。
func cmdSensitiveCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sensitive check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, sensitiveUsage) }
	dir := fs.String("dir", "", "仓库目录（缺省=当前目录向上找 git 根）")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "zb sensitive check 多余参数: %v\n", fs.Args())
		return 2
	}
	start := strings.TrimSpace(*dir)
	if start == "" {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: 取当前目录: %v\n", err)
			return 1
		}
		start = cwd
	}
	// --dir 可能是相对路径（如 "."）；gitRootUpward 对相对路径首轮即因
	// filepath.Dir(".")=="." 停止上溯，必须在入口转绝对路径，与缺省
	// Getwd 语义一致（2026-12-10 D2）。
	abs, err := filepath.Abs(start)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: 解析目录绝对路径: %v\n", err)
		return 2
	}
	start = abs
	if fi, err := os.Stat(start); err != nil || !fi.IsDir() {
		fmt.Fprintf(stderr, "ERROR: --dir 不是可用目录: %s\n", start)
		return 2
	}
	root := gitRootUpward(start)
	rep := sensitiveCheckReport{
		Root:     root,
		Manifest: filepath.Join(root, sensitiveListDir, sensitiveListName),
		Items:    make([]sensitiveCheckItem, 0), // 空清单时 JSON 输出 [] 而非 null
	}
	list, ok := loadSensitiveList(root)
	rep.Present = ok
	if !ok {
		rep.Failures = 1
		rep.Items = append(rep.Items, sensitiveCheckItem{
			Entry:  sensitiveListDir + "/" + sensitiveListName,
			Kind:   sensitiveKindManifest,
			Status: sensitiveCheckFail,
			Detail: "清单缺失或不可读",
		})
		return emitSensitiveCheck(rep, *asJSON, stdout, stderr)
	}
	// 空清单（0 正向条目）=SOURCE 内功能关闭、提交永不触发提醒：属于漏报
	// 面，按 WARN 计入 exit 2，逼用户补齐清单。
	if len(list.Includes) == 0 {
		rep.Items = append(rep.Items, sensitiveCheckItem{
			Kind:   sensitiveKindInclude,
			Status: sensitiveCheckWarn,
			Detail: "清单无正向条目（空清单=功能关闭，提交不会触发提醒）",
		})
		rep.Warnings++
	}
	for i, e := range list.Includes {
		raw := e
		if i < len(list.IncludeRaw) && list.IncludeRaw[i] != "" {
			raw = list.IncludeRaw[i]
		}
		status, detail := sensitiveCheckOK, ""
		if !sensitiveEntryExists(root, raw, e) {
			status, detail = sensitiveCheckFail, "不存在"
			rep.Failures++
		}
		rep.Items = append(rep.Items, sensitiveCheckItem{Entry: e, Kind: sensitiveKindInclude, Status: status, Detail: detail})
	}
	for _, ex := range list.Excludes {
		rep.Items = append(rep.Items, sensitiveCheckItem{Entry: ex.Raw, Kind: sensitiveKindExclude, Status: sensitiveCheckOK})
	}
	for i, warn := range list.Warnings {
		entry := ""
		if i < len(list.WarningRaw) {
			entry = list.WarningRaw[i]
		}
		rep.Items = append(rep.Items, sensitiveCheckItem{Entry: entry, Kind: sensitiveKindExclude, Status: sensitiveCheckWarn, Detail: warn})
		rep.Warnings++
	}
	rep.Includes = len(list.Includes)
	rep.Excludes = len(list.Excludes)
	rep.OK = rep.Failures == 0 && rep.Warnings == 0
	return emitSensitiveCheck(rep, *asJSON, stdout, stderr)
}

// sensitiveEntryExists 正向条目存在性：先按清单原样条目 stat（大小写敏感
// 文件系统上保留用户写法），失败再按归一形态（小写/正斜杠）重试；两者都
// 失败才算不存在。
func sensitiveEntryExists(root, raw, norm string) bool {
	for _, cand := range []string{raw, norm} {
		if strings.TrimSpace(cand) == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(cand))); err == nil {
			return true
		}
	}
	return false
}

// emitSensitiveCheck 输出检查结果并映射退出码：0 全通过 / 2 有 FAIL、WARN
// 或清单缺失 / 1 内部错误（未知状态视为内部错误，不再静默按 OK 打印）。
func emitSensitiveCheck(rep sensitiveCheckReport, asJSON bool, stdout, stderr io.Writer) int {
	for _, it := range rep.Items {
		switch it.Status {
		case sensitiveCheckOK, sensitiveCheckFail, sensitiveCheckWarn:
		default:
			fmt.Fprintf(stderr, "ERROR: 未知检查状态 %q（内部错误）\n", it.Status)
			return 1
		}
	}
	code := 0
	if !rep.OK {
		code = 2
	}
	if asJSON {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: 序列化 JSON: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(b))
		return code
	}
	for _, it := range rep.Items {
		switch it.Status {
		case sensitiveCheckFail:
			fmt.Fprintf(stdout, "FAIL %s（%s）\n", it.Entry, it.Detail)
		case sensitiveCheckWarn:
			fmt.Fprintf(stdout, "WARN %s\n", it.Detail)
		case sensitiveCheckOK:
			fmt.Fprintf(stdout, "OK %s\n", it.Entry)
		}
	}
	if rep.Present {
		fmt.Fprintf(stdout, "统计：正向 %d 条（%d 条不存在）/ 排除 %d 条 / WARN %d 条\n",
			rep.Includes, rep.Failures, rep.Excludes, rep.Warnings)
	} else {
		fmt.Fprintf(stdout, "清单路径：%s\n", rep.Manifest)
	}
	if rep.OK {
		fmt.Fprintln(stdout, "sensitive check：全部通过")
	} else {
		fmt.Fprintln(stdout, "sensitive check：存在问题（见上）")
	}
	return code
}
