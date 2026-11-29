package mcp

// search.go：grep / glob——包装 ripgrep 的只读检索工具。
//
// 为什么存在：ZCode 客户端在 Windows 上无内置 Grep/Glob，子代理只能走
// Bash+rg，参数要穿 MSYS 转译层（正则里的斜杠/引号被改写）。本工具参数经
// JSON-RPC 直传、argv 直给 rg，不经 shell。
//
// 领域致命项（task/2026-11-28-zb-MCP新增grep与glob工具.md）：
//  1. argv 直传禁 shell；path 恒作显式位置参数（缺省 "."）——无路径时 rg 读 stdin 挂死
//  2. 输出硬上限：条数（max_results）+单行列数（--max-columns 200）
//  3. rg 退出码 1（无命中）是正常结果；≥2/启动失败/超时一律报错（fail-closed，
//     禁把错误伪装成「无命中」）
//  4. 超限即停读并杀进程，不让 rg 跑完整个宽搜
//  5. rg 子进程隔离：`--no-config` 恒为 argv 首位＋环境剥 RIPGREP_CONFIG_PATH
//     （二轮评审：配置文件的 `--pre` 可执行任意命令）

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// rgTimeout 是单次 rg 上限；var 供测试缩短以覆盖超时分支。
	rgMaxColumns  = 200
	rgDefaultGrep = 100
	rgMaxGrep     = 1000
	rgDefaultGlob = 200
	rgMaxGlob     = 2000

	// rgMaxStderrBytes：stderr 只为报错取首行，缓冲限小防失控输出占内存。
	rgMaxStderrBytes = 16 << 10
	rgMaxLineBytes   = 1 << 20 // rg 已限 200 列，此值仅为防御非 UTF-8/异常输出

	// rgConfigEnv 是 rg 读启动配置的环境变量；runRG 的子进程环境一律剥掉
	// （名字不分大小写——Windows 环境变量名不区分大小写）。
	rgConfigEnv = "RIPGREP_CONFIG_PATH"

	noMatchText = "无命中"
)

// rgTimeout 是单次 rg 上限；var 供测试缩短以覆盖超时分支。
var rgTimeout = 20 * time.Second

const descGrep = "用 ripgrep 搜索文本(只读,argv 直传不经 shell,正则/glob 零转译)。pattern=正则(必填)；path=搜索位置(缺省为服务进程 cwd,建议恒传绝对路径)；glob=文件过滤(同 rg -g；是白名单 glob,会绕过 .gitignore 与隐藏规则把匹配到的被忽略/隐藏文件也纳入搜索)；mode=content(路径:行号:内容,缺省)|files(命中文件)|count(每文件计数)；ignore_case=忽略大小写；max_results 缺省 100 上限 1000,超出截断并注明。单行超 200 列截断。无命中返回「无命中」；rg 缺失/出错/超时返回错误(可用环境变量 ZB_RG 指定 rg 路径)"

const descGlob = "用 ripgrep 按 glob 列文件(只读)。pattern=glob(必填,如 **/*_test.go)；path=查找位置(缺省为服务进程 cwd,建议恒传绝对路径)；max_results 缺省 200 上限 2000,超出截断并注明。结果排序输出。白名单 glob：`*`／`**` 形态会列出被 .gitignore 忽略与隐藏的文件。无命中返回「无命中」；rg 缺失/出错返回错误(可用环境变量 ZB_RG 指定 rg 路径)"

// rgChildEnv 返回 rg 子进程环境：继承当前进程全部变量，剥掉 rgConfigEnv
// （不分大小写）。显式设置 cmd.Env 后子进程不再自动继承，故须整体重建。
func rgChildEnv() []string {
	env := os.Environ()
	out := env[:0:0]
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, rgConfigEnv) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Glob       string `json:"glob"`
	Mode       string `json:"mode"`
	IgnoreCase bool   `json:"ignore_case"`
	MaxResults int    `json:"max_results"`
}

type globArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	MaxResults int    `json:"max_results"`
}

