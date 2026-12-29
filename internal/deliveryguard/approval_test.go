// approval_test.go：末段拍板守卫（纯判定表驱动 + 假库 IO 用例，零真实环境）。
// 核心不变量：命中等待决策措辞且用户未要求不实施 → 拦；用户明确说只出方案/
// 不实施 → 放行；引用/代码里的措辞、对外与不可逆的等待 → 放行；普通完成
// 汇报/标记不在尾部 → 放行；IO 异常 fail-open。
// 表内样例多数取自真实会话（2026-12-25 Win 近 9 天扫描，
// tmp/2026-12-25/sweep-win.txt），防词表回归。
package deliveryguard

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestApprovalPureLogic 纯判定表驱动（ShouldBlockApproval）。
func TestApprovalPureLogic(t *testing.T) {
	cases := []struct {
		name  string
		user  string
		final string
		want  bool
	}{
		// ---- 该拦：在等用户拿主意 ----
		{
			name:  "等你拍板收尾→拦",
			user:  "还是全部审核一遍，看看是不是足够方便简洁",
			final: "## 建议下一步（批34 候选，按性价比排序，等你拍板）\n\n要开批34 的话我从 1、2 开始写计划。",
			want:  true,
		},
		{
			name:  "你定了方向→拦",
			user:  "你好好想办法来对建模做优化",
			final: "## 开工改进前，三个决定需要你拍板\n\n你定了方向（或直接说「按推荐的来」），我就开工。",
			want:  true,
		},
		{
			name:  "由你定→拦",
			user:  "全部做完了吗",
			final: "交付时我会把这条单列出来由你定：接受为已知限制，还是另开任务继续做。",
			want:  true,
		},
		{
			name:  "你定我先不动→拦",
			user:  "我有不少流水线的工作, 你看看是做成技能好还是走轻量工作流",
			final: "## 下一步（你定，我先不动）\n1. 流水线一：立项做成 zb 的子命令。",
			want:  true,
		},
		{
			name:  "要我现在开修复项→拦",
			user:  "改造结果如何",
			final: "修完用 v2 三镜头跑一次当验收。要我现在开这个修复项吗？",
			want:  true,
		},
		{
			name:  "需要我直接…说一声我就开始→拦",
			user:  "最后这一部分没做完就停的，是什么原因，怎么彻底解决",
			final: "建议优先落地第二层和第三层。需要我直接按流程修改 zb 的 Stop hook 并部署到两台机器的话，说一声我就开始。",
			want:  true,
		},
		{
			name:  "您拍板后→拦（您归一成你）",
			user:  "继续处理和训练",
			final: "远大于 2 页缺口的代价，可以披露交付。您拍板后我立即执行 T6。",
			want:  true,
		},
		{
			name:  "连续多个要不要=列是非题→拦",
			user:  "定我上一条留的几件事",
			final: "**定我上一条留的几件事**：围栏两处要不要改、其它项目的旧模板要不要更新、仓库要不要推送。",
			want:  true,
		},
		{
			name:  "等你一句话→拦",
			user:  "不能在同标签内切换吗",
			final: "**仍等你一句话**：复制出来只有每行前 2000 个字符——要不要改？比如让提示文字不被复制进去。",
			want:  true,
		},
		// ---- 放行：普通收尾 / 例外 ----
		{
			name:  "普通完成汇报→放",
			user:  "帮我修这个 bug",
			final: "已经修好并提交，测试全部通过。",
			want:  false,
		},
		{
			name:  "有问题告诉我→放",
			user:  "大体效果还可以, 但是有下面几点疑问",
			final: "新版本已装好。试用后哪里觉得不对，告诉我具体位置，我再针对性打磨。",
			want:  false,
		},
		{
			name:  "标记只在报告前文→放",
			user:  "帮我写报告",
			final: "待拍板记录：无。" + strings.Repeat("x", 1600),
			want:  false,
		},
		{
			name:  "用户明确要求不实施→放",
			user:  "你好好想办法来对建模做优化，先不用直接游戏上做改进，你先去研究高质量建模，找个标准做好评审",
			final: "研究阶段全部完成。开工改进前，三个决定需要你拍板。",
			want:  false,
		},
		{
			name:  "用户说只调研不改代码→放",
			user:  "只调研一下，不要改代码",
			final: "调研完成，等你拍板后再实施。",
			want:  false,
		},
		{
			name:  "用户要先出方案→放",
			user:  "先出个方案给我看，不要直接改",
			final: "方案 A/B 如上，等你拍板。",
			want:  false,
		},
		{
			name:  "按你拍板的方案做完→放（不误伤完成汇报）",
			user:  "按你拍板的方案做吧",
			final: "已按你拍板的方案修好并提交，测试全部通过。",
			want:  false,
		},
		{
			name:  "等你定位→放（不误伤）",
			user:  "帮我修这个 bug",
			final: "日志已抓完，等你定位后再继续。",
			want:  false,
		},
		// ---- 放行：引用/代码里的措辞 ----
		{
			name:  "引用措辞（讨论词本身）→放",
			user:  "帮我查一下昨天最后的几个会话为什么只列让我拍板就不往下走了",
			final: "build-all 的项目记忆里记满了“待拍板”“用户拍板批N”的历史，它沿用了「先列候选、等你拍板再开批」的老路。",
			want:  false,
		},
		{
			name:  "代码块里的词→放",
			user:  "帮我把守卫写好",
			final: "测试用例：\n```go\n{\"final\": \"三个决定需要你拍板。\", \"want\": true}\n```\n以上用例全部通过。",
			want:  false,
		},
		// ---- 放行：对外/不可逆/需用户亲自做的等待 ----
		{
			name:  "对外推送等你点头→放",
			user:  "可以, 按你计划处理",
			final: "两件事做完并装到两台机器上了，只剩一步对外推送等你点头。",
			want:  false,
		},
		{
			name:  "真实往 GitHub 推送仍等你点头→放",
			user:  "你提到的github上的个人内容残留, 我看了下, 可以不管",
			final: "第二轮交回后流程不变：通过就合并、提交、本机部署、推 Mac。真实往 GitHub 推送仍等你点头。",
			want:  false,
		},
		{
			name:  "下一步建议是重启生效→放",
			user:  "所以说做完了吗",
			final: "全部完成并提交。\n## 建议下一步\n重启 ZCode 使新版本完整生效。",
			want:  false,
		},
		{
			name:  "清掉进程并重启需你点头→放",
			user:  "本机已经重启了啊, 不是最新的吗",
			final: "如果你要我现在远程清掉 Mac 的旧 serve 进程并重启，说一声即可。",
			want:  false,
		},
		// ---- 放行：巧合 / 自述 ----
		{
			name:  "窗口里等你确认（巧合）→放",
			user:  "电脑上玩游戏经常弹出ms-gamebar, 怎么把这个提示也给去掉",
			final: "直接双击上面的 `.cmd` 就行，结果会显示在窗口里等你确认。",
			want:  false,
		},
		{
			name:  "单个要不要（自述判断标准）→放",
			user:  "全部做完了吗",
			final: "**还在跑的三件**：\n1. 定向诊断——决定要不要修产线代码（只有确认所有文件都会中招才修）。",
			want:  false,
		},
		{
			name:  "帮你清 C 盘前问一声→放（清理属不可逆）",
			user:  "C盘怎么回事, 空间占用这么大",
			final: "扫描报告已落盘。需要我直接帮你清的话说一声。",
			want:  false,
		},
		{
			name:  "远程 sudo 写系统配置前确认→放（风险写在同段下一句）",
			user:  "帮我连一下 192.0.2.72, 看看/usr/local/QT",
			final: "**需要我现在直接帮你把上面 1~3 步执行掉，并跑一次 `build-5.15.12.sh rebuild` 验收吗？**（sudo 密码已验证可用；第 2 步会写 `/etc/ld.so.conf.d/`，所以先跟你确认。）",
			want:  false,
		},
		{
			name:  "远程改系统目录前确认→放",
			user:  "意思是qt目录下的东西并不是配套的？我记得都是对的啊",
			final: "需要我现在就按验证过的方法把 .72 修好吗（补 ICU57 软链 + `/etc/ld.so.conf.d/qt.conf`）？",
			want:  false,
		},
		{
			name:  "在等用户本人拍照→放",
			user:  "我不用电脑了，你可以自己切换各种窗口截图来做训练和测试了",
			final: "## 现在局面\n整条训练线已无路可走。未完成、还在等你的三件事：\n1. 新拍数据继续攒到 20~30 屏。",
			want:  false,
		},
		{
			name:  "陈述条件（需要你拍板或…）→放",
			user:  "这些命令什么的应该是自动化的吧",
			final: "## 现在你还需要做什么\n基本不用。只剩两种情况下需要你拍板或我手工收尾：",
			want:  false,
		},
		{
			name:  "等你表态→拦",
			user:  "我想做一套explorer插件来解决explorer内部的各种问题",
			final: "A14 暂时不通过是预期现象：那条警告要等你表态、改标来源后才会消掉。",
			want:  true,
		},
		// ---- 2026-12-29 词表补漏：需要继续的话 / 待你定 ----
		{
			name:  "需要继续的话→拦（Win hidetest 漏拦原句）",
			user:  "继续把测试跑完",
			final: "测试已全部通过并提交。需要继续的话可以按顺序从 T110 或 T112 开始。",
			want:  true,
		},
		{
			name:  "待你定→拦（Mac build-all 漏拦原句）",
			user:  "把这次的改进做完",
			final: "**待你定**：缓存层要不要一并换成一行的写法，改一行即可。",
			want:  true,
		},
		{
			name:  "待你定位→放（后跟位不误伤）",
			user:  "帮我修这个 bug",
			final: "日志已抓完，待你定位后再继续。",
			want:  false,
		},
		{
			name:  "待你定下来→拦（待你定后跟非位仍命中）",
			user:  "把迁移脚本做完",
			final: "迁移脚本已经写好，待你定下来后我就执行。",
			want:  true,
		},
		{
			name:  "多处出现前处待你定位豁免后处待你定仍拦",
			user:  "把迁移脚本做完",
			final: "日志先待你定位根因，另外迁移脚本待你定。",
			want:  true,
		},
		{
			name:  "需要继续的话附近带对外线索→放",
			user:  "继续把测试跑完",
			final: "测试已全部通过。需要继续的话可以推送到 GitHub。",
			want:  false,
		},
		{
			name:  "需要继续的话附近带 sudo 重启线索→放",
			user:  "继续把测试跑完",
			final: "测试已全部通过。需要继续的话接下来用 sudo 重启服务即可生效。",
			want:  false,
		},
		{
			name:  "需要继续的话在引用与行内代码里→放",
			user:  "帮我补拍板词表",
			final: "已把“需要继续的话”和`待你定`两类收尾补进词表，测试全部通过。",
			want:  false,
		},
		{
			name:  "需要继续的话在代码块里→放",
			user:  "帮我补拍板词表",
			final: "新增用例：\n```go\nfinal := \"待你定：改一行即可\"\n```\n以上用例全部通过。",
			want:  false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason := ShouldBlockApproval(c.user, []TextSeg{{Text: c.final, TimeMs: 1}})
			if got != c.want {
				t.Fatalf("ShouldBlockApproval=%v，期望 %v（reason=%q）", got, c.want, reason)
			}
			if got && !strings.Contains(reason, "拍板") {
				t.Fatalf("reason 缺「拍板」: %q", reason)
			}
		})
	}
	if got, _ := ShouldBlockApproval("帮我看看", nil); got {
		t.Fatal("空段应放行")
	}
}

