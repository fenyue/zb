// rules.go：围栏规则层——[]rule 框架（id/匹配函数/action/理由模板）、
// 内置规则（R-del=ask；R-write=ask 组匹配+命中升格 deny（项目外
// 写入 ask→deny 化）；R-taskkill/R-pyc/R-sed/R-redirect-src/R-gitsecret/
// R-secret=deny，末者仅 Write/Edit content 面）、Bash 写类
// 目标提取器、ask 决策 JSON 渲染。
// 规则清单与理由要点见项目设计文档。

package guard

import (
	"encoding/json"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// rule 单条围栏规则：match 命中返回违规信息（nil=未命中）；action=命中
// 档位（deny 规则组先判、ask 组后判——判定次序契约，见 guard.analyze）；
// reason=中文理由模板（渲染后按 reasonMaxRunes 截断）。redirLive=逐 token
// 掩码（tokenizeMasked：token 是否含引号外未转义的 >；引号段/转义内的 >
// 是字面参数非操作符），供重定向目标提取类规则区分真假操作符。
type rule struct {
	id     string
	action Decision
	match  func(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit
	reason func(h *ruleHit) string
}

// ruleHit 单段命中：paths=违规目标（纯命令形态规则可空）；note=模板选路
// 标注（首段变量 deny 升格/写面 deny 化/管道不可核验/保护名单命中）；
// allow=被 allow_paths 白名单或项目内锚定前缀豁免的目标（paths 空而
// allow 非空=全量豁免，折为放行留痕）。
type ruleHit struct {
	paths []string
	note  string
	allow []string
	// protect 命中 zb 保护名单（pathHit 置位；note 单值语义不动——R-del
	// 仍按 noteProtect 走 ask+标注，R-write deny 化后标注经此字段传递）。
	protect bool
	// cwd 判定时工作目录原始入参（显示层 displayForm 相对路径解析基准；
	// 判定面用 nrm.cwd 归一化形态，此处保留原始串供文案回显）。
	cwd string
}

const (
	noteNone = "" // 常规白名单外命中
	// noteVarHead 首段即未展开变量（$MYDATA/x）：锚定前缀为空=归属完全无法
	// 判定 → ask 规则（R-write/R-del）据此把档位升格为 deny（R1 语义重构，
	// 2026-09-18 用户拍板「不能展开就直接拒绝并给说明」；evalRules/
	// analyzeFilePath 两出口均按此 note 折 deny）。
	noteVarHead = "varhead"
	// noteWriteDeny R-write deny 化（2026-10-21 用户拍板）：项目外写入不再
	// 弹窗，直接拒绝+引导文案（改道项目内 tmp//TEMP，或 zb rule allow add
	// 白名单出口）。matchWrite 对常规违规与保护名单命中置位（varHead 优先
	// 不覆盖），evalRules 据此升格；R-del 不置位（删除保留人工批准面）。
	noteWriteDeny = "writedeny"
	notePipe      = "pipe"    // xargs rm 目标来自管道输入，不可静态核验
	noteProtect   = "protect" // 命中 zb 保护名单（数据根/工具目录/.zcode 环境）
	noteOpaque    = "opaque"  // 不透明执行载荷（-EncodedCommand 解码失败）
	// noteOpaquePath /dev/ 下不可解析的设备/伪路径写目标（2026-11-24 用户拍板
	// 「没写明白的全拒，写明白的才弹提示」）：与 noteVarHead 同走 deny 升格，
	// 但文案区分（变量拼路径 vs 设备路径不可核验）。
	noteOpaquePath = "opaquepath"
	// noteAmbigTarget 空引号/纯空白引号字面量写目标（`> ""`/`> ''`/`> "  "`，
	// 2026-11-24 档 0「目标不明确恒 deny，闲时/正常一致」）：该 token 在
	// 分词器剥引号后为空被静默丢弃，matchWrite 以段原文扫描补回；与
	// varhead/opaque 同层 deny 升格，文案走「写入目标不明确」分支
	// （reasonWriteDeny）。note 非规则 ID：规则表零膨胀（领域致命项 4）。
	noteAmbigTarget = "ambigtarget"
	// noteJunction junction/符号链接写穿（批次 D 2026-11-26）：壳层预解析把
	// 「文本上落在项目根前缀内」的目标替换到真实路径后逃出项目根（含别名
	// 根）——文本归属与物理归属背离=围栏不可核验面，与档 0 同层 deny 升格
	// （含逃到系统临时区的形态：写穿面的放行语义只认项目根，临时区豁免是
	// 字面归属豁免）。解析失败的候选壳层不进 JunctionMap，查不到=字面原判定
	// （fail-open，禁把解析失败升格 deny）。evalRules/analyzeFilePath 两出口
	// 折 deny，文案走 reasonWriteDeny junction 分支。
	noteJunction = "junction"
)

// denyRules 危险命令形态规则（判定次序第一遍；任一段命中即整条 deny）。
// 组内次序=计划清单序（首命中返回，次序仅影响同段多命中时报哪条）。
var denyRules = []rule{
	{id: "R-taskkill", action: DecisionDeny, match: matchTaskkill, reason: reasonTaskkill},
	{id: "R-pyc", action: DecisionDeny, match: matchPyc, reason: reasonPyc},
	{id: "R-sed", action: DecisionDeny, match: matchSed, reason: reasonSed},
	{id: "R-redirect-src", action: DecisionDeny, match: matchRedirectSrc, reason: reasonRedirectSrc},
	{id: "R-gitsecret", action: DecisionDeny, match: matchGitSecret, reason: reasonGitSecret},
	{id: "R-sleep", action: DecisionDeny, match: matchSleep, reason: reasonSleep},
	// 执行纪律强制化两条（2026-11-16，task/2026-11-16-zb-执行纪律强制化.md）：
	// 组序居末——既有面（R-sed 全拦/R-redirect-src 集含文档脚本类）命中 ID
	// 不变，本组补集外后缀（.cc/.cxx/.tsx/.mjs 等）与非项目锚定形态，并在
	// R-sed 被 builtin_overrides 关闭后兜底拦源码目标。R-shell-cmd-msys 不
	// 在本组：cmd 段在 segVerdict 提前递归内层串（guard.go），判定挂该分支。
	{id: "R-shell-write-src", action: DecisionDeny, match: matchWriteSrc, reason: reasonWriteSrc},
	{id: "R-sed-in-place-src", action: DecisionDeny, match: matchSedInPlaceSrc, reason: reasonSedInPlaceSrc},
}

// askRules 项目外改动面规则（判定次序第二遍）。R-del 命中输出 ask JSON 弹
// 用户（删除保留人工批准面）；R-write 命中经 noteWriteDeny 升格 deny
// （2026-10-21 ask→deny 化，evalRules 折档）。不透明载荷两条 2026-11-24 用户
// 拍板 ask→deny：不可静态核验的形态不再弹窗，直接拒绝并引导用项目内绝对路径
// 或可解析的相对路径重试。
var askRules = []rule{
	{id: "R-del", action: DecisionAsk, match: matchDel, reason: reasonDelAsk},
	{id: "R-write", action: DecisionAsk, match: matchWrite, reason: reasonWriteDeny},
	{id: "R-opaque-exec", action: DecisionDeny, match: matchOpaqueExec, reason: reasonOpaqueExec},
	{id: "R-inline-write", action: DecisionDeny, match: matchInlineWrite, reason: reasonInlineAsk},
}

// ---- ask 面：R-del（原删除围栏，deny→ask） ----

// matchDel 判定删除目标是否在项目根 ∪ tempDirs 之外（rm 族/find -delete/
// xargs rm/del 族/PowerShell Remove-Item 及 2026-11-23 扩面的 PS 全动词表；
// 原删除围栏语义定稿，动作改 ask）。
func matchDel(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	var paths []string
	switch baseName(toks[0]) {
	case "rm", "rmdir", "unlink", "shred", "trash":
		paths = unixPathArgs(stripRedirects(toks[1:]))
	case "find":
		if hasTokenFold(toks, "-delete") {
			paths = findPathArgs(toks[1:])
			if len(paths) == 0 {
				paths = []string{"."} // find 无路径参数默认搜索 cwd
			}
		}
	case "xargs":
		if sub, ok := xargsDeleteArgs(toks); ok {
			paths = unixPathArgs(stripRedirects(sub))
			if len(paths) == 0 {
				paths = upstreamPaths(segs, i) // 目标来自管道输入：取上游段路径
			}
			if len(paths) == 0 {
				return &ruleHit{note: notePipe}
			}
		}
	case "del", "rd", "erase":
		// Windows 原生命令在 bash 里出现于 cmd //c 内层串（递归路径），
		// 也容忍直写形态；flag 是 /q /s 单斜杠形态。
		paths = fencePSPaths(winPathArgs(stripRedirects(toks[1:])))
	}
	// bash 其它删除语义（2026-11-23 三版补面）：mv 源端被移走=原位置删除；
	// rsync --delete 在目的端删文件。
	paths = append(paths, mvDeleteTargets(toks)...)
	if baseName(toks[0]) == "rsync" {
		_, d := rsyncTargets(toks)
		paths = append(paths, d...)
	}
	// PowerShell 方言面（2026-11-23）：直接 cmdlet/别名、powershell -Command
	// 实参、-EncodedCommand 解码文本；管道输入（gci X | Remove-Item）走上游。
	scripts, _, _ := psScripts(toks)
	if len(scripts) > 0 {
		vars := psVarsFrom(segs, i) // 前置段的 $p='F:\x' 字面量赋值
		for _, code := range scripts {
			_, d := psTargets(code, segs[i].piped, vars, func() []string {
				return upstreamPaths(segs, i)
			})
			paths = append(paths, d...) // \$ 归一在 psTargets 返回处（fencePSPaths）
		}
	}
	if len(paths) == 0 {
		return nil // 非删除段忽略
	}
	return a.pathHit(dedupStrings(paths))
}

// ---- ask 面：R-write（项目外写目标；命中升格 deny，2026-10-21 deny 化） ----

// matchWrite 判定 Bash 写类目标是否在项目根 ∪ tempDirs 之外（原 A6 ask；
// 2026-10-21 用户拍板 ask→deny 化：项目外写入直接拒绝+引导文案，删除面
// R-del 仍 ask）。覆盖：> / >> 重定向目标、cp/mv/install 的目标端（源端
// 读放行）、touch/tee 的全部文件参数。常规违规与保护名单命中（protect
// 标注经 h.protect 传递）均置 noteWriteDeny 升格；首段变量保持
// noteVarHead（同升格但走全路径展开文案）。
func matchWrite(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	paths := writeTargets(toks, redirLive)
	// 档 0 空引号目标补提取（2026-11-24）：token 流硬契约不动，段原文扫描。
	paths = append(paths, emptyQuotedRedirectTargets(segs[i].text)...)
	// PowerShell 方言写面（2026-11-23）：动词表/别名/.NET 方法/-Command
	// 实参/-EncodedCommand 解码文本；前置段的变量字面量赋值先行收集。
	scripts, _, _ := psScripts(toks)
	if len(scripts) > 0 {
		vars := psVarsFrom(segs, i)
		for _, code := range scripts {
			w, _ := psTargets(code, segs[i].piped, vars, func() []string {
				return upstreamPaths(segs, i)
			})
			paths = append(paths, w...) // \$ 归一在 psTargets 返回处（fencePSPaths）
		}
	}
	h := a.pathHit(dedupStrings(paths))
	if h != nil && len(h.paths) > 0 && h.note != noteVarHead && h.note != noteOpaquePath && h.note != noteAmbigTarget && h.note != noteJunction {
		h.note = noteWriteDeny
	}
	return h
}

// emptyQuotedRedirectTargets 扫描段原文中的「重定向操作符 + 独立空引号词」
// 形态（档 0，2026-11-24）：> / >> / 2> 的目标为 `""`/`”`/`"  "` 时，
// 分词器剥引号后 token 为空被静默丢弃（token 流与 HEAD 逐字节一致的硬契约
// 不动），写目标由此漏出——此前 `echo x > ""` 判 allow。仅 matchWrite 调用
// （R-del 等其他面的 token 流行为零变更）。排除面：`> $f` 走既有 varhead
// 锚定语义；重定向后完全无目标（`echo x >`）是 bash 语法错误不会执行，且
// 防误伤 2>&1 fd dup（>& / &>2 除外面）。判定：引号外的裸 >（\> 转义与引号
// 内字面 > 除外）→ 跳过空白 → 独立引号跨度（'/"）且内芯 TrimSpace 为空且
// 闭合引号后是分隔符/串尾 → 返回引号词原文（deny 文案展示原始形态）。
func emptyQuotedRedirectTargets(s string) []string {
	var out []string
	runes := []rune(s)
	n := len(runes)
	for i := 0; i < n; i++ {
		switch r := runes[i]; r {
		case '\\':
			i++ // \> 转义：字面大于号，非操作符
		case '\'', '"':
			i = closeQuote(runes, i, r) // 引号跨度整段跳过：内层 > 是字面/内层目标归 redirectTargets
		case '>':
			j := i + 1
			if j < n && runes[j] == '>' {
				j++ // >> 追加：目标同为不明确形态，纳入档 0
			}
			if j < n && runes[j] == '&' {
				continue // >& / 2>& fd dup：非文件目标
			}
			for j < n && (runes[j] == ' ' || runes[j] == '\t') {
				j++
			}
			if j >= n || (runes[j] != '\'' && runes[j] != '"') {
				continue
			}
			q := runes[j]
			k := closeQuote(runes, j, q)
			if k <= j || strings.TrimSpace(string(runes[j+1:k])) != "" {
				continue // 内芯非空：正常目标，走既有提取面
			}
			if k+1 < n && !isSegBoundaryRune(runes[k+1]) {
				continue // 闭合引号紧贴后续词（""x）：拼接词非独立空目标
			}
			out = append(out, string(runes[j:k+1]))
			i = k
		}
	}
	return out
}

// isSegBoundaryRune 报告 rune 是否为词边界（空白与 shell 元字符）：空引号
// 词独立性判定用。
func isSegBoundaryRune(r rune) bool {
	return strings.ContainsRune(" \t\n\r;|&()<>", r)
}

// writeTargets 提取一段命令的全部写目标。
func writeTargets(toks []string, redirLive []bool) []string {
	var out []string
	out = append(out, redirectTargets(toks, redirLive)...)
	out = append(out, copyTargets(toks)...)
	out = append(out, touchTeeTargets(toks)...)
	out = append(out, extraWriteTargets(toks)...)
	return out
}

// extraWriteTargets bash 其它写动词（2026-11-23 三版补面，矩阵实测漏放）：
// rsync 目的端 / tar 建包-f 或解包-C / curl -o / wget -O / mkdir / ln 链接名 /
// dd of= / truncate。只收「语法上确定被写」的实参。
func extraWriteTargets(toks []string) []string {
	switch baseName(toks[0]) {
	case "rsync":
		w, _ := rsyncTargets(toks)
		return w
	case "tar":
		return tarTargets(toks)
	case "curl":
		return curlTargets(toks, []string{"-o", "--output", "--output-dir"})
	case "wget":
		return curlTargets(toks, []string{"-O", "--output-document", "-P", "--directory-prefix"})
	case "mkdir":
		return mkdirTargets(toks)
	case "ln":
		return lnTargets(toks)
	case "dd":
		for _, t := range toks[1:] {
			if strings.HasPrefix(strings.ToLower(t), "of=") && len(t) > 3 {
				return []string{t[3:]}
			}
		}
	case "truncate":
		var out []string
		for i := 1; i < len(toks); i++ {
			if toks[i] == "-s" || toks[i] == "--size" {
				i++
				continue
			}
			if strings.HasPrefix(toks[i], "-") {
				continue
			}
			out = append(out, toks[i])
		}
		return out
	}
	return nil
}

// rsyncTargets 目的端（末操作数）与 --delete 删除面。
func rsyncTargets(toks []string) (writes, dels []string) {
	var ops []string
	for _, t := range toks[1:] {
		if strings.HasPrefix(t, "-") {
			continue
		}
		ops = append(ops, t)
	}
	if len(ops) < 2 {
		return nil, nil
	}
	dest := ops[len(ops)-1]
	writes = []string{dest}
	if hasTokenFold(toks, "--delete") || hasTokenFold(toks, "--delete-excluded") {
		dels = []string{dest}
	}
	return writes, dels
}

// tarTargets 建包（-c）写 -f 归档；解包（-x）写 -C 目录（缺省 cwd）。
func tarTargets(toks []string) []string {
	create := hasTokenFold(toks, "--create") || hasClusterLetter(toks, 'c')
	extract := hasTokenFold(toks, "--extract") || hasTokenFold(toks, "--get") || hasClusterLetter(toks, 'x')
	archive := flagValue(toks, "f", "file")
	chdir := flagValue(toks, "C", "directory")
	switch {
	case extract && chdir != "":
		return []string{chdir}
	case extract:
		return []string{"."} // 解到 cwd（项目内则放行）
	case create && archive != "":
		return []string{archive}
	}
	return nil
}

// hasClusterLetter 短 flag 簇是否含字母 letter（-xzf、-c、-C 不算——'C' 大写
// 是带值标志，簇字母只认小写模式字母）。
func hasClusterLetter(toks []string, letter byte) bool {
	for _, t := range toks[1:] {
		if len(t) < 2 || t[0] != '-' || t[1] == '-' {
			continue
		}
		body := t[1:]
		// -C x / -f x 是带值标志，其字母不参与模式簇判定。
		if strings.EqualFold(body, "C") || strings.EqualFold(body, "f") {
			continue
		}
		for k := 0; k < len(body); k++ {
			c := body[k]
			if c == letter {
				return true
			}
			if c < 'a' || c > 'z' {
				break
			}
		}
	}
	return false
}

// flagValue 取带值短/长标志的值：-f x / -fx / -czf x / --file x / --file=x。
// 短 flag 在簇内任意位置都认（tar 的 f/C 常与模式字母同簇）。
func flagValue(toks []string, short, long string) string {
	lg := "--" + long
	want := short[0]
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t == lg:
			if i+1 < len(toks) {
				return toks[i+1]
			}
		case strings.HasPrefix(t, lg+"="):
			return strings.TrimPrefix(t, lg+"=")
		case len(t) >= 2 && t[0] == '-' && t[1] != '-':
			body := t[1:]
			if k := strings.IndexByte(body, want); k >= 0 {
				if k+1 < len(body) {
					return body[k+1:]
				}
				if i+1 < len(toks) {
					return toks[i+1]
				}
			}
		}
	}
	return ""
}

