// mutate 子命令——变异抽测（2026-11-03 批次 4 测试门禁，仅在显式命令行
// 调用时运行，绝不进 hook；不改 _test.go；不触碰 git index 只动工作区）。
//
// 流程：git diff --unified=0 取非 _test.go 改动行中含比较运算符的行 →
// 按种子随机抽 N 点 → 逐点「改写该行首个比较运算符 → go test -count=1
// → 立即恢复」→ 报逃逸率。
//
// 恢复保证（计划领域致命项 5）：
//   - 每点处理完立即写回原字节（defer 挂单点作用域，不等全部结束）；
//   - SIGINT/SIGTERM 兜底恢复当前点（sync.Once 保证与正常路径互斥，
//     之后 os.Exit(130)）；
//   - 启动时记录 git status --porcelain -- '*.go' 脏集，退出前重查：
//     出现本命令未记录的新脏行 → 列出并提示 git checkout 兜底。
//
// 翻转映射：==↔!=、<↔>=、>↔<=（一行多个运算符只翻第一个；<-、<<、>>
// 等同形前缀跳过，防把信道收发/移位当比较翻坏）。
//
// 退出码：恒 0（报告型命令，逃逸不构成命令失败——由人/CI 判读；仅
// flag 错误/负 --n exit 2）。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// cmdMutate CLI 壳（mutateRun 注入 IO 供测试）。
func cmdMutate(args []string) int {
	return mutateRun(args, os.Stdout, os.Stderr)
}

func mutateRun(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mutate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nPoint := fs.Int("n", 10, "抽样的变异点数上限")
	pkgsFlag := fs.String("pkgs", "", "go test 的包列表（逗号分隔，相对仓库根；空=逐点取候选点所属目录）")
	seed := fs.Int64("seed", 0, "随机种子（0=取当前时间，输出回显便于复现）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *nPoint <= 0 {
		fmt.Fprintf(stderr, "mutate: 参数不合法（不接受位置参数；--n 须为正整数）\n")
		return 2
	}

	// 仓库根：git diff/status 输出路径均相对根，统一以根为工作目录执行
	// 子命令，避免「子目录运行时路径错位」。
	root, err := gitOut("", "rev-parse", "--show-toplevel")
	if err != nil {
		fmt.Fprintln(stdout, "无改动可变异（不在 git 仓库内）")
		return 0
	}
	root = strings.TrimSpace(root)

	dirtyBefore := gitStatusSet(root)
	diff, err := gitOut(root, "diff", "--unified=0", "--", "*.go")
	if err != nil || strings.TrimSpace(diff) == "" {
		fmt.Fprintln(stdout, "无改动可变异（git diff 为空或不可用）")
		return 0
	}
	points := parseDiffPoints(diff)
	if len(points) == 0 {
		fmt.Fprintln(stdout, "无改动可变异（改动行中无比较运算符候选点）")
		return 0
	}
	if *seed == 0 {
		*seed = time.Now().UnixNano()
	}
	pkgs := splitPkgs(*pkgsFlag)
	rng := rand.New(rand.NewSource(*seed))
	pick := rng.Perm(len(points))
	if len(pick) > *nPoint {
		pick = pick[:*nPoint]
	}
	testScope := "逐点所属目录"
	if len(pkgs) > 0 {
		testScope = strings.Join(pkgs, " ")
	}
	fmt.Fprintf(stdout, "mutate: 候选 %d 点，抽样 %d 点（seed=%d，测试包 %s）\n",
		len(points), len(pick), *seed, testScope)

	st := &mutState{}
	sigCh := make(chan os.Signal, 1)
	// Windows 上系统不投递 SIGTERM（Ctrl+C 走 os.Interrupt 的 SIGINT 等价
	// 路径），SIGTERM 注册仅 POSIX 生效——Win 测试下触发的是 SIGINT 路径。
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		// 兜底恢复：单点作用域即时恢复是主通道，这里只覆盖信号恰好落在
		// 「已改写未恢复」窗口的情况；restore 幂等（无在改文件时是 no-op）。
		st.once.Do(func() {
			st.restoreNow(stderr)
			fmt.Fprintln(stderr, "mutate: 收到中断信号，已恢复改动文件，退出")
			os.Exit(130)
		})
	}()

	// 日志名同时含 nPoint 与 seed：不同 seed 复跑互不覆盖（seed 此时已
	// 解析，0 已折算为时间戳）。
	logPath := filepath.Join(root, "tmp", fmt.Sprintf("mutate-n%d-seed%d.log", *nPoint, *seed))
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		fmt.Fprintf(stderr, "mutate: 建 tmp 目录失败: %v\n", err)
		return 0
	}

	captured, escaped, skipped := 0, 0, 0
	for i, pi := range pick {
		p := points[pi]
		fmt.Fprintf(stdout, "[%d/%d] %s:%d ...", i+1, len(pick), p.File, p.Line)
		r := mutateOne(root, p, pkgs, logPath, st, stderr)
		switch r.verdict {
		case "captured":
			captured++
		case "ESCAPED":
			escaped++
		default:
			skipped++
		}
		fmt.Fprintf(stdout, " %s（%s）\n", r.verdict, r.note)
	}

	fmt.Fprintf(stdout, "\n变异抽测完成：captured %d / ESCAPED %d / 跳过 %d\n", captured, escaped, skipped)
	fmt.Fprintf(stdout, "逃逸率 %d/%d\n", escaped, len(pick))
	fmt.Fprintf(stdout, "测试输出日志: %s\n", logPath)

	// 退出校验：本命令不得引入新脏文件（正常路径逐点已恢复；此处兜底抓
	// 「恢复写失败」等异常，提示人工 git checkout）。
	dirtyAfter := gitStatusSet(root)
	var newDirty []string
	for l := range dirtyAfter {
		if !dirtyBefore[l] {
			newDirty = append(newDirty, l)
		}
	}
	if len(newDirty) > 0 {
		fmt.Fprintf(stderr, "mutate: 检测到本命令引入的新脏文件（恢复异常，请人工 git checkout 兜底）:\n")
		for _, l := range newDirty {
			fmt.Fprintf(stderr, "  %s\n", l)
		}
	}
	return 0
}

