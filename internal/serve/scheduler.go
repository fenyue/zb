// scheduler.go：zb serve 内置每日 analyze 兜底触发（T8）+ ops 定时整理
// 任务调度（T4）+ 增量统计调度（P5）。analyze：到点（本地时区）执行
// analyze.Run，窗口=昨天 00:00 → 执行时刻；Run 幂等（三表 upsert 覆盖），
// 结果摘要记 stderr。
// analyze 失败仅记日志不崩 serve（fail-open：外部定时任务/次日自动重试）。
//
// incr：每 incrInterval 轻查 ZCode 库 MAX(started_at)，有新请求即跑今日
// 窗口增量 analyze（SkipCluster——聚类仍由每日兜底执行，防 WindowCounts
// 窗口键膨胀）。
//
// ops：每分钟 tick 重读数据根 ops/config.json（页面改配置即时生效），
// 遍历任务列表：到点（本地时区 HH:MM）且该任务当日未处理过则触发
// ops.Runner（错过补跑一次；当日该任务已有 runs 记录即跳过，防重试
// 风暴——手动触发不受限；任务维度防重，integrate 已跑不挡 tune）。
// Runner 内部占坑互斥：手动触发与定时撞车由 Running 检查让路，不会
// 并发双跑。
//
// Runner 经函数值注入：生产绑 analyze.Run（真函数），测试绑记录函数
// （验证到点触发与传参）。Spec 支持 "HH:MM" 与 "HH:MM:SS"（秒粒度供
// 测试用“当前时刻+N 秒”的临时 serve 实例验证；生产缺省 08:30）。
package serve

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"zb/internal/analyze"
	"zb/internal/latency"
	"zb/internal/ops"
	"zb/internal/store"
)

// AnalyzeRunner 是 analyze.Run 的同签名间接层（注入点）。
type AnalyzeRunner func(opts analyze.Options) (*analyze.Result, error)

// Scheduler 每日定时 analyze 兜底触发器；Spec 空串 = 禁用。
type Scheduler struct {
	Spec       string           // "HH:MM[:SS]"，本地时区；空串=禁用
	DataDir    string           // analyze Options.DataDir（本 serve 的 --data）
	ZCodeDB    string           // analyze Options.ZCodeDB（缺省路径由 cmd 层解析）
	ClusterMin int              // 入簇阈值（0=analyze 缺省 3）
	Runner     AnalyzeRunner    // 生产=analyze.Run；nil 时调度禁用（防御）
	Store      *store.Store     // 补跑判重（daily_report 有无今日行）用
	Now        func() time.Time // 缺省 time.Now（测试注入）
	Log        *log.Logger      // 缺省 stderr 前缀 "zb scheduler: "

	// OpsRunner 非 nil 时启用 ops 定时整理调度（每分钟 tick 读配置）；
	// 与 Spec 独立（Spec 空串只禁 analyze，不影响 ops）。
	OpsRunner *ops.Runner

	// IncrRunner 非 nil 时启用增量统计调度（incrInterval 一查 ZCode 库
	// MAX(started_at)，变化即跑今日窗口 analyze——SkipCluster 模式）；
	// nil 时增量禁用（防御，同 Runner）。生产绑 analyze.Run。
	IncrRunner AnalyzeRunner

	// lastMaxStarted 是上一轮增量检测的 model_usage MAX(started_at)。
	// 仅 incrLoop goroutine 内串行读写（tick 内同步执行，无并发）。
	lastMaxStarted int64

	// latStore 是耗时明细库（zkb-latency.db）懒打开缓存：首个成功 incr
	// tick 打开进程级复用；仅 incrLoop goroutine 内串行读写（同
	// lastMaxStarted），随该 goroutine 退出时关闭（见 Start）。
	latStore *store.LatencyStore

	// lastLatRetainDay 是耗时明细库保留期清理的当日日期串时间门
	// （"2006-01-02"）：同日只跑一次。仅 incrLoop goroutine 内串行读写
	// （同 latStore）。
	lastLatRetainDay string

	// lastLatFullDay 是耗时明细库每日全窗重拉的进程内当日日期串时间门
	// （"2006-01-02"）：与落盘去重状态（latency.FullSyncDaily 自管）双保险
	// ——落盘失败（只读目录/文件被占用）时防同一进程逐 tick 重放全量。仅
	// incrLoop goroutine 内串行读写（同 lastLatRetainDay）。
	lastLatFullDay string

	// panicCool 是任务 panic 兜底后的冷却表（lane → 冷却截止时刻，见
	// guarded）。与上面「单 goroutine 读写」的字段不同：各 lane goroutine
	// 并发读写（ops lane 还按任务名分键），panicMu 保护。
	panicMu   sync.Mutex
	panicCool map[string]time.Time

	wg sync.WaitGroup // loop goroutine 的 join 句柄（stop 等它退出后才返回）
}

