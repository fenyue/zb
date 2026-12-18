package opensync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultGitTimeout 为全部 git 调用的统一默认超时（独立命令不得无限挂起）。
const DefaultGitTimeout = 60 * time.Second

// Git 是 git 调用封装：固定工作目录、统一超时、错误信息经 RedactSecrets
// 脱敏。push 任务可复用（设 Timeout 或构造新实例）。
type Git struct {
	Dir     string
	Timeout time.Duration
}

// NewGit 构造使用默认超时的 git 调用器。
func NewGit(dir string) *Git {
	return &Git{Dir: dir, Timeout: DefaultGitTimeout}
}

// effectiveTimeout 返回本次调用实际超时（未设或非正数回落默认值）。
func (g *Git) effectiveTimeout() time.Duration {
	if g.Timeout > 0 {
		return g.Timeout
	}
	return DefaultGitTimeout
}

// GitOptions git 调用的额外选项：Config 每项为 -c 的配置值（key=value），
// 按顺序插在子命令前；Env 为追加到子进程环境的 KEY=VALUE（覆盖继承同名
// 键）；UnsetEnv 为从继承环境删除的键（不区分大小写）。
type GitOptions struct {
	Config   []string
	Env      []string
	UnsetEnv []string
}

// readOnlyGitOpts 只读 git 调用的选项：GIT_OPTIONAL_LOCKS=0 让 git 不顺手
// 刷新索引文件（如 status/diff 的可选锁）。
func readOnlyGitOpts() GitOptions {
	return GitOptions{Env: []string{"GIT_OPTIONAL_LOCKS=0"}}
}

// withReadOnly 在当前选项上追加 GIT_OPTIONAL_LOCKS=0（保留原有 Env/UnsetEnv）。
func (o GitOptions) withReadOnly() GitOptions {
	o.Env = append(append([]string(nil), o.Env...), "GIT_OPTIONAL_LOCKS=0")
	return o
}

// Run 在 g.Dir 下执行 git args，返回 stdout（stderr 只在失败时并入脱敏后的
// 错误信息）；底层全部调用受统一超时约束（超时整树击杀子进程树）。
// GIT_TERMINAL_PROMPT=0 防止任何 git 调用在无终端时等待交互输入。
func (g *Git) Run(ctx context.Context, args ...string) (string, error) {
	return g.RunOpts(ctx, GitOptions{}, args...)
}

// RunOpts 同 Run，但可带额外 -c 参数与环境变量增删。
func (g *Git) RunOpts(ctx context.Context, opts GitOptions, args ...string) (string, error) {
	return g.run(ctx, opts, g.effectiveTimeout(), args...)
}

// run 执行 git 并完成错误脱敏；超时与取消走整树击杀（RunCmd）。取数命令
// 输出超过上限被截断时按错误返回（调用方据此退出码 1，不静默使用残缺
// 数据）；输出不被使用的写操作（add、commit、push、reset）不受此限。
func (g *Git) run(ctx context.Context, opts GitOptions, timeout time.Duration, args ...string) (string, error) {
	res := g.raw(ctx, opts, timeout, args...)
	return gitResult(args, res)
}

// discardedOutputGitSubcommands 输出不被调用方使用的写操作子命令：它们
// 成功时 stdout 被丢弃，截断不构成数据损失。
var discardedOutputGitSubcommands = map[string]bool{
	"add":    true,
	"commit": true,
	"push":   true,
	"reset":  true,
}

// gitSubcommand 从 git 参数里取子命令名（跳过 -c key=value 等带值全局选项）。
func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" {
			i++ // 下一个参数是 key=value
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return ""
}

// gitResult 把原始执行结果转成 (stdout, error)：失败优先报错；成功时取数
// 命令输出被截断按错误返回，写操作（add/commit/push/reset）忽略截断。
func gitResult(args []string, res CmdResult) (string, error) {
	if err := gitCmdError(args, res); err != nil {
		return "", err
	}
	if res.OutputTruncated && !discardedOutputGitSubcommands[gitSubcommand(args)] {
		return "", fmt.Errorf("git %s 输出超过上限（%d 字节）已截断: 拒绝静默使用不完整输出",
			RedactSecrets(strings.Join(args, " ")), cmdOutputLimit)
	}
	return res.Stdout, nil
}

// raw 构造并执行 git 子进程，返回原始执行结果（同包 push 需要检查退出码
// 而不把非零当错误的场景直接用它）。
func (g *Git) raw(ctx context.Context, opts GitOptions, timeout time.Duration, args ...string) CmdResult {
	cmd := exec.Command("git", buildGitArgs(opts, args)...)
	cmd.Dir = g.Dir
	cmd.Env = buildGitEnv(opts)
	return RunCmd(ctx, cmd, timeout)
}

