// Package cliops 实现 zb 的本机安装类子命令：install / uninstall / doctor / ui。
//
// install/uninstall 操作 ZCode 配置 ~/.zcode/cli/config.json：读-改-写合并
// （真实文件含 plugins 等其他顶层键，禁整文件重造），原子写=临时文件+rename。
// hooks 形态（diagnosing-skills 实测口径）：
//
//	"hooks": {"enabled":true,"timeoutMs":3000,"events":{"SessionStart":[
//	  {"hooks":[{"type":"process","command":<exe>,"args":[...],"timeoutMs":5000}]}
//	]}}
//
// type:process 只接受 command/args/timeoutMs 三字段，多余字段不写。
package cliops

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"zb/internal/guard"
	"zb/internal/mcpbridge"
)

// ConfigPath 返回 <home>/.zcode/cli/config.json。
func ConfigPath(home string) string {
	return filepath.Join(home, ".zcode", "cli", "config.json")
}

// PortFilePath 返回 <home>/.zcode/zb.port（serve 写、doctor/ui 读，共用约定）。
func PortFilePath(home string) string {
	return filepath.Join(home, ".zcode", "zb.port")
}

// hookTimeoutMs 是单 hook 超时（inject 是短进程，fail-open 不阻会话；
// 5000=冷缓存首次拉起 SQLite 的余量，官方缺省 60000 过宽）。
// 2027-01-01 5s→8s：12-29~01-01 的 config hook 超时（Pre/Post/Stop/UP）
// 失败时长中位 5.2~5.3s 紧贴 5s 被杀，且慢事件覆盖 Edit/Write/TodoWrite
// 等无 DB 等待路径——机器卡顿几分钟内会把整链推迟数秒；8s 给卡顿留余量，
// 内部预算由 HookTimeout() 自动推导（stopProbeBudget=7.2s）。
const hookTimeoutMs = 8000

// HookTimeout 单 hook 注册超时（hookTimeoutMs 的 Duration 形态），导出给
// hook 进程壳推导链内预算（Stop 链 stopProbeBudget，2026-11-26）。实际
// 生效值核验（zcode.cjs resolveHookTimeoutMs）：条目 timeoutMs 优先，缺省
// 才回落 hooks.timeoutMs——本工具注册的条目全部显式写本值。
func HookTimeout() time.Duration { return hookTimeoutMs * time.Millisecond }

// HookArgs 构造 inject hook 的 args（data 绝对路径；${ZCODE_PROJECT_DIR}
// 由 ZCode 在 command/args 展开后传入，inject 靠它做 profile 检测）。
func HookArgs(dataDir string) []any {
	return []any{"inject", "--data", dataDir, "--dir", "${ZCODE_PROJECT_DIR}"}
}

// GuardArgs 构造 PreToolUse 围栏 hook 的 args（--data 仅拼保护名单提示
// 文案与留痕路径不打开库；--dir=白名单基准，同 inject 的展开机制）。
// --session=S1 根锚定键：变量名用 ${CLAUDE_SESSION_ID}（官方文档
// diagnosing-hooks 明确列出；ZCODE_SESSION_ID 未在文档出现，不赌）。
func GuardArgs(dataDir string) []any {
	return []any{"guard", "--data", dataDir, "--dir", "${ZCODE_PROJECT_DIR}",
		"--session", "${CLAUDE_SESSION_ID}"}
}

// HintArgs 构造 PostToolUse 恰时注入 hook 的 args（A8）。无 --dir：签名
// 匹配与项目根无关（留痕 project 字段取 payload.cwd），少一个模板展开
// 依赖面（ZCODE_PROJECT_DIR 未注入的调用路径也活）。
func HintArgs(dataDir string) []any {
	return []any{"hint", "--data", dataDir}
}

// SteerArgs 构造 UserPromptSubmit 防重拦截 hook 的 args（2026-10-18 排水
// 防重）。无 --data：读的是 ZCode db（~/.zcode/cli/db/db.sqlite）非数据根，
// 与 PostToolUse steer 挂点同参口径。UserPromptSubmit 上本 exe 仅此一个挂点
// （缓存提醒 stale 与上下文守卫 ctxguard 已于 2026-11-26 退役，存量注册由
// removeRetiredPromptHooks 清理）。
func SteerArgs() []any {
	return []any{"steer"}
}

// PostToolArgs 构造 PostToolUse 五合一 hook 的 args（2026-11-02 hint+steer+
// stale 三合一起步，2026-12-02/12-10 并入双派提醒/敏感面提醒）：五源单进程
// 顺序执行（每工具调用 3×125ms 孵化 → 1×125ms）。--data 口径与 HintArgs 同
// （db 目录，规则文件与去重状态在其父=数据根）。无 matcher：全工具触发，
// 各源在 posttool 内部自判命中（hint 的原 matcher 产出面之外多孵化的进程
// 是 3→1 合并净收益的换价）。
func PostToolArgs(dataDir string) []any {
	return []any{"posttool", "--data", dataDir}
}

// HookStopArgs 构造 Stop 事件自动续接点 hook 的 args（2026-11-04）。无
// --data/--dir：cwd 取自 Stop stdin payload，判定只读 task/ 与 git，不
// 打开库；--dir 的模板展开依赖也省掉（少一个失败面）。
func HookStopArgs() []any {
	return []any{"hook-stop"}
}

