// Package guard 实现 PreToolUse 围栏：纯字符串运算判定一次工具调用是否
// 触碰受管面（删除目标/写目标/危险命令形态）。零 IO（仅 os.Getenv 读环境
// 变量）/零网络/零 SQLite——hook 每次工具调用都起新进程，判定必须毫秒级
// （领域致命项 4）。
//
// 判定档位：
//   - Allow：exit 0 空 stdout。一切解析不出的形态一律放行（fail-open：
//     围栏自身故障不得挡死会话，致命项 1）。
//   - Ask：exit 0 + stdout 单行严格 JSON（AskVerdict，rules.go）。项目外
//     删除需用户批准（A6 用户决策）。
//   - Deny：exit 2 + stderr 中文理由（只准 2，致命项 2）。危险命令形态
//     （taskkill 通杀/python -c 转义/sed -i/重定向改源码/密钥入库）与
//     项目外写入（2026-10-21 ask→deny 化：弹窗体验差且会话易停在等待上，
//     deny 文案引导改道项目内 tmp//TEMP 或白名单出口，会话不得就此终止）。
//
// 判定次序（B2 定稿）：内置 deny（rules.go denyRules，全段判——任一段命中
// 即整条 deny）→用户 deny（guard-rules.json user_rules，整条命令正则）→
// 内置 ask（R-del/R-write）→用户 ask。allow_paths 白名单插在用户 deny 之后、
// 内置 ask 之前：只豁免 R-write/R-del 的 ask（全量豁免折为带 Rule 的放行
// 判定供出口留痕 action=allow），任何 deny（内置+用户）与用户 ask 规则均
// 不受白名单影响（致命项 1）。命令链（&&/||/;/|）与 cmd //c 内层串递归
// 同口径；引号内的分隔符是字面量不拆段。
package guard

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Decision 围栏判定档位：Allow=放行；Ask=需用户批准（stdout ask JSON）；
// Deny=拒绝（exit 2+stderr）。两者通道不可混用（领域致命项 2）。
type Decision uint8

const (
	DecisionAllow Decision = iota
	DecisionAsk
	DecisionDeny
)

// Verdict 是围栏判定结果；Rule/Paths 供留痕（hits.go RecordHit）与理由
// 渲染；Reason ≤4000 rune（ZCode 对 deny stderr / ask reason 的截断上限）。
type Verdict struct {
	Decision Decision
	Rule     string
	Paths    []string
	Reason   string
}

// reasonMaxRunes 主动按 rune 截断，防撕裂中文被 ZCode 按字节截。
const reasonMaxRunes = 4000

// tempMark 是 tempDirs 不可用（进程 env 缺 TEMP/TMP）时 /tmp、$TMP 形态
// 归一化后的锚点：系统临时区本就是放行区，锚点命中恒白名单（fail-open）。
const tempMark = "\x00tmp"

// nullMark 是空设备 token 归一化后的锚点：写空设备无文件系统副作用，恒
// 白名单（cp/mv 目标端曾按 POSIX 绝对路径误拦，09-14 实证）。
const nullMark = "\x00null"

// maxNestDepth 限制 cmd //c 内层串递归深度，防构造性深递归。
const maxNestDepth = 2

var (
	// unixDeleteCmds bash 直连删除命令（含路径前缀调用形态，取 basename）。
	// trash=语义定稿覆盖面成员（修复轮 ① 补齐）。
	unixDeleteCmds = map[string]bool{"rm": true, "rmdir": true, "unlink": true, "shred": true, "trash": true}
	// powershellShells 内层可携带 Remove-Item 的解释器入口。
	powershellShells = map[string]bool{"powershell": true, "pwsh": true, "powershell.exe": true, "pwsh.exe": true}
	// tempPrefixForms / homePrefixForms 环境变量前缀形态（含 ${} 花括号体）。
	tempPrefixForms = []string{"$TMP", "$TEMP", "${TMP}", "${TEMP}"}
	homePrefixForms = []string{"$HOME", "${HOME}", "$USERPROFILE", "${USERPROFILE}"}
)

// Analyze 是围栏判定入口（无会话上下文的调用方形态）：session 空=不按
// 会话做差异化判定（宿主子会话白名单撤销对空 session 恒不命中）、content
// 空=R-secret 不参与——两缺省均为安全方向（少放行/少判面）。agent 沙箱等
// 既有调用方零改动语义不变。
func Analyze(toolName, command, filePath, cwd, projectRoot string, tempDirs, protectDirs []string, rf RulesFile) Verdict {
	return AnalyzeSession(toolName, command, filePath, "", cwd, projectRoot, "", tempDirs, protectDirs, rf)
}

// AnalyzeSession 完整判定入口：session=hook stdin 会话 id（宿主子会话白
// 名单撤销判定的键，guardRun 透传；会话临时白名单 2026-11-26 已退役，不再
// 有按会话放行的条目）；content=Write/Edit 的 tool_input.content（R-secret
// 密钥内容防护匹配面，Bash 命令面不查，2026-10-21）。其余同 Analyze。
// 公开签名禁改（guardAnalyzeFunc 注入点契约）：offPeak=false=现行为一字不动。
func AnalyzeSession(toolName, command, filePath, content, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile) Verdict {
	return analyzeSessionOffPeak(toolName, command, filePath, content, cwd, projectRoot, session, tempDirs, protectDirs, rf, false)
}

// AnalyzeSessionOffPeak 闲时会话判定入口（2026-11-24 围栏写入三档）：语义
// 同 AnalyzeSession，R-write「项目外∧白名单外写」的 ask 决策点折 deny
// （闲时无人在场不经批准面，直接拒绝安全收敛）；档 0（varhead/opaque/空引号
// 目标）deny 与白名单全量豁免短路不受影响。guardRun 查到 running 闲时票后
// 经本入口分流。
func AnalyzeSessionOffPeak(toolName, command, filePath, content, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile) Verdict {
	return analyzeSessionOffPeak(toolName, command, filePath, content, cwd, projectRoot, session, tempDirs, protectDirs, rf, true)
}

// analyzeSessionOffPeak 两入口共享实现：offPeak 经参数穿透进 analysis（包内
// 零全局态、零 IO 不变量不破——guard 包禁 import stale，票查询在壳侧）。
func analyzeSessionOffPeak(toolName, command, filePath, content, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile, offPeak bool) Verdict {
	switch toolName {
	case "Bash":
		return analyze(command, cwd, projectRoot, session, tempDirs, protectDirs, 0, rf, false, offPeak)
	case "Write", "Edit", "ApplyPatch", "MultiEdit", "NotebookEdit":
		// 修 7 B3：MultiEdit/NotebookEdit 是 ZCode 真实写工具，此前不在
		// 分流内 default 放行（项目外写+密钥双绕）。路径面走 analyzeFilePath
		// 与 Write 同路；内容面 Edits/NewSource 由壳层拼进 content。
		tool := strings.ToLower(toolName)
		if tool == "applypatch" || tool == "multiedit" || tool == "notebookedit" {
			tool = RuleToolWrite // 归一化按 Write 呈现（查证结论 1）
		}
		return analyzeFilePath(filePath, tool, command, content, cwd, projectRoot, session, tempDirs, protectDirs, rf, offPeak)
	default:
		return Verdict{Decision: DecisionAllow}
	}
}

// userMatchText 用户规则匹配面：write/edit=file_path+命令串拼接（两者一般
// 只一个非空，Bash 面 filePath 空=整段命令，any 规则两路同串覆盖）。
func userMatchText(command, filePath string) string {
	return strings.TrimSpace(filePath + " " + command)
}

// analyze 判定一条 Bash 命令：四遍次序（B2 定稿契约：内置 deny→用户 deny
// →内置 ask→用户 ask——deny 优先不变，用户规则插组不插队）。内置两遍按段
// 扫描（segVerdict 纯函数，重复 tokenize 无副作用）；用户两遍对整段命令串
// 正则（无段拆分——正则面向原文，引号/分隔符语义归规则作者）。allow_paths
// 白名单在 ask 组内生效：全量豁免的 R-write/R-del 命中折为带 Rule 的放行
// 判定（released，出口留痕 action=allow），但用户 ask 仍随后判定——白名单
// 不豁免用户规则（致命项 1）。
// argvChannel=true 表示命令来自结构化 argv 通道（MCP run_exec）：该通道
// 不经 bash→MSYS 转译，R-shell-cmd-msys（无反斜杠载荷吞字节风险）不适用。
// offPeak=闲时会话（2026-11-24 写入三档）：透传进 analysis，R-write ask
// 决策点折档用；cmd //c 内层与内联脚本递归原样透传（同会话同档）。
func analyze(command, cwd, projectRoot, session string, tempDirs, protectDirs []string, depth int, rf RulesFile, argvChannel, offPeak bool) Verdict {
	if depth > maxNestDepth || strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(command) == "" {
		return Verdict{Decision: DecisionAllow} // fail-open（--dir 缺=无白名单基准，致命项 1）
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = projectRoot // cwd 缺失：相对路径以项目根为基准（放行方向）
	}
	// 数据面先剥离 heredoc 正文（2026-10-30）：`cmd <<'EOF'` 之后的正文是
	// stdin 数据而非命令文本，必须在 splitSegments 之前整体剔除——否则正文
	// 里的 `;`/`|` 会被误当分隔符切段、正文里的路径与重定向写法会被当写目标
	// （实测：git commit 走 heredoc 传消息时，正文含密钥词触发 R-gitsecret、
	// 正文并列的重定向写法触发 R-write，合法提交被直接拒绝）。
	command = stripHeredocBodies(command)
	segs := splitSegments(command)
	// cd 链感知（2026-10-21，guard-hits 误报头部）：`cd build-ninja &&
	// ctest > ../tmp/x.log` 的 ../ 按会话 cwd 折算全错一层弹窗。段首 cd 链
	// 折叠出生效目录后作 nrm/cwd 基准；roots/allows/protects 不变（归属
	// 判定仍是前缀匹配，感知只改相对目标折算基准）。cmd //c 内层递归透传
	// a.cwd（已是生效目录），内层自有 cd 链同口径再折叠。
	effective := effectiveCwd(cwd, segs, tempDirs)
	a := newAnalysis(effective, projectRoot, session, tempDirs, protectDirs, rf, offPeak)
	if a == nil {
		return Verdict{Decision: DecisionAllow}
	}
	a.argvChannel = argvChannel
	for i := range segs {
		if v := a.segVerdict(segs, i, depth, DecisionDeny); v.Decision == DecisionDeny {
			return v
		}
	}
	// zb exp 载荷面（2026-11-28 P1-2）：段首 zb exp 调用的 --cmd shell 载荷
	// 与 export --out 写目标进专门判定面（Bash 直调形态；MCP run_exec 形态
	// 在 AnalyzeMCP 同源调用）。deny 立即返回；ask 记入待定与内置 ask 同档。
	var zbExpAsk Verdict
	hasZbExpAsk := false
	for i := range segs {
		toks, _ := tokenizeMasked(segs[i].text)
		if len(toks) == 0 {
			continue
		}
		v, handled := AnalyzeZbExp(toks[0], toks[1:], effective, projectRoot, session,
			tempDirs, protectDirs, rf, offPeak)
		if !handled {
			continue
		}
		if v.Decision == DecisionDeny {
			return v
		}
		if v.Decision == DecisionAsk && !hasZbExpAsk {
			zbExpAsk, hasZbExpAsk = v, true
		}
	}
	if v := rf.userVerdict(DecisionDeny, RuleToolBash, userMatchText(command, "")); v.Decision == DecisionDeny {
		return v
	}
	released := Verdict{}  // allow_paths/项目内锚定前缀全量豁免的 ask 命中（零值=无；不提前返回——用户 ask 仍需后判）
	var pendingAsk Verdict // 本遍首个 ask：延后到遍末返回，期间发现的升格 deny 优先
	hasAsk := false
	for i := range segs {
		v := a.segVerdict(segs, i, depth, DecisionAsk)
		switch {
		case v.Decision == DecisionDeny:
			return v // ask 规则升格 deny（首段变量/写面 deny 化）：deny 档压过同遍先发的 ask
		case v.Decision == DecisionAsk:
			if !hasAsk {
				pendingAsk, hasAsk = v, true
			}
		case v.Rule != "": // 白名单/锚定放行（Decision=Allow 且带 Rule）：暂存供审计留痕
			released = v
		}
	}
	if hasAsk {
		return pendingAsk
	}
	if hasZbExpAsk {
		return zbExpAsk
	}
	if v := rf.userVerdict(DecisionAsk, RuleToolBash, userMatchText(command, "")); v.Decision == DecisionAsk {
		return v
	}
	return released
}

