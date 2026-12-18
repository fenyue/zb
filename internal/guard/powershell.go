package guard

import (
	"encoding/base64"
	"strings"
	"unicode/utf16"
)

// PowerShell 方言写删分析（2026-11-23 三版）。
//
// 动机：引擎覆盖面证据（tmp/guard-matrix-1123）显示 Set-Content/Add-Content/
// Out-File/New-Item/Copy-Item/Move-Item/Rename-Item/Clear-Content/别名
// （sc/ac/ni/ri/rm/del/cp/mv/ren）与 [IO.File]/[IO.Directory] .NET 方法全部
// 落空，仅 Remove-Item 一个动词被硬编码识别。这里把「按语法真是写/删」的
// 实参提取收敛到一张动词表 + 参数/位置参数规则，供 R-write/R-del 复用。
//
// 设计取舍：
//   - 只提取路径实参，不解释通配/管道对象模型（管道上游由 upstreamPaths 兜，
//     解析不出时宁多判=ask，不静默放）。
//   - 变量字面量赋值（$p = 'F:\x'）做单段内顺序追踪；未知变量保持 `$name`
//     形态交给 pathHit 的 varhead 语义（不可展开→deny），不猜值。
//   - -EncodedCommand 用 stdlib base64+utf16 解码后继续分析（上限 64KB），
//     -File 脚本内容不读（guard 热路径零新增 IO）：路径在项目内放行、在外
//     以 R-opaque-exec ask。

// psKind 单个动词的写删语义位。
type psKind uint8

const (
	psWrites  psKind = 1 << iota // 目标被创建/改写
	psDeletes                    // 目标被删除
)

// psVerbKind 规范动词 → 语义。move/rename 同时置两位（源端被移走=删除、
// 目标端被写入）；调用方按需取 writes/deletes。
var psVerbKind = map[string]psKind{
	"set-content":       psWrites,
	"add-content":       psWrites,
	"clear-content":     psWrites,
	"out-file":          psWrites,
	"new-item":          psWrites,
	"tee-object":        psWrites,
	"export-csv":        psWrites,
	"export-clixml":     psWrites,
	"copy-item":         psWrites,
	"move-item":         psWrites | psDeletes,
	"rename-item":       psWrites | psDeletes,
	"remove-item":       psDeletes,
	"compress-archive":  psWrites,
	"expand-archive":    psWrites,
	"invoke-webrequest": psWrites,
	"invoke-restmethod": psWrites,
}

// psAliases 常用别名 → 规范动词（PS 5.1/7 共有面；仅文件系统写删）。
// 刻意不收 bash/cmd 同名命令（cp/mv/rm/del/rd/erase/copy/move/ren/curl/wget）：
// 同名条目在两个方言里 flag 语义不同（bash cp -t DIR vs PS Copy-Item），
// 按 PS 解析会产生假目标（2026-11-23 单测实证），这些名字由 bash/cmd
// 分支处理；PS 侧保留无歧义短别名与全名动词。
var psAliases = map[string]string{
	"sc": "set-content", "ac": "add-content", "clc": "clear-content",
	"ni": "new-item", "tee": "tee-object",
	"ri":    "remove-item",
	"iwr":   "invoke-webrequest",
	"irm":   "invoke-restmethod",
	"epcsv": "export-csv",
	"epxml": "export-clixml",
}

// psAliasesPS PS 脚本上下文内的别名扩展：包含与 bash/cmd 同名的双义别名
// （rm/del/rd/erase/cp/mv/ren…）。只有确定由 PowerShell 求值的脚本文本
// （psScripts 返回面）才套此表；裸段头走 bash/cmd 分支，避免 `cp -rt DIR`
// 这类 bash 语义被 PS 解析出假目标（2026-11-23 单测实证）。
var psAliasesPS = func() map[string]string {
	m := make(map[string]string, len(psAliases)+12)
	for k, v := range psAliases {
		m[k] = v
	}
	for k, v := range map[string]string{
		"rm": "remove-item", "del": "remove-item", "erase": "remove-item",
		"rmdir": "remove-item", "rd": "remove-item",
		"cp": "copy-item", "copy": "copy-item",
		"mv": "move-item", "move": "move-item", "ren": "rename-item",
	} {
		m[k] = v
	}
	return m
}()

