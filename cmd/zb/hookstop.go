// hookstop.go：Stop hook 自动续接点进程壳（2026-11-04）。回合结束判定
// 是否需写 checkpoint；需要则 stdout 输出单行 {"decision":"block",...}
// 请求客户端续跑（官方最多 3 次）。其余一切路径静默 exit 0——Stop hook
// 绝不可卡死会话（领域致命项 1：熔断/异常/fail-open 全在 exit 0 收口）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"zb/internal/checkpoint"
	"zb/internal/cliops"
	"zb/internal/deliveryguard"
	"zb/internal/ledger"
	"zb/internal/paths"
	"zb/internal/subagentguard"
)

// stopEvent 是 Stop hook stdin 的判定相关子集。真实样本
// （tmp/stop-hook-stdin.json）同时出现 snake_case 与 camelCase 两套键，
// 双形态都接受——任一为 true 即熔断；session/末段文本键同款多键容错
// （2026-11-08 双门取数）。
type stopEvent struct {
	Cwd                 string `json:"cwd"`
	StopHookActive      bool   `json:"stop_hook_active"`
	StopHookActiveCamel bool   `json:"stopHookActive"`
	SessionID           string `json:"session_id"`
	SessionIDCamel      string `json:"sessionId"`
	LastAssistant       string `json:"last_assistant_message"`
	ResponseText        string `json:"responseText"`
}

// sessionID 归一：snake/camel 任一非空即用（snake 优先）。
func (ev stopEvent) sessionID() string {
	if ev.SessionID != "" {
		return ev.SessionID
	}
	return ev.SessionIDCamel
}

// finalText 归一：末段 stdin 快照（last_assistant_message 优先，仅交叉
// 验证用——判定以 part 时间最大段为准）。
func (ev stopEvent) finalText() string {
	if ev.LastAssistant != "" {
		return ev.LastAssistant
	}
	return ev.ResponseText
}

// subagentGuardRun 子代理守卫调用间接层（生产恒指向 RunContext；测试注入
// 耗时/上下文观察，验证守卫耗时计入 Stop 链总预算）。
var subagentGuardRun = subagentguard.RunContext

// cmdHookStop 是 main 的 Stop hook 入口（恒 exit 0）。
func cmdHookStop(args []string) int {
	return hookStopRun(args, os.Stdin, os.Stdout, nil)
}