func clampMax(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// findRG 解析 rg 可执行文件：ZB_RG 显式优先（不存在直接报错，不静默回退
// PATH——用户显式指定却走偏是难查的幻觉源）→ PATH。
func findRG() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("ZB_RG")); raw != "" {
		// 先转绝对路径再 Stat：相对路径按 serve cwd 解析，随 cwd 漂移
		//（查到的与报错里写的不是同一文件）。
		p, err := filepath.Abs(raw)
		if err != nil {
			return "", fmt.Errorf("ZB_RG 路径无法解析: %s（%v）", raw, err)
		}
		if fi, err := os.Stat(p); err != nil || fi.IsDir() {
			return "", fmt.Errorf("ZB_RG 指向的 rg 不存在或不是文件: %s（改设为 rg 可执行文件的绝对路径，或清空该变量走 PATH）", p)
		}
		return p, nil
	}
	p, err := exec.LookPath("rg")
	if err != nil {
		return "", fmt.Errorf("未找到 ripgrep（PATH 无 rg）：请把 rg 所在目录加入 PATH，或设环境变量 ZB_RG 指向 rg 可执行文件的绝对路径")
	}
	return p, nil
}

// rgResult 是一次 rg 调用的归一化结果。
type rgResult struct {
	Lines     []string
	Truncated bool
	Err       string
}

// runRG 执行 rg（argv 已组装完毕）并按 maxResults 截取 stdout 行：
//   - 读满 maxResults 行后再多读一行判定「还有」→ truncated，随即杀进程
//     （此时退出码无意义，不再判读）
//   - 未截断时按退出码归一：0=有结果；1=无命中；≥2=错误（附 stderr 首行）
func runRG(ctx context.Context, rg string, argv []string, maxResults int) rgResult {
	ctx, cancel := context.WithTimeout(ctx, rgTimeout)
	defer cancel()

	// --no-config 必须是 argv 首位：禁止 rg 读 RIPGREP_CONFIG_PATH 指向的配置
	// 文件（其中 --pre=<cmd> 可执行任意命令，2026-11-28 评审实证）。argv 由
	// 调用方组装，统一在此前置，grep/glob 两条启动路径不可能漏。
	argv = append([]string{"--no-config"}, argv...)
	cmd := exec.CommandContext(ctx, rg, argv...) // argv 直传，不经 shell
	cmd.Dir = ""                                 // 留空=服务进程 cwd（path 是 rg 的位置参数，不是进程 cwd）
	cmd.Env = rgChildEnv()                       // 纵深：--no-config 之外再剥掉配置变量
	cmd.Cancel = func() error { return cmd.Process.Kill() }
	cmd.WaitDelay = 2 * time.Second // ctx 到期杀进程后管道仍未关时强制返回，Wait 不悬挂
	platformSetup(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return rgResult{Err: "rg stdout pipe: " + err.Error()}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return rgResult{Err: "rg stderr pipe: " + err.Error()}
	}
	// cmd.Stdin 恒 nil=Go 接空设备：不继承服务进程 stdin。
	if err := cmd.Start(); err != nil {
		return rgResult{Err: fmt.Sprintf("rg 启动失败（%s）: %v", rg, err)}
	}
	tree := attachProcessTree(cmd)
	defer tree.close()

	errCh := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, io.LimitReader(stderr, rgMaxStderrBytes+1))
		errCh <- strings.TrimSpace(buf.String())
	}()

	res := rgResult{Lines: make([]string, 0, maxResults)}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64<<10), rgMaxLineBytes)
	readErr := ""
	for sc.Scan() {
		if len(res.Lines) >= maxResults {
			res.Truncated = true
			break
		}
		res.Lines = append(res.Lines, trimDotPath(sc.Text()))
	}
	if !res.Truncated && sc.Err() != nil {
		readErr = sc.Err().Error()
	}

	if res.Truncated || ctx.Err() != nil {
		killTree(tree, cmd)
		_ = cmd.Wait()
		<-errCh
		if ctx.Err() != nil {
			return rgResult{Err: fmt.Sprintf("rg 超时（上限 %s），已终止；请缩小 path 或收紧 pattern", rgTimeout)}
		}
		return res
	}
	waitErr := cmd.Wait()
	stderrText := <-errCh
	if ctx.Err() != nil {
		return rgResult{Err: fmt.Sprintf("rg 超时（上限 %s），已终止；请缩小 path 或收紧 pattern", rgTimeout)}
	}
	if readErr != "" {
		return rgResult{Err: "rg 输出读取失败: " + readErr}
	}
	code := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if !errors.As(waitErr, &ee) {
			return rgResult{Err: "rg wait: " + waitErr.Error()}
		}
		code = ee.ExitCode()
	}
	switch {
	case code == 0:
		return res
	case code == 1:
		// rg 语义：1=无命中。仅当一行都没读到才算无命中（防御性：有输出却
		// 退 1 属异常形态，不吞）。
		if len(res.Lines) == 0 {
			return rgResult{}
		}
		return res
	default:
		return rgResult{Err: fmt.Sprintf("rg 异常退出（码 %d）: %s", code, firstLine(stderrText))}
	}
}