// guardMatcher 是 PreToolUse 组的 matcher：大小写敏感正则对工具名 test，
// 形态=锚定负向预查（名单内不匹配=不孵化 guard 进程，其余全匹配照旧
// 设防——mcp__*/未知新工具默认仍设防是负向排除的天然性质）。名单=11 个
// 内置只读/无判定面工具：guard 对每次工具调用孵化 ~100ms 级，Read 类快
// 工具相对开销大（2026-11-26 批次 E 用户定案排除）。
// 名单取证依据：三拦截器只绑 Agent(R-dispatch/R-reviewer-mag)/Write(R-plan)/
// Bash(R-diff)（cmd/zb/main.go 三拦截器分流块，guardRun 直调）；名单内置 9 工具
// 在 guard 内仅 allowOut+IsInteractiveTool 静默逻辑（防御纵深保留不删），
// 无命令/路径/prompt 判定面。别名 Task↔Agent、Write/Edit←ApplyPatch 由
// ZCode 引擎归一，均不在名单=照旧触发。
// 维护点：新增内置只读工具时同步更新本常量括号组与 GuardMatcherExclusions
// （verifyGuardMatcher 断言两者逐字同步）。拼接多行书写、值恒单行（正则值
// 内禁换行——引擎正则里换行是字面字符，多行值会改语义）。平台注意：matcher
// 真实消费方=ZCode 引擎（JS RegExp，负向预查合法，禁为迁就 Go 改形态）；
// Go RE2 不支持 `(?!`——写前自证不走 Go regexp.Compile 直接编译本值，走
// verifyGuardMatcher（壳模板形态校验+名单逐项标识符白名单+重构等值，见
// matcher_audit.go）。
const guardMatcher = guardMatcherShellPrefix +
	"Read|Glob|Grep|WebFetch|WebSearch|TodoRead|" + // 内置只读快工具
	"mcp__zb__grep|mcp__zb__glob|" + // zb MCP 只读检索（2026-11-28）
	"EnterPlanMode|ExitPlanMode|AskUserQuestion" + // 交互/计划模式确认类
	guardMatcherShellSuffix

// GuardMatcherExclusions 是 guardMatcher 负向预查的排除名单（doctor 对账
// 与单测共用单源；与常量括号组必须逐字同步，见上）。
var GuardMatcherExclusions = []string{
	"Read", "Glob", "Grep", "WebFetch", "WebSearch", "TodoRead",
	"mcp__zb__grep", "mcp__zb__glob",
	"EnterPlanMode", "ExitPlanMode", "AskUserQuestion",
}

// samePath 报告两条路径是否指向同一文件（Windows 盘符/大小写不敏感；
// 与 internal/inject 同名先例同思路，但本包自持实现，不跨包耦合）。
func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// isZbExeBase 判断 basename 是否是本工具的 exe 名（Windows 大小写不敏感；
// 非 Windows 二进制无 .exe 后缀且文件名大小写敏感）。必须覆盖 scripts/build.*
// 三平台产物名全集（zb/zb.exe/zb-darwin-arm64/zb-darwin-amd64）：Mac 部署位
// 惯用带平台后缀名，只认裸名则旧路径注册永远清不掉（2026-11-20 Mac 双注册
// 五事件残留实测，isStaleZbCommand 漏判致 install 清理不触发）。
func isZbExeBase(base string) bool {
	switch base {
	case "zb", "zb-darwin-arm64", "zb-darwin-amd64":
		return true
	}
	return strings.EqualFold(base, "zb.exe")
}

// isStaleZbCommand 报告 command 是否指向"另一个 zb"：basename 是本工具
// exe 名但路径不等值于当前 exePath（exe 迁移后残留注册，会造成双注入）。
func isStaleZbCommand(command, exePath string) bool {
	if !isZbExeBase(filepath.Base(command)) {
		return false
	}
	return !samePath(command, exePath)
}

// cmdString 提取 command 字段的字符串值；缺失或非字符串返回空串
// （空串与任何绝对 exe 路径不等值，后续判定安全落到 false）。
func cmdString(v any) string {
	s, _ := v.(string)
	return s
}

// InstallReport 汇总一次 install 的动作（CLI 打印摘要用）。
type InstallReport struct {
	ConfigPath string
	HookState  string // "registered" / "updated" / "exists"
	// PreToolUseState 围栏 hook 的三态（同 HookState 语义）。
	PreToolUseState string
	// PreToolUseDupRemoved 本次 install 收敛掉的重复含本 exe 条目数
	//（同事件多 matcher 组残留双注册的清理观测，2026-11-03）。
	PreToolUseDupRemoved int
	// PostToolUseState posttool 五合一 hook 的三态（2026-11-02 三合一起步，
	// 后并入双派提醒/敏感面提醒；语义同上，原 hint/stale 双挂点并入单条目）。
	PostToolUseState string
	// PostToolUseFailureState 工具失败事件 hook 的三态（2026-11-26；复用
	// posttool 进程，注册形态与 PostToolUse 条目全同）。
	PostToolUseFailureState string
	// UserPromptSubmitSteerState 防重拦截 hook 的三态（steer，语义同上；
	// UserPromptSubmit 上本 exe 的唯一挂点——stale 缓存提醒与 ctxguard 上下文
	// 守卫 2026-11-26 退役）。
	UserPromptSubmitSteerState string
	// RetiredPromptHooksRemoved 本次 install 从 UserPromptSubmit 定点清掉的本
	// exe 已退役挂点条目数（args[0]∈{stale, ctxguard}；0=无存量不触碰）。
	RetiredPromptHooksRemoved int
	// HookStopState Stop 自动续接点 hook 的三态（2026-11-04，语义同上）。
	HookStopState string
	// PostToolUseLegacyRemoved 三合一改造时清掉的本 exe 旧形态条目数
	//（hint matcher 条目/stale --event posttool 条目；已是 posttool 形态的
	// 保留不删，幂等重跑走 exists）。
	PostToolUseLegacyRemoved int
	MCPState                 string // "registered" / "updated" / "exists"
	DataDir                  string
	// HintsSeeded 本次 install 是否新写了含种子 hints 的规则骨架
	//（文件已存在恒 false——首建注入；已存在时走差集补种见 HintsBackfilled）。
	HintsSeeded bool
	// HintsBackfilled 本次 install 按 ID 差集补进已有 guard-rules.json 的
	// 种子 ID（升级幂等补种；差集空为 nil——不写盘）。
	HintsBackfilled []string
	// HintsUpgraded 本次 install 以代码种子为准升级的已存在条目 ID（旧版
	// 签名/文案漂移自愈；enabled 态才升级，disabled 条目不在此列）。
	HintsUpgraded []string
	// HintsRulesBroken 已有 guard-rules.json 损坏（LoadRules 失败）——补种
	// 跳过不覆盖原文件（fail-open），操作面凭此字段知晓补种未发生。
	HintsRulesBroken bool
	// 旧注册清理计数：指向"其他 zb.exe 路径"的残留（exe 迁移后防双注入）。
	RemovedStaleHooks   int
	RemovedStaleServers int
	// BridgeRefreshed 本次 install 刷新的桥接条目数（command 刷成当前 exe
	// 路径，必须先于旧注册清理；见 refreshBridgeEntries）。
	BridgeRefreshed int
}

