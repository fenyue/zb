package opensync

// push.go：zb opensync push 的实现。流程：前置检查 → check → 测试 →
// （可选）提交 → 换路推送 → 核验远端提交号。任何一步不过即停并给出
// 停止步骤；所有对外文本（错误、原因、测试输出）过 RedactSecrets，私钥
// 只以路径形式出现，不把 git 原始输出写入任何文件。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// StateFileName 上次成功推送路线状态文件（位于生效配置文件同目录）。
const StateFileName = "opensync.state.json"

// 推送策略名（与配置 strategies 取值一致）。
const (
	StrategyDirect = "direct"
	StrategyProxy  = "proxy"
	StrategySSH    = "ssh"
)

// 路线状态（PushReport.Strategies[].Status）。
const (
	StrategyStatusOK      = "ok"
	StrategyStatusFailed  = "failed"
	StrategyStatusSkipped = "skipped"
	StrategyStatusNotRun  = "not_run"
)

// 停止步骤名（PushReport.StepStopped；成功时为空字符串）。
const (
	StepUsage    = "usage"
	StepConfig   = "config"
	StepPrecheck = "precheck"
	StepCheck    = "check"
	StepTests    = "tests"
	StepCommit   = "commit"
	StepPush     = "push"
	StepVerify   = "verify"
)

// State 是 opensync.state.json 的内容：上次成功推送所用路线与时间，以及最近
// 一次成功同步（zb opensync sync）记录的内部仓终点提交。
type State struct {
	LastOKStrategy string `json:"last_ok_strategy"`
	LastSyncFrom   string `json:"last_sync_from,omitempty"`
	At             string `json:"at"`
}

// StrategyReport 单条策略的执行/跳过情况（Reason 已脱敏）。NoVerify 表示该
// 路线的 git push 是否带 --no-verify：首条实跑路线按配置 push_no_verify，
// 后续实跑路线恒为 true（钩子只在首条实跑路线跑；被跳过的前导路线不占
// 首跑名额）；被跳过的路线从未推送，恒 false。
type StrategyReport struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
	NoVerify bool   `json:"no_verify,omitempty"`
}

