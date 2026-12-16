package main

// zb task verify 重跑引擎：拿 taskfile 的解析结果逐条执行功能验收条目并打印判定。
// 本文件只提供引擎函数，flag 解析与子命令接线由后续任务负责。
//
// 判定契约：
//   - 格式问题（文件级与条目的 Problems）按 FAIL 计，有问题的条目不执行；
//   - manual 条目不执行，只打印 MANUAL 并计数；
//   - auto 条目统一走 bash -c，在 opt.Dir 下经 expRunCmd 执行（超时杀进程树）；
//   - 返回码：0=无 FAIL/ERROR，2=有 FAIL/ERROR，1=选中的 auto 条目数为 0。

import (
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"zb/internal/taskfile"
)

// taskVerifyBash 与 taskVerifyRun 是可替换的执行部件：单测在低完整性目录下的
// 测试程序里起不了 Git Bash（NtCreateDirectoryObject 0xC0000022），用假件验判定逻辑。
var taskVerifyBash = func() (string, error) { return exec.LookPath("bash") }
var taskVerifyRun = expRunCmd

// taskVerifyOpts 重跑参数（调用方负责校验：Dir 存在、Timeout>0、Only 里的编号都存在）。
type taskVerifyOpts struct {
	Only    map[string]bool // 只跑这些编号；nil=全部
	Dir     string          // 工作目录（绝对路径）
	Timeout time.Duration   // 每条超时
	Tail    int             // FAIL/ERROR 时打印输出末尾行数；<=0=不打印
}

// runTaskVerify 按出现顺序重跑 doc 里的功能验收条目并打印结果，返回值即进程退出码：
// 0=没有 FAIL/ERROR；2=有 FAIL/ERROR（格式问题按 FAIL 计）；1=选中的 auto 条目数为 0。
func runTaskVerify(doc *taskfile.Doc, opt taskVerifyOpts, stdout, stderr io.Writer) int {
	if doc == nil {
		doc = &taskfile.Doc{}
	}
	var passN, failN, manualN, errorN, autoN int

	// 文件级格式问题：每条一行 FAIL，计入 FAIL。
	for _, p := range doc.Problems {
		fmt.Fprintf(stdout, "FAIL %s\n", p)
		failN++
	}

	// bash 路径整个函数只查一次（懒查：没有要执行的 auto 条目就不查）。
	bashChecked := false
	var bashErr error
	var bashPath string
	lookupBash := func() error {
		if !bashChecked {
			bashChecked = true
			bashPath, bashErr = taskVerifyBash()
		}
		return bashErr
	}

	for _, it := range doc.Items {
		selected := opt.Only == nil || opt.Only[it.ID]
		if len(it.Problems) > 0 {
			if !selected {
				for _, p := range it.Problems {
					fmt.Fprintf(stdout, "FAIL %s %s（未选中，未执行）\n", it.ID, p)
					failN++
				}
				continue
			}
			if it.Mode == "auto" {
				autoN++
			}
			for _, p := range it.Problems {
				// 带上编号：与未选中分支、行首格式一致，按编号定位时不漏这一条。
				fmt.Fprintf(stdout, "FAIL %s %s\n", it.ID, p)
				failN++
			}
			continue
		}
		if !selected {
			continue
		}
		if it.Mode == "auto" {
			autoN++
		}
		if it.Mode == "manual" {
			fmt.Fprintf(stdout, "MANUAL %s %s\n", it.ID, it.Manual)
			manualN++
			continue
		}
		if it.Mode != "auto" {
			// 解析器不会产出无 Problems 的非 auto/manual 条目；不静默放过。
			fmt.Fprintf(stdout, "FAIL %s 缺少验行或验行类型不支持：%q\n", it.ID, it.Mode)
			failN++
			continue
		}

		fmt.Fprintf(stdout, "→ %s %s\n", it.ID, it.Cmd)
		if w := taskfile.HitWord(it.Cmd, taskfile.SideEffectWords); w != "" {
			fmt.Fprintf(stdout, "WARN %s 命令含副作用词「%s」：确认它只是本地可逆操作\n", it.ID, w)
		}
		if err := lookupBash(); err != nil {
			fmt.Fprintf(stdout, "ERROR %s bash 未找到：把 Git Bash 的 bin 加进 PATH\n", it.ID)
			errorN++
			if opt.Tail > 0 {
				printTaskVerifyTail(stdout, "", opt.Tail)
			}
			continue
		}
		c := exec.Command(bashPath, "-c", it.Cmd)
		c.Dir = opt.Dir
		res := taskVerifyRun(c, opt.Timeout)
		merged := mergeVerifyOutput(res)
		if res.OutputTruncated {
			fmt.Fprintf(stdout, "WARN %s 输出超过上限，只保留了末尾部分\n", it.ID)
		}

		if res.TimedOut {
			var msg string
			if res.StartErr != nil {
				msg = fmt.Sprintf("FAIL %s 超时(%ss)，未能确认进程树已终止：%v", it.ID, formatVerifySeconds(opt.Timeout), res.StartErr)
			} else {
				msg = fmt.Sprintf("FAIL %s 超时(%ss)，已终止进程树", it.ID, formatVerifySeconds(opt.Timeout))
			}
			fmt.Fprintln(stdout, msg)
			failN++
			if opt.Tail > 0 {
				printTaskVerifyTail(stdout, merged, opt.Tail)
			}
			continue
		}
		if res.StartErr != nil {
			fmt.Fprintf(stdout, "ERROR %s %s\n", it.ID, res.StartErr.Error())
			errorN++
			if opt.Tail > 0 {
				printTaskVerifyTail(stdout, merged, opt.Tail)
			}
			continue
		}

		expects := it.Expects
		if len(expects) == 0 {
			// 省略期望等价于仅 rc=0（解析器已补齐，这里兜底手工构造的 Doc）。
			expects = []taskfile.Expect{{Kind: "rc", RC: 0}}
		}
		if failMsg := checkTaskVerifyExpects(it.ID, expects, res, merged); failMsg != "" {
			fmt.Fprintln(stdout, failMsg)
			failN++
			if opt.Tail > 0 {
				printTaskVerifyTail(stdout, merged, opt.Tail)
			}
			continue
		}
		fmt.Fprintf(stdout, "PASS %s (rc=%d, %s)\n", it.ID, res.ExitCode, formatVerifyDuration(res.Duration))
		passN++
	}

	if autoN == 0 {
		fmt.Fprintln(stderr, "没有可重跑的 [auto] 条目")
	}
	fmt.Fprintf(stdout, "重跑结果：PASS=%d FAIL=%d MANUAL=%d ERROR=%d\n", passN, failN, manualN, errorN)
	if failN > 0 || errorN > 0 {
		return 2
	}
	if autoN == 0 {
		return 1
	}
	return 0
}