const (
	// incrInterval 是增量统计的变化检测间隔。5min >> 单次增量 analyze
	// 耗时，tick 内同步执行即天然防重入（下一 tick 前本轮必已结束）。
	incrInterval = 5 * time.Minute

	// panicCooldown 是任务 panic 兜底后的同 lane 冷却时长：确定性 panic 若
	// 逐 tick 重试会刷屏（ops lane 每分钟一份堆栈）；冷却期满自动重试，
	// 瞬时 panic 最多延迟一个冷却期。任务成功即清除该 lane 冷却。
	panicCooldown = time.Hour

	// maxPanicStackBytes 是 panic 堆栈日志截断上限（防失控递归刷爆 stderr；
	// internal/mcp 先例 2KB 偏摘要在意请求帧，调度任务低频放宽到 16KB
	// 以保留任务帧）。
	maxPanicStackBytes = 16 << 10
)

func (sch *Scheduler) now() time.Time {
	if sch.Now != nil {
		return sch.Now()
	}
	return time.Now()
}

func (sch *Scheduler) logger() *log.Logger {
	if sch.Log == nil {
		return log.New(os.Stderr, "zb scheduler: ", log.LstdFlags)
	}
	return sch.Log
}

// ParseSchedule 解析 "HH:MM[:SS]"（时刻，无日期；时/分/秒允许单位数）。
// 范围校验 fail-fast：h∈[0,23]、m/s∈[0,59]。空串在此报错（禁用语义由
// 调用方在解析前判断）。
func ParseSchedule(spec string) (h, m, s int, err error) {
	parts := strings.Split(spec, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, 0, 0, fmt.Errorf("schedule %q 应为 HH:MM 或 HH:MM:SS", spec)
	}
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("schedule %q 第 %d 段 %q 非数字", spec, i+1, p)
		}
		nums[i] = n
	}
	h, m = nums[0], nums[1]
	if len(nums) == 3 {
		s = nums[2]
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || s < 0 || s > 59 {
		return 0, 0, 0, fmt.Errorf("schedule %q 超出时刻范围（时 0-23/分秒 0-59）", spec)
	}
	return h, m, s, nil
}

// NextFire 返回严格晚于 now 的下一个 (h:m:s) 时刻（沿用 now 的时区；
// 当日已过/恰好等于 now → 次日同时刻；跨日/跨月由 AddDate 归一化）。
func NextFire(now time.Time, h, m, s int) time.Time {
	fire := time.Date(now.Year(), now.Month(), now.Day(), h, m, s, 0, now.Location())
	if !fire.After(now) {
		fire = fire.AddDate(0, 0, 1)
	}
	return fire
}

