// doctor.go：zb doctor 体检（hook 注册 / 围栏注册 / MCP / 库 / changelog
// 尾行 / serve health / token 文件 / 全局 task 目录遗留 / 子代理 exa 引用
// 漂移 / 注入面体积 / 记忆索引体积 / hook 挂点完整性 / Stop hook 超时 /
// 默认端口占用），输出 PASS/FAIL/SKIP 与总结；exit 0=全 PASS。
package cliops

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"zb/internal/httpapi"
	"zb/internal/mcpbridge"
	"zb/internal/store"
)

// 检查项状态。
const (
	StatusPass = "PASS"
	StatusFail = "FAIL"
	StatusSkip = "SKIP"
	// StatusWarn 是非阻断预警（体积体检回归线等）：Counts 里与 SKIP 同归
	// 非阻断档计数、不计入 ExitCode（exit 0/1 语义不变，部署脚本无感）。
	StatusWarn = "WARN"
)

// CheckItem 是单项检查结果。
type CheckItem struct {
	Name   string
	Status string
	Detail string
}

// DoctorReport 是一次 doctor 的全量结果。
type DoctorReport struct {
	Items []CheckItem
}

func (r *DoctorReport) add(name, status, detail string) {
	r.Items = append(r.Items, CheckItem{Name: name, Status: status, Detail: detail})
}

// Counts 返回 (pass, fail, skip)。
func (r *DoctorReport) Counts() (pass, fail, skip int) {
	for _, it := range r.Items {
		switch it.Status {
		case StatusPass:
			pass++
		case StatusFail:
			fail++
		default:
			skip++
		}
	}
	return
}

// ExitCode：全 PASS（SKIP 不计）= 0，任一 FAIL = 1。
func (r *DoctorReport) ExitCode() int {
	_, fail, _ := r.Counts()
	if fail > 0 {
		return 1
	}
	return 0
}

// Lines 渲染可读输出（CLI 打印用）。
func (r *DoctorReport) Lines() []string {
	out := make([]string, 0, len(r.Items)+1)
	for _, it := range r.Items {
		line := fmt.Sprintf("%s %s: %s", it.Status, it.Name, it.Detail)
		out = append(out, line)
	}
	pass, fail, skip := r.Counts()
	out = append(out, fmt.Sprintf("总结: %d PASS / %d FAIL / %d SKIP", pass, fail, skip))
	return out
}