// mutPoint 一个变异候选点（File 为仓库根相对路径，/ 分隔）。
type mutPoint struct {
	File string
	Line int // 改动后文件中的 1-based 行号
}

type mutResult struct {
	verdict string // "captured" | "ESCAPED" | "skipped"
	note    string
}

// mutateOne 单点变异：读原文件→翻转该行首个比较运算符→写回→go test→
// defer 恢复原字节（作用域级 defer：测试一结束立即还原，不等全部点）。
func mutateOne(root string, p mutPoint, pkgs []string, logPath string, st *mutState, stderr io.Writer) mutResult {
	full := filepath.Join(root, filepath.FromSlash(p.File))
	orig, err := os.ReadFile(full)
	if err != nil {
		return mutResult{"skipped", "读原文件失败:" + err.Error()}
	}
	lines := strings.Split(string(orig), "\n")
	if p.Line < 1 || p.Line > len(lines) {
		return mutResult{"skipped", "行号越界（文件与 diff 漂移）"}
	}
	idx, op, flip, ok := findCmpOp(lines[p.Line-1])
	if !ok {
		return mutResult{"skipped", "行内未找到可翻转的比较运算符"}
	}
	lines[p.Line-1] = lines[p.Line-1][:idx] + flip + lines[p.Line-1][idx+len(op):]
	mutated := []byte(strings.Join(lines, "\n"))

	st.set(full, orig)
	defer st.restoreNow(stderr)
	if err := os.WriteFile(full, mutated, 0o644); err != nil {
		return mutResult{"skipped", "写变异文件失败:" + err.Error()}
	}
	testPkgs := pkgs
	if len(testPkgs) == 0 {
		if rel := filepath.ToSlash(filepath.Dir(p.File)); rel == "." {
			testPkgs = []string{"."}
		} else {
			testPkgs = []string{"./" + rel}
		}
	}
	if captured, note := runGoTest(root, testPkgs, 120*time.Second, logPath, p, op, flip); captured {
		return mutResult{"captured", note}
	}
	return mutResult{"ESCAPED", "测试仍绿"}
}

// runGoTest 跑 go test -count=1；非零 exit（测试红或编译败）均计
// captured（变异被测试网抓住），超时视同 captured（变异致挂起也算抓住）。
// 输出追加落 logPath（长输出先落盘纪律，不回灌调用方）。
func runGoTest(root string, pkgs []string, timeout time.Duration, logPath string, p mutPoint, op, flip string) (bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", append([]string{"test", "-count=1"}, pkgs...)...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if f, lerr := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); lerr == nil {
		rc := "0"
		if ee, ok := err.(*exec.ExitError); ok {
			rc = strconv.Itoa(ee.ExitCode())
		} else if err != nil {
			rc = "err:" + err.Error()
		}
		fmt.Fprintf(f, "=== %s:%d %s→%s rc=%s ===\n%s\n", p.File, p.Line, op, flip, rc, out)
		f.Close()
	}
	if ctx.Err() == context.DeadlineExceeded {
		return true, "go test 超时（视同 captured）"
	}
	if err != nil {
		return true, "测试变红"
	}
	return false, ""
}