// Start 启动调度 goroutine，返回幂等停止函数（serve 退出时调用）。
// Spec 空串=analyze 禁用（ops 调度不受影响）；Spec/Runner 非法只记日志
// 即跳过 analyze（fail-open，serve 不受影响）。启动即补跑：已过今日触发点
// 且 daily_report 无今日行（如笔记本睡眠后中午才拉起 serve）→ 立即执行
// 一次，窗口同样是昨天 00:00 → 执行时刻。
//
// stop 是 join 语义：close(stopC) 后等 loop goroutine 真正退出——正在跑的
// analyze/ops 做完才返回，serve 随后关库时不会撕裂进行中的写（终验 P2-4）。
func (sch *Scheduler) Start() (stop func()) {
	stopC := make(chan struct{})
	var once sync.Once
	closeOnly := func() { once.Do(func() { close(stopC) }) }
	if sch == nil {
		return closeOnly // 禁用分支：不派 goroutine，无需 join（sch 可能为 nil）
	}
	stop = func() {
		closeOnly()
		sch.wg.Wait()
	}
	if sch.Spec != "" {
		h, m, s, err := ParseSchedule(sch.Spec)
		if err != nil {
			sch.logger().Printf("schedule %q 非法，调度禁用: %v", sch.Spec, err)
		} else if sch.Runner == nil {
			sch.logger().Print("Runner 未配置，调度禁用")
		} else {
			sch.goLane("analyze", func() { sch.loop(h, m, s, stopC) })
		}
	}
	if sch.OpsRunner != nil {
		sch.goLane("ops", func() { sch.opsLoop(stopC) })
	}
	if sch.IncrRunner != nil {
		sch.goLane("incr", func() {
			defer sch.CloseLatency() // latStore 仅本 goroutine 使用，退出即关
			sch.incrLoop(stopC)
		})
	}
	return stop
}

// goLane 起一个调度 goroutine：wg 计数 + goroutine 入口 panic 兜底（最后
// 防线）。调度 goroutine 无 recover 时任务内 panic 会终结整个 serve 进程
// （MCP 与 HTTP 同死），违背「调度失败不影响 serve」。任务体内的 panic 已
// 由 guarded 就地收敛（loop 存活）；能走到本兜底的只有 loop 基础设施自身
// 的 panic——兜底后该 lane 停止直至 serve 重启，进程与 MCP/HTTP 不受影响，
// wg.Done 仍执行保证 stop() 的 join 不挂死。
func (sch *Scheduler) goLane(lane string, fn func()) {
	sch.wg.Add(1)
	go func() {
		defer sch.wg.Done() // 先注册后执行：panic 兜底之后仍 Done
		defer func() {
			if r := recover(); r != nil {
				sch.logPanic("调度 goroutine "+lane+" panic 已兜底（该 lane 停止，直至 serve 重启）", r)
			}
		}()
		fn()
	}()
}

// guarded 执行一个调度任务并兜底其 panic：只记日志（任务名+堆栈）不外抛，
// 所在 loop 照常进入下一 tick/下一任务；error 路径的 fail-open 行为不变。
// 冷却见 panicCooldown；fn 正常返回即清除该 lane 冷却。
func (sch *Scheduler) guarded(lane string, fn func()) {
	if sch.cooling(lane) {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			sch.setCool(lane, sch.now().Add(panicCooldown))
			sch.logPanic("调度任务 "+lane+" panic 已兜底（serve 不受影响）", r)
		}
	}()
	fn()
	sch.setCool(lane, time.Time{})
}

// cooling/setCool 是 panic 冷却表的读写（panicMu 保护；until 零值=清除）。
func (sch *Scheduler) cooling(lane string) bool {
	sch.panicMu.Lock()
	defer sch.panicMu.Unlock()
	until, ok := sch.panicCool[lane]
	return ok && sch.now().Before(until)
}

func (sch *Scheduler) setCool(lane string, until time.Time) {
	sch.panicMu.Lock()
	defer sch.panicMu.Unlock()
	if until.IsZero() {
		delete(sch.panicCool, lane)
		return
	}
	if sch.panicCool == nil {
		sch.panicCool = map[string]time.Time{}
	}
	sch.panicCool[lane] = until
}