// Doctor 依序执行各项检查（清单见文件头），全程只读——不写任何状态（读
// 文件、开库、HTTP GET 探测；默认端口探测仅瞬时试绑，绑上即关）。
// home=假根/真 home，dataDir=库目录，exePath=本 exe
// 绝对路径（hook/MCP 归属判据），portFileHome 同 home（端口文件路径约定）。
func Doctor(home, dataDir, exePath string) *DoctorReport {
	r := &DoctorReport{}
	cfgPath := ConfigPath(home)
	cfg, existed, err := loadConfig(cfgPath)
	if err != nil {
		r.add("config.json", StatusFail, err.Error())
		cfg = nil
	}

	// ① hook 注册：enabled + SessionStart 指向本 exe。
	hookOK := cfg != nil && HookRegistered(cfg, exePath)
	switch {
	case cfg == nil:
		r.add("hook 注册", StatusFail, fmt.Sprintf("config.json 不可读（%s）", cfgPath))
	case !existed:
		r.add("hook 注册", StatusFail, "config.json 不存在（先 zb install）")
	case !hookOK:
		r.add("hook 注册", StatusFail,
			"hooks.enabled 或 SessionStart 中本 exe 的 inject hook 缺失（zb install 修复）")
	default:
		r.add("hook 注册", StatusPass, fmt.Sprintf("SessionStart → %s inject", exePath))
	}

	// ②' 围栏+注入双注册（第 7 检查面，修复轮 ③：安全设施静默失效自查；
	// A8 扩为两项子检——PreToolUse guard 与 PostToolUse hint 都 PASS 才本项
	// PASS，失败文案区分缺哪侧，提示均指向 zb install 修复）。
	preOK := cfg != nil && PreToolUseRegistered(cfg, exePath)
	postOK := cfg != nil && PostToolUseRegistered(cfg, exePath)
	switch {
	case cfg == nil:
		r.add("围栏注册", StatusFail, fmt.Sprintf("config.json 不可读（%s）", cfgPath))
	case !existed:
		r.add("围栏注册", StatusFail, "config.json 不存在（先 zb install）")
	case !preOK && !postOK:
		r.add("围栏注册", StatusFail,
			"PreToolUse 与 PostToolUse 均缺少本 exe 的注册（围栏+恰时注入双失效；zb install 修复）")
	case !preOK:
		r.add("围栏注册", StatusFail,
			"PreToolUse 缺少本 exe 的 guard 围栏（matcher "+guardMatcher+" 组；zb install 修复）")
	case !postOK:
		r.add("围栏注册", StatusFail,
			"PostToolUse 缺少本 exe 的 posttool 五合一 hook（hint 恰时注入+steer 插话+漂移警示+双派提醒+敏感面提醒合并单条目；zb install 修复）")
	default:
		r.add("围栏注册", StatusPass, fmt.Sprintf("PreToolUse %s → %s guard；PostToolUse → %s posttool（五合一）",
			guardMatcher, exePath, exePath))
	}

	// ②'' 围栏 matcher 对账（2026-11-26 批次 E）：guardMatcher 是锚定负向
	// 预查正则（JS RegExp 形态，Go RE2 无法直接编译），非法正则=ZCode 引擎
	// 静默永不匹配=围栏全瞎——install 写前自证之外的 doctor 双闸（常量单源
	// 自证+config 实际值的合法性保守校验与一致性）。
	switch {
	case cfg == nil || !existed:
		r.add("围栏 matcher", StatusSkip, "config.json 不可读/不存在（先 zb install）")
	default:
		if err := verifyGuardMatcher(); err != nil {
			r.add("围栏 matcher", StatusFail, "guardMatcher 常量自证失败（代码级致命）: "+err.Error())
			break
		}
		cur, found := ownMatcherValue(cfg, exePath)
		if !found {
			r.add("围栏 matcher", StatusSkip, "config 无本 exe 的 PreToolUse 注册（先 zb install；围栏注册项同步 FAIL）")
			break
		}
		if cur != guardMatcher {
			if err := matcherLegality(cur); err != nil {
				r.add("围栏 matcher", StatusFail, fmt.Sprintf(
					"已注册 matcher 疑似非法正则（引擎静默永不匹配=围栏全瞎；zb install 修复）: %q: %v", cur, err))
				break
			}
			r.add("围栏 matcher", StatusFail, fmt.Sprintf(
				"已注册 matcher 与常量漂移：config=%q 常量=%q（zb install 原位归位）", cur, guardMatcher))
			break
		}
		r.add("围栏 matcher", StatusPass, fmt.Sprintf(
			"与常量一致；排除只读工具 %d 名免孵化 guard 进程", len(GuardMatcherExclusions)))
	}

	// ②''' 历史工具名对账（2026-11-26 批次 E；只读 ZCode db，fail-open）：
	// tool_usage 历史 distinct tool_name 三问——名单命中=这些调用今后不再
	// 孵化 guard 进程（命中分布）；名单外未覆盖（被 matcher 跳过但不在官方
	// 名单）应为空集，非空=matcher 排除面>名单漂移=FAIL。db 打不开/查询
	// 失败=SKIP 不 FAIL（对账是增强非门槛）。Go RE2 无法直接编译负向预查，
	// 有效排除集由 matcherValidExclusions 剥壳提取（同构漂移也能捕获）。
	usage, acctErr := zcodeToolUsageNames(filepath.Join(home, ".zcode", "cli", "db", "db.sqlite"))
	if acctErr != nil {
		r.add("matcher 对账", StatusSkip, fmt.Sprintf("ZCode db 不可读（%v；fail-open 不阻断）", acctErr))
	} else {
		if err := verifyGuardMatcher(); err != nil {
			r.add("matcher 对账", StatusFail, "guardMatcher 常量自证失败（代码级致命）: "+err.Error())
		} else {
			official := officialExclusionSet()
			valid := official
			if cfg != nil {
				if cur, found := ownMatcherValue(cfg, exePath); found {
					valid = matcherValidExclusions(cur)
				}
			}
			skipped, uncovered := auditMatcherNames(usage, official, valid)
			if len(uncovered) > 0 {
				r.add("matcher 对账", StatusFail, fmt.Sprintf(
					"名单外未覆盖 %d 名（被 matcher 跳过但不在官方名单=排除面>名单漂移）: %s",
					len(uncovered), strings.Join(uncovered, ", ")))
			} else {
				r.add("matcher 对账", StatusPass, fmt.Sprintf(
					"历史 distinct=%d；名单命中（今后免孵化）: %s；名单外未覆盖=0",
					len(usage), formatNameCounts(skipped, usage)))
			}
		}
	}

	// ② MCP zb 注册。
	mcpOK := cfg != nil && MCPRegistered(cfg, exePath)
	switch {
	case cfg == nil || !existed:
		r.add("MCP 注册", StatusFail, "config.json 不可读/不存在（先 zb install）")
	case !mcpOK:
		r.add("MCP 注册", StatusFail, "mcp.servers.zb 未指向本 exe（zb install 修复）")
	default:
		r.add("MCP 注册", StatusPass, fmt.Sprintf("mcp.servers.zb → %s serve", exePath))
	}

	// ②' 桥接入口（2026-12-09）：mcp.servers 里的桥接条目逐个核对 env 能否
	// 解析、command 指向的 exe 是否存在、缓存年龄。未 adopt=SKIP（不是错）；
	// 解析失败/exe 缺失=FAIL（症状与会话缺 exa 相同，必须显式暴露）。
	r.addCheckBridge(cfg, existed, dataDir)

	// ③ 库可开 + entry 计数（无库文件=FAIL 提示 import；Open 只对已有库无副作用）。
	indexPath := filepath.Join(dataDir, store.IndexDBFile)
	if _, err := os.Stat(indexPath); os.IsNotExist(err) {
		r.add("双库", StatusFail, fmt.Sprintf(
			"%s 不存在（先 zb import-lessons/import-knowledge；旧数据在 exe 同级 data/ 时用 zb migrate-data --from <旧目录> 迁移到新默认数据根）", indexPath))
	} else if s, err := store.Open(dataDir); err != nil {
		r.add("双库", StatusFail, fmt.Sprintf("打开失败: %v", err))
	} else {
		counts, err := s.CountEntries()
		if err != nil {
			r.add("双库", StatusFail, fmt.Sprintf("entry 计数失败: %v", err))
		} else {
			lesson, kb := 0, 0
			for _, n := range counts[store.KindLesson] {
				lesson += n
			}
			for _, n := range counts[store.KindKnowledge] {
				kb += n
			}
			r.add("双库", StatusPass, fmt.Sprintf("可开，lessons=%d knowledge=%d", lesson, kb))
		}
		s.Close()
	}

	// ④ changelog 尾行合法 JSON（file:行级完整性，event-sourcing 权威源）。
	logPath := filepath.Join(dataDir, "changelog.jsonl")
	if tail, err := lastNonEmptyLine(logPath); err != nil {
		r.add("changelog 尾行", StatusFail, fmt.Sprintf("读失败: %v", err))
	} else if tail == "" {
		r.add("changelog 尾行", StatusSkip, "changelog.jsonl 为空（尚无写入）")
	} else if !json.Valid([]byte(tail)) {
		r.add("changelog 尾行", StatusFail,
			"尾行非法 JSON（截断/损坏）：人工删除坏尾行后 zb rebuild 全量重建（含 add/update/retire 全事件；旧库自动留 .bak-<ts>，changelog 未修好前 rebuild 会拒绝执行、不动现有库）")
	} else {
		r.add("changelog 尾行", StatusPass, "合法 JSON")
	}

	// ⑤ 端口文件存在时探测 serve health（2s 超时）。
	portFile := PortFilePath(home)
	addr, err := readPortFileAddr(portFile)
	switch {
	case os.IsNotExist(err):
		r.add("serve health", StatusSkip, "端口文件不存在（serve 未运行；ZCode 启动后自动拉起，或 zb ui 临时拉起）")
	case err != nil:
		r.add("serve health", StatusFail, fmt.Sprintf("读端口文件失败: %v", err))
	case !healthOK(addr, 2*time.Second):
		// 已知偏严项（AGENTS.md 关键决策 7）：serve 由 ZCode 启动拉起，
		// 未运行不阻塞 lessons 注入/MCP 之外的使用；保持 FAIL 仅为提醒
		// UI 不可达，exit 1 语义不变（部署脚本已容忍该退出码）。
		r.add("serve health", StatusFail,
			fmt.Sprintf("%s 无响应（serve 已退出；ZCode 启动后自动拉起，或 zb ui 临时拉起。已知偏严项：serve 未运行不阻塞日常使用，详见 AGENTS.md）", addr))
	default:
		r.add("serve health", StatusPass, fmt.Sprintf("%s 存活", addr))
	}

	// ⑥ zb.token 文件（与端口文件同目录；端口文件无=serve 未起，联动跳过）。
	tokenPath := httpapi.TokenPath(portFile)
	if _, err := os.Stat(portFile); os.IsNotExist(err) {
		r.add("token 文件", StatusSkip, "端口文件不存在，token 未生成（serve 启动时写）")
	} else if _, err := os.Stat(tokenPath); err != nil {
		r.add("token 文件", StatusFail, fmt.Sprintf("%s 不存在（serve 启动时写）", tokenPath))
	} else {
		r.add("token 文件", StatusPass, tokenPath)
	}

	// ⑥' hook 挂点完整性（UserPromptSubmit steer + Stop + PostToolUseFailure）：
	// ①/围栏注册只核对 inject/guard/PostToolUse 的 posttool，其余挂点此前
	// 缺失/重复注册无任何自查面（缺=防重拦截/自动续接/工具失败恰时提示静默
	// 失效；重复=每次触发多进程/双拦截）。
	r.addCheckHookMounts(cfg, existed, dataDir, exePath)
	// ⑥' 的反向面——退役挂点残留（2026-11-26 缓存提醒/上下文守卫退役）：挂
	// 点完整性只核对「该在的在且不重复」，对「不该在的还在」视而不见；旧 exe
	// 留下的 stale/ctxguard 条目未清理=每次用户提交多孵化空壳进程，专项点名。
	r.addCheckRetiredPromptHooks(cfg, exePath)

	// ⑥'' Stop hook 注册超时：Stop 链内部预算（cmd/zb hookstop 的
	// stopProbeBudget）由 cliops.HookTimeout() 推导，而 install 对已存在的
	// Stop 条目不改写 timeoutMs——手改过或旧版注册值偏小时内部预算大于
	// 外部超时，Stop 输出会被 ZCode 按注册超时丢弃。核对指向本 exe 的
	// hook-stop 条目生效超时 ≥ HookTimeout()。
	r.addCheckStopHookTimeout(cfg, existed, exePath)

	// ⑥''' 默认端口 7900 占用态：serve 的 leader 口被非 zb 进程占用时，所有
	// zb serve 实例永久降级 MCP-only（Web UI/状态条/调度全不可用，端口文件
	// 里只剩上一个 leader 的陈旧地址）——端口可连接但 health 不是 zb 的
	// →FAIL；空闲/zb 监听→PASS；无法判定→SKIP（fail-open）。独立于端口
	// 文件（被占时没有可信的端口文件）。探测经 defaultPortProbe 注入。
	portItem := fmt.Sprintf("默认端口 %d", httpapi.DefaultPort)
	state, detail := defaultPortProbe(defaultPortAddr)
	switch state {
	case portFree:
		r.add(portItem, StatusPass, "空闲（无进程监听；serve 未运行时 ZCode 启动后自动拉起）")
	case portZB:
		r.add(portItem, StatusPass, detail)
	case portForeign:
		r.add(portItem, StatusFail, fmt.Sprintf(
			"被非 zb 进程占用（%s）——zb serve 只能降级为仅 MCP（Web UI/状态条/定时调度不可用）；排查占用进程：%s",
			detail, portOwnerHint(runtime.GOOS)))
	default:
		r.add(portItem, StatusSkip, "无法判定占用者: "+detail)
	}

	// ⑦ 全局 task 目录遗留（第 8 检查面）：旧默认 ~/.zcode/task/*.md 有
	// 存量→SKIP+历史遗留提示（拆分工具已退役，清理是移动用户文件，须用户
	// 裁决，禁 FAIL 阻断——FAIL 语义保留给注册/库健康；Counts 的 default
	// 归 skip，零状态机改动）。空/不存在→PASS。
	taskDir := filepath.Join(home, ".zcode", "task")
	switch n, err := countTaskMD(taskDir); {
	case err != nil:
		r.add("全局 task 目录", StatusSkip, fmt.Sprintf("读取失败（fail-open）: %v", err))
	case n > 0:
		r.add("全局 task 目录", StatusSkip, fmt.Sprintf(
			"检测到 %d 个全局 task 文件（历史遗留：拆分工具已退役），可手动归档清理", n))
	default:
		r.add("全局 task 目录", StatusPass, "无遗留全局 task 文件")
	}

	// ⑧ 子代理 exa 引用 vs config exa 条目（漂移检测，zcode#386 同型防线）：
	// 漂移=派发即拒面（tools 引用未注册 MCP 时 ZCode 整拒子代理派发）→FAIL
	// 并指向修复入口；config 读失败=不确定态 SKIP（与 SyncAgentToolsForInstall
	// 的不确定态不动文件语义一致）；一致=PASS。无漂移时追加 URL 形态子检查
	// （CheckExaEntryURL）：exa.ai 托管端点缺 ?tools= →FAIL，修法=齿轮浮窗
	// 重存 key（该形态与引用漂移无关，禁指向 zb install）。
	if drift, detail, derr := httpapi.CheckAgentToolsDrift(home); derr != nil {
		r.add("子代理 exa 引用", StatusSkip, fmt.Sprintf("config 读失败（fail-open）: %v", derr))
	} else if drift {
		r.add("子代理 exa 引用", StatusFail,
			fmt.Sprintf("%s（运行 zb install 修复；serve 启动也会自动对账）", detail))
	} else if urlOK, urlDetail, uerr := httpapi.CheckExaEntryURL(home); uerr != nil {
		r.add("子代理 exa 引用", StatusSkip,
			fmt.Sprintf("%s（URL 形态检查失败跳过）: %v", detail, uerr))
	} else if !urlOK {
		r.add("子代理 exa 引用", StatusFail, urlDetail)
	} else if urlDetail != "" {
		// URL 形态可升级（如未启用 dynamicHighlights beta）——非阻断，
		// PASS 行带 urlDetail 引导；drift detail 此时无增量信息（一致态）。
		r.add("子代理 exa 引用", StatusPass, urlDetail)
	} else {
		r.add("子代理 exa 引用", StatusPass, detail)
	}

	// ⑨ 注入面体积体检（提案 #1 配套防线）：AGENTS.md/AGENTS-REF.md 每会话
	// 恒注入主上下文，体积=全员恒税。回归线 16KB（瘦身基线 ~10KB，防再
	// 膨胀）；REF 是按需读取的指针细节库不设线。文件缺=PASS "absent"（未
	// 部署瘦身形态不是错误）；超线=WARN 非阻断（StatusWarn 注释）。
	r.addCheckInjectAgents(home)

	// ⑩ 记忆索引体积体检：MEMORY.md 是每项目恒注入的模型记忆，按客户端
	// 真实口径「字符数 + 行数」判定（zcode.cjs formatMemoryIndexContent:
	// u.length > 25000 截断、行数上限 200）。超预警→WARN；超硬顶→FAIL
	// （尾部被截断注入）。detail 列超限者 pid:字数/行数；无匹配=PASS
	// "none"；单文件读失败跳过（fail-open）。
	r.addCheckMemoryIndex(home)
	return r
}