// curlTargets 取 -o/--output 等带值标志的输出目标（curl/wget 共用形态）。
func curlTargets(toks []string, flags []string) []string {
	var out []string
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		for _, f := range flags {
			if t == f {
				if i+1 < len(toks) {
					out = append(out, toks[i+1])
					i++
				}
				break
			}
			if strings.HasPrefix(f, "--") && strings.HasPrefix(t, f+"=") {
				out = append(out, strings.TrimPrefix(t, f+"="))
				break
			}
		}
	}
	return out
}

// mkdirTargets mkdir 的全部目录操作数（-m/--mode 的值不是路径）。
func mkdirTargets(toks []string) []string {
	var out []string
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if t == "--" {
			return append(out, toks[i+1:]...)
		}
		if strings.HasPrefix(t, "-") {
			if t == "-m" || t == "--mode" {
				i++
			}
			continue
		}
		out = append(out, t)
	}
	return out
}

// lnTargets 链接名=写目标（-t DIR 时全部操作数落该目录）。
func lnTargets(toks []string) []string {
	ops, tdir := cpOperands(toks)
	if tdir != "" {
		return []string{tdir}
	}
	if len(ops) >= 1 {
		return []string{ops[len(ops)-1]}
	}
	return nil
}

// ---- deny 面：R-opaque-exec（不可见执行载荷，2026-11-23；2026-11-24 ask→deny） ----

// matchOpaqueExec 兜「内容不可见」的执行形态：powershell -File 指向项目外
// 的脚本（guard 热路径不读脚本内容）、-EncodedCommand 解码失败。项目内
// -File 由 pathHit 白名单自然放行。编码命令解码成功时由 PS 方言分析器
// （R-write/R-del）接管，本规则不重复命中。
func matchOpaqueExec(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	_, file, opaque := psScripts(toks)
	if file != "" {
		return a.pathHit([]string{file})
	}
	if opaque {
		return &ruleHit{note: noteOpaque}
	}
	return nil
}

func reasonOpaqueExec(h *ruleHit) string {
	if len(h.paths) > 0 {
		return "【zb 围栏】已拒绝：执行项目外 PowerShell 脚本（内容不可见，围栏无法核验）：\n  - " +
			strings.Join(h.paths, "\n  - ") +
			"\n请改用项目内绝对路径或可解析的相对路径执行；需要脚本时放进项目内 tmp/ 后再跑。"
	}
	return "【zb 围栏】已拒绝：PowerShell 编码命令不可解析（-EncodedCommand 不透明，围栏无法核验其读写面）。\n请改用 -Command 明文，并用项目内绝对路径或可解析的相对路径操作。"
}