// hookStopRun 与进程壳分离的 IO 核（测试注入 stdin/stdout 与机械态采集
// 依赖）。返回码恒 0：flag 错误、stdin 读失败、JSON 破损、判定异常全部
// 静默放行。判定顺序（领域致命项 2）：熔断 → 子代理守卫 → 用户点门 →
// 缺口提醒 → 双门+拍板守卫 → 机械态落库——熔断 =true 时全部跳过（拦停续跑后
// 的第二次 Stop 直接放行，客户端 3 次上限外的硬保险）。任一 block 出口都会
// 并入拍板守卫的提醒（blockWith，2026-12-25）。commit 覆盖检查分支已退役（2026-11-16 M2，
// b6f7648 误拦源）：进度留痕改由链末自动机械态承接，模型零负担。
func hookStopRun(args []string, stdin io.Reader, stdout io.Writer, deps *cpDeps) (code int) {
	defer func() {
		if recover() != nil {
			code = 0 // fail-open：判定链 panic（sqlite 转译层等）兜成静默放行，
			// 绝不让 panic 逃逸成非零 exit 破坏恒 0 契约（posttool 壳同款）。
		}
	}()
	flagSet := flag.NewFlagSet("hook-stop", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard) // 诊断不外泄（stdout 只许协议 JSON）
	// --db 仅供测试注入假库；生产恒缺省自动解析（与 steer 同源的 ZCode
	// 客户端库），install 条目（exe+args）零改动、部署即生效。
	dbFlag := flagSet.String("db", "", "ZCode db.sqlite 路径（缺省自动解析；双门取数）")
	// --data 台账库数据目录（2026-11-16 缺口提醒用；缺省 paths.DBDir()，
	// 同样零 install 条目改动）。
	ledgerData := flagSet.String("data", "", "数据目录（台账库所在；缺省运行时解析）")
	// --tasks-index 仅供测试注入 tasks-index.sqlite；缺省由 --db 路径按
	// 标准布局派生（不直接读真实 HOME；子代理守卫闲时窗口）。
	tasksIndexFlag := flagSet.String("tasks-index", "", "tasks-index.sqlite 路径（测试注入；缺省由 --db 派生）")
	if err := flagSet.Parse(args); err != nil {
		return 0
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil || len(raw) == 0 {
		return 0
	}
	var ev stopEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return 0
	}
	fused := ev.StopHookActive || ev.StopHookActiveCamel
	if fused {
		return 0
	}
	// Stop 探测总预算起表（t0=链入口）：单一时钟贯穿 子代理守卫→GapNote→
	// 双门→机械态；守卫耗时计入 stopProbeBudget（由注册超时推导），其单步
	// 时限取 min(包内默认 1s, bud.left())，bud 耗尽则跳过守卫 fail-open。
	bud := newCPBudget()
	// ZCode 客户端库路径（子代理守卫/双门/拍板守卫共用；缺省自动解析）。
	dbPath := *dbFlag
	if dbPath == "" {
		dbPath = deliveryguard.DefaultDBPath()
	}
	// 统一 block 出口（2026-12-25 评审）：拍板守卫同时命中就把提醒并进同一
	// 条 reason——熔断保证每回合只拦一次，前置门先拦的话第二次 Stop 已
	// 熔断，拍板提醒就永远说不出口（用户点门先拦→模型只去登记需求、照样
	// 以「等你拍板」收尾）。追加有封顶等待，超时/异常=不追加，主提醒不受
	// 影响。
	blockWith := func(reason string) int {
		return writeBlock(stdout, deliveryguard.MergeReason(reason,
			approvalNudge(dbPath, ev.sessionID(), ev.finalText(), bud)))
	}
	// 子代理未决后台 Bash 守卫（2026-12-22）：已终止子代理仍有未收到完成
	// 通知的后台 Bash → block 一次，要求主模型先等待/读取结果再收尾。置于
	// GapNote/deliveryguard 之前早返回（不落 checkpoint）；RunContext 内任何
	// 异常/缺库/超时/坏 part JSON 一律 fail-open 放行。
	if left := bud.left(); left > 0 && ev.sessionID() != "" {
		sguardDB := dbPath
		sguardTasks := *tasksIndexFlag
		if sguardTasks == "" {
			sguardTasks = subagentguard.DeriveTasksIndexPath(sguardDB)
		}
		if sguardDB != "" {
			timeout := subagentguard.DefaultTimeout
			if left < timeout {
				timeout = left
			}
			gctx, gcancel := context.WithTimeout(context.Background(), timeout)
			blocked, sreason := subagentGuardRun(gctx, sguardDB, sguardTasks, ev.sessionID(), os.Stderr)
			gcancel()
			if blocked {
				return blockWith(sreason)
			}
		}
	}
	// 台账缺口提醒（2026-11-16 裁决 8，B 缺口计算+C block 出口）：会话有
	// git 提交未入台账 events 时节流后单独 block——单 JSON 出口不叠第二个。
	// 库不存在/无缺口/任何异常静默（GapNote 自带 recover；本壳的 defer
	// recover 兜底防逃逸）。
	ledgerDir := *ledgerData
	if ledgerDir == "" {
		ledgerDir = paths.DBDir()
	}
	// 需求-用例追踪门（2026-12-24）：优先于 GapNote——会话有未落实的用户点
	// → block 续跑一次，要求登记 REQ+TC 或显式忽略（TakeIntakeToRemindWithTimeout
	// 原子置 reminded=1，每条只提醒一次；StopHookActive 熔断已在上方保证每回合
	// 至多一次）。fail-open；写锁等待窗直接传 min(stopIntakeCap, 剩余)：超时
	// 返回 ErrLockTimeout 且不消费提醒（不用 goroutine 封顶——放任的 goroutine
	// 会在主链放弃后拿到锁把 reminded 置 1，提醒被静默吞掉）。
	if ev.Cwd != "" && ev.sessionID() != "" {
		if l := bud.left(); l > 0 {
			it, ierr := ledger.TakeIntakeToRemindWithTimeout(ledgerDir, ev.Cwd, ev.sessionID(), min(stopIntakeCap, l))
			if errors.Is(ierr, ledger.ErrLockTimeout) {
				fmt.Fprintln(os.Stderr, "Stop 探测降级: 用户点提醒取数锁等待超时，跳过（fail-open）")
			} else if ierr == nil && it != nil {
				return blockWith(traceIntakeBlockReason(it))
			}
		}
	}
	// GapNote 源内 git 硬限在本包调不了，等待上限 min(stopGapNoteCap, 剩余)。
	gap := ""
	if ev.Cwd != "" && ev.sessionID() != "" {
		if l := bud.left(); l > 0 {
			gap = gapNoteCapped(ledgerDir, ev.Cwd, ev.sessionID(), min(stopGapNoteCap, l))
		} else {
			fmt.Fprintln(os.Stderr, "Stop 探测降级: GapNote 预算耗尽")
		}
	}
	if gap != "" {
		if ledger.RemindAllow(ledgerDir, ev.sessionID(), time.Now()) {
			return blockWith(gap)
		}
	}
	// 双门 + 末段拍板守卫（2026-11-08 / 2026-12-25）：一次取数依次判定，
	// 命中合并成一条 reason（双门先拦后续跑照样可能以「等你拍板」收尾）。
	// 双门语义不变（commit 覆盖检查 2026-11-16 已退役）；RunGates 内一切
	// 异常 fail-open 放行，绝不卡死会话。
	if reason := deliveryguard.RunGates(dbPath, ev.sessionID(), ev.finalText(), os.Stderr); reason != "" {
		return writeBlock(stdout, reason)
	}
	// M2 自动机械态（判定链末尾追加，设计「写路径 1」）：采集 {session, ts,
	// git HEAD, dirty 数, task/ 最新计划} 落 kind=checkpoint 事件。全 fail-
	// open：库不存在=零副作用，任何失败 stderr 一行+meta 失败计数——绝不
	// 影响上方既有 decision 输出与退出码。
	// 顺带收口在链内预算里（waitStopCheckpoint：进入门按写窗预留、等待
	// 按 bud.left() 硬封顶）。
	waitStopCheckpoint(ledgerDir, ev.Cwd, ev.sessionID(), deps, os.Stderr, bud, bud.left())
	return 0
}

