// diffcheck.go：diff-check（R-diff，2026-11-03 全流程节点强化批次 3）——
// git commit 前的 staged 面与计划「预期改动文件」清单比对。git 子进程、
// 计划文件读取与 mtime 挑选全在 cmd 壳侧（guardRun 分流；guard 零 IO 不
// 变量），本文件只收命令串/清单/内容做纯断言。
//
// fail-open 边界（领域致命项 3）：非 git commit 命令、无计划文件、计划无
// 清单、git 缺失/超时/无 staged → 全由壳侧放行不进本包；「明确超集」类才
// 是 fail-closed（缺项必拦）。文件 basename 在 commit message 中被说明 →
// 豁免该文件（deny 文案承诺的「commit message 补充说明」出口必须可走通）。

package guard

import (
	"path/filepath"
	"strings"
)

// gitGlobalValFlags git 全局旗中带独立值的（-c k=v / -C path）——子命令
// 判定时连值跳过，防 `git -C dir commit` 的值被误当子命令。
var gitGlobalValFlags = map[string]bool{"-c": true, "-C": true}

// IsGitCommitCmd 报告命令串是否 git commit 子命令调用。tokenize 引号感知
// （echo "git commit" 字面量不误判）；git 后允许插全局旗，第一个非旗 token
// 即子命令——`git log --grep commit`（--grep 的值）不命中，`git commit`
// 本体命中。多段命令（&&/;）tokenize 后逐 token 扫描，任一 git 调用即命中。
// 裸字面量豁免（2026-11-03 P2）：token 紧邻前驱是 echo（同段，&&/;/| 分段）
// 时该 git 是 echo 的打印参数不是真调用，跳过——`echo git commit -m x`
// 放行，后续段不受影响（`echo git commit && git commit -m y` 第二段照拦）。
// `echo $(git commit)` 类命令替换形态：tokenize 硬契约（引号跨度内 $()/
// 反引号不拆词，guard.go:707-712）下 `$(git` 非裸 "git" token，本函数放行
// ——该形态属 tokenize 既有缺口（改动前同放行），命令替换真执行面由 guard
// 主流程 $() region 剥离（2026-10-13 任务）覆盖。
func IsGitCommitCmd(command string) bool {
	toks := tokenize(command)
	prev := ""
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if segBreakToken(t) {
			prev = "" // 段边界：echo 豁免不跨段
			continue
		}
		if t == "git" && prev != "echo" {
			j := i + 1
			for j < len(toks) {
				tk := toks[j]
				lt := strings.ToLower(tk)
				if gitGlobalValFlags[lt] && j+1 < len(toks) {
					j += 2 // 带值全局旗：旗与值一并跳过
					continue
				}
				if strings.HasPrefix(tk, "-") {
					j++ // 无值全局旗（--no-pager 等值形态）
					continue
				}
				break
			}
			if j < len(toks) && toks[j] == "commit" {
				return true
			}
		}
		prev = t
	}
	return false
}

// segBreakToken 报告 token 是否含命令段分隔（&&/||/;/|，tokenize 不拆元
// 字符故按子串判——`a&&` 粘连形态同样算段边界）。引号内容剥引号后并入
// token（`echo "a|b"` 的字面 | 也会判段界），后果仅是 echo 豁免提前失效
// （偏拦截方向，不产生漏拦）。
func segBreakToken(t string) bool {
	return strings.Contains(t, "&&") || strings.Contains(t, "||") ||
		strings.Contains(t, ";") || strings.Contains(t, "|")
}

// GitAddSpec 命令串中一次 git add 调用的可模拟参数面。壳侧据此预演
// 「add 执行之后」的工作区面：hook 在命令执行前运行，`git add a && git
// commit` 复合命令下直接读索引会拿到**上一次的旧快照**（2026-11-19 Mac
// 0-def 误拦实证：拒绝列表全是旧文件，模型据此无法修复，流程卡死）。
type GitAddSpec struct {
	Paths  []string // 显式路径参数（tokenize 已剥引号）
	All    bool     // -A/--all：全仓库含未跟踪
	Update bool     // -u/--update：仅已跟踪改动
}

