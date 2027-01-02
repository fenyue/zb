// approval.go：末段拍板守卫（2026-12-25，
// task/2026-12-25-不要停在拍板-guard与规则.md）。
//
// 背景：2026-12-24 Win mygame 与 Mac build-all 两个会话都在调研/审查后
// 以「等你拍板 / 建议下一步」收尾，没有继续实施（用户 2026-12-25 抱怨
// 「我明明让解决问题，怎么只给我列出让我拍板就不往下走了」）。Stop hook
// 的每个 block 出口都并进这道守卫的提醒：末段尾部命中等待决策措辞、且
// 用户本回合没有明确要求「只出方案/不实施」→ 续跑一次，提示按自己的推荐
// 直接做。纪律：纯逻辑与 IO 分离（deliveryguard 先例）；误拦可自消
// （StopHookActive 熔断每回合至多一次，模型继续干活即不再拦）。
//
// 2026-12-25 评审校准（Win 近 9 天 44 会话 285 回合实测，
// tmp/2026-12-25/sweep-win.txt、sweep-go-win*.txt）：
//   - 引用不算：报告里**引用**「请你确认」这类词（讨论措辞本身）曾被误拦，
//     找标记前先去掉围栏代码块、行内代码与引号内文本；
//   - 对外/不可逆的等待是合法的：「真实往 GitHub 推送仍等你点头」不能被
//     催着动手——标记附近出现对外/不可逆线索即放行（线索在原文里找，因为
//     常写在路径/命令里，如 `/etc/ld.so.conf.d`）；
//   - 补漏：「由你定」「你定，我先不动」「要我现在…吗」「需要我直接…说一声
//     我就开始」「您拍板后」「连续多个要不要」。
package deliveryguard

import (
	"io"
	"strings"
)

// ApprovalBlockReason 是拍板守卫的续跑 reason（单行——stdout 单行 JSON 契约）。
const ApprovalBlockReason = "【不要停在拍板】你的最终回复在等用户拿主意（「待拍板/等你定/要我现在做吗」这类收尾），而用户本回合没有明确要求只出方案不实施。请按你自己给出的推荐方案直接继续做（改代码→验证→提交），做完再汇报，并写明「我按 X 做了，想换 Y 告诉我」。只有两种情况不要动手，一句话说明在等什么后结束：一是你在等的是对外或不可逆的事（推送远端、发布、删数据、花钱、重启、要管理员权限）；二是用户之前明确说过先不实施。其余决定自己定，给出默认选项并继续。"

// approvalMarkers 末段尾部命中即视为「在等用户拿主意」的措辞（窄词表：
// 只收明确等待决策/征求开工的说法，不收「有问题告诉我」类正常收尾）。
var approvalMarkers = []string{
	"等你拍板", "需要你拍板", "请你拍板", "由你拍板", "你拍板后", "你拍板再", "你拍板才", "待拍板", "你还没拍板",
	"你定了方向", "你定方向", "由你定", "你来定", "等你决定", "请你决定", "由你决定", "你决定吧", "你还没定",
	"等你选", "请你选", "由你选", "你选一", "你还没选",
	"等你一句话", "等你点头", "等你表态",
	"等你确认后", "等你确认再", "请你确认是否", "请确认是否", "你确认后", "你确认再", "你确认要", "确认后我再", "确认了我再",
	"建议下一步", "下一步建议", "我先不动",
	// 2026-12-29 补漏：Win hidetest「需要继续的话可以按顺序从 T110 或 T112 开始」
	// 未被拦。「待你定」（Mac build-all 漏拦原句）带「后跟位不算」特判，单一
	// 来源见下方 approvalDingMarkers 精确循环，不再双写进本表。
	"需要继续的话",
}

// approvalOfferMarkers 「要不要我直接做」类：被提议的动作本身就是风险点，
// 线索要看整个段落（风险条件常写在下一句，如「…验收吗？（sudo 密码已
// 验证；第 2 步会写 /etc，所以先跟你确认）」）。
var approvalOfferMarkers = []string{
	"要开批", "要接着做的话", "要我继续", "需要我继续", "要不要继续", "要我接着", "需要我接着", "要我开批",
	"要我现在", "需要我现在", "要我直接", "需要我直接", "我就开始", "我就动手", "我就开工", "说一声我就", "你点头我就",
}

// approvalWaitDing 「等你定」的精确形态：后面不是「位」（排除「等你定位」
// 这类巧合，2026-12-25 由纯子串拆出）。
const approvalWaitDing = "等你定"

// approvalWaitDing2 「待你定」的精确形态：后面不是「位」（排除「待你定位」，
// 2026-12-29 由纯子串拆出）。
const approvalWaitDing2 = "待你定"