// effectiveCwd 解析段首 cd 链折算生效工作目录（cd 链感知，2026-10-21）：
// 逐段取首 token（剥子 shell "(" 前缀）识别 cd，baseName=="cd" 且带参数时
// 折叠 toks[1]（tokenizeMasked 已剥引号；trimTrailSyntax 剥段尾粘连的
// ) ; &，`(cd /e/x)` 闭合段防毁形）：绝对形态（盘符/POSIX 绝对含 MSYS
// 挂载/~/已知名 $TMP/$HOME 前缀）直接 normalize；相对形态 cleanJoin 折算。
// 目标含未知 $VAR、`-`（OLDPWD 不可静态核验）或 cd 无参（home 随 env）
// 即停止更新保持 cur——建模取舍（计划拍板）：折叠失准只可能把项目内目标
// 折到项目外（误拦=保守），不产生漏放；cd %VAR% 是 cmd 形态 bash 不展开，
// 按字面相对名折叠不特判。
func effectiveCwd(cwd string, segs []segment, tempDirs []string) string {
	cur := normBase(cwd)
	n := newNormalizer(cwd, tempDirs) // 仅绝对形态分支使用（与折叠基准无关）
	for i := range segs {
		toks, _ := tokenizeMasked(segs[i].text)
		if len(toks) == 0 || baseName(strings.TrimLeft(toks[0], "(")) != "cd" {
			continue
		}
		if len(toks) < 2 {
			break // cd 无参 → home：基准随 env，不可静态核验
		}
		t := trimTrailSyntax(toks[1])
		if t == "-" || unknownVarStart(t) >= 0 {
			break // OLDPWD/未知变量展开值不可核验：保守停止更新
		}
		if absPathForm(t) {
			cur = n.normalize(t)
		} else {
			cur = cleanJoin(cur, t)
		}
		if cur == "" {
			break
		}
	}
	return cur
}

// absPathForm 报告 cd 目标是否绝对形态（盘符/POSIX 绝对含 MSYS 挂载/
// ~/已知名 $VAR 前缀）——折叠时整目标 normalize；其余按相对 cleanJoin。
func absPathForm(t string) bool {
	if _, ok := homePrefix(t); ok {
		return true
	}
	if _, ok := tempPrefix(t); ok {
		return true
	}
	if len(t) >= 2 && t[1] == ':' && isASCIILetter(t[0]) {
		return true
	}
	return strings.HasPrefix(t, "/")
}

// analyzeFilePath 判定 Write/Edit 工具的 file_path（R-write 面，2026-10-21
// ask→deny 化）：
// 项目根 ∪ tempDirs 之外 → deny（2026-10-21 ask→deny 化）；保护名单命中在
// 理由中标注（与 R-del 同源白名单，领域致命项 3）。次序：用户 deny → 内置
// R-secret（2026-10-21 密钥内容防护，Write/Edit 面首个内置 deny）→ 内置
// R-write（违规目标折 deny；allow_paths 全量豁免折为 released
// 放行留痕）→ 用户 ask（白名单不豁免用户规则）。
func analyzeFilePath(filePath, tool, command, content, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile, offPeak bool) Verdict {
	if strings.TrimSpace(projectRoot) == "" || (strings.TrimSpace(filePath) == "" && strings.TrimSpace(command) == "") {
		return Verdict{Decision: DecisionAllow} // fail-open
	}
	text := userMatchText(command, filePath)
	if v := rf.userVerdict(DecisionDeny, tool, text); v.Decision == DecisionDeny {
		return v
	}
	if strings.TrimSpace(filePath) == "" {
		return Verdict{Decision: DecisionAllow}
	}
	// R-secret 密钥内容写入防护（2026-10-21，先于 R-write 归属判定——密钥
	// 落盘项目内同样拦；secret/ 目录豁免在 matchSecretContent 内判定）。
	if content != "" && !rf.builtinDisabled("R-secret") {
		if h := matchSecretContent(content, filePath); h != nil {
			return Verdict{Decision: DecisionDeny, Rule: "R-secret", Paths: h.paths,
				Reason: truncateRunes(reasonSecret(h), reasonMaxRunes)}
		}
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = projectRoot
	}
	a := &analysis{
		nrm:         newNormalizer(cwd, tempDirs),
		cwd:         cwd,
		projectRoot: projectRoot,
		tempDirs:    tempDirs,
		protects:    normalizeAll(protectDirs),
		rf:          rf,
		session:     session,
		offPeak:     offPeak,
	}
	// file_path 交给 Node 的 path.resolve，没有 MSYS 语义（见 normalizer.nodePath）。
	a.nrm.nodePath = true
	a.roots = append([]string{normBase(projectRoot)}, normalizeAll(rf.ExtraRoots)...)
	a.junc = rf.JunctionMap
	a.allows = allowEntriesOf(rf, projectRoot)
	// 内置 R-write 受 overrides 控制（修复轮 ①：UI 关 R-write 后 Write/Edit
	// 面不得再弹）——disabled 时不短路，继续走后续用户 ask 遍历。
	// 2026-11-15 用户三策：常规项目外写回 ask 面（通道差异化在 guardRun
	// 出口折）；首段变量 varHead 与保护名单命中（数据根/工具目录，从严
	// 保留项）仍 DecisionDeny（exit2+stderr），理由由 reasonWriteDeny 统一
	// 选路（varHead→全路径展开文案；protect 标注经 h.protect）。
	// 闲时折档（2026-11-24 写入三档）：offPeak 时常规 ask 折 deny+闲时文案，
	// 与 Bash 面同口径；档 0/保护名单文案不变。
	h := a.pathHit([]string{filePath})
	released := Verdict{} // allow_paths/项目内锚定前缀全量豁免（带 Rule/Paths 供出口留痕 action=allow）
	if h != nil && !rf.builtinDisabled("R-write") {
		if len(h.paths) == 0 {
			released = Verdict{Decision: DecisionAllow, Rule: "R-write", Paths: h.allow}
		} else {
			d := DecisionAsk
			if h.note == noteVarHead || h.note == noteProtect || h.note == noteOpaquePath || h.note == noteAmbigTarget || h.note == noteJunction {
				d = DecisionDeny
			}
			reason := reasonWriteDeny(h)
			if d == DecisionAsk && a.offPeak {
				d = DecisionDeny
				reason = reasonOffPeakWriteDeny(h)
			}
			return Verdict{Decision: d, Rule: "R-write", Paths: h.paths,
				Reason: truncateRunes(reason, reasonMaxRunes)}
		}
	}
	if v := rf.userVerdict(DecisionAsk, tool, text); v.Decision == DecisionAsk {
		return v
	}
	return released
}

// analysis 持单次判定的归一化上下文；cwd/projectRoot/tempDirs/protectsRaw
// 四员保留原始入参供 cmd //c 内层串递归透传；rf=规则文件（内置开关+用户
// 规则，递归时用户规则对内层串同样生效）；allows=allow_paths 预归一化条目
// （只在 ask 组比对——deny 组判定不查，致命项 1）。
type analysis struct {
	nrm         *normalizer
	roots       []string // 白名单基准（项目根，归一化形态）
	protects    []string // 保护名单（归一化形态，仅提示用）
	protectsRaw []string // 保护名单原始入参（递归透传）
	cwd         string   // Bash 面=cd 链折算生效目录（2026-10-21 感知），Write/Edit 面=会话 cwd
	projectRoot string
	tempDirs    []string
	rf          RulesFile
	argvChannel bool              // 结构化 argv 通道（MCP run_exec）：无 MSYS 转译面
	allows      []allowEntry      // allow_paths 白名单（预归一化，R-write/R-del 豁免面）
	session     string            // hook stdin 会话 id（宿主子会话白名单撤销判定的键；cmd //c 内层递归透传）
	offPeak     bool              // 闲时会话（2026-11-24 写入三档）：R-write 项目外写 ask 折 deny；cmd //c 内层递归透传
	junc        map[string]string // 壳层 junction 预解析（批次 D，rf.JunctionMap）：字面前缀→真实前缀，classifyPaths 替换重判
}

// segVerdict 评估单个命令段在指定档位（want=deny|ask）的命中：cmd //c 段
// 递归内层串（内层 analyze 自带四遍次序，仅内层档位==want 时视作命中），
// 其余按 want 选内置规则组（rules.go）。
func (a *analysis) segVerdict(segs []segment, i, depth int, want Decision) Verdict {
	toks, redirLive := tokenizeMasked(segs[i].text)
	if len(toks) == 0 {
		return Verdict{Decision: DecisionAllow}
	}
	// git -m/-F 值剥离先于一切规则匹配（15:48 误弹修复：消息 token 内的
	// 「> 路径」散文曾被提取为写目标）；纯 token 过滤无副作用，deny/ask 两
	// 遍各自重跑结果一致，stripGitValueFlags 恒保留首 token（掩码同步
	// 过滤，维持与 toks 逐位对齐）。
	toks, redirLive = stripGitValueFlags(toks, redirLive)
	if b := baseName(toks[0]); b == "cmd" || b == "cmd.exe" {
		// R-shell-cmd-msys 先于内层递归（2026-11-16 纪律面）：cmd 段不走
		// denyRules（本分支递归后提前 return），MSYS 无引号反斜杠载荷在此判定。
		// argvChannel（MCP run_exec 结构化 argv）不过 bash→MSYS 转译，无吞字节
		// 风险——该通道下跳过（2026-11-23 实测 run_exec cmd /c 部署脚本被误拦）。
		if !a.argvChannel && !a.rf.builtinDisabled("R-shell-cmd-msys") {
			if h := matchCmdMsys(segs[i].text, toks); h != nil {
				return Verdict{Decision: DecisionDeny, Rule: "R-shell-cmd-msys",
					Paths: h.paths, Reason: truncateRunes(reasonCmdMsys(h), reasonMaxRunes)}
			}
		}
		if inner, ok := cmdCInnerText(segs[i].text); ok {
			if v := analyze(flattenQuotes(inner), a.cwd, a.projectRoot, a.session, a.tempDirs, a.protectsRaw, depth+1, a.rf, a.argvChannel, a.offPeak); v.Decision == want {
				return v
			}
		}
		return Verdict{Decision: DecisionAllow}
	}
	// 解释器内联脚本递归（2026-11-23 三版）：shell 宿主的 -c 实参按 shell
	// 语法重新求值，内层写删目标由递归 analyze 完整判定（外层引号只决定外层
	// bash 是否展开，掩码不再越权解释内层文本）。内层未命中本档位时不提前
	// 返回：外层段自身可能还有真重定向/参数面（如 bash -c '…' > /e/out）。
	if host, script, _, ok := inlineScript(toks); ok && shellScriptHosts[host] {
		if v := analyze(script, a.cwd, a.projectRoot, a.session, a.tempDirs, a.protectsRaw, depth+1, a.rf, a.argvChannel, a.offPeak); v.Decision == want {
			return v
		}
	}
	if want == DecisionDeny {
		return evalRules(denyRules, a, segs, i, toks, redirLive)
	}
	return evalRules(askRules, a, segs, i, toks, redirLive)
}

