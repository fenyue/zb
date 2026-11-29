// deliveryguard.go：末段交付守卫纯逻辑。
//
// 背景：ZCode 桌面端把回合中间文本段全折叠进「已工作 N 秒」，用户要命令
// 时命令困在折叠区、末段只写「见上一条」。改良版双门：
//
//	门 A = 本回合用户消息命中请求词表（明示要命令/跑法/验证）；
//	门 B = 中间文本段含 ``` 代码块而末段（时间最大 text 段）零代码块。
//
// 双门同开 → Stop hook 输出 {"decision":"block"} 续跑一次补完整交付段。
// 纪律：纯逻辑（本文件）与 IO（query.go）分离（checkpoint 先例）；误拦
// 自消——拦停=要求重发完整命令（啰嗦无害），末段含代码块则门 B 自然为假。
package deliveryguard

import (
	"fmt"
	"io"
	"strings"
)

// Fence 是门 B 识别的代码块围栏标记。
const Fence = "```"

// BlockReason 是双门同开的续跑 reason（单行——stdout 单行 JSON 契约；
// 含「折叠」供验收断言）。
const BlockReason = "本回合用户明确要命令或验证步骤，而中间文本段中的代码块被客户端折叠、最终回复没有代码块：请把完整命令本体与关键参数直接重发到最终回复（禁『见上一条』）。"

// TextSeg 是回合内一个 text 段（synthetic 注入行已滤，时间升序）。
type TextSeg struct {
	Text   string
	TimeMs int64
}

// requestPhrases 门 A 词表（计划文件定案初始版；窄词表——只收明示要
// 命令/跑法/验证的短语，双门同开才拦，误拦面压至最低）。
var requestPhrases = []string{
	"给我命令", "命令给我", "完整命令", "一条命令",
	"怎么跑", "怎么执行", "跑一下", "执行一下",
	"命令是什么", "怎么验证", "验证一下",
	"看下效果", "看效果",
}

// MatchRequestPhrase 是门 A：词表任一短语为用户消息子串即命中。
func MatchRequestPhrase(userText string) bool {
	for _, p := range requestPhrases {
		if strings.Contains(userText, p) {
			return true
		}
	}
	return false
}

// ShouldBlock 双门纯判定。segs 须时间升序且已滤 synthetic；末段取时间
// 最大者，stdinFinal（stdin last_assistant_message 快照）仅交叉验证不
// 参与判定——快照可能截断，末段以 part 时间最大者为准（领域致命项 4，
// 交叉验证诊断在 Run 记 stderr）。len(segs)==0 → false。
func ShouldBlock(userText string, segs []TextSeg, stdinFinal string) (bool, string) {
	if len(segs) == 0 {
		return false, ""
	}
	if !MatchRequestPhrase(userText) {
		return false, "" // 门 A 未开
	}
	final := segs[len(segs)-1]
	// 中段拼接用换行分隔：防相邻段边界拼出巧合 ```（上段尾 "``"+下段首
	// "`"）造成假门 B。
	mid := make([]string, 0, len(segs)-1)
	for _, s := range segs[:len(segs)-1] {
		mid = append(mid, s.Text)
	}
	if !strings.Contains(strings.Join(mid, "\n"), Fence) ||
		strings.Contains(final.Text, Fence) {
		return false, "" // 门 B 未开（中段无代码块或末段已完整交付）
	}
	return true, BlockReason
}

// Run 是 Stop hook 挂点的取数+判定组合（IO 在 query.go）。dbPath/
// sessionID 空 → 直接放行不触 db（既有 hookstop 用例零真实环境副作用的
// 关键短路）；db 打不开/查询失败/内部 panic 一律 fail-open 放行——守卫
// 失效绝不卡死会话（领域致命项 1；panic 兜底对齐 posttool 壳形态，
// hookStopRun 层另有二道 defer recover）。
func Run(dbPath, sessionID, stdinFinal string, stderr io.Writer) (blocked bool, reason string) {
	defer func() {
		if recover() != nil {
			blocked, reason = false, "" // sqlite 转译层等 panic 兜成静默放行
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
	// 回合窗口含用户自身 text part（promoted 行落库后其 part 镜像时间必
	// >=回合起点，P2-1 实测 +437ms）：首段文本与用户消息完全相等即用户
	// 输入本身，剔除防用户自贴代码块误开门 B。仅全等剔除——前缀相似可能
	// 是模型复述开头+自己的代码块，保留判定。
	if len(segs) > 0 && segs[0].Text == userText {
		segs = segs[1:]
	}
	noteSegFinalMismatch(segs, stdinFinal, stderr)
	return ShouldBlock(userText, segs, stdinFinal)
}

// noteSegFinalMismatch 末段双源交叉验证：stdin 快照与 part 末段互不包含
// 时记一行 stderr（纯诊断，不影响判定）。
func noteSegFinalMismatch(segs []TextSeg, stdinFinal string, stderr io.Writer) {
	if stderr == nil || len(segs) == 0 || strings.TrimSpace(stdinFinal) == "" {
		return
	}
	partFinal := strings.TrimSpace(segs[len(segs)-1].Text)
	stdinTrim := strings.TrimSpace(stdinFinal)
	if partFinal == stdinTrim ||
		strings.Contains(stdinTrim, partFinal) || strings.Contains(partFinal, stdinTrim) {
		return // 全等或一方为另一方子串（截断/补白差异）=视为一致
	}
	fmt.Fprintln(stderr, "deliveryguard: 末段双源不一致（stdin 快照 vs part 末段），以 part 末段为准")
}