// approvalDingMarkers 带「后跟位不算命中」特判的等待措辞（统一走下方精确循环）。
var approvalDingMarkers = []string{approvalWaitDing, approvalWaitDing2}

// approvalYaobuKeyCount 「要不要」至少连着出现这么多次=在向用户列是非题
// （单个不算：可能是自述判断标准，如「决定要不要修产线代码」）。
const approvalYaobuKeyCount = 2

// legitWaitCues 标记附近出现这些线索=在等对外/不可逆/需要用户亲自做的事，
// 这种等待是对的，放行（催「直接做」不能越过对外与不可逆操作的确认）。
var legitWaitCues = []string{
	"GitHub", "github", "对外", "发布", "上传", "推送", "Release", "市场",
	"花钱", "付费", "充值", "购买", "扣费", "费用", "花费",
	"删除", "删掉", "清空", "清理", "清掉", "帮你清", "格式化", "卸载", "永久",
	"重启", "停掉", "停止", "杀掉", "关掉",
	"生产", "线上", "管理员", "提权", "sudo", "权限", "不可逆", "/etc/",
}

// noImplPhrases 用户本回合明确要求只出方案/不实施的措辞（命中即放行——
// 用户 2026-12-25 定的例外：「如果用户明确要求不实施可以只调研和审查」）。
var noImplPhrases = []string{
	"先不用", "不要改", "别改", "先别改", "先别动", "不要动", "不要动手", "别动手",
	"不改代码", "先不要改", "先不用改", "先不用动", "先别做", "先不做", "先不要做",
	"不实施", "不要实施", "先不实施", "不要实现",
	"只调研", "只审查", "只研究", "只审核", "只分析", "只看看", "只告诉我", "只列",
	"不用改", "不用动", "不用做", "不用实施", "不写代码", "不动代码", "不动程序",
	"不要直接改", "别直接改", "不直接改", "不要直接做", "别直接做",
	"暂不实施", "暂时不改", "先不改", "暂不改", "不急着做", "先不急",
	"先出方案", "先出个方案", "先出计划", "先给方案", "先给个方案", "先给计划", "先给选项", "先给思路", "先说思路", "先说方案",
	"只出方案", "只要方案", "只要计划", "只给方案", "只给计划", "只做方案", "先讨论", "先聊聊",
	"我来选", "我来定", "先回答", "只回答", "只需要回答", "只要回答", "先给结论", "只给结论", "先说结论",
}

// approvalTailRunes 只在末段尾部 N 个字符里找标记：报告前文提到「拍板」
// （如历史记录/术语说明）不算，只看收尾是否在等用户拿主意。
const approvalTailRunes = 1500

// approvalCueSpan 标记前后各这么多个字内找合法等待线索（≈同一小句。开太大
// 误放——「A 要不要改、B 要不要更新、仓库要不要推送」会被第三个子句的
// 「推送」连带放掉）。
const approvalCueSpan = 12

// approvalQuoteMax 引号/行内代码内文本超过这个长度（字符数）不当作引用
// 删除——落单的引号可能吞掉半篇正文，宁可少删（少删=多拦一次可自消，
// 多删=漏拦）。
const approvalQuoteMax = 200

// quotePairs 引号对（开→闭）。
var quotePairs = map[rune]rune{'「': '」', '『': '』', '“': '”', '‘': '’', '"': '"'}

// visText 末段文本的两个逐字对齐视图：mark 去掉了代码与引用（找标记用）；
// orig 只做「您→你」归一的原文（找合法等待线索用）；pos[i]=mark 第 i 个字
// 在 orig 的下标。
type visText struct {
	mark []rune
	orig []rune
	pos  []int
}

// buildVis 一次扫描生成两个视图：``` 围栏内整段跳过；成对反引号/引号且
// 内容 ≤approvalQuoteMax 字才算引用跳过，落单的按普通字符保留。
func buildVis(text string) visText {
	orig := []rune(strings.ReplaceAll(text, "您", "你"))
	var b strings.Builder
	pos := make([]int, 0, len(orig))
	keep := func(i int) {
		b.WriteRune(orig[i])
		pos = append(pos, i)
	}
	for i := 0; i < len(orig); {
		c := orig[i]
		switch {
		case c == '`':
			n := 0
			for i+n < len(orig) && orig[i+n] == '`' {
				n++
			}
			if n >= 3 { // 围栏：跳到下一组 ≥3 个反引号
				j := i + n
				for j < len(orig) {
					m := 0
					for j+m < len(orig) && orig[j+m] == '`' {
						m++
					}
					if m >= 3 {
						j += m
						break
					}
					j++
				}
				i = j
				continue
			}
			j := i + n
			for j < len(orig) && orig[j] != '`' && j-i-n <= approvalQuoteMax {
				j++
			}
			if j < len(orig) && orig[j] == '`' && j-i-n <= approvalQuoteMax {
				i = j + 1 // 行内代码整体跳过
				continue
			}
			keep(i)
			i++
		case quotePairs[c] != 0:
			close, j := quotePairs[c], i+1
			for j < len(orig) && orig[j] != close {
				j++
			}
			if j < len(orig) && j-i-1 <= approvalQuoteMax {
				i = j + 1
				continue
			}
			keep(i)
			i++
		default:
			keep(i)
			i++
		}
	}
	return visText{mark: []rune(b.String()), orig: orig, pos: pos}
}

