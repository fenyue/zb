// cli.go：zb statusbar check/install/remove 子命令（2026-11-24 M4）。
// check 纯检测零写副作用；install/remove 走等长 asar 补丁，Program Files
// 无写权限时经 PowerShell Start-Process -Verb RunAs 提权重执行（非阻塞
// Start，父子进程以 <数据根>/statusbar/elevated-result.json 交接）。
// 纪律（领域致命项 #2）：UAC 弹窗只由用户手动 CLI 发起，serve/hook 等
// 自动路径绝不进入本文件；POST install/remove HTTP 端点刻意不做。
package statusbar

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"zb/internal/paths"
)

// DefaultPort 读 <home>/.zcode/zb.port（serve 写，内容 "<host>:<port>"，
// 原子写保证完整）；缺失/损坏回落 7900（httpapi.DefaultPort 同值，此处
// 不反向 import 防环）。
func DefaultPort(home string) int {
	b, err := os.ReadFile(filepath.Join(home, ".zcode", "zb.port"))
	if err != nil {
		return 7900
	}
	s := strings.TrimSpace(string(b))
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		s = s[i+1:]
	}
	p, err := strconv.Atoi(s)
	if err != nil || p <= 0 || p > 65535 {
		return 7900
	}
	return p
}

// Check 汇总注入态（CLI check 与 httpapi state 端点共用单一推导，防两
// 处口径漂移）。Open 失败→state:"inaccessible"（fail-open，调用方不拿
// error）；needs_reinstall 两判据：①已注入但 loader 端口 ≠ 当前 serve
// 端口（端口漂移）；②未注入但存在 size 不符的旧备份（ZCode 升级覆盖，
// 致命项 #3——禁止用旧备份还原，只能重装）。
func Check(asarPath, dataRoot string, curPort int) map[string]any {
	out := map[string]any{
		"asar": asarPath, "port": curPort,
		"injected": false, "writable": false,
		"state":         "inaccessible",
		"backup_exists": false, "backup_size_match": false,
		"needs_reinstall": false,
	}
	if asarPath == "" {
		return out
	}
	ar, err := Open(asarPath)
	if err != nil {
		return out
	}
	st, html, err := ar.State(dataRoot)
	if err != nil {
		return out
	}
	sizeMatch := false
	if e, ok := ar.entries[RendererEntry]; ok {
		_, sizeMatch = loadBackup(dataRoot, e)
	}
	// loader 内容过期也算 needs（仅比端口会漏判同端口内容变更——
	// 2026-11-25 404 路径修复时 check 报 needs_reinstall:false 的实锤）。
	staleLoader := false
	if st.Injected {
		if m := markerRe.FindIndex(html); m == nil ||
			!bytes.Equal(html[m[0]:m[1]], Loader(curPort)) {
			staleLoader = true
		}
	}
	needs := (st.Injected && st.Port != curPort) || staleLoader ||
		(!st.Injected && st.Backup && !sizeMatch)
	state := "clean"
	switch {
	case needs:
		state = "needs_reinstall"
	case st.Injected:
		state = "injected"
	}
	out["injected"] = st.Injected
	out["writable"] = st.Writable
	out["state"] = state
	out["backup_exists"] = st.Backup
	out["backup_size_match"] = sizeMatch
	out["needs_reinstall"] = needs
	return out
}

// Run 是 `zb statusbar` 入口（main.go case 分发；错误走 main 的
// err→exit 1 中文报错——非 hook 链，无 fail-open 约束）。
func Run(args []string) error {
	if len(args) == 0 {
		return errors.New("缺少子命令：zb statusbar check|install|remove [--asar P] [--dataroot P] [--port N]")
	}
	sub, rest := args[0], args[1:]
	fs := flag.NewFlagSet("statusbar-"+sub, flag.ExitOnError)
	asar := fs.String("asar", DefaultAsarPath(), "app.asar 路径（缺省自动探测常见安装位）")
	dataroot := fs.String("dataroot", paths.DataRoot(), "zb 数据根（备份/提权结果文件所在）")
	port := fs.Int("port", 0, "zb serve 端口（缺省读 ~/.zcode/zb.port，兜底 7900）")
	elevated := fs.Bool("elevated", false, "内部标记：UAC 提权子进程形态（手动误用无副作用，直接补丁）")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if *port == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("解析用户主目录: %w", err)
		}
		*port = DefaultPort(home)
	}
	switch sub {
	case "check":
		return runCheck(*asar, *dataroot, *port)
	case "install", "remove":
		return runPatch(sub, *asar, *dataroot, *port, *elevated)
	default:
		return fmt.Errorf("未知子命令 %q：zb statusbar check|install|remove", sub)
	}
}

