// matcher_audit.go：doctor「matcher 对账」检查项的数据层（2026-11-26 批次 E）。
// 只读 ZCode 会话库 tool_usage 表取历史 distinct 工具名（driver 与打开形态
// 同 internal/steer 先例：modernc.org/sqlite 纯 Go，mode=ro+busy_timeout）；
// 对账判定是纯函数（零 IO，单测直测）。db 打不开/查询失败一律归 SKIP 不
// FAIL（对账是增强非门槛，fail-open）。
package cliops

import (
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

// 负向预查 matcher 的壳层常量（install 写入值与校验逻辑共用单源）。
// 完整形态 `^(?!(?:NAMES)$)`：prefix=`^(?!(?:` 开负向预查+非捕获组；
// suffix=`)$)`=关名单组+`$` 锚+关预查组。历史坑：suffix 首版误定义为
// `)$`（漏关预查组的末位括号）→常量括号不平衡=非法正则，且重构断言与
// 常量同错不自知（单源断言的盲区）——TestGuardMatcherMatrix 用任务书
// 定案字面量作独立 oracle 兜底。
// ZCode 引擎对 matcher 用 JS RegExp 评估（lookahead 可用）；Go RE2 不支持
// 负向预查——guardMatcher 无法用 Go regexp.Compile 直接校验，自证改为：
// ①单源重构断言（常量==壳+名单重构值，逐字符锁定）②名单部分剥壳后过
// Go regexp 编译（名单片段非法即失败）。
const (
	guardMatcherShellPrefix = `^(?!(?:`
	guardMatcherShellSuffix = `)$)`
)

// verifyGuardMatcherShape 对任意 matcher 串做形态校验（install 写前自证与
// doctor 复核共用的纯函数）：整体形如 `^(?!(?:NAMES)$)`——壳模板前缀/后缀
// 锚定＋名单逐项过标识符白名单 `^[A-Za-z_][A-Za-z0-9_]*$`（纯标识符，防
// 正则元字符注入写入值）＋与 GuardMatcherExclusions 重构值逐字符相等
// （单源一致，防两处手抄漂移）。注意 matcher 的真实消费方是 ZCode 引擎
// （JS RegExp，负向预查合法）；Go RE2 不支持 `(?!`，故**禁**用 Go regexp
// 编译本值判合法性（会把合法 JS 方言判成非法）——合法性由形态模板保证。
func verifyGuardMatcherShape(m string) error {
	if !strings.HasPrefix(m, guardMatcherShellPrefix) || !strings.HasSuffix(m, guardMatcherShellSuffix) {
		return fmt.Errorf("形态不符（须形如 %sNAMES%s）: %q", guardMatcherShellPrefix, guardMatcherShellSuffix, m)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(m, guardMatcherShellPrefix), guardMatcherShellSuffix)
	idRe := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	for _, n := range strings.Split(body, "|") {
		if !idRe.MatchString(n) {
			return fmt.Errorf("名单项 %q 非纯标识符（防正则元字符注入）", n)
		}
	}
	rebuilt := guardMatcherShellPrefix + strings.Join(GuardMatcherExclusions, "|") + guardMatcherShellSuffix
	if rebuilt != m {
		return fmt.Errorf("与排除名单漂移:\n值=%s\n重构=%s", m, rebuilt)
	}
	return nil
}

// verifyGuardMatcher 写前自证 guardMatcher 常量（install 侧 panic、doctor
// 侧 FAIL 双闸）。
func verifyGuardMatcher() error {
	return verifyGuardMatcherShape(guardMatcher)
}

// matcherSkips 报告工具名会被 matcher 跳过（不孵化 guard 进程）与否：
// 从官方名单重新推导（名单成员=skip，其余=设防，mcp__*/未知名恒 false）。
// 语义须与 JS lookahead 锚定精确交替（`^(?!(?:NAMES)$)` 对名单内名不匹配）
// 恒等——名单/形态改动时与 guardMatcher、GuardMatcherExclusions 三处同步
// （verifyGuardMatcherShape 的重构断言与 TestGuardMatcherMatrix 锁定）。
// 禁用 regexp 判定 skip（Go RE2 不支持 lookahead，见上）。
func matcherSkips(name string) bool {
	for _, n := range GuardMatcherExclusions {
		if n == name {
			return true
		}
	}
	return false
}

// matcherLegality 对已注册 matcher 做保守合法性校验（ZCode 引擎=JS RegExp，
// Go RE2 无法直接编译 lookahead）：Go 可编译=合法（合法 JS 子集）；Go 编译
// 失败但与 guardMatcher 同构（剥负向预查壳后名单部分 Go 可编译）=合法；
// 其余=疑似非法（引擎可能静默永不匹配=围栏全瞎）。
func matcherLegality(cur string) error {
	if _, err := regexp.Compile(cur); err == nil {
		return nil
	}
	if inner, ok := strings.CutPrefix(cur, guardMatcherShellPrefix); ok {
		if body, ok2 := strings.CutSuffix(inner, guardMatcherShellSuffix); ok2 {
			_, err := regexp.Compile("^(?:" + body + ")$")
			return err
		}
	}
	return fmt.Errorf("非 Go 可编译正则且非负向预查同构形态")
}

// matcherValidExclusions 从已注册 matcher 提取有效排除集（set 形态的批量
// 对账口径，单名判定见 matcherSkips）：与常量一致→官方名单（=matcherSkips
// 语义）；同构负向预查漂移（剥壳后 Go 可编译）→剥壳名单（捕获「排除面>
// 名单」漂移）；其他形态（如旧版 .*）→空集（按全匹配处理，无跳过）。
// 此处 regexp.Compile 只做剥壳名单的语法合法性判定，skip 语义判定恒走
// 名单成员（matcherSkips），禁用 regexp 判定 skip。
func matcherValidExclusions(cur string) map[string]bool {
	if cur == guardMatcher {
		return officialExclusionSet()
	}
	if inner, ok := strings.CutPrefix(cur, guardMatcherShellPrefix); ok {
		if body, ok2 := strings.CutSuffix(inner, guardMatcherShellSuffix); ok2 {
			if _, err := regexp.Compile("^(?:" + body + ")$"); err == nil {
				set := map[string]bool{}
				for _, n := range strings.Split(body, "|") {
					set[n] = true
				}
				return set
			}
		}
	}
	return map[string]bool{}
}

// officialExclusionSet 官方排除名单的 set 形态。
func officialExclusionSet() map[string]bool {
	set := make(map[string]bool, len(GuardMatcherExclusions))
	for _, n := range GuardMatcherExclusions {
		set[n] = true
	}
	return set
}

// zcodeToolUsageNames 只读查询 ZCode db 的历史工具名→调用次数
// （<home>/.zcode/cli/db/db.sqlite，路径形态同 internal/steer.defaultDBPath）。
// 文件不存在/表缺失/查询失败一律返回 error（doctor 侧归 SKIP）。
func zcodeToolUsageNames(dbPath string) (map[string]int, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(2000)", dbPath))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT tool_name, COUNT(*) FROM tool_usage GROUP BY tool_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	usage := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		usage[name] = n
	}
	return usage, rows.Err()
}