// evalRules 按序跑一组规则，首个命中渲染其理由模板（r.reason）返回；
// builtin_overrides 关闭的内置规则跳过（未知 id 不命中=忽略，fail-open）。
// allow_paths 短路：违规目标被白名单全量豁免（paths 空而 allow 非空）时折
// 为带 Rule 的放行判定（出口留痕 action=allow）——只可能由 ask 组规则经
// pathHit 产生（deny 组匹配不走 pathHit，白名单对 deny 无效，致命项 1）。
// 升格 deny：ask 组规则命中首段变量目标（noteVarHead，R1 语义重构
// 2026-09-18）与不可解析设备/空引号目标（noteOpaquePath/noteAmbigTarget，
// 2026-11-24 档 0「目标不明确恒 deny」）时档位折 deny。noteWriteDeny 不再
// 折 deny（2026-11-15 用户三策拍板：项目外写删统一 ask 面，通道差异化在
// guardRun 出口——子会话 ask 折 deny、主会话留 ask 弹窗（引擎补丁默认 1 分钟
// 超时自动拒绝并继续；未打补丁则一直等待））——规则 id
// 不变，出口与留痕由 Verdict.Decision 驱动。闲时折档（2026-11-24 写入三档）：
// a.offPeak 时 R-write 常规 ask 面折 deny+闲时文案（闲时无批准面直接拒绝），
// 排在档 0/保护名单升格之后（后者文案不变），白名单全量豁免短路不受波及。
func evalRules(rs []rule, a *analysis, segs []segment, i int, toks []string, redirLive []bool) Verdict {
	for _, r := range rs {
		if a.rf.builtinDisabled(r.id) {
			continue
		}
		if h := r.match(a, segs, i, toks, redirLive); h != nil {
			// 全量白名单豁免（pathHit 零违规时才带 allow）：任何档位都折放行
			// 留痕——deny 化的不透明载荷规则同样保留 allow_paths 出口。
			if len(h.paths) == 0 && len(h.allow) > 0 {
				return Verdict{Decision: DecisionAllow, Rule: r.id, Paths: h.allow}
			}
			d := r.action
			if h.note == noteVarHead || h.note == noteOpaquePath || h.note == noteAmbigTarget || h.note == noteJunction {
				d = DecisionDeny
			}
			// R-write 对保护名单保持 deny（2026-11-15 三策保留项：数据根/
			// 工具目录从严，主会话也不放行）；R-del 保护面维持 ask+标注。
			if r.id == "R-write" && h.protect {
				d = DecisionDeny
			}
			reason := r.reason(h)
			if r.id == "R-write" && d == DecisionAsk && a.offPeak {
				d = DecisionDeny
				reason = reasonOffPeakWriteDeny(h)
			}
			return Verdict{Decision: d, Rule: r.id, Paths: h.paths,
				Reason: truncateRunes(reason, reasonMaxRunes)}
		}
	}
	return Verdict{Decision: DecisionAllow}
}

// classifyPaths 把一组路径分类为（白名单外 violations / 首段即变量的
// varHeads / 不可解析设备 opaque / 空引号 ambig / junction 写穿 juncEsc /
// 豁免 allowHit / 命中保护名单 protectHit）。纯分类不含判定；
// allowHit 是豁免审计面（留痕 paths 用），同段若另有白名单外目标则照常
// ask（不得整段放行）。
//
// junction 写穿回填（批次 D 2026-11-26，构建契约见 writethrough.go）：壳层
// 预解析 map（JunctionMap=归一化字面前缀→真实前缀）命中的目标替换到真实
// 路径后重判——落在项目根 ∪ 别名根之外=文本归属与物理归属背离，归 juncEsc
// deny 组（noteJunction，含逃到系统临时区的形态：写穿面的放行语义只认项目
// 根）；落在根内=继续常规判定（放行方向不变）。解析失败的候选壳层不进
// map，查不到=字面原判定（fail-open，禁把解析失败升格 deny）。
//
// 变量锚定前缀语义（R1 语义重构，2026-09-18 用户拍板，推翻 #180「项目根
// 前缀+$VAR 恒 unverifiable ask」保守项）：含未知 $VAR 的目标取首个未知
// 变量之前的字面子串 p[:vs] 作锚定前缀，归一化（相对按 cwd 解析，复用
// normalize 勿另写）后判定整个目标归属——变量只替换自己那一段，不改变
// 锚定前缀的归属。锚定前缀在项目根 ∪ tempDirs（allowed）或 allow_paths
// 白名单（含 2026-09-15 字面前缀豁免面，本语义将其并入统一锚定判定）→
// allowHit 留痕放行；锚定前缀为空（首段即变量，$MYDATA/x）→ varHeads
// （升格 deny，见 noteVarHead）；锚定前缀可判定为项目外普通区域（/e/xx/
// $ts）→ 常规 violations（正常 ask 文案）；锚定前缀命中保护名单 → 沿
// 既有从严规则（ask+保护名单标注，含变量时同样保守从严）。
// 威胁模型=防 agent 误写而非防注入：变量展开值含 ../ 逃逸的边缘显式接受
// （2026-09-18 用户拍板；锚定归属判定不因变量展开内容改变）。例外：
// 变量段之后的原文里还有字面「..」路径段的不放行（2026-12-16 用户拍板
// 收紧，见 tailHasDotDot）。
func (a *analysis) classifyPaths(paths []string) (violations, varHeads, opaque, ambig, juncEsc, allowHit []string, protectHit bool) {
	for _, p := range paths {
		// 档 0 不明确目标（2026-11-24 用户拍板）：空引号/纯空白引号字面量
		// （`> ""`/`> ''`/`> "  "`）——分词器剥引号后为空被静默丢弃，由
		// matchWrite 的段原文扫描补回；归属完全无法判定 → deny（与 varhead/
		// opaque 同组，闲时/正常会话一致）。
		if isAmbiguousQuotedLiteral(p) {
			ambig = append(ambig, p)
			continue
		}
		// 网络伪设备（/dev/tcp、/dev/udp）无文件系统目标：不参与归属判定
		// （2026-11-24：用户实测端口探测被 R-write 弹窗）。
		if isNetDevice(p) {
			continue
		}
		if vs := unknownVarStart(p); vs >= 0 {
			lit := p[:vs] // 锚定前缀=首个未知变量前的字面子串
			if lit == "" {
				varHeads = append(varHeads, p) // 首段即变量：归属完全无法判定 → deny
				continue
			}
			n := a.nrm.normalize(lit)
			if a.allowed(n) || (a.allowListed(n) && !a.hostSubWhitelistRevoked(n)) {
				if !tailHasDotDot(lit, p[vs:]) {
					allowHit = append(allowHit, p) // 锚定前缀已定归属，变量段展开值不影响
					continue
				}
				// 变量段之后还有字面向上一级（2026-12-16 用户拍板收紧）：锚定
				// 只保护「变量替换自己那一段」的写法，之后的 .. 会离开锚定目录。
			}
			violations = append(violations, p) // 锚定前缀=项目外普通区域：常规 ask
			if a.inProtect(n) {
				protectHit = true
			}
			continue
		}
		n := a.nrm.normalize(p)
		// junction 写穿替换重判（批次 D）：见函数头注释。映射键=最近存在
		// 祖先，目标本身与后代均被前缀替换覆盖；reJunction 未命中返回原值。
		if rn, hit := a.reJunction(n); hit {
			if !a.inRoots(rn) {
				juncEsc = append(juncEsc, p) // 物理逃出项目根（含别名根）：写穿 deny 组
				continue
			}
			n = rn // 解析回项目内（junction 指向项目内/别名根）：按真实路径放行
		}
		// /dev/ 下不可解析的伪设备/设备节点（2026-11-24 用户拍板「没写明白的
		// 全拒」）：归属无法静态核验，直接拒绝，不弹批准窗。
		if isUnknownDevTarget(n) {
			opaque = append(opaque, p)
			continue
		}
		if a.allowed(n) {
			continue
		}
		// 白名单命中在宿主子会话+项目外目标时撤销（2026-11-16）：翻转回
		// violations 走 R-write/R-del ask 流（cmd 层出口折 deny-hostsub）；
		// 非宿主会话行为零变化。
		if a.allowListed(n) && !a.hostSubWhitelistRevoked(n) {
			allowHit = append(allowHit, p)
			continue
		}
		violations = append(violations, p)
		if a.inProtect(n) {
			protectHit = true
		}
	}
	return violations, varHeads, opaque, ambig, juncEsc, allowHit, protectHit
}

// reJunction 查壳层预解析 map：n（归一化目标）命中任一键（自身或带分隔符
// 边界的前缀）时返回替换后的真实路径；多键重叠取最长前缀（更具体的祖先
// 解析优先）。未命中返回原值 ok=false（字面判定）。
func (a *analysis) reJunction(n string) (string, bool) {
	if len(a.junc) == 0 {
		return n, false
	}
	bestFrom, bestTo := "", ""
	for from, to := range a.junc {
		if (n == from || strings.HasPrefix(n, from+"/")) && len(from) > len(bestFrom) {
			bestFrom, bestTo = from, to
		}
	}
	if bestFrom == "" {
		return n, false
	}
	return bestTo + n[len(bestFrom):], true
}

// inRoots 报告 n 是否落在项目根 ∪ 别名根（ExtraRoots）前缀内（不含
// tempDirs——junction 写穿面的放行语义只认项目根，junction 逃到系统临时区
// 仍是写穿 deny 组）。
func (a *analysis) inRoots(n string) bool {
	return prefixMatchAny(n, a.roots)
}

