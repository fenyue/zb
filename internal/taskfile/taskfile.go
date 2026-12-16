// Package taskfile 解析计划文件 v2 格式：需求点（验收条目的唯一来源）与
// 功能验收条目（命令+期望），供 zb task check / zb task verify 共用。
// 格式不合法不猜：问题带行号写进 Problems，缺节只置 Has*Section=false。
package taskfile

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Bucket 验收条目的来源桶。
type Bucket string

const (
	BucketDirect Bucket = "直译" // 用户原话直接推出
	BucketDoubt  Bucket = "存疑" // 模型拿不准，等用户拍板
	BucketExtra  Bucket = "补充" // 模型自己加的非必须项
)

// Requirement 需求点节里的一条。
type Requirement struct {
	ID     string // "R1"
	Text   string // 去掉来源括注后的正文
	Source string // 来源括注内文本（如「用户原话「…」」），没有则空
	Line   int    // 行号，1 起
}

// Expect 一条期望子句。
type Expect struct {
	Kind string // "rc" | "contains" | "lacks" | "empty"
	RC   int    // Kind=="rc"
	Sub  string // Kind=="contains"/"lacks"
}

// Item 功能验收节里的一条（两行一组）。
type Item struct {
	ID       string // "A1"
	Bucket   Bucket
	Refs     []string // 引用的需求点编号；补充桶为空
	Desc     string
	Mode     string   // "auto" | "manual"
	Cmd      string   // auto：命令（去掉反引号）
	Expects  []Expect // auto：期望；省略=仅 rc=0
	Manual   string   // manual：说明
	Line     int      // 首行行号，1 起
	Problems []string // 非空=条目格式不合法，每条含行号
}

// Doc 一份计划文件的解析结果。
type Doc struct {
	HasReqSection  bool
	Reqs           []Requirement
	HasFuncSection bool
	HasRegression  bool
	Items          []Item
	Problems       []string // 文件级问题（孤立验行、编号重复），每条含行号
}

// 词表：zb task check 用，调词只改这里。
var VagueWords = []string{"大概", "可能", "应该", "差不多", "尽量", "适当", "合理", "基本", "等等", "之类", "若干"}
var DanglingWords = []string{"正常", "正确", "符合预期", "无报错", "无误", "没问题", "良好", "健壮", "优雅", "稳定"}
var SideEffectWords = []string{"deploy", "push", "scp", "ssh", "rm", "rmdir", "del", "remove-item", "install", "部署", "发布", "上线", "git commit", "reboot", "shutdown", "mkfs", "format", "truncate", "drop table", "uninstall", "reinstall", "redeploy", "git clean", "git reset", "sed -i", "unlink", "publish"}
var Placeholders = []string{"<做成后能看到什么>", "<命令>", "<输出里的子串>", "<一句话需求>", "<任务文件>"}

// HitWord 返回 s 里命中的第一个词（词表顺序），没命中返回空串。匹配前把
// 连续空白压成单个空格；含 ASCII 字母的关键词按词边界匹配（前一个字符非
// ASCII 字母/数字或 -、=、.，后一个字符非 ASCII 字母/数字，英文不分大小写），
// 纯中文关键词和带尖括号的占位符仍按普通子串匹配。调用方拿到的是词表里的
// 原始写法，便于直接展示。
func HitWord(s string, words []string) string {
	norm := collapseWhitespace(s)
	low := asciiLower(norm)
	for _, w := range words {
		if w == "" {
			continue
		}
		if keywordHasASCIILetter(w) {
			if containsWord(low, asciiLower(w)) {
				return w
			}
			continue
		}
		if strings.Contains(norm, w) {
			return w
		}
	}
	return ""
}

// collapseWhitespace 把连续的空格/Tab/换行/回车压成单个空格。
func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inWS := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			if !inWS {
				b.WriteByte(' ')
				inWS = true
			}
		default:
			inWS = false
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// asciiLower 仅折叠 ASCII 大写字母，保持字节长度与 UTF-8 偏移不变。
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func keywordHasASCIILetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// containsWord 判断 low 中是否存在 needle 且前一个字符不是 ASCII 字母/数字
// 或 -、=、.，后一个字符不是 ASCII 字母/数字；调用方保证二者已按 ASCII 小写化。
func containsWord(low, needle string) bool {
	if needle == "" {
		return false
	}
	for off := 0; off <= len(low)-len(needle); {
		i := strings.Index(low[off:], needle)
		if i < 0 {
			return false
		}
		pos := off + i
		end := pos + len(needle)
		if (pos == 0 || (!isASCIIAlnum(low[pos-1]) && low[pos-1] != '-' && low[pos-1] != '=' && low[pos-1] != '.')) &&
			(end == len(low) || !isASCIIAlnum(low[end])) {
			return true
		}
		off = pos + 1
	}
	return false
}