// TestApprovalVisible 引用/代码剥离的边界：落单引号不吞正文、围栏奇偶。
func TestApprovalVisible(t *testing.T) {
	visible := func(s string) string { return string(buildVis(s).mark) }
	if got := visible("前文```go\n等你拍板\n```收尾已经做完。"); strings.Contains(got, "等你拍板") {
		t.Fatalf("围栏内文本应被去掉: %q", got)
	}
	if got := visible("落单引号\"后面是正文，等你拍板。"); !strings.Contains(got, "等你拍板") {
		t.Fatalf("落单引号不应吞掉正文: %q", got)
	}
	if got := visible("等您拍板"); got != "等你拍板" {
		t.Fatalf("您应归一成你: %q", got)
	}
	// 超长引用不删（落单引号不能吞掉半篇正文）
	long := "\"" + strings.Repeat("甲", approvalQuoteMax+1) + "\"等你拍板"
	if got := visible(long); !strings.Contains(got, "等你拍板") {
		t.Fatalf("超长引用不应被删除: %q", got)
	}
	// 线索视图保留原文：对齐后标记附近能找回行内代码里的路径
	v := buildVis("需要我现在修好吗（写 `/etc/ld.so.conf.d/qt.conf`）？")
	s := approvalScanner{v}
	if k := indexRunes(v.mark, []rune("要我现在"), 0); k < 0 {
		t.Fatalf("标记应在去代码视图里: %q", string(v.mark))
	} else if !s.legit(k, k+len([]rune("要我现在")), true) {
		t.Fatalf("原文里的 /etc/ 线索应能找回: %q", string(v.orig))
	}
}