// ---- ask 面：R-inline-write（解释器内联载荷写面，2026-11-23） ----

// matchInlineWrite 解释器内联脚本（python -c / node -e / perl -e / ruby -e /
// php -r）含项目外绝对路径 ∧ 写删语义时命中；perl -i 族就地改写按写目标
// 判定（sed 有专门 deny 规则，perl 此前整面漏拦）。
func matchInlineWrite(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	var paths []string
	if host, script, _, ok := inlineScript(toks); ok && !shellScriptHosts[host] {
		paths = append(paths, inlineRiskTargets(host, script)...)
	}
	if baseName(toks[0]) == "perl" && perlInPlace(toks) {
		paths = append(paths, perlInPlaceTargets(toks)...)
	}
	if len(paths) == 0 {
		return nil
	}
	return a.pathHit(dedupStrings(paths))
}

// perlInPlace 判定 perl 是否带 -i 族（-i / -pi / -i.bak 等，"i" 在 flag 字母簇内）。
func perlInPlace(toks []string) bool {
	for _, t := range toks[1:] {
		if len(t) < 2 || t[0] != '-' || strings.HasPrefix(t, "--") {
			continue
		}
		body := t[1:]
		if i := strings.IndexAny(body, ".="); i >= 0 {
			body = body[:i]
		}
		if body == "" {
			continue
		}
		alpha := true
		for _, r := range body {
			if r < 'a' || r > 'z' {
				alpha = false
				break
			}
		}
		if alpha && strings.Contains(body, "i") {
			return true
		}
	}
	return false
}

// perlInPlaceTargets perl -i 的文件操作数（跳过 flag 与 -e/-E 的脚本串）。
func perlInPlaceTargets(toks []string) []string {
	var out []string
	for k := 1; k < len(toks); k++ {
		t := toks[k]
		if t == "--" {
			out = append(out, toks[k+1:]...)
			break
		}
		if strings.HasPrefix(t, "-") {
			lb := strings.ToLower(t)
			if lb == "-e" || lb == "--" || strings.HasPrefix(lb, "-e") {
				k++ // 脚本串（-e 's/x/y/'）不是路径
			}
			continue
		}
		out = append(out, t)
	}
	return out
}

func reasonInlineAsk(h *ruleHit) string {
	return "【zb 围栏】已拒绝：不透明脚本/就地改写命令的写删目标不可核验（项目外或变量拼接路径）：\n  - " +
		strings.Join(h.paths, "\n  - ") +
		"\n请改用项目内绝对路径或可解析的相对路径操作（不要用变量拼接/编码载荷规避路径解析）；需要脚本时写成项目内文件再执行。"
}

// ---- deny 面（Write/Edit）：R-secret 密钥内容写入防护（2026-10-21，
// task/2026-10-21-zb-会话临时白名单与程序化审计.md） ----

// secretContentRule 单条密钥形态规则：name=对外规则名（opensync 输出用），
// prefix=左边界规则的密钥前缀（命中区间剥掉被正则吃进的前置边界字符），
// re=形态正则。
type secretContentRule struct {
	name   string
	prefix string
	re     *regexp.Regexp
}

// secretContentRes 高置信密钥形态正则集：只对 Write/Edit 的 content 生效
// （ApplyPatch 在壳层与 Write/Edit 同分流，content 同进本匹配面；Bash 命令
// 面不查——grep 密钥正则本身、日志检视等场景误报面大，只拦落盘动作）。
// 长度档=真 key 的实际形态（sk- 20+、ghp_/gho_ 30+、github_pat_
// 30+、AKIA 16、xox 10+），私钥块按 PEM 头整段命中。
// 左边界（2026-12-16）：sk-/ghp_/gho_ 前须是行首或非字母数字——否则文件名
// 里「…sk-」接长后缀（ta 开头、后面接长文件名和日期的写法）会被当成密钥。
// 2026-12-17 github_pat_ 同口径补齐（最后补齐的一条；AKIA/private-key/
// slack-token 三条同样无左边界——形态前缀全局唯一即边界，无需左界）。
var secretContentRes = []secretContentRule{
	{name: "sk-key", prefix: "sk-", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])sk-[A-Za-z0-9_-]{20,}`)},
	{name: "ghp-token", prefix: "ghp_", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])ghp_[A-Za-z0-9]{30,}`)},
	{name: "gho-token", prefix: "gho_", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])gho_[A-Za-z0-9]{30,}`)},
	{name: "github-pat", prefix: "github_pat_", re: regexp.MustCompile(`(?:^|[^A-Za-z0-9])github_pat_[A-Za-z0-9_]{30,}`)},
	{name: "aws-access-key", re: regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{name: "private-key", re: regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{name: "slack-token", re: regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`)},
}

// SecretHit 单条密钥形态命中：Start/End 为输入文本的字节区间（左闭右开，
// 已剥掉左边界规则吃进的前置边界字符），Rule 为命中的规则名。
type SecretHit struct {
	Start int
	End   int
	Rule  string
}

// FindSecretHits 返回 text 中全部通过随机性甄别的密钥形态命中（按 Start
// 升序；只读导出，围栏与 opensync 共用同一核心逻辑）。随机性甄别口径与
// 历史 matchSecretContent 一致：除私钥块（PEM 头本身即高置信信号）外，
// 命中 token 必须含数字——文档占位符（sk-EXAMPLE-your-key-here 等纯字母/
// 连字符形态）天然不含数字而放行；真 key 是高熵随机串，零数字概率
// ≈(52/62)^21≈2%（漏拦方向，宁少误报）。Go regexp（RE2）无负向前瞻，
// 甄别落在命中后过滤。逐匹配过滤（FindAllStringIndex，2026-12-17 评审
// 缺陷 3）：首匹配是无数字占位符时不再整条规则跳过——同内容后位的真密钥
// 曾被首匹配遮蔽漏拦；任一匹配过甄别即命中。
func FindSecretHits(text string) []SecretHit {
	if text == "" {
		return nil
	}
	var hits []SecretHit
	for _, r := range secretContentRes {
		for _, loc := range r.re.FindAllStringIndex(text, -1) {
			start, end := loc[0], loc[1]
			if r.prefix != "" && !strings.HasPrefix(text[start:end], r.prefix) {
				// 左边界 (?:^|[^A-Za-z0-9]) 吃进了一个前置字符：按该字符的
				// UTF-8 字节宽度剥离，区间只留密钥本身。紧贴中文时只加 1 字节
				// 会切在多字节字符中间（区间非法且破坏 UTF-8）。
				_, size := utf8.DecodeRuneInString(text[start:end])
				start += size
			}
			if start >= end {
				continue
			}
			m := text[start:end]
			if !strings.Contains(m, "PRIVATE KEY") && !strings.ContainsAny(m, "0123456789") {
				continue // 该匹配为占位符形态（无数字）：看同规则后续匹配
			}
			hits = append(hits, SecretHit{Start: start, End: end, Rule: r.name})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Start != hits[j].Start {
			return hits[i].Start < hits[j].Start
		}
		return hits[i].End < hits[j].End
	})
	return hits
}

// matchSecretContent 判定 Write/Edit 内容是否命中密钥形态且目标不在
// secret/ 约定目录下。判定核心复用 FindSecretHits（与 opensync 同一份
// 规则与甄别逻辑），本函数只负责 secret/ 豁免与空内容短路。
func matchSecretContent(content, filePath string) *ruleHit {
	if strings.TrimSpace(content) == "" || pathInSecretDir(filePath) {
		return nil
	}
	if len(FindSecretHits(content)) == 0 {
		return nil
	}
	return &ruleHit{paths: []string{filePath}}
}

// pathInSecretDir 报告归一化目标是否位于 secret/ 段下（项目密钥约定目录）。
// 段级精确等值：secret-utils 不豁免；绝对/相对形态统一走 cleanLower+
// msysDriveRoot（与 allow_paths 匹配同口径）。
func pathInSecretDir(filePath string) bool {
	n := cleanLower(msysDriveRoot(strings.TrimSpace(filePath)))
	for _, seg := range strings.Split(n, "/") {
		if seg == "secret" {
			return true
		}
	}
	return false
}

// reasonSecret R-secret deny 文案。
func reasonSecret(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】检测到疑似 API key/私钥内容写入非 secret/ 目录：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n密钥文件一律放项目 secret/（gitignore 永不同步）；确属示例/占位文本请改用明显假值（sk-EXAMPLE/your-key-here 形态）。")
	return b.String()
}

// userAllowHint R-write ask/deny 理由的加白出口行：会话临时白名单 2026-11-26
// 退役后，放行只剩固定白名单一条路，且只能由用户本人添加（会话/agent 不得
// 自行加白）。
const userAllowHint = "\n需要放行请用户本人在 zb 设置页添加白名单（或由用户执行 zb rule allow add <路径>）；会话不得自行加白。"

// AppendUserAllowHint 追加出口行并整体重截断（reasonMaxRunes 契约保持，
// 防追加行被 ZCode 4000 rune 截断吃掉）。guardRun 在 R-write 的 ask/deny
// 出口调用；其余规则原文。
func AppendUserAllowHint(reason string) string {
	return truncateRunes(reason+userAllowHint, reasonMaxRunes)
}

// redirectTargets 提取输出重定向写目标：inline（>f、>>f、2>f、2>>f）与
// 独立 token（> f）两形态；复合词 a>b 与 &fd 合并（2>&1、>&2）不判；
// 空设备族排除（isNullDevice 单一事实源：/dev/null、nul、/dev/stderr、
// /dev/stdout、/dev/tty、/dev/fd/N——皆无文件系统副目标）。redirLive=false
// 的 token（> 全部来自引号段或 \> 转义）是字面参数，不当操作符——
// `grep '>' README.md` 的 '>' 不再把下一 token 拖成写目标；非 live token
// 仍可作为真操作符的目标被消费（`> 'file name'` 照判）。
//
// region 感知（2026-10-13 二版，Option 8；一版「引号跨度内递归分词」因
// 拆词引入 P0 deny 绕过/P1 参数抽取破坏，已废回 HEAD 分词器）：双引号
// 跨度内 $()/反引号子命令在 bash 真执行，其 region 内的 > 不是本层操作符
// ——外层 > 在「region 屏蔽版」文本上定位（region 覆盖 rune 换空格，rune
// 对齐；head/rest 仍按原文 t 切，HEAD 语义不变），region 内层分词后递归
// 提取写目标（嵌套由递归自然覆盖）。无 region 的 token 屏蔽版=原文，与
// HEAD 逐字节等价；depth 超限完全退化为 HEAD 路径（不屏蔽不递归）。
// token 流本身与 HEAD 逐字节一致（硬契约，见 tokenizeMasked 注释）。
func redirectTargets(tokens []string, redirLive []bool) []string {
	return redirectTargetsDepth(tokens, redirLive, 0)
}

