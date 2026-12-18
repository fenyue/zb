package mcp

// exec.go：结构化执行通道（run_script / run_exec）。
//
// 为什么存在：Bash 命令行是字符串通道，数据要穿三层转译层（bash 引号/转义 →
// MSYS 路径转换 → 控制台编码），每一层都是变形点（lessons #28/#260/#62/#254
// 等 12 条通道病）。本工具参数经 JSON-RPC 直传、argv 数组直给 exec.Command，
// 不经任何 shell——转义链物理消失。
//
// 领域致命项（见 task/2026-09-21-zb-结构化执行通道mcp.md）：
//  1. 禁止 shell 拼串（无 shell 开关，永不提供）
//  2. 超时杀进程树防孤儿
//  3. stdout/stderr 并发收集（顺序读管道满=死锁）
//  4. 截断保尾 + truncated 真实标志（错误信息在尾部）
//  5. cwd 显式：相对路径拒绝（防「以为的项目根」漂移）；返回 resolved_cwd
//  6. 临时目录 defer 清理
//  7. python 强制 UTF-8；非 UTF-8 输出打 encoding_suspect 标记

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	defaultTimeoutMS = 60_000
	maxTimeoutMS     = 600_000
	maxCodeBytes     = 1 << 20 // 1 MiB
	maxStreamBytes   = 128 << 10

	// maxStreamReadBytes：collectStream 读取/缓冲上限=截断阈值的 8 倍——
	// 失控脚本可无限输出，无界 io.Copy 缓冲会 OOM 常驻 serve 进程。
	maxStreamReadBytes = maxStreamBytes * 8
)

// runScriptArgs / runExecArgs 是两工具入参。Args 元素必须 string（数组混入
// 数字/对象时 json.Unmarshal 整体报错，由调用方给出结构化提示）。
type runScriptArgs struct {
	Lang      string   `json:"lang"`
	Code      string   `json:"code"`
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd"`
	TimeoutMS int      `json:"timeout_ms"`
}

// defaultScriptLang lang 入参可选化后的缺省语言（python 覆盖最高频用法，
// schema required 同步只剩 code——M3）。
const defaultScriptLang = "python"

// normScriptLang 归一脚本语言：缺失/空串缺省 python；非空值原样返回——
// 未知语言仍由 findInterpreter 拒绝，禁在此吞错。
func normScriptLang(lang string) string {
	if lang == "" {
		return defaultScriptLang
	}
	return lang
}

type runExecArgs struct {
	Exe       string   `json:"exe"`
	Args      []string `json:"args"`
	Cwd       string   `json:"cwd"`
	TimeoutMS int      `json:"timeout_ms"`
}