// Install 幂等注册 hook 与 MCP：①hooks.enabled=true + SessionStart 注入
// 本 exe 的 inject hook（command 等值于本 exe 则按需更新 args，不重复追加）
// ②mcp.servers.zb 指向本 exe（已注册且全同则跳过）③清理指向其他 zb.exe
// 路径的旧 hook/MCP 注册（exe 迁移残留，见 RemovedStale*）④其余顶层键
// 原样保留。
// InstallOpts 可选行为开关（零值=默认全开，向后兼容既有调用点）。
type InstallOpts struct {
	// NoHookStop 不注册 Stop 自动续接点 hook，并移除本 exe 已有的该注册。
	// 2026-11-04：观测期或多会话并行时可能不想要「每次提交触发一次续跑
	// 要求写 checkpoint」。CLI 侧为 install --no-hook-stop。
	NoHookStop bool
}

func Install(home, exePath, dataDir string) (*InstallReport, error) {
	return InstallWith(home, exePath, dataDir, InstallOpts{})
}

func InstallWith(home, exePath, dataDir string, opts InstallOpts) (*InstallReport, error) {
	if !filepath.IsAbs(exePath) {
		return nil, fmt.Errorf("exe 路径必须绝对：%s", exePath)
	}
	if !filepath.IsAbs(dataDir) {
		return nil, fmt.Errorf("data 路径必须绝对：%s", dataDir)
	}
	// guardMatcher 写前自证（2026-11-26 批次 E 领域致命项）：非法正则=
	// ZCode 引擎对 matcher 静默永不匹配=围栏全瞎。宁可炸在 install，不许
	// 静默写坏 matcher（Go RE2 不支持 lookahead，自证走单源重构+剥壳编译）。
	if err := verifyGuardMatcher(); err != nil {
		panic("cliops: guardMatcher 自证失败，拒绝写入 config（围栏将全瞎）: " + err.Error())
	}
	path := ConfigPath(home)
	cfg, _, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	rep := &InstallReport{ConfigPath: path, DataDir: dataDir}

	hooks := mapField(cfg, "hooks")
	hooks["enabled"] = true
	if _, ok := hooks["timeoutMs"]; !ok {
		// 数字一律 float64：与 json.Unmarshal 读回的动态类型一致，
		// 保证 hookEqual 的 interface 比较在"写→读→比"环上幂等。
		hooks["timeoutMs"] = float64(3000) // 缺省总超时；用户已设值不覆盖
	}
	events := mapField(hooks, "events")
	// 先清旧再注册：迁移场景（如 F 盘→E 盘）下旧路径注册先移除，
	// upsert 便落到"registered"新条目，最终配置单源指向当前 exe。
	rep.RemovedStaleHooks = removeStaleEventHooks(events, "SessionStart", exePath)
	rep.HookState = upsertSessionStartHook(events, exePath, HookArgs(dataDir))
	// PreToolUse 围栏同口径：只清本事件键（PreToolUse）内指向旧
	// zb.exe 路径的残留，再 upsert matcher 组。upsert 只原位更新首个含本
	// exe 条目的组——matcher 变更（如 2026-11-03 加 Agent）靠 allMine 归位
	// 单组安全，但历史版本/手工配置留下的多组含本 exe 条目会双注册双 deny
	//（领域致命项 1），先收敛到单组再 upsert。
	rep.RemovedStaleHooks += removeStaleEventHooks(events, "PreToolUse", exePath)
	rep.PreToolUseDupRemoved = collapseOwnMatcherGroups(events, "PreToolUse", exePath)
	rep.PreToolUseState = upsertMatcherEventHook(events, "PreToolUse", guardMatcher, exePath, GuardArgs(dataDir))
	// PostToolUse 五合一（2026-11-02 hint+steer+stale 三合一起步，2026-12-02/
	// 12-10 并入双派提醒/敏感面提醒）：五源合并为单进程单条目（每工具调用
	// 3×125ms 孵化 → 1×125ms）。旧形态清理两步：removeStaleEventHooks 清指向
	// 其他 zb 路径的迁移残留；removePostToolLegacyHooks 清本 exe 的旧三形态
	// 条目（保留恰为 posttool 形态者，幂等重跑落 exists 不重建）。
	rep.RemovedStaleHooks += removeStaleEventHooks(events, "PostToolUse", exePath)
	rep.PostToolUseLegacyRemoved = removePostToolLegacyHooks(events, "PostToolUse", exePath, PostToolArgs(dataDir))
	// 单条无 matcher 条目（对每类工具触发，内部各源自判命中），按
	// command+args 幂等（upsertEventHook 按 command 匹配——此处同事件已
	// 无第二挂点，两者等价，选与形态对应的 Args 版本）。
	rep.PostToolUseState = upsertEventHookArgs(events, "PostToolUse", exePath, PostToolArgs(dataDir))
	// PostToolUseFailure（2026-11-26）：工具失败时 ZCode 只发本事件、不发
	// PostToolUse（zcode.cjs 执行器：throw 与 isError 结果两种失败形态都走
	// PostToolUseFailure 分支）——未注册则失败面零恰时提示（Edit 的
	// 「modified since read」类错误实测盲区）。与 PostToolUse 同 command/
	// args/timeout、同无 matcher（失败边沿的 matcher 取值同为工具名）；
	// posttool 内部按 hook_event_name 分流。旧安装重跑 install 即补上。
	rep.RemovedStaleHooks += removeStaleEventHooks(events, "PostToolUseFailure", exePath)
	rep.PostToolUseFailureState = upsertEventHookArgs(events, "PostToolUseFailure", exePath, PostToolArgs(dataDir))
	// UserPromptSubmit：本 exe 仅剩 steer 防重拦截（2026-10-18 排水防重）一个
	// 挂点，无 matcher 组（对每条用户消息生效），按 command+子命令幂等。
	// 缓存提醒 stale 与上下文守卫 ctxguard（2026-11-26 退役）的存量注册先于
	// upsert 定点清理：不清则用户重启 ZCode 前每次提交多孵化空壳进程，且
	// doctor 报「退役挂点残留」。清理只认本 exe 条目——其他 zb 路径的残留由
	// 上一步 removeStaleEventHooks 管，两路计数互不重叠。
	rep.RemovedStaleHooks += removeStaleEventHooks(events, "UserPromptSubmit", exePath)
	rep.RetiredPromptHooksRemoved = removeRetiredPromptHooks(events, "UserPromptSubmit", exePath)
	rep.UserPromptSubmitSteerState = upsertEventHookArgs(events, "UserPromptSubmit", exePath, SteerArgs())
	// Stop hook（2026-11-04 起注册，2026-11-16 行为改版）：末段交付守卫
	// 双门 block 续跑+ledger 缺口提醒；末尾自动采机械态 checkpoint 入库
	// （300s 节流+HEAD 强制，fail-open）；commit 覆盖检查（挂链提醒）已退役。
	// 无 matcher（Stop 的 matcher
	// 值=回复预览，锚定无意义；省略=全匹配）。先清指向其他 zb.exe 路径的
	// 迁移残留，再按 command+args 幂等 upsert（重跑不重复）。
	rep.RemovedStaleHooks += removeStaleEventHooks(events, "Stop", exePath)
	if opts.NoHookStop {
		// 显式关闭：移除本 exe 的 Stop 注册（幂等；已无则 no-op），状态词
		// 复用 "exists"（未注册态），由 CLI 打印层区分说明。
		if removeEventHook(events, "Stop", exePath) {
			rep.HookStopState = "disabled"
		} else {
			rep.HookStopState = "exists"
		}
	} else {
		rep.HookStopState = upsertEventHookArgs(events, "Stop", exePath, HookStopArgs())
	}
	// hint 种子落地（修复轮 2+幂等补种+签名升级）：注册了 hint hook 但数据根
	// 无规则文件 → hook 每次工具调用空转，首建骨架即含全部种子；文件已存在 →
	// 按 ID 差集补新种子（升级场景 Mac 端旧文件吃到 H-006），并对已存在且
	// enabled 的条目做签名/文案升级（StaleSeedHints——中间版被污染种入后差集
	// 永不自愈的事故闭环）。两路皆空不写盘（字节级零触碰）。ID 已在文件即不
	// 补；disable 态与自定义条目/user_rules 原样保留。dataDir 是 db 目录，规则
	// 文件与其同级=数据根（B2 契约）。坏文件 LoadRules 出错不阻断 install
	//（fail-open：沿用零值+继续语义，坏文件交 CLI 写路径拒覆盖）。
	dataRoot := filepath.Dir(dataDir)
	if !guard.RulesFileExists(dataRoot) {
		if err := guard.SaveRules(dataRoot, guard.RulesFile{Hints: guard.SeedHints()}); err != nil {
			return nil, fmt.Errorf("写入 hint 种子规则骨架 %s: %w", guard.RulesFilePath(dataRoot), err)
		}
		rep.HintsSeeded = true
	} else if rf, lerr := guard.LoadRules(dataRoot); lerr == nil {
		if missing := guard.MissingSeedHints(rf); len(missing) > 0 {
			for _, m := range missing {
				rep.HintsBackfilled = append(rep.HintsBackfilled, m.ID)
			}
			rf.Hints = append(rf.Hints, missing...)
		}
		if stale := guard.StaleSeedHints(rf); len(stale) > 0 {
			idx := make(map[string]int, len(rf.Hints))
			for i := range rf.Hints {
				idx[rf.Hints[i].ID] = i
			}
			for _, s := range stale {
				// stale 取自同一 rf 快照，命中必然成立；防御分支保
				// map 索引零值错写第 0 条的事故面。
				if i, ok := idx[s.ID]; ok {
					rf.Hints[i] = s
					rep.HintsUpgraded = append(rep.HintsUpgraded, s.ID)
				}
			}
		}
		if len(rep.HintsBackfilled) > 0 || len(rep.HintsUpgraded) > 0 {
			touched := append(append([]string{}, rep.HintsBackfilled...), rep.HintsUpgraded...)
			// 单一写入口契约：补种/升级复用 SaveRules 原子写，禁另写文件写法。
			if err := guard.SaveRules(dataRoot, rf); err != nil {
				return nil, fmt.Errorf("补种/升级 hint 种子 %s 到 %s: %w", strings.Join(touched, ","), guard.RulesFilePath(dataRoot), err)
			}
		}
	} else {
		// fail-open：坏文件不覆盖不阻断，仅置观测位（打印面见 cmdInstall）。
		rep.HintsRulesBroken = true
	}

	mcp := mapField(cfg, "mcp")
	servers := mapField(mcp, "servers")
	// 桥接条目刷新必须先于旧注册清理（2026-12-09）：exe 迁移后桥接条目
	// 的 command 仍指旧路径，removeStaleMCPServers 会把它当旧注册删掉；
	// 先刷成当前 exe 路径即保住条目（幂等：同路径不计数）。
	rep.BridgeRefreshed = refreshBridgeEntries(servers, exePath)
	rep.RemovedStaleServers = removeStaleMCPServers(servers, exePath)
	want := map[string]any{
		"command": exePath,
		"args":    []any{"serve", "--data", dataDir},
	}
	rep.MCPState = upsertMCPServer(servers, "zb", want)
	// MCP 超时补齐（2026-09-29，教训 zcode#367）：客户端对 MCP server 默认
	// timeoutMs=30000，与 serve 侧 run_script/run_exec timeout_ms 上限
	// 600000 不匹配（15 条实证全部 30008~30023ms 死）。缺键才补
	// 620000=上限+20s 余量；用户已自定义（键存在）不覆盖——幂等读改写
	// 纪律。数字一律 float64（与 json 读回动态类型一致，保写→读→比幂等）；
	// 禁塞 want map：upsertMCPServer 的 updated 分支整体覆盖，会连用户
	// 自定义值一起冲掉。upsert 后 servers["zb"] 三态（registered/updated/
	// exists）均为 map[string]any，此处写入必达。
	if zb, ok := servers["zb"].(map[string]any); ok {
		if _, has := zb["timeoutMs"]; !has {
			zb["timeoutMs"] = float64(620000)
		}
	}

	if err := saveConfigAtomic(path, cfg); err != nil {
		return nil, err
	}
	return rep, nil
}