// TestsReport 测试命令结果（Skipped 表示未运行：未配置、--skip-tests 或提前停止）。
type TestsReport struct {
	Command  string `json:"command"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Skipped  bool   `json:"skipped"`
}

// PushReport 是 push --json 的输出结构（字段名供脚本消费）。成功时
// OK=true 且 StepStopped 为空串；失败时 StepStopped 指明停在哪一步。
type PushReport struct {
	OK             bool             `json:"ok"`
	StepStopped    string           `json:"step_stopped"`
	LocalHead      string           `json:"local_head"`
	RemoteHead     string           `json:"remote_head"`
	Strategies     []StrategyReport `json:"strategies"`
	UntrackedFiles []string         `json:"untracked_files"`
	Tests          TestsReport      `json:"tests"`
	Check          *CheckReport     `json:"check,omitempty"`
	Error          string           `json:"error,omitempty"`

	// --dry-run 计划信息（只有路径与地址，不含私钥内容/凭据）。
	DryRun     bool   `json:"dry_run,omitempty"`
	OpenRepo   string `json:"open_repo,omitempty"`
	OpenRemote string `json:"open_remote,omitempty"`
	OpenBranch string `json:"open_branch,omitempty"`
	TestCmd    string `json:"test_cmd,omitempty"`
	SSHKeyPath string `json:"ssh_key_path,omitempty"`
	Proxy      string `json:"proxy,omitempty"`
}

// PushOptions push 行为开关（与 CLI 参数一一对应）。
type PushOptions struct {
	Commit    bool
	Message   string
	SkipTests bool
	DryRun    bool
}

// PushHooks CLI 输出钩子：Progress 收人类可读进度（--json 时由调用方打到
// stderr），TestOutput 收测试命令输出（恒 stderr）。
type PushHooks struct {
	Progress   func(format string, args ...any)
	TestOutput io.Writer
}

func (h PushHooks) progressf(format string, args ...any) {
	if h.Progress == nil {
		return
	}
	h.Progress(format, args...)
}

func newPushReport() *PushReport {
	return &PushReport{
		Strategies:     []StrategyReport{},
		UntrackedFiles: []string{},
	}
}

// strategyOrder 计算本次路线顺序：上次成功的路线排第一，其余按 strategies
// 原顺序。state 缺失、损坏或记录的路线不在配置里都被忽略（不影响推送）。
func strategyOrder(cfg *Config) []string {
	last := loadLastOKStrategy(cfg)
	order := make([]string, 0, len(cfg.Strategies))
	if last != "" {
		order = append(order, last)
	}
	for _, s := range cfg.Strategies {
		if s != last {
			order = append(order, s)
		}
	}
	return order
}

// statePath 生效配置文件同目录的 opensync.state.json。
func statePath(cfg *Config) string {
	return filepath.Join(cfg.ConfigDir, StateFileName)
}

// readStateFile 读取 state 文件；不存在、不可读或损坏返回 false（调用方按无
// 历史处理，不影响本次结果）。
func readStateFile(cfg *Config) (State, bool) {
	data, err := os.ReadFile(statePath(cfg))
	if err != nil {
		return State{}, false
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, false
	}
	return st, true
}

// writeStateFile 序列化并写回 state 文件（保留 Json 缩进与末尾换行）。
func writeStateFile(cfg *Config, st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(cfg), append(data, '\n'), 0o644)
}

// loadLastOKStrategy 读取上次成功路线；任何读取/解析失败都返回空串（忽略）。
func loadLastOKStrategy(cfg *Config) string {
	st, ok := readStateFile(cfg)
	if !ok {
		return "" // state 不存在或不可读：按无历史处理
	}
	for _, s := range cfg.Strategies {
		if s == st.LastOKStrategy {
			return s
		}
	}
	return ""
}

// writeState 记录成功路线并保留 state 中的其他字段（如 last_sync_from）；
// 写不了不影响本次结果（契约要求）。
func writeState(cfg *Config, strategy string) {
	st, _ := readStateFile(cfg)
	st.LastOKStrategy = strategy
	st.At = time.Now().UTC().Format(time.RFC3339)
	if err := writeStateFile(cfg, st); err != nil {
		return // state 写不了不影响本次推送结果
	}
}

// writeLastSyncFrom 记录最近一次成功同步的终点提交，保留既有 last_ok_strategy
// 与 At。
func writeLastSyncFrom(cfg *Config, commit string) error {
	st, _ := readStateFile(cfg)
	st.LastSyncFrom = commit
	return writeStateFile(cfg, st)
}

// routeSpec 单条推送路线所需的远端、-c 配置与环境变量。
type routeSpec struct {
	name     string
	remote   string
	config   []string
	env      []string
	unsetEnv []string
}

func (r routeSpec) gitOptions() GitOptions {
	return GitOptions{Config: r.config, Env: r.env, UnsetEnv: r.unsetEnv}
}

func (r routeSpec) pushArgs(branch string, noVerify bool) []string {
	args := []string{"push"}
	// --no-verify 跳过仓库的 pre-push 与 commit 钩子；由配置 push_no_verify
	// 打开，或重试路线（索引>0）恒打开（钩子只在首条路线跑，见 Push 路线循环）。
	if noVerify {
		args = append(args, "--no-verify")
	}
	// 引用规格只做快进：永不出现 --force 或带 + 的引用规格。
	return append(args, r.remote, "refs/heads/"+branch+":refs/heads/"+branch)
}

// verifySpec 核验参数：target 传给 ls-remote（真实远端名或一次性远端名）；
// overrideURL 非空时只对本次子进程用 GIT_CONFIG_* 定义一次性远端
// remote.<target>.url=<推送地址> 并复制 config（除 url/pushurl/fetch/mirror
// 外的远端配置），地址不进命令行参数。
type verifySpec struct {
	target      string
	overrideURL string
	config      []verifyConfigEntry
}

// verifyConfigEntry 一条从真实远端复制到一次性远端名下的配置（key 为
// remote.<真实名>. 之后的部分，如 proxy）。
type verifyConfigEntry struct {
	key   string
	value string
}

// verifyRemoteName 核验用的一次性远端名：只在本次子进程的 GIT_CONFIG_* 里
// 定义 url 与复制的远端配置。为什么不用远端原名：Git 的 remote.<名>.url 是
// 多值配置，仓库本地的抓取地址排在环境注入值之前，ls-remote <原名> 会取第一条而忽略覆盖；一次性
// 远端名没有本地配置，能真正按推送地址核验。仓库本地若已存在同名配置，前置
// 检查阶段直接拒绝（见 verifyRemoteNameOccupied）。
const verifyRemoteName = "zb-opensync-verify"

func (r routeSpec) verifyArgs(spec verifySpec, branch string) []string {
	return []string{"ls-remote", spec.target, "refs/heads/" + branch}
}

func (r routeSpec) verifyOpts(spec verifySpec) GitOptions {
	opts := r.gitOptions().withReadOnly()
	if spec.overrideURL == "" {
		return opts
	}
	opts.Env = append(opts.Env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", 1+len(spec.config)))
	opts.Env = append(opts.Env,
		"GIT_CONFIG_KEY_0=remote."+spec.target+".url",
		"GIT_CONFIG_VALUE_0="+spec.overrideURL,
	)
	for i, c := range spec.config {
		idx := i + 1
		opts.Env = append(opts.Env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=remote.%s.%s", idx, spec.target, c.key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", idx, c.value),
		)
	}
	return opts
}

// verifyTarget 解析核验用的推送地址与远端配置：
//   - ssh 路线把 ssh_push_url 当真实远端名与推送地址，恒用一次性远端名；
//   - 其余路线读 git remote get-url --push --all（推送地址，不读抓取地址），
//     多于一个时拒绝（核验只认一个）；推送地址与抓取地址不同时改传一次性
//     远端名并用 GIT_CONFIG_* 注入其 url 为推送地址；
//   - 使用一次性远端名时把真实远端名下按远端生效的其余配置（url、pushurl、
//     fetch、mirror 除外）一并复制过去；两者相同时直接用真实远端名（命令行
//     参数里只有远程名，不含地址）。
func (r routeSpec) verifyTarget(ctx context.Context, g *Git) (verifySpec, error) {
	if r.name == StrategySSH {
		cfgEntries, err := remoteVerifyConfig(ctx, g, r.remote)
		if err != nil {
			return verifySpec{}, err
		}
		return verifySpec{
			target:      verifyRemoteName,
			overrideURL: r.remote,
			config:      cfgEntries,
		}, nil
	}
	urls, err := remotePushURLs(ctx, g, r.remote)
	if err != nil {
		return verifySpec{}, err
	}
	if len(urls) > 1 {
		return verifySpec{}, fmt.Errorf("远端 %s 配置了多个推送地址，核验只认一个", r.remote)
	}
	pushURL := urls[0]
	fetchOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "remote", "get-url", r.remote)
	if err != nil {
		return verifySpec{}, err
	}
	fetchURL := strings.TrimSpace(fetchOut)
	if fetchURL == pushURL {
		return verifySpec{target: r.remote}, nil
	}
	cfgEntries, err := remoteVerifyConfig(ctx, g, r.remote)
	if err != nil {
		return verifySpec{}, err
	}
	return verifySpec{
		target:      verifyRemoteName,
		overrideURL: pushURL,
		config:      cfgEntries,
	}, nil
}

// verifyRemoteNameOccupied 报告仓库本地配置是否已存在一次性远端名下的配置
// （remote.<verifyRemoteName>.*）。Git 的 remote.<名>.* 是多值合并：本地同名
// 配置会排在 GIT_CONFIG_* 注入值之前，无法安全覆盖，因此前置阶段拒绝。
func verifyRemoteNameOccupied(ctx context.Context, g *Git) (bool, error) {
	entries, err := gitConfigEntries(ctx, g, "--local")
	if err != nil {
		return false, err
	}
	prefix := "remote." + verifyRemoteName + "."
	for _, e := range entries {
		if strings.HasPrefix(e.key, prefix) {
			return true, nil
		}
	}
	return false, nil
}

// gitConfigEntry 一条 git config 输出（key 为完整 section[.subsection].variable）。
type gitConfigEntry struct {
	key   string
	value string
}

// gitConfigEntries 读取 `git config --null --list`（scopeArgs 可传 --local
// 等范围参数）。输出每条为 `key\nvalue\0`：用 NUL 分隔避免值内含空格/换行时
// 误切，仅按第一个换行拆分 key 与 value。
func gitConfigEntries(ctx context.Context, g *Git, scopeArgs ...string) ([]gitConfigEntry, error) {
	args := make([]string, 0, len(scopeArgs)+3)
	args = append(args, "config")
	args = append(args, scopeArgs...)
	args = append(args, "--null", "--list")
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), args...)
	if err != nil {
		return nil, err
	}
	entries := make([]gitConfigEntry, 0)
	for _, rec := range strings.Split(out, "\x00") {
		if rec == "" {
			continue
		}
		key, value, _ := strings.Cut(rec, "\n")
		entries = append(entries, gitConfigEntry{key: key, value: value})
	}
	return entries, nil
}

// remoteVerifyConfigExcluded 复制远端配置时不带的键：地址由推送地址注入，
// 抓取与镜像语义不适用于一次性远端名。
var remoteVerifyConfigExcluded = map[string]bool{
	"url": true, "pushurl": true, "fetch": true, "mirror": true,
}

// remoteVerifyConfig 收集真实远端名下按远端生效的其余配置（如 proxy、
// proxyAuthMethod、uploadpack），键只保留 remote.<真实名>. 之后的后缀，供
// GIT_CONFIG_KEY_i/VALUE_i 复制到一次性远端名下。
func remoteVerifyConfig(ctx context.Context, g *Git, remoteName string) ([]verifyConfigEntry, error) {
	entries, err := gitConfigEntries(ctx, g)
	if err != nil {
		return nil, err
	}
	prefix := "remote." + remoteName + "."
	out := make([]verifyConfigEntry, 0)
	for _, e := range entries {
		if !strings.HasPrefix(e.key, prefix) {
			continue
		}
		suffix := e.key[len(prefix):]
		if remoteVerifyConfigExcluded[strings.ToLower(suffix)] {
			continue
		}
		out = append(out, verifyConfigEntry{key: suffix, value: e.value})
	}
	return out, nil
}

// remotePushURLs 读取远端配置的全部推送地址（git remote get-url --push --all）。
func remotePushURLs(ctx context.Context, g *Git, remote string) ([]string, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "remote", "get-url", "--push", "--all", remote)
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, line := range strings.Split(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			urls = append(urls, s)
		}
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("远端 %s 的推送地址为空", remote)
	}
	return urls, nil
}

// remoteIsMirror 查询 remote.<name>.mirror 是否为 true（未配置按 false）。
func remoteIsMirror(ctx context.Context, g *Git, name string) (bool, error) {
	args := []string{"config", "--bool", "--get", "remote." + name + ".mirror"}
	res := g.raw(ctx, readOnlyGitOpts(), g.effectiveTimeout(), args...)
	switch {
	case res.Started && !res.TimedOut && !res.Canceled && res.StartErr == nil && res.ExitCode == 0:
		return strings.EqualFold(strings.TrimSpace(res.Stdout), "true"), nil
	case res.Started && !res.TimedOut && !res.Canceled && res.StartErr == nil && res.ExitCode == 1:
		return false, nil
	default:
		cause := gitCmdError(args, res)
		if cause == nil {
			cause = errors.New("无法检查远端镜像配置")
		}
		return false, cause
	}
}

// strategyIncluded 报告 strategies 是否包含指定路线。
func strategyIncluded(strategies []string, name string) bool {
	for _, s := range strategies {
		if s == name {
			return true
		}
	}
	return false
}

// listUntracked 列出未跟踪文件（斜杠相对路径、已脱敏、已排序）。
func listUntracked(ctx context.Context, g *Git) ([]string, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	files := []string{}
	for _, p := range strings.Split(out, "\x00") {
		if p == "" {
			continue
		}
		files = append(files, RedactSecrets(filepath.ToSlash(p)))
	}
	sort.Strings(files)
	return files, nil
}

// sshCommandLine 构造 GIT_SSH_COMMAND：程序与私钥路径先转正斜杠再加双引号
// （字符串会被 sh 解析，反斜杠会被吃掉）。
func sshCommandLine(program, key string) string {
	return `"` + filepath.ToSlash(program) + `" -i "` + filepath.ToSlash(key) +
		`" -o BatchMode=yes -o StrictHostKeyChecking=accept-new`
}

