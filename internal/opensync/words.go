package opensync

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// WordRule 词表里的单条规则：Display 为输出用规则名（词原文或 re: 行），
// re 为预编译的大小写不敏感匹配器。
// 语义对齐 scripts/portable_pack.py::load_project_words：
//   - 每行 strip 后空行与 # 开头注释行跳过；
//   - `re:` 前缀 = 正则（忽略大小写，(?i) 前缀）；
//   - 其余每行 = 词（忽略大小写子串匹配，QuoteMeta 后加 (?i)）。
//
// 与 Python 的一处实现差异：Go regexp（RE2）不支持部分 Python 正则语法，
// 编译失败按 fail-closed 报错（退出码 1），不静默跳过。
type WordRule struct {
	Display string
	re      *regexp.Regexp
}

// FindAllIndex 返回 line 中该词表规则的全部命中字节区间。
func (r WordRule) FindAllIndex(line string) [][]int {
	return r.re.FindAllStringIndex(line, -1)
}

// LoadWords 加载并编译全部词表文件。paths 为空、任一文件不存在/读失败、
// 正则非法、或任一文件去掉空行与注释后为空，均返回错误（执行口径 fail-
// closed：没有词表就等于没检查）。
func LoadWords(paths []string) ([]WordRule, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("words_files 为空：没有词表就等于没检查")
	}
	var all []WordRule
	for _, p := range paths {
		rules, err := loadWordFile(p)
		if err != nil {
			return nil, err
		}
		all = append(all, rules...)
	}
	return all, nil
}

// loadWordFile 读单个词表文件并编译。行号从 1 起用于报错定位。
func loadWordFile(wordPath string) ([]WordRule, error) {
	data, err := os.ReadFile(wordPath)
	if err != nil {
		return nil, fmt.Errorf("读取词表 %s: %w", wordPath, err)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	var rules []WordRule
	for i, ln := range lines {
		s := strings.TrimSpace(ln)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if strings.HasPrefix(s, "re:") {
			pat := s[len("re:"):]
			if strings.TrimSpace(pat) == "" {
				return nil, fmt.Errorf("词表 %s 第 %d 行 re: 模式为空", wordPath, i+1)
			}
			re, err := regexp.Compile("(?i)" + pat)
			if err != nil {
				return nil, fmt.Errorf("词表 %s 第 %d 行正则非法 %q: %w", wordPath, i+1, s, err)
			}
			rules = append(rules, WordRule{Display: s, re: re})
			continue
		}
		re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(s))
		if err != nil {
			return nil, fmt.Errorf("词表 %s 第 %d 行词编译失败 %q: %w", wordPath, i+1, s, err)
		}
		rules = append(rules, WordRule{Display: s, re: re})
	}
	if len(rules) == 0 {
		return nil, fmt.Errorf("词表为空（无有效词，去掉空行与注释后为空）: %s", wordPath)
	}
	return rules, nil
}