// addCheckBridge 是 doctor ②'「桥接入口」检查：对 mcp.servers 里每个桥接
// 条目核对 env.ZB_BRIDGE_* 能否解析、command 指向的 exe 是否存在、缓存文件
// 年龄。无桥接条目=SKIP（未 adopt 不是错误）；解析失败或 exe 缺失=FAIL
// （该症状与「会话缺 exa」相同，必须显式暴露而不是静默）。缓存缺失不算
// FAIL（桥接会退化为首启同步请求上游）。
func (r *DoctorReport) addCheckBridge(cfg map[string]any, existed bool, dataDir string) {
	if cfg == nil || !existed {
		r.add("桥接入口", StatusSkip, "config.json 不可读/不存在，跳过")
		return
	}
	mcp, _ := cfg["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	names := make([]string, 0, len(servers))
	for name, v := range servers {
		entry, ok := v.(map[string]any)
		if ok && mcpbridge.IsBridged(entry) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		r.add("桥接入口", StatusSkip, "无桥接条目（zb bridge adopt <name> 启用）")
		return
	}
	sort.Strings(names)
	// 缓存路径按条目自身 args 的 --data/--name 解析（桥接进程实际用的值），
	// 不用 CLI 的 --data 推导：doctor 的 --data 与条目 adopt 时的数据目录可
	// 能不同（多数据根/迁移场景）。
	var failParts, okParts, failNames []string
	for _, name := range names {
		entry, _ := servers[name].(map[string]any)
		if _, _, perr := mcpbridge.ParseBridged(entry); perr != nil {
			failParts = append(failParts, fmt.Sprintf("%s: %v", name, perr))
			failNames = append(failNames, name)
			continue
		}
		exe := cmdString(entry["command"])
		if info, serr := os.Stat(exe); serr != nil || info.IsDir() {
			failParts = append(failParts, fmt.Sprintf("%s: command 指向的 exe 不存在或不可用: %s", name, exe))
			failNames = append(failNames, name)
			continue
		}
		args, _ := entry["args"].([]any)
		entryData, entryName, argsOK := mcpbridge.ParseBridgeArgs(args)
		if !argsOK {
			failParts = append(failParts, fmt.Sprintf("%s: args 缺少 --data/--name，无法定位缓存目录", name))
			failNames = append(failNames, name)
			continue
		}
		if info, serr := os.Stat(entryData); serr != nil || !info.IsDir() {
			failParts = append(failParts, fmt.Sprintf("%s: args 指向的数据目录不存在或不是目录: %s", name, entryData))
			failNames = append(failNames, name)
			continue
		}
		cachePath := filepath.Join(filepath.Dir(entryData), "bridge", entryName, mcpbridge.CacheFileName)
		if info, serr := os.Stat(cachePath); serr == nil {
			okParts = append(okParts, fmt.Sprintf("%s: 缓存年龄 %s", name, time.Since(info.ModTime()).Round(time.Minute)))
		} else if os.IsNotExist(serr) {
			okParts = append(okParts, fmt.Sprintf("%s: 无缓存（首启同步请求上游）", name))
		} else {
			failParts = append(failParts, fmt.Sprintf("%s: 缓存不可读: %v", name, serr))
			failNames = append(failNames, name)
		}
	}
	if len(failParts) > 0 {
		detail := strings.Join(failParts, "；")
		if len(okParts) > 0 {
			detail += "（正常项：" + strings.Join(okParts, "；") + "）"
		}
		detail += "；修复：检查 mcp.servers." + strings.Join(failNames, "、") +
			" 的 env 后重启 ZCode；或运行 zb bridge detach <name>；或从 config.json.bridge.bak-* 手工恢复"
		r.add("桥接入口", StatusFail, detail)
		return
	}
	r.add("桥接入口", StatusPass, strings.Join(okParts, "；"))
}

// 注入面体积体检阈值（doctor ⑨⑩；提案 #1/#5 配套防线）。
const (
	injectAgentsWarnBytes = 16384 // AGENTS.md 回归线（16KB；瘦身基线 ~10KB）
	// 记忆索引按字符口径（2026-11-28 订正）：客户端截断条件是 JS 字符串
	// 长度 u.length > 25e3（中文 1 字=1 字符），行数 z3n=200；旧版按字节
	// 判 25K，对中文项目长期误报（16,900 字符 = 27,623 字节 → 假 FAIL）。
	memoryWarnChars = 21000 // MEMORY.md 预警线（字符）
	memoryFailChars = 25000 // MEMORY.md 硬顶（字符；超即截断注入）
	memoryWarnLines = 170   // 预警行数
	memoryFailLines = 200   // 硬顶行数
)

// addCheckInjectAgents 是 doctor ⑨：stat 两文件字节数，detail 单行列出。
func (r *DoctorReport) addCheckInjectAgents(home string) {
	sizeOf := func(name string) (int64, bool) {
		fi, err := os.Stat(filepath.Join(home, ".zcode", name))
		if err != nil {
			return 0, false
		}
		return fi.Size(), true
	}
	agSize, agOK := sizeOf("AGENTS.md")
	refSize, refOK := sizeOf("AGENTS-REF.md")
	txt := func(n int64, ok bool) string {
		if !ok {
			return "absent"
		}
		return fmt.Sprintf("%dB", n)
	}
	detail := fmt.Sprintf("AGENTS.md=%s AGENTS-REF.md=%s", txt(agSize, agOK), txt(refSize, refOK))
	switch {
	case !agOK && !refOK:
		r.add("inject-agents", StatusPass, "absent（AGENTS.md/AGENTS-REF.md 均不存在）")
	case agOK && agSize > injectAgentsWarnBytes:
		r.add("inject-agents", StatusWarn, fmt.Sprintf(
			"%s（AGENTS.md 超 16KB 回归线，瘦身基线 ~10KB；正文细节指针化到 AGENTS-REF.md）", detail))
	default:
		r.add("inject-agents", StatusPass, detail)
	}
}

// memoryFrontmatterRe 文件头 YAML frontmatter 块（`---\n...\n---\n?`，可跨
// 多行；仅文件起始处命中，正文中的 --- 分隔线不受影响）。
var memoryFrontmatterRe = regexp.MustCompile(`(?s)\A---\r?\n.*?\r?\n---\r?\n?`)

// memoryCommentRe HTML 注释块（跨行；注释不注入模型上下文）。
var memoryCommentRe = regexp.MustCompile(`(?s)<!--.*?-->`)

// memoryInjectText 返回参与客户端字符/行数统计的正文：剥离 frontmatter 与
// HTML 注释后 TrimSpace（保守近似，见 addCheckMemoryIndex 注释）。
func memoryInjectText(s string) string {
	s = memoryFrontmatterRe.ReplaceAllString(s, "")
	s = memoryCommentRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// addCheckMemoryIndex 是 doctor ⑩：glob 全项目 MEMORY.md，按阈值三态定级
// （FAIL>WARN>PASS），detail 列超限者。
//
// 口径对齐 ZCode 客户端（2026-11-28 订正）：客户端用 JS 字符串长度截断
// （UTF-16 code unit，emoji 等增补平面字符计 2）且只统计注入正文——这里先
// 剥离文件头 YAML frontmatter（`---\n...\n---\n?`）与 HTML 注释
// （`<!--...-->`）再计数。客户端实现未公开，剥离规则是保守近似：宁可少算
// 注释（不假 FAIL），不放宽 25K/200 行硬顶。
func (r *DoctorReport) addCheckMemoryIndex(home string) {
	pattern := filepath.Join(home, ".zcode", "cli", "memories", "projects", "*", "memory", "MEMORY.md")
	matches, err := filepath.Glob(pattern)
	if err != nil { // filepath.Glob 仅在 pattern 非法时报错（ErrBadPattern），防御分支
		r.add("memory-index", StatusSkip, fmt.Sprintf("glob 失败（fail-open）: %v", err))
		return
	}
	if len(matches) == 0 {
		r.add("memory-index", StatusPass, "none（无项目记忆文件）")
		return
	}
	var over []string
	hasFail, hasWarn := false, false
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			continue // 单文件读失败跳过（fail-open）
		}
		s := memoryInjectText(string(b))
		// 字符口径 = UTF-16 code unit（JS String.length）：emoji 计 2，与
		// 客户端截断判据一致；行数在剥离/裁剪后统计（首尾空白不计）。
		chars := len(utf16.Encode([]rune(s)))
		lines := 0
		if s != "" {
			lines = strings.Count(s, "\n") + 1
		}
		pid := filepath.Base(filepath.Dir(filepath.Dir(m)))
		switch {
		case chars > memoryFailChars || lines > memoryFailLines:
			over = append(over, fmt.Sprintf("%s:%d字/%d行(FAIL)", pid, chars, lines))
			hasFail = true
		case chars > memoryWarnChars || lines > memoryWarnLines:
			over = append(over, fmt.Sprintf("%s:%d字/%d行(WARN)", pid, chars, lines))
			hasWarn = true
		}
	}
	switch {
	case hasFail:
		r.add("memory-index", StatusFail, fmt.Sprintf(
			"超 25K 字符/200 行硬顶（尾部将被截断注入，先清理旧条目）: %s", strings.Join(over, "; ")))
	case hasWarn:
		r.add("memory-index", StatusWarn, fmt.Sprintf(
			"超 21K 字符预警线（临近 25K 硬顶，建议清理）: %s", strings.Join(over, "; ")))
	default:
		r.add("memory-index", StatusPass, fmt.Sprintf("%d 个项目记忆均在限内", len(matches)))
	}
}