// runCheck 打印状态 JSON（三态 clean/injected/needs_reinstall + 备份/
// 可写性；不可写附 UAC 提示）。asar 探测不到也照常输出 inaccessible JSON。
func runCheck(asar, dataRoot string, port int) error {
	out := Check(asar, dataRoot, port)
	if w, _ := out["writable"].(bool); !w {
		out["hint"] = "需要管理员权限，install 会弹 UAC"
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// runPatch install/remove 公共入口：可写→直接补丁；不可写→提权重执行。
func runPatch(op, asar, dataRoot string, port int, elevated bool) error {
	if elevated {
		return runElevated(op, asar, dataRoot, port)
	}
	if asar == "" {
		return errors.New("未找到 ZCode app.asar（用 --asar 显式指定）")
	}
	ar, err := Open(asar)
	if err != nil {
		return err
	}
	if ar.Writable() {
		return applyAndPrint(op, ar, dataRoot, port)
	}
	if runtime.GOOS == "darwin" {
		// macOS 不可写（2026-11-25 backlog）：无 UAC 提权链，启 PowerShell
		// 必 exec not found；终端有 TCC 授权能力（ssh 无），给手动命令提示。
		return darwinManualHint(op, asar)
	}
	return elevateAndPoll(op, asar, dataRoot, port)
}

// darwinManualHint macOS 不可写分支：不提权，返回带 App Management 授权
// 指引的错误（CLI 统一打印）。归因实测（2026-11-27 Mac ssh 写探针
// EPERM）：拦截者是 App Management TCC（Ventura+ 管控修改 /Applications
// 下 app 内容），非 quarantine——quarantine 只拦执行不拦写入，旧 xattr
// 指引归因错误。ssh 远程会话无法走 GUI 授权，必须在 Mac 本机终端执行
// （首次弹授权窗）；xattr -cr 仅作补丁后启动报「已损坏」的应急手段。
func darwinManualHint(op, asar string) error {
	return fmt.Errorf("app.asar 不可写（macOS）：实拦者是 App Management TCC，须在 Mac 本机终端执行"+
		"本命令（首次会弹「App 管理」授权窗，点允许；或系统设置→隐私与安全性→App 管理→勾选终端）。"+
		"ssh 远程会话无法授权，不可行。若补丁后 ZCode 启动报「已损坏」，"+
		"应急：xattr -cr %q 后重开。重跑：zb statusbar %s", asar, op)
}

// applyAndPrint 可写路径：就地补丁并打印结果 JSON。
func applyAndPrint(op string, ar *Archive, dataRoot string, port int) error {
	var out any
	if op == "install" {
		res, err := Install(ar, dataRoot, port)
		if err != nil {
			return err
		}
		out = res
	} else {
		res, err := Remove(ar, dataRoot)
		if err != nil {
			return err
		}
		out = res
	}
	b, err := json.MarshalIndent(map[string]any{"op": op, "result": out}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// elevateAndPoll 不可写路径（本机 Program Files 实测 Errno 13）：删旧结果
// 文件→非阻塞 spawn 提权 PowerShell（Start-Process -Verb RunAs 重执行自身
// 带 --elevated；.Start 而非 .Run——UAC 弹窗生命周期不归本进程，等待由
// 结果文件轮询承担）→轮询 30s×1s。
func elevateAndPoll(op, asar, dataRoot string, port int) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("解析自身可执行路径: %w", err)
	}
	resultFile := filepath.Join(dataRoot, "statusbar", "elevated-result.json")
	if err := os.MkdirAll(filepath.Dir(resultFile), 0o755); err != nil {
		return fmt.Errorf("建数据根 statusbar 目录: %w", err)
	}
	if err := os.Remove(resultFile); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理旧结果文件: %w", err)
	}
	cmdStr := elevateCmdLine(exe, op, asar, dataRoot, port)
	cmd := exec.Command("powershell", "-NoProfile", "-Command", cmdStr)
	if err := cmd.Start(); err != nil { // 非阻塞：禁 .Run 阻塞等 UAC
		return fmt.Errorf("启动提权 PowerShell: %w", err)
	}
	fmt.Fprintln(os.Stderr, "UAC 弹窗待确认——请在弹窗中允许管理员权限（30s 内完成）…")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(time.Second)
		b, err := os.ReadFile(resultFile)
		if err != nil {
			continue
		}
		fmt.Println(string(b))
		var env struct {
			Error string `json:"error"`
		}
		if jerr := json.Unmarshal(b, &env); jerr == nil && env.Error != "" {
			return errors.New(env.Error)
		}
		return nil
	}
	fmt.Println("UAC 未确认或失败——稍后用 statusbar check 复核")
	return nil
}

// elevateCmdLine 构造提权 PowerShell 命令行。ArgumentList 必须传单个
// 命令行字符串（PS5.1 数组元素含空格不自动加引号——C:\Program Files 会被
// 拆断，2026-11-25 实测根因）；单字符串由 Start-Process 原样透传，每个
// 值用内嵌双引号保护空格，子进程 CommandLineToArgvW 正确还原。
func elevateCmdLine(exe, op, asar, dataRoot string, port int) string {
	argStr := fmt.Sprintf(`"statusbar" "%s" "--elevated" "--asar" "%s" "--dataroot" "%s" "--port" "%d"`,
		op, asar, dataRoot, port)
	return fmt.Sprintf("Start-Process -Verb RunAs -FilePath '%s' -ArgumentList '%s'", exe, argStr)
}

// runElevated 提权子进程形态：已具管理员权限，直接补丁并把结果 envelope
// 写 <数据根>/statusbar/elevated-result.json（父进程轮询消费），业务错误
// 随 envelope 交接后仍返回（exit 1 供弹窗控制台可见）。
func runElevated(op, asar, dataRoot string, port int) error {
	resultFile := filepath.Join(dataRoot, "statusbar", "elevated-result.json")
	env := map[string]any{"op": op, "result": nil, "error": ""}
	if ar, err := Open(asar); err != nil {
		env["error"] = err.Error()
	} else if op == "install" {
		res, ierr := Install(ar, dataRoot, port)
		env["result"] = res
		if ierr != nil {
			env["error"] = ierr.Error()
		}
	} else {
		res, ierr := Remove(ar, dataRoot)
		env["result"] = res
		if ierr != nil {
			env["error"] = ierr.Error()
		}
	}
	if err := os.MkdirAll(filepath.Dir(resultFile), 0o755); err != nil {
		return fmt.Errorf("建数据根 statusbar 目录: %w", err)
	}
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(resultFile, b, 0o644); err != nil {
		return fmt.Errorf("写提权结果文件: %w", err)
	}
	if msg, _ := env["error"].(string); msg != "" {
		return errors.New(msg)
	}
	return nil
}