// logPanic 记录一次已兜底的 panic：what 含任务/lane 名，堆栈截断到
// maxPanicStackBytes。
func (sch *Scheduler) logPanic(what string, r any) {
	stack := debug.Stack()
	if len(stack) > maxPanicStackBytes {
		stack = stack[:maxPanicStackBytes]
	}
	sch.logger().Printf("%s: %v\n%s", what, r, stack)
}

func (sch *Scheduler) loop(h, m, s int, stopC <-chan struct{}) {
	now := sch.now()
	todayFire := time.Date(now.Year(), now.Month(), now.Day(), h, m, s, 0, now.Location())
	if now.After(todayFire) && !sch.hasTodayReport(now) {
		sch.logger().Printf("错过今日触发点 %s（当前 %s）且今日无日报，补跑一次",
			todayFire.Format("15:04:05"), now.Format("15:04:05"))
		sch.runOnce(now)
	}
	for {
		fire := NextFire(sch.now(), h, m, s)
		timer := time.NewTimer(time.Until(fire))
		select {
		case <-timer.C:
			sch.runOnce(fire)
		case <-stopC:
			timer.Stop()
			return
		}
	}
}

// hasTodayReport 查 daily_report 有无今日行（补跑判重）。读库失败按
// “未跑过”处理——宁可重跑（Run 幂等）不可漏跑。
func (sch *Scheduler) hasTodayReport(now time.Time) bool {
	if sch.Store == nil {
		return false
	}
	_, ok, err := sch.Store.ReadDailyReport(now.Format("2006-01-02"))
	if err != nil {
		sch.logger().Printf("读 daily_report 失败（按未跑处理）: %v", err)
		return false
	}
	return ok
}

// runOnce 执行一次 analyze：窗口=昨天 00:00 → fire（本地时区）。任务体
// （runAnalyze）经 guarded 兜底 panic——兜底后 loop 照常等下一个触发点。
func (sch *Scheduler) runOnce(fire time.Time) {
	sch.guarded("analyze", func() { sch.runAnalyze(fire) })
}

func (sch *Scheduler) runAnalyze(fire time.Time) {
	since := time.Date(fire.Year(), fire.Month(), fire.Day(), 0, 0, 0, 0, fire.Location()).
		AddDate(0, 0, -1)
	res, err := sch.Runner(analyze.Options{
		Since: since, Until: fire,
		ZCodeDB: sch.ZCodeDB, DataDir: sch.DataDir, ClusterMin: sch.ClusterMin,
	})
	if err != nil {
		// fail-open：只记日志，serve 继续；外部定时任务/次日触发会重试。
		sch.logger().Printf("analyze 失败（不影响 serve）: %v", err)
		return
	}
	sch.logger().Printf(
		"analyze 完成 窗口 %s：会话 %d（子代理 %d）main in/out %d/%d sub in/out %d/%d cache_read %d 工具错误 %d",
		res.Window, res.SessionsTotal, res.SubagentSessions,
		res.Tokens.MainIn, res.Tokens.MainOut, res.Tokens.SubIn, res.Tokens.SubOut,
		res.Tokens.CacheRead, res.ToolErrorsTotal)
}

// ---- ops 定时整理调度（T4）----

// opsLoop 每分钟 tick（配置即时生效：每次重读 ops/config.json）。
// tick 间隔只影响生效延迟，不参与判定（到点判定全在 opsTick 内），故
// 用常量间隔不在测试覆盖范围（时序噪声），逻辑单测走 opsTick 直调。
func (sch *Scheduler) opsLoop(stopC <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			sch.opsTick()
		case <-stopC:
			return
		}
	}
}