// psSwitchParams 开关型参数（不吞值，避免把随后的位置参数路径吃掉）。
var psSwitchParams = map[string]bool{
	"force": true, "recurse": true, "whatif": true, "confirm": true,
	"verbose": true, "debug": true, "passthru": true, "update": true,
	"usebasicparsing": true, "nonewline": true, "append": true,
	"noinfer": true, "nooverwrite": true, "asbytestream": true,
	"preserve": true, "container": true, "retryonfailure": true,
}

// psPathParams 路径承载参数（PS 允许无歧义前缀：-Path/-LiteralPath/-Filep…）。
var psPathParams = map[string]bool{
	"path": true, "literalpath": true, "pspath": true, "filepath": true,
	"destination": true, "destinationpath": true, "outfile": true,
}

// psOtherValueParams 其它带值参数（只用于跳过其值，不提取为目标）。
var psOtherValueParams = map[string]bool{
	"value": true, "name": true, "newname": true, "itemtype": true,
	"encoding": true, "filter": true, "include": true, "exclude": true,
	"credential": true, "method": true, "uri": true, "body": true,
	"headers": true, "timeoutsec": true, "compressionlevel": true,
	"type": true, "scope": true, "property": true, "description": true,
	"displayname": true, "erroraction": true, "warningaction": true,
	"informationaction": true, "outvariable": true, "errorvariable": true,
	"pipelinevariable": true, "stream": true, "delimiter": true,
	"quotefields": true, "width": true, "inputobject": true,
	"maximumredirection": true, "sessionvariable": true,
}

// psParam 解析 -Param / -Param:value 形态，返回（规范参数名，内联值）。
// 未知参数按「开关」处理（不吞值）——位置参数路径优先保留，未知带值参数
// 的偶发误吞只会导致漏判该位置路径，方向=漏拦而非误报（已知取舍）。
func psParam(tok string) (name, inline string, isParam bool) {
	if len(tok) < 2 || tok[0] != '-' || tok[1] == '-' {
		return "", "", false
	}
	body := tok[1:]
	if i := strings.IndexAny(body, ":="); i >= 0 {
		inline = body[i+1:]
		body = body[:i]
	}
	lb := strings.ToLower(body)
	if lb == "" {
		return "", "", false
	}
	match := func(set map[string]bool) bool {
		for n := range set {
			if n == lb || (len(lb) >= 3 && strings.HasPrefix(n, lb)) {
				return true
			}
		}
		return false
	}
	for n := range psPathParams {
		if n == lb || (len(lb) >= 3 && strings.HasPrefix(n, lb)) {
			return n, inline, true
		}
	}
	if match(psSwitchParams) || match(psOtherValueParams) || isPSParamLike(lb) {
		return lb, inline, true
	}
	return lb, inline, true
}

// isPSParamLike 粗判参数名形态（纯字母数字/连字符），避免把 `-1`（负数）
// 或 `-` 操作数当参数。所有 -开头词都按参数处理已是当前取舍。
func isPSParamLike(lb string) bool {
	for _, r := range lb {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' {
			return false
		}
	}
	return true
}

// psCall 一段 PS 命令的解析结果。
type psCall struct {
	verb       string
	sem        psKind
	positional []string
	params     map[string]string // 规范参数名 → 值（首次出现）
	piped      bool
}