// cpHookPlanTimeout 机械态采集单次 git 硬限上限（posttool GitHead 同参
// 形态；hook 恒快进快出）。2026-11-18 5s→2s（Stop 链改预算制）；
// 2026-11-26 2s→900ms：总预算改由注册超时推导后只有 4.2s，两次探测各 2s
// 就能吃满。实际硬限取 probeTimeout=min(本值, 剩余−写窗预留)；posttool
// 不共用本常量，零影响。
const cpHookPlanTimeout = 900 * time.Millisecond

// stopOutputReserve 注册超时里留给输出与进程退出的余量（硬要求 ≥500ms；
// 多出部分覆盖进程启动与 stdin 读取——预算时钟 t0 在 stdin 读完后才起表，
// 此前开销 ZCode 同样计入超时）。
const stopOutputReserve = 800 * time.Millisecond

// stopProbeBudget Stop 链内部总预算（守卫/GapNote/双门/机械态四段共用
// 单一 t0=链入口时钟），由注册超时推导：cliops.HookTimeout()（install 写入
// 条目的 timeoutMs；zcode.cjs resolveHookTimeoutMs 实证条目值优先于
// hooks.timeoutMs）减 stopOutputReserve。2026-11-26 之前硬编码 6s，大于
// 注册超时 5s——内部预算大于外部超时，最坏 ZCode 先超时杀进程丢弃
// stdout，双门的 block 输出随之失效（TestStopBudgetBelowRegisteredTimeout
// 守卫）。各段上限全部落在本预算内：
//   - 子代理守卫 ≤ min(subagentguard.DefaultTimeout, bud.left())，耗时计入
//     同一时钟（block 命中早返回，省下后续预算）；
//   - 用户点门 TakeIntakeToRemindWithTimeout：打开期 SQLite busy 与 .lock
//     写锁等待各 ≤ stopIntakeCap（最坏约 2×stopIntakeCap≈1.0s；不做 schema
//     迁移），超时 ErrLockTimeout 不消费 reminded；
//   - GapNote ≤ stopGapNoteCap（源内 git 硬限在 internal/ledger 调不了，
//     gapNoteCapped 封顶等待）；
//   - 双门 deliveryguard.RunGates 不可封顶（它决定 stdout，必须等到结论；
//     2027-01-01 起只读查询 busy_timeout 收紧到 400ms（internal/
//     deliveryguard/query.go roBusyTimeoutMs）：queryTurn 2 次 + 空响应探测
//     3 次共 5 次只读查询，最坏 5×400ms≈2.0s（schema 窗口重试多 queryTurn
//     一次≈2.8s），落在预算内）；
//   - 机械态：进入门+写窗门（cpWriteReserve）+ waitStopCheckpoint 按
//     bud.left() 硬封顶等待。
//
// 2027-01-01 订正：注册超时 5s→8s（stopProbeBudget 4.2s→7.2s）；已知残留
// （deliveryguard 两条查询各等满 2s 叠爆预算）随只读 busy_timeout 400ms
// 与 stopIntakeCap 封顶消除——各段最坏等待合计（guard 1s + intake ~1.0s +
// GapNote 1s + 双门 ~2.0s，schema 窗口重试时双门 ~2.8s 且机械态进入门按
// 剩余不足跳过）< 7.2s 内部预算；常规合计 5.0s + 机械态写窗 1.5s = 6.5s，
// 加输出余量 0.8s 仍 < 8s 注册超时。
var stopProbeBudget = cliops.HookTimeout() - stopOutputReserve