// ExtractGitAddSpecs 解析命令串中所有 git add 调用的参数面。ok=false 表示
// 出现无法静态模拟的形态（-p/--patch/-i/-e 交互式暂存）——壳侧据此放行：
// 旧索引快照此时必然不完整，继续比对只会误拦；多放行少误拦（同 diff-check
// fail-open 边界）。`git -C dir add` 的 -C 值走 gitGlobalValFlags 跳过。
func ExtractGitAddSpecs(command string) (specs []GitAddSpec, ok bool) {
	toks := tokenize(command)
	for i := 0; i < len(toks); i++ {
		if segBreakToken(toks[i]) || toks[i] != "git" {
			continue
		}
		j := i + 1
		for j < len(toks) {
			lt := strings.ToLower(toks[j])
			if gitGlobalValFlags[lt] && j+1 < len(toks) {
				j += 2 // 带值全局旗：旗与值一并跳过（-c k=v / -C path）
				continue
			}
			if strings.HasPrefix(toks[j], "-") {
				j++
				continue
			}
			break
		}
		if j >= len(toks) || toks[j] != "add" {
			continue
		}
		spec := GitAddSpec{}
		for k := j + 1; k < len(toks); k++ {
			t := toks[k]
			if segBreakToken(t) {
				break // 段边界：本段 add 参数到 &&/;/| 为止
			}
			switch t {
			case "-p", "--patch", "-i", "--interactive", "-e", "--edit":
				return nil, false // 交互式暂存：无法预演
			case "-A", "--all":
				spec.All = true // 大小写敏感：-A 才是 --all 短形态
			case "-u", "--update":
				spec.Update = true
			default:
				if strings.HasPrefix(t, "-") {
					continue // 其余旗（-f/-n/-v/--ignore-errors）不影响路径面
				}
				spec.Paths = append(spec.Paths, t)
			}
		}
		specs = append(specs, spec)
		i = j
	}
	return specs, true
}

// ExtractGitCommitAll 报告命令串中 git commit 是否带 -a/--all（提交前把
// 已跟踪改动并入索引）。`-am msg` 粘连短旗串含 a 且不含 m 才判 true——
// `-ma` 形态是 -m 带值 a（消息），不得误判。
func ExtractGitCommitAll(command string) bool {
	toks := tokenize(command)
	for i := 0; i < len(toks); i++ {
		if segBreakToken(toks[i]) || toks[i] != "git" {
			continue
		}
		j := i + 1
		for j < len(toks) {
			lt := strings.ToLower(toks[j])
			if gitGlobalValFlags[lt] && j+1 < len(toks) {
				j += 2
				continue
			}
			if strings.HasPrefix(toks[j], "-") {
				j++
				continue
			}
			break
		}
		if j >= len(toks) || toks[j] != "commit" {
			continue
		}
		for k := j + 1; k < len(toks); k++ {
			t := toks[k]
			if segBreakToken(t) {
				break
			}
			if t == "--all" || t == "-a" {
				return true
			}
			if len(t) > 2 && t[0] == '-' && t[1] != '-' {
				// 短旗串（-am/-ma/-av）：m 之后的字符是 -m 的值，只有 m 之前
				// 出现 a 才是 --all 短形态（-ma = 消息 "a"，不得误判）。
				flags := t[1:]
				if k := strings.IndexByte(flags, 'm'); k >= 0 {
					flags = flags[:k]
				}
				if strings.ContainsRune(flags, 'a') {
					return true
				}
			}
		}
	}
	return false
}

// ExtractCDDir 解析命令串中首个 cd 的目标目录（绝对路径形态）。found=true
// 且 ok=false 表示存在 cd 但目标不可静态解析（相对路径/~）——壳侧不做
// 预演、按 fail-open 放行。无 cd 时 found=false, ok=true。
func ExtractCDDir(command string) (dir string, found bool, ok bool) {
	toks := tokenize(command)
	for i := 0; i < len(toks); i++ {
		if toks[i] != "cd" || segBreakToken(toks[i]) {
			continue
		}
		if i+1 >= len(toks) || segBreakToken(toks[i+1]) {
			continue
		}
		target := toks[i+1]
		if strings.HasPrefix(target, "-") {
			return "", true, false // cd -P 等带旗形态：不预演
		}
		if !filepath.IsAbs(target) {
			return "", true, false // 相对/~ 形态：无项目根外参照系
		}
		return filepath.Clean(target), true, true
	}
	return "", false, true
}

// ExtractCommitMessage 从命令串提取 -m/--message 的值（多个拼接；--message=
// 等值形态同面覆盖；无则空串）。tokenize 剥引号，消息原文直接可比对。
func ExtractCommitMessage(command string) string {
	toks := tokenize(command)
	var msgs []string
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t == "-m" || t == "--message":
			if i+1 < len(toks) {
				msgs = append(msgs, toks[i+1])
				i++
			}
		case strings.HasPrefix(t, "--message="):
			msgs = append(msgs, strings.TrimPrefix(t, "--message="))
		}
	}
	return strings.Join(msgs, "\n")
}

