// detect.go：项目类型标签探测（SessionStart 首会话自动打标）。
//
// 双通道（2026-09-13 补丁：语言互斥没有功能叠加通道会丢自己仓的教训——
// zb 开发仓探测为 golang 后 zcode 分片全排除）：
//   - 语言维度（文件特征，互斥取一）：go.mod→golang；CMakeLists.txt/
//     vcpkg.json/*.vcxproj→cpp；Cargo.toml→rust；requirements.txt+*.py→python；
//     package.json+(index.html|src/*.vue|*.tsx)→webui；
//   - 功能维度（叠加，可与语言标签并存多个）：README.md/AGENTS.md 前 4KB
//     内容命中关键词表（默认仅 zb；需要项目自有标签时在 contentKeywordTags
//     追加）。
//
// 平台标签由 runtime.GOOS 注入，不靠探测。性能红线：浅 walk 深度 ≤2、
// 文件数 ≤500 截断、文档只读头部 4KB（SessionStart 路径）；任何 IO 异常 →
// 空标签继续（fail-open，领域致命项 4：inject 严格单行 JSON 契约不破）。
package inject

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

// detectWalkLimit 是浅 walk 的文件数截断上限。
const detectWalkLimit = 500

// PlatformTag 返回运行平台标签（windows|macos|""）——平台教训对本机所有
// 项目相关，恒叠加进项目标签集，不参与探测。
func PlatformTag() string {
	switch runtime.GOOS {
	case "windows":
		return "windows"
	case "darwin":
		return "macos"
	default:
		return ""
	}
}

// shallowNames 收集 root 下深度 ≤2 的相对路径名集合（"go.mod"、"src/a.vue"），
// 文件数超上限截断；读取失败返回 ok=false（调用方 fail-open）。
func shallowNames(root string) (map[string]bool, bool) {
	out := make(map[string]bool)
	count := 0
	l1, err := os.ReadDir(root)
	if err != nil {
		return nil, false
	}
	add := func(name string) bool {
		if count >= detectWalkLimit {
			return false
		}
		out[name] = true
		count++
		return true
	}
	for _, e1 := range l1 {
		if !add(e1.Name()) {
			return out, true
		}
		if !e1.IsDir() {
			continue
		}
		l2, err := os.ReadDir(filepath.Join(root, e1.Name()))
		if err != nil {
			continue // 子目录不可读（权限等）：跳过不炸
		}
		for _, e2 := range l2 {
			if !add(e1.Name() + "/" + e2.Name()) {
				return out, true
			}
		}
	}
	return out, true
}

// contentKeywordTags 是文档内容关键词→功能标签映射（叠加维度，不参与语言
// 互斥）。数据源=README.md/AGENTS.md 头部；zb 命中面覆盖 zb.exe/独立词 zb/
// 「zb 工具」——开发仓的文档几乎必居其一。需要项目自有标签时在此追加。
var contentKeywordTags = []struct {
	re  *regexp.Regexp
	tag string
}{
	{regexp.MustCompile(`\bzb\b|zb\.exe|zb 工具`), "zb"},
}

// docHeadLimit 是文档内容探测的字节上限（SessionStart 性能红线）。
const docHeadLimit = 4 * 1024

// readDocsHead 读根目录 README.md/AGENTS.md（大小写变体容忍）各前 4KB，
// UTF-8 容错（非法字节替换为空格，regexp ASCII 锚不受扰）拼接返回；
// 任何 IO 异常跳过该文件（fail-open）。
func readDocsHead(dir string, names map[string]bool) string {
	var b strings.Builder
	for _, want := range []string{"readme.md", "agents.md"} {
		// 大小写变体（README.md/readme.md 并存）按字典序取最小：禁依赖
		// map 遍历序（Go 随机 → 同状态探测结果抖动，确定性不变量破坏）。
		var matches []string
		for n := range names {
			if strings.EqualFold(n, want) {
				matches = append(matches, n)
			}
		}
		if len(matches) == 0 {
			continue
		}
		slices.Sort(matches)
		data, err := os.ReadFile(filepath.Join(dir, matches[0]))
		if err != nil {
			continue
		}
		if len(data) > docHeadLimit {
			// 字节预算内最大完整 rune 前缀：切点回退到 rune 边界。切在
			// 多字节序列中间时 ToValidUTF8 会把残字节换空格 → 跨界中文
			// 关键词（如"示例"）整体丢失 → 标签抖动。回退上限 3 字节
			// （UTF-8 序列最长 4），退尽仍非法（连续续字节=损坏输入）则
			// 留给 ToValidUTF8 容错。
			cut := docHeadLimit
			for cut > docHeadLimit-utf8.UTFMax && !utf8.RuneStart(data[cut]) {
				cut--
			}
			data = data[:cut]
		}
		b.WriteString(strings.ToValidUTF8(string(data), " "))
		b.WriteByte('\n')
	}
	return b.String()
}

// DetectProjectTags 探测项目类型标签。IO 异常 → nil（fail-open）。
func DetectProjectTags(dir string) []string {
	names, ok := shallowNames(dir)
	if !ok {
		return nil
	}
	lower := make(map[string]bool, len(names))
	for n := range names {
		lower[strings.ToLower(n)] = true
	}
	has := func(n string) bool { return names[n] || lower[n] }
	hasAny := func(pred func(string) bool) bool {
		for n := range lower {
			if pred(n) {
				return true
			}
		}
		return false
	}

	// 通道一：语言维度按文件特征互斥取一（has 参数即 lower 键名——小写
	// 形态覆盖原样+大小写变体，无需双条件）。
	var lang string
	switch {
	case has("go.mod"):
		lang = "golang"
	case has("cmakelists.txt") || has("vcpkg.json") ||
		hasAny(func(n string) bool { return strings.HasSuffix(n, ".vcxproj") }):
		lang = "cpp"
	case has("cargo.toml"):
		lang = "rust"
	case has("requirements.txt") && hasAny(func(n string) bool { return strings.HasSuffix(n, ".py") }):
		lang = "python"
	case has("package.json") &&
		(has("index.html") || has("index.htm") ||
			hasAny(func(n string) bool {
				return (strings.HasPrefix(n, "src/") && strings.HasSuffix(n, ".vue")) ||
					strings.HasSuffix(n, ".tsx")
			})):
		lang = "webui"
	}

	// 通道二：功能维度叠加——文档内容关键词命中，固定序输出（确定性）。
	funcHits := make(map[string]bool)
	docText := readDocsHead(dir, names)
	for _, kw := range contentKeywordTags {
		if kw.re.MatchString(docText) {
			funcHits[kw.tag] = true
		}
	}

	var tags []string
	if lang != "" {
		tags = append(tags, lang)
	}
	for _, tag := range []string{"zb"} {
		if funcHits[tag] {
			tags = append(tags, tag)
		}
	}
	return tags
}

// LiveProjectTags 实时解析注入用项目标签集：DetectProjectTags(dir) ∪ 运行
// 平台标签（项目类型不落库——2026-09-13 定案：探测规则确定性=结果一致，
// 项目↔类型绑定要动态；每次会话现探，无库交互）。
//
// 全链 fail-open（领域致命项 4）：探测 IO 异常 → 空探测标签，平台标签恒在，
// 不阻断注入（inject stdout 严格单行 JSON 契约不破）。
func LiveProjectTags(dir string) []string {
	tags := append(DetectProjectTags(dir), PlatformTag())
	return dedupe(tags)
}
