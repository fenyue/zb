// lint-assert 子命令——恒真断言 lint 的 CLI 壳（2026-11-03 批次 4，
// 手动跑不进 hook；纯逻辑在 internal/lintassert）。
//
// 用法：zb lint-assert <目录或 _test.go 文件...>（缺省扫当前目录）。
// 输出：每命中一行 `file:line:col 模式 说明`（路径 ToSlash 归一），末尾
// 汇总命中数。
// 退出码契约：0=无命中 / 1=有命中 / 2=使用错误（路径不存在、非
// _test.go 文件入参、未知 flag）——自带退出码语义，禁走 main 的
// err→exit 1 路径。
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"zb/internal/lintassert"
)

func cmdLintAssert(args []string) int {
	fs := flag.NewFlagSet("lint-assert", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	roots := fs.Args()
	if len(roots) == 0 {
		roots = []string{"."}
	}
	files, problems := lintassert.CollectPaths(roots)
	for _, p := range problems {
		fmt.Fprintf(os.Stderr, "lint-assert: %s\n", p)
	}
	if len(problems) > 0 {
		return 2
	}
	hits := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			// 单文件读失败/解析失败只告警不阻断整轮（lint 是报告不是硬拦）。
			fmt.Fprintf(os.Stderr, "lint-assert: 读 %s 失败: %v\n", f, err)
			continue
		}
		finds, err := lintassert.Analyze(filepath.ToSlash(f), src)
		if err != nil {
			fmt.Fprintf(os.Stderr, "lint-assert: 解析 %s 失败: %v\n", f, err)
			continue
		}
		for _, fd := range finds {
			fmt.Printf("%s:%d:%d %s %s\n", fd.File, fd.Line, fd.Col, fd.Pattern, fd.Msg)
			hits++
		}
	}
	if hits > 0 {
		fmt.Printf("共 %d 处恒真断言命中\n", hits)
		return 1
	}
	fmt.Println("无命中")
	return 0
}