// isAmbiguousQuotedLiteral 报告目标是否为「纯引号包裹且内芯空/纯空白」的
// 字面量（`""`/`”`/`"  "`）：bash 中该重定向目标是不明确形态（展开为空
// 文件名），归属无法核验 → 档 0 deny。只认首尾配对引号，混合拼接形态
// （`""x`）不算（那是普通词，走既有面）。
func isAmbiguousQuotedLiteral(p string) bool {
	if len(p) < 2 {
		return false
	}
	q := p[0]
	if q != '\'' && q != '"' {
		return false
	}
	if p[len(p)-1] != q {
		return false
	}
	return strings.TrimSpace(p[1:len(p)-1]) == ""
}

// pathHit 把分类结果折成 ruleHit：首段变量（升格 deny）优先，其次不可解析
// 设备路径（升格 deny），白名单外次之（命中保护名单时带标注）；全白名单返回
// nil。全部违规目标被 allow_paths/项目内锚定前缀豁免时返回 paths 空而 allow
// 非空的命中（evalRules/analyzeFilePath 折为放行留痕）。
func (a *analysis) pathHit(paths []string) *ruleHit {
	violations, varHeads, opaque, ambig, juncEsc, allowReleased, protectHit := a.classifyPaths(paths)
	if len(varHeads) > 0 {
		return &ruleHit{paths: varHeads, note: noteVarHead}
	}
	// 档 0 空引号目标（2026-11-24）：与 varhead/opaque 同层 deny 升格，
	// 文案区分（「写入目标不明确」vs 变量全路径展开/设备路径）。
	if len(ambig) > 0 {
		return &ruleHit{paths: ambig, note: noteAmbigTarget}
	}
	if len(opaque) > 0 {
		return &ruleHit{paths: opaque, note: noteOpaquePath}
	}
	// junction 写穿（批次 D）：解析后逃出项目根（含别名根）的目标，与档 0
	// 同层 deny 升格（文案走 reasonWriteDeny junction 分支）。
	if len(juncEsc) > 0 {
		return &ruleHit{paths: juncEsc, note: noteJunction}
	}
	if len(violations) == 0 {
		if len(allowReleased) == 0 {
			return nil
		}
		return &ruleHit{allow: allowReleased}
	}
	h := &ruleHit{paths: violations, cwd: a.cwd}
	if protectHit {
		h.note = noteProtect
		h.protect = true // 独立于 note 单值：R-write deny 化后标注经此字段传递（noteProtect 留给 R-del ask 面）
	}
	return h
}

func (a *analysis) allowed(n string) bool {
	if isTempMarked(n) || isNullMarked(n) {
		return true
	}
	for _, t := range a.nrm.tempDirs {
		if prefixMatch(n, t) {
			return true
		}
	}
	for _, r := range a.roots {
		if prefixMatch(n, r) {
			return true
		}
	}
	return false
}

// allowListed 报告归一化目标是否命中 allow_paths 白名单（只在项目/临时区
// 白名单失手后检查——deny 组判定不经此面，白名单只服务 R-write/R-del
// 豁免，致命项 1）。
func (a *analysis) allowListed(n string) bool {
	return allowEntryHit(a.allows, n)
}

// HostSubChecker 宿主子会话判定注入点（2026-11-16，宿主子会话围栏待遇）：
// guardRun 进程内绑定为 IsHostSubsession(dataRoot, ...)；nil=全部按非宿主
// 处理（默认，agent 沙箱等无数据根调用方零改动）。命中时白名单只对项目内
// 目标继续豁免（项目内本就放行，撤销无感），项目外目标翻转回 ask 流（cmd
// 层出口对宿主子会话折 deny-hostsub）。
var HostSubChecker func(sessionID string) bool

// hostSubWhitelistRevoked 报告白名单豁免对归一化目标 n 是否失效（只在
// allowListed 命中后才调用，常态路径零额外开销）：宿主子会话（Checker 注入
// 且判定会话命中）+ 目标在项目根之外 → 白名单不豁免。tempDirs 豁免不经此面
// （allowed 先短路，与白名单撤销无关）。
func (a *analysis) hostSubWhitelistRevoked(n string) bool {
	if HostSubChecker == nil || !HostSubChecker(a.session) {
		return false
	}
	for _, r := range a.roots {
		if prefixMatch(n, r) {
			return false // 项目内目标：白名单撤销与否放行结论一致
		}
	}
	return true
}

func (a *analysis) inProtect(n string) bool {
	for _, p := range a.protects {
		if prefixMatch(n, p) {
			return true
		}
	}
	return false
}

// ---- 分段器（引号感知） ----

// segment 是命令链的一段；piped=本段与前段以单个 | 相连（管道链，
// xargs rm 上游路径传播用；|| 是逻辑或不算管道）。
type segment struct {
	text  string
	piped bool
}

// ---- heredoc 正文剥离（2026-10-30） ----

// stripHeredocBodies 剔除命令文本里的 heredoc 正文（连同独占的终止符行），
// 保留头行与终止符之后的命令文本。
//
// Why：heredoc 正文是 stdin 数据，不是命令文本。不剥离则两处误判——①正文里的
// `;`、`|` 被 splitSegments 当分隔符切段；②正文里的路径与重定向写法被当写目标。
// 实证（2026-10-30 本会话两次提交被自己的围栏拒绝）：git commit 走 heredoc 传
// 提交消息时，正文的「token」一词触发 R-gitsecret、正文并列的操作符写法触发
// R-write。正文按 bash 语义就是数据，剥离是正确语义，不是放宽拦截面。
//
// 语义按 bash：`<<`/`<<-` 后跟可选空白与（可引号包裹的）终止符；正文从该行
// 结束后开始，到 trim 后等于终止符的行为止（`<<-` 额外允许前导 tab）。未找到
// 终止符=正文到文本末尾（该命令本就是未闭合等待态）。同一行多个 heredoc
// 只认首个：第二个起的正文归属有歧义且实际极少，宁可漏剥（余下正文仍按命令
// 文本判定，fail-closed 方向）。引号段内的 `<<` 是字面量，不触发剥离。
func stripHeredocBodies(s string) string {
	if !strings.Contains(s, "<<") {
		return s
	}
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		out = append(out, lines[i])
		delim, stripTabs, ok := heredocOpener(lines[i])
		if !ok {
			continue
		}
		// 正文整段丢弃：跳过直到（含）终止符行；外层 i++ 随之越过终止符。
		for i++; i < len(lines); i++ {
			line := lines[i]
			if stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == delim {
				break
			}
		}
	}
	return strings.Join(out, "\n")
}

// heredocOpener 从一行命令文本提取 heredoc 终止符。识别 `<<EOF`、`<<-EOF`、
// `<< 'EOF'`、`<<"EOF"`；`<<<`（herestring，同行取值无正文）与缺少名称的
// `<<` 返回 ok=false。引号段内的 `<<` 跳过（字面量）。
func heredocOpener(line string) (delim string, stripTabs bool, ok bool) {
	var quote byte
	for i := 0; i+1 < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			continue
		case '<':
		default:
			continue
		}
		if line[i+1] != '<' {
			continue
		}
		if i+2 < len(line) && line[i+2] == '<' {
			continue // <<<：herestring
		}
		if i > 0 && line[i-1] == '\\' {
			continue // \<\<：转义字面
		}
		j := i + 2
		if j < len(line) && line[j] == '-' {
			stripTabs = true
			j++
		}
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j >= len(line) {
			return "", false, false
		}
		if q := line[j]; q == '\'' || q == '"' {
			k := strings.IndexByte(line[j+1:], q)
			if k <= 0 {
				return "", false, false
			}
			return line[j+1 : j+1+k], stripTabs, true
		}
		k := j
		for k < len(line) && !strings.ContainsRune(" \t;&|()<>", rune(line[k])) {
			k++
		}
		if name := line[j:k]; name != "" {
			return name, stripTabs, true
		}
		return "", false, false
	}
	return "", false, false
}

// splitSegments 引号感知拆分命令链：引号外的 &&、||、;、| 是段分隔符，
// 引号内的是字面量。空段丢弃。
func splitSegments(s string) []segment {
	var segs []segment
	var b strings.Builder
	nextPiped := false
	cut := func(isPipe bool) {
		if t := strings.TrimSpace(b.String()); t != "" {
			segs = append(segs, segment{text: t, piped: nextPiped})
		}
		b.Reset()
		nextPiped = isPipe
	}
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		switch c {
		case '\'', '"':
			j := closeQuote(runes, i, c)
			b.WriteString(string(runes[i : j+1]))
			i = j
		case '\\':
			if i+1 < len(runes) { // 转义符连同被转义字符原样保留
				b.WriteString(string(runes[i : i+2]))
				i++
			} else {
				b.WriteRune(c)
			}
		case ';':
			cut(false)
		case '&':
			if i+1 < len(runes) && runes[i+1] == '&' {
				cut(false)
				i++
			} else {
				b.WriteRune(c) // 单 &（后台符）不拆段：契约只拆四种分隔符
			}
		case '|':
			switch {
			case i+1 < len(runes) && runes[i+1] == '|':
				cut(false) // || 逻辑或
				i++
			case i > 0 && runes[i-1] == '>':
				// `>|`（noclobber 强制覆盖）紧跟 > 的 | 是重定向操作符的一部分，
				// 不是管道：拆段会把目标切成下一段而丢失写目标（2026-10-30
				// `echo x >|/e/out` 实测漏拦）。
				b.WriteRune(c)
			default:
				cut(true) // 管道
			}
		default:
			b.WriteRune(c)
		}
	}
	if t := strings.TrimSpace(b.String()); t != "" {
		segs = append(segs, segment{text: t, piped: nextPiped})
	}
	return segs
}

// closeQuote 返回 from 位置开引号对应的闭引号下标（越界返回末下标，
// 未闭合段吃到底，fail-open 由上层空 token 吸收）。
func closeQuote(runes []rune, from int, quote rune) int {
	i := from + 1
	for i < len(runes) {
		if runes[i] == quote {
			return i
		}
		if quote == '"' && runes[i] == '\\' && i+1 < len(runes) {
			i++ // 双引号内 \" 是转义闭引号，跳过
		}
		i++
	}
	return len(runes) - 1
}

// ---- 分词器（引号感知） ----

// tokenize 把一段命令拆成 tokens：单双引号内容整体（剥引号），裸词 \<c>
// 转义为字面。引号紧贴的相邻片段拼成一个 token。
func tokenize(s string) []string {
	toks, _ := tokenizeMasked(s)
	return toks
}