// buildRoute 按配置构造路线；不可用时返回非空原因（由调用方记录为跳过）。
func buildRoute(cfg *Config, name string) (routeSpec, string) {
	switch name {
	case StrategyDirect:
		return routeSpec{name: name, remote: cfg.OpenRemote}, ""
	case StrategyProxy:
		if strings.TrimSpace(cfg.Proxy) == "" {
			return routeSpec{}, "未配置 proxy"
		}
		return routeSpec{
			name:   name,
			remote: cfg.OpenRemote,
			config: []string{"http.proxy=" + cfg.Proxy},
		}, ""
	case StrategySSH:
		if strings.TrimSpace(cfg.SSHPushURL) == "" {
			return routeSpec{}, "未配置 ssh_push_url"
		}
		key := strings.TrimSpace(cfg.Credentials.SSHKey)
		if key == "" {
			return routeSpec{}, "未配置 credentials.ssh_key"
		}
		keyAbs, err := filepath.Abs(key)
		if err != nil {
			return routeSpec{}, "私钥路径解析失败: " + key
		}
		info, err := os.Stat(keyAbs)
		if err != nil {
			return routeSpec{}, "私钥文件不存在: " + filepath.ToSlash(keyAbs)
		}
		if info.IsDir() {
			return routeSpec{}, "私钥路径是目录: " + filepath.ToSlash(keyAbs)
		}
		program := strings.TrimSpace(cfg.Credentials.SSHProgram)
		if program == "" {
			program = defaultSSHProgram
		}
		return routeSpec{
			name:     name,
			remote:   cfg.SSHPushURL,
			env:      []string{"GIT_SSH_COMMAND=" + sshCommandLine(program, keyAbs)},
			unsetEnv: []string{"GIT_SSH_COMMAND", "GIT_SSH"},
		}, ""
	default:
		return routeSpec{}, fmt.Sprintf("未知策略 %q", name)
	}
}

