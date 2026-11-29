// env_cli.go：zb env 子命令族（kind=env 跨项目环境/偏好事实——主机/VM 连接
// 方式、编译命令套路、本地环境事实，2026-11-18）。add/list/show/rm 四动作：
// add 自动取号 env-<n>（NextEnvRef，独立编号空间）；tags 受控三值=消费侧平台
// 语义；show/rm 用 handle 寻址（entry_id 稳定后缀，同 bump/remove 口径）；
// rm 转调 removeRun 继承确认交互与 --yes。
// 防密红线：标题/正文命中密钥形态一律拒绝入库——env 条目天然含主机/IP，
// 密钥绝不允许随条目进 changelog（changelog 参与双机同步）。
package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"

	"zb/internal/store"
)

// envShard 是 env 条目的固定分片（环境事实单域，不参与 lessons profile）。
const envShard = "env"

// envTagsAllowed 是 --tags 受控词表。tag 语义=消费侧平台——在哪台机器上工作
// 时适用（"从 Win 连 Mac 的方法" tag=win 而非 mac）。注入按本机 GOOS 映射
// {win|mac} ∪ {any} 取交集，词表外的 tag 永远匹配不上=条目静默失效，故
// fail-closed 拒绝（契约先行）。空=通用恒入选（store.MatchTags 语义）。
var envTagsAllowed = map[string]bool{"win": true, "mac": true, "any": true}

// secretPatterns 是防密红线形态（env add 标题/正文命中任一即拒绝）。
var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	// [ \t]* 补漏：任务书形态 `password\s*[=:]\S{6,}` 对「password: 值」（冒号
	// 后空格）漏检——\s* 在 [=:]" 后再吃空白会把空格也当 \S 前缀消耗失败；
	// 用 [ \t]* 而非 \s*（\s 含 \n，跨行误命中下一行首 token）。
	{"password 赋值", regexp.MustCompile(`(?i)password\s*[=:][ \t]*\S{6,}`)},
	{"私钥块", regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`)},
	{"AWS AccessKey", regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{"token/secret/api_key 赋值", regexp.MustCompile(`(?i)(token|secret|api[_-]?key)\s*[=:][ \t]*\S{20,}`)},
}

// rejectSecretLike 防密红线：任一字段命中密钥形态即拒绝（exit 非零），
// 指引改用 ${secret:名字} 引用 secret/ 目录约定。
func rejectSecretLike(fields ...string) error {
	for _, f := range fields {
		for _, p := range secretPatterns {
			if p.re.MatchString(f) {
				return fmt.Errorf("疑似密钥（命中形态：%s），拒绝入库；机密引用改用 ${secret:名字}（secret/ 目录约定，永不提交、永不同步）", p.name)
			}
		}
	}
	return nil
}

func cmdEnv(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("env 需要子命令: add / list / show / rm")
	}
	switch args[0] {
	case "add":
		return cmdEnvAdd(args[1:])
	case "list":
		return cmdEnvList(args[1:])
	case "show":
		return cmdEnvShow(args[1:])
	case "rm":
		// 转调既有 remove：继承确认交互/--yes/--handle 寻址全量口径，
		// 只注入 --kind env（removeRun 白名单已含 env）。
		return removeRun(append([]string{"--kind", store.KindEnv}, args[1:]...), os.Stdin, os.Stdout)
	default:
		return fmt.Errorf("未知 env 子命令: %s（可用: add/list/show/rm）", args[0])
	}
}

// cmdEnvAdd 新增 env 条目：位置参数 <标题> <正文>（正文可多行；标题单行）。
// shard 固定 env；ref 自动取号 env-<n>（人读靠 title/tags，寻址走 handle，
// 用户不接触 slug）。tags 校验 → 防密红线 → 入库。
func cmdEnvAdd(args []string) error {
	fs := flag.NewFlagSet("env add", flag.ExitOnError)
	data := dataFlag(fs)
	tags := fs.String("tags", "", "消费侧平台标签（逗号分隔，受控: win/mac/any；空=通用恒注入）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 2 {
		return fmt.Errorf("add 需要 2 个位置参数: <标题> <正文>（得到 %d 个）", len(rest))
	}
	title, body := rest[0], rest[1]
	if strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "" {
		return fmt.Errorf("标题/正文必填非空")
	}
	if err := rejectNewlines(title); err != nil {
		return err
	}
	for _, t := range store.SplitTags(*tags) {
		if !envTagsAllowed[t] {
			return fmt.Errorf("非法 tag %q（受控: win/mac/any；tag 语义=消费侧平台——在哪台机器上工作时适用，如「从 Win 连 Mac」tag=win 而非 mac）", t)
		}
	}
	if err := rejectSecretLike(title, body); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	ref, err := s.NextEnvRef()
	if err != nil {
		return err
	}
	if _, err := s.AddEntry(store.Payload{
		Kind: store.KindEnv, Shard: envShard, Ref: ref, Title: title,
		Summary: envFirstLine(body), Tags: *tags, Body: body,
	}); err != nil {
		return err
	}
	fmt.Printf("已入库 env %s：%s（tags=%s；寻址 handle 见 zb env list）\n", ref, title, *tags)
	return nil
}

// envFirstLine 取正文首个非空行截 80 rune（summary 单行不变量，同
// knowledgeLine 的清洗口径）。
func envFirstLine(body string) string {
	for _, ln := range strings.Split(body, "\n") {
		ln = strings.TrimSpace(strings.ReplaceAll(ln, "\r", ""))
		if ln == "" {
			continue
		}
		if r := []rune(ln); len(r) > 80 {
			return string(r[:80]) + "…"
		}
		return ln
	}
	return ""
}

func cmdEnvList(args []string) error {
	fs := flag.NewFlagSet("env list", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	entries, err := s.ListEntries(store.KindEnv)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Println("（空）用 zb env add <标题> <正文> --tags win 新增第一条")
		return nil
	}
	// 句柄映射失败 fail-open：退化为完整 entry_id（长但可用，不阻断列表）。
	handles, herr := s.HandleMap()
	if herr != nil {
		handles = nil
	}
	for _, e := range entries {
		h := handles[e.EntryID]
		if h == "" {
			h = e.EntryID
		}
		tags := e.Tags
		if tags == "" {
			tags = "通用"
		}
		fmt.Printf("%s  %s  hits=%d  [%s]  %s\n", h, e.Ref, e.HitCount, tags, e.Title)
	}
	return nil
}

// cmdEnvShow 按 handle（或完整 entry_id）输出单条 env 全文。
func cmdEnvShow(args []string) error {
	fs := flag.NewFlagSet("env show", flag.ExitOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return fmt.Errorf("show 需要 1 个位置参数: <handle>（zb env list 输出首列）")
	}
	s, err := mustOpen(*data)
	if err != nil {
		return err
	}
	defer s.Close()
	e, err := s.ResolveHandle(rest[0])
	if err != nil {
		return err
	}
	if e.Kind != store.KindEnv {
		return fmt.Errorf("handle %s 是 %s 条目（show 只支持 env；该条目走 zb query --kind %s）", rest[0], e.Kind, e.Kind)
	}
	body, ok, err := s.GetBody(e.EntryID)
	if err != nil {
		return err
	}
	if !ok {
		body = "<正文缺失>"
	}
	tags := e.Tags
	if tags == "" {
		tags = "通用"
	}
	fmt.Printf("%s %s hits=%d tags=[%s]\n%s\n", e.Ref, e.Title, e.HitCount, tags, strings.TrimRight(body, "\r\n"))
	return nil
}