// ParsePlanExpectedFiles 解析计划内容「预期改动文件」节的路径清单：剥
// 「- 」与「新建:」前缀（全半角冒号），取路径首 token（清单行「路径 说明
// 文字」形态只取路径）；返回空=无有效清单（壳侧放行不拦）。
func ParsePlanExpectedFiles(content string) []string {
	inFiles := false
	var out []string
	for _, ln := range strings.Split(content, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "```") {
			continue // 围栏行不切节（本节解析不容围栏扰动，与 CheckPlanFile 同向）
		}
		if strings.HasPrefix(t, "#") {
			inFiles = strings.Contains(t, "预期改动文件")
			continue
		}
		if !inFiles || !strings.HasPrefix(t, "- ") {
			continue
		}
		item := strings.TrimSpace(t[2:])
		item = strings.TrimPrefix(item, "新建:")
		item = strings.TrimPrefix(item, "新建：")
		item = strings.TrimSpace(strings.Trim(item, "`"))
		if item == "" {
			continue
		}
		if k := strings.IndexAny(item, " \t（(，,;；"); k >= 0 {
			item = item[:k] // 路径后可带说明（中文括号/逗号注释形态），取首 token
		}
		out = append(out, filepath.ToSlash(item))
	}
	return out
}

// DiffExtraFiles 返回 staged 中不在 allowed 清单的超集文件（小写+正斜杠
// 归一比对；互为后缀容错绝对/相对混写——多放行少误拦，fail-open 方向）。
// message 非空且含文件 basename → 该文件豁免。
// task/ 目录豁免（2026-11-18，Mac 0-def 四连误拦根治其一）：进度/计划类
// 提交（git add task/）结构性自锁——计划「预期改动文件」节不可能预列计划
// 文件自身，task/ 路径直接放行不进比对。staged 为仓库根相对路径（壳侧
// git -C <root> diff --cached --name-only），前缀与父路径两形态都认；
// 业务目录恰名 task/ 的误豁面接受（fail-open 同向）。
func DiffExtraFiles(staged, allowed []string, message string) []string {
	norm := func(p string) string {
		return strings.ToLower(filepath.ToSlash(strings.TrimSpace(p)))
	}
	set := map[string]bool{}
	for _, p := range allowed {
		if p = norm(p); p != "" {
			set[p] = true
		}
	}
	var extra []string
	for _, s := range staged {
		n := norm(s)
		if n == "" || set[n] {
			continue
		}
		matched := false
		for k := range set {
			if strings.HasSuffix(n, "/"+k) || strings.HasSuffix(k, "/"+n) {
				matched = true
				break
			}
		}
		if matched || isTaskPath(n) || messageExempts(n, message) {
			continue
		}
		extra = append(extra, filepath.ToSlash(s))
	}
	return extra
}

// isTaskPath 报告归一后仓库相对路径是否落在 task/ 目录（根前缀或父路径
// 段形态：projRoot 为仓库子目录时 git 输出带父路径前缀）。
func isTaskPath(n string) bool {
	return strings.HasPrefix(n, "task/") || strings.Contains(n, "/task/")
}

// messageExempts 报告 commit message 是否构成对单个 staged 文件的豁免。
// 三级匹配（2026-11-18 放宽，Mac 0-def 16:18 形态根治）：basename 全名 →
// 去扩展名 stem → 父目录名。stem/目录名须 ≥3 字符——message 含常用短词
// （to/ab/is）不得误豁免对应短名文件；空 message 恒不豁免（basename 全名
// 不设门槛：完整文件名命中即明确说明意图）。`$(cat)`/`-F` 形态提取到的
// 是字面量文本，仍不含真实文件名，维持拦截（教训 #249a 定案）。
func messageExempts(n, message string) bool {
	if message == "" {
		return false
	}
	// 大小写不敏感（Windows 路径名不区分大小写；实测 commit message 写
	// `README.md` 而归一后 basename 是 `readme.md`，大小写敏感 Contains
	// 两轮误拦——豁免出口必须可走通，与「多放行少误拦」fail-open 同向）。
	lm := strings.ToLower(message)
	if strings.Contains(lm, filepath.Base(n)) {
		return true
	}
	base := filepath.Base(n)
	if stem := strings.TrimSuffix(base, filepath.Ext(base)); len(stem) >= 3 && strings.Contains(lm, stem) {
		return true
	}
	if dir := filepath.Base(filepath.Dir(n)); len(dir) >= 3 && dir != "." && dir != "/" {
		if strings.Contains(lm, dir) {
			return true
		}
	}
	return false
}

// DiffDenyReason 渲染 diff-check deny 文案：超集文件全列 + 两个出口指引。
func DiffDenyReason(extra []string, planPath string) string {
	var b strings.Builder
	b.WriteString("提交被拒（diff-check）：staged 文件超出当前计划「预期改动文件」清单：\n")
	for _, f := range extra {
		b.WriteString("  - ")
		b.WriteString(f)
		b.WriteString("\n")
	}
	b.WriteString("两个出口任选其一后重试：\n")
	b.WriteString("  1. 更新计划文件「预期改动文件」节补上上述文件（")
	b.WriteString(planPath)
	b.WriteString("）；\n")
	b.WriteString("  2. 在 commit message 中说明上述文件的用途（含文件名）。")
	return truncateRunes(b.String(), reasonMaxRunes)
}