// countTaskMD 统计目录顶层 *.md 数（不递归——archive-*/ 备份子目录不计）。
// 目录不存在=0（正常态）；其他读错误原样返回（调用方 fail-open）。
func countTaskMD(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".md") {
			n++
		}
	}
	return n, nil
}

// HookRegistered 报告 config.json 中 hooks.enabled 且 SessionStart 有
// command 指向本 exe 的 hook（samePath，与 install 的 upsert 同口径容
// Windows 大小写/路径归一化变体：install 判「已存在」不改写时，doctor 不得
// 反而永久 FAIL；doctor ① 与 cutover 预检共用判据）。
func HookRegistered(cfg map[string]any, exePath string) bool {
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok || !cfgHookEnabled(cfg) {
		return false
	}
	events, ok := hooks["events"].(map[string]any)
	if !ok {
		return false
	}
	for _, g := range sessionGroups(events) {
		for _, h := range groupHooks(g) {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exePath) {
				return true
			}
		}
	}
	return false
}

// PreToolUseRegistered 报告 config.json 中 hooks.enabled 且 events.
// PreToolUse 存在 matcher==guardMatcher 组、组内有 command 指向本 exe 的
// hook（doctor 围栏检查面判据，修复轮 ③）。
func PreToolUseRegistered(cfg map[string]any, exePath string) bool {
	return matcherEventRegistered(cfg, "PreToolUse", guardMatcher, exePath)
}