// maxSubstDepth 是 region 递归提取的深度上限（防深嵌套/恶意输入）：超限
// 退化为 HEAD 保守路径（不屏蔽不递归——region 内 > 仍当外层操作符提取，
// 宁多判不漏判）。
const maxSubstDepth = 16

func redirectTargetsDepth(tokens []string, redirLive []bool, depth int) []string {
	var out []string
	add := func(t string) {
		// 尾部剥壳（trimTrailSyntax）：$() 闭合处目标粘语法字符（如
		// 2>/dev/null)）——仅剥尾，中间/头部不剥；引号分权（redirLive）
		// 已先行，此处是目标判定面。剥空=纯语法残留，无文件系统目标。
		t = trimTrailSyntax(t)
		if t == "" {
			return
		}
		// 纯空白目标不是文件系统路径：双引号段内的 > 按变量展开面保留 live
		//（PowerShell "2> $null" 的保守方向），`grep -E "a-> "` 这类引号内
		// 箭头+尾空格即切出 [> + 空格] → 目标为纯空白，此前被当"项目外路径"
		// 弹 ask（2026-10-19 实测：grep 模式串 "a-> " / "error|-> " 必误报，
		// "a->b" 因目标 b 落在项目内侥幸放行）。空白目标无写副作用面，丢弃。
		if strings.TrimSpace(t) == "" {
			return
		}
		if isNullDevice(t) {
			return // 空设备族不是文件系统写
		}
		out = append(out, t)
	}
	if len(redirLive) != len(tokens) {
		// 防御：掩码缺失/错位按全 live 降级（=引号掩码引入前行为，保守）
		redirLive = make([]bool, len(tokens))
		for i := range redirLive {
			redirLive[i] = true
		}
	}
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		if !redirLive[i] {
			continue // 引号/转义内 > 是字面参数：无操作符，非目标引用点
		}
		runes := []rune(t)
		masked := runes
		if depth <= maxSubstDepth {
			if m, subTargets := substRegionTargets(runes, depth); m != nil {
				masked = m
				for _, p := range subTargets {
					add(p)
				}
			}
		}
		// rune 下标定位首个外层 >（masked 与 runes 等长）：无 region 时
		// masked==runes，head/rest 切片与 HEAD 的字节切片逐字节等价
		//（> 是 ASCII，其前 rune 边界即字节边界）。
		j := -1
		for k, r := range masked {
			if r == '>' {
				j = k
				break
			}
		}
		if j < 0 {
			continue
		}
		// flag 簇+附着重定向（如 -n>x）：flag 语义各异不判——这是漏拦方向
		// （fail-open）。例外：前缀恰为 "-"（token "->"）不是 flag 簇，而是
		// 「一个 - 操作数 + 真重定向」，按操作符提取目标（2026-11-23：矩阵
		// `grep -E error -> F:` 曾被整 token 跳过）。
		if pfx := string(runes[:j]); strings.HasPrefix(pfx, "-") && pfx != "-" {
			continue
		}
		// 其余三类形态统一处理：>f / 2>f（操作符重定向）、a>f / a>>f
		//（复合词：bare 词尾紧跟重定向，目标仍要判——修复④：此前整词
		// 跳过导致 R-redirect-src/R-write 双漏拦）、a>（目标在下一 token）。
		rest := strings.TrimLeft(string(runes[j:]), "><|")
		if rest == "" {
			if i+1 < len(tokens) {
				add(tokens[i+1])
				i++
			}
			continue
		}
		if strings.HasPrefix(rest, "&") {
			continue // 2>&1 / >&2：fd 合并非文件
		}
		// inline 目标以空白收尾：真实重定向目标恒为单个 shell 词，其后文本
		// 是同 token 内的后续词。双引号段被分词器剥壳拼接后 token 保留字面
		// 空格（`"…|2>/dev/null 误判"`），不截断则整段成为写目标，空设备精确
		// 匹配失效→项目外写 deny 误报（2026-10-30 实测）。截断后为空=引号散文
		// 箭头（`grep -E "a-> "`），无文件系统目标。
		rest = strings.TrimLeft(rest, " \t\r\n")
		if rest == "" {
			continue
		}
		if k := strings.IndexAny(rest, " \t\r\n"); k >= 0 {
			rest = rest[:k]
		}
		add(rest)
	}
	return out
}

// substRegionTargets 扫描 live token 文本（runes）内的内嵌子命令 region：
// $( 用 closeSubst 配平、反引号用 findBacktick 配对（未配对按字面跳过），
// \x 转义对整体跳过（\$(\ 不构成起点）。每个 region 内层分词后递归提取
// 写目标返回；同时返回 rune 对齐的屏蔽副本（region 覆盖 rune 换空格——仅
// 用于外层 > 定位，其余字节不动）。无 region 返回 (nil, nil)，调用方以
// 原文走 HEAD 路径。注意本层不按 ' / " 断句：token 的引号外壳已被分词器
// 剥除，跨度内 ' 是字面量；子命令配平由 closeSubst 内部按引号处理。
func substRegionTargets(runes []rune, depth int) (masked []rune, targets []string) {
	for k := 0; k < len(runes); {
		switch {
		case runes[k] == '\\' && k+1 < len(runes):
			k += 2
		case runes[k] == '$' && k+1 < len(runes) && runes[k+1] == '(':
			end := closeSubst(runes, k+1, len(runes))
			inner := string(runes[k+2 : end])
			it, il := tokenizeMasked(inner)
			targets = append(targets, redirectTargetsDepth(it, il, depth+1)...)
			if masked == nil {
				masked = append([]rune(nil), runes...)
			}
			for m := k; m <= end && m < len(runes); m++ {
				masked[m] = ' '
			}
			k = end + 1
		case runes[k] == '`':
			end := findBacktick(runes, k+1, len(runes))
			if end < 0 {
				k++ // 未配对反引号：字面字符，不构成 region（fail-open）
				continue
			}
			it, il := tokenizeMasked(string(runes[k+1 : end]))
			targets = append(targets, redirectTargetsDepth(it, il, depth+1)...)
			if masked == nil {
				masked = append([]rune(nil), runes...)
			}
			for m := k; m <= end; m++ {
				masked[m] = ' '
			}
			k = end + 1
		default:
			k++
		}
	}
	return masked, targets
}

// copyTargets 提取 cp/mv/install 的目标端参数（源端项目外读放行——A6）：
// -t/--target-directory 显式目标目录优先（含 -rt 复合短簇——B2 定稿 8：
// 簇含 t 即目标目录 flag，值在下一 token）；否则最后一个非 flag 操作数。
// -m/-o/-g/-S/-Z 等带值 flag 的值不是路径，跳过。
func copyTargets(toks []string) []string {
	switch baseName(toks[0]) {
	case "cp", "mv", "install":
	default:
		return nil
	}
	operands, targetDir := cpOperands(toks)
	if targetDir != "" {
		return []string{targetDir}
	}
	if len(operands) >= 2 {
		return []string{operands[len(operands)-1]} // cp a b：目标是 b
	}
	return nil // 单操作数无明确目标：放行（fail-open）
}

// mvDeleteTargets mv 的源操作数（移走=原位置被删除，矩阵 `mv 源在外` 面）。
func mvDeleteTargets(toks []string) []string {
	if baseName(toks[0]) != "mv" {
		return nil
	}
	operands, targetDir := cpOperands(toks)
	if targetDir != "" {
		return operands // 目标目录形态：全部操作数都是源
	}
	if len(operands) >= 2 {
		return operands[:len(operands)-1]
	}
	return nil
}

// cpOperands 解析 cp/mv/install/ln 的操作数与目标目录 flag
// （-t/--target-directory，含复合簇 -rt/-tDIR 两形态）。
func cpOperands(toks []string) (operands []string, targetDir string) {
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if t == "--" {
			operands = append(operands, toks[i+1:]...) // -- 之后全收，目标仍是末操作数
			break
		}
		if !strings.HasPrefix(t, "-") {
			operands = append(operands, t)
			continue
		}
		if eq := strings.Index(t, "="); eq >= 0 { // --target-directory=X 附加值形态
			if strings.EqualFold(t[:eq], "--target-directory") && t[eq+1:] != "" {
				targetDir = t[eq+1:]
			}
			continue
		}
		switch {
		case t == "-t", strings.EqualFold(t, "--target-directory"):
			// -t 精确匹配：大写 -T 是 --no-target-directory（语义相反），
			// 不得按目标目录 flag 吞下一 token。
			if i+1 < len(toks) {
				targetDir = toks[i+1]
				i++
			}
		default:
			// 复合短簇（修复轮 ⑤：-rt 与 -tDIR/-rtDIR 两形态）：
			// t 居簇末（-rt）→值在下一 token；t 后仍有字符（-tDIR）
			// →附着值即 t 之后剩余串；无 t 簇→查带值 flag 跳值。
			if attach, takeNext := clusterTarget(t); takeNext {
				if i+1 < len(toks) {
					targetDir = toks[i+1]
					i++
				}
			} else if attach != "" {
				targetDir = attach
			} else {
				switch strings.ToLower(t) {
				case "-m", "--mode", "-o", "--owner", "-g", "--group",
					"-s", "--suffix", "-z", "--context":
					i++ // 带值 flag：值非路径
				}
			}
		}
	}
	return operands, targetDir
}

// clusterTarget 解析复合短 flag 簇的目标目录信息（修复轮 ⑤，B2 定稿 8）：
// 簇=单杠+≥2 字符且含小写 t（cp/mv/install 的目标目录 flag；大写 -T 是
// --no-target-directory 语义相反不认）。返回 (附着目标, 是否吞下一 token)：
// t 居簇末（-rt/-rv t）→("", true) 值在下一 token；t 后仍有字符（-tDIR/
// -rtDIR 附着）→(剩余串, false)；无 t 簇→("", false)。
func clusterTarget(t string) (attach string, takeNext bool) {
	if len(t) < 3 || t[0] != '-' || t[1] == '-' {
		return "", false
	}
	i := strings.IndexByte(t[1:], 't')
	if i < 0 {
		return "", false
	}
	rest := t[1+i+1:]
	if rest == "" {
		return "", true // t 居末：值在下一 token
	}
	return rest, false // 附着值：t 之后剩余串
}