// UninstallReport 汇总一次 uninstall 的动作。
type UninstallReport struct {
	ConfigPath  string
	HookRemoved bool
	// PreToolUseRemoved 围栏 hook 是否被移除。
	PreToolUseRemoved bool
	// PostToolUseRemoved 恰时注入 hook 是否被移除（A8）。
	PostToolUseRemoved bool
	// PostToolUseFailureRemoved 工具失败事件 hook 是否被移除（2026-11-26）。
	PostToolUseFailureRemoved bool
	// UserPromptSubmitRemoved UserPromptSubmit 上本 exe 的 hook 是否被移除
	//（现为 steer 防重拦截；removeEventHook 按 command 匹配，已退役的 stale/
	// ctxguard 存量注册若仍在也一并清除）。
	UserPromptSubmitRemoved bool
	// HookStopRemoved Stop 自动续接点 hook 是否被移除（2026-11-04）。
	HookStopRemoved bool
	MCPRemoved      bool
	// BridgeRestored 本次 uninstall 还原的桥接条目数（ZB_BRIDGE_ORIGINAL →
	// 原 http 条目；等价 detach，含滚动备份）。
	BridgeRestored int
	Existed        bool // config.json 原本是否存在
}

// Uninstall 移除本 exe 的 hook 与 MCP 注册（command 匹配本 exe），其他
// hook/server/顶层键全保留；config.json 不存在时为无操作幂等成功。
func Uninstall(home, exePath string) (*UninstallReport, error) {
	if !filepath.IsAbs(exePath) {
		return nil, fmt.Errorf("exe 路径必须绝对：%s", exePath)
	}
	path := ConfigPath(home)
	cfg, existed, err := loadConfig(path)
	if err != nil {
		return nil, err
	}
	rep := &UninstallReport{ConfigPath: path, Existed: existed}
	if !existed {
		return rep, nil // 无配置=无注册，幂等成功
	}
	// 先找出「桥接形态且 command 指向本 exe」的条目：卸载等价 detach，恢复
	// 成 http 形态（否则用户卸载后 exa 仍是 stdio → zb bridge 进程继续被拉
	// 起）。内容要改动，写前先滚动备份（与 adopt/detach 同口径）。
	var bridged []string
	if mcp, ok := cfg["mcp"].(map[string]any); ok {
		if servers, ok := mcp["servers"].(map[string]any); ok {
			for name, v := range servers {
				entry, ok := v.(map[string]any)
				if ok && mcpbridge.IsBridged(entry) && samePath(cmdString(entry["command"]), exePath) {
					bridged = append(bridged, name)
				}
			}
		}
	}
	if len(bridged) > 0 {
		if err := backupConfigRolling(path); err != nil {
			return nil, err
		}
	}
	if hooks, ok := cfg["hooks"].(map[string]any); ok {
		if events, ok := hooks["events"].(map[string]any); ok {
			rep.HookRemoved = removeEventHook(events, "SessionStart", exePath)
			rep.PreToolUseRemoved = removeEventHook(events, "PreToolUse", exePath)
			rep.PostToolUseRemoved = removeEventHook(events, "PostToolUse", exePath)
			rep.PostToolUseFailureRemoved = removeEventHook(events, "PostToolUseFailure", exePath)
			rep.UserPromptSubmitRemoved = removeEventHook(events, "UserPromptSubmit", exePath)
			rep.HookStopRemoved = removeEventHook(events, "Stop", exePath)
		}
	}
	if mcp, ok := cfg["mcp"].(map[string]any); ok {
		if servers, ok := mcp["servers"].(map[string]any); ok {
			if old, ok := servers["zb"].(map[string]any); ok && samePath(cmdString(old["command"]), exePath) {
				delete(servers, "zb")
				rep.MCPRemoved = true
			}
			for _, name := range bridged {
				entry, ok := servers[name].(map[string]any)
				if !ok {
					continue
				}
				original, rerr := restoreBridgedEntry(entry)
				if rerr != nil {
					return nil, fmt.Errorf("还原桥接条目 mcp.servers.%s: %w（可从 %s.bridge.bak-* 手工恢复）", name, rerr, path)
				}
				servers[name] = original
				rep.BridgeRestored++
			}
		}
	}
	if !rep.HookRemoved && !rep.PreToolUseRemoved && !rep.PostToolUseRemoved &&
		!rep.PostToolUseFailureRemoved && !rep.UserPromptSubmitRemoved && !rep.HookStopRemoved &&
		!rep.MCPRemoved && rep.BridgeRestored == 0 {
		return rep, nil // 没有自己的注册：不重写文件（保 mtime 稳定）
	}
	if err := saveConfigAtomic(path, cfg); err != nil {
		return nil, err
	}
	return rep, nil
}