// psParseSegment 解析单段 PS 命令（tokens 已剥引号）。
func psParseSegment(toks []string, piped bool) psCall {
	c := psCall{params: map[string]string{}, piped: piped}
	if len(toks) == 0 {
		return c
	}
	verb := strings.ToLower(strings.TrimSuffix(toks[0], ".exe"))
	if canonical, ok := psAliasesPS[verb]; ok {
		verb = canonical
	}
	c.verb = verb
	c.sem = psVerbKind[verb]
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		name, inline, isParam := psParam(t)
		if !isParam {
			c.positional = append(c.positional, t)
			continue
		}
		// 开关不吞值；单字母未知 flag（-r/-f 等 bash/cmd 习惯形态出现在 PS
		// 上下文时）按开关处理；其余带值参数未内联则吞下一 token。
		if psSwitchParams[name] || len(name) <= 2 {
			continue
		}
		if inline != "" {
			c.params[name] = inline
			continue
		}
		if i+1 < len(toks) {
			c.params[name] = toks[i+1]
			i++
		}
	}
	return c
}

// psFirst 按序返回首个非空值。
func psFirst(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// psSplitList 展开 PS 数组实参（a,b）与逗号分隔多值。
func psSplitList(v string) []string {
	if !strings.Contains(v, ",") {
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{v}
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// psTargets 从一段 PS 代码文本提取写/删目标。vars 是前置段落的变量字面量
// 表（psVarsFrom，可为 nil）；outerPiped 表示本段处于外层 bash 管道下游
// （`gci X | Remove-Item`）；upstream 供管道输入形态取上游路径（可为 nil）。
func psTargets(code string, outerPiped bool, vars map[string]string, upstream func() []string) (writes, deletes []string) {
	if vars == nil {
		vars = map[string]string{}
	}
	segs := splitSegments(code)
	for i := range segs {
		toks := tokenize(segs[i].text)
		if len(toks) == 0 {
			continue
		}
		// 变量字面量赋值（$p = 'F:\x' / $p='F:\x'）：跨段顺序生效。
		if n, v, ok := psAssign(toks); ok {
			vars[n] = psResolveInline(v, vars)
			continue
		}
		// .NET 静态方法形态（[IO.File]::WriteAllText(...)）。
		if w, d, handled := psDotNet(segs[i].text, vars); handled {
			writes = append(writes, w...)
			deletes = append(deletes, d...)
			continue
		}
		piped := segs[i].piped
		if i == 0 && outerPiped {
			piped = true // 外层管道喂给本段（裸 cmdlet 形态）
		}
		c := psParseSegment(toks, piped)
		if c.sem == 0 {
			continue
		}
		w, d := psCallTargets(c, vars, upstream)
		writes = append(writes, w...)
		deletes = append(deletes, d...)
	}
	return fencePSPaths(dedupStrings(writes)), fencePSPaths(dedupStrings(deletes))
}

// fencePSPaths PS 内层路径的 \$ 归一（修 4 RB2）：PS 语境里 `\` 是路径分隔
// 符、`$` 是展开位（cmd 不展开变量，字面 `$x` 亦非转义），bash 的转义字面
// 标记 `\$` 在这两面不成立——powershell -Command "...\$p/x"（bash 双引号已
// 剥反斜杠，PS 实收裸 $p）与 'rm \$p/x'（PS 见分隔符+变量）字面化会把展开
// 位当字面目录放行。串首 `\$` 剥反斜杠保留变量头（varhead 语义，与基线
// deny 档位一致）；中途 `\$` 归一 `/$`（分隔符+展开位）。bash 裸词/单引号
// 形态不经此函数，字面化语义零影响。
func fencePSPaths(paths []string) []string {
	for i, p := range paths {
		if !strings.Contains(p, `\$`) {
			continue
		}
		if strings.HasPrefix(p, `\$`) {
			p = p[1:] // 串首：PS 根相对展开位，剥反斜杠保留变量头
		}
		paths[i] = strings.ReplaceAll(p, `\$`, `/$`)
	}
	return paths
}

// psVarsFrom 收集段列表 [:upto] 内的 PS 变量字面量赋值（顺序生效，后者覆盖）。
func psVarsFrom(segs []segment, upto int) map[string]string {
	vars := map[string]string{}
	for i := 0; i < upto && i < len(segs); i++ {
		toks := tokenize(segs[i].text)
		if len(toks) == 0 {
			continue
		}
		if n, v, ok := psAssign(toks); ok {
			vars[n] = psResolveInline(v, vars)
		}
	}
	return vars
}

// psAssign 识别变量赋值段。支持 `$p=value`（单 token）与 `$p` `=` `value`。
func psAssign(toks []string) (name, value string, ok bool) {
	if len(toks) >= 3 && strings.HasPrefix(toks[0], "$") && toks[1] == "=" {
		return toks[0], toks[2], true
	}
	if eq := strings.IndexByte(toks[0], '='); eq > 1 && strings.HasPrefix(toks[0], "$") {
		return toks[0][:eq], toks[0][eq+1:], true
	}
	return "", "", false
}

// psResolveInline 解析赋值右值：变量引用转字面量，$env:TEMP/TMP 归一为
// $TMP/$TEMP（normalizer 的 tempPrefixForms 认得）。
func psResolveInline(v string, vars map[string]string) string {
	return psSubstVars(strings.Trim(v, `"'`), vars)
}

// psSubstVars 替换已知变量引用；未知变量原样保留（pathHit 走 varhead）。
// 只替换 $name 形态（不处理 $()/表达式：不可静态核验，保留原样即保守）。
func psSubstVars(s string, vars map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "$env:temp") || strings.Contains(lower, "$env:tmp") {
		s = replaceFold(s, "$env:temp", "$TEMP")
		s = replaceFold(s, "$env:tmp", "$TMP")
	}
	for n, v := range vars {
		s = replaceFold(s, n, v)
	}
	return s
}

// replaceFold 不分大小写替换（PS 变量名不分大小写）。
func replaceFold(s, old, new string) string {
	if old == "" {
		return s
	}
	ls, lo := strings.ToLower(s), strings.ToLower(old)
	var b strings.Builder
	for {
		i := strings.Index(ls, lo)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		b.WriteString(new)
		s = s[i+len(old):]
		ls = ls[i+len(lo):]
	}
}

// psCallTargets 单条 PS 命令 → 写删目标。
func psCallTargets(c psCall, vars map[string]string, upstream func() []string) (writes, deletes []string) {
	res := func(v string) []string {
		out := psSplitList(psSubstVars(v, vars))
		for i := range out {
			out[i] = strings.Trim(out[i], `"'`)
		}
		return out
	}
	pathParams := func() []string {
		var out []string
		for n, v := range c.params {
			if psPathParams[n] && !strings.EqualFold(n, "destination") {
				out = append(out, res(v)...)
			}
		}
		return out
	}
	firstPath := func() []string {
		if v := psFirst(c.params["path"], c.params["literalpath"], c.params["filepath"], c.params["pspath"]); v != "" {
			return res(v)
		}
		if len(c.positional) > 0 {
			return res(c.positional[0])
		}
		return nil
	}
	switch c.verb {
	case "set-content", "add-content", "clear-content", "out-file", "tee-object",
		"export-csv", "export-clixml":
		writes = append(writes, firstPath()...)
	case "new-item":
		if p := firstPath(); len(p) > 0 {
			writes = append(writes, p...)
		} else if name := c.params["name"]; name != "" {
			writes = append(writes, res(name)...) // 相对 cwd：项目内放行
		}
	case "copy-item":
		var dst []string
		if v := psFirst(c.params["destination"], c.params["destinationpath"]); v != "" {
			dst = res(v)
		} else if len(c.positional) > 1 {
			dst = res(c.positional[1])
		}
		writes = append(writes, dst...)
	case "move-item":
		src := firstPath()
		var dst []string
		if v := psFirst(c.params["destination"], c.params["destinationpath"]); v != "" {
			dst = res(v)
		} else if len(c.positional) > 1 {
			dst = res(c.positional[1])
		}
		deletes = append(deletes, src...)
		writes = append(writes, dst...)
	case "rename-item":
		src := firstPath()
		deletes = append(deletes, src...)
		writes = append(writes, src...)
	case "remove-item":
		paths := append(pathParams(), firstPath()...)
		if len(paths) == 0 && c.piped && upstream != nil {
			paths = upstream()
		}
		deletes = append(deletes, paths...)
	case "compress-archive", "expand-archive":
		if v := psFirst(c.params["destinationpath"], c.params["destination"]); v != "" {
			writes = append(writes, res(v)...)
		}
	case "invoke-webrequest", "invoke-restmethod":
		if v := c.params["outfile"]; v != "" {
			writes = append(writes, res(v)...)
		}
	}
	// dedup 在 psTargets 统一做；此处保序拼接。
	return writes, deletes
}

// psDotNet 解析 [IO.File]/[IO.Directory] 静态方法调用（单段文本）。
// handled=true 表示本段已是可识别的 .NET 方法形态（不再走 cmdlet 解析）。
func psDotNet(text string, vars map[string]string) (writes, deletes []string, handled bool) {
	lower := strings.ToLower(text)
	i := strings.Index(lower, "[io.")
	if i < 0 {
		return nil, nil, false
	}
	rest := lower[i:]
	if !strings.HasPrefix(rest, "[io.file]") && !strings.HasPrefix(rest, "[io.directory]") {
		return nil, nil, false
	}
	sep := strings.Index(rest, "::")
	if sep < 0 {
		return nil, nil, false
	}
	after := text[i+sep+2:]
	open := strings.IndexByte(after, '(')
	if open < 0 {
		return nil, nil, false
	}
	method := strings.ToLower(strings.TrimSpace(after[:open]))
	method = strings.TrimPrefix(method, "static ")
	args := psParseArgs(after[open:], vars)
	switch method {
	case "writealltext", "writeallbytes", "writealllines", "appendalltext",
		"appendalllines", "createtext", "create", "openwrite",
		"createdirectory":
		if len(args) > 0 {
			writes = append(writes, args[0])
		}
	case "delete":
		if len(args) > 0 {
			deletes = append(deletes, args[0])
		}
	case "copy", "replace":
		if len(args) > 1 {
			writes = append(writes, args[1])
		}
	case "move":
		if len(args) > 0 {
			deletes = append(deletes, args[0])
		}
		if len(args) > 1 {
			writes = append(writes, args[1])
		}
	default:
		return nil, nil, false // 读型方法（exists/readalltext…）不算处理面
	}
	return writes, deletes, true
}

// psParseArgs 解析括号内实参（顶层逗号分隔，括号嵌套感知；引号已由
// tokenize 剥除者亦可工作）。返回解析后的路径实参（变量已替换）。
func psParseArgs(s string, vars map[string]string) []string {
	// 去掉首 '(' 与尾侧 ')'（取到同层闭合为止）
	depth := 0
	end := len(s)
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if depth == 0 && i > 0 {
			break
		}
	}
	body := s[1:end]
	var out []string
	depth = 0
	start := 0
	flushArg := func(a string) {
		a = strings.TrimSpace(a)
		if a == "" {
			return
		}
		if strings.ContainsAny(a, "([") {
			// 嵌套表达式（如 Path.Combine(…)）：提取其中路径字面量
			for _, lit := range psStringLits(a) {
				out = append(out, psSubstVars(lit, vars))
			}
			return
		}
		out = append(out, psSubstVars(strings.Trim(a, `"'`), vars))
	}
	for i, r := range body {
		switch r {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ',':
			if depth == 0 {
				flushArg(body[start:i])
				start = i + 1
			}
		}
	}
	flushArg(body[start:])
	return out
}

// psStringLits 提取表达式中首个字符串字面量（去引号）；无引号时按逗号
// 分隔取片段。仅用于 Path.Combine 类嵌套形态的保守提取。
func psStringLits(s string) []string {
	var out []string
	var b strings.Builder
	inQuote := rune(0)
	for _, r := range s {
		if inQuote != 0 {
			if r == inQuote {
				out = append(out, b.String())
				b.Reset()
				inQuote = 0
				continue
			}
			b.WriteRune(r)
			continue
		}
		if r == '\'' || r == '"' {
			inQuote = r
		}
	}
	return out
}

// psScripts 从一段 tokens 提取需按 PS 方言分析的代码文本。
//   - head 是 powershell/pwsh：-Command/-c 实参；-EncodedCommand 解码；
//     -File 的路径由 psScriptFile 单独返回（内容不读）；
//   - head 是 PS 动词/别名或 [IO.*] 方法形态：本段原文；
//   - 其余 → nil。
func psScripts(toks []string) (scripts []string, scriptFile string, opaque bool) {
	if len(toks) == 0 {
		return nil, "", false
	}
	head := strings.ToLower(baseName(toks[0]))
	if !powershellShells[head] {
		lt := strings.ToLower(toks[0])
		if _, ok := psAliases[lt]; ok {
			return []string{smartJoin(toks)}, "", false
		}
		if _, ok := psVerbKind[lt]; ok {
			return []string{smartJoin(toks)}, "", false
		}
		if strings.Contains(lt, "[io.") {
			return []string{smartJoin(toks)}, "", false
		}
		return nil, "", false
	}
	for i := 1; i < len(toks); i++ {
		lt := strings.ToLower(toks[i])
		switch lt {
		case "-command", "-c", "-e":
			if i+1 < len(toks) {
				// 未加引号的 -Command Remove-Item F:\x 形态：标志后全部实参
				// 都是脚本文本（PowerShell 把余下参数拼成命令行）。裸空格
				// 拼接即可——引号形态下脚本已是单 token（内含引号原样保留），
				// smartJoin 会给整串再套引号导致内层不可解析。
				return []string{strings.Join(toks[i+1:], " ")}, "", false
			}
			return nil, "", true
		case "-encodedcommand", "-enc", "-ec", "-encoded":
			if i+1 >= len(toks) {
				return nil, "", true
			}
			if dec, ok := decodePSB64(toks[i+1]); ok {
				return []string{dec}, "", false
			}
			return nil, "", true // 解码失败：不透明载荷
		case "-file", "-f":
			if i+1 < len(toks) {
				return nil, toks[i+1], false
			}
			return nil, "", true
		}
	}
	// 无显式标志但带非 flag 实参：powershell.exe 把其余实参当命令行文本
	// （等价 -Command），按 PS 方言分析；`-File` 形态已在上面单独返回。
	for i := 1; i < len(toks); i++ {
		if !strings.HasPrefix(toks[i], "-") && !strings.HasPrefix(toks[i], "/") {
			return []string{strings.Join(toks[i:], " ")}, "", false
		}
	}
	return nil, "", false
}

// decodePSB64 解 -EncodedCommand（base64 → UTF-16LE 文本），上限 64KB。
func decodePSB64(s string) (string, bool) {
	if len(s) > 64*1024 {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(s); err != nil {
			return "", false
		}
	}
	if len(raw)%2 != 0 {
		return "", false
	}
	u16 := make([]uint16, len(raw)/2)
	for i := 0; i < len(u16); i++ {
		u16[i] = uint16(raw[2*i]) | uint16(raw[2*i+1])<<8
	}
	return string(utf16.Decode(u16)), true
}

// psFirstPositional 提取首个非 flag 实参（列表/取项类命令的路径面；
// upstreamPaths 用：`gci X | Remove-Item` 的 X 即下游删除目标）。
func psFirstPositional(args []string) []string {
	for _, a := range args {
		if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "/") {
			continue
		}
		return []string{a}
	}
	return nil
}

// dedupStrings 去重保序（目标集去重用；空串剔除）。
func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := in[:0]
	for _, s := range in {
		if strings.TrimSpace(s) == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