// tokenizeMasked 与 tokenize 同一分词，另返回逐 token 掩码 redirLive[i]：
// token i 是否含「语法上真构成重定向」的 >。三版分权（2026-11-23）：
//   - 裸词面 >（引号外、未转义）恒为操作符 → live；
//   - 单引号段内 > 是字面参数 → 不 live（bash 永不展开）；
//   - 双引号段内 > 仅当本段把该引号串交给解释器重新求值（-c/-e/-Command/
//     -EncodedCommand 实参）才 live。bash 自身双引号内 > 永远字面——2026-11-23
//     实测 `cmake --build … | grep -E "vcxproj -> F:"` 因「双引号一律 live」
//     被判写 F 盘根而弹 ask（误报）；而 `powershell -Command "gci 2> $null"`
//     的变量展开面（$null 可被环境赋值成敏感路径）仍需拦，故按「脚本实参」
//     保留 live，见 scriptRereadsQuoted。
//
// 不变量：redirLive 与 toks 等长；live 蕴含 token 非空。
func tokenizeMasked(s string) (toks []string, redirLive []bool) {
	var b strings.Builder
	bareLive, quoteLive, substLive := false, false, false
	var bareMask, quoteMask, substMask []bool
	flush := func() {
		if b.Len() > 0 {
			toks = append(toks, b.String())
			bareMask = append(bareMask, bareLive)
			quoteMask = append(quoteMask, quoteLive)
			substMask = append(substMask, substLive)
			b.Reset()
			bareLive, quoteLive, substLive = false, false, false
		}
	}
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; c {
		case ' ', '\t', '\n', '\r':
			flush()
		case '\'', '"':
			j := closeQuote(runes, i, c)
			var q strings.Builder
			for k := i + 1; k < j; k++ {
				if c == '"' && runes[k] == '\\' && k+1 < j && runes[k+1] == '"' {
					q.WriteRune('"')
					k++
					continue
				}
				if c == '"' {
					if runes[k] == '>' {
						quoteLive = true
					}
					// 双引号内 $()/反引号在 bash 真执行（region 内写目标由
					// redirectTargets 递归提取）；单引号段永不展开，不置位。
					if runes[k] == '`' || (runes[k] == '$' && k+1 < j && runes[k+1] == '(') {
						substLive = true
					}
				}
				if c == '\'' && runes[k] == '$' && runes[k-1] != '\\' {
					// 单引号内 $ 永不展开（M1 ⑥ 误报修复）：以 \$ 标记落 token，
					// 与裸词 \$ 同通道按字面判；源串 '\$' 的前导 \ 不重复加。
					q.WriteRune('\\')
				}
				q.WriteRune(runes[k])
			}
			b.WriteString(q.String()) // 单引号字面内容不置 live：字面参数
			i = j
		case '\\':
			// bash 裸词语义：仅元字符前的 \ 是转义；F:\proj 的 \p 保留
			// 字面（MSYS 对无转义意义的反斜杠原样传递）。
			if i+1 < len(runes) {
				if runes[i+1] == '$' {
					// \$ 字面 $（M1 ⑥ 误报修复）：保留 \$ 转义标记进 token，
					// varhead/tailHasDotDot/normalize 按字面 $ 处理；不置
					// live（转义后的 $ 也不是 $() 替换位，与 \> 同口径）。
					b.WriteRune('\\')
					b.WriteRune('$')
				} else if runes[i+1] == '\\' && i+2 < len(runes) && runes[i+2] == '$' {
					// \\$ 折叠歧义消解：bash 语义 = 字面 \ + 展开 $，写成 /$
					// 防 \$ 转义标记被冒用（折叠后的 \ 紧贴 $ 会被下游误读
					// 成转义字面 $ → 展开 var 逃出围栏）。
					b.WriteRune('/')
					i++
				} else if isShellMeta(runes[i+1]) {
					b.WriteRune(runes[i+1]) // \> 转义=字面，不置 live
				} else {
					b.WriteRune(c)
					b.WriteRune(runes[i+1])
				}
				i++
			} else {
				b.WriteRune(c)
			}
		default:
			if c == '>' {
				bareLive = true
			}
			if c == '`' || (c == '$' && i+1 < len(runes) && runes[i+1] == '(') {
				substLive = true
			}
			b.WriteRune(c)
		}
	}
	flush()
	redirLive = make([]bool, len(toks))
	rereads := scriptRereadsQuoted(toks)
	for i := range toks {
		redirLive[i] = bareMask[i] || substMask[i] || (quoteMask[i] && rereads)
	}
	return toks, redirLive
}

// scriptInlineFlags 解释器 × 内联脚本标志（小写；-E 经 ToLower 归入 -e）。
// 命中=后续引号实参会被该解释器按命令/代码语法重新求值，引号内 > 才是真
// 重定向候选。powershell 的 -e/-ec 是 -EncodedCommand 缩写；cmd 的 /c 不是
// 内联代码但会重新按 cmd 规则分词（既有 cmdCInnerText 已专项处理，此处
// 保留 live 与之同向）。
var scriptInlineFlags = map[string]map[string]bool{
	"powershell": {"-command": true, "-c": true, "-encodedcommand": true, "-enc": true, "-ec": true, "-e": true},
	"pwsh":       {"-command": true, "-c": true, "-encodedcommand": true, "-enc": true, "-ec": true, "-e": true},
	"cmd":        {"c": true, "k": true, "/c": true, "/k": true, "//c": true, "//k": true},
	"bash":       {"-c": true},
	"sh":         {"-c": true},
	"zsh":        {"-c": true},
	"dash":       {"-c": true},
	"ksh":        {"-c": true},
	"python":     {"-c": true},
	"python3":    {"-c": true},
	"py":         {"-c": true},
	"node":       {"-e": true, "--eval": true, "-p": true, "--print": true},
	"deno":       {"eval": true},
	"bun":        {"-e": true, "--eval": true},
	"perl":       {"-e": true},
	"ruby":       {"-e": true},
	"php":        {"-r": true},
}

// wrapperHeads 命令包装器：真正的命令头在其后（sudo env FOO=1 python -c …）。
var wrapperHeads = map[string]bool{
	"sudo": true, "doas": true, "env": true, "nohup": true,
	"time": true, "exec": true, "timeout": true, "nice": true,
}

// shellScriptHosts 把内联脚本文本按 shell 语法重新求值（递归 analyze）的
// 宿主集合：`bash -c 'echo x > /e/out/f'` 的外层单引号只挡外层展开，内层
// shell 仍按自己的语法解释重定向。cmd 有专门 cmdCInnerText 路径（cmd 分词
// 规则不同），powershell 走 PS 方言分析器，语言宿主走不透明载荷分析。
var shellScriptHosts = map[string]bool{
	"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true,
}

// inlineScript 提取解释器内联脚本实参：host=命令头（小写 basename，跳过
// 环境赋值与包装器），script=内联标志（-c/-e/…）后的首个实参原文。
func inlineScript(toks []string) (host, script, flag string, ok bool) {
	i := 0
	for i < len(toks) {
		t := toks[i]
		if isEnvAssignToken(t) {
			i++
			continue
		}
		bn := baseName(t)
		if !wrapperHeads[bn] {
			break
		}
		i++
		if bn == "timeout" && i < len(toks) && isTimeoutDuration(toks[i]) {
			i++
		}
	}
	if i >= len(toks) {
		return "", "", "", false
	}
	host = strings.ToLower(baseName(toks[i]))
	flags, known := scriptInlineFlags[host]
	if !known {
		return "", "", "", false
	}
	for j := i + 1; j < len(toks); j++ {
		lt := strings.ToLower(toks[j])
		if flags[lt] {
			if j+1 < len(toks) {
				return host, toks[j+1], lt, true
			}
			return "", "", "", false
		}
		if !strings.HasPrefix(toks[j], "-") && !strings.HasPrefix(toks[j], "/") {
			return "", "", "", false
		}
	}
	return "", "", "", false
}

// scriptRereadsQuoted 判定本段命令是否把引号实参交给解释器重新求值
// （见 tokenizeMasked 三版分权）。跳过环境变量赋值与包装器后取命令头；
// 在脚本实参出现前（首个非 flag token 之前）找到内联脚本标志即命中。
func scriptRereadsQuoted(toks []string) bool {
	i := 0
	for i < len(toks) {
		t := toks[i]
		if isEnvAssignToken(t) {
			i++
			continue
		}
		bn := baseName(t)
		if !wrapperHeads[bn] {
			break
		}
		i++
		if bn == "timeout" && i < len(toks) && isTimeoutDuration(toks[i]) {
			i++ // timeout 5s cmd …：时长不是命令头
		}
	}
	if i >= len(toks) {
		return false
	}
	flags, ok := scriptInlineFlags[strings.ToLower(baseName(toks[i]))]
	if !ok {
		return false
	}
	for _, t := range toks[i+1:] {
		if flags[strings.ToLower(t)] {
			return true
		}
		if !strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "/") {
			return false // 已到达脚本实参：标志未在实参前出现=非内联形态
		}
	}
	return false
}

// isTimeoutDuration 粗判 timeout 的时长实参（5 / 5s / 1.5m / 100ms）。
func isTimeoutDuration(t string) bool {
	if t == "" {
		return false
	}
	body := strings.TrimRight(t, "smh")
	if body == "" {
		return false
	}
	dot := false
	for _, r := range body {
		switch {
		case r >= '0' && r <= '9':
		case r == '.' && !dot:
			dot = true
		default:
			return false
		}
	}
	return true
}

// closeSubst / findBacktick 供 redirectTargets（rules.go）region 感知配平
// 子命令用（2026-10-13 二版：分词器不再递归，二者改由写目标面调用）。
// closeSubst 找 open（$() 的 '(' 下标）对应的匹配 ')'：跳过单/双引号跨度
// （closeQuote）、\ 转义对与成对反引号；'(' 递增 / ')' 递减嵌套计数。
// limit 是搜索上界（开区间，通常=token 末端）：未闭合或引号/反引号配对
// 越界时保守返回 limit（子命令内容视作吃到底，影响由调用方吸收）。
func closeSubst(runes []rune, open, limit int) int {
	nest := 1
	i := open + 1
	for i < limit {
		switch r := runes[i]; r {
		case '\'', '"':
			q := closeQuote(runes, i, r)
			if q >= limit {
				return limit
			}
			i = q + 1
		case '\\':
			i += 2
		case '`':
			end := findBacktick(runes, i+1, limit)
			if end < 0 {
				return limit // 未配对反引号：其余内容视作不透明
			}
			i = end + 1
		case '(':
			nest++
			i++
		case ')':
			nest--
			if nest == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return limit
}

// findBacktick 返回 [from, limit) 内首个未转义反引号的下标（无则 -1）；
// \x 转义对整体跳过（反斜杠转义的反引号不算配对起点）。
func findBacktick(runes []rune, from, limit int) int {
	for i := from; i < limit; i++ {
		if runes[i] == '\\' {
			i++
			continue
		}
		if runes[i] == '`' {
			return i
		}
	}
	return -1
}

// ---- 路径参数提取 ----

// stripRedirects 过滤重定向 token（>、2>、>>、2>&1 及独立目标词），
// 防 `rm build > /e/log` 把日志目标误判为删除参数。
func stripRedirects(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	skipNext := false
	for _, t := range tokens {
		if skipNext {
			skipNext = false
			continue
		}
		i := strings.IndexAny(t, "><")
		if i < 0 {
			out = append(out, t)
			continue
		}
		if head := t[:i]; head != "" && !isASCIIDigits(head) {
			continue // 形如 a>b 的复合词：不判=漏拦删除参数（fail-open 方向，非保守）
		}
		if strings.TrimLeft(t[i:], "><") == "" {
			skipNext = true // 纯操作符：目标在下一 token
		}
		// 其余（内联目标 /dev/null、&1）整 token 丢弃
	}
	return out
}

// unixPathArgs 提取 rm 族参数中的路径：跳过 - 开头 flag，-- 之后全收。
func unixPathArgs(args []string) []string {
	var paths []string
	endOfFlags := false
	for _, a := range args {
		if endOfFlags {
			paths = append(paths, a)
			continue
		}
		if a == "--" {
			endOfFlags = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		paths = append(paths, a)
	}
	return paths
}

// winPathArgs 提取 del/rd/erase 参数中的路径：Windows flag 是 /x 形态。
func winPathArgs(args []string) []string {
	var paths []string
	for _, a := range args {
		if strings.HasPrefix(a, "/") || strings.HasPrefix(a, "-") {
			continue
		}
		paths = append(paths, a)
	}
	return paths
}

// psPathArgs 提取 Remove-Item 参数中的路径：开关型 flag 跳过，
// -Path/-LiteralPath 的值收为路径。
func psPathArgs(args []string) []string {
	var paths []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.EqualFold(a, "-Path") || strings.EqualFold(a, "-LiteralPath"):
			if i+1 < len(args) {
				paths = append(paths, args[i+1])
				i++
			}
		case strings.HasPrefix(a, "-"):
			// -Recurse/-Force 等开关
		default:
			paths = append(paths, a)
		}
	}
	return paths
}

// findPathArgs 提取 find 的搜索路径：第一个非 flag 参数（-name 的值可能
// 被误收，但 bare 名判 cwd 相对=项目内，误收方向安全）。
func findPathArgs(args []string) []string {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		return []string{a}
	}
	return nil
}