// auditMatcherNames 对历史工具名做名单对账（纯函数，零 IO）：返回
// （名单命中=今后免孵化 guard 进程的历史名字，按次数降序；名单外未覆盖）。
// valid=matcher 的有效排除集（matcherValidExclusions 所得）；official=官方
// 名单。未覆盖=会被 matcher 跳过但不在官方名单的历史名——matcher 与常量
// 一致时应为空集，非空=排除面>名单漂移。
func auditMatcherNames(usage map[string]int, official, valid map[string]bool) (skipped, uncovered []string) {
	for name := range usage {
		if valid[name] {
			skipped = append(skipped, name)
			if !official[name] {
				uncovered = append(uncovered, name)
			}
		}
	}
	sort.Slice(skipped, func(i, j int) bool { return usage[skipped[i]] > usage[skipped[j]] })
	sort.Strings(uncovered)
	return skipped, uncovered
}

// formatNameCounts 名单命中摘要「Read×11005 WebSearch×326 …」（skipped 已
// 由 auditMatcherNames 按次数降序）。
func formatNameCounts(skipped []string, usage map[string]int) string {
	parts := make([]string, 0, len(skipped))
	for _, n := range skipped {
		parts = append(parts, fmt.Sprintf("%s×%d", n, usage[n]))
	}
	return strings.Join(parts, " ")
}