// buildGitArgs 把 -c 配置值插在子命令参数前。
func buildGitArgs(opts GitOptions, args []string) []string {
	if len(opts.Config) == 0 {
		return args
	}
	full := make([]string, 0, 2*len(opts.Config)+len(args))
	for _, c := range opts.Config {
		full = append(full, "-c", c)
	}
	full = append(full, args...)
	return full
}

// buildGitEnv 构造子进程环境：先删掉 UnsetEnv 指定键与将被覆盖的键（含
// 继承来的 GIT_TERMINAL_PROMPT），再恒置 GIT_TERMINAL_PROMPT=0，最后追加
// opts.Env（顺序保证最后值生效）。
func buildGitEnv(opts GitOptions) []string {
	remove := make(map[string]bool, len(opts.UnsetEnv)+1+len(opts.Env))
	remove["GIT_TERMINAL_PROMPT"] = true
	for _, k := range opts.UnsetEnv {
		remove[strings.ToUpper(k)] = true
	}
	for _, kv := range opts.Env {
		if k, _, ok := strings.Cut(kv, "="); ok {
			remove[strings.ToUpper(k)] = true
		}
	}
	env := make([]string, 0, len(os.Environ())+len(opts.Env)+1)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if remove[strings.ToUpper(k)] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	env = append(env, opts.Env...)
	return env
}

// gitCmdError 把 CmdResult 转成脱敏后的 git 错误（成功返回 nil）。
func gitCmdError(args []string, res CmdResult) error {
	if res.Started && !res.TimedOut && !res.Canceled && res.ExitCode == 0 && res.StartErr == nil {
		return nil
	}
	cmdLine := RedactSecrets(strings.Join(args, " "))
	detail := RedactSecrets(strings.TrimSpace(res.Stderr))
	if !res.Started && res.StartErr != nil {
		return fmt.Errorf("git %s 启动失败: %s", cmdLine, RedactSecrets(res.StartErr.Error()))
	}
	if res.TimedOut || res.Canceled {
		if detail != "" {
			return fmt.Errorf("git %s 超时或取消: %s", cmdLine, detail)
		}
		if res.StartErr != nil {
			return fmt.Errorf("git %s 超时或取消: %s", cmdLine, RedactSecrets(res.StartErr.Error()))
		}
		return fmt.Errorf("git %s 超时或取消", cmdLine)
	}
	if res.StartErr != nil {
		return fmt.Errorf("git %s 失败: %s", cmdLine, RedactSecrets(res.StartErr.Error()))
	}
	if detail != "" {
		return fmt.Errorf("git %s 失败: 退出码 %d: %s", cmdLine, res.ExitCode, detail)
	}
	return fmt.Errorf("git %s 失败: 退出码 %d", cmdLine, res.ExitCode)
}

// IndexEntry 是 git ls-files -s 的一条索引条目（Mode 保留 git 原始 mode：
// 100644/100755 常规文件、120000 符号链接、160000 子模块）。
type IndexEntry struct {
	Mode  string
	Blob  string
	Stage string
	Path  string
}

// LsFilesIndex 用 git ls-files -s -z 列出仓库索引中的全部条目与 mode（含
// 已跟踪文件、已暂存新文件与子模块），按路径与 stage 排序。
func (g *Git) LsFilesIndex(ctx context.Context) ([]IndexEntry, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "-c", "core.quotepath=false", "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return []IndexEntry{}, nil
	}
	entries := make([]IndexEntry, 0)
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			return nil, fmt.Errorf("解析 git ls-files -s 输出失败（缺少制表符）: %q", rec)
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			return nil, fmt.Errorf("解析 git ls-files -s 输出失败（元数据字段数 %d）: %q", len(fields), rec)
		}
		entries = append(entries, IndexEntry{
			Mode:  fields[0],
			Blob:  fields[1],
			Stage: fields[2],
			Path:  filepath.ToSlash(p),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Path != entries[j].Path {
			return entries[i].Path < entries[j].Path
		}
		return entries[i].Stage < entries[j].Stage
	})
	return entries, nil
}

// CatFileBlob 读取对象库中指定 blob 的完整内容（经统一输出上限检查：
// 超过上限返回错误而不是静默使用截断后的脏数据）。
func (g *Git) CatFileBlob(ctx context.Context, id string) ([]byte, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("blob id 为空")
	}
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "cat-file", "blob", id)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// TopLevel 返回当前工作目录所在 git 仓库的顶层目录（绝对/平台路径）。
func (g *Git) TopLevel(ctx context.Context) (string, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	top := strings.TrimSpace(out)
	if top == "" {
		return "", errors.New("git rev-parse --show-toplevel 输出为空")
	}
	return top, nil
}