// mutState 跟踪「当前已改写未恢复」的文件（同一时刻至多一个），供信号
// 兜底恢复；restoreNow 幂等，写失败仅告警不 panic（人工 git checkout 兜底）。
type mutState struct {
	mu   sync.Mutex
	once sync.Once
	path string
	orig []byte
}

func (s *mutState) set(path string, orig []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path, s.orig = path, orig
}

func (s *mutState) restoreNow(stderr io.Writer) {
	s.mu.Lock()
	path, orig := s.path, s.orig
	s.path, s.orig = "", nil
	s.mu.Unlock()
	if path == "" {
		return
	}
	if err := os.WriteFile(path, orig, 0o644); err != nil && stderr != nil {
		fmt.Fprintf(stderr, "mutate: 恢复 %s 失败: %v（请 git checkout 兜底）\n", path, err)
	}
}

// cmpPairs 比较/翻转对：两字符运算符在前（防 <= 在同位置被单字符 < 的
// 短匹配抢先）。
var cmpPairs = []struct{ op, flip string }{
	{"==", "!="},
	{"!=", "=="},
	{"<=", ">"},
	{">=", "<"},
	{"<", ">="},
	{">", "<="},
}

// findCmpOp 找行内第一个（按字节位置，同位置取更长的运算符）真实比较
// 运算符；cmpOpReal 跳过 <-/<<、>> 等同形前缀。找不到返回 ok=false。
// 词法口径（2026-11-03 P2 收紧，防假 ESCAPED）：先经 cmpMasked 掩掉行注
// 释尾段与双引号字符串段，只在有效代码位找；跨行块注释 /* */、反引号 raw
// string 与 rune 字面量不做（漏候选点只少测点，不产生错位点）。
func findCmpOp(s string) (idx int, op, flip string, ok bool) {
	masked := cmpMasked(s)
	bestIdx, bestOp, bestFlip := -1, "", ""
	for _, p := range cmpPairs {
		start := 0
		for {
			i := strings.Index(masked[start:], p.op)
			if i < 0 {
				break
			}
			i += start
			start = i + 1
			if !cmpOpReal(s, i, p.op) {
				continue
			}
			if bestIdx < 0 || i < bestIdx || (i == bestIdx && len(p.op) > len(bestOp)) {
				bestIdx, bestOp, bestFlip = i, p.op, p.flip
			}
			break
		}
	}
	if bestIdx < 0 {
		return 0, "", "", false
	}
	return bestIdx, bestOp, bestFlip, true
}

// cmpMasked 行内词法掩码：双引号字符串段内容与行注释尾段替换为空格（等长
// 保索引），返回后仅在有效代码位找比较符。
//   - 双引号字符串段（含 \" 转义）整体掩掉，段内裸 // 不算注释起点；
//   - 行内 // 起整段掩掉；// 前是 : 或标识符字符/斜杠时不视为注释起点
//     （URL 形态 https:// 的两级斜杠都不触发截断）。
//
// 未闭合双引号时从引号起整段掩掉（该行视作字符串段，无候选点）——漏点
// 方向 fail-open，不产生错位点。
func cmpMasked(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '"':
			j := i + 1
			closed := false
			for j < len(b) {
				if b[j] == '\\' {
					j += 2
					continue
				}
				if b[j] == '"' {
					closed = true
					j++
					break
				}
				j++
			}
			if !closed {
				for k := i; k < len(b); k++ {
					b[k] = ' '
				}
				return string(b)
			}
			for k := i + 1; k < j-1; k++ { // 掩内容区（不含两端引号）
				b[k] = ' '
			}
			i = j - 1 // for 循环 i++ 后落到闭引号后一位
		case '/':
			if i+1 < len(b) && b[i+1] == '/' && (i == 0 || !cmpWordByte(b[i-1])) {
				for k := i; k < len(b); k++ {
					b[k] = ' '
				}
				return string(b)
			}
		}
	}
	return string(b)
}