// execOutcome 是两工具统一返回（content.text 即其 JSON 序列化）。
type execOutcome struct {
	OK              bool   `json:"ok"`
	ExitCode        int    `json:"exit_code"`
	TimedOut        bool   `json:"timed_out"`
	SpawnError      string `json:"spawn_error,omitempty"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	EncodingSuspect bool   `json:"encoding_suspect,omitempty"`
	DurationMS      int64  `json:"duration_ms"`
	Interpreter     string `json:"interpreter,omitempty"`
	ResolvedCwd     string `json:"resolved_cwd"`
	// Hint 是失败归因后的下一步建议（classifyOutcome/hintFor 产出；成功为空、
	// omitempty 省略）。只做建议，不改变 ok/exit_code/重试语义。
	Hint string `json:"hint,omitempty"`
	// go 专用：cached 恒回显（false=编译过或非 go；去掉 omitempty 防调用
	// 方无法区分「未命中」与「非 go 场景」）；compile_ms 为本次编译耗时
	//（命中=0，omitempty 省略）。
	Cached    bool  `json:"cached"`
	CompileMS int64 `json:"compile_ms,omitempty"`
}

// normTimeoutMS 归一超时（毫秒）；缺省 defaultTimeoutMS，越界钳到上限。
func normTimeoutMS(ms int) int {
	if ms <= 0 {
		return defaultTimeoutMS
	}
	if ms > maxTimeoutMS {
		return maxTimeoutMS
	}
	return ms
}

// resolveCwd 校验 cwd：空=进程 cwd；相对路径拒绝（执行目录歧义是 #299 类
// 事故根源，宁报错不猜）；不存在/非目录拒绝。
func resolveCwd(cwd string) (string, error) {
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("取进程 cwd: %w", err)
		}
		return wd, nil
	}
	if !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("cwd 必须是绝对路径（拒绝相对路径防执行目录漂移）: %s", cwd)
	}
	fi, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("cwd 不存在: %s: %w", cwd, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("cwd 不是目录: %s", cwd)
	}
	return cwd, nil
}

// collectStream 读 r 至多 maxStreamReadBytes+1 字节入缓冲（+1 只为判定
// 达限），超 maxStreamBytes 保尾段（错误信息在尾部），返回内容与截断标志。
// 缓冲上限=截断阈值 8 倍：失控脚本可无限输出，无界 io.Copy 缓冲会 OOM
// 常驻 serve 进程。达上限后继续排空管道但不缓冲（不消费则子进程写管道
// 阻塞、Wait 死锁），此时真实尾部已丢弃，返回退化为已缓冲段的尾段、
// truncated 仍为 true。采集 goroutine 驱动（stdout/stderr 必须并发排空
// 防死锁）；进程被杀时 pipe 断开错误属常态，已读内容仍有效。
func collectStream(r io.ReadCloser) (string, bool) {
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, io.LimitReader(r, maxStreamReadBytes+1))
	b := buf.Bytes()
	if len(b) > maxStreamReadBytes {
		_, _ = io.Copy(io.Discard, r)
		return string(b[len(b)-maxStreamBytes:]), true
	}
	if len(b) <= maxStreamBytes {
		return string(b), false
	}
	return string(b[len(b)-maxStreamBytes:]), true
}

// runCommand 执行已构造好的 cmd（Path/Args/Dir/Env 全部就位）：双流并发
// 采集、Wait 归一退出码、超时（ctx 到期）杀树。平台差异（进程组/Job Object
// attach/杀树方式）在 exec_windows.go / exec_unix.go。
func runCommand(ctx context.Context, cmd *exec.Cmd) execOutcome {
	out := execOutcome{ExitCode: -1, ResolvedCwd: cmd.Dir}
	platformSetup(cmd)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		out.SpawnError = "stdout pipe: " + err.Error()
		return out
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		out.SpawnError = "stderr pipe: " + err.Error()
		return out
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		out.SpawnError = fmt.Sprintf("启动失败（exe=%s）: %v", cmd.Path, err)
		out.DurationMS = time.Since(start).Milliseconds()
		return out
	}
	// spawn 即 attach（领域致命项 4）：Job 在等待前就位，整树纳入击杀范围；
	// tree=nil（平台无此机制/attach 失败）时 killTree 内部走兜底路径。
	tree := attachProcessTree(cmd)

	var so, se string
	var soTr, seTr bool
	done := make(chan struct{}, 2)
	go func() { so, soTr = collectStream(stdoutPipe); done <- struct{}{} }()
	go func() { se, seTr = collectStream(stderrPipe); done <- struct{}{} }()

	// 看门狗：ctx 到期必须趁 Wait 阻塞期间杀树（等 Wait 返回再杀=死锁——
	// 进程挂着时 Wait 永不返回）；正常路径以 watchDone 关闭看门狗。
	// 收尾顺序显式固定（数据竞争修复）：close(watchDone) → wg join →
	// tree.close()。此前依赖 defer LIFO（close watchDone 先于 tree.close），
	// 收尾时 select 双 case 就绪随机选中 ctx.Done 分支，goroutine 内 killTree
	// 读 t.job/TerminateJobObject 与主路径 close 的 CloseHandle/t.job=0 并发
	// ——句柄复用时甚至误伤无关对象；wg join 保证 killTree 全部完成才关句柄。
	watchDone := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	defer func() {
		close(watchDone)
		watchWG.Wait() // join 后才关句柄：killTree 与 close 不再并发
		tree.close()
	}()
	go func() {
		defer watchWG.Done()
		select {
		case <-ctx.Done():
			killTree(tree, cmd)
		case <-watchDone:
		}
	}()

	waitErr := cmd.Wait()
	<-done
	<-done
	out.DurationMS = time.Since(start).Milliseconds()

	if ctx.Err() == context.DeadlineExceeded {
		killTree(tree, cmd)
		out.TimedOut = true
		out.SpawnError = fmt.Sprintf("超时被终止，已杀进程树: %v", waitErr)
	} else if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			out.ExitCode = ee.ExitCode()
		} else {
			out.SpawnError = "wait: " + waitErr.Error()
		}
	} else {
		out.ExitCode = 0
		out.OK = true
	}
	out.Stdout, out.StdoutTruncated = so, soTr
	out.Stderr, out.StderrTruncated = se, seTr
	// 非 UTF-8 输出（Windows 原生 exe 常见 GBK）：标记让调用方警觉，
	// 不在本层做解码（依赖面最小化；JSON 序列化对无效字节以 U+FFFD 兜底）。
	out.EncodingSuspect = !utf8.ValidString(so) || !utf8.ValidString(se)
	return out
}

// findInterpreter 解析解释器绝对路径。lang 分支：
//   - python：三层——ZB_PYTHON 显式（shim 拒绝）→ PATH 真二进制（.bat/.cmd/
//     .com shim 跳过：pyenv-win/conda/Store 的 shim 内部 cmd /c 再转译会
//     破坏 argv 完整性）→ pyenv-win versions 语义版本降序扫描
//   - go：LookPath("go")（go run 单文件；GOCACHE 全局缓存使重复调用递增提速）
//
// 全部不可用时报列出尝试详情的错误（python 可引导设置 ZB_PYTHON）。
func findInterpreter(lang string) (string, error) {
	switch lang {
	case "python":
		return findPython()
	case "go":
		if p, err := exec.LookPath("go"); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("未找到 go 工具链（PATH 无 go；本工具以 go run 跑单文件程序，适合计算密集探针）")
	default:
		return "", fmt.Errorf("lang 仅支持 python / go（收到 %q）", lang)
	}
}

func findPython() (string, error) {
	var tried []string
	if p := os.Getenv("ZB_PYTHON"); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if ext := strings.ToLower(filepath.Ext(abs)); ext == ".bat" || ext == ".cmd" || ext == ".com" {
			tried = append(tried, "ZB_PYTHON="+p+"(shim 拒绝：会破坏 argv)")
		} else if fi, err := os.Stat(abs); err == nil && !fi.IsDir() {
			return abs, nil
		} else {
			tried = append(tried, "ZB_PYTHON="+p+"(无效)")
		}
	}
	names := []string{"python", "python3"}
	if runtime.GOOS == "windows" {
		names = append(names, "py")
	}
	for _, n := range names {
		p, err := exec.LookPath(n)
		if err != nil {
			tried = append(tried, n)
			continue
		}
		if ext := strings.ToLower(filepath.Ext(p)); ext != ".exe" && ext != "" {
			tried = append(tried, n+"→"+ext+"(shim 跳过)")
			continue
		}
		return p, nil
	}
	for _, p := range pyenvWinCandidates() {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	tried = append(tried, "pyenv-win versions(无)")
	return "", fmt.Errorf("未找到可用的真二进制 python 解释器（尝试过: %s；可设 ZB_PYTHON 指向 python.exe 绝对路径）",
		strings.Join(tried, ", "))
}

// pyenvWinCandidates 扫描 Windows pyenv 标准目录的真 python.exe，按版本目
// 录名语义降序（3.14.2 > 3.9.13 > dev）。非 Windows/目录不存在返回空。
func pyenvWinCandidates() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	base := filepath.Join(home, ".pyenv", "pyenv-win", "versions")
	des, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var vers []string
	for _, de := range des {
		if de.IsDir() {
			vers = append(vers, de.Name())
		}
	}
	sort.Slice(vers, func(i, j int) bool { return verLess(vers[j], vers[i]) })
	out := make([]string, 0, len(vers))
	for _, v := range vers {
		out = append(out, filepath.Join(base, v, "python.exe"))
	}
	return out
}

// verLess 按点分数字段比较版本名；非数字段退化为字符串比较（稳定即可）。
func verLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, ex := strconv.Atoi(pa[i])
		y, ey := strconv.Atoi(pb[i])
		if ex == nil && ey == nil {
			if x != y {
				return x < y
			}
			continue
		}
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return len(pa) < len(pb)
}

// handleRunScript 是 run_script 工具体（对外签名与返回结构不变）：在
// runScriptInner 之外统一做计时、错误归因（Hint）与统计落盘——参数校验、
// 解释器/cwd 解析、spawn 失败、正常执行等全部返回路径共用同一记录点。
// 归因/落盘 fail-open：纯函数限定 panic 面，recordExec 任何错误只写 stderr，
// 绝不影响工具返回（领域致命项 3/5）。
func (s *Server) handleRunScript(a runScriptArgs) execOutcome {
	// lang 归一在统计/归因之前：classify/hintFor/recordExec 与执行体看到的
	// 都是生效语言；lang 有值时零变化（M3 不变量）。
	a.Lang = normScriptLang(a.Lang)
	start := time.Now()
	out := s.runScriptInner(a)
	class := classifyOutcome(a.Lang, out)
	out.Hint = hintFor(class, a.Lang)
	s.recordExec(execRecord{
		TS:         time.Now().Format(time.RFC3339),
		Tool:       "run_script",
		Lang:       a.Lang,
		OK:         out.OK,
		ExitCode:   out.ExitCode,
		TimedOut:   out.TimedOut,
		DurationMS: time.Since(start).Milliseconds(),
		Class:      class,
	})
	return out
}

// runScriptInner 是 run_script 的实际执行体：python 落临时文件执行（代码即
// 数据，JSON 直传零转义）；go 走内容哈希 exe 缓存——同代码编译一次存二进制，
// 之后直跑（绕过 go run 每次 ~300ms 编译链接；首次新代码编译是编译型
// 语言的物理地板，同代码复用即零编译）。
func (s *Server) runScriptInner(a runScriptArgs) execOutcome {
	if strings.TrimSpace(a.Code) == "" {
		return execOutcome{ExitCode: -1, SpawnError: "缺少必填字段 code（源代码 JSON 字符串直传，无需任何转义）"}
	}
	if len(a.Code) > maxCodeBytes {
		return execOutcome{ExitCode: -1, SpawnError: fmt.Sprintf("code 超 %d 字节上限", maxCodeBytes)}
	}
	interpreter, err := findInterpreter(a.Lang)
	if err != nil {
		return execOutcome{ExitCode: -1, SpawnError: err.Error()}
	}
	cwd, err := resolveCwd(a.Cwd)
	if err != nil {
		return execOutcome{ExitCode: -1, SpawnError: err.Error()}
	}

	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(normTimeoutMS(a.TimeoutMS))*time.Millisecond)
	defer cancel()

	var cmd *exec.Cmd
	var cached bool
	var compileMS int64
	if a.Lang == "go" {
		target, c, ms, err := buildGoCached(a.Code)
		if err != nil {
			return execOutcome{ExitCode: -1, SpawnError: err.Error()}
		}
		cached, compileMS = c, ms
		cmd = exec.Command(target, a.Args...) // 缓存二进制直跑：argv 原样
	} else {
		dir, keep, err := runScriptScratchDir(a.Cwd)
		if err != nil {
			return execOutcome{ExitCode: -1, SpawnError: "临时目录: " + err.Error()}
		}
		if !keep {
			// 确定性清理：系统临时根内，残留无害不阻断（项目 tmp 分支不删——
			// 落点语义见 runScriptScratchDir）。
			defer os.RemoveAll(dir)
		}
		script := filepath.Join(dir, "main.py")
		// os.WriteFile 写 UTF-8 无 BOM（Go 字符串即 UTF-8 字节）
		if err := os.WriteFile(script, []byte(a.Code), 0o600); err != nil {
			return execOutcome{ExitCode: -1, SpawnError: "写脚本: " + err.Error()}
		}
		cmd = exec.Command(interpreter, append([]string{script}, a.Args...)...)
		// Windows 控制台 GBK 根治：解释器全程强制 UTF-8（约定 PYTHONUTF8=1）
		cmd.Env = append(os.Environ(), "PYTHONUTF8=1", "PYTHONIOENCODING=utf-8")
	}
	cmd.Dir = cwd
	out := runCommand(ctx, cmd)
	out.Interpreter = interpreter
	out.Cached, out.CompileMS = cached, compileMS
	return out
}

// runScriptScratchDir 决定 python 源文件落点（T5，2026-09-29）：临时产物
// 一律进项目 tmp/ 约定——cwdArg 非空=调用方显式传项目根，落
// <cwd>/tmp/zb-run-<rand>/ 且保留不删（可追溯+自包含；repo tmp/ 由 ops
// integrate 既有 >30 天清理兜底）；cwdArg 空=resolveCwd 兜底到服务进程
// cwd，无法断言是项目根，保持系统 TEMP+即时删（原状）。项目 tmp 创建
// 失败（同名文件占位/权限）回退系统 TEMP（fail-open：落点降级禁阻断
// 执行）。keep=false 时调用方负责 RemoveAll。
func runScriptScratchDir(cwdArg string) (dir string, keep bool, err error) {
	if cwdArg != "" {
		dirRoot := filepath.Join(cwdArg, "tmp")
		if mkErr := os.MkdirAll(dirRoot, 0o755); mkErr == nil {
			if d, tErr := os.MkdirTemp(dirRoot, "zb-run-"); tErr == nil {
				return d, true, nil
			}
		}
		// 项目 tmp 不可用 → 降级系统 TEMP（fail-open）
	}
	d, tErr := os.MkdirTemp("", "zb-run-script-")
	if tErr != nil {
		return "", false, tErr
	}
	return d, false, nil
}

// ---- go 内容哈希 exe 缓存（「同代码不重复编译」层）----
//
// 为什么不是后台服务+HTTP/WebSocket：MCP serve 本身已是常驻预编译进程
//（run_exec 的 17ms 就是证明——通信零开销），瓶颈纯在编译；换协议省不掉
// 一次编译。缓存把「同代码复跑/只改 argv」（探针迭代主形态）降到直跑
// 二进制 ~30ms。哈希掺 go 工具链指纹，换 toolchain 自动失效重编。

// goVersionFP 缓存 go 工具链指纹（sync.Once：每进程一次）。
var goVersionFP = sync.OnceValue(func() string {
	out, err := exec.Command("go", "env", "GOVERSION").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
})

// goCacheDir 解析 go 探针编译缓存目录：ZB_GOCACHE_DIR 覆盖（测试隔离/运维
// 迁移用），缺省 UserCacheDir/zb/gocache（Win=%LOCALAPPDATA%\zb\gocache、
// mac=~/Library/Caches/zb/gocache）。测试经覆盖走临时目录，不碰真实环境。
func goCacheDir() (string, error) {
	if d := strings.TrimSpace(os.Getenv("ZB_GOCACHE_DIR")); d != "" {
		return d, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "zb", "gocache"), nil
}

// buildGoCached 编译并缓存（或命中直取）。MCP Serve 逐行串行处理，无并发
// 竞态；缓存目录丢损失速度不损正确性。
func buildGoCached(code string) (target string, cached bool, compileMS int64, err error) {
	sum := sha256.Sum256([]byte(goVersionFP() + "\x00" + code))
	key := hex.EncodeToString(sum[:16])
	dir, err := goCacheDir()
	if err != nil {
		return "", false, 0, fmt.Errorf("缓存目录: %w", err)
	}
	if runtime.GOOS == "windows" {
		target = filepath.Join(dir, key+".exe")
	} else {
		target = filepath.Join(dir, key)
	}
	if fi, statErr := os.Stat(target); statErr == nil && !fi.IsDir() {
		return target, true, 0, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, 0, fmt.Errorf("建缓存目录: %w", err)
	}
	src := filepath.Join(dir, key+".go")
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		return "", false, 0, fmt.Errorf("写源: %w", err)
	}
	t0 := time.Now()
	// go build 而非 go run：省 wrapper 进程层；-ldflags 缩二进制加速链接
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", target, src)
	if out, berr := cmd.CombinedOutput(); berr != nil {
		os.Remove(src)
		return "", false, 0, fmt.Errorf("go build 失败: %v\n%s", berr, tailText(out, 4096))
	}
	pruneGoCache(dir)
	return target, false, time.Since(t0).Milliseconds(), nil
}

// pruneGoCache 惰性清理：超 512 项按 mtime 清旧到 256（失败静默——缓存
// 治理不影响正确性）。
func pruneGoCache(dir string) {
	des, err := os.ReadDir(dir)
	if err != nil || len(des) <= 512 {
		return
	}
	type ent struct {
		name  string
		mtime time.Time
	}
	var ents []ent
	for _, de := range des {
		if fi, err := de.Info(); err == nil {
			ents = append(ents, ent{de.Name(), fi.ModTime()})
		}
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].mtime.Before(ents[j].mtime) })
	for _, e := range ents[:len(ents)-256] {
		_ = os.Remove(filepath.Join(dir, e.name))
	}
}

// tailText 取尾段文本（编译错误在尾部）。
func tailText(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

// handleRunExec 是 run_exec 工具体：任意 exe 的 argv 直传执行（消灭 MSYS
// 路径转换/引号重建——参数原样到达，Windows /T /PID 等开关不再被改写）。
func (s *Server) handleRunExec(a runExecArgs) execOutcome {
	if strings.TrimSpace(a.Exe) == "" {
		return execOutcome{ExitCode: -1, SpawnError: "exe 必填（可执行文件名或绝对路径）"}
	}
	exe := a.Exe
	if !filepath.IsAbs(exe) {
		p, err := exec.LookPath(exe)
		if err != nil {
			return execOutcome{ExitCode: -1, SpawnError: fmt.Sprintf("exe 不在 PATH 且非绝对路径: %s: %v", exe, err)}
		}
		exe = p
	}
	cwd, err := resolveCwd(a.Cwd)
	if err != nil {
		return execOutcome{ExitCode: -1, SpawnError: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(normTimeoutMS(a.TimeoutMS))*time.Millisecond)
	defer cancel()
	// env 不设：继承进程环境（尊重调用方环境，run_exec 保持原样语义）
	cmd := exec.Command(exe, a.Args...)
	cmd.Dir = cwd
	return runCommand(ctx, cmd)
}

// outcomeJSON 序列化为返回文本（MCP content.text 承载确定性 JSON——调用方
// json.loads 即字段级访问，无格式解析面）。
func outcomeJSON(o execOutcome) string {
	b, err := json.Marshal(o)
	if err != nil {
		// execOutcome 全基元字段，Marshal 不可达失败；兜底防空洞
		return fmt.Sprintf(`{"ok":false,"spawn_error":"序列化失败: %v"}`, err)
	}
	return string(b)
}