var (
	reqLineRe    = regexp.MustCompile(`^-\s+\[[ xX]\]\s+(R\d+)\s+(.+)$`)
	itemLineRe   = regexp.MustCompile(`^-\s+(A\d+)\s+(直译|存疑|补充)\s+((?:R\d+(?:\s*,\s*R\d+)*)|-)\s*[：:]\s*(.*)$`)
	verifyLineRe = regexp.MustCompile(`^\s+验[：:]\s*\[(auto|manual)\]\s*(.*)$`)
	sourceFullRe = regexp.MustCompile(`（来源[:：]\s*(.*)）$`)
	sourceHalfRe = regexp.MustCompile(`\(来源[:：]\s*(.*)\)$`)
	rcExpectRe   = regexp.MustCompile(`^rc=([0-9]+)$`)
	subExpectRe  = regexp.MustCompile(`^(contains|lacks)\s+"(.*)"$`)
)

type section int

const (
	secNone section = iota
	secReq
	secFunc
	secRegress
)

// Parse 读文件并解析；文件不存在/读失败返回 error。
func Parse(path string) (*Doc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取任务文件 %s: %w", path, err)
	}
	return ParseString(string(b)), nil
}

// ParseString 解析文本（CRLF 与开头 UTF-8 BOM 容错）。
func ParseString(content string) *Doc {
	content = strings.TrimPrefix(content, "\ufeff")
	d := &Doc{}
	lines := strings.Split(content, "\n")
	cur := secNone
	curLevel := 0
	inFence := false
	pending := -1 // 待配验行的 Item 下标；-1=无
	seenReqID := make(map[string]bool)
	seenItemID := make(map[string]bool)

	closePending := func() {
		if pending < 0 {
			return
		}
		it := &d.Items[pending]
		it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：%s 缺验行（次行缩进写 `验：[auto] …` 或 `验：[manual] …`）", it.Line, it.ID))
		pending = -1
	}

	for i, raw := range lines {
		lineNo := i + 1
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}

		// 条目首行后向下找第一条非空行配对验行：空行跳过；不是验行就判缺验行，
		// 并把这一行交回正常流程（它可能是下一条首行或标题，不能吞）。
		if pending >= 0 {
			if trimmed == "" {
				continue
			}
			if m := verifyLineRe.FindStringSubmatch(line); m != nil {
				parseVerify(d, pending, m[1], m[2], lineNo)
				pending = -1
				continue
			}
			closePending()
		}

		if strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			if level == 1 {
				continue // 文档标题不参与节识别
			}
			if level == 2 || level == 3 {
				kind := classifySection(trimmed)
				if kind != secNone {
					// 含节名的 2/3 级标题一律切换（如 ## 验收标准 下的 ### 功能验收），
					// 不受当前节级别限制；否则标准写法会被浅层无节名标题卡成 none。
					switch kind {
					case secReq:
						d.HasReqSection = true
					case secFunc:
						d.HasFuncSection = true
					case secRegress:
						d.HasRegression = true
					}
					cur = kind
					curLevel = level
				} else if curLevel == 0 || level <= curLevel {
					// 不含节名的标题：同级或更浅才切到 none，更深标题继承当前节。
					cur = secNone
					curLevel = level
				}
			}
			continue
		}

		switch cur {
		case secReq:
			if cand := strings.TrimLeft(line, " \t"); strings.HasPrefix(cand, "- ") {
				m := reqLineRe.FindStringSubmatch(strings.TrimSpace(cand))
				if m == nil {
					d.Problems = append(d.Problems, fmt.Sprintf("第 %d 行：需求点格式不合法，应为 `- [ ] R1 <一句话>`", lineNo))
					continue
				}
				text, source := splitSource(m[2])
				if seenReqID[m[1]] {
					d.Problems = append(d.Problems, fmt.Sprintf("%s 重复出现（第 %d 行）", m[1], lineNo))
				}
				seenReqID[m[1]] = true
				d.Reqs = append(d.Reqs, Requirement{
					ID:     m[1],
					Text:   text,
					Source: source,
					Line:   lineNo,
				})
			}
		case secFunc:
			if strings.HasPrefix(line, "- ") {
				m := itemLineRe.FindStringSubmatch(line)
				if m == nil {
					d.Problems = append(d.Problems, fmt.Sprintf("第 %d 行：条目格式不合法，应为 `- A1 直译 R1：<能看到什么>`", lineNo))
					continue
				}
				it := Item{
					ID:     m[1],
					Bucket: Bucket(m[2]),
					Refs:   parseRefs(m[3]),
					Desc:   strings.TrimSpace(m[4]),
					Line:   lineNo,
				}
				if it.Desc == "" {
					it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：%s 没写做成后能看到什么", lineNo, it.ID))
				}
				if seenItemID[it.ID] {
					d.Problems = append(d.Problems, fmt.Sprintf("%s 重复出现（第 %d 行）", it.ID, lineNo))
				}
				seenItemID[it.ID] = true
				d.Items = append(d.Items, it)
				pending = len(d.Items) - 1
				continue
			}
			if verifyLineRe.MatchString(line) {
				d.Problems = append(d.Problems, fmt.Sprintf("第 %d 行：验行前没有条目首行", lineNo))
			}
		}
	}
	closePending()
	return d
}

