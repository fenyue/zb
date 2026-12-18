package main

// opensync_fake_test.go：opensync push CLI 测试的假 ssh 与假 git 凭据助手
// 角色实现。由 TestMain 按环境变量分派；测试程序自身复制一份到临时 bin
// 目录，作为 credentials.ssh_program 与 credential.helper 的可执行文件。
// 哨兵串经环境变量传入（测试内运行时拼接，源码不落密钥字面量）。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	fakeSSHEnv            = "ZB_TEST_FAKE_SSH"
	fakeSSHArgsEnv        = "ZB_TEST_FAKE_SSH_ARGS"
	fakeSSHPIDEnv         = "ZB_TEST_FAKE_SSH_PID"
	fakeSSHExtraStderrEnv = "ZB_TEST_FAKE_SSH_STDERR"
	fakeSSHHangDuration   = 30 * time.Second
	fakeCredEnv           = "ZB_TEST_FAKE_CRED"
	fakeCredLogEnv        = "ZB_TEST_FAKE_CRED_LOG"
	// 假 git（核验注入）：测试二进制副本改名 git(.exe) 放在 PATH 最前，
	// 只会拦截 ls-remote，其余子命令透传给 ZB_TEST_REAL_GIT 指定的真 git。
	fakeGitEnv       = "ZB_TEST_FAKE_GIT"
	realGitEnv       = "ZB_TEST_REAL_GIT"
	fakeGitRecordEnv = "ZB_TEST_FAKE_GIT_RECORD"
)

// isFakeCredOperation 判断这次调用是不是 git 对凭据助手的协议调用（操作名
// 是 git 自己传的最后一个参数 get/store/erase）。
func isFakeCredOperation(args []string) bool {
	for _, a := range args[1:] {
		switch a {
		case "get", "store", "erase":
			return true
		}
	}
	return false
}

// runFakeSSH 假 ssh：把收到的参数（含 argv[0]）逐行写进
// ZB_TEST_FAKE_SSH_ARGS，PID 写进 ZB_TEST_FAKE_SSH_PID；fail 模式打
// Permission denied 后以 255 退出，hang 模式睡 30 秒再退出。
func runFakeSSH(args []string) int {
	if p := os.Getenv(fakeSSHArgsEnv); p != "" {
		var b strings.Builder
		for _, a := range args {
			b.WriteString(a)
			b.WriteString("\n")
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "fake ssh 写参数记录失败: %v\n", err)
			return 2
		}
	}
	if p := os.Getenv(fakeSSHPIDEnv); p != "" {
		if err := os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "fake ssh 写 PID 失败: %v\n", err)
			return 2
		}
	}
	extra := os.Getenv(fakeSSHExtraStderrEnv)
	switch os.Getenv(fakeSSHEnv) {
	case "fail":
		fmt.Fprintln(os.Stderr, "Permission denied")
		if extra != "" {
			fmt.Fprintln(os.Stderr, extra)
		}
		return 255
	case "hang":
		if extra != "" {
			fmt.Fprintln(os.Stderr, extra)
		}
		time.Sleep(fakeSSHHangDuration)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知 fake ssh 模式: %q\n", os.Getenv(fakeSSHEnv))
		return 2
	}
}

// runFakeCred 假 git 凭据助手：把每次调用（含 get）追加记到
// ZB_TEST_FAKE_CRED_LOG；操作是 get 时读完 stdin，向 stderr 打一行含哨兵
// 串的话（哨兵串=ZB_TEST_FAKE_CRED 的值），向 stdout 输出 username=u 与
// password=<哨兵串> 两行并退出 0；其他操作直接退出 0。
func runFakeCred(args []string) int {
	if p := os.Getenv(fakeCredLogEnv); p != "" {
		if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "fake cred 打开调用日志失败: %v\n", err)
		} else {
			if _, err := fmt.Fprintln(f, strings.Join(args[1:], " ")); err != nil {
				fmt.Fprintf(os.Stderr, "fake cred 写调用日志失败: %v\n", err)
			}
			if err := f.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "fake cred 关闭调用日志失败: %v\n", err)
			}
		}
	}
	isGet := false
	for _, a := range args[1:] {
		if a == "get" {
			isGet = true
			break
		}
	}
	if !isGet {
		return 0
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		fmt.Fprintf(os.Stderr, "fake cred 读 stdin 失败: %v\n", err)
		return 1
	}
	sentinel := os.Getenv(fakeCredEnv)
	fmt.Fprintln(os.Stderr, "fake credential helper invoked: "+sentinel)
	fmt.Fprintln(os.Stdout, "username=u")
	fmt.Fprintln(os.Stdout, "password="+sentinel)
	return 0
}

// fakeGitSubcommand 从假 git 收到的参数里取子命令名（跳过 -c key=value、
// -C dir 等带值全局选项）。
func fakeGitSubcommand(args []string) string {
	takesValue := map[string]bool{
		"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
		"--namespace": true, "--config-env": true, "--super-prefix": true,
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(a, "-") {
			if takesValue[a] {
				i++
			}
			continue
		}
		return a
	}
	return ""
}

