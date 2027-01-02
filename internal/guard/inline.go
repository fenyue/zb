package guard

import (
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode"
)

// 语言内联载荷与 MCP 执行通道分析（2026-11-23 三版）。
//
// 面一：bash 里 `python -c … / node -e … / perl -e … / ruby -e … / php -r …`
// 的代码文本——语法上不可静态求值，采用双条件判定：
// 载荷含「项目外绝对路径字面量」∧ 含「写/删标记」才 ask（方向=宁多判，
// 但读型脚本、项目内路径脚本零打扰）。
// 面二：MCP 执行工具（zb 自家 run_exec/run_script/net_fetch 与其它插件的
// output 类路径键）当前在 main.go 走 default→allowOut，是整面缺口；这里把
// 三个已知执行工具合成到既有判定面（Bash/Write/不透明载荷），未知工具只扫
// 「写型键名」（output/save_to/destination…）并把值按 Write 目标判定。

// absPathRe 提取代码字符串里的绝对路径字面量（Windows 盘符/UNC/POSIX 绝对）。
// POSIX 形态（`/x/...` 单字母盘符挂载与 `/` 开头普通绝对路径，2026-11-26
// 批次 D 补面）原先不覆盖：与 URL、相对多段路径、日期串的混淆面由
// absPathsIn 的路径起点边界过滤器兜住（写目标语境一律视为项目外绝对路径，
// 探针 8 正例 2 反例程序化验证）。M1 ⑨收紧在 absPathsIn 逐匹配后过滤：
// 提取前剥 URL 字面量、Windows 下 POSIX 支只认 MSYS 盘符挂载形态、盘符/
// MSYS 匹配的空格截断片段剔除。
var absPathRe = regexp.MustCompile(`(?i)(?:[a-z]:[\\/][^\s'"` + "`" + `;|&<>(){}\[\]]*|\\\\[a-z0-9._$-]+\\[^\s'"` + "`" + `;|&<>(){}\[\]]*|/[^\s'"` + "`" + `;|&<>(){}\[\]]*)`)

// reURLLiteral URL 字面量（scheme:// 起，M1 ⑨）：提取前整体剥除（空格占位
// ，提取串偏移不外用），杜绝 URL 尾被 POSIX 支当裸词路径、被盘符支当盘符
// 路径——12-06 两机审计 R-inline-write 误报源（裸词 33/URL 12/盘符 18）。
var reURLLiteral = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s'"` + "`" + `]*`)

// inlineWriteMarkers 写/删/执行标记（小写子串）。命中任一才认为载荷有
// 落盘/删除/执行面——纯读脚本（print(open(…).read())）不触发 ask。
var inlineWriteMarkers = map[string][]string{
	"python": {
		".write_text(", ".write_bytes(", ".writelines(", ".unlink(", ".mkdir(",
		"os.remove", "os.unlink", "os.rmdir", "os.removedirs",
		"os.rename", "os.replace", "os.makedirs", "os.mkdir", "shutil.",
		"subprocess", "os.system", "os.popen",
	},
	"node": {
		"writefile", "appendfile", "createwritestream", "unlink", "rmsync",
		"rmdir", "rename", "copyfile", "mkdir", "execsync", "exec(", "spawn",
		"writefilesync",
	},
	"perl":  {"open", "unlink", "rename", "system", "print"},
	"ruby":  {"file.write", "file.delete", "file.open", "fileutils", "system", "io.write"},
	"php":   {"file_put_contents", "unlink", "rename", "copy(", "mkdir", "system", "exec("},
	"go":    {"os.writefile", "os.create", "os.remove", "os.rename", "os.mkdir", "os.mkdirtemp", "ioutil.writefile", "exec.command", "os.exec"},
	"shell": {"rm ", "del ", ">", ">>", "cp ", "mv ", "tee "},
}

// genericWriteMarkers 未知语言兜底标记（保守：常见写/删/执行词）。
var genericWriteMarkers = []string{
	"write", "remove", "unlink", "rmtree", "rename", "delete", "mkdir",
	"system(", "exec(", "subprocess", "spawn", ">",
}