// opsTick 执行一次 ops 到点判定与触发：遍历 config tasks，对每个 enabled
// 且 due 且当日未跑的任务串行触发（同一 tick 多任务 due 挨个跑——Run 同步
// 返回后占坑已复位，不会自相 conflict；真并发互斥由 Runner 单坑兜底）。
// 任务维度防重（领域致命项 4：integrate 已跑不挡 tune）。任何失败只记
// 日志（fail-open）。
func (sch *Scheduler) opsTick() {
	now := sch.now()
	cfg, err := ops.LoadConfig(sch.OpsRunner.Dirs)
	if err != nil {
		sch.logger().Printf("ops: 读配置失败（跳过本轮）: %v", err)
		return
	}
	if sch.OpsRunner.Running() {
		return // 手动触发正在跑（占坑互斥让路；跑完当日记录由其落下）
	}
	today := now.Format("2006-01-02")
	for _, tc := range cfg.Tasks {
		if !tc.Enabled {
			continue // 页面关闭=完全不触发（不记 blocked——避免关着还每天写记录）
		}
		h, m, _, err := ParseSchedule(tc.Time)
		if err != nil {
			sch.logger().Printf("ops: 任务 %s 配置时刻 %q 非法（跳过该任务）: %v", tc.Name, tc.Time, err)
			continue
		}
		if !opsDue(now, h, m) {
			continue // 未到点
		}
		if ops.HasRunOnDate(sch.OpsRunner.Dirs, tc.Name, today) {
			continue // 该任务当日已处理（success/blocked/failed/timeout 均算，防重试风暴）
		}
		// RunCtx=serve 注入的生命周期 ctx：当前确定性引擎 Run 实参忽略
		// （纯本地 IO 不接受取消，签名保留兼容），仅 RunImpl 的 agent HTTP
		// 请求受它约束；未注入时=Background，测试兼容。
		// 单任务 panic 就地兜底：同 tick 的后续任务与本 lane 的后续 tick 不
		// 受牵连（Runner.Run 的占坑复位走 defer，panic 展开时已释放）。
		sch.guarded("ops:"+tc.Name, func() {
			rec := sch.OpsRunner.Run(sch.OpsRunner.RunCtx(), tc.Name, false)
			sch.logger().Printf("ops %s 任务完成: date=%s status=%s exit=%d in/out=%d/%d note=%q",
				tc.Name, rec.Date, rec.Status, rec.Exit, rec.In, rec.Out, rec.Note)
		})
	}
}

// opsDue 判定 now 是否已到/过当日 (h:m) 触发点（错过视为到点——补跑由
// 当日防重兜底，只补一次）。纯函数（测试直调）。
func opsDue(now time.Time, h, m int) bool {
	fire := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, now.Location())
	return !now.Before(fire)
}

// ---- 增量统计调度（P5）----

// incrLoop 每 incrInterval tick 一次变化检测（仿 opsLoop；间隔不参与判定
// 语义，逻辑单测走 incrTick 直调）。
func (sch *Scheduler) incrLoop(stopC <-chan struct{}) {
	ticker := time.NewTicker(incrInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			sch.incrTick()
		case <-stopC:
			return
		}
	}
}

// incrTick 执行一次增量变化检测：mode=ro 轻查 model_usage MAX(started_at)
// （ZCode 库字段复用），与上一轮比较——变化（或首次非零）即跑今日窗口
// 增量 analyze（SkipCluster=true，三表 upsert 幂等）。任何失败只记日志
// （fail-open，serve 不受影响）；空库（NULL/0）不触发。
func (sch *Scheduler) incrTick() {
	max, err := sch.maxStartedAt()
	if err != nil {
		sch.logger().Printf("incr: 读 MAX(started_at) 失败（跳过本轮）: %v", err)
		return
	}
	if max <= 0 { // 空库（NULL 归零）：无数据可增量
		return
	}
	if max == sch.lastMaxStarted { // 无新请求：不重跑
		return
	}
	sch.guarded("incr", func() { sch.incrRun(max) })
}