// indexRunes 子串查找（rune 下标；from 起找；未命中 -1）。词表短、尾部
// ≤1500 字，朴素扫描足够，不值得上 indexing。
func indexRunes(r, sub []rune, from int) int {
	if from < 0 {
		from = 0
	}
	for i := from; i+len(sub) <= len(r); i++ {
		k := 0
		for k < len(sub) && r[i+k] == sub[k] {
			k++
		}
		if k == len(sub) {
			return i
		}
	}
	return -1
}

// tail 把视图裁到末尾 n 个字（orig 不裁，pos 仍指向 orig）。
func (v visText) tail(n int) visText {
	if len(v.mark) <= n {
		return v
	}
	c := len(v.mark) - n
	return visText{mark: v.mark[c:], orig: v.orig, pos: v.pos[c:]}
}

// approvalScanner 在对齐视图上做命中判定。
type approvalScanner struct{ v visText }

// descriptive 标记后面紧跟「或」=在陈述条件而非提问（「只剩两种情况下需要
// 你拍板或我手工收尾」），不计。
func (s approvalScanner) descriptive(end int) bool {
	return end < len(s.v.mark) && s.v.mark[end] == '或'
}

// legit 标记 mark[start:end) 附近（原文里）是否有合法等待线索。窄窗=前后各
// approvalCueSpan 个字；宽窗=标记所在整段（空行分隔）。
func (s approvalScanner) legit(start, end int, wide bool) bool {
	lo, hi := s.v.pos[start]-approvalCueSpan, s.v.pos[end-1]+approvalCueSpan+1
	if wide {
		lo, hi = 0, len(s.v.orig)
		// 段落上界：标记起点之前最后一个空行
		for j := s.v.pos[start] - 2; j >= 0; j-- {
			if s.v.orig[j] == '\n' && s.v.orig[j+1] == '\n' {
				lo = j + 2
				break
			}
		}
		if j := indexRunes(s.v.orig, []rune("\n\n"), s.v.pos[end-1]); j >= 0 {
			hi = j
		}
	}
	if lo < 0 {
		lo = 0
	}
	if hi > len(s.v.orig) {
		hi = len(s.v.orig)
	}
	win := string(s.v.orig[lo:hi])
	for _, c := range legitWaitCues {
		if strings.Contains(win, c) {
			return true
		}
	}
	return false
}

// nonLegit substr 在尾部里是否有一处出现附近没有合法等待线索。
func (s approvalScanner) nonLegit(substr string, wide bool) bool {
	sub := []rune(substr)
	for i := 0; ; {
		k := indexRunes(s.v.mark, sub, i)
		if k < 0 {
			return false
		}
		e := k + len(sub)
		if !s.descriptive(e) && !s.legit(k, e, wide) {
			return true
		}
		i = e
	}
}

// MatchApprovalMarker 末段尾部是否含等待用户拿主意的措辞（引用/代码不算；
// 对外/不可逆的等待放行）。
func MatchApprovalMarker(finalText string) bool {
	s := approvalScanner{buildVis(finalText).tail(approvalTailRunes)}
	if strings.Count(string(s.v.mark), "要不要") >= approvalYaobuKeyCount && s.nonLegit("要不要", false) {
		return true
	}
	for _, m := range approvalMarkers {
		if s.nonLegit(m, false) {
			return true
		}
	}
	for _, m := range approvalOfferMarkers {
		if s.nonLegit(m, true) {
			return true
		}
	}
	// 「等你定/待你定」后面是「位」的不算（等你定位/待你定位）
	for _, dm := range approvalDingMarkers {
		sub := []rune(dm)
		for i := 0; ; {
			k := indexRunes(s.v.mark, sub, i)
			if k < 0 {
				break
			}
			e := k + len(sub)
			if !strings.HasPrefix(string(s.v.mark[e:]), "位") && !s.descriptive(e) && !s.legit(k, e, false) {
				return true
			}
			i = e
		}
	}
	return false
}

// UserAskedNoImplement 用户本回合是否明确要求只出方案/不实施（例外）。
func UserAskedNoImplement(userText string) bool {
	for _, p := range noImplPhrases {
		if strings.Contains(userText, p) {
			return true
		}
	}
	return false
}