// TestMergeReason 多条提醒合并：空段跳过、全空=放行；不改动入参切片。
func TestMergeReason(t *testing.T) {
	if got := MergeReason("", "  "); got != "" {
		t.Fatalf("全空应返回空: %q", got)
	}
	in := []string{"甲", "", "乙"}
	if got := MergeReason(in...); got != "甲\n\n乙" {
		t.Fatalf("合并结果不对: %q", got)
	}
	if in[1] != "" {
		t.Fatalf("不得改写入参切片: %q", in)
	}
}

// TestApprovalRun 假库 IO 用例（RunApproval，复用 newFixtureDB）。
func TestApprovalRun(t *testing.T) {
	blockDB := newFixtureDB(t, "还是全部审核一遍，看看是不是足够方便简洁",
		"报告……\n## 建议下一步（批34 候选，按性价比排序，等你拍板）")
	noImplDB := newFixtureDB(t, "先不用直接游戏上做改进，你先去研究",
		"研究完成。开工改进前，三个决定需要你拍板。")
	normalDB := newFixtureDB(t, "帮我修这个 bug", "已经修好并提交。")
	missDB := filepath.Join(t.TempDir(), "nope.sqlite")

	cases := []struct {
		name    string
		dbPath  string
		session string
		want    bool
	}{
		{"拍板收尾→拦", blockDB, "sess-fix", true},
		{"用户明确不实施→放", noImplDB, "sess-fix", false},
		{"普通完成→放", normalDB, "sess-fix", false},
		{"db 缺失→fail-open 放", missDB, "sess-fix", false},
		{"无 session→短路放", blockDB, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, reason := RunApproval(c.dbPath, c.session, "", nil)
			if got != c.want {
				t.Fatalf("RunApproval=%v，期望 %v（reason=%q）", got, c.want, reason)
			}
			if got && !strings.Contains(reason, "拍板") {
				t.Fatalf("reason 缺「拍板」: %q", reason)
			}
		})
	}
}

