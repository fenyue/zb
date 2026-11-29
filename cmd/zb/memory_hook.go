// memory_hook.go：SessionStart hook 侧的记忆索引自动压缩（2026-11-28 记忆
// 治理 B3）。zb inject 在输出注入 JSON 之前调用一次：当前项目 MEMORY.md
// 超阈值才压，客户端随后注入的就是压缩后的内容（否则硬顶 25K 尾部静默
// 截断）。全程 fail-open：任何错误只落 stderr 一行短注，绝不改变注入输出
// 与退出码（hook 契约见 runInjectSafe）。
package main

import (
	"fmt"
	"os"
	"strings"

	"zb/internal/memory"
)

// compactMemoryIndexFailOpen 定位并压缩当前项目的记忆索引。pid 从
// projectDir 逐级向上匹配（子目录启动也能命中项目根）；匹配不到=该项目
// 没有记忆索引，静默跳过——绝不无差别压缩其他项目。
func compactMemoryIndexFailOpen(projectDir string) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return // 无家目录=无法定位客户端记忆目录，静默跳过
	}
	path := memory.FindProjectIndex(home, projectDir)
	if path == "" {
		return
	}
	if _, _, cerr := memory.CompactFileIfNeeded(path); cerr != nil {
		// hook stderr 平时不可见：单行短注供降级排查（与 degraded 行同风格）。
		fmt.Fprintf(os.Stderr, "zb inject memory compact: %s\n",
			strings.ReplaceAll(cerr.Error(), "\n", " "))
	}
}