// upsertSessionStartHook 在 events.SessionStart 数组中同步本 exe 的 hook：
// 已有 command 等值于 exe 的 hook（samePath，容大小写变体）→ args/timeoutMs
// 不同则原位更新（"updated"），全同跳过（"exists"）；没有 → 追加新 matcher
// 组（"registered"）。其他 hook（别的工具注册的）逐字保留。
func upsertSessionStartHook(events map[string]any, exePath string, args []any) string {
	return upsertEventHook(events, "SessionStart", exePath, args)
}

// upsertEventHook 在 events[eventKey] 数组中同步本 exe 的无 matcher hook
// （组形态 {"hooks":[...]}）。按 command 匹配、不区分子命令——仅适用于该
// 事件下本 exe 只有一个挂点的场景（现仅 SessionStart 注入）；同事件需按
// 子命令区分身份、或须保留用户自定义参数的挂点走 upsertEventHookArgs。
// 幂等三态语义同 upsertMatcherEventHook。
func upsertEventHook(events map[string]any, eventKey, exePath string, args []any) string {
	hook := map[string]any{
		"type": "process", "command": exePath, "args": args, "timeoutMs": float64(hookTimeoutMs),
	}
	groups, _ := events[eventKey].([]any)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			continue
		}
		for i, h := range hs {
			hm, ok := h.(map[string]any)
			if !ok || !samePath(cmdString(hm["command"]), exePath) {
				continue
			}
			if hookEqual(hm, hook) {
				return "exists"
			}
			hs[i] = hook
			return "updated"
		}
	}
	events[eventKey] = append(groups, map[string]any{"hooks": []any{hook}})
	return "registered"
}