// xargsDeleteArgs 简单相邻判定：跳过 xargs 自身 flag 后首个 token 是
// rm 族 → 返回其后的参数切片。
func xargsDeleteArgs(toks []string) ([]string, bool) {
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if strings.HasPrefix(t, "-") {
			continue
		}
		if unixDeleteCmds[baseName(t)] {
			return toks[i+1:], true
		}
		return nil, false
	}
	return nil, false
}

// cmdCInnerText 从原始段文本按词边界提取 cmd //c（MSYS 转义形态）/cmd
// /c、/k 之后的内层命令子串（引号原样保留）。不走 token 级提取：bash 的
// tokenize 会把引号串折叠成单 token，而 cmd /c 收到参数后按自己的规则
// 重新按空格分词，两级语义不同。
func cmdCInnerText(segText string) (string, bool) {
	lower := strings.ToLower(segText)
	for _, flag := range []string{"//c", "/c", "//k", "/k"} { // 长形优先
		for idx := 0; idx < len(lower); {
			i := strings.Index(lower[idx:], flag)
			if i < 0 {
				break
			}
			i += idx
			before := i == 0 || isASCIISpace(segText[i-1])
			end := i + len(flag)
			after := end >= len(segText) || isASCIISpace(segText[end])
			if before && after { // /c 不匹配 //c 尾半（前是 / 非空白）
				return strings.TrimSpace(segText[end:]), true
			}
			idx = i + len(flag)
		}
	}
	return "", false
}

// flattenQuotes 拍平 cmd 内层串的引号：cmd /c 的引号仅分组不分词级保护，
// 拍平后按空格分词；含空格路径会被拆词 → 白名单外 → 保守拦（方向安全）。
func flattenQuotes(s string) string {
	return strings.ReplaceAll(s, `"`, "")
}

func smartJoin(tokens []string) string {
	parts := make([]string, len(tokens))
	for i, t := range tokens {
		if strings.ContainsAny(t, " \t") {
			parts[i] = `"` + t + `"`
		} else {
			parts[i] = t
		}
	}
	return strings.Join(parts, " ")
}

// upstreamPaths 收集与本段管道相连的前置段操作路径：piped 标记记在
// 管道消费者段上，向前收集直到非管道边界（&&/;/|| 切断传播）。
// `find /e/x | xargs rm` 的删除目标=find 的搜索路径。
func upstreamPaths(segs []segment, i int) []string {
	var paths []string
	for j := i - 1; j >= 0 && segs[j+1].piped; j-- {
		toks := tokenize(segs[j].text)
		if len(toks) == 0 {
			continue
		}
		switch baseName(toks[0]) {
		case "rm", "rmdir", "unlink", "shred", "trash":
			paths = append(paths, unixPathArgs(stripRedirects(toks[1:]))...)
		case "find":
			if ps := findPathArgs(toks[1:]); len(ps) > 0 {
				paths = append(paths, ps...)
			} else {
				paths = append(paths, ".")
			}
		case "ls", "dir", "gci", "get-childitem", "get-item", "gi":
			// PowerShell 列表/取项产物作为下游删除目标（`gci X | ri`）。
			if ps := psFirstPositional(toks[1:]); len(ps) > 0 {
				paths = append(paths, ps...)
			}
		}
	}
	return paths
}

// ---- 路径归一化 ----

// normalizer 把各形态路径 token（MSYS 挂载/Windows/env 变量/~/相对/通配符）
// 归一化为小写正斜杠形态再比对（致命项 3：混合形态+分隔符边界）。
type normalizer struct {
	cwd      string // 归一化 cwd（相对路径基准）
	tempDirs []string
	// nodePath=true 表示路径由 Node 的 path.resolve 解析（Write/Edit 工具面），
	// 没有 MSYS 语义：以 `/` 起头不走盘符挂载与 /tmp 映射。零值=false 即 Bash
	// 面，既有调用方行为不变。
	nodePath bool
}

func newNormalizer(cwd string, tempDirs []string) *normalizer {
	// cwd/tempDirs 统一走 normBase（含 MSYS 盘符转换）：stdin cwd 为 MSYS
	// 形态（/f/proj）时 cleanJoin 结果须与 roots（盘符形态）同型比对，
	// 漏转换则项目内相对路径误判外部（缺口 B，致命项 5 四点之一）。
	n := &normalizer{cwd: normBase(cwd)}
	for _, t := range tempDirs {
		if strings.TrimSpace(t) != "" {
			n.tempDirs = append(n.tempDirs, normBase(t))
		}
	}
	return n
}

// normalize 归一化单个路径 token。
func (n *normalizer) normalize(token string) string {
	t := strings.TrimSpace(token)
	if t == "" {
		return ""
	}
	// \$ 转义字面 $（M1 ⑥）：仅 Bash 命令面剥标记按字面相对路径判。路径值
	// 面（Write/Edit，nodePath=Node path.resolve 语义）不剥——值里前导 `\$`
	// 无 bash 转义语义，恢复按盘根相对/变量头处理（修 3 RB1：Write
	// file_path="\$Recycle.Bin\x" 字面化后曾误判项目内 allow）。
	if !n.nodePath {
		t = stripEscDollarMark(t)
	}
	// `\\?\` 长路径前缀剥离（批次 D 2026-11-26）：`\\?\C:\x` 剥后按普通盘符
	// 形态走既有判定（原样落入下方相对分支被 cleanJoin 折进 cwd=项目内假象
	// 放行，实测绕过）；`\\?\UNC\server\share` 还原 UNC。只处理绝对形态，
	// 相对路径语义零扰动。叠了几层就剥几层（`\\?\` 接 `\\?\F:\x`）：只剥一层
	// 时剩下的半截会被下面的通配符规则当成项目外（tester 第七轮：真叠层写
	// 项目内被误拦）。
	longPrefix := false
	for {
		stripped := stripWinLongPrefix(t)
		if stripped == t {
			break
		}
		t, longPrefix = stripped, true
	}
	if isNullDevice(t) {
		return nullMark
	}
	// Write/Edit 面（Node 解析路径）：以 `/` 起头不是 MSYS 盘符挂载，也不是
	// /tmp——按绝对形态保守判外。此前照 Bash 面解读，`/f/<项目内路径>` 被当成
	// 项目内放行，而 Node 实际解析到 F:\f\…（tester 第七轮）。UNC 形态不进此
	// 分支，仍按 UNC 走下面既有判定。
	if n.nodePath && strings.HasPrefix(t, "/") && !isUNCPath(t) {
		return cleanLower(t)
	}
	// 通配符：取字面目录前缀（* 前部分）；空前缀=bare 名（cwd 相对=项目内）。
	if i := strings.IndexAny(t, "*?"); i >= 0 {
		t = t[:i]
		if t == "" || t == "." {
			if longPrefix {
				return "/" // `\\?\*`：前缀后面没有盘符，不是一个能落盘的项目内路径
			}
			return path.Join(n.cwd, "*")
		}
		// 截断后只剩分隔符且不止一个（`\\*\x`、`//?*` 这类以两个分隔符起头
		// 的写法）：是 UNC/设备路径一类的绝对形态，不是能折进 cwd 的相对目录，
		// 按绝对形态保守判外——原样 cleanJoin 会把它折成 cwd 本身=项目内假象。
		// 单个 `\*` 是 bash 转义后的字面星号（cwd 相对），不在此列。
		if len(t) >= 2 && strings.Trim(t, "\\/") == "" {
			return cleanLower(t)
		}
	}
	if rest, ok := tempPrefix(t); ok {
		if len(n.tempDirs) > 0 {
			return joinRest(n.tempDirs[0], rest) // 以首个成员为锚展开；余段里的 .. 相对该锚点解析
		}
		return joinRest(tempMark, rest) // env 缺失：仍在临时目录之下才保留 temp 标记
	}
	if rest, ok := homePrefix(t); ok {
		if h := homeDir(); h != "" {
			return joinRest(h, rest)
		}
		return cleanLower("~" + strings.ReplaceAll(rest, "\\", "/")) // env 缺失字面 → 非白名单
	}
	if isUNCPath(t) {
		return cleanLower(t) // UNC（\\server\share、//server/share）：明确项目外绝对路径（批次 D）
	}
	if len(t) >= 2 && t[1] == ':' && isASCIILetter(t[0]) {
		return cleanLower(t) // Windows 盘符形态 c:\x、C:/x
	}
	if m := msysDriveRoot(t); m != t {
		return cleanLower(m) // MSYS 盘符挂载 /e、/e/x（转换提取见 msysDriveRoot）
	}
	if strings.HasPrefix(t, "/") {
		return cleanLower(t) // 其余绝对 POSIX 路径（非白名单 → 保守拦）
	}
	// 单个 `\` 起头、后面不是分隔符，或通配符截断后只剩它自己（`\code\x`、
	// `\*`）：Windows 语义是「当前盘盘根相对」= F:\code\x（Node path.resolve
	// 实测），不是 cwd 相对——按 cwd 相对折算等于「项目内」假象，Write 面写
	// 项目外被放行（2026-12-16 探测）。基准是盘符形态时挂到该盘盘根下再
	// 判定；基准不是盘符形态（POSIX）时 `\` 是普通文件名字符，不进本分支。
	// bash 裸词里元字符前的 `\c` 已由分词器转义成 `c`，到不了这里。
	if isDriveForm(n.cwd) && len(t) >= 1 && t[0] == '\\' && (len(t) == 1 || !isWinSep(t[1])) {
		return path.Join(n.cwd[:3], strings.TrimPrefix(cleanLower(t), "/"))
	}
	return cleanJoin(n.cwd, t) // 相对路径
}

// isDriveForm 报告归一化后的基准路径是否盘符形态（`f:/x`、`f:/`）。
func isDriveForm(n string) bool {
	return len(n) >= 3 && isASCIILetter(n[0]) && n[1] == ':' && n[2] == '/'
}