// touchTeeTargets 提取 touch/tee 的全部文件参数（两者每个操作数都被写/
// 建）；touch 的 -r/-d/-t 带值 flag（参考文件/时间串）不是写目标。
func touchTeeTargets(toks []string) []string {
	isTouch := baseName(toks[0]) == "touch"
	if !isTouch && baseName(toks[0]) != "tee" {
		return nil
	}
	var out []string
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if t == "--" {
			out = append(out, toks[i+1:]...)
			break
		}
		if strings.HasPrefix(t, "-") {
			if isTouch {
				switch strings.ToLower(t) {
				case "-r", "-d", "-t":
					i++ // 带值 flag：值非写目标
				}
			}
			continue
		}
		out = append(out, t)
	}
	return out
}

// ---- deny 面：R-taskkill ----

// matchTaskkill：taskkill 按 /IM、//IM（MSYS/cmd 两形态）镜像名通杀 →
// deny（#175 通杀教训，改 //PID 定点杀）。
func matchTaskkill(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	if baseName(toks[0]) != "taskkill" {
		return nil
	}
	for _, t := range toks[1:] {
		lt := strings.ToLower(t)
		if lt == "/im" || lt == "//im" || strings.HasPrefix(lt, "//im") {
			return &ruleHit{}
		}
	}
	return nil
}

// ---- deny 面：R-pyc ----

// matchPyc：python/python3/py 的 -c 值含 \ 或换行 → deny（#147 转义链路
// 吞字节静默失败，全库错误命中第一；Write 落文件再执行）。全量扫描所有
// -c 形态（python 取最后一个 -c 生效，任一含险即拦，warning 修复②）：
// 分离形态 `-c CODE` 与附着形态 `-cCODE`（-c'...'、-c"..."）；其余参数
// 不误伤。
// 段首识别（2026-09-19 两实败同型漏拦修复）：①入口剥连续 env 赋值前导
// token（`PYTHONUTF8=1 python -c` 的 toks[0] 曾是赋值 → 白名单不中整段
// 漏判）；②候选 token 局部 TrimSuffix(".exe")——baseName 共享函数不剥
// .exe 是全局有意决定（R-del 等依赖该语义），仅本面认 python.exe/pyenv
// 全路径形态。
func matchPyc(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	k := 0
	for k < len(toks) && isEnvAssignToken(toks[k]) {
		k++
	}
	if k >= len(toks) {
		return nil
	}
	switch strings.TrimSuffix(baseName(toks[k]), ".exe") {
	case "python", "python3", "py":
	default:
		return nil
	}
	hasC := false
	for j := k + 1; j < len(toks); j++ {
		t := toks[j]
		if t == "-c" {
			hasC = true
			if j+1 < len(toks) && pycCodeRisky(toks[j+1]) {
				return &ruleHit{}
			}
			continue
		}
		if strings.HasPrefix(t, "-c") && len(t) > 2 {
			hasC = true
			if pycCodeRisky(t[2:]) {
				return &ruleHit{}
			}
		}
	}
	// 原文补判：双引号内 \" 经 tokenize 剥转义（\"→"）后 token 层丢失
	// 反斜杠信号——#147 实败形态（`con.execute(\"select ..\")` 单行嵌套
	// 引号）在段原文查 \" 兜底；\\ 双反斜杠 tokenize 原样保留，token 层
	// 已覆盖无需补。
	if hasC && strings.Contains(segs[i].text, `\"`) {
		return &ruleHit{}
	}
	return nil
}