// stopGapNoteCap GapNote 单次等待上限（台账缺口提醒是提醒面非门禁面：
// 病态 repo 下宁可静默，不挤占双门与机械态预算）。
const stopGapNoteCap = time.Second

// cpBudget Stop 链预算单一时钟（hookStopRun 在 fused 熔断检查后、守卫
// 之前 newCPBudget 起表，各段调用点查 left()；nil/零值=满额放行——直调/
// 既有测试零行为差异）。
type cpBudget struct{ t0 time.Time }

// newCPBudget 链入口起表（t0=子代理守卫之前，守卫/GapNote/双门/机械态
// 共用）。
func newCPBudget() *cpBudget { return &cpBudget{t0: time.Now()} }

// left 剩余预算，耗尽钳到 0；nil/未起表=满额。
func (b *cpBudget) left() time.Duration {
	if b == nil || b.t0.IsZero() {
		return stopProbeBudget
	}
	if d := stopProbeBudget - time.Since(b.t0); d > 0 {
		return d
	}
	return 0
}

// cpDeps Stop 机械态采集依赖（nil 指针/nil 字段=生产实现；测试注入假实现
// 零 git/文件依赖）。
type cpDeps struct {
	head  func(dir string) (sha string, ok bool)
	dirty func(dir string) int
	plan  func(dir string) (path string, ok bool)
}