// ownMatcherValue 取 config 中本 exe 所在 PreToolUse 组的 matcher 值
// （首个含本 exe 条目的组，与 install upsertMatcherEventHook 的归位对象
// 同口径）。找不到含本 exe 条目的组返回 ("", false)。
func ownMatcherValue(cfg map[string]any, exePath string) (string, bool) {
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok {
		return "", false
	}
	events, ok := hooks["events"].(map[string]any)
	if !ok {
		return "", false
	}
	groups, _ := events["PreToolUse"].([]any)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		for _, h := range groupHooks(gm) {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exePath) {
				m, _ := gm["matcher"].(string)
				return m, true
			}
		}
	}
	return "", false
}

// PostToolUseRegistered 报告 config.json 中 hooks.enabled 且 events.
// PostToolUse 存在本 exe 的 posttool 五合一 hook（args 首参 posttool、
// command 指向本 exe；2026-11-02 三合一起步的合并条目形态，旧 matcher
// 组形态不再算有效注册——doctor FAIL 引导 zb install 迁移）。
func PostToolUseRegistered(cfg map[string]any, exePath string) bool {
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok || !cfgHookEnabled(cfg) {
		return false
	}
	events, ok := hooks["events"].(map[string]any)
	if !ok {
		return false
	}
	groups, _ := events["PostToolUse"].([]any)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			continue
		}
		for _, h := range groupHooks(gm) {
			hm, ok := h.(map[string]any)
			if !ok || !samePath(cmdString(hm["command"]), exePath) {
				continue
			}
			if args, ok := hm["args"].([]any); ok && len(args) > 0 && args[0] == "posttool" {
				return true
			}
		}
	}
	return false
}