// ShouldBlockApproval 拍板守卫纯判定：有末段文本、尾部命中等待决策措辞、
// 且用户没明确要求不实施 → block。segs 须已滤 synthetic 且剔除用户回声。
func ShouldBlockApproval(userText string, segs []TextSeg) (bool, string) {
	if len(segs) == 0 {
		return false, ""
	}
	if UserAskedNoImplement(userText) {
		return false, "" // 例外：用户明确要求只出方案/不实施
	}
	final := segs[len(segs)-1]
	if !MatchApprovalMarker(final.Text) {
		return false, ""
	}
	return true, ApprovalBlockReason
}

// turnSegs 取数结果的统一整形：回合窗口含用户自身 text part（Run 同款），
// 首段与用户消息完全相等即剔除，防用户自贴的措辞误触守卫。
func turnSegs(userText string, segs []TextSeg) []TextSeg {
	if len(segs) > 0 && segs[0].Text == userText {
		return segs[1:]
	}
	return segs
}

// MergeReason 把同一回合命中的多条续跑提醒合成一条 reason（空段跳过；
// 全空返回空=放行）。Stop hook 每回合只拦一次，命中多条必须一次说完。
func MergeReason(parts ...string) string {
	keep := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n\n")
}

// RunApproval 是拍板守卫的取数+判定（IO 复用 query.go）。空 sessionID/
// dbPath 短路；任何异常/panic 一律 fail-open 放行（Stop hook 铁律：绝不
// 卡死会话）。stdinFinal 与 deliveryguard.Run 同款：仅交叉验证用，判定以
// part 时间最大段为准。
func RunApproval(dbPath, sessionID, stdinFinal string, stderr io.Writer) (blocked bool, reason string) {
	defer func() {
		if recover() != nil {
			blocked, reason = false, ""
		}
	}()
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(dbPath) == "" {
		return false, ""
	}
	userText, segs, err := queryTurnFn(dbPath, sessionID)
	if err != nil {
		return false, ""
	}
	return ShouldBlockApproval(userText, turnSegs(userText, segs))
}

// RunGates 是 Stop hook 主路径的取数+判定：双门/拍板共用一次 queryTurnFn
// 取数依次过 双门 → 拍板守卫；空响应守卫是独立的只读探测（2026-12-29，不
// 复用 part 文本段——它看的是 message/part 原始结构），结果并列合并成一条
// reason（任一先拦都会触发熔断，后面的就再没机会说）。queryTurnFn 失败时
// 双门/拍板无结论：非锁错误（如缺 session_input）空响应独立探测照跑；库锁
// 错误直接放行（锁住时空响应探测也读不到，再等一轮 busy_timeout 会越过
// Stop 链 7.2s 内部预算逼近 8s 注册超时）。空响应探测自身失败/panic 只丢
// 该段，不影响已命中的双门/拍板。返回空=放行；任何异常/panic fail-open。
func RunGates(dbPath, sessionID, stdinFinal string, stderr io.Writer) (reason string) {
	defer func() {
		if recover() != nil {
			reason = "" // sqlite 转译层等 panic 兜成静默放行
		}
	}()
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(dbPath) == "" {
		return ""
	}
	userText, segs, err := queryTurnFn(dbPath, sessionID)
	if err != nil {
		if isLockError(err) {
			return "" // 库被写锁占用：空响应探测跳过，保住 Stop 链预算
		}
		// 非锁错误（如缺 session_input / session_input 无行）：双门/拍板
		// 无结论，但空响应只看 message/part，独立探测仍可命中。
		return gateEmptyReply(dbPath, sessionID)
	}
	segs = turnSegs(userText, segs)
	noteSegFinalMismatch(segs, stdinFinal, stderr)
	dreason := ""
	if blocked, r := ShouldBlock(userText, segs, stdinFinal); blocked {
		dreason = r
	}
	areason := ""
	if blocked, r := ShouldBlockApproval(userText, segs); blocked {
		areason = r
	}
	ereason := gateEmptyReply(dbPath, sessionID)
	return MergeReason(dreason, areason, ereason)
}

// isLockError 判断取数错误是否为 SQLite 写锁占用（busy_timeout 已等满）。
// 小写匹配两种驱动报错串；命中后 RunGates 不再为空响应探测二次等待。
func isLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "sqlite_locked")
}

// gateEmptyReply 空响应守卫的隔离调用壳：探测自身任何失败/panic 只归成空段
// （不得打断已命中的双门/拍板 reason）。
func gateEmptyReply(dbPath, sessionID string) (reason string) {
	defer func() {
		if recover() != nil {
			reason = ""
		}
	}()
	if blocked, r := runEmptyReplyFn(dbPath, sessionID); blocked {
		return r
	}
	return ""
}