// pyWriteOpenRes python open() 的写模式面：open(p, 'w'/'a'/'x'/'r+'/…) 与
// open(p, mode='…')。裸 "open(" 不能当标记（读型 open 占多数，矩阵实测定
// 会误报读脚本），故单列正则。路径串里出现 w/a/x 不算（只认第二实参/关键字）。
var pyWriteOpenRes = []*regexp.Regexp{
	regexp.MustCompile(`open\s*\([^()]*,\s*['"][rwaxbt+]*[wax+][rwaxbt+]*['"]`),
	regexp.MustCompile(`open\s*\([^()]*mode\s*=\s*['"][rwaxbt+]*[wax+][rwaxbt+]*['"]`),
	regexp.MustCompile(`\.open\s*\(\s*['"][rwaxbt+]*[wax+][rwaxbt+]*['"]`),
}

// pyHasWrite python 载荷是否含写删面（open 写模式正则 + 其余标记子串）。
func pyHasWrite(lc string) bool {
	for _, re := range pyWriteOpenRes {
		if re.MatchString(lc) {
			return true
		}
	}
	for _, m := range inlineWriteMarkers["python"] {
		if strings.Contains(lc, m) {
			return true
		}
	}
	return false
}

// inlineRiskTargets 语言载荷风险目标：写/删标记 ∧ 绝对路径字面量。
// 返回绝对路径字面量（未归一化，交给 pathHit 白名单/项目内判定）。
func inlineRiskTargets(lang, code string) []string {
	if strings.TrimSpace(code) == "" {
		return nil
	}
	lc := strings.ToLower(code)
	var hasWrite bool
	if strings.ToLower(strings.TrimSpace(lang)) == "python" {
		hasWrite = pyHasWrite(lc)
	} else {
		markers, ok := inlineWriteMarkers[strings.ToLower(strings.TrimSpace(lang))]
		if !ok || len(markers) == 0 {
			markers = genericWriteMarkers
		}
		for _, m := range markers {
			if strings.Contains(lc, m) {
				hasWrite = true
				break
			}
		}
	}
	if !hasWrite {
		return nil
	}
	return absPathsIn(code)
}