// displayForm 渲染显示层用的明确绝对路径形态（ask/deny 文案展示，与判定
// 归一化 normalize 独立两套）：相对 → cwd join+Clean 折叠 ..；MSYS /e/x →
// e:/x；~ → HOME 展开；反斜杠 → 正斜杠；盘符/POSIX 绝对形态统一小写正斜
// 杠。解析不了的形态优雅回退原样（含 $ 变量——判定面 $TMP/$HOME 白名单与
// 未知 $VAR 升格是判定语义，显示层不做 getenv 展开，getenv 值可能与判定
// 锚定基准不一致反而误导；设备文件无文件系统路径语义；通配符形态判定面
// 取 * 前缀折叠，显示保真不折叠），禁 panic/空串。致命项 1：禁复用
// tempPrefix/homePrefix 判定专用分类映射（那些产 <temp> 类标签非路径）。
func displayForm(raw, cwd string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.Contains(t, "$") || isNullDevice(t) {
		return t
	}
	if strings.ContainsAny(t, "*?") {
		return t
	}
	if t == "~" || (len(t) > 1 && t[0] == '~' && (t[1] == '/' || t[1] == '\\')) {
		h := homeDir()
		if h == "" {
			return t
		}
		return joinRest(h, t[1:]) // 余段里的 .. 相对家目录解析，与判定同形态
	}
	t = stripWinLongPrefix(t) // \\?\ 剥前缀（批次 D）：显示与判定同形态
	if isUNCPath(t) {
		return cleanLower(t) // UNC 形态（批次 D）：POSIX 绝对形态显示
	}
	if len(t) >= 2 && t[1] == ':' && isASCIILetter(t[0]) {
		return cleanLower(t) // Windows 盘符形态 C:\a\b、C:/a/b
	}
	if m := msysDriveRoot(t); m != t {
		return cleanLower(m) // MSYS 盘符挂载 /e、/e/x → e:/x
	}
	if strings.HasPrefix(t, "/") {
		return cleanLower(t) // 其余 POSIX 绝对路径（/usr/bin 等）
	}
	if cb := normBase(cwd); isDriveForm(cb) && len(t) >= 2 && t[0] == '\\' && !isWinSep(t[1]) {
		return path.Join(cb[:3], cleanLower(t[1:])) // 盘根相对 \code\x → F:/code/x：显示与判定同形态
	}
	if cb := normBase(cwd); cb != "" {
		return cleanJoin(cb, t) // 相对路径按 cwd 解析（normBase 兼容 MSYS cwd）
	}
	return t // cwd 不可用：相对路径无法解析，原样
}

// prefixMatch 带分隔符边界的前缀命中：n==root 或 n 位于 root/ 之下
// （防 /f/proj-evil 误命中 /f/proj，致命项 3）。
func prefixMatch(n, root string) bool {
	if root == "" {
		return false
	}
	return n == root || strings.HasPrefix(n, root+"/")
}

func isTempMarked(n string) bool {
	return n == tempMark || strings.HasPrefix(n, tempMark+"/")
}

func isNullMarked(n string) bool {
	// 标记无子路径形态：/dev/fd/N 族在 isNullDevice 判定后整族折叠到
	// 同一 nullMark（数字尾巴不保留），此处仍是整 token 比对。
	return n == nullMark
}

// isNullDevice 识别无文件系统副目标的设备 token（大小写不敏感）：
// POSIX /dev/null、MSYS 裸 dev/null、Windows nul 精确形态；/dev/stderr、
// /dev/stdout、/dev/tty（fd 1/2 与终端的惯用别名，精确形态，含 MSYS 裸
// 形态）；/dev/fd/N（N 非空全数字——写端落到已打开 fd，无新建文件）。
// 红线：/dev/ 前缀整体不放开——/dev/newfile、/dev/fd/../x、带路径前缀
// 的 /x/nul、nul.txt 都不是设备形态，不走此白名单。
func isNullDevice(t string) bool {
	lt := strings.ToLower(t)
	switch lt {
	case "/dev/null", "dev/null", "nul",
		"/dev/stderr", "dev/stderr",
		"/dev/stdout", "dev/stdout",
		"/dev/tty", "dev/tty":
		return true
	}
	for _, p := range [...]string{"/dev/fd/", "dev/fd/"} {
		if !strings.HasPrefix(lt, p) {
			continue
		}
		if rest := lt[len(p):]; rest != "" && isASCIIDigits(rest) {
			return true
		}
	}
	return false
}

// isNetDevice 识别 bash 网络伪设备写目标（`/dev/tcp/<host>/<port>`、
// `/dev/udp/<host>/<port>`，含 MSYS 裸 dev/ 形态）：bash 在这两个前缀上
// 直接打开 socket，不落任何文件系统对象。2026-11-24 用户实测
// `echo > /dev/tcp/192.0.2.10/22` 被 R-write 当"项目外写入"弹窗——
// 语义上它既不是写到项目外，也不是需要批准的写操作。host/port 由 bash
// 运行时解析（可含变量/服务名），故按前缀整族识别，不做分段校验。
func isNetDevice(t string) bool {
	lt := strings.ToLower(strings.TrimSpace(t))
	for _, p := range [...]string{"/dev/tcp/", "dev/tcp/", "/dev/udp/", "dev/udp/"} {
		if strings.HasPrefix(lt, p) {
			return true
		}
	}
	return false
}

// isUnknownDevTarget 判定 /dev/ 下无法解析归属的设备/伪路径写目标
// （2026-11-24 用户拍板「没写明白的全拒，写明白的才弹提示」）：已知无副作用
// 族（null/stdout/stderr/tty/fd/N）与网络族（tcp/udp）已在前面放行，剩下的
// /dev/ 目标既可能是设备节点也可能是拼写错误的伪设备，静态无法核验 →
// 走 noteOpaquePath 直接拒绝，不弹批准窗。n 须为归一化形态。
func isUnknownDevTarget(n string) bool {
	if !strings.HasPrefix(n, "/dev/") && !strings.HasPrefix(n, "dev/") {
		return false
	}
	return !isNullDevice(n) && !isNetDevice(n)
}

// trimTrailSyntax 剥离 token 尾部粘连的裸 shell 语法字符 ) ; &（重复剥
// 直至无）：$() 子 shell 闭合处 `2>/dev/null)` 的重定向目标尾部粘 `)`，
// 分词器只按空白切词不识别括号，整串不匹配 isNullDevice 精确形态 → 项目
// 外 ask 误弹（2026-10-11 Mac 实证；c427254 伪设备修复的粘尾变体）。语义
// 依据：POSIX bash 裸词尾部的 ) ; & 恒为语法元字符（文件名字符须引号/
// 转义形态），尾剥不改变真实写目标；中间/头部一律不剥（/dev/nulle 的
// 字母非语法）。调用面仅限空设备/白名单判定与写目标提取——非白名单仍按
// 既有项目外判定，保守方向不变。残留边界：引号内容已在分词期剥壳合流，
// 目标侧引号出身不可辨——quoted 字面目标（>'/dev/null)'）剥后恰为设备
// 形态时放行（写 /dev 造伪设备文件属超长尾，接受）。
func trimTrailSyntax(t string) string {
	return strings.TrimRight(t, ");&")
}