// Push 执行完整推送流程并返回报告与退出码：
//
//	0 成功 / 2 用法错或检查有命中 / 3 前置不通过 / 4 测试失败或超时 /
//	5 全部推送路线失败 / 6 远端与本地不一致 / 1 其他运行错误。
//
// 一步不过即停，报告停在哪一步；--dry-run 不测试、不提交、不联网，退出码
// 与本地检查一致。pre-push 钩子仅在首条实跑路线执行（被跳过的前导路线不占
// 名额），后续实跑路线一律 --no-verify（gofmt/test_cmd 门在循环外已单跑）。
func Push(ctx context.Context, cfg *Config, opts PushOptions, hooks PushHooks) (*PushReport, int) {
	rep := newPushReport()
	if cfg == nil {
		rep.StepStopped = StepConfig
		rep.Error = "配置为空"
		return rep, 1
	}
	rep.Tests = TestsReport{Command: RedactSecrets(cfg.TestCmd), Skipped: true}
	if opts.Commit && strings.TrimSpace(opts.Message) == "" {
		rep.StepStopped = StepUsage
		rep.Error = "--commit 需要非空 --message"
		return rep, 2
	}
	if !opts.Commit && opts.Message != "" {
		rep.StepStopped = StepUsage
		rep.Error = "只给了 --message 而未给 --commit"
		return rep, 2
	}
	if cfg.PushNoVerify && opts.SkipTests {
		rep.StepStopped = StepUsage
		rep.Error = "push_no_verify 与 --skip-tests 不能同时生效：跳过钩子又跳过测试，本地将没有任何测试关卡"
		return rep, 2
	}
	order := strategyOrder(cfg)
	rep.Strategies = make([]StrategyReport, len(order))
	for i, name := range order {
		rep.Strategies[i] = StrategyReport{Name: name, Status: StrategyStatusNotRun}
	}
	if opts.DryRun {
		return pushDryRun(ctx, cfg, rep, hooks)
	}

	g := NewGit(cfg.OpenRepo)

	// 步骤 1：前置——当前分支必须等于 open_branch；已跟踪文件的未提交改动
	// 需 --commit 才能继续；未跟踪文件不拦但列出「未跟踪，未纳入」。
	branchOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets("无法确定当前分支（需处于 open_branch " + cfg.OpenBranch + " 上）: " + err.Error())
		return rep, 3
	}
	currentBranch := strings.TrimSpace(branchOut)
	if currentBranch != cfg.OpenBranch {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets(fmt.Sprintf("当前分支 %q 不等于 open_branch %q，拒绝推送", currentBranch, cfg.OpenBranch))
		return rep, 3
	}
	// 核验用的一次性远端名要求仓库本地没有同名配置：Git 的多值配置把本地值
	// 排在 GIT_CONFIG_* 注入之前，本地已存在同名远端时无法安全覆写，推送前拒绝。
	occupied, err := verifyRemoteNameOccupied(ctx, g)
	if err != nil {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets("检查一次性核验远端名占用情况失败: " + err.Error())
		return rep, 1
	}
	if occupied {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets(fmt.Sprintf("仓库本地已存在同名远端配置 remote.%s.*，无法安全使用一次性远端名核验；请先删除该配置后重试", verifyRemoteName))
		return rep, 1
	}
	// direct/proxy 的核验读远端推送地址：配置了多个推送地址时核验只认一个，
	// 在推送之前就拒绝。
	usesRemoteName := strategyIncluded(cfg.Strategies, StrategyDirect) || strategyIncluded(cfg.Strategies, StrategyProxy)
	if usesRemoteName {
		urls, err := remotePushURLs(ctx, g, cfg.OpenRemote)
		if err != nil {
			rep.StepStopped = StepPrecheck
			rep.Error = RedactSecrets("读取远端推送地址失败: " + err.Error())
			return rep, 1
		}
		if len(urls) > 1 {
			rep.StepStopped = StepPrecheck
			rep.Error = RedactSecrets(fmt.Sprintf("远端 %s 配置了多个推送地址，核验只认一个，拒绝推送", cfg.OpenRemote))
			return rep, 1
		}
	}
	// 镜像远端拒绝推送：remote.<名>.mirror=true 时 git push 会按镜像语义
	// 覆写远端全部分支与引用，存在误删远端历史的风险。ssh 路线用的推送
	// 地址同样检查。
	mirrorTargets := []string{cfg.OpenRemote}
	if strategyIncluded(cfg.Strategies, StrategySSH) {
		if sshURL := strings.TrimSpace(cfg.SSHPushURL); sshURL != "" && sshURL != cfg.OpenRemote {
			mirrorTargets = append(mirrorTargets, sshURL)
		}
	}
	for _, target := range mirrorTargets {
		isMirror, err := remoteIsMirror(ctx, g, target)
		if err != nil {
			rep.StepStopped = StepPrecheck
			rep.Error = RedactSecrets("检查远端镜像配置失败: " + err.Error())
			return rep, 1
		}
		if isMirror {
			rep.StepStopped = StepPrecheck
			rep.Error = RedactSecrets(fmt.Sprintf("远端 %s 配置为镜像（remote.%s.mirror=true），镜像推送会覆盖远端全部分支与引用，拒绝推送", target, target))
			return rep, 3
		}
	}
	untracked, err := listUntracked(ctx, g)
	if err != nil {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets("列出未跟踪文件失败: " + err.Error())
		return rep, 1
	}
	rep.UntrackedFiles = untracked
	for _, p := range rep.UntrackedFiles {
		hooks.progressf("未跟踪，未纳入: %s", p)
	}
	statusOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets("检查工作区改动失败: " + err.Error())
		return rep, 1
	}
	if !opts.Commit && strings.TrimSpace(statusOut) != "" {
		rep.StepStopped = StepPrecheck
		rep.Error = "开源仓存在已跟踪文件的未提交改动；请先提交，或使用 --commit --message <文本>"
		return rep, 3
	}

	// 步骤 2：直接复用 Check；命中/未能检查即拒绝。
	checkRes, err := Check(ctx, cfg)
	if err != nil {
		rep.StepStopped = StepCheck
		rep.Error = RedactSecrets("扫描开源仓失败: " + err.Error())
		return rep, 1
	}
	checkRep := checkRes.Report()
	rep.Check = checkRep
	printCheckProgress(checkRep, hooks)
	if checkRep.Unchecked > 0 {
		rep.StepStopped = StepCheck
		rep.Error = RedactSecrets(fmt.Sprintf("检查未能完成：%d 个文件未能检查", checkRep.Unchecked))
		return rep, 1
	}
	if len(checkRep.Hits) > 0 {
		rep.StepStopped = StepCheck
		rep.Error = RedactSecrets(fmt.Sprintf("检查发现 %d 处命中，拒绝推送", len(checkRep.Hits)))
		return rep, 2
	}

	// 步骤 3：测试（非空 test_cmd 且未 --skip-tests）；输出原样转 stderr。
	ranTests := false
	// gofmt 是独立的一道门：配置开启后无论是否 --skip-tests 都先跑 gofmt -l .，
	// 有任何输出即停在测试步骤（exit 4）。
	if cfg.Gofmt {
		hooks.progressf("运行 gofmt 格式检查: gofmt -l .")
		timeout := time.Duration(cfg.TestTimeoutSec) * time.Second
		res := RunGofmtL(ctx, cfg.OpenRepo, timeout)
		switch {
		case res.TimedOut || res.Canceled:
			rep.Tests = TestsReport{Command: "gofmt -l .", ExitCode: res.ExitCode, TimedOut: res.TimedOut}
			rep.StepStopped = StepTests
			if res.TimedOut {
				rep.Error = RedactSecrets(fmt.Sprintf("gofmt 格式检查超时（%d 秒）", cfg.TestTimeoutSec))
			} else {
				rep.Error = "gofmt 格式检查被取消"
			}
			return rep, 4
		case !res.Started && res.StartErr != nil:
			rep.Tests = TestsReport{Command: "gofmt -l .", Skipped: true}
			rep.StepStopped = StepTests
			rep.Error = RedactSecrets("gofmt 格式检查启动失败: " + res.StartErr.Error())
			return rep, 1
		case res.StartErr != nil || res.ExitCode != 0:
			rep.Tests = TestsReport{Command: "gofmt -l .", ExitCode: res.ExitCode}
			rep.StepStopped = StepTests
			if res.ExitCode != 0 {
				rep.Error = RedactSecrets(fmt.Sprintf("gofmt 格式检查失败（退出码 %d），拒绝推送: %s", res.ExitCode, strings.TrimSpace(res.Stderr)))
			} else {
				rep.Error = RedactSecrets("gofmt 格式检查执行异常: " + res.StartErr.Error())
			}
			return rep, 4
		}
		if unformatted := strings.TrimSpace(res.Stdout); unformatted != "" {
			rep.Tests = TestsReport{Command: "gofmt -l .", ExitCode: res.ExitCode}
			rep.StepStopped = StepTests
			files := make([]string, 0)
			for _, line := range strings.Split(unformatted, "\n") {
				if s := strings.TrimSpace(line); s != "" {
					files = append(files, s)
				}
			}
			rep.Error = RedactSecrets("gofmt 格式检查发现未格式化文件，拒绝推送: " + strings.Join(files, ", "))
			return rep, 4
		}
		ranTests = true
		hooks.progressf("gofmt 格式检查通过")
	}
	if opts.SkipTests {
		hooks.progressf("已跳过测试（--skip-tests）")
	} else if strings.TrimSpace(cfg.TestCmd) == "" {
		hooks.progressf("未配置 test_cmd，跳过测试")
	} else {
		hooks.progressf("运行测试命令: %s", RedactSecrets(cfg.TestCmd))
		timeout := time.Duration(cfg.TestTimeoutSec) * time.Second
		res := RunShell(ctx, cfg.OpenRepo, cfg.TestCmd, timeout)
		rep.Tests = TestsReport{
			Command:  RedactSecrets(cfg.TestCmd),
			ExitCode: res.ExitCode,
			TimedOut: res.TimedOut,
			Skipped:  false,
		}
		if hooks.TestOutput != nil {
			if out := RedactSecrets(res.Stdout); out != "" {
				_, _ = io.WriteString(hooks.TestOutput, out) // 输出写入失败无法补救（stderr 转发）
			}
			if out := RedactSecrets(res.Stderr); out != "" {
				_, _ = io.WriteString(hooks.TestOutput, out) // 同上
			}
		}
		if res.TimedOut {
			rep.StepStopped = StepTests
			rep.Error = RedactSecrets(fmt.Sprintf("测试命令超时（%d 秒）", cfg.TestTimeoutSec))
			if res.StartErr != nil {
				rep.Error = RedactSecrets(rep.Error + ": " + res.StartErr.Error())
			}
			return rep, 4
		}
		if !res.Started && res.StartErr != nil {
			rep.StepStopped = StepTests
			rep.Error = RedactSecrets("测试命令启动失败: " + res.StartErr.Error())
			return rep, 1
		}
		if res.StartErr != nil || res.ExitCode != 0 {
			rep.StepStopped = StepTests
			if res.ExitCode != 0 {
				rep.Error = RedactSecrets(fmt.Sprintf("测试命令失败（退出码 %d），拒绝推送", res.ExitCode))
			} else {
				rep.Error = RedactSecrets("测试命令执行异常: " + res.StartErr.Error())
			}
			return rep, 4
		}
		ranTests = true
		hooks.progressf("测试命令通过")
	}

	// 步骤 3.5：--commit 且实际跑过测试时复检一次 check（测试命令可能改写
	// 已跟踪文件）：有命中或未能检查就停，不提交、不推送。
	if opts.Commit && ranTests {
		recheckRes, err := Check(ctx, cfg)
		if err != nil {
			rep.StepStopped = StepCheck
			rep.Error = RedactSecrets("测试后复检扫描开源仓失败: " + err.Error())
			return rep, 1
		}
		recheckRep := recheckRes.Report()
		rep.Check = recheckRep
		printCheckProgress(recheckRep, hooks)
		if recheckRep.Unchecked > 0 {
			rep.StepStopped = StepCheck
			rep.Error = RedactSecrets(fmt.Sprintf("测试后复检未能完成：%d 个文件未能检查", recheckRep.Unchecked))
			return rep, 1
		}
		if len(recheckRep.Hits) > 0 {
			rep.StepStopped = StepCheck
			rep.Error = RedactSecrets(fmt.Sprintf("测试后复检发现 %d 处命中，拒绝提交与推送", len(recheckRep.Hits)))
			return rep, 2
		}
	}

	// 步骤 4：提交（仅 --commit）：git add -u 之前先备份索引文件，add/
	// 检查暂存区/commit 任一失败都把索引内容写回原样（保留此前手工暂存的
	// 内容），工作区文件不动；只有内容写不回去才退到整体撤销暂存区
	// （context.WithoutCancel 短超时保证还原不随请求取消而中断）并明说此前
	// 手工暂存的内容可能已丢失、请人工检查暂存区；恢复修改时间失败不算还原
	// 失败，只附提示；发现索引锁文件残留时给出路径。没有可提交改动就跳过。
	if opts.Commit {
		indexPath, err := g.indexPath(ctx)
		if err != nil {
			rep.StepStopped = StepCommit
			rep.Error = RedactSecrets("定位暂存区索引文件失败: " + err.Error())
			return rep, 1
		}
		backupPath, indexMode, indexModTime, err := backupIndexFile(indexPath)
		if err != nil {
			rep.StepStopped = StepCommit
			rep.Error = RedactSecrets("备份暂存区索引失败: " + err.Error())
			return rep, 1
		}
		defer func() { _ = os.Remove(backupPath) }()
		restoreIndex := func(cause error) string {
			var notes []string
			mtimeErr, contentErr := restoreIndexFile(indexPath, backupPath, indexMode, indexModTime)
			if contentErr != nil {
				resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexRestoreTimeout)
				defer cancel()
				_, resetErr := g.RunOpts(resetCtx, GitOptions{}, "reset")
				if resetErr != nil {
					notes = append(notes, fmt.Sprintf("备份写回失败（%v），git reset 还原暂存区也失败（%v）", contentErr, resetErr))
				} else {
					notes = append(notes, fmt.Sprintf("备份写回失败（%v），已退到 git reset 整体撤销暂存区", contentErr))
				}
				notes = append(notes, "此前手工暂存的内容可能已丢失，请人工检查暂存区")
			} else if mtimeErr != nil {
				notes = append(notes, fmt.Sprintf("索引内容已还原，但恢复索引修改时间失败（%v），Git 可能把同大小的工作区改动误判为干净，请检查改动状态", mtimeErr))
			}
			lockPath := indexPath + ".lock"
			if _, statErr := os.Stat(lockPath); statErr == nil {
				notes = append(notes, fmt.Sprintf("发现索引锁文件残留：%s，可能需要人工删除", lockPath))
			}
			if len(notes) == 0 {
				return cause.Error()
			}
			return cause.Error() + "；" + strings.Join(notes, "；")
		}
		if _, err := g.Run(ctx, "add", "-u"); err != nil {
			rep.StepStopped = StepCommit
			rep.Error = RedactSecrets(restoreIndex(fmt.Errorf("暂存改动失败: %w", err)))
			return rep, 1
		}
		staged := g.raw(ctx, readOnlyGitOpts(), g.effectiveTimeout(), "diff", "--cached", "--quiet")
		switch {
		case staged.Started && !staged.TimedOut && !staged.Canceled && staged.StartErr == nil && staged.ExitCode == 0:
			hooks.progressf("没有可提交的改动，跳过提交")
		case staged.Started && !staged.TimedOut && !staged.Canceled && staged.StartErr == nil && staged.ExitCode == 1:
			if _, err := g.Run(ctx, "commit", "-m", opts.Message); err != nil {
				rep.StepStopped = StepCommit
				rep.Error = RedactSecrets(restoreIndex(fmt.Errorf("提交失败: %w", err)))
				return rep, 1
			}
			hooks.progressf("已提交改动")
		default:
			cause := gitCmdError([]string{"diff", "--cached", "--quiet"}, staged)
			if cause == nil {
				cause = errors.New("无法判断是否有待提交改动")
			}
			rep.StepStopped = StepCommit
			rep.Error = RedactSecrets(restoreIndex(fmt.Errorf("检查暂存区失败: %w", cause)))
			return rep, 1
		}
	}

	localOut, err := g.RunOpts(ctx, readOnlyGitOpts(), "rev-parse", "HEAD")
	if err != nil {
		rep.StepStopped = StepPush
		rep.Error = RedactSecrets("读取本地 HEAD 失败: " + err.Error())
		return rep, 1
	}
	rep.LocalHead = strings.TrimSpace(localOut)

	// 步骤 5：换路推送；失败或超时记录脱敏原因后换下一条。
	pushTimeout := time.Duration(cfg.PushTimeoutSec) * time.Second
	winner := routeSpec{}
	winnerIdx := -1
	// 钩子首跑名额按「首条实跑路线」计，不按列表下标：被跳过（buildRoute
	// 失败）的前导路线不占名额。tester 实锤：strategies=["ssh","direct"] 且
	// ssh 缺 ssh_push_url 被跳过时，按下标判定会把首条实跑的 direct 误当重试
	// 加 --no-verify，配置了 pre-push 钩子时整场推送钩子零执行还推送成功。
	firstRouteAttempted := false
	for i := range rep.Strategies {
		name := rep.Strategies[i].Name
		spec, why := buildRoute(cfg, name)
		if why != "" {
			rep.Strategies[i].Status = StrategyStatusSkipped
			rep.Strategies[i].Reason = RedactSecrets(why)
			hooks.progressf("跳过路线 %s: %s", name, rep.Strategies[i].Reason)
			continue
		}
		hooks.progressf("尝试推送路线 %s ...", name)
		gpush := &Git{Dir: cfg.OpenRepo, Timeout: pushTimeout}
		pushOpts := spec.gitOptions()
		// 每次推送都显式关掉 followTags，防仓库或全局配置把本地标签一并推上去。
		pushOpts.Config = append([]string{"push.followTags=false"}, pushOpts.Config...)
		// 钩子只在首条实跑路线跑：gofmt/test_cmd 门在循环外已单跑，后续实跑
		// 路线一律 --no-verify，避免同一批钩子每条路线重复执行（拖慢换路重试
		// 且可能因钩子超时被误判为路线失败）。首条实跑路线仍按配置 push_no_verify。
		noVerify := cfg.PushNoVerify || firstRouteAttempted
		rep.Strategies[i].NoVerify = noVerify
		firstRouteAttempted = true
		pushArgs := spec.pushArgs(cfg.OpenBranch, noVerify)
		res := gpush.raw(ctx, pushOpts, pushTimeout, pushArgs...)
		err := gitCmdError(pushArgs, res)
		// 超时或取消时才探测 pre-push 钩子（成功与普通失败路径零额外开销）；
		// 钩子若存在即在失败文本后追加提示，帮助判断是否需要调大超时或跳钩子。
		if err != nil && (res.TimedOut || res.Canceled) && hasPrePushHook(ctx, cfg.OpenRepo) {
			err = fmt.Errorf("%w；%s", err, prePushHookHint)
		}
		if err == nil {
			rep.Strategies[i].Status = StrategyStatusOK
			rep.Strategies[i].Reason = ""
			hooks.progressf("路线 %s 推送成功", name)
			winner = spec
			winnerIdx = i
			break
		}
		rep.Strategies[i].Status = StrategyStatusFailed
		rep.Strategies[i].Reason = RedactSecrets(err.Error())
		hooks.progressf("路线 %s 失败: %s", name, rep.Strategies[i].Reason)
	}
	if winnerIdx < 0 {
		rep.StepStopped = StepPush
		rep.Error = "全部推送路线均失败"
		return rep, 5
	}
	// 成功路线写入 state（写不了/损坏都不影响本次结果）。位置必须在核验
	// 之前：推送已经成功，核验失败不改变「这条路能推」的事实，下次仍先用它。
	writeState(cfg, winner.name)

	// 步骤 6：走同一条路线核验远端提交号与本地 HEAD 硬比对。核验读推送
	// 地址（remote get-url --push 或 ssh_push_url），不读抓取地址；推送地址
	// 不放进命令行参数：需要一次性远端名时（ssh 路线或推送地址与抓取地址
	// 不同）经 GIT_CONFIG_* 注入 url 与复制的远端配置，否则只传真实远端名。
	hooks.progressf("核验远端分支 %s ...", cfg.OpenBranch)
	gverify := &Git{Dir: cfg.OpenRepo, Timeout: pushTimeout}
	vspec, err := winner.verifyTarget(ctx, gverify)
	if err != nil {
		rep.StepStopped = StepVerify
		rep.Error = RedactSecrets("无法确定推送地址: " + err.Error())
		return rep, 1
	}
	verifyOut, err := gverify.RunOpts(ctx, winner.verifyOpts(vspec), winner.verifyArgs(vspec, cfg.OpenBranch)...)
	if err != nil {
		rep.StepStopped = StepVerify
		rep.Error = RedactSecrets("无法核验远端分支: " + err.Error())
		return rep, 1
	}
	rep.RemoteHead = parseLsRemoteHead(verifyOut, cfg.OpenBranch)
	if rep.RemoteHead == "" || rep.RemoteHead != rep.LocalHead {
		rep.StepStopped = StepVerify
		remoteDisp := rep.RemoteHead
		if remoteDisp == "" {
			remoteDisp = "(远端无该分支)"
		}
		rep.Error = RedactSecrets(fmt.Sprintf("远端与本地不一致：远端 %s，本地 %s", remoteDisp, rep.LocalHead))
		return rep, 6
	}
	hooks.progressf("核验通过：远端 %s 指向 %s", cfg.OpenBranch, rep.RemoteHead)
	rep.OK = true
	hooks.progressf("推送完成：%s @ %s", cfg.OpenBranch, rep.RemoteHead)
	return rep, 0
}