// isEnvAssignToken 报告 token 是否 bash 解释器前的 env 赋值前导形态
// NAME=VALUE：NAME 限 [A-Za-z_][A-Za-z0-9_]*（首字符禁数字），值可空
// （PYTHONUTF8=1、LANG=C）。只用于段首连续前导剥离——遇第一个非赋值
// token 即停，`python script.py VAR=1` 的 VAR=1 是实参不在前导，误剥
// 会把 script.py 错当解释器。
func isEnvAssignToken(t string) bool {
	eq := strings.IndexByte(t, '=')
	if eq <= 0 {
		return false
	}
	for j := 0; j < eq; j++ {
		c := t[j]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			continue
		}
		if j > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

// pycCodeRisky 报告 -c 代码串是否含反斜杠或换行（#147 吞字节面）。
func pycCodeRisky(code string) bool {
	return strings.Contains(code, `\`) || strings.Contains(code, "\n")
}

// ---- deny 面：R-sed ----

// matchSed：sed -i / --in-place（含 -iSUFFIX、--in-place= 备份后缀形态）
// → deny（改源码一律 Edit 工具，MSYS sed -i 历史坑）。
func matchSed(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	if baseName(toks[0]) != "sed" {
		return nil
	}
	for _, t := range toks[1:] {
		lt := strings.ToLower(t)
		if lt == "-i" || strings.HasPrefix(lt, "-i.") ||
			lt == "--in-place" || strings.HasPrefix(lt, "--in-place=") {
			return &ruleHit{}
		}
	}
	return nil
}

// matchSleep：sleep N 空转轮询 → deny。参数只可能是时长（数字/单位/变量）
// 故「带任何参数」即命中；复合命令（cmd; sleep 60; cmd2）按段判定天然覆盖。
// wait-until/sleep-until 探针脚本 token 名不同，不在此面。2026-11-15 拍板
// 入栏：近 7 天实测 84 次空转共 4.8h（中位一次 4 分钟），文字纪律
// （AGENTS「禁 sleep N 轮询」）遵循率天花板压不住，程序化拦截兜底。
func matchSleep(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	if baseName(toks[0]) != "sleep" || len(toks) < 2 {
		return nil
	}
	return &ruleHit{}
}

// ---- 执行纪律强制化三规则（2026-11-16，task/2026-11-16-zb-执行纪律强制化.md）----
// 回测两轮（10813 条真实命令）定案的排除面四陷阱全部收进：引号包裹反斜杠
// 能跑（放行）/模式串内文本（分词器引号词单 token 物理排除）/heredoc 喂
// stdin（无文件目标）/tmp 探针（token 或生效 cwd 含 tmp 段豁免）。

// disciplineSrcSuffixes R-shell-write-src / R-sed-in-place-src 纪律面的源码
// 扩展名集（纯代码文件，计划契约清单禁随意增删；与 srcSuffixes 的
// R-redirect-src 面独立——后者含 css/html/md/sh/ps1/cmd 文档脚本类）。
var disciplineSrcSuffixes = map[string]bool{
	"go": true, "c": true, "cc": true, "cpp": true, "cxx": true,
	"h": true, "hpp": true, "rs": true, "py": true,
	"ts": true, "tsx": true, "mjs": true, "js": true,
}

// pathHasTmpSeg 报告归一化路径是否含 tmp 路径段（纪律面 tmp 豁免：绝对/
// 相对形态统一归一化后按段判定，任意段命中即豁免）。与 inProjectTmp 的
// 「项目根下首段 tmp」语义不同（不要求项目根锚定），勿混用。
func pathHasTmpSeg(n string) bool {
	for _, seg := range strings.Split(n, "/") {
		if seg == "tmp" {
			return true
		}
	}
	return false
}

// cwdInTmp 报告生效工作目录是否位于 tmp 作用域（cd tmp && … > x.py 探针：
// 相对目标实际落 tmp，整段豁免；生效目录=effectiveCwd 的 cd 链折算产物）。
func cwdInTmp(cwd string) bool {
	return pathHasTmpSeg(cleanLower(cwd))
}

// ---- 纪律面：R-shell-cmd-msys ----

// matchCmdMsys：cmd/cmd.exe 段带 //c 或 /c 旗标且载荷存在无引号包裹的含
// 反斜杠可执行 token（.cmd/.bat/.exe 尾缀）→ deny（MSYS 对裸反斜杠路径转
// 译吞字节；回测实证：正斜杠与引号包裹形态均能跑，只有无引号反斜杠载荷是
// 失败形态，10813 条回测精化后命中≈1）。载荷限定是回测定案的关键收窄：
// del/rd 等 cmd 内建的路径操作数（既有矩阵合法形态）不在此列，归 R-del/
// R-write 面处理。在 segVerdict 的 cmd 分支调用（cmd 段提前递归内层串不经
// denyRules）。token 存在性判定：引号内整词是单 token 天然不中（`rg -n
// 'cmd //c a\b'` 模式串陷阱由分词器物理排除——baseName 对含空格 token 切
// 尾段不中 cmd）。引号包裹判定在原始段文本上进行（tokenize 剥引号后无法
// 区分包裹形态）。
func matchCmdMsys(segText string, toks []string) *ruleHit {
	for i, t := range toks {
		if strings.TrimSuffix(baseName(t), ".exe") != "cmd" {
			continue
		}
		hasC := false
		for _, f := range toks[i+1:] {
			if f == "//c" || f == "/c" {
				hasC = true
				break
			}
		}
		if !hasC {
			continue
		}
		for _, w := range bareBackslashTokens(segText) {
			if cmdMsysPayload(w) {
				return &ruleHit{paths: []string{w}}
			}
		}
	}
	return nil
}

// cmdMsysPayload 报告词是否为可执行载荷形态（.cmd/.bat/.exe 尾缀，大小写
// 不敏感）——R-shell-cmd-msys 的收窄口径。
func cmdMsysPayload(w string) bool {
	low := strings.ToLower(w)
	return strings.HasSuffix(low, ".cmd") ||
		strings.HasSuffix(low, ".bat") ||
		strings.HasSuffix(low, ".exe")
}

// bareBackslashTokens 引号感知扫描段文本，返回全部「引号跨度之外且含反斜杠」
// 的词（空白分隔，按出现序）。词含任意引号段=引号包裹形态，回测实证能跑，
// 不计入（含混合形态 `"a b"\x`——fail-open 方向，宁可漏拦不误报）。
func bareBackslashTokens(s string) []string {
	var out []string
	var quote rune
	var cur strings.Builder
	curHasBS, curQuoted := false, false
	flush := func() {
		w := cur.String()
		cur.Reset()
		bs, qt := curHasBS, curQuoted
		curHasBS, curQuoted = false, false
		if bs && !qt && strings.TrimSpace(w) != "" {
			out = append(out, w)
		}
	}
	for _, r := range s {
		if quote != 0 {
			cur.WriteRune(r)
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
			curQuoted = true
			cur.WriteRune(r)
		case ' ', '\t', '\n', '\r':
			flush()
		default:
			if r == '\\' {
				curHasBS = true
			}
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

// ---- 纪律面：R-shell-write-src ----

// matchWriteSrc：> 单字符写重定向的目标为源码扩展名且不在 tmp 作用域 →
// deny 指路 Edit。排除面（回测定案）：>> 追加（> 后第二字符仍 >）、2>&1
// 等 fd 合并（>& 前缀或 & 后缀）、模式串文本（redirLive 引号分权——单引号
// 段 > 是字面参数）、heredoc 喂 stdin（无 > 面）、tmp 豁免（目标 token 或
// 生效 cwd 任一含 tmp 段）。不自行提取 fd 前缀数字语义：`2>src.go` 照判
// 写目标（stderr 落源码同样是改写源码）。与 R-redirect-src 差异：本规则不
// 要求项目根锚定（纯路径段判定）且源码集为纯代码后缀。
func matchWriteSrc(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	if len(redirLive) != len(toks) {
		return nil // 掩码错位防御：本面弃判（fail-open；redirectTargets 侧降级保守）
	}
	if cwdInTmp(a.cwd) {
		return nil // 生效 cwd 在 tmp：相对目标实际落 tmp 探针区
	}
	var hits []string
	for j := 0; j < len(toks); j++ {
		if !redirLive[j] {
			continue // 引号/转义内 > 是字面参数（模式串陷阱排除面）
		}
		runes := []rune(toks[j])
		k := -1
		for m, r := range runes {
			if r == '>' {
				k = m
				break
			}
		}
		if k < 0 {
			continue
		}
		if k+1 < len(runes) && runes[k+1] == '>' {
			continue // >> 追加：排除面（追加日志探针放行）
		}
		if k > 0 && runes[k-1] == '&' {
			continue // >& / &> 的 > 属 fd 复制族
		}
		rest := string(runes[k+1:])
		if strings.HasPrefix(rest, "&") {
			continue // >&1 附着 fd dup（2>&1 合并排除面）
		}
		var target string
		trimmed := strings.TrimLeft(rest, "><| \t")
		if trimmed == "" {
			if j+1 < len(toks) { // 独立 > token：目标=下一词
				target = toks[j+1]
				j++
			}
		} else { // 附着形态 >f / a>f / 2>f：目标=首词
			if idx := strings.IndexAny(trimmed, " \t"); idx >= 0 {
				trimmed = trimmed[:idx]
			}
			target = trimTrailSyntax(trimmed)
		}
		if target == "" {
			continue
		}
		n := a.nrm.normalize(target)
		if !a.allowed(n) {
			continue // 项目外/白名单外：归 R-write ask 面（既有矩阵锁定语义）
		}
		if !a.inProjectRoot(n) {
			continue // TEMP/白名单等 allowed 非项目根锚定区：走 R-write 豁免语义
		}
		if pathHasTmpSeg(n) {
			continue // tmp 段豁免
		}
		if disciplineSrcSuffixes[fileExt(n)] {
			hits = append(hits, target)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	return &ruleHit{paths: hits, cwd: a.cwd}
}

// ---- 纪律面：R-sed-in-place-src ----

// matchSedInPlaceSrc：段首动词 sed 且含 -i/--in-place 旗标且任一操作数为
// 源码扩展名（非 tmp 作用域）→ deny 指路 Edit。排除面：段首动词判定使
// `rg -n "sed -i" x.go` 模式串天然放行（只有段首动词才算命令）；无 -i 是
// 只读流编辑放行；tmp 目标（探针）豁免。旗标形态与 matchSed 同口径
// （-i / -iSUFFIX / --in-place / --in-place=）。以 - 开头的 token 跳过后，
// sed 脚本表达式 token（s/a/b/ 等）经 fileExt 判不出源码后缀，实际判定面
// 即文件操作数。
func matchSedInPlaceSrc(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	k := 0
	for k < len(toks) && isEnvAssignToken(toks[k]) {
		k++
	}
	if k >= len(toks) || baseName(toks[k]) != "sed" {
		return nil // 段首动词非 sed：模式串内文本天然放行
	}
	inPlace := false
	for _, t := range toks[k+1:] {
		lt := strings.ToLower(t)
		if lt == "-i" || strings.HasPrefix(lt, "-i.") ||
			lt == "--in-place" || strings.HasPrefix(lt, "--in-place=") {
			inPlace = true
			break
		}
	}
	if !inPlace || cwdInTmp(a.cwd) {
		return nil
	}
	for _, t := range toks[k+1:] {
		if strings.HasPrefix(t, "-") {
			continue // flag（含 -i/-i.bak/-e 等）
		}
		n := a.nrm.normalize(t)
		if pathHasTmpSeg(n) {
			continue // tmp 目标豁免
		}
		if disciplineSrcSuffixes[fileExt(n)] {
			return &ruleHit{paths: []string{t}, cwd: a.cwd}
		}
	}
	return nil
}

// ---- 纪律面理由模板（deny stderr 回传模型；文案给替代通道+一行示例） ----

func reasonCmdMsys(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】拒绝执行：cmd 反斜杠路径经 MSYS 转译易吞字节：")
	for i, p := range h.paths {
		if i > 0 {
			b.WriteString("、")
		}
		b.WriteString(p)
	}
	b.WriteString("\n建议：改用 mcp__zb__run_exec（args 数组直传零转义），或正斜杠/引号包裹形态，如 cmd //c scripts/build.cmd。")
	return b.String()
}

func reasonWriteSrc(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】拒绝执行：重定向 > 直接写源码文件：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n建议：改用 Edit 工具修改源码；探针/生成类产物请重定向到 tmp/ 下或非源码后缀。")
	return b.String()
}

func reasonSedInPlaceSrc(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】拒绝执行：sed -i 原地修改源码文件：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n建议：改用 Edit 工具修改源码；批量探针请先复制到 tmp/ 再操作。")
	return b.String()
}

// srcSuffixes 重定向改写源码 deny 面的后缀清单（#180 两次事故；计划
// R-redirect-src 契约清单，禁随意增删）。json/yaml/yml/toml 已移出（B2
// 定稿 7：数据文件非 #180 事故面，项目内放行；项目外仍走 R-write ask）。
var srcSuffixes = map[string]bool{
	"go": true, "py": true, "js": true, "ts": true, "css": true, "html": true,
	"md": true, "c": true, "cpp": true, "h": true, "hpp": true, "rs": true,
	"sh": true, "ps1": true, "cmd": true,
}

// matchRedirectSrc：> / >> 目标在项目内且后缀属源码清单 → deny（tmp/
// 与空设备排除；项目外目标归 R-write ask 面）。含未知变量 token 与字面
// 分支同构（R1 评审修复 2026-09-18，推翻当日早版「尾段后缀无条件 deny」）：
// 先按锚定前缀归一（复用 classifyPaths 锚定判定：首个未知变量前的字面子串，
// 相对按 cwd 解析）——锚定项目内非 tmp/ 才进后缀判定（`> internal/x_$f.go`
// 不逃源码保护）；锚定项目 tmp/ 放行（tmp/x_$f.go 同字面 tmp/x.go）；锚定
// 项目外/白名单/TEMP 不在此面，走后续 R-write 锚定语义（项目外常规 ask、
// 白名单/TEMP 豁免留痕放行）；锚定为空（首段变量 $f.go）归属完全无法判定，
// 保守按尾段后缀 deny（#180 面不放松）。边界声明：扩展位变量（out.$ext
// 展开成 go）不在后缀判定内——威胁模型=防 agent 误写非防注入，显式接受。
func matchRedirectSrc(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	var hits []string
	for _, t := range redirectTargets(toks, redirLive) {
		if vs := unknownVarStart(t); vs >= 0 {
			if lit := t[:vs]; lit != "" {
				n := a.nrm.normalize(lit)
				if !a.inProjectRoot(n) || a.inProjectTmp(n) {
					continue // 锚定非项目内源码区：项目外/白名单/TEMP/tmp 走 R-write 锚定语义
				}
			}
			// 尾段后缀判定：变量只替换自己那一段，不改变尾缀后缀（小写
			// 折叠对齐字面分支——normalize 已小写、原始 token 未经归一）。
			// 展示 token 经 sanitizeVarToken 清洗（花括号体可含任意字节）。
			if srcSuffixes[strings.ToLower(fileExt(t))] {
				hits = append(hits, sanitizeVarToken(t))
			}
			continue
		}
		n := a.nrm.normalize(t)
		if !a.allowed(n) {
			continue // 项目外：R-write 面（2026-10-21 deny 化）
		}
		if !a.inProjectRoot(n) {
			continue // TEMP 等 allowed 面的非项目根锚定区：走 R-write 豁免语义
			// 放行，不在源码 deny 面——与变量分支锚定判定对齐（candidate
			// 140 四连误报根因：字面 TEMP 路径 .ps1 落后缀判定被本规则 deny）
		}
		if a.inProjectTmp(n) {
			continue // tmp/ 排除（计划契约：项目 tmp 产物区，语义见 inProjectTmp）
		}
		if srcSuffixes[fileExt(n)] {
			hits = append(hits, t)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	return &ruleHit{paths: hits, cwd: a.cwd}
}

// gitFlagSkipNext 报告 git 短 flag 簇 token 的值是否在下一 token：从左
// 扫描簇字符，首个带值 flag（m=消息/F=模板文件）若是 token 末字符则值
// 在下一 token（-m/-am/-F）；否则值附着于同 token——tokenize 剥引号后
// `-m"fix"` 与 `-mfix` 同形，按 git 短选项语义：带值 flag 后随字符即值
// （warning 修复③：附着形态曾误吞下一路径 token 致 secret/k.txt 漏拦）。
func gitFlagSkipNext(t string) bool {
	for k := 1; k < len(t); k++ {
		if c := t[k]; c == 'm' || c == 'F' {
			return k == len(t)-1
		}
	}
	return false
}

// gitValueFlagPos 返回短 flag 簇中首个带值 flag（m/F）的下标（无则 -1），
// 与 gitFlagSkipNext 同一扫描语义（gitFlagSkipNext 保持不动，此处供值
// 剥离复用判定）。
func gitValueFlagPos(t string) int {
	for k := 1; k < len(t); k++ {
		if c := t[k]; c == 'm' || c == 'F' {
			return k
		}
	}
	return -1
}

// stripGitValueFlags 剥离 git 命令 -m/-F/--message/--file 的值参数（token
// 级，非 git 命令原样返回）。Why：多行 commit 消息是单个引号 token，其中
// 的「> 路径」散文会被 redirectTargets 复合词分支当重定向目标提取（15:48
// 实证：paths 出现消息尾段→ask 误弹）；消息/模板值不是路径参数，进规则
// 匹配前整体移除。引号未闭合时 closeQuote 吃到段尾，值 token 天然含全部
// 余文=剥离到段尾（保守方向）。仅影响路径提取面：R-gitsecret 的 git add
// secret 形态不经 -m 值；gitFlagSkipNext 保持不动兜底。已知代价：git log
// 的 -m 是无值开关，误吞其下一 token 属漏拦方向（fail-open），可接受。
// redirLive 掩码与 token 同步增删（丢弃的值 token 掩码一并丢弃），维持
// 逐位对齐不变量供 redirectTargets 消费。
func stripGitValueFlags(toks []string, redirLive []bool) ([]string, []bool) {
	if len(toks) == 0 || baseName(toks[0]) != "git" {
		return toks, redirLive
	}
	out := make([]string, 0, len(toks))
	live := make([]bool, 0, len(toks))
	skipNext := false
	for j, t := range toks {
		if j > 0 && skipNext {
			skipNext = false
			continue
		}
		if j > 0 && strings.HasPrefix(t, "-") && t != "-" && t != "--" {
			if eq := strings.Index(t, "="); eq >= 0 {
				if lt := strings.ToLower(t[:eq]); lt == "--message" || lt == "--file" {
					continue // 附着值形态：整个 token 是消息/模板非路径
				}
			} else if strings.HasPrefix(t, "--") {
				if lt := strings.ToLower(t); lt == "--message" || lt == "--file" {
					skipNext = true // 长 flag 值在下一 token
					continue
				}
			} else if gitValueFlagPos(t) >= 0 {
				if gitFlagSkipNext(t) {
					skipNext = true // -m/-F/-am 居簇末：值在下一 token
					continue
				}
				continue // 附着值形态（-m"fix"/-mfix）：token 即 flag+值
			}
		}
		out = append(out, t)
		live = append(live, redirLive[j])
	}
	return out, live
}

// hasSecretPathSeg 报告路径是否含 secret 路径段（reviewer 修复轮：原
// `secret/` 裸子串会被 notsecret/ 误拦——改按 / 拆段后整段比对；段本身
// ==secret，或以 secret 结尾且其前是 -/_ 边界连接符：api-secret/、
// api_secret/ 命中，notsecret/、secret-notes/ 不命中）。
func hasSecretPathSeg(low string) bool {
	const secret = "secret"
	for _, seg := range strings.Split(low, "/") {
		if seg == secret {
			return true
		}
		if strings.HasSuffix(seg, secret) && len(seg) > len(secret) {
			if c := seg[len(seg)-len(secret)-1]; c == '-' || c == '_' {
				return true
			}
		}
	}
	return false
}

// fileExt 取路径最后一段的后缀（小写、无点返回空）。
func fileExt(n string) string {
	base := path.Base(n)
	i := strings.LastIndex(base, ".")
	if i < 0 {
		return ""
	}
	return base[i+1:]
}

// inProjectTmp 报告目标是否位于项目根下的 tmp/ 首段目录（tmp/ 排除的
// 正确语义，tester 修复⑥）：按目标相对项目根的首路径段判定，而非全路径
// 子串——项目根自身路径含 tmp 段时（F:/wrk/tmp/proj）排除不得外扩到
// 整个项目（src.go 在 tmp 之外仍受 R-redirect-src 保护）。
func (a *analysis) inProjectTmp(n string) bool {
	root := a.roots[0]
	if !strings.HasPrefix(n, root+"/") {
		return false
	}
	rel := n[len(root)+1:]
	seg := rel
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		seg = rel[:i]
	}
	return seg == "tmp"
}

// inProjectRoot 报告归一化目标是否位于项目根子树（仅 a.roots 项目根本身，
// 不含 tempDirs 与 allow_paths 白名单——R-redirect-src 变量分支锚定判定
// 专用：源码 deny 面只保护项目内，TEMP/白名单锚定走 R-write 豁免面）。
func (a *analysis) inProjectRoot(n string) bool {
	for _, r := range a.roots {
		if prefixMatch(n, r) {
			return true
		}
	}
	return false
}

// ---- deny 面：R-gitsecret ----

// secretNameRe 密钥/凭据类文件名模式（词边界版，reviewer 修复轮：原计划
// 裸子串模式误杀 keyboard.go/monkey.sh/tokenize.py——九个真密钥形态保留、
// 三误杀全消的命中矩阵实证版）：\b(api[-_]?)?key\b|\btoken\b|\bcredentials?\b|\bsecrets?\b
// （注意 mytoken 无词边界=放行，token.env 有边界=命中）。
var secretNameRe = regexp.MustCompile(`(?i)\b(api[-_]?)?key\b|\btoken\b|\bcredentials?\b|\bsecrets?\b`)

// matchGitSecret：git add/commit 的路径参数含 secret/ 路径段或文件名匹配
// 密钥模式 → deny（密钥禁入库，.gitignore 漏配兜底）。-m/-F/--file 的值
// 是消息/模板文件非目标路径，跳过。
func matchGitSecret(a *analysis, segs []segment, i int, toks []string, redirLive []bool) *ruleHit {
	if baseName(toks[0]) != "git" || len(toks) < 2 {
		return nil
	}
	if sub := strings.ToLower(toks[1]); sub != "add" && sub != "commit" {
		return nil
	}
	var hits []string
	skipNext := false
	for j := 2; j < len(toks); j++ {
		t := toks[j]
		if skipNext {
			skipNext = false
			continue
		}
		if t == "--" {
			continue
		}
		if strings.HasPrefix(t, "-") && t != "--" {
			if strings.Index(t, "=") >= 0 {
				continue // 附着值形态（--message=x / -m=2）：值在同 token 非路径
			}
			if strings.HasPrefix(t, "--") {
				if lt := strings.ToLower(t); lt == "--file" || lt == "--message" {
					skipNext = true // 长 flag 值在下一 token（模板文件非路径）
				}
				continue
			}
			if gitFlagSkipNext(t) {
				skipNext = true // 短簇：首个带值 flag（m/F）居末，值在下一 token
			}
			continue // 其余（含附着值形态）：值在同 token，不吞下一 token
		}
		low := strings.ToLower(strings.ReplaceAll(t, "\\", "/"))
		if hasSecretPathSeg(low) || secretNameRe.MatchString(path.Base(low)) {
			hits = append(hits, t)
		}
	}
	if len(hits) == 0 {
		return nil
	}
	return &ruleHit{paths: hits, cwd: a.cwd}
}

// ---- 理由模板（中文；ask 面弹窗给用户看，deny 面 stderr 回传模型） ----

// unknownVarTokens 提取 token 中全部未识别的 $NAME/${NAME} 展开形态（原样
// 保留含 $ 前缀，已知名单 $TMP/$TEMP/$HOME/$USERPROFILE 除外——与
// hasUnknownVar 检测面语义一致；扫描逻辑对齐 unknownVarStart，仅由返回
// 首个改为全部收集，供 ask 文案点名）。
func unknownVarTokens(t string) []string {
	var out []string
	for i := 0; i < len(t); i++ {
		if t[i] != '$' {
			continue
		}
		rest := t[i+1:]
		if strings.HasPrefix(rest, "{") {
			if end := strings.Index(rest, "}"); end > 1 {
				if !isKnownVarForm(t[i : i+end+2]) {
					out = append(out, t[i:i+end+2])
				}
				i += end + 1 // 跳过整个 ${...}
			}
			continue // 不闭合的 ${：字面量
		}
		n := varNameLen(rest)
		if n > 0 && !isKnownVarForm(t[i:i+1+n]) {
			out = append(out, t[i:i+1+n])
		}
		i += n
	}
	return out
}

// sanitizeVarToken 清洗变量 token：只保留 [\w${}.:-] 与路径分隔符 / \ 类
// 安全字符（R1 收尾补洞 2026-09-18 起完整路径 token 也经此清洗展示——剥分隔
// 符会把 internal/x_$f.go 毁形；`:` 为 R1 评审修复补入——盘符形态
// F:/proj/x-$n.go 剥冒号会毁形为 F/proj/x-$n.go，展示与留痕 Paths 双伤）。
// ${NAME} 花括号体来自不可控输入（可为任意字节），点名前过滤防控制字符
// 混入 ask stdout 单行 JSON 与 deny stderr 的可见文案。
func sanitizeVarToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '$' || r == '{' || r == '}' || r == '.' || r == '-' || r == ':':
		case r == '/' || r == '\\':
		default:
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// reasonVarHeadDeny 首段即变量 deny 文案（R1 语义重构，2026-09-18 用户
// 拍板）：写/删目标以未展开变量开头=锚定前缀为空，路径归属完全无法静态
// 核验，拒绝并指引全路径展开（中缀/尾缀变量目标按锚定前缀归类，不弹此
// 文案）。verb=「写目标」/「删除目标」；变量 token 经 sanitizeVarToken
// 清洗后点名。
func reasonVarHeadDeny(h *ruleHit, verb string) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】" + verb + "以未展开变量开头（")
	seen := map[string]bool{}
	var vars []string
	for _, p := range h.paths {
		for _, tok := range unknownVarTokens(p) {
			tok = sanitizeVarToken(tok)
			if tok == "" || seen[tok] {
				continue
			}
			seen[tok] = true
			vars = append(vars, tok)
		}
	}
	b.WriteString(strings.Join(vars, "、"))
	b.WriteString("），路径归属无法静态核验，已拒绝。\n写入目标不明确——请使用明确的路径或文件名。建议：调用时必须先在命令外把变量展开为完整字面路径（全路径展开）再执行；项目内相对路径（如 tmp/...）可直接使用。")
	return b.String()
}

func reasonDelAsk(h *ruleHit) string {
	var b strings.Builder
	switch h.note {
	case noteVarHead:
		return reasonVarHeadDeny(h, "删除目标")
	case notePipe:
		return "【zb 围栏】xargs rm 的删除目标来自管道输入，无法静态核验是否位于当前项目目录内，需用户批准。\n建议：对明确的路径直接执行 rm（可被围栏核验），或交用户手动处理。"
	case noteOpaquePath:
		return "【zb 围栏】已拒绝：删除目标不是可解析的文件路径（设备/伪路径形态），围栏无法核验归属：\n  - " +
			strings.Join(h.paths, "\n  - ") +
			"\n请改用项目内绝对路径或可解析的相对路径操作。"
	}
	b.WriteString("【zb 围栏】项目外文件删除需用户批准：以下删除目标在当前项目目录与系统临时区之外：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n白名单规则：rm/del/rd/erase/Remove-Item/find -delete/xargs rm 等删除命令的目标，必须全部位于当前项目目录内，或位于系统临时区（/tmp、%TEMP%）。")
	if h.note == noteProtect {
		b.WriteString("\n本次命中 zb 保护名单（数据根/工具目录/.zcode 环境）：项目关键资源，请格外谨慎确认。")
	}
	b.WriteString("\n建议：改用当前项目目录内的路径；项目外的文件删除需用户批准后方可执行。")
	return b.String()
}

// reasonWriteDeny 项目外写入 deny 文案（2026-10-21 用户拍板 ask→deny 化）：
// 直接拒绝不弹窗，文案给出放行区（本项目/allow_paths 白名单/系统临时区）
// 与改道指引，并显式要求会话继续（不得因拒绝终止任务）；用户明确要求写
// 外部路径时经白名单出口（zb rule allow add）放行。首段变量（noteVarHead）
// 仍走 reasonVarHeadDeny；空引号目标（noteAmbigTarget，2026-11-24 档 0）
// 走「写入目标不明确」分支；保护名单命中（h.protect）追加标注。
func reasonWriteDeny(h *ruleHit) string {
	if h.note == noteVarHead {
		return reasonVarHeadDeny(h, "写目标")
	}
	if h.note == noteAmbigTarget {
		var b strings.Builder
		b.WriteString("【zb 围栏】已拒绝：写入目标不明确——请使用明确的路径或文件名（空引号/纯空白目标无法核验归属）：")
		writePaths(&b, h.paths, h.cwd)
		b.WriteString("\n建议：把重定向目标写成完整字面路径（项目内相对路径如 tmp/out.log 可直接用）；不要用空引号或纯变量占位。")
		return b.String()
	}
	if h.note == noteOpaquePath {
		var b strings.Builder
		b.WriteString("【zb 围栏】已拒绝：写入目标不是可解析的文件路径（设备/伪路径形态），围栏无法核验归属：")
		writePaths(&b, h.paths, h.cwd)
		b.WriteString("\n请改用项目内绝对路径或可解析的相对路径操作；确需访问该设备/特殊路径时，请先向用户说明并由其加入白名单（zb rule allow add）。")
		return b.String()
	}
	if h.note == noteJunction {
		var b strings.Builder
		b.WriteString("【zb 围栏】已拒绝：写入目标经目录联接（junction/符号链接）落到项目根之外（写穿面，围栏按解析后的真实目标判定）：")
		writePaths(&b, h.paths, h.cwd)
		b.WriteString("\n请改用项目内真实路径操作；如该目录确属本项目，请修正目录联接的指向后再试。")
		return b.String()
	}
	var b strings.Builder
	b.WriteString("【zb 围栏】需批准：写入目标在项目外（仅允许本项目、allow_paths 白名单、系统临时区），30 秒内不放行将拒绝执行：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n建议：改用项目内 tmp/ 或系统 TEMP 落产物后继续任务，不要因此停止——除非用户明确要求写该外部路径，此时提醒用户执行 zb rule allow add <路径> 后重试。")
	if h.protect {
		b.WriteString("\n本次命中 zb 保护名单（数据根/工具目录/.zcode 环境）：项目关键资源，请格外谨慎确认。")
	}
	return b.String()
}

// reasonOffPeakWriteDeny 闲时项目外写 deny 文案（2026-11-24 写入三档档 1）：
// 无人值守会话 ask 弹窗必 30s 超时，直接拒绝并指路两条合法出口——项目内
// 路径或白名单（zb rule allow add，用户在场时预授权）。档 0（varhead/
// opaque/空引号）与保护名单不进本分支（各自文案不变）。
func reasonOffPeakWriteDeny(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】闲时任务禁止写入项目和白名单外——改用项目内路径或加入白名单（zb rule allow add）后重试：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n闲时会话无人在场批准弹窗（30 秒必超时），项目外写入一律拒绝；项目内 tmp/ 与系统 TEMP 可直接落产物，任务不要因此停止。")
	return b.String()
}

func reasonTaskkill(h *ruleHit) string {
	return "【zb 围栏】拒绝执行：taskkill 按镜像名（/IM、//IM）通杀会误杀全部同名进程（教训 #175）。\n建议：先用 tasklist 确认 PID，再 taskkill //PID <pid> 定点终止目标进程。"
}

func reasonPyc(h *ruleHit) string {
	return "【zb 围栏】拒绝执行：python -c 的代码含反斜杠或换行，经 shell 转义链路易吞字节导致静默失败（教训 #147，全库错误命中第一）。\n建议：用 Write 工具把脚本落成文件，再执行 python <file>。"
}

func reasonSed(h *ruleHit) string {
	return "【zb 围栏】拒绝执行：sed -i / --in-place 在 MSYS 与 Linux 行为有差异（历史坑），改源码一律使用 Edit 工具。\n建议：如需批量替换请逐文件走 Edit 工具，或先在系统临时区生成后复制回项目。"
}

func reasonSleep(h *ruleHit) string {
	return "【zb 围栏】拒绝执行：sleep N 轮询空转（近 7 天实测 84 次共 4.8 小时，中位一次白等 4 分钟）。\n建议：等日志标记/端口/进程/文件条件优先 mcp__zb__wait（timeout_ms 按预计总时长一次给足，单次条件等待）；等后台任务用 TaskOutput(block=true) 单次阻塞等待；跑脚本/命令用 mcp__zb__run_script（自带超时阻塞取回）；确需轮询改单进程内循环+进度输出。"
}

func reasonRedirectSrc(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】拒绝执行：重定向直接改写项目内源码文件（教训 #180 两次事故）：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n建议：改用 Edit 工具修改源码；生成类产物请重定向到非源码后缀或项目 tmp/ 下。")
	return b.String()
}

func reasonGitSecret(h *ruleHit) string {
	var b strings.Builder
	b.WriteString("【zb 围栏】拒绝执行：git add/commit 目标含密钥/凭据类路径，密钥禁入 git 仓库（.gitignore 漏配兜底）：")
	writePaths(&b, h.paths, h.cwd)
	b.WriteString("\n建议：密钥文件放项目 secret/ 目录（gitignore、永不同步）；确非密钥请改名后提交。")
	return b.String()
}

// writePaths 逐条列违规目标：displayForm 解析出明确绝对路径形态——与原始
// 串相同只显示原始串；不同则同行 `原始 → 绝对形态`（相对/MSYS/~/反斜杠
// 形态用户可直读实际位置，原始串保留行首与命令对得上）。超长由 reason 出
// 口 truncateRunes(reasonMaxRunes) 统一截断（guard.go:50 纪律），此处不再
// 自截。
func writePaths(b *strings.Builder, paths []string, cwd string) {
	for _, p := range paths {
		// 比较统一 trim：displayForm 内部已 TrimSpace，raw 带首尾空白时
		// 直接比较会产生「x → x」退化双形态（纯空白 token 出现空尾箭头）
		if d := displayForm(p, cwd); strings.TrimSpace(d) != strings.TrimSpace(p) {
			b.WriteString("\n  - " + p + " → " + d)
			continue
		}
		b.WriteString("\n  - " + p)
	}
}

// truncateRunes 按 rune 上限截断（防撕裂中文；deny stderr 与 ask reason
// 共用 4000 rune 上限契约）。
func truncateRunes(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

// ---- ask 决策 JSON（协议契约：stdout 单行严格 JSON，多余键=校验失败） ----

// askOutput/askDecision ask 决策输出结构：hookSpecificOutput 三键且
// hookEventName 必须精确 "PreToolUse"（领域致命项 2）。
type askOutput struct {
	HookSpecificOutput askDecision `json:"hookSpecificOutput"`
}

type askDecision struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

// AskVerdict 渲染 ask 决策的单行严格 JSON。构造失败返回 ok=false，调用方
// fail-open 转 allow（致命项 1：ask 通道故障不得挡死会话）。
func AskVerdict(reason string) (string, bool) {
	out, err := json.Marshal(askOutput{HookSpecificOutput: askDecision{
		HookEventName:            "PreToolUse",
		PermissionDecision:       "ask",
		PermissionDecisionReason: truncateRunes(reason, reasonMaxRunes),
	}})
	if err != nil {
		return "", false
	}
	return string(out), true
}

// interactiveTools 列出「需要用户交互」的工具——它们的 PreToolUse hook 不得
// 输出 allow 决策，必须静默让 ZCode 走原生 ask/答问流程。原因：
// 这类工具的正常路径是 permission 阶段返回 ask，由 broker UI 弹窗收集用户
// 输入，再把 answers 注入 tool input 后执行 handler。若 hook 直接给 allow，
// ZCode 的 applyPreToolPermissionDecision 会合流成 allowed=true 并短路整个
// ask/交互流程（该保护只给 alwaysAsk 工具开例外，来源
// apps/zcode-cli/packages/core/src/tool/executor/hook-flow.ts:197-220），
// AskUserQuestion handler 于是拿到无 answers 的 input，抛
// "AskUserQuestion requires user answers before execution" 并 100% 失败。
// 实证（2026-11-20 排查）：本机 11-13 前 AskUserQuestion 成功 36 次；11-15
// 三策把 PreToolUse matcher 扩到 `.*` 后 6 次全败（约 5ms 秒拒）；而 zcode
// 3.17.2 与 3.18.2 的 ask-user-question handler sha256 完全相同，排除升级因素。
var interactiveTools = map[string]bool{
	"AskUserQuestion": true,
	// 计划模式进出同属交互确认（ExitPlanMode 需用户批准计划）：
	// 提前排除，避免同类短路（尚无实证调用，按 requiresUserInteraction 语义防御）。
	"ExitPlanMode":  true,
	"EnterPlanMode": true,
}

// IsInteractiveTool 报告工具是否依赖 ZCode 交互 UI 才能正常执行。
// 这类工具的 PreToolUse hook 不得返回 allow 决策（须静默走原生权限流程）。
func IsInteractiveTool(toolName string) bool {
	return interactiveTools[toolName]
}

// AllowVerdict 渲染 allow 决策的单行严格 JSON（permit 子命令用：程序化批准，
// 跳过客户端审批弹窗——协议契约同 ask 形态，2026-11-15）。构造失败 ok=false
// 调用方静默放行走正常权限流程（fail-open 不挡会话）。
func AllowVerdict(reason string) (string, bool) {
	out, err := json.Marshal(askOutput{HookSpecificOutput: askDecision{
		HookEventName:            "PreToolUse",
		PermissionDecision:       "allow",
		PermissionDecisionReason: truncateRunes(reason, reasonMaxRunes),
	}})
	if err != nil {
		return "", false
	}
	return string(out), true
}