// matcherEventRegistered 是带 matcher 事件键的通用注册判据（PreToolUse
// guard/PostToolUse hint 共用同构检查，A8 起双事件键）。
func matcherEventRegistered(cfg map[string]any, eventKey, matcher, exePath string) bool {
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok || !cfgHookEnabled(cfg) {
		return false
	}
	events, ok := hooks["events"].(map[string]any)
	if !ok {
		return false
	}
	groups, _ := events[eventKey].([]any)
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok || gm["matcher"] != matcher {
			continue
		}
		for _, h := range groupHooks(gm) {
			if hm, ok := h.(map[string]any); ok && samePath(cmdString(hm["command"]), exePath) {
				return true
			}
		}
	}
	return false
}

// MCPRegistered 报告 mcp.servers.zb.command 指向本 exe（samePath，与
// install 的 upsertMCPServer 同口径：路径大小写/归一化变体时 install 判
// 「已存在」不改写，doctor 不得反而永久 FAIL；doctor ② 与 cutover 预检
// 共用判据）。
func MCPRegistered(cfg map[string]any, exePath string) bool {
	mcp, ok := cfg["mcp"].(map[string]any)
	if !ok {
		return false
	}
	servers, ok := mcp["servers"].(map[string]any)
	if !ok {
		return false
	}
	zb, ok := servers["zb"].(map[string]any)
	return ok && samePath(cmdString(zb["command"]), exePath)
}

// ---- hook 挂点完整性检查 ----

// hookMount 是 install 注册的一个 hook 挂点的身份：ZCode 事件键 + 子命令
// （args[0]）。
type hookMount struct {
	event string
	sub   string
}

// doctorHookMounts 列出 install 注册序列（InstallWith）的全部挂点身份：
// 事件键=注册序列的事件键，子命令取自 install 的 Args 模板函数首元（doctor
// 不手抄 args 字面量——模板参数变更自动跟随）。已退役挂点（UserPromptSubmit
// 的 stale 缓存提醒/ctxguard 上下文守卫，2026-11-26）不在本表：它们该被
// install 清掉而非核对存在，由 addCheckRetiredPromptHooks 反向核对「无残留」。
// install 新增/挪动挂点时须同步本表：TestDoctorHookMountsMatchInstall 对账
// 真实 Install 的注册结果，不同步即红。
func doctorHookMounts(dataDir string) []hookMount {
	mount := func(event string, args []any) hookMount {
		sub, _ := args[0].(string) // 模板首元恒为子命令字符串
		return hookMount{event: event, sub: sub}
	}
	return []hookMount{
		mount("SessionStart", HookArgs(dataDir)),
		mount("PreToolUse", GuardArgs(dataDir)),
		mount("PostToolUse", PostToolArgs(dataDir)),
		mount("UserPromptSubmit", SteerArgs()),
		mount("Stop", HookStopArgs()),
		mount("PostToolUseFailure", PostToolArgs(dataDir)),
	}
}

// mountCheckedElsewhere 是已有专项检查项核对的事件（① hook 注册=
// SessionStart inject；围栏注册=PreToolUse guard+PostToolUse posttool）：
// 挂点完整性检查项跳过它们，避免同一挂点两项重复报。doctorHookMounts 中
// 其余事件的挂点全部由挂点完整性检查项核对——install 新增事件注册时在
// 那张表加一行即被覆盖。
var mountCheckedElsewhere = map[string]bool{
	"SessionStart": true, "PreToolUse": true, "PostToolUse": true,
}

// hookMountItemName 是挂点完整性检查项名（每事件一项）。
func hookMountItemName(event string) string {
	if event == "Stop" {
		return "Stop hook"
	}
	return event + " 挂点"
}

// hookStopOptOutNote：Stop hook 可被 zb install --no-hook-stop 刻意关闭，
// 该选择不落任何状态、doctor 无从分辨——缺失时附注说明，由用户判断。
func hookStopOptOutNote(event string) string {
	if event != "Stop" {
		return ""
	}
	return "；若曾用 zb install --no-hook-stop 刻意关闭，可忽略本项"
}

func hookEvents(cfg map[string]any) map[string]any {
	hooks, _ := cfg["hooks"].(map[string]any)
	events, _ := hooks["events"].(map[string]any)
	return events
}

// hookSubcommand 返回 hook 条目的子命令（args[0]；args 缺失/首元非字符串
// 为空串）。
func hookSubcommand(hm map[string]any) string {
	args, _ := hm["args"].([]any)
	if len(args) == 0 {
		return ""
	}
	sub, _ := args[0].(string)
	return sub
}

// ownHooks 返回 event 下指向本 exe（samePath）且子命令==sub 的 hook 条目
// （跨该事件全部 matcher 组）。
func ownHooks(events map[string]any, event, sub, exePath string) []map[string]any {
	groups, _ := events[event].([]any)
	var out []map[string]any
	for _, g := range groups {
		for _, h := range groupHooks(g) {
			hm, ok := h.(map[string]any)
			if !ok || !samePath(cmdString(hm["command"]), exePath) || hookSubcommand(hm) != sub {
				continue
			}
			out = append(out, hm)
		}
	}
	return out
}

// addCheckHookMounts 是 hook 挂点完整性检查：对 doctorHookMounts 中未被
// 专项检查项覆盖的事件（UserPromptSubmit 的 steer 挂点 + Stop hook +
// PostToolUseFailure hook），逐挂点核对
// 「已注册且不重复」。身份判据与 install 的 upsertEventHookArgs 同口径——
// 本 exe（samePath）+子命令（args[0]），跨该事件全部 matcher 组计数；参数
// 归用户不比对（install 只保证子命令存在，不覆盖用户追加参数）。缺注册
// =FAIL（zb install 修复）；同挂点多条=FAIL（每次触发多进程/双拦截；zb
// install 重跑会收敛同子命令重复）；hooks.enabled=false 时注册再全也不
// 触发，FAIL。
func (r *DoctorReport) addCheckHookMounts(cfg map[string]any, existed bool, dataDir, exePath string) {
	mounts := doctorHookMounts(dataDir)
	seen := map[string]bool{}
	for _, m := range mounts {
		if seen[m.event] || mountCheckedElsewhere[m.event] {
			continue
		}
		seen[m.event] = true
		r.addCheckHookMountEvent(cfg, existed, mounts, m.event, exePath)
	}
}