// cmpWordByte 报告字节是否为标识符字符/冒号/斜杠（// 前属这些 → 非注释
// 起点：冒号+字母数字拦 URL scheme，斜杠拦连续斜杠的第二级）。中文等
// 多字节 rune 首字节 ≥0x80 不属此集 → 其后的 // 按注释起点掩（漏点方向
// 安全）。
func cmpWordByte(c byte) bool {
	return c == ':' || c == '/' || c == '_' ||
		(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// cmpOpReal 判定命中位置是否为真比较：`x<-1`（形似信道收发）、`a<<b`、
// `a>>b`、以及两字符运算符被单字符循环扫到的 `<=/>=` 前缀一律不算。
// 代价是 `x<-1` 这类紧写比较会被漏掉——漏候选点只少测点，不产生错位点。
func cmpOpReal(s string, i int, op string) bool {
	if op != "<" && op != ">" {
		return true
	}
	if i+1 >= len(s) {
		return true
	}
	next := s[i+1]
	if op == "<" {
		return next != '-' && next != '<' && next != '='
	}
	return next != '>' && next != '='
}

// parseDiffPoints 从 git diff --unified=0 输出提取新增行候选点：跳过
// _test.go（mutate 只测实现不改测试）与纯注释行；quotepath 转义路径
// （带引号）整文件跳过（批次 3 diff-check 同款取舍）。删除行不影响
// 新文件行号计数。
func parseDiffPoints(diff string) []mutPoint {
	var pts []mutPoint
	file := ""
	newLine := 0
	inHunk := false
	for _, raw := range strings.Split(diff, "\n") {
		ln := strings.TrimRight(raw, "\r")
		switch {
		case strings.HasPrefix(ln, "+++ "):
			p := strings.TrimPrefix(ln, "+++ ")
			inHunk = false
			if strings.HasPrefix(p, "\"") || p == "/dev/null" {
				file = ""
				continue
			}
			file = strings.TrimPrefix(p, "b/")
		case strings.HasPrefix(ln, "diff --git"):
			file, inHunk = "", false
		case strings.HasPrefix(ln, "@@"):
			if n, ok := hunkNewStart(ln); ok && file != "" {
				newLine, inHunk = n, true
			} else {
				inHunk = false
			}
		case strings.HasPrefix(ln, "+") && inHunk:
			// 行号口径：新增行先取当前 newLine 再自增（hunk 头给出的
			// 起始行本身就是首行行号，先加会整体偏 +1）。
			at := newLine
			newLine++
			body := ln[1:]
			trimmed := strings.TrimSpace(body)
			if trimmed == "" || strings.HasPrefix(trimmed, "//") {
				continue
			}
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			if _, _, _, ok := findCmpOp(body); ok {
				pts = append(pts, mutPoint{File: file, Line: at})
			}
		case strings.HasPrefix(ln, "-") && inHunk:
			// 删除行只存在于旧文件，不推进新文件行号计数。
		default:
			if !inHunk {
				continue
			}
			if strings.HasPrefix(ln, "\\") {
				continue // "\ No newline at end of file" 非内容行
			}
			newLine++ // 上下文行（unified=0 一般无；防御）
		}
	}
	return pts
}

// hunkNewStart 从 "@@ -l,s +l,e @@ ctx" 提取新文件起始行 l；字段法+前缀
// 校验，畸形头返回 false（fail-open：丢候选点，不产生错位点）。
func hunkNewStart(ln string) (int, bool) {
	fields := strings.Fields(ln)
	if len(fields) < 3 || !strings.HasPrefix(fields[2], "+") {
		return 0, false
	}
	num := strings.TrimPrefix(fields[2], "+")
	if i := strings.IndexByte(num, ','); i >= 0 {
		num = num[:i]
	}
	n, err := strconv.Atoi(num)
	if err != nil {
		return 0, false
	}
	return n, true
}

func splitPkgs(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// gitOut 跑 git 子命令返回 stdout（exec 直传 argv，不经 shell；pathspec
// '*.go' 由 git 自匹配，含子目录）。
func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}

// gitStatusSet 记 *.go 脏文件行集合（原始行含状态码，TrimSpace 后做集合
// 比较口径一致）；status 失败视作空集——退出校验退化为跳过，不误报。
func gitStatusSet(root string) map[string]bool {
	set := map[string]bool{}
	out, err := gitOut(root, "status", "--porcelain", "--", "*.go")
	if err != nil {
		return set
	}
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.Contains(ln, "\"") {
			continue // quotepath 转义行跳过（同 diff 侧口径）
		}
		set[ln] = true
	}
	return set
}