// indexRestoreTimeout 还原暂存区索引的后备 git reset 短超时。
const indexRestoreTimeout = 10 * time.Second

// indexPath 返回索引文件（git rev-parse --git-path index）的平台绝对路径。
func (g *Git) indexPath(ctx context.Context) (string, error) {
	out, err := g.RunOpts(ctx, readOnlyGitOpts(), "rev-parse", "--git-path", "index")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(out)
	if p == "" {
		return "", errors.New("git rev-parse --git-path index 输出为空")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(g.Dir, p)
	}
	return filepath.Clean(p), nil
}

// backupIndexFile 把索引文件内容备份到临时文件，返回临时文件路径、原权限
// 与原索引文件的修改时间（还原时一并恢复，保留 Git 的「racy clean」判定）。
func backupIndexFile(indexPath string) (tmpPath string, mode os.FileMode, modTime time.Time, err error) {
	info, err := os.Stat(indexPath)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	f, err := os.CreateTemp("", "zb-opensync-index-*")
	if err != nil {
		return "", 0, time.Time{}, err
	}
	tmpPath = f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", 0, time.Time{}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, time.Time{}, err
	}
	return tmpPath, info.Mode().Perm(), info.ModTime(), nil
}

// restoreIndexFile 把备份内容写回索引文件并恢复原修改时间。先写同目录临时
// 文件再改名替换，避免半写状态。contentErr 非 nil 表示索引内容写不回去
// （调用方需退到整体撤销暂存区）；mtimeErr 非 nil 表示内容已写回但恢复修
// 改时间失败（不算还原失败）。为什么必须恢复 mtime：Git 在 Windows 上按秒
// 比较 stat，若索引被写成新时间，会让「索引时间晚于文件缓存 mtime」的条目
// 不再走 racy 内容复算，工作区同大小改动会被误判为干净。
func restoreIndexFile(indexPath, backupPath string, mode os.FileMode, modTime time.Time) (mtimeErr, contentErr error) {
	data, err := os.ReadFile(backupPath)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(indexPath), ".zb-opensync-index-restore-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	removeTmp := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		removeTmp()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		removeTmp()
		return nil, err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		removeTmp()
		return nil, err
	}
	if err := os.Rename(tmpPath, indexPath); err != nil {
		removeTmp()
		return nil, err
	}
	if err := os.Chtimes(indexPath, modTime, modTime); err != nil {
		return err, nil
	}
	return nil, nil
}

