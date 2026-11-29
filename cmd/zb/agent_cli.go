// agent_cli.go：zb agent 子命令族（2026-11-29 子代理副本管理）。
//
// 三个子命令：
//   - list：列表 <home>/.zcode/agents 直下合法 *.md（name/base/model/thought）；
//   - clone：从源 agent 生成固定 model/thoughtLevel 的对比副本（frontmatter
//     写 base=<源名>，正文逐字节照抄；model 必须精确命中 provider_config.json）；
//   - sync：把副本正文与其余 frontmatter 从源同步（幂等、原子写、备份可
//     回滚，--dry-run 只打印）。
//
// Agent 定义只在 ZCode 启动时读一次：clone/sync 后须重启 ZCode 生效（文案
// 已写进输出与帮助）。
//
// 退出码：0 成功 / 2 参数或校验失败（dst 已存在无 --force、model 非法等）
// / 1 IO 错误。
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"zb/internal/agentdef"
)

// agentUsage 是 zb agent 的帮助文本。
const agentUsage = `zb agent — 子代理副本管理（clone/sync/list）

用法:
  zb agent list [--home H]
                                                   列 agents 目录（NAME BASE MODEL
                                                   THOUGHT；BASE 非空=对比副本）
  zb agent clone <src> <dst> --model <provider/model> --thought <level>
                 [--force] [--home H]
                                                   从源 agent 生成对比副本：frontmatter
                                                   写 name/base + 源其余键 + model/
                                                   thoughtLevel，正文逐字节照抄源；
                                                   model 必须精确存在于
                                                   provider_config.json，否则 exit 2
                                                   并列出可用组合；dst 已存在无
                                                   --force 则 exit 2
  zb agent sync [--home H] [--dry-run]
                                                   副本正文与其余 frontmatter 从源同步
                                                   （保留各自 name/base/model/
                                                   thoughtLevel；与现有逐字节相同则
                                                   跳过；变化先备份到
                                                   agents/backup-sync-<ts>/，保留最近
                                                   3 个）；--dry-run 不写盘

  clone/sync 后须重启 ZCode 生效（agent 定义只在 ZCode 启动时读取一次）。

退出码：0 成功 / 2 参数或校验失败 / 1 IO 错误
`

// cmdAgent 是 zb agent 入口（main.go 单行注册，自带退出码语义）。
func cmdAgent(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, agentUsage)
		return 2
	}
	switch args[0] {
	case "list":
		return cmdAgentList(args[1:])
	case "clone":
		return cmdAgentClone(args[1:])
	case "sync":
		return cmdAgentSync(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(os.Stderr, agentUsage)
		return 0
	}
	fmt.Fprintf(os.Stderr, "未知 agent 子命令: %s（可用: list/clone/sync）\n", args[0])
	return 2
}

// agentHomeFlag 构造 zb agent 的 --home flag（缺省 ~；与 install 的
// homeFlag 同一解析口径，仅描述文本换成 agents 目录）。
func agentHomeFlag(fs *flag.FlagSet) *string {
	return fs.String("home", "", "用户主目录（缺省 ~；读写 <home>/.zcode/agents）")
}

// agentParseFlags 收尾公共解析：--help 归 0，其余解析错误/多余参数归 2。
func agentParseFlags(fs *flag.FlagSet, args []string, name string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "zb agent %s 多余参数: %v\n", name, fs.Args())
		return 2, false
	}
	return 0, true
}

// agentExitCode 把包内错误映射到 CLI 退出码（校验类=2，其余 IO=1）。
func agentExitCode(err error) int {
	if errors.Is(err, agentdef.ErrExists) || errors.Is(err, agentdef.ErrInvalid) {
		return 2
	}
	return 1
}