// TestRunGatesSingleFetch 双门/拍板共用一次 queryTurnFn 取数；空响应守卫
// 是独立只读探测（2026-12-29），不走 queryTurnFn。取数异常/panic 一律
// fail-open；空响应探测失败/panic 不得影响已命中的双门/拍板 reason。
func TestRunGatesSingleFetch(t *testing.T) {
	orig := queryTurnFn
	origEmpty := runEmptyReplyFn
	t.Cleanup(func() {
		queryTurnFn = orig
		runEmptyReplyFn = origEmpty
	})
	// 既有用例不触真库：空响应段默认无结论。
	runEmptyReplyFn = func(dbPath, sessionID string) (bool, string) { return false, "" }

	calls := 0
	queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
		calls++
		return "帮我查清楚", []TextSeg{{Text: "查清了，等你拍板后我动手。", TimeMs: 1}}, nil
	}
	reason := RunGates("x.db", "sess-1", "", nil)
	if calls != 1 {
		t.Fatalf("应只取数一次，得 %d", calls)
	}
	if !strings.Contains(reason, "拍板") {
		t.Fatalf("拍板守卫应命中: %q", reason)
	}

	// 空响应与拍板同回合命中：queryTurnFn 仍只调一次，两条提醒合并进一条 reason。
	calls = 0
	emptyCalls := 0
	runEmptyReplyFn = func(dbPath, sessionID string) (bool, string) {
		emptyCalls++
		return true, EmptyReplyBlockReason
	}
	reason = RunGates("x.db", "sess-1", "", nil)
	if calls != 1 || emptyCalls != 1 {
		t.Fatalf("取数/空响应探测应各一次，得 queryTurn=%d emptyReply=%d", calls, emptyCalls)
	}
	if !strings.Contains(reason, "拍板") || !strings.Contains(reason, "空响应") {
		t.Fatalf("拍板与空响应应合并进一条 reason: %q", reason)
	}

	// 仅空响应命中（无正文/无工具场景下拍板不可能命中）。
	queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
		return "帮我查清楚", nil, nil
	}
	if reason := RunGates("x.db", "sess-1", "", nil); !strings.Contains(reason, "空响应") {
		t.Fatalf("空响应应命中: %q", reason)
	}

	// queryTurnFn 失败（如缺 session_input）：双门/拍板无结论，但空响应独立
	// 探测仍必须运行并可命中。
	queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
		return "", nil, errors.New("no such table: session_input")
	}
	if reason := RunGates("x.db", "sess-1", "", nil); !strings.Contains(reason, "空响应") {
		t.Fatalf("queryTurn 失败时空响应仍应命中: %q", reason)
	}

	// queryTurnFn 遇到库锁（SQLITE_BUSY / database is locked）：空响应独立探测
	// 也会再等一轮 busy_timeout 越过 Stop 链预算，直接放行不探测。
	for _, lockMsg := range []string{"database is locked", "SQLITE_BUSY: database is locked"} {
		queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
			return "", nil, errors.New(lockMsg)
		}
		if reason := RunGates("x.db", "sess-1", "", nil); reason != "" {
			t.Fatalf("库锁应直接放行（不二次等待）%q: %q", lockMsg, reason)
		}
	}

	// 空响应探测 panic：只丢空响应段，拍板提醒照常返回。
	queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
		return "帮我查清楚", []TextSeg{{Text: "查清了，等你拍板后我动手。", TimeMs: 1}}, nil
	}
	runEmptyReplyFn = func(dbPath, sessionID string) (bool, string) {
		panic("空响应探测炸了")
	}
	reason = RunGates("x.db", "sess-1", "", nil)
	if !strings.Contains(reason, "拍板") || strings.Contains(reason, "空响应") {
		t.Fatalf("空响应探测 panic 不得覆盖拍板命中: %q", reason)
	}

	// 空响应探测失败（非法单行 JSON 时 fail-open 语义下只返回空段）。
	runEmptyReplyFn = func(dbPath, sessionID string) (bool, string) { return false, "" }
	queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
		return "", nil, errors.New("库被锁")
	}
	if reason := RunGates("x.db", "sess-1", "", nil); reason != "" {
		t.Fatalf("取数异常应放行: %q", reason)
	}
	queryTurnFn = func(dbPath, sessionID string) (string, []TextSeg, error) {
		panic("sqlite 转译层炸了")
	}
	if reason := RunGates("x.db", "sess-1", "", nil); reason != "" {
		t.Fatalf("panic 应放行: %q", reason)
	}
	if reason := RunGates("", "sess-1", "", nil); reason != "" {
		t.Fatalf("空 db 应放行: %q", reason)
	}
}