// upsertEventHookArgs 在 events[eventKey] 数组中同步本 exe 的指定 args hook，
// 供需按子命令区分身份的挂点（UserPromptSubmit steer、PostToolUse/
// PostToolUseFailure posttool、Stop hook-stop）。匹配键=command（samePath）
// +**子命令（args[0]）**：命中即 "exists" 并保留用户追加的自定义参数；同子
// 命令的重复条目丢弃（2026-11-24 实测教训：逐字比较 args 时，用户给条目追
// 加参数即被判缺失，install 又补一条默认参数副本 → 同一挂点每轮双进程）。
// timeoutMs 归工具：命中条目时同步为当前 hookTimeoutMs（用户 args 原样
// 保留），否则默认超时升级后旧条目会继续按旧值计时（2027-01-01 5s→8s）；
// 改写了 timeoutMs 或丢弃重复条目时返回 "updated" 如实反映改写（未改写
// 才 "exists"）。无匹配 → 追加新组。
func upsertEventHookArgs(events map[string]any, eventKey, exePath string, args []any) string {
	hook := map[string]any{
		"type": "process", "command": exePath, "args": args, "timeoutMs": float64(hookTimeoutMs),
	}
	groups, _ := events[eventKey].([]any)
	kept := make([]any, 0, len(groups))
	found := false
	changed := false
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		keptHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			hm, ok := h.(map[string]any)
			if !ok || !samePath(cmdString(hm["command"]), exePath) {
				keptHooks = append(keptHooks, h)
				continue
			}
			if sameHookSubcommand(hm, args) {
				if found {
					changed = true
					continue // 同子命令重复条目：丢弃（保留首条）
				}
				found = true
				// timeoutMs 归工具（与 upsertEventHook/upsertMatcherEventHook
				// 同口径）；args 归用户原样保留。
				if v, ok := hm["timeoutMs"]; !ok || v != float64(hookTimeoutMs) {
					hm["timeoutMs"] = float64(hookTimeoutMs)
					changed = true
				}
				keptHooks = append(keptHooks, h)
				continue
			}
			keptHooks = append(keptHooks, h)
		}
		if len(keptHooks) == 0 {
			continue // 条目被清空后不留空组
		}
		gm["hooks"] = keptHooks
		kept = append(kept, gm)
	}
	if len(kept) > 0 {
		events[eventKey] = kept
	}
	if found {
		if changed {
			return "updated"
		}
		return "exists"
	}
	events[eventKey] = append(kept, map[string]any{"hooks": []any{hook}})
	return "registered"
}

// sameHookSubcommand 判定已有条目与本工具是否同一 hook 子命令（args[0]
// 相等）。install 只保证子命令存在，不覆盖用户的追加参数——幂等性语义
// 边界：参数归用户，注册归工具。
func sameHookSubcommand(hm map[string]any, args []any) bool {
	have, _ := hm["args"].([]any)
	if len(have) == 0 || len(args) == 0 {
		return false
	}
	a, okA := have[0].(string)
	b, okB := args[0].(string)
	return okA && okB && a == b
}

// retiredPromptSubcommands 已退役的 UserPromptSubmit 挂点子命令（顺序即
// doctor 文案点名顺序）：stale 缓存提醒、ctxguard 上下文守卫（2026-11-26
// 退役；子命令本身在 cmd/zb 保留为静默空壳）。
var retiredPromptSubcommands = []string{"stale", "ctxguard"}

// isRetiredPromptHook 报告 hook 条目是否为「本 exe 的已退役 UserPromptSubmit
// 挂点」：身份判据与 upsertEventHookArgs 同口径——command（samePath）+子
// 命令（args[0]），参数归用户不比对（退役条目带的 --data/--threshold 是旧
// 模板或用户改过的值，不影响身份）。args 缺失、首元非字符串、command 非
// 本 exe 的条目恒 false。
func isRetiredPromptHook(hm map[string]any, exePath string) bool {
	if !samePath(cmdString(hm["command"]), exePath) {
		return false
	}
	sub := hookSubcommand(hm)
	for _, s := range retiredPromptSubcommands {
		if sub == s {
			return true
		}
	}
	return false
}