// incrRun 是增量 tick 的任务体：今日窗口增量 analyze → 耗时明细库同步
// （增量+每日一次全窗重拉）→ 保留期清理。panic 由 guarded 兜底；analyze
// 失败时游标不置位（下一轮读到同一 max 仍会重试，与日志声明一致）。
func (sch *Scheduler) incrRun(max int64) {
	now := sch.now()
	since := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if !since.Before(now) { // 恰在 00:00 边界：零长度窗口非法，留给下一轮
		return
	}
	res, err := sch.IncrRunner(analyze.Options{
		Since: since, Until: now,
		ZCodeDB: sch.ZCodeDB, DataDir: sch.DataDir, ClusterMin: sch.ClusterMin,
		SkipCluster: true, // 聚类交每日兜底 runOnce（防 WindowCounts 膨胀）
	})
	if err != nil {
		// 游标未置位：下一轮读到同一 max 仍会重试（与日志声明一致）
		sch.logger().Printf("incr: 增量 analyze 失败（不影响 serve，下轮重试）: %v", err)
		return
	}
	sch.lastMaxStarted = max
	sch.logger().Printf(
		"incr: 增量 analyze 完成 窗口 %s：会话 %d（子代理 %d）main in/out %d/%d sub in/out %d/%d cache_read %d 工具错误 %d",
		res.Window, res.SessionsTotal, res.SubagentSessions,
		res.Tokens.MainIn, res.Tokens.MainOut, res.Tokens.SubIn, res.Tokens.SubOut,
		res.Tokens.CacheRead, res.ToolErrorsTotal)
	sch.syncLatency()
	sch.latencyFullSync()
}

// latencyFullSync 是耗时明细库的每日一次全窗重拉（增量漏行根治）：增量按
// started_at 水位减回退窗拉取，而 ZCode 用量行在回合完成时才插入——长
// 回合（实测中位 51min/最长 291min）的 started_at 早于被其他会话推进的
// 水位，永久漏掉（实测 turn 缺 5.8%）。全窗重拉=三表现存全部行 INSERT OR
// REPLACE（幂等）。两级按日去重：进程内时间门 lastLatFullDay（防落盘状态
// 写失败时同进程逐 tick 重放）+ latency.FullSyncDaily 自管的落盘状态
// （进程重启/leader 切换同日不重复，跨天再跑）。失败 fail-open 只记
// 日志，不影响 5 分钟增量主链。
func (sch *Scheduler) latencyFullSync() {
	now := sch.now()
	day := now.Format("2006-01-02")
	if day == sch.lastLatFullDay {
		return // 时间门：同日（本进程）已跑
	}
	full, ran := latency.FullSyncDaily(sch.ZCodeDB, sch.DataDir, sch.latStore, now)
	if !ran {
		return // 同日已跑（落盘状态）/未完成（退避 1 小时后重试）：日志由 latency 包记
	}
	sch.lastLatFullDay = day
	sch.logger().Printf("latency: 每日全窗重拉完成 turns=%d models=%d tools=%d",
		full.Turns, full.Models, full.Tools)
}

// syncLatency 在增量 analyze 成功后追加耗时明细库同步（M1）。fail-open：
// 打开/同步失败只记日志，不影响 incr 主链；latStore 懒打开进程级缓存，
// 失败本 tick 跳过、下一 tick 重试。
func (sch *Scheduler) syncLatency() {
	if sch.latStore == nil {
		ls, err := store.OpenLatency(sch.DataDir)
		if err != nil {
			sch.logger().Printf("latency: 打开耗时明细库失败（本 tick 跳过）: %v", err)
			return
		}
		sch.latStore = ls
	}
	stats, err := latency.SyncAll(sch.ZCodeDB, sch.DataDir, sch.latStore)
	if err != nil {
		sch.logger().Printf("latency: 同步失败（不影响 serve，下轮重试）: %v", err)
		return
	}
	sch.latencyRetention()
	if stats.Turns == 0 && stats.Models == 0 && stats.Tools == 0 {
		return // 幂等空窗全 0：静默（5min 一条完成日志是噪声），有数据才 log
	}
	sch.logger().Printf("latency: 同步完成 turns=%d models=%d tools=%d",
		stats.Turns, stats.Models, stats.Tools)
}

