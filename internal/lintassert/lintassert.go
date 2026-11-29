// Package lintassert 恒真断言 lint（2026-11-03 批次 4 测试门禁，手动
// 运行不进 hook）。
//
// 目标：抓测试代码生成器（gotests 族）产出后忘改的两类占位断言——
//  1. 恒等比较：BinaryExpr op==EQL/NEQ 且左右操作数文本相同（x==x/x!=x）；
//  2. 恒假/恒真条件：if/for 的条件直接是 Ident true/false（if false/for true）。
//
// v1 刻意收窄：纯文本同判，不做数据流分析——宁可多报让人工过一眼，
// 漏报比误报代价高。time.Now() 这类含副作用调用两侧文本相同会误报，
// 属已知取舍（报告型命令，exit 1 由人判读不硬拦流程）。
package lintassert

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 模式标签：输出第二列，测试断言按常量比对。
const (
	PatIdentCmp  = "恒等比较"
	PatFalseCond = "恒假条件"
	PatTrueCond  = "恒真条件"
)

// Finding 单条命中。Line/Col 为 1-based（与 go vet 口径一致）。
type Finding struct {
	File    string
	Line    int
	Col     int
	Pattern string
	Msg     string
}

// Analyze 解析单份 _test.go 源码并返回全部恒真命中。纯函数（源码进、
// 命中出，零 IO），测试直接喂字面源码。解析失败原样返回 error，由调用
// 方决定 warn-and-continue。
func Analyze(filename string, src []byte) ([]Finding, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var out []Finding
	// nodeText 按位置区间取回原始源码文本（含括号原样）：比 ast.Print
	// 稳——Print 对选择器/索引的格式化与原文有出入，文本比对必须保真。
	nodeText := func(n ast.Node) string {
		s, e := fset.Position(n.Pos()).Offset, fset.Position(n.End()).Offset
		if s < 0 || e < s || e > len(src) {
			return ""
		}
		return string(src[s:e])
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.BinaryExpr:
			if v.Op != token.EQL && v.Op != token.NEQ {
				return true
			}
			txRaw, tyRaw := nodeText(v.X), nodeText(v.Y)
			tx, ty := strings.TrimSpace(txRaw), strings.TrimSpace(tyRaw)
			approx := false
			if tx == "" || tx != ty {
				// 退化近似：剥括号再比（(x) == x 同族恒真），命中标注近似。
				a, b := stripParens(tx), stripParens(ty)
				if a == "" || a != b {
					return true
				}
				tx, ty, approx = a, b, true
			}
			op := "=="
			if v.Op == token.NEQ {
				op = "!="
			}
			msg := fmt.Sprintf("左右操作数文本相同（%s %s %s），疑似生成模板未改", tx, op, ty)
			if approx {
				msg += "；仅括号差异属近似判定"
			}
			if literalLike(v.X) && literalLike(v.Y) {
				msg += "；双侧均为字面量，恒真无疑义"
			}
			out = append(out, newFinding(fset, filename, v, PatIdentCmp, msg))
			return true
		case *ast.IfStmt:
			checkCond(fset, filename, v.Cond, "if", &out)
			return true
		case *ast.ForStmt:
			checkCond(fset, filename, v.Cond, "for", &out)
			return true
		}
		return true
	})
	return out, nil
}

// checkCond 报 if/for 条件恒 false/true；b == false、!ok 等真实条件不属
// 恒真族（反例契约），仅条件整体退化为 Ident 字面量才报。
func checkCond(fset *token.FileSet, filename string, cond ast.Expr, kind string, out *[]Finding) {
	id, ok := ast.Unparen(cond).(*ast.Ident)
	if !ok {
		return
	}
	switch id.Name {
	case "false":
		*out = append(*out, newFinding(fset, filename, cond, PatFalseCond,
			kind+" 条件恒为 false，分支体永不执行（疑似生成后未改）"))
	case "true":
		*out = append(*out, newFinding(fset, filename, cond, PatTrueCond,
			kind+" 条件恒为 true（可去条件或改 for {}）"))
	}
}

// literalLike 判定操作数是否为无歧义字面量（BasicLit 或 true/false/nil
// 关键字 Ident）——双侧均为字面量时恒真无疑义，说明里单列。
func literalLike(n ast.Expr) bool {
	switch v := ast.Unparen(n).(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		return v.Name == "true" || v.Name == "false" || v.Name == "nil"
	}
	return false
}

func stripParens(s string) string {
	return strings.TrimSpace(strings.NewReplacer("(", "", ")", "").Replace(s))
}

func newFinding(fset *token.FileSet, filename string, n ast.Node, pattern, msg string) Finding {
	p := fset.Position(n.Pos())
	return Finding{File: filename, Line: p.Line, Col: p.Column, Pattern: pattern, Msg: msg}
}

// CollectPaths 枚举待扫文件：入参为目录（递归找 _test.go）或 _test.go
// 文件。目录内跳过 vendor/testdata/点前缀/下划线前缀目录（与 go 工具
// ./... 语义对齐），显式给到的根目录本身不受跳过规则影响。问题（路径
// 不存在/非 _test.go 文件）以可读文案返回，CLI 层决定 exit 2。
func CollectPaths(roots []string) (files []string, problems []string) {
	for _, root := range roots {
		fi, err := os.Stat(root)
		if err != nil {
			problems = append(problems, fmt.Sprintf("路径不存在: %s", root))
			continue
		}
		if !fi.IsDir() {
			if !strings.HasSuffix(fi.Name(), "_test.go") {
				problems = append(problems, fmt.Sprintf("仅接受目录或 _test.go 文件: %s", root))
				continue
			}
			files = append(files, root)
			continue
		}
		err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if p != root && skipDirName(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(d.Name(), "_test.go") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			problems = append(problems, fmt.Sprintf("遍历 %s 失败: %v", root, err))
		}
	}
	sort.Strings(files)
	return files, problems
}

func skipDirName(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return true
	}
	switch name {
	case "vendor", "testdata", "node_modules":
		return true
	}
	return false
}