// resolve 补齐 nil 字段：HEAD=ledger.GitHead（权威重执行形态）、dirty=
// ledger.GitDirtyCount（porcelain 行数）、plan=checkpoint.OSFiles.NewestPlan
// （mtime 最新、_ 模板/归档除外）。git 探测硬限随链预算收紧：每次调用取
// probeTimeout(bud)=min(单步上限, 剩余−写窗预留)；bud 只读（闭包在机械态
// goroutine 内调用，主链此后不再触碰 deps）。
func (d *cpDeps) resolve(bud *cpBudget) *cpDeps {
	if d == nil {
		d = &cpDeps{}
	}
	if d.head == nil {
		d.head = func(dir string) (string, bool) {
			sha, _, _, err := ledger.GitHead(dir, probeTimeout(bud))
			return sha, err == nil && sha != ""
		}
	}
	if d.dirty == nil {
		d.dirty = func(dir string) int { return ledger.GitDirtyCount(dir, probeTimeout(bud)) }
	}
	if d.plan == nil {
		d.plan = func(dir string) (string, bool) {
			pf, ok := checkpoint.OSFiles{}.NewestPlan(dir)
			return pf.Path, ok
		}
	}
	return d
}

// recordStopCheckpoint Stop 自动机械态落库（设计验收 2）：短锁窗 1.5s
// （WriteCheckpointHook——hook 路径禁 CLI 4s 排队）+300s 节流（同 session
// |now-ts|≤FreshWindow 且 HEAD 未变 → 跳过，HEAD 变化强制写）+StopDedupKey
// 分钟收敛。预算两道门（bud 单一时钟，2026-11-26 起总预算由注册超时推导）：
// 探测门=剩余 > 写窗预留，不足即跳过该探测、字段落零值+warn 一行降级标记
// （checkpoint 仍是合法零值记录）；写窗门=剩余 ≥ 写窗预留才抢锁，锁等待
// （≤1.5s）由此落在链内预算里。fail-open 铁律：库不存在=零副作用
// （posttool「未建库静默」同款）；打开失败/锁占用/写入失败=stderr 一行+
// meta 失败计数（写不进就算了），recover 兜底防 panic 逃逸。
func recordStopCheckpoint(dataDir, cwd, session string, deps *cpDeps, warn io.Writer, bud *cpBudget) {
	defer func() {
		if recover() != nil {
			warnOne(warn, "zb hook-stop: 机械态采集异常（fail-open）")
		}
	}()
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(cwd) == "" ||
		strings.TrimSpace(session) == "" {
		return
	}
	st, err := ledger.OpenExisting(dataDir, cwd)
	if errors.Is(err, os.ErrNotExist) {
		return // 未建库=零副作用
	}
	if err != nil {
		warnOne(warn, "zb hook-stop: 台账库打开失败（fail-open）: "+err.Error())
		return
	}
	defer st.Close()
	d := deps.resolve(bud)
	now := time.Now()
	// 探测门：剩余须多于写窗预留（探测后还得留出抢锁窗口）；跳过=字段落
	// 零值，与探测失败同形态。
	sha := ""
	if bud.left() > cpWriteReserve {
		if s, ok := d.head(cwd); ok {
			sha = strings.TrimSpace(s)
		}
	} else {
		warnOne(warn, "Stop 探测降级: GitHead 预算耗尽")
	}
	dirtyN := 0
	if bud.left() > cpWriteReserve {
		dirtyN = d.dirty(cwd)
		if dirtyN < 0 {
			dirtyN = 0
		}
	} else {
		warnOne(warn, "Stop 探测降级: GitDirtyCount 预算耗尽")
	}
	planPath := ""
	if p, ok := d.plan(cwd); ok {
		planPath = p
	}
	// 节流：同会话最新 checkpoint 在 300s 窗内且 HEAD 未变 → 跳过（对齐
	// posttool FreshWindow 先例）；HEAD 变化=新工作段，强制落一条。
	if row, qerr := st.LatestCheckpoint(session); qerr == nil && row != nil &&
		row.Parsed != nil && row.Parsed.GitHead == sha && !row.Parsed.Ts.IsZero() {
		if dtime := now.Sub(row.Parsed.Ts); dtime <= ledger.FreshWindow && dtime >= -ledger.FreshWindow {
			return
		}
	}
	// 写窗门：剩余不足写窗预留不再抢锁——锁等待会计入链内预算，宁可丢这
	// 一条机械态（下回合 HEAD/节流判定照常补上）。
	if bud.left() < cpWriteReserve {
		warnOne(warn, "Stop 探测降级: 写窗预算不足，放弃落库（fail-open）")
		return
	}
	cp := ledger.Checkpoint{Kind: "stop", PlanPath: planPath, GitHead: sha,
		SessionID: session, Dirty: dirtyN, Ts: now}
	if err := st.WriteCheckpointHook(cp, ledger.StopDedupKey(session, head8(sha), now)); err != nil {
		warnOne(warn, "zb hook-stop: checkpoint 写入放弃（fail-open）: "+err.Error())
		_ = st.NoteCheckpointWriteFailure() // doctor 失败计数；写不进就算了
	}
}