// latencyRetention 每日一次的耗时明细库保留期清理：先把 cutoff 前将删
// 行月度聚合进 lat_monthly（提案 #4：明细滚动删+月度聚合长存），再 DELETE
// 三表 started_at < cutoff（毫秒口径，对齐 latency watermark 语义），删除
// >0 时 wal_checkpoint(TRUNCATE) 回收空间（见 store.ApplyRetention）。
// 保留天数=ops config lat_retention_days（<=0/缺省=DefaultLatRetentionDays
// =180；2026-11-16 提案 #4 起 365→180，长期口径由聚合表承接）——每轮现读
// LoadConfig（每日一次文件读轻量；刻意不在 incrLoop goroutine 外共享状态）。
// 时间门=进程内当日日期串（5min ticker 下同日不重复跑）；失败不置位，
// 下一 tick 重试（与 incr 游标语义一致）。fail-open：失败只记日志，
// 不影响 serve。
func (sch *Scheduler) latencyRetention() {
	if sch.latStore == nil {
		return
	}
	now := sch.now()
	day := now.Format("2006-01-02")
	if day == sch.lastLatRetainDay {
		return // 时间门：同日已跑，不重复删除
	}
	retainDays := ops.DefaultLatRetentionDays
	// ops 根=<data 父目录>/ops（审计 P1 2026-11-24：旧代码 NewDirs(DataDir)
	// 读到 <data>/ops/config.json=恒不存在→lat_retention_days 配置静默失效
	// 恒 180）。OpsRunner 未装配时（部分测试直构 Scheduler）回落 DataDir
	// 推导，保 nil 安全。
	dirs := ops.NewDirs(sch.DataDir)
	if sch.OpsRunner != nil {
		dirs = sch.OpsRunner.Dirs
	}
	if cfg, err := ops.LoadConfig(dirs); err != nil {
		// LoadConfig err 时已返回 DefaultConfig，但显式回落本地缺省更稳
		sch.logger().Printf("latency: 读 ops 配置失败（用缺省保留 %d 天）: %v", retainDays, err)
	} else {
		retainDays = cfg.LatRetentionWindow()
	}
	cutoff := now.AddDate(0, 0, -retainDays).UnixMilli()
	deleted, aggregated, err := sch.latStore.ApplyRetention(cutoff, nil)
	if err != nil {
		sch.logger().Printf("latency: 保留期清理失败（下轮重试）: %v", err)
		return
	}
	sch.lastLatRetainDay = day
	if deleted > 0 {
		sch.logger().Printf("latency: 保留期清理完成 删除 %d 行 / 聚合 %d 月组（保留 %d 天，cutoff %s）",
			deleted, aggregated, retainDays, time.UnixMilli(cutoff).Format("2006-01-02"))
	}
}

// CloseLatency 关闭并置空懒打开的耗时明细库句柄（幂等，nil 安全）。
// incrLoop goroutine 退出 defer 与测试直调 incrTick 后的 t.Cleanup 共用
// 此入口——测试不走 Start 时没有 goroutine defer，缺它则句柄泄漏致
// Windows TempDir 清理失败。
func (sch *Scheduler) CloseLatency() {
	if sch.latStore != nil {
		sch.latStore.Close()
		sch.latStore = nil
	}
}

// maxStartedAt 轻查 ZCode 库请求水位（mode=ro；NULL/负值归 0）。
func (sch *Scheduler) maxStartedAt() (int64, error) {
	db, err := sql.Open("sqlite", analyze.RoDSN(sch.ZCodeDB))
	if err != nil {
		return 0, fmt.Errorf("打开 ZCode db %s: %w", sch.ZCodeDB, err)
	}
	defer db.Close()
	var v sql.NullInt64
	if err := db.QueryRow(`SELECT MAX(started_at) FROM model_usage`).Scan(&v); err != nil {
		return 0, fmt.Errorf("查 MAX(started_at): %w", err)
	}
	if !v.Valid || v.Int64 < 0 {
		return 0, nil
	}
	return v.Int64, nil
}