// printCheckProgress 把 check 报告按 check 文本格式打到进度钩子（命中行 +
// 汇总 + 已接受计数 + 未能检查明细）。
func printCheckProgress(rep *CheckReport, hooks PushHooks) {
	for _, h := range rep.Hits {
		src := ""
		if h.Source != "" {
			src = " [" + h.Source + "]"
		}
		hooks.progressf("%s:%d [%s] %s%s %s", h.Path, h.Line, h.Kind, h.Rule, src, h.Snippet)
	}
	hooks.progressf("扫描文件 %d，命中 %d，二进制未扫 %d，未能检查 %d",
		rep.FilesScanned, len(rep.Hits), rep.BinarySkipped, rep.Unchecked)
	hooks.progressf("%s", rep.SkippedSummary())
	hooks.progressf("已接受的既有命中 %d 处", rep.Accepted)
	for _, u := range rep.UncheckedFiles {
		hooks.progressf("ERROR: 未能检查 %s: %s", u.Path, u.Error)
	}
}

// parseLsRemoteHead 从 git ls-remote 输出中取 refs/heads/<branch> 的提交号。
func parseLsRemoteHead(out, branch string) string {
	wantRef := "refs/heads/" + branch
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) >= 2 && fields[1] == wantRef {
			return fields[0]
		}
	}
	return ""
}