// cpWriteReserve 机械态写窗预留：对齐 ledger 包 checkpoint hook 写锁窗
// cpHookLockTimeout（1.5s，未导出——改那边须同步改这边）。两处预算门共用
// 同一口径：探测可用=剩余−本预留；写入与进入机械态要求剩余 ≥ 本预留。
// 锁等待由此计入链内总预算，常规路径下抢锁等待走完仍在预算内，不落到被
// waitStopCheckpoint 截断。
const cpWriteReserve = 1500 * time.Millisecond

// stopIntakeCap TakeIntakeToRemindWithTimeout 写锁等待上限：锁被占超过它即
// 返回 ErrLockTimeout，放弃本次提醒且不消费 reminded（下一回合仍会提醒）。
const stopIntakeCap = 500 * time.Millisecond

// probeTimeout 单次 git 探测硬限：min(单步上限, 剩余预算−写窗预留)。钳到
// ≥1ms——context.WithTimeout 对非正值立即过期；调用方预算门已保证为正，
// 此处只防零值边界。
func probeTimeout(bud *cpBudget) time.Duration {
	d := min(cpHookPlanTimeout, bud.left()-cpWriteReserve)
	if d < time.Millisecond {
		return time.Millisecond
	}
	return d
}

// gapNoteCapped GapNote 加链级等待封顶：GapNote 自带 recover 且只读（只读
// 库句柄+git log），其内部 git 硬限硬编码在 internal/ledger、本包调不了
// ——等待超过 limit 即放弃，返回空（提醒面 fail-open）。放任的 goroutine
// 至多活到那个内部硬限，进程退出一并消亡。
func gapNoteCapped(ledgerDir, cwd, session string, limit time.Duration) string {
	ch := make(chan string, 1)
	go func() { ch <- ledger.GapNote(ledgerDir, cwd, session) }()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case note := <-ch:
		return note
	case <-timer.C:
		return ""
	}
}