// cmdAgentList 表格列出直下 agent 定义（BASE 非空即对比副本）。
func cmdAgentList(args []string) int {
	fs := flag.NewFlagSet("agent list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, agentUsage) }
	home := agentHomeFlag(fs)
	if rc, ok := agentParseFlags(fs, args, "list"); !ok {
		return rc
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 home: %v\n", err)
		return 1
	}
	entries, err := agentdef.List(agentdef.Dir(homeAbs))
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tBASE\tMODEL\tTHOUGHT")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Name, agentOrDash(e.Base), agentOrDash(e.Model), agentOrDash(e.ThoughtLevel))
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	return 0
}

// agentOrDash 空值在表格里显示为 "-"（可读性区分“未设置”）。
func agentOrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// cloneArgs 是 zb agent clone 的参数（位置参数与 flag 可任意交错）。
type cloneArgs struct {
	Src, Dst, Model, Thought, Home string
	Force                          bool
}

// parseCloneArgs 手写解析：标准 flag 包遇首个位置参数即停，无法表达计划
// 约定的 `clone <src> <dst> --model … --thought …` 顺序。只认白名单 flag，
// 未知 flag 即参数错误（exit 2）。
func parseCloneArgs(args []string) (cloneArgs, error) {
	var out cloneArgs
	var pos []string
	i := 0
	for i < len(args) {
		a := args[i]
		i++
		name, inlineVal, hasInline := strings.Cut(a, "=")
		takeVal := func() (string, error) {
			if hasInline {
				return inlineVal, nil
			}
			if i >= len(args) {
				return "", fmt.Errorf("%s 缺少取值", name)
			}
			v := args[i]
			i++
			return v, nil
		}
		switch name {
		case "--model", "-model":
			v, err := takeVal()
			if err != nil {
				return out, err
			}
			out.Model = v
		case "--thought", "-thought":
			v, err := takeVal()
			if err != nil {
				return out, err
			}
			out.Thought = v
		case "--home", "-home":
			v, err := takeVal()
			if err != nil {
				return out, err
			}
			out.Home = v
		case "--force", "-force":
			if hasInline {
				return out, fmt.Errorf("--force 不接受取值")
			}
			out.Force = true
		case "-h", "--help":
			return out, flag.ErrHelp
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				return out, fmt.Errorf("未知 flag: %s", a)
			}
			pos = append(pos, a)
		}
	}
	if len(pos) != 2 {
		return out, fmt.Errorf("需要 <src> <dst> 两个位置参数（实际 %d 个: %v）", len(pos), pos)
	}
	out.Src, out.Dst = pos[0], pos[1]
	return out, nil
}

// cmdAgentClone 生成对比副本；--force 时先移除既有 dst 再重生成。
func cmdAgentClone(args []string) int {
	ca, err := parseCloneArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stderr, agentUsage)
			return 0
		}
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		fmt.Fprint(os.Stderr, "用法: zb agent clone <src> <dst> --model <provider/model> --thought <level> [--force] [--home H]\n")
		return 2
	}
	if ca.Model == "" || ca.Thought == "" {
		fmt.Fprint(os.Stderr, "用法: zb agent clone 需同时提供 --model 与 --thought（缺一 exit 2）\n")
		return 2
	}
	homeAbs, err := absHome(ca.Home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 home: %v\n", err)
		return 1
	}
	agentsDir := agentdef.Dir(homeAbs)
	srcName := strings.TrimSuffix(ca.Src, ".md")
	dstName := strings.TrimSuffix(ca.Dst, ".md")

	err = agentdef.Clone(homeAbs, agentsDir, ca.Src, ca.Dst, ca.Model, ca.Thought)
	if err != nil && ca.Force && errors.Is(err, agentdef.ErrExists) {
		// --force 语义=覆盖：先移除既有文件再走同一条 Clone 校验链。
		if !agentdef.ValidName(dstName) {
			fmt.Fprintf(os.Stderr, "ERROR: 目标名 %q 非法\n", ca.Dst)
			return 2
		}
		if rerr := os.Remove(agentdef.Path(agentsDir, dstName)); rerr != nil && !os.IsNotExist(rerr) {
			fmt.Fprintf(os.Stderr, "ERROR: 移除既有副本: %v\n", rerr)
			return 1
		}
		err = agentdef.Clone(homeAbs, agentsDir, ca.Src, ca.Dst, ca.Model, ca.Thought)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return agentExitCode(err)
	}
	fmt.Printf("已生成副本: %s（name=%s base=%s model=%s thoughtLevel=%s；重启 ZCode 后生效）\n",
		agentdef.Path(agentsDir, dstName), dstName, srcName, ca.Model, ca.Thought)
	return 0
}

// cmdAgentSync 同步全部副本；--dry-run 只打印将变更清单。
func cmdAgentSync(args []string) int {
	fs := flag.NewFlagSet("agent sync", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, agentUsage) }
	home := agentHomeFlag(fs)
	dry := fs.Bool("dry-run", false, "只打印将同步的副本，不写文件")
	if rc, ok := agentParseFlags(fs, args, "sync"); !ok {
		return rc
	}
	homeAbs, err := absHome(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: 解析 home: %v\n", err)
		return 1
	}
	res, err := agentdef.SyncWith(agentdef.Dir(homeAbs), agentdef.SyncOpts{DryRun: *dry})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		return 1
	}
	verb := "已同步"
	if *dry {
		verb = "将同步（--dry-run 未写盘）"
	}
	if len(res.Changed) == 0 {
		fmt.Printf("agent sync: 无变更（changed=0 skipped=%d）\n", len(res.Skipped))
	} else {
		fmt.Printf("agent sync: %s %d 个副本: %s\n", verb, len(res.Changed), strings.Join(res.Changed, ", "))
		if !*dry {
			fmt.Println("备份: agents/backup-sync-<ts>/（保留最近 3 个）；重启 ZCode 后生效")
		}
	}
	if len(res.Skipped) > 0 {
		fmt.Printf("跳过 %d 个副本（源缺失或缺少 base/model/thoughtLevel）: %s\n",
			len(res.Skipped), strings.Join(res.Skipped, ", "))
	}
	return 0
}