// mergeVerifyOutput 合并 stdout 与 stderr；stdout 非空且不以换行结尾时补一个换行。
func mergeVerifyOutput(res expExecResult) string {
	if res.Stdout == "" || strings.HasSuffix(res.Stdout, "\n") {
		return res.Stdout + res.Stderr
	}
	return res.Stdout + "\n" + res.Stderr
}

// checkTaskVerifyExpects 逐个判定期望，返回第一条不满足的 FAIL 行；全部满足返回空串。
func checkTaskVerifyExpects(id string, expects []taskfile.Expect, res expExecResult, merged string) string {
	dur := formatVerifyDuration(res.Duration)
	for _, ex := range expects {
		switch ex.Kind {
		case "rc":
			if res.ExitCode != ex.RC {
				return fmt.Sprintf("FAIL %s 期望 rc=%d 实际 rc=%d", id, ex.RC, res.ExitCode)
			}
		case "contains":
			if !strings.Contains(merged, ex.Sub) {
				trunc := ""
				if res.OutputTruncated {
					trunc = "（输出被截断，只比对了末尾部分）"
				}
				return fmt.Sprintf("FAIL %s 期望 contains \"%s\" 未命中%s (rc=%d, %s)", id, ex.Sub, trunc, res.ExitCode, dur)
			}
		case "lacks":
			if res.OutputTruncated {
				return fmt.Sprintf("FAIL %s 输出超过上限被截断，无法确认不含 \"%s\" (rc=%d, %s)", id, ex.Sub, res.ExitCode, dur)
			}
			if strings.Contains(merged, ex.Sub) {
				return fmt.Sprintf("FAIL %s 期望 lacks \"%s\" 但输出命中 (rc=%d, %s)", id, ex.Sub, res.ExitCode, dur)
			}
		case "empty":
			trimmed := strings.TrimSpace(merged)
			if trimmed != "" {
				return fmt.Sprintf("FAIL %s 期望输出为空，实际 %d 字节 (rc=%d)", id, len(trimmed), res.ExitCode)
			}
		default:
			return fmt.Sprintf("FAIL %s 期望写法不认识：%s", id, ex.Kind)
		}
	}
	return ""
}

// formatVerifyDuration 执行耗时按一位小数秒展示（如 1.2s）。
func formatVerifyDuration(d time.Duration) string {
	return fmt.Sprintf("%.1fs", d.Seconds())
}

// formatVerifySeconds 超时配置秒数展示（去掉多余尾零，如 1s、0.5s）。
func formatVerifySeconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', -1, 64)
}

// printTaskVerifyTail 打印合并输出的末 tail 行；末尾空行与 \r 先去掉，去完为空打印占位。
func printTaskVerifyTail(w io.Writer, merged string, tail int) {
	if tail <= 0 {
		return
	}
	lines := strings.Split(merged, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		fmt.Fprintln(w, "    (无输出)")
		return
	}
	if len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	for _, ln := range lines {
		fmt.Fprintf(w, "    %s\n", ln)
	}
}
