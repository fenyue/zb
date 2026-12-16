package guard

// 写穿面（批次 D，2026-11-26）：堵三类「项目外写穿」绕过——`\\?\` 长路径
// 前缀（normalize 剥前缀，guard.go）、junction/符号链接重定向（本文件）、
// 内联载荷 MSYS POSIX 路径形态（inline.go 提取面扩展）。
//
// 分工契约（仿 R-diff 壳侧预演先例）：分析器（classifyPaths 及其上游）保持
// 纯函数零 IO 不变量——junction 真实目标解析全在壳层 guardRun：壳层调
// ResolveWriteThroughJunctions（本文件，纯文本面）提取候选，IO 只发生在
// resolve 回调（guardRun 注入 ResolveNearestExistingAncestor，本文件唯一的
// IO 函数，分析器判定路径禁调用）。解析结果经 RulesFile 非序列化字段
// （JunctionMap/ExtraRoots，rulesfile.go）带回判定：classifyPaths 前缀替换
// 重判，逃出项目根（含别名根）=写穿 deny 组（noteJunction），解析失败/无
// 映射=字面原判定（fail-open，禁把解析失败升格 deny）。

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	// MaxJunctionResolveStats 单次判定的 stat 级调用预算（guard 是每次工具
	// 调用都过的热路径；预算跨根/cwd/候选解析共享，耗尽即字面判定 fail-open）。
	MaxJunctionResolveStats = 8
	// maxJunctionUpLevels 最近存在祖先向上搜索层级上限（junction 建在候选
	// 路径任一祖先上；正常工程深度远小于此，纯防病态深目录空转）。
	maxJunctionUpLevels = 6
	// maxJunctionCandidates 单次判定解析的候选数上限（超限字面判定，预算
	// 红线的第二道闸）。
	maxJunctionCandidates = 4
)

// ResolveWriteThroughJunctions junction/symlink 写穿预解析（纯文本面零 IO）：
// 从 texts 提取绝对路径候选（与判定器同一提取面 absPathsIn），归一化后筛
// 「文本上落在项目根前缀内」者交 resolve 解析真实目标。返回：
//   - junc：归一化字面前缀 → 归一化真实前缀（classifyPaths 带分隔符边界
//     前缀替换后重判；键=最近存在祖先，候选本身及其后代均被替换覆盖）
//   - extraRoots：项目根本身经 junction/symlink 解析到别处时的真实根别名
//     （会话经联接路径打开项目的合法形态，物理=同一项目内容，并入 roots
//     基准防误伤）
//
// cwd 本身是逃出项目根的 junction 时映射 cwd→真实目标（相对路径写穿面）；
// 方向只取 deny 向——解析结果落回项目内的不映射（字面判定已放行，禁翻转
// deny→allow）。resolve 返回 false/解析失败/同位（无 junction）一律不入
// map（字面原判定）；resolve=nil 恒零值（调用方零改动）。
func ResolveWriteThroughJunctions(texts []string, cwd, projectRoot string,
	resolve func(abs string) (anc, ancReal string, ok bool)) (junc map[string]string, extraRoots []string) {
	if resolve == nil {
		return nil, nil
	}
	rootN := normBase(projectRoot)
	if rootN == "" {
		return nil, nil
	}
	junc = map[string]string{}
	// 根别名：anc 须等于根本身（存在性成立时 ResolveNearestExistingAncestor
	// 原样返回），否则是根本身不存在的兜底上探，结果不可作别名。
	if anc, real, ok := resolve(msysDriveRoot(strings.TrimSpace(projectRoot))); ok {
		if normBase(anc) == rootN {
			if rn := normBase(real); rn != "" && rn != rootN && !prefixMatch(rn, rootN) {
				extraRoots = append(extraRoots, rn)
			}
		}
	}
	// cwd 写穿映射：cwd 在根前缀内且解析逃出根（deny 向）才映射；cwd==root
	// 或根外（字面已判外）不花预算。
	if cwdN := normBase(cwd); cwdN != "" && cwdN != rootN && prefixMatch(cwdN, rootN) {
		if anc, real, ok := resolve(msysDriveRoot(strings.TrimSpace(cwd))); ok && normBase(anc) == cwdN {
			if rn := normBase(real); rn != "" && rn != cwdN && !prefixMatch(rn, rootN) && !prefixMatchAny(rn, extraRoots) {
				junc[cwdN] = rn
			}
		}
	}
	// 候选解析：只解析「文本上落在项目根前缀内」的绝对路径候选（根外目标
	// 既有规则已判外，junction 不改变其判定）；tried 上限防预算失守。
	tried := 0
	for _, text := range texts {
		for _, cand := range absPathsIn(text) {
			if !prefixMatch(normBase(cand), rootN) {
				continue
			}
			if tried >= maxJunctionCandidates {
				break
			}
			tried++
			anc, real, ok := resolve(msysDriveRoot(cand))
			if !ok {
				continue // 解析失败：不映射（fail-open 字面判定，禁升格 deny）
			}
			key, val := normBase(anc), normBase(real)
			if key == "" || val == "" || key == val {
				continue // 同位（无 junction）：不映射
			}
			junc[key] = val
		}
	}
	if len(junc) == 0 && len(extraRoots) == 0 {
		return nil, nil
	}
	return junc, extraRoots
}