// absPathsIn 提取代码里的盘符/UNC/POSIX 绝对路径字面量；双反斜杠转义
// （`F:\\x`）还原为单反斜杠（normalizer 按单分隔符形态前缀比对）。
// POSIX 新形态（批次 D）加路径起点边界过滤：匹配起点前紧邻字母/数字/
// ._-~: 时不是路径起点——相对多段路径（sub/dir/x）、URL scheme（http://）、
// 日期串（2026/11/26）一律剔除；盘符与反斜杠 UNC 两类老形态不经过滤器，
// 提取行为与补面前逐字节一致。
// M1 ⑨收紧（12-06 审计建议）：
//   - 提取前整体剥除 URL 字面量（scheme:// 起）；
//   - Windows 下 POSIX 支只认 MSYS 盘符挂载形态（/c/…、/f/…），其余斜杠
//     片段（/api/users、/home/x）不是本机绝对路径；darwin 维持原逻辑；
//   - Windows 下空格截断剔除只对「非引号包裹」的裸词形态生效（评审
//     2026-12-18 warning 收窄）：引号内带空格路径（open('C:\Program
//     Files\x')）是明确路径字面量=真实写目标，照常命中按既有规则判；
//     裸词截断（审计 65% 误报主体）继续剔除。判定归属不受截断影响，
//     Verdict.Paths 展示引号形态的截断首段。
func absPathsIn(code string) []string {
	code = reURLLiteral.ReplaceAllStringFunc(code, func(u string) string {
		// 修 6 B2：file:// 是本机拷贝原语（curl -T x file:///F:/out 真实
		// 落盘），不剥除——其路径部分经 UNC/MSYS/盘根判定照常命中；其余
		// scheme 剥除（防注释/文档 URL 误伤，tester 实证原剥法连带丢写原语）。
		if strings.HasPrefix(strings.ToLower(u), "file://") {
			return u
		}
		return " "
	})
	win := runtime.GOOS == "windows"
	locs := absPathRe.FindAllStringIndex(code, -1)
	out := make([]string, 0, len(locs))
	for _, loc := range locs {
		raw := code[loc[0]:loc[1]]
		legacy := absLitLegacyForm(raw)
		if loc[0] > 0 && !legacy && isPathStartAdj(code[loc[0]-1]) {
			continue
		}
		// M1 ⑨+修 5 B1：Windows 下非 MSYS 盘符形态的单斜杠 POSIX 片段不作
		// 为风险目标（tester 本机落盘实证）；正斜杠 `//` 前缀（UNC
		// //host/share、命名空间 //./ 与 //?/）视同绝对路径照常命中。
		if win && !legacy && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") && msysDriveRoot(raw) == raw {
			continue
		}
		// M1 ⑨：空格截断防误报（仅 windows；darwin 维持原提取行为）。
		// 评审收窄：引号包裹的匹配（向前同行数引号奇数=引号内）不剔除——
		// 引号内带空格是完整路径字面量，非截断噪声。
		if win && loc[1] < len(code) && code[loc[1]] == ' ' {
			k := loc[1]
			for k < len(code) && code[k] == ' ' {
				k++
			}
			if k < len(code) && isPathStartAdj(code[k]) && !inQuotedSpan(code, loc[0]) {
				continue
			}
		}
		// POSIX 新形态尾斜杠跳过（2026-11-26 追加微修，deny 通道假阳性收
		// 窄，方向与「没写明白的全拒」拍板一致）：尾斜杠=URL 路径/正则模式/
		// 目录引用，非文件路径，真实文件路径不以 `/` 结尾；含此形态字面量
		// 的载荷不再凭它升 deny。老盘符/反斜杠 UNC 形态不过滤（行为与补面
		// 前一致），单字母挂载 `/x` 无尾斜杠不受影响。
		if !legacy && strings.HasSuffix(raw, "/") {
			continue
		}
		lit := code[loc[0]:loc[1]]
		if strings.Contains(lit, `\\`) {
			lit = strings.ReplaceAll(lit, `\\`, `\`)
		}
		lit = strings.TrimRight(lit, "\\/")
		if lit != "" {
			out = append(out, lit)
		}
	}
	return dedupStrings(out)
}

// inQuotedSpan 报告 code[start] 是否处于引号跨度内（同行向前扫到行首/
// 串首，统计单双引号出现次数，奇数=引号内）。启发式：不处理转义引号
// （\'/\"）与跨行引号；混用引号种类按总数奇偶近似。误判方向为多命中
// （保守），不放宽拦截面。
func inQuotedSpan(code string, start int) bool {
	count := 0
	for i := start - 1; i >= 0 && code[i] != '\n'; i-- {
		if code[i] == '\'' || code[i] == '"' {
			count++
		}
	}
	return count%2 == 1
}

// absLitLegacyForm 报告匹配串首是否补面前已有的老形态（盘符/反斜杠 UNC）。
func absLitLegacyForm(s string) bool {
	if len(s) >= 2 && isASCIILetter(s[0]) && s[1] == ':' {
		return true
	}
	return strings.HasPrefix(s, `\`)
}

// isPathStartAdj 报告字节 b 是否「非路径起点」前邻字符（POSIX 新形态专用）。
func isPathStartAdj(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b == '.' || b == '_' || b == '-' || b == '~' || b == ':'
}

// newAnalysis 构造判定上下文（analyze 与 MCP/不透明载荷入口共用）。
// offPeak=闲时会话（2026-11-24 围栏写入三档）：R-write「项目外写」ask 决策
// 点折 deny 用；MCP/不透明载荷面恒 false——其执行面规则本就是 deny 档，
// 无 ask 折档需求。
func newAnalysis(cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile, offPeak bool) *analysis {
	if strings.TrimSpace(projectRoot) == "" {
		return nil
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
		protectsRaw: protectDirs,
		rf:          rf,
		session:     session,
		offPeak:     offPeak,
	}
	a.roots = append([]string{normBase(projectRoot)}, normalizeAll(rf.ExtraRoots)...)
	a.junc = rf.JunctionMap
	a.allows = allowEntriesOf(rf, projectRoot)
	return a
}

// analyzeOpaque 不透明脚本载荷判定（run_script 与 bash 内联共用出口）。
func analyzeOpaque(lang, code, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile) Verdict {
	a := newAnalysis(cwd, projectRoot, session, tempDirs, protectDirs, rf, false)
	if a == nil {
		return Verdict{Decision: DecisionAllow}
	}
	paths := inlineRiskTargets(lang, code)
	if len(paths) == 0 {
		return Verdict{Decision: DecisionAllow}
	}
	h := a.pathHit(paths)
	if h == nil {
		return Verdict{Decision: DecisionAllow}
	}
	// 不透明载荷不可静态核验：2026-11-24 用户拍板 ask→deny（不再弹窗，直接
	// 拒绝并引导改用项目内绝对路径/可解析相对路径）。
	return Verdict{Decision: DecisionDeny, Rule: "R-inline-write", Paths: h.paths,
		Reason: truncateRunes(reasonInlineWrite(lang, h), reasonMaxRunes)}
}

// AnalyzeOpaqueScript 供 main.go 的 run_script 通道调用（导出面）。
func AnalyzeOpaqueScript(lang, code, cwd, projectRoot, session string, tempDirs, protectDirs []string, rf RulesFile) Verdict {
	return analyzeOpaque(lang, code, cwd, projectRoot, session, tempDirs, protectDirs, rf)
}

// mcpWriteKeys 写型键名集合（normalize 后：小写去下划线/连字符）。
// M1 ⑤补 filename/filepath：第三方 MCP 通道仅给这两键时写目标此前全漏
// （对照 savepath=ask）。裸 file 键不收（评审 2026-12-18 warning）：裸
// file 键多为读取语义——zb 自有 mcp__zb__log 即用 file 传项目外日志路径
// （只读），收进来会对跨项目/数据根读日志弹 ask 误报；写面由
// filename/filepath 承担。
var mcpWriteKeys = map[string]bool{
	"outputpath": true, "outputfile": true, "outputdir": true, "outputdirectory": true,
	"outpath": true, "outfile": true, "outdir": true, "out": true, "output": true,
	"savepath": true, "saveto": true, "savefile": true, "saveas": true,
	"destpath": true, "destfile": true, "destdir": true, "destinationpath": true,
	"destinationfile": true, "destination": true, "dest": true, "targetpath": true,
	"targetfile": true, "target": true, "writepath": true, "writefile": true,
	"filename": true, "filepath": true,
}

// mcpAmbiguousWriteKeys 歧义写型键名集合（normalize 后）：既可能作写目标
// 也可能作读目标（zb 自有 grep/glob/log 用 path 传项目外读路径）。仅在非
// 只读 MCP 工具上纳入 R-write 判定，读类工具跳过避免误伤（2027-01-01 批
// 次，闭合第三方 MCP 用 path/target_dir/write_to 等键写项目外的绕过面）。
var mcpAmbiguousWriteKeys = map[string]bool{
	"path": true, "dir": true, "directory": true, "targetdir": true,
	"savelocation": true, "writeto": true, "topath": true, "outputfilepath": true,
	"to": true, "newpath": true, "destinationdir": true,
}

// mcpKnownReadTools 已知只读 MCP 工具短名（normalizeKey 后）：zb 自家读面
// 工具。命中即跳过歧义键扫描与 R-secret 内容面（读类工具读到密钥内容不
// 应被 deny）。
var mcpKnownReadTools = map[string]bool{
	"grep": true, "glob": true, "log": true, "lessonsquery": true,
	"knowledgequery": true, "envquery": true, "listtags": true, "wait": true,
}

// mcpReadVerbs / mcpWriteVerbs 工具名动词表（小写，mcpToolWords 切词后匹
// 配）。写动词优先于读动词（get_and_write 按写面判）；未知工具保守按写面。
var mcpReadVerbs = map[string]bool{
	"read": true, "get": true, "list": true, "search": true, "grep": true,
	"glob": true, "find": true, "query": true, "view": true, "show": true,
	"stat": true, "inspect": true, "head": true, "tail": true, "cat": true,
	"describe": true, "lookup": true, "fetch": true, "ls": true,
}

var mcpWriteVerbs = map[string]bool{
	"write": true, "create": true, "edit": true, "save": true, "delete": true,
	"remove": true, "move": true, "copy": true, "export": true, "upload": true,
	"put": true, "post": true, "append": true, "patch": true, "replace": true,
	"mkdir": true, "rename": true, "set": true, "update": true, "add": true,
	"insert": true, "apply": true, "download": true,
}

// mcpContentKeys 内容型键名集合（normalize 后）：非只读 MCP 工具上这些键
// 下的字符串参与 R-secret 密钥面扫描（2027-01-01 补面，闭合第三方 MCP 用
// content/new_string 等键写密钥内容的通道缺口）。
var mcpContentKeys = map[string]bool{
	"content": true, "contents": true, "text": true, "body": true, "data": true,
	"newstring": true, "newtext": true, "code": true, "source": true,
	"newsource": true, "filecontent": true, "filetext": true, "patch": true,
	"value": true, "newvalue": true, "secret": true,
}

// mcpToolShort 取 MCP 工具短名（最后一个 "__" 之后；无 "__" 原样返回）。
func mcpToolShort(toolName string) string {
	if i := strings.LastIndex(toolName, "__"); i >= 0 {
		return toolName[i+2:]
	}
	return toolName
}

// mcpToolWords 工具名切词（小写）：按非字母数字与 camelCase 边界（小写→
// 大写）切分，供读写动词识别。
func mcpToolWords(name string) []string {
	var words []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			words = append(words, strings.ToLower(b.String()))
			b.Reset()
		}
	}
	rs := []rune(name)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && unicode.IsLower(rs[i-1]) {
			flush()
		}
		b.WriteRune(r)
	}
	flush()
	return words
}

// mcpToolReadOnly 按工具短名判定是否只读：已知只读集合 → true；含任一写
// 动词 → false（写动词优先于读动词）；否则含读动词 → true；未知工具保守
// 按写面（false）。
func mcpToolReadOnly(short string) bool {
	if mcpKnownReadTools[normalizeKey(short)] {
		return true
	}
	words := mcpToolWords(short)
	for _, w := range words {
		if mcpWriteVerbs[w] {
			return false
		}
	}
	for _, w := range words {
		if mcpReadVerbs[w] {
			return true
		}
	}
	return false
}

// mcpSecretText 递归收集 MCP tool_input 中内容型键（mcpContentKeys）下的
// 全部字符串（含嵌套 map/数组，如 edits[].new_string），以换行拼接供
// FindSecretHits 扫描（换行保左边界，防相邻串粘连吞掉密钥前缀边界）。
func mcpSecretText(input map[string]any) string {
	var parts []string
	var collectAll func(v any)
	collectAll = func(v any) {
		switch t := v.(type) {
		case string:
			parts = append(parts, t)
		case map[string]any:
			for _, val := range t {
				collectAll(val)
			}
		case []any:
			for _, it := range t {
				collectAll(it)
			}
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, val := range t {
				if mcpContentKeys[normalizeKey(k)] {
					collectAll(val)
					continue
				}
				walk(val)
			}
		case []any:
			for _, it := range t {
				walk(it)
			}
		}
	}
	walk(input)
	return strings.Join(parts, "\n")
}

// mcpWritePaths 递归扫描 MCP tool_input，收集写型键名的字符串值：严格键
// （mcpWriteKeys）对所有工具恒收集；歧义键（mcpAmbiguousWriteKeys）仅在
// 非只读工具上收集（读类工具带 path 读项目外不误拦）。
func mcpWritePaths(input map[string]any, short string) []string {
	readOnly := mcpToolReadOnly(short)
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, val := range t {
				nk := normalizeKey(k)
				if s, ok := val.(string); ok && looksLikePathValue(s) &&
					(mcpWriteKeys[nk] || (!readOnly && mcpAmbiguousWriteKeys[nk])) {
					out = append(out, s)
					continue
				}
				walk(val)
			}
		case []any:
			for _, it := range t {
				walk(it)
			}
		}
	}
	walk(input)
	return dedupStrings(out)
}

// normalizeKey 键名归一：小写并去掉 _ - 空格。
func normalizeKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if r == '_' || r == '-' || r == ' ' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// looksLikePathValue 粗判值是否可能是路径（含分隔符或盘符），避免把
// output="json"/"mp4" 这类枚举值当路径。
func looksLikePathValue(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 4096 {
		return false
	}
	if strings.ContainsAny(s, `/\`) {
		return true
	}
	if len(s) >= 2 && isASCIILetter(s[0]) && s[1] == ':' {
		return true
	}
	return strings.HasSuffix(s, ".mp4") || strings.HasSuffix(s, ".png") ||
		strings.HasSuffix(s, ".jpg") || strings.HasSuffix(s, ".json") ||
		strings.HasSuffix(s, ".md") || strings.HasSuffix(s, ".txt")
}

// buildArgv 把 argv 合成为 shell 命令行面（供 guard 分析，不用于真实执行）：
// 仅含空白/元字符的实参加双引号，普通 token 原样——保持 `cmd /c …`、
// `powershell -Command …` 这类标志+内层的原形，避免全量引号让 cmdCInnerText
// 等按词边界识别的路径失效。
func buildArgv(exe string, args []string) string {
	needQuote := func(s string) bool {
		if s == "" {
			return true
		}
		return strings.ContainsAny(s, " \t\"'`;|&<>$()")
	}
	quote := func(s string) string {
		if !needQuote(s) {
			return s
		}
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, quote(exe))
	for _, a := range args {
		parts = append(parts, quote(a))
	}
	return strings.Join(parts, " ")
}

// inputValFold 从 MCP tool_input 取值：执行侧 encoding/json→结构体对键名
// 大小写不敏感（`CMD`/`EXE`/`ARGS` 都会被接收），围栏只读小写键会被大写
// 变体绕过（2026-12-09 双评审 P2）。小写精确键优先，否则折叠匹配。
func inputValFold(input map[string]any, key string) (any, bool) {
	if v, ok := input[key]; ok {
		return v, true
	}
	for k, v := range input {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

// inputStrFold 大小写不敏感取字符串值（缺失/类型不符=空串）。
func inputStrFold(input map[string]any, key string) string {
	v, ok := inputValFold(input, key)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// inputSliceFold 大小写不敏感取字符串数组（JSON 解码的 []any 形态）。
func inputSliceFold(input map[string]any, key string) []string {
	v, ok := inputValFold(input, key)
	if !ok {
		return nil
	}
	return stringsFromAny(v)
}

// inputCwd 取工具输入里显式声明的 cwd（仅绝对形态生效），否则回退调用方
// cwd。绝对判定用 filepath.IsAbs 或包内 absPathForm：后者识别跨平台路径
// 形态（如 Windows 盘符样本在 macOS/Linux 上的测试），保证判定不随运行
// 平台漂移。wait/batch 执行侧仍用 filepath.IsAbs 拒绝相对 cwd——围栏这里
// 只取分析基准，不改变执行面校验，二者职责不同。
func inputCwd(input map[string]any, cwd string) string {
	if c := strings.TrimSpace(inputStrFold(input, "cwd")); c != "" &&
		(filepath.IsAbs(c) || absPathForm(c)) {
		return c
	}
	return cwd
}

// analyzeWaitCommand 分析 wait 的条件命令面（2026-12-09）：cmd/argv 此前
// 不在 mcpWriteKeys 写型键集合内，wait type=cmd 的命令完全绕过围栏。判定
// 与 run_exec 同源：argv→buildArgv 后走结构化 argv 通道；cmd 串由工具直接
// `cmd /c`（Windows）或 `/bin/sh -c`（Unix）执行，不经 bash→MSYS 转译，
// 故同样按 argvChannel=true 判定（否则 `cmd /c scripts\deploy-e.cmd` 这类
// 与 run_exec 同文本的命令会被 R-shell-cmd-msys 误拒）。既有规则不放宽；
// argv 优先于 cmd，与执行面一致。
//
// 已知边界（与 run_exec 同病，本层未建模、不新增判定）：
//   - cmd.exe 的 `&` 串联与 `%VAR%` 展开按字面文本分析；
//   - Windows 原生 copy/xcopy/robocopy 未进 writeTargets。
//
// handled=false 表示非 cmd 类型且无命令字段，交回通用写型键扫描。
func analyzeWaitCommand(input map[string]any, cwd, projectRoot, session string,
	tempDirs, protectDirs []string, rf RulesFile, offPeak bool) (Verdict, bool) {
	typ := inputStrFold(input, "type")
	cmdStr := inputStrFold(input, "cmd")
	argv := inputSliceFold(input, "argv")
	if strings.TrimSpace(typ) != "cmd" && strings.TrimSpace(cmdStr) == "" && len(argv) == 0 {
		return Verdict{}, false
	}
	base := inputCwd(input, cwd)
	if len(argv) > 0 {
		return analyze(buildArgv(argv[0], argv[1:]), base, projectRoot, session,
			tempDirs, protectDirs, 0, rf, true, offPeak), true
	}
	if strings.TrimSpace(cmdStr) != "" {
		return analyze(cmdStr, base, projectRoot, session,
			tempDirs, protectDirs, 0, rf, true, offPeak), true
	}
	return Verdict{Decision: DecisionAllow}, true // 参数错误由 wait 工具自报
}

// analyzeBatchCommands 逐条分析 batch 的 commands[].exe/args（2026-12-09，
// 与 wait 同类缺口）：每条与 run_exec 同源走结构化 argv 通道，首个非放行
// 判定即返回（与 run_exec 单条语义一致）；cwd 取该条 cwd（绝对才生效）。
// exe 先 TrimSpace 再送 buildArgv：batch 执行侧先 trim 再 LookPath，不 trim
// 会让 `{"exe":" cmd",…}` 的引号首词绕过 cmd 分支识别（双评审 P1）。
// commands 缺失/为空/无一条可识别时 handled=false，交回通用写型键扫描
// （格式异常不 panic）。
func analyzeBatchCommands(input map[string]any, cwd, projectRoot, session string,
	tempDirs, protectDirs []string, rf RulesFile, offPeak bool) (Verdict, bool) {
	cv, ok := inputValFold(input, "commands")
	if !ok {
		return Verdict{}, false
	}
	arr, ok := cv.([]any)
	if !ok || len(arr) == 0 {
		return Verdict{}, false
	}
	handled := false
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		exe := strings.TrimSpace(inputStrFold(m, "exe"))
		if exe == "" {
			continue
		}
		handled = true
		base := inputCwd(m, cwd)
		v := analyze(buildArgv(exe, inputSliceFold(m, "args")), base, projectRoot, session,
			tempDirs, protectDirs, 0, rf, true, offPeak)
		if v.Decision != DecisionAllow {
			return v, true
		}
	}
	if !handled {
		return Verdict{}, false
	}
	return Verdict{Decision: DecisionAllow}, true
}

// AnalyzeMCP MCP 工具调用判定入口（main.go 对 mcp__* 前缀工具调用）：
//   - run_exec：argv 合成命令 → 既有 Bash 判定面（含 PS/cmd/解释器分支）
//   - run_script：语言载荷 → 不透明脚本判定面
//   - net_fetch：save_to → Write 目标判定面
//   - wait：type=cmd 的 cmd 串 / argv → 与 run_exec 同源命令判定面
//   - batch：commands[].exe/args → 逐条与 run_exec 同源判定
//   - 其它工具：写型键名扫描 → Write 目标判定面
//
// offPeak 闲时折档（2026-11-25 残面收敛）：与 AnalyzeSessionOffPeak 同语义，
// run_exec/net_fetch/wait/batch/写型键扫描各路的「项目外∧白名单外 ask」折
// deny；查询失败 fail-open 由调用方保证（main.go 恒传 false）。run_script
// 不透明载荷已是 deny 面（R-inline-write），无 ask 需折。
func AnalyzeMCP(toolName string, input map[string]any, cwd, projectRoot, session string,
	tempDirs, protectDirs []string, rf RulesFile, offPeak bool) Verdict {
	short := mcpToolShort(toolName)
	switch short {
	case "run_exec":
		exe := inputStrFold(input, "exe")
		args := inputSliceFold(input, "args")
		base := cwd
		if c := inputStrFold(input, "cwd"); strings.TrimSpace(c) != "" {
			base = c
		}
		// zb exp 载荷面（2026-11-28 P1-2）：exe=zb 且首个 arg=exp 时，run
		// --cmd 的 shell 载荷 / export --out 的写目标先走专门判定；命中
		// deny/ask 直接返回，无风险面再继续通用 argv 分析。
		if v, handled := AnalyzeZbExp(exe, args, base, projectRoot, session,
			tempDirs, protectDirs, rf, offPeak); handled && v.Decision != DecisionAllow {
			return v
		}
		cmd := buildArgv(exe, args)
		return analyze(cmd, base, projectRoot, session, tempDirs, protectDirs, 0, rf, true, offPeak)
	case "run_script":
		lang := inputStrFold(input, "lang")
		code := inputStrFold(input, "code")
		return analyzeOpaque(lang, code, cwd, projectRoot, session, tempDirs, protectDirs, rf)
	case "net_fetch":
		if dest := inputStrFold(input, "save_to"); strings.TrimSpace(dest) != "" {
			return analyzeFilePath(dest, RuleToolWrite, "", "", cwd, projectRoot, session, tempDirs, protectDirs, rf, offPeak)
		}
		return Verdict{Decision: DecisionAllow}
	case "wait":
		// wait type=cmd 的命令此前不在写型键集合内，完全绕过围栏
		// （2026-12-09）：补与 run_exec 同源的命令分析。
		if v, handled := analyzeWaitCommand(input, cwd, projectRoot, session,
			tempDirs, protectDirs, rf, offPeak); handled {
			return v
		}
	case "batch":
		// batch 的 commands[].exe/args 同类缺口（2026-12-09）：逐条按
		// run_exec argv 通道分析，首个违规优先。
		if v, handled := analyzeBatchCommands(input, cwd, projectRoot, session,
			tempDirs, protectDirs, rf, offPeak); handled {
			return v
		}
	}
	// 通用面（2027-01-01 补齐）：写型键按工具读写语义收集（歧义键仅非只读
	// 工具收），先查 R-secret 内容面再走写目标归属判定（次序同 analyzeFilePath：
	// 密钥落盘项目内同样拦）。只读工具跳过 R-secret 避免读类误伤；写目标
	// 全部位于 secret/ 段时豁免（无写目标不豁免）。
	writePaths := mcpWritePaths(input, short)
	if !mcpToolReadOnly(short) && !rf.builtinDisabled("R-secret") {
		if txt := mcpSecretText(input); txt != "" && len(FindSecretHits(txt)) > 0 {
			exempt := len(writePaths) > 0
			for _, p := range writePaths {
				if !pathInSecretDir(p) {
					exempt = false
					break
				}
			}
			if !exempt {
				targets := writePaths
				if len(targets) == 0 {
					targets = []string{"(MCP 工具输入内容，未提供文件路径)"}
				}
				h := &ruleHit{paths: targets, cwd: cwd}
				return Verdict{Decision: DecisionDeny, Rule: "R-secret", Paths: h.paths,
					Reason: truncateRunes(reasonSecret(h), reasonMaxRunes)}
			}
		}
	}
	// 通用写型键扫描：任一目标非放行即返回该判定（首个违规优先）。
	for _, p := range writePaths {
		v := analyzeFilePath(p, RuleToolWrite, "", "", cwd, projectRoot, session, tempDirs, protectDirs, rf, offPeak)
		if v.Decision != DecisionAllow {
			return v
		}
	}
	return Verdict{Decision: DecisionAllow}
}

// stringsFromAny JSON 数组值 → []string。
func stringsFromAny(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// reasonInlineWrite 不透明载荷 deny 文案。
func reasonInlineWrite(lang string, h *ruleHit) string {
	name := strings.TrimSpace(lang)
	if name == "" {
		name = "脚本"
	}
	return "【zb 围栏】已拒绝：不透明 " + name + " 脚本载荷含项目外绝对路径且带写/删/执行语义，围栏无法静态核验真实行为：\n  - " +
		strings.Join(h.paths, "\n  - ") +
		"\n请改用项目内绝对路径或可解析的相对路径操作；需要脚本时写成项目内文件再执行。"
}