// removeRetiredPromptHooks 删除 events[eventKey] 中本 exe 的已退役挂点条目
// （isRetiredPromptHook）：他人条目、同 exe 的 steer 等在役条目逐字保留；
// 指向其他 zb 路径的残留归 removeStaleEventHooks，两路互不重叠。组删空移
// 除组、事件删空移除键，与 removeStaleEventHooks 同一压缩口径；removed==0
// 不回写 events（幂等重跑零触碰）。返回删除条数。
func removeRetiredPromptHooks(events map[string]any, eventKey, exePath string) int {
	groups, ok := events[eventKey].([]any)
	if !ok {
		return 0
	}
	removed := 0
	kept := make([]any, 0, len(groups))
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g) // 结构不明的组不动
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		newHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if isRetiredPromptHook(hm, exePath) {
				removed++
				continue
			}
			newHooks = append(newHooks, h)
		}
		if len(newHooks) == 0 {
			continue // 组空=整组移除
		}
		gm["hooks"] = newHooks
		kept = append(kept, gm)
	}
	if removed == 0 {
		return 0
	}
	if len(kept) == 0 {
		delete(events, eventKey)
	} else {
		events[eventKey] = kept
	}
	return removed
}

// upsertMatcherEventHook 在 events[eventKey] 数组中同步本 exe 的带 matcher
// hook（PreToolUse 围栏/PostToolUse 注入共用——A8 起两事件键同构）：组形态
// {"matcher":matcher,"hooks":[...]}（matcher 大小写敏感正则对工具名 test，
// 必须锚定防子串误配）。幂等三态同 upsertSessionStartHook。
// matcher 归位仅当组内 hooks 全部指向本 exe（整组是本工具命名空间）；
// 混合组（还有他人 hook）不动 matcher，只原位更新自家 hook 条目
// （args/timeoutMs），他人条目逐字保留（修复轮 ④）。
func upsertMatcherEventHook(events map[string]any, eventKey, matcher, exePath string, args []any) string {
	hook := map[string]any{
		"type": "process", "command": exePath, "args": args, "timeoutMs": float64(hookTimeoutMs),
	}
	groups, _ := events[eventKey].([]any)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			continue
		}
		allMine := groupAllMine(hs, exePath)
		for i, h := range hs {
			hm, ok := h.(map[string]any)
			if !ok || !samePath(cmdString(hm["command"]), exePath) {
				continue
			}
			if hookEqual(hm, hook) && gm["matcher"] == matcher {
				return "exists"
			}
			hs[i] = hook
			if allMine {
				gm["matcher"] = matcher // 整组归属本工具才归位 matcher
			}
			return "updated"
		}
	}
	events[eventKey] = append(groups, map[string]any{
		"matcher": matcher,
		"hooks":   []any{hook},
	})
	return "registered"
}

// groupAllMine 报告组内全部 hooks 的 command 是否都指向本 exe
// （结构不明的条目视为非本 exe，保守判 false）。
func groupAllMine(hs []any, exePath string) bool {
	for _, h := range hs {
		hm, ok := h.(map[string]any)
		if !ok || !samePath(cmdString(hm["command"]), exePath) {
			return false
		}
	}
	return true
}

// collapseOwnMatcherGroups 收敛同事件下指向本 exe 的重复条目到首个组：
// upsertMatcherEventHook 只原位更新首个含本 exe 条目的组，若历史版本/
// 手工配置在同事件留下多个含本 exe 的组，后续组残留 → 同一工具触发双
// hook 双 deny。首个含本 exe 的组保留为 upsert 归位对象；其后各组剥掉本
// exe 条目（他人条目逐字保留），组空删组。返回移除条目数（0=无重复，
// events 不回写保持幂等零触碰）。
func collapseOwnMatcherGroups(events map[string]any, eventKey, exePath string) int {
	groups, ok := events[eventKey].([]any)
	if !ok {
		return 0
	}
	removed := 0
	seenOwn := false
	kept := make([]any, 0, len(groups))
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g) // 结构不明的组不动
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		hasOwn := false
		for _, h := range hs {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exePath) {
				hasOwn = true
				break
			}
		}
		if hasOwn && !seenOwn {
			seenOwn = true // 首个：upsert 归位对象，整组保留
			kept = append(kept, g)
			continue
		}
		if !hasOwn {
			kept = append(kept, g)
			continue
		}
		// 其后的含本 exe 组：剥本 exe 条目，他人条目逐字保留。
		newHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exePath) {
				removed++
				continue
			}
			newHooks = append(newHooks, h)
		}
		if len(newHooks) > 0 {
			gm["hooks"] = newHooks
			kept = append(kept, g)
		} // 组空=整组移除
	}
	if removed > 0 {
		events[eventKey] = kept
	}
	return removed
}

// removeEventHook 删除 events[eventKey] 中 command 等值于 exe（samePath）
// 的 hook；某 matcher 组删空则整组移除；事件删空则移除该事件键。
// 返回是否发生了删除。
func removeEventHook(events map[string]any, eventKey, exePath string) bool {
	groups, ok := events[eventKey].([]any)
	if !ok {
		return false
	}
	removed := false
	kept := make([]any, 0, len(groups))
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g) // 结构不明的组不动
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		newHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exePath) {
				removed = true
				continue
			}
			newHooks = append(newHooks, h)
		}
		if len(newHooks) == 0 {
			continue // 组空=整组移除
		}
		gm["hooks"] = newHooks
		kept = append(kept, gm)
	}
	if !removed {
		return false
	}
	if len(kept) == 0 {
		delete(events, eventKey)
	} else {
		events[eventKey] = kept
	}
	return true
}