// ResolveNearestExistingAncestor 壳层解析回调（本文件唯一的 IO 函数，分析器
// 判定路径禁调用——零 IO 不变量）。解析 abs 的最近存在祖先（向上
// ≤maxJunctionUpLevels 级）的 symlink/junction 真实目标，尚不存在的尾部段
// 拼回真实侧（Write 新建文件场景：真实侧目录也未建，仅作前缀归属判定）。
// budget=跨调用共享的 stat 级调用预算（耗尽 ok=false）；解析失败（IO 错误/
// 悬垂 junction）一律 ok=false 字面判定，禁升格 deny。
func ResolveNearestExistingAncestor(abs string, budget *int) (anc, ancReal string, ok bool) {
	if budget == nil || *budget <= 0 {
		return "", "", false
	}
	cur := filepath.Clean(abs)
	var dropped []string // 尚不存在被剥掉的尾部段（逆序还原）
	for level := 0; level <= maxJunctionUpLevels; level++ {
		if *budget <= 0 {
			return "", "", false
		}
		*budget--
		if _, err := os.Lstat(cur); err == nil {
			break // 最近存在祖先
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", false // 盘根仍不存在：放弃（fail-open）
		}
		dropped = append(dropped, filepath.Base(cur))
		cur = parent
	}
	if *budget <= 0 {
		return "", "", false
	}
	*budget--
	// 真实路径解析用 GetFinalPathNameByHandle（finalPathByHandle，按平台实
	// 现）：filepath.EvalSymlinks 在 Windows 对 junction 不解析（2026-11-26
	// 探针实证——返回字面自身），不能用于写穿判定。
	real, ok := finalPathByHandle(cur)
	if !ok {
		return "", "", false // 悬垂 junction/IO 错误：fail-open 字面判定
	}
	for i := len(dropped) - 1; i >= 0; i-- {
		real = filepath.Join(real, dropped[i])
	}
	return cur, real, true
}

// prefixMatchAny 带分隔符边界前缀命中任一根（roots=归一化形态）。
func prefixMatchAny(n string, roots []string) bool {
	for _, r := range roots {
		if prefixMatch(n, r) {
			return true
		}
	}
	return false
}

// stripWinLongPrefix 剥 Windows 长路径前缀（批次 D）：`\\?\C:\x` → `C:\x`
// （回落盘符分支既有判定）；`\\?\UNC\server\share` → `\\server\share`（还原
// UNC 形态，isUNCPath 判定后按项目外处理）。前缀里的分隔符 `\` 与 `/` 任意
// 混写都认（`//?/C:/x`、`\\?/C:\x`、`\/?\C:\x`）：只认同种分隔符时混合写法
// 剥不掉，`?` 被当通配符截断后只剩分隔符——`\\?/F:\…` 折进 cwd 成「项目内」
// 假象（写项目外被放行），`/\?\F:\…` 又被当成项目外（误拦）。几种写法指向
// 同一个文件，判定必须一致（2026-12-16 tester 第六轮复现）。
// 红线：相对路径与 POSIX 相对形态不含该前缀零扰动（只处理绝对形态）。
func stripWinLongPrefix(t string) string {
	if len(t) < 5 || !isWinSep(t[0]) || !isWinSep(t[1]) || t[2] != '?' || !isWinSep(t[3]) {
		return t
	}
	rest := t[4:]
	if len(rest) >= 4 && strings.EqualFold(rest[:3], "unc") && isWinSep(rest[3]) {
		return `\\` + rest[4:]
	}
	return rest
}

// isWinSep 报告 c 是否路径分隔符（`\` 或 `/`）。Windows 两种等价，判定面
// 凡数分隔符处一律用它，不写死某一种。
func isWinSep(c byte) bool { return c == '\\' || c == '/' }

// isUNCPath 报告 t 是否以两个分隔符起头（`\\server\share`、`//server/share`，
// 混写 `\/server\share` 同理；MSYS 双斜杠=UNC 起始）。UNC 按「明确项目外
// 绝对路径」处理（本项目全在本地盘，无合法 UNC 项目内场景）——归一化为
// POSIX 绝对形态（cleanLower 折叠双头斜杠为单斜杠），永不命中项目根/白名单
// 前缀。`\\?\` 前缀已由 stripWinLongPrefix 剥除（`\\.\` 设备命名空间同样按此
// 保守判外）。bash 裸词里 `\/x` 转义后就是 `//x`，混写与同种写法本就同义。
func isUNCPath(t string) bool {
	if len(t) < 3 {
		return false
	}
	return isWinSep(t[0]) && isWinSep(t[1])
}