// prePushHookHint 推送路线超时/取消且仓库存在可执行 pre-push 钩子时追加的
// 提示（原文供测试与用法文档对齐）。
const prePushHookHint = "仓库启用了 pre-push 钩子，它会在每次推送时运行；请调大 push_timeout_sec，或设 push_no_verify 为 true"

// hasPrePushHook 检测仓库是否启用了可执行的 pre-push 钩子：先看
// core.hooksPath（相对路径相对仓库根目录，支持 ~/），未配置时用 git 的默认
// hooks 目录（git rev-parse --git-path hooks）。只在推送超时或取消后调用，
// 成功路径零开销；任何探测失败按未启用处理（不掩盖原始超时错误）。
func hasPrePushHook(ctx context.Context, repo string) bool {
	g := NewGit(repo)
	hookDir := ""
	res := g.raw(ctx, readOnlyGitOpts(), g.effectiveTimeout(), "config", "--get", "core.hooksPath")
	if res.Started && !res.TimedOut && !res.Canceled && res.StartErr == nil && res.ExitCode == 0 {
		if v := strings.TrimSpace(res.Stdout); v != "" {
			hookDir = resolveHooksPath(repo, v)
		}
	}
	if hookDir == "" {
		out, err := g.RunOpts(ctx, readOnlyGitOpts(), "rev-parse", "--git-path", "hooks")
		if err != nil {
			return false
		}
		p := strings.TrimSpace(out)
		if p == "" {
			return false
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(repo, p)
		}
		hookDir = p
	}
	info, err := os.Stat(filepath.Join(hookDir, "pre-push"))
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		// Git for Windows 不看 Unix 可执行位，存在常规文件即会执行钩子。
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// resolveHooksPath 解析 core.hooksPath 值：支持 ~/ 展开、绝对路径与相对仓库
// 根目录的路径。
func resolveHooksPath(repo, v string) string {
	if v == "~" || strings.HasPrefix(v, "~/") || strings.HasPrefix(v, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			if v == "~" {
				return home
			}
			rest := strings.ReplaceAll(v[2:], `\`, "/")
			return filepath.Join(home, filepath.FromSlash(rest))
		}
	}
	if filepath.IsAbs(v) || isAbsOrDrivePath(v) {
		return v
	}
	return filepath.Join(repo, filepath.FromSlash(v))
}

// pushDryRun 打印 --dry-run 计划（开源仓、远端、分支、路线顺序、测试命令、
// 私钥路径、代理地址）与本地 check 报告；不测试、不提交、不联网。退出码
// 与 check 一致：0 干净 / 2 有命中 / 1 未能检查或扫描出错。
func pushDryRun(ctx context.Context, cfg *Config, rep *PushReport, hooks PushHooks) (*PushReport, int) {
	rep.DryRun = true
	rep.OpenRepo = RedactSecrets(cfg.OpenRepo)
	rep.OpenRemote = RedactSecrets(cfg.OpenRemote)
	rep.OpenBranch = RedactSecrets(cfg.OpenBranch)
	rep.TestCmd = RedactSecrets(cfg.TestCmd)
	rep.SSHKeyPath = RedactSecrets(cfg.Credentials.SSHKey)
	rep.Proxy = RedactSecrets(cfg.Proxy)
	for i := range rep.Strategies {
		name := rep.Strategies[i].Name
		if _, why := buildRoute(cfg, name); why != "" {
			rep.Strategies[i].Status = StrategyStatusSkipped
			rep.Strategies[i].Reason = RedactSecrets(why)
		} else {
			rep.Strategies[i].Status = StrategyStatusNotRun
			rep.Strategies[i].Reason = ""
		}
	}
	names := make([]string, 0, len(rep.Strategies))
	for _, s := range rep.Strategies {
		names = append(names, s.Name)
	}
	hooks.progressf("[dry-run] 开源仓: %s", rep.OpenRepo)
	hooks.progressf("[dry-run] 远端: %s", rep.OpenRemote)
	hooks.progressf("[dry-run] 分支: %s", rep.OpenBranch)
	hooks.progressf("[dry-run] 路线顺序: %s", strings.Join(names, ", "))
	for _, s := range rep.Strategies {
		if s.Status == StrategyStatusSkipped {
			hooks.progressf("[dry-run] 跳过路线 %s: %s", s.Name, s.Reason)
		}
	}
	testCmd := rep.TestCmd
	if testCmd == "" {
		testCmd = "(未配置)"
	}
	hooks.progressf("[dry-run] 测试命令: %s", testCmd)
	keyPath := rep.SSHKeyPath
	if keyPath == "" {
		keyPath = "(未配置)"
	}
	hooks.progressf("[dry-run] 私钥路径: %s", keyPath)
	proxy := rep.Proxy
	if proxy == "" {
		proxy = "(未配置)"
	}
	hooks.progressf("[dry-run] 代理地址: %s", proxy)

	// --dry-run 只读列出未跟踪文件（不纳入提交/推送），便于核对会被漏掉的
	// 未跟踪产物。
	g := NewGit(cfg.OpenRepo)
	untracked, err := listUntracked(ctx, g)
	if err != nil {
		rep.StepStopped = StepPrecheck
		rep.Error = RedactSecrets("列出未跟踪文件失败: " + err.Error())
		return rep, 1
	}
	rep.UntrackedFiles = untracked
	for _, p := range rep.UntrackedFiles {
		hooks.progressf("[dry-run] 未跟踪，未纳入: %s", p)
	}

	checkRes, err := Check(ctx, cfg)
	if err != nil {
		rep.StepStopped = StepCheck
		rep.Error = RedactSecrets("扫描开源仓失败: " + err.Error())
		return rep, 1
	}
	checkRep := checkRes.Report()
	rep.Check = checkRep
	printCheckProgress(checkRep, hooks)
	if checkRep.Unchecked > 0 {
		rep.StepStopped = StepCheck
		rep.Error = RedactSecrets(fmt.Sprintf("检查未能完成：%d 个文件未能检查", checkRep.Unchecked))
		return rep, 1
	}
	if len(checkRep.Hits) > 0 {
		rep.StepStopped = StepCheck
		rep.Error = RedactSecrets(fmt.Sprintf("检查发现 %d 处命中", len(checkRep.Hits)))
		return rep, 2
	}
	rep.OK = true
	return rep, 0
}