// ReqSet 返回需求点编号集合。
func (d *Doc) ReqSet() map[string]bool {
	set := make(map[string]bool)
	if d == nil {
		return set
	}
	for _, r := range d.Reqs {
		set[r.ID] = true
	}
	return set
}

// classifySection 按标题里最靠前的节名定类型（同时含多个节名时最靠前者胜）。
func classifySection(title string) section {
	kind := secNone
	pos := -1
	consider := func(name string, k section) {
		p := strings.Index(title, name)
		if p >= 0 && (pos < 0 || p < pos) {
			pos = p
			kind = k
		}
	}
	consider("需求点", secReq)
	consider("功能验收", secFunc)
	consider("回归保障", secRegress)
	return kind
}

func splitSource(body string) (text, source string) {
	for _, re := range []*regexp.Regexp{sourceFullRe, sourceHalfRe} {
		if loc := re.FindStringSubmatchIndex(body); loc != nil {
			return strings.TrimSpace(body[:loc[0]]), strings.TrimSpace(body[loc[2]:loc[3]])
		}
	}
	return strings.TrimSpace(body), ""
}

func parseRefs(s string) []string {
	if s == "-" {
		return nil
	}
	var refs []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(s, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		refs = append(refs, id)
	}
	return refs
}

func parseVerify(d *Doc, idx int, mode, content string, lineNo int) {
	it := &d.Items[idx]
	it.Mode = mode
	switch mode {
	case "auto":
		parseAutoExpects(it, content, lineNo)
	case "manual":
		it.Manual = strings.TrimSpace(content)
		if it.Manual == "" {
			it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：manual 验行说明为空", lineNo))
		}
	}
}

func parseAutoExpects(it *Item, content string, lineNo int) {
	s := strings.TrimSpace(content)
	if !strings.HasPrefix(s, "`") {
		it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：auto 验行内容必须以反引号开头", lineNo))
		return
	}
	body := s[1:]
	end := strings.IndexByte(body, '`')
	if end < 0 {
		it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：auto 验行命令缺少结束反引号", lineNo))
		return
	}
	it.Cmd = strings.TrimSpace(body[:end])
	if it.Cmd == "" {
		it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：auto 验行命令为空", lineNo))
	}
	rest := strings.TrimSpace(body[end+1:])
	if rest == "" {
		it.Expects = []Expect{{Kind: "rc", RC: 0}}
		return
	}
	switch {
	case strings.HasPrefix(rest, "→"):
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "→"))
	case strings.HasPrefix(rest, "->"):
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "->"))
	default:
		it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：auto 验行命令后应为 `→` 或 `->`", lineNo))
		return
	}
	if rest == "" {
		it.Expects = []Expect{{Kind: "rc", RC: 0}}
		return
	}
	hasRC := false
	clauses, dangling := splitClauses(rest)
	if dangling {
		// 开头/结尾悬空的分隔符意味着少写了一个条件，不能当成通过。
		it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：期望写法不认识：分隔符（「且」「;」「；」「and」）的开头或结尾缺一个条件（如 `rc=0 且`）", lineNo))
	}
	for _, clause := range clauses {
		clause = strings.TrimSpace(clause)
		if clause == "" {
			continue
		}
		e, ok := parseClause(clause)
		if !ok {
			it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：期望写法不认识：%s", lineNo, clause))
			continue
		}
		if (e.Kind == "contains" || e.Kind == "lacks") && e.Sub == "" {
			it.Problems = append(it.Problems, fmt.Sprintf("第 %d 行：期望写法不认识：%s（子串不能为空）", lineNo, clause))
			continue
		}
		if e.Kind == "rc" {
			hasRC = true
		}
		it.Expects = append(it.Expects, e)
	}
	if !hasRC {
		it.Expects = append([]Expect{{Kind: "rc", RC: 0}}, it.Expects...)
	}
}