// trimDotPath 去掉 rg 对显式 "." 位置参数加的相对前缀。分隔符按平台输出：
// 类 Unix 为 "./"，Windows 版 rg 为 ".\"（实测 14.1.1），两形态都处理；仅剥离
// 行首的 "." 一层（".." 前缀是调用方显式传的上级路径，原样保留）。
func trimDotPath(line string) string {
	if strings.HasPrefix(line, "./") {
		return line[2:]
	}
	if strings.HasPrefix(line, `.\`) {
		return line[2:]
	}
	return line
}

func firstLine(s string) string {
	if s == "" {
		return "(无 stderr 输出)"
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// renderLines 拼装返回文本；truncated 时追加截断标记。
func renderLines(lines []string, truncated bool) string {
	if len(lines) == 0 {
		return noMatchText
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	if truncated {
		fmt.Fprintf(&b, "…已截断（仅显示前 %d 条）\n", len(lines))
	}
	return b.String()
}

// searchOutcome 归一化：有行=结果文本（truncated 追加标记）；无行且非截断=
// rg 退出码 1 的「无命中」（正常结果）；Err 非空=错误（调用方走 isError 通道）。
func (r rgResult) outcome() (string, error) {
	if r.Err != "" {
		return "", errors.New(r.Err)
	}
	return renderLines(r.Lines, r.Truncated), nil
}

// handleGrep 是 grep 工具体。
func (s *Server) handleGrep(a grepArgs) (string, error) {
	if strings.TrimSpace(a.Pattern) == "" {
		return "", errors.New("pattern 必填（grep 入参：pattern:string, path?:string, glob?:string, mode?:content|files|count, ignore_case?:bool, max_results?:int）")
	}
	mode := a.Mode
	if mode == "" {
		mode = "content"
	}
	if mode != "content" && mode != "files" && mode != "count" {
		return "", fmt.Errorf("mode 仅支持 content / files / count（收到 %q）", mode)
	}
	maxResults := clampMax(a.MaxResults, rgDefaultGrep, rgMaxGrep)
	path := a.Path
	if strings.TrimSpace(path) == "" {
		path = "."
	}

	argv := []string{"-n", "--no-heading", "--color", "never",
		"--max-columns", fmt.Sprint(rgMaxColumns), "--max-columns-preview"}
	if a.IgnoreCase {
		argv = append(argv, "-i")
	}
	if a.Glob != "" {
		argv = append(argv, "-g", a.Glob)
	}
	switch mode {
	case "files":
		argv = append(argv, "-l")
	case "count":
		argv = append(argv, "-c")
	}
	// -e：以 - 开头的 pattern 不被当成开关；-- 之后的 path 恒为位置参数。
	argv = append(argv, "-e", a.Pattern, "--", path)

	rg, err := findRG()
	if err != nil {
		return "", err
	}
	return runRG(context.Background(), rg, argv, maxResults).outcome()
}

// handleGlob 是 glob 工具体：rg --files -g <pattern> -- <path>，结果排序。
func (s *Server) handleGlob(a globArgs) (string, error) {
	if strings.TrimSpace(a.Pattern) == "" {
		return "", errors.New("pattern 必填（glob 入参：pattern:string, path?:string, max_results?:int）")
	}
	maxResults := clampMax(a.MaxResults, rgDefaultGlob, rgMaxGlob)
	path := a.Path
	if strings.TrimSpace(path) == "" {
		path = "."
	}
	rg, err := findRG()
	if err != nil {
		return "", err
	}
	// 排序只作用于取到的前 maxResults 条（rg 超限即被杀；全量排序需要跑完
	// 整个遍历，与硬上限目标相悖）。
	res := runRG(context.Background(), rg, []string{"--files", "-g", a.Pattern, "--", path}, maxResults)
	if res.Err != "" {
		return "", errors.New(res.Err)
	}
	sort.Strings(res.Lines)
	return renderLines(res.Lines, res.Truncated), nil
}