func (r *DoctorReport) addCheckHookMountEvent(cfg map[string]any, existed bool, mounts []hookMount, event, exePath string) {
	var subs []string
	for _, m := range mounts {
		if m.event == event {
			subs = append(subs, m.sub)
		}
	}
	name := hookMountItemName(event)
	switch {
	case cfg == nil || !existed:
		r.add(name, StatusFail, "config.json 不可读/不存在（先 zb install）")
		return
	case !cfgHookEnabled(cfg):
		r.add(name, StatusFail, "hooks.enabled=false——已注册的 hook 不会触发（zb install 修复）")
		return
	}
	events := hookEvents(cfg)
	var missing, dup []string
	for _, sub := range subs {
		switch n := len(ownHooks(events, event, sub, exePath)); {
		case n == 0:
			missing = append(missing, sub)
		case n > 1:
			dup = append(dup, fmt.Sprintf("%s×%d", sub, n))
		}
	}
	switch {
	case len(missing) > 0:
		r.add(name, StatusFail, fmt.Sprintf("%s 事件缺少本 exe 的挂点 %s（zb install 修复%s）",
			event, strings.Join(missing, "/"), hookStopOptOutNote(event)))
	case len(dup) > 0:
		r.add(name, StatusFail, fmt.Sprintf(
			"%s 事件重复注册 %s——同一挂点多条=每次触发多进程/双拦截（zb install 重跑收敛，或手工删除多余条目）",
			event, strings.Join(dup, "、")))
	default:
		r.add(name, StatusPass, fmt.Sprintf("%s → %s", strings.Join(subs, "/"), exePath))
	}
}

// ---- 退役挂点残留检查 ----

// retiredHookItemName 是退役挂点残留检查项名。
const retiredHookItemName = "退役挂点残留"

// addCheckRetiredPromptHooks 是退役挂点残留检查（2026-11-26 缓存提醒 stale
// 与上下文守卫 ctxguard 退役）：UserPromptSubmit 下仍有本 exe 的退役子命令
// 条目=旧注册未被 zb install 清理 →FAIL 并指向修复；无残留 →PASS。身份判据
// 与 install 的定点清理同一口径：本 exe（samePath）+子命令（args[0]），跨
// 该事件全部 matcher 组；他人 exe 的同名条目不算。config 不可读=不确定态
// SKIP（已由「config.json」项报 FAIL）；config 不存在=无注册可残留 →PASS。
func (r *DoctorReport) addCheckRetiredPromptHooks(cfg map[string]any, exePath string) {
	if cfg == nil {
		r.add(retiredHookItemName, StatusSkip, "config.json 不可读（见「config.json」项）")
		return
	}
	events := hookEvents(cfg)
	var found []string
	for _, sub := range retiredPromptSubcommands {
		if n := len(ownHooks(events, "UserPromptSubmit", sub, exePath)); n > 1 {
			found = append(found, fmt.Sprintf("%s×%d", sub, n))
		} else if n == 1 {
			found = append(found, sub)
		}
	}
	if len(found) > 0 {
		r.add(retiredHookItemName, StatusFail, fmt.Sprintf(
			"存在已退役的 UserPromptSubmit 挂点（%s），运行 zb install 清理后重启 ZCode", strings.Join(found, "/")))
		return
	}
	r.add(retiredHookItemName, StatusPass, "无残留")
}

// ---- Stop hook 注册超时检查 ----

// stopHookItemName 是 Stop hook 注册超时检查项名。
const stopHookItemName = "Stop 超时"

// hookEffectiveTimeout 返回 hook 条目的生效超时，口径=zcode.cjs
// resolveHookTimeoutMs（与 install.go HookTimeout 注释同一手证据）：条目
// timeoutMs 优先，缺省才回落 hooks.timeoutMs。条目已设即生效——非数字也
// 不回落（ZCode 侧同样直接取用），此时无法判定。ok=false=取不到数字。
func hookEffectiveTimeout(cfg, hm map[string]any) (time.Duration, bool) {
	if v, has := hm["timeoutMs"]; has && v != nil {
		return numberMs(v)
	}
	hooks, _ := cfg["hooks"].(map[string]any)
	return numberMs(hooks["timeoutMs"])
}

// numberMs 把 config 数值按毫秒转成时长（json.Unmarshal 的 float64；容忍
// 程序写入的 int），非数字 → ok=false。
func numberMs(v any) (time.Duration, bool) {
	switch n := v.(type) {
	case float64:
		return time.Duration(n * float64(time.Millisecond)), true
	case int:
		return time.Duration(n) * time.Millisecond, true
	}
	return 0, false
}

// addCheckStopHookTimeout 是 Stop hook 注册超时检查：指向本 exe 的 hook-stop
// 条目（身份判据同挂点检查项：samePath+子命令，跨全部 matcher 组）生效
// 超时必须 ≥ HookTimeout()，否则 Stop 链内部预算大于外部超时。前置不
// 满足时 SKIP 而非另报一次 FAIL：config 不可读/Stop 未注册已由「hook
// 注册」「Stop hook」两项报过（后者带 --no-hook-stop 刻意关闭的说明）。
func (r *DoctorReport) addCheckStopHookTimeout(cfg map[string]any, existed bool, exePath string) {
	if cfg == nil || !existed {
		r.add(stopHookItemName, StatusSkip, "config.json 不可读/不存在（见「hook 注册」项）")
		return
	}
	sub, _ := HookStopArgs()[0].(string)
	entries := ownHooks(hookEvents(cfg), "Stop", sub, exePath)
	if len(entries) == 0 {
		r.add(stopHookItemName, StatusSkip,
			"本 exe 的 Stop hook 未注册（见「Stop hook」项；zb install --no-hook-stop 刻意关闭者可忽略）")
		return
	}
	need := HookTimeout()
	var bad []string
	for i, hm := range entries {
		eff, ok := hookEffectiveTimeout(cfg, hm)
		if !ok {
			bad = append(bad, fmt.Sprintf("第 %d 条未设生效超时（timeoutMs 与 hooks.timeoutMs 均缺或非数字）", i+1))
		} else if eff < need {
			bad = append(bad, fmt.Sprintf("第 %d 条 %v", i+1, eff))
		}
	}
	if len(bad) > 0 {
		r.add(stopHookItemName, StatusFail, fmt.Sprintf(
			"Stop hook 生效超时低于 %v：%s——Stop 链内部预算由注册超时推导，偏小时本次 Stop 输出会被 ZCode 按注册超时丢弃"+
				"（末段交付守卫与台账缺口提醒静默失效，不卡会话）。修法：%s",
			need, strings.Join(bad, "、"), stopHookTimeoutFix(need)))
		return
	}
	r.add(stopHookItemName, StatusPass, fmt.Sprintf("生效超时 ≥%v（%d 条）", need, len(entries)))
}