// cleanLower 统一形态：反斜杠→正斜杠、小写、path.Clean（消 ./ ../）。
func cleanLower(p string) string {
	p = foldLower(p)
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

// foldLower 只统一形态（反斜杠→正斜杠、小写、去首尾空白），不清理 . 与 ..
// ——需要保留余段里 ../ 的调用方用它。
func foldLower(p string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
}

// joinRest 把「锚点根 + 余段」拼起来之后再整体清理：余段里的 .. 必须相对
// 锚点根解析。此前两段各自清理，余段开头的 ../ 被单独清掉（path.Clean
// "/../x"="/x"），`$TMP/../x` 就成了 `$TMP/x`，又落回临时目录白名单（tester
// 第七轮：`rm -rf $TMP/../../..` 够得到用户主目录，被直接放行）。
func joinRest(base, rest string) string {
	return path.Clean(foldLower(base) + "/" + strings.TrimLeft(foldLower(rest), "/"))
}

// msysDriveRoot 把 MSYS 盘符挂载形态（/e、/e/x）转 Windows 盘符形态
// （e:/x）；非该形态原样返回（m==p 可判未命中）。原为 normalize 的
// token 分支内联逻辑，2026-09-19 提取为公共函数——stdin cwd/项目根/
// temp/protect 基准与命令 token 可能来自不同侧（ZCode payload Windows
// 形态、bash cwd MSYS 形态），基准归一化漏一处则误判形态转移而非消除
// （缺口 B，致命项 5）。三字符以上 /eusers 等非斜杠续接形态不转（防
// 误吞非盘符绝对路径）。
func msysDriveRoot(p string) string {
	if len(p) >= 2 && p[0] == '/' && isASCIILetter(p[1]) && (len(p) == 2 || p[2] == '/') {
		return string(p[1]) + ":" + p[2:]
	}
	return p
}

// normBase 基准路径（projectRoot/cwd/tempDir/protectDir）统一归一化：
// 先 MSYS 盘符转换再 cleanLower。四类基准全走此函数（致命项 5）。
func normBase(p string) string {
	return cleanLower(msysDriveRoot(strings.TrimSpace(p)))
}

// cleanJoin 归一化 join（base 可能 Windows 形态；rest 可能带前导分隔符）。
func cleanJoin(base, rest string) string {
	if rest == "" {
		return cleanLower(base)
	}
	return path.Join(cleanLower(base), cleanLower(rest))
}

func normalizeAll(ps []string) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		if n := normBase(p); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// tempPrefix 识别系统临时区形态：/tmp、$TMP、$TEMP、${TMP}、${TEMP}
// （前缀或全等，大小写不敏感）。返回剩余部分。
func tempPrefix(t string) (string, bool) {
	if rest, ok := envPrefix(t, tempPrefixForms); ok {
		return rest, true
	}
	if strings.EqualFold(t, "/tmp") {
		return "", true
	}
	if len(t) > 4 && (t[4] == '/' || t[4] == '\\') && strings.EqualFold(t[:4], "/tmp") {
		return t[4:], true
	}
	return "", false
}

// homePrefix 识别家目录形态：~、~/x、$HOME、${HOME}、$USERPROFILE、
// ${USERPROFILE}。返回剩余部分（~ 后含分隔符与否都归一到 / 开头）。
func homePrefix(t string) (string, bool) {
	if t == "~" || (len(t) > 1 && t[0] == '~' && (t[1] == '/' || t[1] == '\\')) {
		return strings.ReplaceAll(t[1:], "\\", "/"), true
	}
	return envPrefix(t, homePrefixForms)
}

func envPrefix(t string, forms []string) (string, bool) {
	for _, p := range forms {
		if strings.EqualFold(t, p) {
			return "", true
		}
		if len(t) > len(p) && (t[len(p)] == '/' || t[len(p)] == '\\') && strings.EqualFold(t[:len(p)], p) {
			return t[len(p):], true
		}
	}
	return "", false
}

// homeDir 运行时推导 home（USERPROFILE 优先/HOME 兜底；os.Getenv 非磁盘
// IO，纯 env 读）。
func homeDir() string {
	if h := os.Getenv("USERPROFILE"); h != "" {
		return h
	}
	return os.Getenv("HOME")
}

// baseName 取命令 basename（/usr/bin/rm、C:\tools\rm.exe 调用形态），
// 小写。exe 后缀不剥（rm.exe 非本仓删除形态，保守不识别）。
func baseName(s string) string {
	s = strings.ReplaceAll(s, "\\", "/")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	return strings.ToLower(s)
}

func hasTokenFold(tokens []string, want string) bool {
	for _, t := range tokens {
		if strings.EqualFold(t, want) {
			return true
		}
	}
	return false
}

// afterTokenFold 返回 want（大小写不敏感）之后的参数切片。
func afterTokenFold(tokens []string, want string) ([]string, bool) {
	for i, t := range tokens {
		if strings.EqualFold(t, want) {
			return tokens[i+1:], true
		}
	}
	return nil, false
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func isASCIISpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// isShellMeta 报告裸词中 \ 下一字符是否 shell 元字符（仅这些前缀的 \
// 是转义符；反斜杠出现在 MSYS/Windows 路径里时按字面保留）。
func isShellMeta(c rune) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\'', '"', '\\', '$', '`',
		';', '&', '|', '(', ')', '<', '>', '*', '?', '~', '{', '}', '!':
		return true
	}
	return false
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// knownVarForms 已识别的变量形态（temp/home 白名单语义），其余 $NAME
// 一律视为不可核验。
var knownVarForms = append(append([]string{}, tempPrefixForms...), homePrefixForms...)

// hasUnknownVar 报告路径 token 是否含未识别的 $NAME/${NAME} 展开形态
// （已知名单 $TMP/$TEMP/$HOME/$USERPROFILE 及花括号体除外）。只作用于
// 路径位置 token（flag 已在参数提取阶段跳过，修复轮 ② 约束）。
func hasUnknownVar(t string) bool {
	return unknownVarStart(t) >= 0
}

// unknownVarStart 返回首个未识别 $NAME/${NAME} 展开形态的起始字节下标
// （无则 -1；字节下标恒落 '$' ASCII 边界，切片安全）。classifyPaths 用它
// 截取 $VAR 之前的字面子串 p[:vs] 作锚定前缀（R1 语义：vs==0=首段即变量
// 升格 deny，否则按锚定前缀归类）；deny 面（matchRedirectSrc 等）只用
// 布尔形态，语义不变。
func unknownVarStart(t string) int {
	for i := 0; i < len(t); i++ {
		if t[i] != '$' {
			continue
		}
		if i > 0 && escDollarMark(t, i-1) {
			continue // \$（转义/单引号字面 $，M1 ⑥）：非展开位，按字面处理
		}
		rest := t[i+1:]
		if strings.HasPrefix(rest, "{") {
			if end := strings.Index(rest, "}"); end > 1 {
				if !isKnownVarForm(t[i : i+end+2]) {
					return i
				}
				i += end + 1 // 跳过整个 ${...}
			}
			continue // 不闭合的 ${：字面量
		}
		n := varNameLen(rest)
		if n > 0 && !isKnownVarForm(t[i:i+1+n]) {
			return i
		}
		i += n
	}
	return -1
}

// tailHasDotDot 报告锚定前缀之后的原文里是否还有「向上一级」风险段（按两
// 种分隔符切段判，整段恰为 .. 或粘连成形才算；..hidden、a..b 不算）。
// lit 为锚定前缀字面串，其尾点用于夹点判定（`$TMP/.$Y./z` 的前导点在锚定
// 段内，tail 本身看不到）。三类风险面（2026-12-18 M1 ②③④⑥）：
//   - 整段恰为 ..（既有口径）；
//   - 段内 .. 与变量展开位粘连：..$Y（段首前缀）、$X../$X..$Y/${X}..（展开
//     位后缀）、.$Y.（段首尾双夹点）——变量可空时与相邻点粘连恰成 ..，与
//     $EMPTY../y 既有 ask 口径一致；展开位后接单个字面（$X..y）不成向上一
//     级，不判；
//   - ${X:-..} 类花括号默认值：剥操作符（:-/-/:+/:=/=/?) 后按同规则判余段。
//
// 切段由 splitVarSegs 完成：连续分隔符天然折叠（$X//$Y../y）、${...} 花括号
// 体（默认值可含分隔符）不切断（${X:-../..}）；展开后紧贴最后变量名即向上
// 一级的既有结论（$X../y、$X$Y../y 等，2026-12-17 评审缺陷 2）由逐段扫描
// 等价覆盖。段内无反斜杠（splitVarSegs 以 `\` 为分隔符切段），`\$` 字面
// 语义不在本函数判定，由 unknownVarStart 的 escDollarMark 承担。
func tailHasDotDot(lit, tail string) bool {
	leadDot := strings.HasSuffix(lit, ".")
	for k, seg := range splitVarSegs(tail) {
		if segHasDotDot(seg, k == 0 && leadDot) {
			return true
		}
	}
	return false
}

// splitVarSegs 按 / 与 \ 切段（连续分隔符折叠为一次切断）；${...} 花括号体
// 并入当前段不切断，体内默认值由 segHasDotDot 递归判。不闭合的 ${ 按字面。
func splitVarSegs(s string) []string {
	var segs []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			segs = append(segs, b.String())
			b.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '$' && i+1 < len(s) && s[i+1] == '{' {
			if end := strings.IndexByte(s[i+2:], '}'); end >= 0 {
				b.WriteString(s[i : i+3+end])
				i += 2 + end
				continue
			}
		}
		if c == '/' || c == '\\' {
			flush()
			continue
		}
		b.WriteByte(c)
	}
	flush()
	return segs
}

// segHasDotDot 判单段是否「向上一级」风险；leadDot=段前紧贴字面 .（锚定段
// 尾点，夹点形态 .$Y. 的前半）。
func segHasDotDot(seg string, leadDot bool) bool {
	if seg == ".." {
		return true
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] != '$' {
			continue
		}
		next := 0 // 变量展开位结束后的下一字节下标
		if rest := seg[i+1:]; strings.HasPrefix(rest, "{") {
			end := strings.IndexByte(rest, '}')
			if end < 0 {
				continue // 不闭合的 ${：字面量
			}
			body := rest[1:end]
			def := stripBraceOp(body[varNameLen(body):])
			for _, dseg := range splitVarSegs(def) {
				if segHasDotDot(dseg, false) {
					return true // ${X:-..} 默认值即向上一级（M1 ②）
				}
			}
			next = i + 1 + end + 1
		} else {
			n := varNameLen(rest)
			if n == 0 {
				continue // `$` 后非变量名字符：字面量
			}
			next = i + 1 + n
		}
		// 后缀粘连（M1 ④）：展开位后紧贴 ..，且 .. 收段或再接变量——变量为
		// 空时恰成 ..（$X../y、$X..$Y、${X}..）；接字面（$X..y）不成向上一级。
		if next+1 < len(seg) && seg[next] == '.' && seg[next+1] == '.' &&
			(next+2 == len(seg) || seg[next+2] == '$') {
			return true
		}
		// 段首前缀粘连（M1 ④）：段首 .. 紧贴变量（..$Y）——变量为空时恰成 ..。
		if i == 2 && seg[0] == '.' && seg[1] == '.' {
			return true
		}
		// 夹点（M1 ④）：段首点 + 变量 + 段尾点（.$Y.，含锚定尾点的
		// $TMP/.$Y.）——变量为空时恰成 ..；段中夹点（a.$b.c）粘出的 a..c
		// 非向上一级，不判。
		if dotBefore := (i == 1 && seg[0] == '.') || (i == 0 && leadDot); dotBefore &&
			next == len(seg)-1 && seg[next] == '.' {
			return true
		}
		i = next - 1 // 循环自增后落在展开位末尾，继续扫后续变量
	}
	return false
}

// stripBraceOp 剥花括号参数展开操作符前缀（M1 ②）：默认值/替代值形态
// ${X:-d} ${X-d} ${X:+a} ${X:=d} ${X=d} ${X?e}——变量未设/为空时 d/a 落盘，
// 判定面按剥后余段判向上一级。
func stripBraceOp(s string) string {
	for _, op := range []string{":-", ":+", ":=", "-", "="} {
		if strings.HasPrefix(s, op) {
			return s[len(op):]
		}
	}
	if strings.HasPrefix(s, "?") {
		return s[1:]
	}
	return s
}

// escDollarMark 报告 t[j]（必为 '\'）是否「紧贴字面 $」的转义标记（M1 ⑥，
// 分词器对裸词 \$ 与单引号内 $ 的保留形态）：仅串首或 `/` 之后的 \ 计——
// Windows 路径分隔语境的 \$（D:\web\${name}、cmd del C:\$x）不是转义，变量
// 语义照旧，杜绝 PS/cmd 判定面被字面化放宽。
func escDollarMark(t string, j int) bool {
	return t[j] == '\\' && j+1 < len(t) && t[j+1] == '$' && (j == 0 || t[j-1] == '/')
}

// stripEscDollarMark 剥掉 escDollarMark 命中的转义反斜杠：归一化按字面 $
// 相对路径处理（bash `\$X/y`、`rm '$X/y'` = 项目内字面 $ 目录，M1 ⑥）。
func stripEscDollarMark(t string) string {
	if !strings.Contains(t, "\\$") {
		return t
	}
	var b strings.Builder
	b.Grow(len(t))
	for j := 0; j < len(t); j++ {
		if escDollarMark(t, j) {
			continue
		}
		b.WriteByte(t[j])
	}
	return b.String()
}

func isKnownVarForm(tok string) bool {
	for _, p := range knownVarForms {
		if strings.EqualFold(tok, p) {
			return true
		}
	}
	return false
}

// varNameLen 返回 shell 变量名的合法字符连续长度（字母/数字/下划线）。
func varNameLen(s string) int {
	n := 0
	for n < len(s) && (isASCIILetter(s[n]) || (s[n] >= '0' && s[n] <= '9') || s[n] == '_') {
		n++
	}
	return n
}

// ---- cmd 层辅助（运行时推导，禁编译期绝对路径——项目不变量 1） ----

// EnvTempDirs 返回进程 env 的 TEMP/TMP（去空去重；hook 进程继承 ZCode env）。
func EnvTempDirs() []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range []string{"TEMP", "TMP"} {
		v := strings.TrimSpace(os.Getenv(k))
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out
}

// ProtectDirs 从 --data 数据根（db 子目录）推导保护名单：数据根、数据根
// 同盘 .zcode_tool 工具目录、~/.zcode、~/.agents。仅用于 ask/deny 提示
// 文案，不打开库（领域致命项 4/6）。
func ProtectDirs(dataDir string) []string {
	var out []string
	add := func(p string) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if strings.TrimSpace(dataDir) != "" {
		add(filepath.Dir(strings.TrimSpace(dataDir))) // db/ → 数据根
		if vol := filepath.VolumeName(strings.TrimSpace(dataDir)); vol != "" {
			add(vol + `\.zcode_tool`)
		}
	}
	if h := homeDir(); h != "" {
		add(filepath.Join(h, ".zcode"))
		add(filepath.Join(h, ".agents"))
	}
	return out
}