func parseClause(c string) (Expect, bool) {
	if c == "empty" {
		return Expect{Kind: "empty"}, true
	}
	if m := rcExpectRe.FindStringSubmatch(c); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return Expect{}, false
		}
		return Expect{Kind: "rc", RC: n}, true
	}
	if m := subExpectRe.FindStringSubmatch(c); m != nil {
		return Expect{Kind: m[1], Sub: m[2]}, true
	}
	return Expect{}, false
}

// splitClauses 按「且」「;」「；」切分期望子句（两侧空白可有可无），「and」
// 作为独立单词且两侧至少一侧是空白时切分；引号内不切。中间的空段直接丢弃；
// 开头或结尾是空段（悬空的分隔符，如 `rc=0 且`）时 dangling=true，由调用方报错。
// 子句间只隔空白且下一段以合法期望写法开头时也切开（如 `rc=0 contains "x"`）。
func splitClauses(s string) (out []string, dangling bool) {
	rs := []rune(s)
	var segs []string
	start := 0
	inQuote := false
	emit := func(end int) {
		segs = append(segs, strings.TrimSpace(string(rs[start:end])))
	}
	for i := 0; i < len(rs); i++ {
		if rs[i] == '"' {
			inQuote = !inQuote
			continue
		}
		if inQuote {
			continue
		}
		switch {
		case rs[i] == '；' || rs[i] == ';':
			emit(i)
			start = i + 1
		case rs[i] == '且':
			emit(i)
			start = i + 1
		case matchAndWord(rs, i):
			emit(i)
			start = i + 3
			i += 2
		case rs[i] == ' ' || rs[i] == '\t':
			j := i + 1
			for j < len(rs) && (rs[j] == ' ' || rs[j] == '\t') {
				j++
			}
			if startsExpectClause(string(rs[j:])) {
				emit(i)
				start = j
				i = j - 1
			}
		}
	}
	emit(len(rs))
	for i, seg := range segs {
		if seg == "" {
			if i == 0 || i == len(segs)-1 {
				dangling = true
			}
			continue
		}
		out = append(out, seg)
	}
	return out, dangling
}

// matchAndWord 判断 rs[i:] 是否为独立单词 and：两侧非 ASCII 字母数字且至少
// 一侧是空白。
func matchAndWord(rs []rune, i int) bool {
	if i+3 > len(rs) || rs[i] != 'a' || rs[i+1] != 'n' || rs[i+2] != 'd' {
		return false
	}
	if i > 0 && isASCIIAlnumRune(rs[i-1]) {
		return false
	}
	j := i + 3
	if j < len(rs) && isASCIIAlnumRune(rs[j]) {
		return false
	}
	leftSpace := i > 0 && (rs[i-1] == ' ' || rs[i-1] == '\t')
	rightSpace := j < len(rs) && (rs[j] == ' ' || rs[j] == '\t')
	return leftSpace || rightSpace
}

func isASCIIAlnumRune(r rune) bool {
	return r < 128 && isASCIIAlnum(byte(r))
}

// startsExpectClause 判断剩余片段是否以已知期望写法开头，供空白相邻子句切分用。
func startsExpectClause(s string) bool {
	if strings.HasPrefix(s, "rc=") {
		return true
	}
	if s == "empty" || strings.HasPrefix(s, "empty ") || strings.HasPrefix(s, "empty\t") {
		return true
	}
	for _, kw := range []string{"contains", "lacks"} {
		if strings.HasPrefix(s, kw+" ") || strings.HasPrefix(s, kw+"\t") {
			return true
		}
	}
	return false
}
