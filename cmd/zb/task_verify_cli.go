package main

// task_verify_cli.go：zb task verify 命令行接线（引擎见 task_verify.go）。
//
// 用法：zb task verify <任务文件> [--only A1,A3] [--dir D] [--timeout 120s] [--tail 15]
// 退出码：0 无 FAIL/ERROR；2 有 FAIL/ERROR；1 参数/解析/校验错误或无 auto 条目。

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zb/internal/paths"
	"zb/internal/taskfile"
)

func init() { taskSubcommands["verify"] = cmdTaskVerify }

func cmdTaskVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("task verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {} // 用法输出在解析后按错误类型分流：help→stdout，其它→stderr（与 check 一致）
	onlySpec := fs.String("only", "", "只跑这些编号（逗号分隔，如 A1,A3）")
	dirFlag := fs.String("dir", "", "命令工作目录（缺省=任务文件所在 git 根）")
	timeout := fs.Duration("timeout", 120*time.Second, "每条命令超时")
	tail := fs.Int("tail", 15, "FAIL/ERROR 时打印输出末尾行数（0=不打印）")
	noTrace := fs.Bool("no-trace", false, "跳过自动附带的 trace 回归门（应急逃生）")
	dataFlag := fs.String("data", paths.DBDir(), "台账库数据目录（trace 回归门用）")
	if err := fs.Parse(progressReorderArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			taskUsage(stdout)
			return 0
		}
		taskUsage(stderr)
		return 1
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(stderr, "ERROR: zb task verify 需要且只需要 1 个任务文件参数（实际 %d 个）\n", fs.NArg())
		return 1
	}
	if *timeout <= 0 {
		fmt.Fprintf(stderr, "ERROR: --timeout 必须大于 0（实际 %s）\n", *timeout)
		return 1
	}
	if *tail < 0 {
		fmt.Fprintf(stderr, "ERROR: --tail 不能小于 0（实际 %d）\n", *tail)
		return 1
	}

	path := fs.Arg(0)
	doc, err := taskfile.Parse(path)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}
	if !doc.HasFuncSection {
		fmt.Fprintln(stderr, "ERROR: 没有「### 功能验收」节（旧格式计划？照 `zb template show plan` 补齐后再跑）")
		return 1
	}

	// flag 的缺省值就是空串，分不清「没写」和「写了但空」：用 Visit 判断写没写。
	onlySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "only" {
			onlySet = true
		}
	})
	var only map[string]bool
	if spec := strings.TrimSpace(*onlySpec); spec != "" || onlySet {
		known := make(map[string]bool, len(doc.Items))
		for _, it := range doc.Items {
			known[it.ID] = true
		}
		only = make(map[string]bool)
		var missing []string
		seenMissing := make(map[string]bool)
		for _, part := range strings.Split(spec, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if !known[id] {
				if !seenMissing[id] {
					seenMissing[id] = true
					missing = append(missing, id)
				}
				continue
			}
			only[id] = true
		}
		if len(missing) > 0 {
			fmt.Fprintf(stderr, "ERROR: --only 含文档中不存在的编号：%s\n", strings.Join(missing, ", "))
			return 1
		}
		if len(only) == 0 {
			fmt.Fprintln(stderr, "ERROR: --only 未给出编号")
			return 1
		}
	}

	workDir := strings.TrimSpace(*dirFlag)
	if workDir == "" {
		// 先转绝对路径再向上找：任务文件写成相对路径时 filepath.Dir 得到 "."，
		// gitRootUpward 在 "." 上找不到 .git 就直接终止，不会往上走。
		absPath, aerr := filepath.Abs(path)
		if aerr != nil {
			fmt.Fprintf(stderr, "ERROR: 解析任务文件路径 %s: %v\n", path, aerr)
			return 1
		}
		workDir = gitRootUpward(filepath.Dir(absPath))
	}
	absDir, err := filepath.Abs(workDir)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: 解析工作目录 %s: %v\n", workDir, err)
		return 1
	}
	info, err := os.Stat(absDir)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: 工作目录不存在: %s（%v）\n", absDir, err)
		return 1
	}
	if !info.IsDir() {
		fmt.Fprintf(stderr, "ERROR: 工作目录不是目录: %s\n", absDir)
		return 1
	}

	rc := runTaskVerify(doc, taskVerifyOpts{
		Only:    only,
		Dir:     absDir,
		Timeout: *timeout,
		Tail:    *tail,
	}, stdout, stderr)
	if *noTrace {
		return rc
	}
	// 验收自动附带 trace 回归门（2026-12-24）：有台账库且有 auto 用例才执行；
	// 失败 exit 2（验收不通过）；无库/无用例零副作用。
	if trc := runTraceGateForVerify(*dataFlag, absDir, *timeout, stdout, stderr); trc != 0 && rc == 0 {
		return trc
	}
	return rc
}
