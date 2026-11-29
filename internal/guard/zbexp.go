package guard

// zb exp 载荷判定面（2026-11-28 P1-2）。
//
// 背景：`zb exp run --cmd "<shell 字符串>"` 的载荷由 exp 自己经 cmd/sh 执行，
// 围栏此前把 --cmd 当普通 argv 值分析——`rm -rf /e/outside-target` 这样写在
// 引号里的真实命令面完全不可见，走 exp 通道 allow；直连 Bash 判定面则 deny。
// 这里把两种调用形态（MCP run_exec 的 argv 合成与 Bash 命令行本身）里的
// zb exp 调用识别出来：
//   - run --cmd 载荷 → 按语言内联载荷（lang=shell）同类判定：写/删标记 ∧
//     项目外绝对路径 → deny（R-inline-write，与 python -c 等同一出口）；
//   - export --out → 按 Write 目标面判定（项目外 ask/闲时 deny）。
// 纯函数：零 IO，与 inline.go 其余判定同层。

import "strings"

// zbExeKind 报告命令行首个 token 是否为 zb 本体（zb / zb.exe，含路径前缀）。
func zbExeKind(exe string) bool {
	b := strings.TrimSuffix(baseName(exe), ".exe")
	return b == "zb"
}

// zbExpArgs 识别 `zb exp <sub> ...` 形态：args 首个 token 须为 exp。
func zbExpArgs(args []string) (sub string, rest []string, ok bool) {
	if len(args) == 0 || !strings.EqualFold(strings.TrimSpace(args[0]), "exp") {
		return "", nil, false
	}
	rest = args[1:]
	if len(rest) == 0 {
		return "", nil, true
	}
	return rest[0], rest[1:], true
}

// zbFlagValue 取 --name 的值（支持 `--name value` 与 `--name=value`）。
func zbFlagValue(args []string, name string) (string, bool) {
	for i, a := range args {
		if strings.EqualFold(a, name) {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
		if len(a) > len(name) && strings.EqualFold(a[:len(name)], name) && a[len(name)] == '=' {
			return a[len(name)+1:], true
		}
	}
	return "", false
}

// AnalyzeZbExp 对一次 zb exp 调用做补充判定（exe=首 token，args=其后 tokens）。
// handled=false 表示不是 zb exp 调用；handled=true 且 Decision=Allow 表示该
// 通道无风险面（调用方仍应继续走通用 argv/规则判定，不短路放行）。
func AnalyzeZbExp(exe string, args []string, cwd, projectRoot, session string,
	tempDirs, protectDirs []string, rf RulesFile, offPeak bool) (Verdict, bool) {
	if !zbExeKind(exe) {
		return Verdict{}, false
	}
	sub, rest, ok := zbExpArgs(args)
	if !ok {
		return Verdict{}, false
	}
	switch strings.ToLower(strings.TrimSpace(sub)) {
	case "run":
		if payload, found := zbFlagValue(rest, "--cmd"); found {
			if v := analyzeOpaque("shell", payload, cwd, projectRoot, session,
				tempDirs, protectDirs, rf); v.Decision != DecisionAllow {
				return v, true
			}
		}
		return Verdict{}, true
	case "export":
		if out, found := zbFlagValue(rest, "--out"); found && strings.TrimSpace(out) != "" {
			return analyzeFilePath(out, RuleToolWrite, "", "", cwd, projectRoot, session,
				tempDirs, protectDirs, rf, offPeak), true
		}
		return Verdict{}, true
	}
	return Verdict{}, true
}