// recordFakeGitVerifyCall 把核验（ls-remote）调用的参数与相关环境写到
// ZB_TEST_FAKE_GIT_RECORD（JSON），供测试断言命令行不含推送地址、注入的
// 一次性远端地址与复制配置在环境里生效。只记录 GIT_CONFIG_* 等测试关注的键。
func recordFakeGitVerifyCall(args []string) int {
	p := os.Getenv(fakeGitRecordEnv)
	if p == "" {
		return 0
	}
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "GIT_CONFIG_") || k == "GIT_OPTIONAL_LOCKS" ||
			k == "GIT_SSH_COMMAND" || k == "GIT_SSH" || k == "GIT_TERMINAL_PROMPT" {
			env[k] = v
		}
	}
	rec := struct {
		Args []string          `json:"args"`
		Env  map[string]string `json:"env"`
	}{Args: args, Env: env}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake git 序列化核验记录失败: %v\n", err)
		return 2
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "fake git 写核验记录失败: %v\n", err)
		return 2
	}
	return 0
}

// runFakeGit 假 git（核验注入）：按可执行文件名 git(.exe) 分派，由
// ZB_TEST_FAKE_GIT 控制 ls-remote/push 的行为（返回不同提交号 / 命令失败 /
// 模拟 push 成功但核验失败），其余子命令原样透传给 ZB_TEST_REAL_GIT。
// 透传时清掉假 git 标记并从子进程 PATH 去掉假 git 目录，防止递归回到假 git；
// 如果仍被重入（标记缺失），直接失败退出而不是回到测试主流程。
func runFakeGit(args []string) int {
	mode := os.Getenv(fakeGitEnv)
	if mode == "" {
		fmt.Fprintln(os.Stderr, "假 git 重入：ZB_TEST_FAKE_GIT 未设置（透传给真 git 时假 git 目录未被从 PATH 去掉）")
		return 2
	}
	sub := fakeGitSubcommand(args)
	if sub == "ls-remote" {
		if rc := recordFakeGitVerifyCall(args); rc != 0 {
			return rc
		}
		ref := "refs/heads/main"
		for _, a := range args[1:] {
			if strings.HasPrefix(a, "refs/heads/") {
				ref = a
			}
		}
		switch mode {
		case "ls-remote-mismatch":
			fmt.Fprintf(os.Stdout, "%s\t%s\n", strings.Repeat("0", 40), ref)
			return 0
		case "ls-remote-fail":
			fmt.Fprintln(os.Stderr, "fatal: simulated ls-remote failure")
			return 128
		case "push-ok":
			// 模拟推送成功后的核验失败：核验应通过 GIT_CONFIG_VALUE_0 注入
			// 推送地址；把含凭据的 URL 写进 stderr（还原 git 连接失败报错），
			// 由调用方错误脱敏挡住口令明文。
			v := os.Getenv("GIT_CONFIG_VALUE_0")
			if v == "" {
				fmt.Fprintln(os.Stderr, "fake git: push-ok 模式期待 GIT_CONFIG_VALUE_0 注入推送地址")
				return 2
			}
			fmt.Fprintf(os.Stderr, "fatal: unable to access '%s': simulated verify failure\n", v)
			return 128
		}
	}
	if sub == "push" {
		switch mode {
		case "push-ok":
			return 0
		case "push-record-fail":
			// 记录 push 参数后模拟失败：供测试断言 --no-verify 等推送参数。
			if rc := recordFakeGitVerifyCall(args); rc != 0 {
				return rc
			}
			fmt.Fprintln(os.Stderr, "fatal: simulated push failure")
			return 1
		case "push-hang":
			// 记录参数后挂住直到调用方超时杀树：模拟推送超时。
			if rc := recordFakeGitVerifyCall(args); rc != 0 {
				return rc
			}
			time.Sleep(fakeSSHHangDuration)
			return 0
		}
	}
	realGit := os.Getenv(realGitEnv)
	if realGit == "" {
		fmt.Fprintln(os.Stderr, "ZB_TEST_REAL_GIT 未设置")
		return 2
	}
	cmd := exec.Command(realGit, args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	fakeDir := ""
	if exe, err := os.Executable(); err == nil {
		fakeDir = filepath.Dir(exe)
	} else if abs, aerr := filepath.Abs(args[0]); aerr == nil {
		fakeDir = filepath.Dir(abs)
	}
	cmd.Env = fakeGitPassthroughEnv(os.Environ(), fakeDir, fakeGitEnv)
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "fake git 启动真 git 失败: %v\n", err)
		return 127
	}
	return 0
}

// sameFSPath 双平台路径比较：Windows 大小写不敏感，其余按原样。
func sameFSPath(a, b string) bool {
	ca := strings.TrimRight(filepath.Clean(a), `/\`)
	cb := strings.TrimRight(filepath.Clean(b), `/\`)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// stripPathDir 从 PATH 值中去掉 dir 这一项。
func stripPathDir(pathVal, dir string) string {
	if dir == "" {
		return pathVal
	}
	kept := make([]string, 0, len(filepath.SplitList(pathVal)))
	for _, p := range filepath.SplitList(pathVal) {
		if p == "" {
			continue
		}
		if sameFSPath(p, dir) {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

// fakeGitPassthroughEnv 构造真 git 的环境：删掉 drop 指定键（不区分大小写），
// 并把 PATH 里的假 git 目录去掉（防止真 git 的子进程再次解析到假 git）。
func fakeGitPassthroughEnv(env []string, fakeDir string, drop ...string) []string {
	remove := make(map[string]bool, len(drop))
	for _, k := range drop {
		remove[strings.ToUpper(k)] = true
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if remove[strings.ToUpper(k)] {
			continue
		}
		if strings.EqualFold(k, "PATH") {
			v = stripPathDir(v, fakeDir)
		}
		out = append(out, k+"="+v)
	}
	return out
}