// stopHookTimeoutFix 是超时偏小的修法：Stop 走 upsertEventHookArgs，2027-01-01
// 起命中已存在条目时会把 timeoutMs 同步为当前 hookTimeoutMs（用户追加
// args 保留），重跑 zb install 即可修复（TestDoctorStopHookTimeout 钉住）。
func stopHookTimeoutFix(need time.Duration) string {
	return fmt.Sprintf("重跑 zb install（会把本 exe Stop 条目的 timeoutMs 同步为当前默认 %d，保留自定义 args）；"+
		"也可手动把该条 timeoutMs 改回 %d", need.Milliseconds(), need.Milliseconds())
}

// ---- 默认端口 7900 占用态检查 ----

// defaultPortAddr 是 serve leader 口（httpapi 默认口，仅环回）。
var defaultPortAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(httpapi.DefaultPort))

// portState 是默认口的占用态判定。
type portState int

const (
	portFree    portState = iota + 1 // 无进程监听（可绑定）
	portZB                           // 可连接且 /api/health 是 zb 的响应
	portForeign                      // 可连接，但 health 响应不是 zb 的
	portUnknown                      // 无法判定（非占用类绑定失败/HTTP 层无响应）
)

// portProbeTimeout 是单次 HTTP 探测超时（测试调短）。
var portProbeTimeout = 2 * time.Second

// defaultPortProbe 是默认口探测实现；Doctor 经它取态——测试替换为确定性
// 桩（Doctor 全量用例不得依赖跑测试那台机器上 7900 的真实占用态），真实
// 实现由 TestProbeDefaultPort 直调覆盖。
var defaultPortProbe = probeDefaultPort

// winsock 错误码：Windows 的 winsock 错误不映射进 syscall.E* 常量族（实测
// errors.Is(err, syscall.EADDRINUSE) 恒 false），须按 Errno 数值比对；类
// Unix 走 errors.Is。
const (
	wsaEADDRINUSE   syscall.Errno = 10048
	wsaECONNREFUSED syscall.Errno = 10061
)

func isAddrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	var ne syscall.Errno
	return errors.As(err, &ne) && ne == wsaEADDRINUSE
}

func isConnRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var ne syscall.Errno
	return errors.As(err, &ne) && ne == wsaECONNREFUSED
}

// isZBHealth 判定 health 响应是否 zb 的：httpapi.handleHealth 的形态
// {"ok":true,"version":"<ver>"}（version 非空）——只看状态码会被同样
// 返回 200 的其他服务冒充。
func isZBHealth(m map[string]any) bool {
	ok, _ := m["ok"].(bool)
	ver, _ := m["version"].(string)
	return ok && ver != ""
}

// probeDefaultPort 判定 addr 的占用者：先试绑定（瞬时，与 serve 抢端口
// 同一原子操作；绑上即关）——绑得上=空闲；「地址已占用」才做 HTTP 探测
// 分类；其他绑定错误（权限/系统保留端口）无法判定。HTTP 层失败（超时/
// 非 HTTP 服务/连接被重置）同样归无法判定，不臆断占用者。
func probeDefaultPort(addr string) (portState, string) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		ln.Close()
		return portFree, ""
	}
	if !isAddrInUse(err) {
		return portUnknown, "绑定失败且非地址占用: " + err.Error()
	}
	client := &http.Client{Timeout: portProbeTimeout}
	resp, err := client.Get("http://" + addr + "/api/health")
	if err != nil {
		if isConnRefused(err) {
			// 绑定报「已占用」却连不上：没有监听者，多半是刚退出的 serve 留下
			// 的残留连接（Windows 下监听 socket 带 SO_EXCLUSIVEADDRUSE，连接
			// 自然释放前端口仍不可绑）——既非空闲也无从指认占用者，不臆断。
			return portUnknown, "端口不可绑定但无进程监听（疑似刚退出的 serve 残留连接，稍后自动释放）"
		}
		return portUnknown, "端口可连接但 HTTP 探测失败: " + err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return portUnknown, "端口可连接但读 health 响应失败: " + err.Error()
	}
	var m map[string]any
	if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &m) == nil && isZBHealth(m) {
		return portZB, fmt.Sprintf("zb serve 监听中（/api/health version=%s）", m["version"])
	}
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 80 {
		snippet = snippet[:80] + "…"
	}
	return portForeign, fmt.Sprintf("HTTP %d，/api/health 响应非 zb 形态: %s", resp.StatusCode, snippet)
}

// portOwnerHint 返回排查端口占用进程的命令（goos 取值同 runtime.GOOS；
// 非 Windows/macOS 两者并列）。
func portOwnerHint(goos string) string {
	port := strconv.Itoa(httpapi.DefaultPort)
	switch goos {
	case "windows":
		return "Windows: netstat -ano | findstr " + port
	case "darwin":
		return "macOS: lsof -i :" + port
	}
	return fmt.Sprintf("Windows: netstat -ano | findstr %s；macOS: lsof -i :%s", port, port)
}

func cfgHookEnabled(cfg map[string]any) bool {
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok {
		return false
	}
	// json 反序列化的 bool 原样可比。
	enabled, _ := hooks["enabled"].(bool)
	return enabled
}

func sessionGroups(events map[string]any) []any {
	g, _ := events["SessionStart"].([]any)
	return g
}

func groupHooks(g any) []any {
	gm, ok := g.(map[string]any)
	if !ok {
		return nil
	}
	hs, _ := gm["hooks"].([]any)
	return hs
}

// readPortFileAddr 读端口文件内容（"127.0.0.1:7900"）；不存在返回 IsNotExist。
func readPortFileAddr(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	addr := strings.TrimSpace(string(b))
	if addr == "" {
		return "", fmt.Errorf("端口文件 %s 为空", path)
	}
	return addr, nil
}

// healthOK 探测 http://<addr>/api/health（超时后 false）。
func healthOK(addr string, timeout time.Duration) bool {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Get("http://" + addr + "/api/health")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// lastNonEmptyLine 返回文件最后一个非空行（无换行尾也容错）。
func lastNonEmptyLine(path string) (string, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil // 无 changelog = 空日志，合法（与 store.Open 语义一致）
	}
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\r\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimRight(lines[i], "\r"); t != "" {
			return t, nil
		}
	}
	return "", nil
}
