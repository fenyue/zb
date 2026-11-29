// exec_cli.go：zb exec 子命令族（2026-11-29 M5）——执行面统计聚合。
//
// 数据源是 MCP run_script 每次执行追加的 <data>/exec-stats.jsonl（单行
// 元数据：ts/tool/lang/ok/exit_code/timed_out/duration_ms/class；代码正文
// 与输出不入库）。stats 输出总数、按 class 倒序、按 lang、失败率（ok=false
// 占比）；坏行跳过并计数（报告非门禁）。
//
// 退出码：0 成功（含统计文件不存在）/ 2 参数错误 / 1 IO 错误。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"zb/internal/mcp"
	"zb/internal/paths"
)

// execUsage 是 zb exec 的帮助文本。
const execUsage = `zb exec — 执行面统计（run_script 结果聚合）

用法:
  zb exec stats [--since 7d|24h|all] [--data D]
                                                  聚合 <data>/exec-stats.jsonl：
                                                  总数、按 class 倒序、按 lang、
                                                  失败率（ok=false 占比）；--since
                                                  缺省 all；坏行跳过并计数
  zb exec help                                    本帮助

退出码：0 成功（含暂无统计）/ 2 参数错误 / 1 IO 错误
`

// cmdExec 是 zb exec 入口（main.go 单行注册，自带退出码语义）。
func cmdExec(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, execUsage)
		return 2
	}
	switch args[0] {
	case "stats":
		return cmdExecStats(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, execUsage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "未知 exec 子命令: %s（可用: stats）\n", args[0])
	return 2
}

// execAgg 是一次聚合的中间态（class/lang 计数以 key 维度独立）。
type execAgg struct {
	total  int
	bad    int
	failed int
	class  map[string]int
	lang   map[string]int
}

// cmdExecStats 读取并聚合 exec-stats.jsonl（文件不存在=暂无统计，exit 0）。
func cmdExecStats(args []string) int {
	fs := flag.NewFlagSet("exec stats", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, execUsage) }
	data := fs.String("data", paths.DBDir(), "数据目录（exec-stats.jsonl 所在数据根）")
	since := fs.String("since", "all", "时间窗口：7d|24h|all（缺省 all）")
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
	cutoff, windowed, err := parseSince(*since, time.Now())
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 2
	}

	path := filepath.Join(*data, mcp.ExecStatsFilename)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Println("暂无执行统计")
			return 0
		}
		fmt.Fprintf(os.Stderr, "ERROR: 打开 %s: %v\n", path, err)
		return 1
	}
	defer f.Close()

	agg := execAgg{class: make(map[string]int), lang: make(map[string]int)}
	sc := bufio.NewScanner(f)
	// 单行契约很小；1MiB 上限只防外来文件超长行（超限按 IO 错误报，不静默）。
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec mcp.ExecRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			agg.bad++
			continue
		}
		if windowed {
			ts, err := time.Parse(time.RFC3339, rec.TS)
			if err != nil {
				// 过滤模式下 ts 不可解析=坏行（无法判定是否在窗口内）。
				agg.bad++
				continue
			}
			if ts.Before(cutoff) {
				continue
			}
		}
		agg.total++
		agg.class[rec.Class]++
		agg.lang[rec.Lang]++
		if !rec.OK {
			agg.failed++
		}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 读取 %s: %v\n", path, err)
		return 1
	}
	printExecAgg(os.Stdout, path, strings.TrimSpace(*since), agg)
	return 0
}

// printExecAgg 输出文本聚合（class 计数倒序、同数按名升序，输出稳定）。
func printExecAgg(w io.Writer, path, since string, agg execAgg) {
	if agg.total == 0 {
		fmt.Fprintf(w, "暂无执行统计（%s，since=%s", path, orAll(since))
		if agg.bad > 0 {
			fmt.Fprintf(w, "，坏行跳过 %d", agg.bad)
		}
		fmt.Fprintln(w, "）")
		return
	}
	fmt.Fprintf(w, "执行统计: %s（since=%s）\n", path, orAll(since))
	fmt.Fprintf(w, "总数: %d\n", agg.total)
	fmt.Fprintf(w, "坏行跳过: %d\n", agg.bad)
	fmt.Fprintln(w, "按 class（倒序）:")
	for _, it := range sortedCounts(agg.class) {
		fmt.Fprintf(w, "  %-8s %d\n", it.k, it.n)
	}
	fmt.Fprintln(w, "按 lang:")
	for _, it := range sortedCounts(agg.lang) {
		fmt.Fprintf(w, "  %-8s %d\n", it.k, it.n)
	}
	fmt.Fprintf(w, "失败率: %.1f%%（ok=false %d/%d）\n",
		float64(agg.failed)/float64(agg.total)*100, agg.failed, agg.total)
}

// orAll 空窗口名回显 all（flag 缺省即 all，仅防显式传空串）。
func orAll(s string) string {
	if strings.TrimSpace(s) == "" {
		return "all"
	}
	return s
}

// kv 是计数键值对（排序后再输出，禁 map 遍历顺序抖动）。
type kv struct {
	k string
	n int
}

// sortedCounts 按 count 倒序、同数按 key 升序返回。
func sortedCounts(m map[string]int) []kv {
	out := make([]kv, 0, len(m))
	for k, n := range m {
		out = append(out, kv{k, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].n != out[j].n {
			return out[i].n > out[j].n
		}
		return out[i].k < out[j].k
	})
	return out
}

// parseSince 解析 --since 的 Nd|Nh|all 形态，返回截止时刻与是否启用窗口。
// 上限 100000 防 time.Duration 溢出（远超实际使用量）。
func parseSince(spec string, now time.Time) (cutoff time.Time, windowed bool, err error) {
	s := strings.ToLower(strings.TrimSpace(spec))
	if s == "" || s == "all" {
		return time.Time{}, false, nil
	}
	if len(s) < 2 {
		return time.Time{}, false, fmt.Errorf("非法 --since %q（示例: 7d/24h/all）", spec)
	}
	n, convErr := strconv.Atoi(s[:len(s)-1])
	if convErr != nil || n <= 0 || n > 100000 {
		return time.Time{}, false, fmt.Errorf("非法 --since %q（示例: 7d/24h/all）", spec)
	}
	switch s[len(s)-1] {
	case 'd':
		return now.Add(-time.Duration(n) * 24 * time.Hour), true, nil
	case 'h':
		return now.Add(-time.Duration(n) * time.Hour), true, nil
	}
	return time.Time{}, false, fmt.Errorf("非法 --since %q（单位仅 d/h/all）", spec)
}