// waitStopCheckpoint 机械态落库的预算门与硬封顶（2026-11-26）：
//   - 进入门：剩余预算不足写窗（cpWriteReserve）即整体跳过——不开库、
//     不探测、不抢锁；
//   - 等待硬封顶：OpenExisting/LatestCheckpoint/写事务的 busy 等待在
//     internal/ledger 各带 2000ms 超时，本包限不了时，故机械态在 goroutine
//     内跑，主链最多等 wait（生产=bud.left()），到点放弃等待直接返回。
//
// 返回的 done 在后台机械态结束时关闭（进入门未过=已关闭）：生产调用方
// 不等它（进程随即退出），测试凭它确认后台已收尾再清理临时目录。
// 放弃=丢一条机械态 checkpoint（增值非关键路径，fail-open 铁律），未提交
// 事务由 SQLite 回滚；换来的是 Stop hook 绝不撞注册超时——超时会让 ZCode
// 杀进程丢弃 stdout，双门已写好的 block 输出一并失效。降级行直写 os.Stderr
// ：后台 goroutine 可能仍在写 warn，bytes.Buffer 类 writer 非并发安全。
func waitStopCheckpoint(dataDir, cwd, session string, deps *cpDeps, warn io.Writer, bud *cpBudget, wait time.Duration) (done <-chan struct{}) {
	if bud.left() < cpWriteReserve {
		fmt.Fprintln(os.Stderr, "Stop 探测降级: 机械态预算不足，跳过（fail-open）")
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		recordStopCheckpoint(dataDir, cwd, session, deps, warn, bud)
	}()
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-finished:
	case <-timer.C:
		fmt.Fprintln(os.Stderr, "Stop 探测降级: 机械态超预算，放弃等待（fail-open）")
	}
	return finished
}

// approvalMergeCap 前置门 block 出口追加拍板提醒的等待上限：取数通常几毫秒，
// 上限只为库被写锁占满时不拖垮主提醒（主 block 输出若越过注册超时会被
// ZCode 整条丢弃）。
const approvalMergeCap = 1200 * time.Millisecond

// approvalNudge 前置门已决定 block 时取拍板守卫结论（命中=追加文案）。
// 等待封顶 min(approvalMergeCap, 剩余预算−输出预留)；预算不足或超时返回
// 空（不追加）。后台取数 goroutine 只读，进程退出即消亡。
func approvalNudge(dbPath, sessionID, final string, bud *cpBudget) string {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(dbPath) == "" {
		return ""
	}
	wait := approvalMergeCap
	if l := bud.left() - stopOutputReserve; l < wait {
		wait = l
	}
	if wait < 50*time.Millisecond {
		return ""
	}
	ch := make(chan string, 1)
	go func() {
		blocked, reason := deliveryguard.RunApproval(dbPath, sessionID, final, os.Stderr)
		if blocked {
			ch <- reason
			return
		}
		ch <- ""
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r
	case <-timer.C:
		fmt.Fprintln(os.Stderr, "Stop 探测降级: 拍板提醒取数超时，不追加（fail-open）")
		return ""
	}
}

// head8 sha 前 8 位（dedup 键形态约定；不足原样）。
func head8(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// traceIntakeBlockReason 未落实用户点的续跑文案。
func traceIntakeBlockReason(it *ledger.TraceIntake) string {
	prompt := strings.TrimSpace(it.Prompt)
	if r := []rune(prompt); len(r) > 80 {
		prompt = string(r[:80]) + "…"
	}
	return fmt.Sprintf("【需求-用例追踪】用户新点 #%d 尚未落实：「%s」。请用 `zb trace add-req --from-intake %d` 登记为需求并 `zb trace add-test` 建用例；纯咨询请 `zb trace intake dismiss %d`。收尾动作之后，必须在最后一条消息重新给出面向用户的结论（写在工具调用之前的结论会被界面折叠，用户看不到）。",
		it.ID, prompt, it.ID, it.ID)
}

// writeBlock 输出单行严格两键续跑 JSON（checkpoint.ContinueOutput 形态，
// 禁多余键）；写失败仍恒 0（客户端已断开，绝不让 Stop hook 抛错）。
func writeBlock(stdout io.Writer, reason string) int {
	out, err := json.Marshal(checkpoint.ContinueOutput{
		Decision: checkpoint.DecisionBlock,
		Reason:   reason,
	})
	if err != nil {
		return 0
	}
	if _, err := fmt.Fprintln(stdout, string(out)); err != nil {
		return 0
	}
	return 0
}