// removeStaleEventHooks 删除 events[eventKey] 中指向"其他 zb.exe 路径"
// 的旧 hook 注册（exe 迁移残留会双注入，教训 4cb04c5）；组删空移除组、
// 事件删空移除键，与 removeEventHook 同一压缩口径。返回删除条数。
func removeStaleEventHooks(events map[string]any, eventKey, exePath string) int {
	groups, ok := events[eventKey].([]any)
	if !ok {
		return 0
	}
	removed := 0
	kept := make([]any, 0, len(groups))
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g) // 结构不明的组不动
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		newHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if isStaleZbCommand(cmdString(hm["command"]), exePath) {
				removed++
				continue
			}
			newHooks = append(newHooks, h)
		}
		if len(newHooks) == 0 {
			continue // 组空=整组移除
		}
		gm["hooks"] = newHooks
		kept = append(kept, gm)
	}
	if removed == 0 {
		return 0
	}
	if len(kept) == 0 {
		delete(events, eventKey)
	} else {
		events[eventKey] = kept
	}
	return removed
}

// removePostToolLegacyHooks 删除 events[eventKey] 中本 exe 的全部旧形态
// 条目（args 与 keep 不同的，如三合一前的 hint matcher 条目、stale --event
// posttool 条目），保留恰为 keep 形态的（幂等重跑走 exists 不重建）。
// 组删空移除组、事件删空移除键，与 removeStaleEventHooks 同一压缩口径。
// removeStaleEventHooks 只清"其他 zb 路径"的迁移残留，清不到本 exe 自己
// 的旧条目——三合一改造的清理靠本函数。返回删除条数。
func removePostToolLegacyHooks(events map[string]any, eventKey, exePath string, keep []any) int {
	groups, ok := events[eventKey].([]any)
	if !ok {
		return 0
	}
	removed := 0
	kept := make([]any, 0, len(groups))
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g) // 结构不明的组不动
			continue
		}
		hs, ok := gm["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		newHooks := make([]any, 0, len(hs))
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if samePath(cmdString(hm["command"]), exePath) && !argsEqual(hm["args"], keep) {
				removed++
				continue
			}
			newHooks = append(newHooks, h)
		}
		if len(newHooks) == 0 {
			continue // 组空=整组移除
		}
		gm["hooks"] = newHooks
		kept = append(kept, gm)
	}
	if removed == 0 {
		return 0
	}
	if len(kept) == 0 {
		delete(events, eventKey)
	} else {
		events[eventKey] = kept
	}
	return removed
}

// removeStaleMCPServers 删除 mcp.servers 中指向"其他 zb.exe 路径"的
// server 条目（含非 "zb" 命名的旧残留 key）；他人 server 不动。
// 指向本 exe 且 args 含 "bridge" 的桥接条目是合法注册，绝不当旧注册删除
// （exe 迁移场景由 InstallWith 先 refreshBridgeEntries 刷 command）。
// 返回删除条数。
func removeStaleMCPServers(servers map[string]any, exePath string) int {
	removed := 0
	for name, v := range servers {
		sm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if mcpbridge.IsBridged(sm) && samePath(cmdString(sm["command"]), exePath) {
			continue
		}
		if isStaleZbCommand(cmdString(sm["command"]), exePath) {
			delete(servers, name)
			removed++
		}
	}
	return removed
}

// upsertMCPServer 同步 servers[name]：不存在→写入（"registered"）；存在且
// command（samePath）/args 全同→跳过（"exists"）；存在但内容不同→覆盖
// （"updated"，zb 键是本工具命名空间，路径迁移后 install 应改写指向新 exe）。
// updated 覆盖前显式搬运 old["timeoutMs"]（2026-09-29 reviewer P1-2）：want
// 是本工具最小注册面，整体覆盖会冲掉用户已设的 server 级超时、再被外层
// 缺键补齐写成 620000——与「已存在不覆盖」矛盾。键存在才搬（缺键场景由
// 外层补默认值）；want 每次 Install 新建，写入无跨调用污染。
func upsertMCPServer(servers map[string]any, name string, want map[string]any) string {
	if old, ok := servers[name].(map[string]any); ok {
		if samePath(cmdString(old["command"]), cmdString(want["command"])) && argsEqual(old["args"], want["args"]) {
			return "exists"
		}
		if v, has := old["timeoutMs"]; has {
			want["timeoutMs"] = v
		}
		servers[name] = want
		return "updated"
	}
	servers[name] = want
	return "registered"
}

// hookEqual 全同判定（command 用 samePath，容注册表里的大小写变体）。
func hookEqual(a, b map[string]any) bool {
	return a["type"] == b["type"] && samePath(cmdString(a["command"]), cmdString(b["command"])) &&
		a["timeoutMs"] == b["timeoutMs"] && argsEqual(a["args"], b["args"])
}

// argsEqual 比较 json 反序列化的 []any（元素 string）与构造的 []any。
func argsEqual(a, b any) bool {
	as, ok := a.([]any)
	if !ok {
		return false
	}
	bs, ok := b.([]any)
	if !ok || len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}

// mapField 取 m[key] 为 JSON 对象（map[string]any）；缺失或类型不符则
// 重建空对象写入（该键归属本工具语义，损坏即重建；其余键不动）。
func mapField(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	v := map[string]any{}
	m[key] = v
	return v
}

// loadConfig 读 config.json；文件不存在返回 (空 map, false, nil)。
// 用 json.Unmarshal 到 map[string]any 而非具体 struct：顶层键集合开放
// （plugins 等），读-改-写必须逐键保留。
func loadConfig(path string) (map[string]any, bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读 %s: %w", path, err)
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, false, fmt.Errorf("%s 非法 JSON: %w", path, err)
	}
	return cfg, true, nil
}

// saveConfigAtomic 原子写：同目录临时文件写全量 → fsync → rename 覆盖。
// 2 空格缩进（人可读 diff）；SetEscapeHTML(false) 保持 &/<> 原样
// （等价 Python ensure_ascii=False 的可读形态，中文字符 Go 默认不转义）。
func saveConfigAtomic(path string, cfg map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建配置目录: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // rename 成功后是空操作；失败路径兜底清理
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		f.Close()
		return fmt.Errorf("序列化配置: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("fsync 临时文件: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("原子替换 %s: %w", path, err)
	}
	return nil
}
