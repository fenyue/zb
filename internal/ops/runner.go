// runner.go：定时整理任务的触发链（确定性引擎，进程内零 node 零模型）。
// 步骤：前置检查（enabled，否则记 blocked——api_key 不再是前置：integrate/
// tune 确定性引擎零 key）→ ops-export 增量导出（保留）→ 进程内确定性引擎
// （tune=RunTuneDeterministic 建议+报告；integrate=RunIntegrateDeterministic
// candidate 粗筛+报告）→ 验证报告产物 → 追加 runs.jsonl → 成功则更新
// state.last_success 游标 → integrate 收尾 tmp 清理+guardBump。
// impl（采纳即实现，D2c）走 RunImpl：进程内 Go agent loop（internal/agent），
// 唯一保留模型调用的场景。exec node zcode.cjs 路径已整体退役（2026-09-14）。
// 全程 fail-open：任何失败只记 runs 记录，绝不影响 serve。
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"zb/internal/agent"
	"zb/internal/store"
)

// DefaultTimeout 是 impl agent 单轮预算（30min：长实现任务+网络往返）。
// 确定性引擎（integrate/tune）纯本地 IO，不受此约束。
const DefaultTimeout = 30 * time.Minute

// zbRepoRel 是 zb 源码目录相对盘符根的缺省布局约定。
const zbRepoRel = "code/zb"

// EnvRepoDir 是 zb 源码目录的 env 覆盖名（优先级：显式 config > env > 盘扫）。
const EnvRepoDir = "ZB_REPO_DIR"

// driveRoots 列出扫描盘符根（D:..Z: 字母序，与 --data 缺省解析同口径；
// 系统盘 C 与保留盘 A/B 不扫）。盘符必须带分隔符（"F:/"）：裸 "F:" 经
// Join 拼出的是盘符相对路径（相对该盘当前目录），语义随 cwd 漂移。
func driveRoots() []string {
	roots := make([]string, 0, 23)
	for c := 'D'; c <= 'Z'; c++ {
		roots = append(roots, string(c)+":/")
	}
	return roots
}

// isRepoDir 判定 zb 源码目录（go.mod+AGENTS.md 同时在——防同名空目录误命中）。
func isRepoDir(p string) bool {
	for _, m := range []string{"go.mod", "AGENTS.md"} {
		if _, err := os.Stat(filepath.Join(p, m)); err != nil {
			return false
		}
	}
	return true
}

// scanRepoRoot 在给定根列表下按序找 <root>/code/zb。roots 参数化
// （单测注入假根，不打真盘）；找不到返回空串。
func scanRepoRoot(roots []string) string {
	for _, root := range roots {
		p := filepath.Join(root, filepath.FromSlash(zbRepoRel))
		if isRepoDir(p) {
			return p
		}
	}
	return ""
}

// DetectRepoDir 解析 zb 源码目录：显式 config > env ZB_REPO_DIR > 当前目录
// （含 go.mod+AGENTS.md）> 盘符扫描。找不到返回空串（调用方在 prompt 中降级
// 授权，绝不扩大）。
func DetectRepoDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv(EnvRepoDir); v != "" {
		return v
	}
	if cwd, err := os.Getwd(); err == nil && isRepoDir(cwd) {
		return cwd
	}
	return scanRepoRoot(driveRoots())
}

// tuneClauses 组装 impl 共用的授权段（agents/skills/global/zkb）。
// 文本与历史 tune/integrate prompt 一字不差（红线不因确定性化漂移）；
// 空路径=降级跳过声明（探测失败只收窄授权）。
func tuneClauses(agentsDir, skillsDir, globalAgents, zkbDataDir string) (agents, skills, global, zkb string) {
	agents = fmt.Sprintf("允许修改 %s 下的代理定义文件（.md：增删规则/职责行/frontmatter）。", agentsDir)
	if agentsDir == "" {
		agents = "未定位 agents 目录，跳过代理定义文件的修改。"
	}
	skills = fmt.Sprintf("允许修改 %s 下各 skill 的 SKILL.md（措辞/触发描述调整）。", skillsDir)
	if skillsDir == "" {
		skills = "未定位 skills 目录，跳过 SKILL.md 的修改。"
	}
	global = fmt.Sprintf("禁止修改用户全局 %s——只准在报告\"建议段\"给出可直接\n   粘贴的文案，不得写入该文件。", globalAgents)
	if globalAgents == "" {
		global = "禁止修改任何用户全局 AGENTS.md——只准在报告\"建议段\"给建议文案。"
	}
	zkb = fmt.Sprintf("zkb 数据目录 %s 下的双库与 changelog 只读，禁止任何写入\n   （本任务无写库动作，不使用 zb CLI 写命令）。", zkbDataDir)
	if zkbDataDir == "" {
		zkb = "zkb 数据目录未注入：跳过一切涉及 zkb 库的操作。"
	}
	return agents, skills, global, zkb
}

// sourceClause 是允许改 zb 源码的授权段（历史 integrate prompt 文本一字
// 不差：git 基线+go build 验证+构建失败回滚+禁杀进程）——impl 任务复用
// （实现建议可能需要动源码；D2c 授权边界与 integrate 同源）。
func sourceClause(repoDir string) string {
	if repoDir == "" {
		return "未定位 zb 源码目录，跳过涉及源码的修改（优化点只写建议，不动源码）。"
	}
	return fmt.Sprintf("允许修改 zb 源码（%s）：改动前先 git 提交基线再动手；\n   改后必须 go build ./... 验证，构建失败必须回滚（git checkout）；\n   可运行 scripts/deploy.cmd 部署新版（禁止杀/重启任何进程——重启后\n   自然生效）。", repoDir)
}

// promptImpl 组装 impl 任务（建议实现员，D2c 采纳即自动实现）的系统级
// prompt。授权/红线与 tune/integrate 同源：agents/skills/zkb 段复用
// tuneClauses（一字不差）；global 段按 impl 产出形态适配（建议文案进
// 终态 reason 字段而非 HTML 报告——授权边界不放松，仍禁改全局文件）；
// zb 源码段复用 sourceClause（integrate 文本）；快照恢复/禁杀进程原文。
// pendingIDs 是本轮启动时的待办快照（链式补拉每轮重读状态文件重建——
// 窗口期新采纳自然进下一轮；仍要求 agent 以磁盘最新为准）。值结构契约：
// 终态 {status,reason,ts}（与 suggest.go 状态文件同构）。
func promptImpl(today, statusPath, suggestPath string, pendingIDs []string, agentsDir, skillsDir, backupDir, repoDir, globalAgents, zkbDataDir string) string {
	agentsClause, skillsClause, _, zkbClause := tuneClauses(agentsDir, skillsDir, globalAgents, zkbDataDir)
	// global 段适配（reviewer 2-4）：建议文案载体由「报告建议段」改为终态
	// reason 字段；禁改全局文件的授权边界一字不放松。
	globalClause := fmt.Sprintf("禁止修改用户全局 %s——对全局 AGENTS.md 的建议（如有）以状态回写的\n   reason 字段给出可直接粘贴的文案，不得写入该文件，也不得\n   产出报告文件。", globalAgents)
	if globalAgents == "" {
		globalClause = "禁止修改任何用户全局 AGENTS.md——建议（如有）以状态回写的 reason 字段给出。"
	}
	pending := "（空——以磁盘状态文件实读为准）"
	if len(pendingIDs) > 0 {
		pending = strings.Join(pendingIDs, "、") + "（快照；执行中仍以磁盘最新状态文件为准）"
	}
	return fmt.Sprintf(`你是「建议实现员」，逐条实现已采纳的调优建议并回写终态。今天日期：%s。

【输入】（均为磁盘文件，跑前重读）
- 状态文件 %s：{"<id>":{"status":...,"reason":...,"ts":...}}（旧格式值
  为纯字符串，同义；含历史终态）。
- 建议内容文件 %s：items[] 含 id/title/level/category/evidence/suggestion。
- 本轮待办 id：%s

【任务】（清积压：一次拉起吃掉全部待办，不止触发本次的那一条）
1. 重读状态文件，取全部 status=accepted 且无终态（非 implemented/
   skipped）的 id；无待办=直接成功退出，不做任何修改；
2. 对每条：从建议内容文件读对应条目 → 评估——授权范围内且值得实现
   的实现之；不需要/超授权的跳过并给一句话理由；
3. 每条处理完立即回写终态：写终态前重读磁盘上的状态文件，以磁盘
   最新内容为基底只改本条 id 的条目后整文件原子写（临时文件+改名）
   ——{"<id>":{"status":"implemented" 或 "skipped","reason":"改动摘要
   或跳过理由","ts":"完成时刻"}}；禁止改 proposed/ignored/已终态条目。

【产出纪律】禁止产出 HTML 报告（轻量任务：产出=状态文件终态与必要的
定义/源码改动本身）。

【授权与红线】（与 tune/integrate 任务同源）
4. %s
5. %s
6. %s
7. %s
8. %s
9. 禁止杀/重启任何进程。
10. agents/skills 定义改动可从本次快照 %s 恢复（exec 前代码级备份；回滚=按相对路径
   覆盖回去）。
11. 轮次预算：在 %d 轮以内完成全部工作并回写全部终态（优先保产出，
   宁可裁剪实现深度）。`,
		today, statusPath, suggestPath, pending,
		agentsClause, skillsClause, sourceClause(repoDir), globalClause, zkbClause,
		backupDir, DefaultMaxTurns)
}

// Runner 是整理任务执行器（并发防护：Running 占坑，手动触发与定时撞车
// 由 TryRun 互斥）。零值不可用，经 NewRunner 构造。
type Runner struct {
	Dirs    Dirs
	ZCodeDB string // 真 ZCode db（mode=ro：ops-export 数据源）
	// IndexDB 是 zkb-index.db 路径（统计快照与 candidate 数据源，只读）。
	// 三处消费：RunExport statistics/candidates 节、integrate 引擎
	// （DataDir=所在目录，空串=引擎 fail-closed 记 failed）、impl agent
	// guard 数据根推导（空串=bash 全拒 fail-closed）。serve 组装时注入
	//（--data 目录下），手动 ops-export 可选。
	IndexDB string
	Now     func() time.Time
	Timeout time.Duration // 缺省 DefaultTimeout（impl agent 单轮预算）
	Log     *log.Logger
	// AgentsDir/SkillsDir 覆盖 agents/skills 定义目录解析（空=home 推导：
	// ~/.zcode/agents 与 ~/.agents/skills）。测试注入假根（零真实环境）；
	// tune 引擎判重扫描、impl 授权段/写沙箱与采纳路由确定性应用共用。
	AgentsDir string
	SkillsDir string

	mu       sync.Mutex
	running  bool
	startCtx context.Context // serve 生命周期 ctx（SetStartCtx 注入；nil=Background）
}

// NewRunner 构造生产 Runner。
func NewRunner(dirs Dirs, zcodeDB string) *Runner {
	return &Runner{Dirs: dirs, ZCodeDB: zcodeDB, Now: time.Now, Timeout: DefaultTimeout}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) logger() *log.Logger {
	if r.Log == nil {
		return log.New(os.Stderr, "zb ops: ", log.LstdFlags)
	}
	return r.Log
}

func (r *Runner) timeout() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return DefaultTimeout
}

// resolveDefsDirs 解析用户级定义目录（覆盖字段 > home 推导；home 不可达=
// 对应值为空串）。空串语义：无该目录=无修改授权（prompt 降级为跳过声明、
// tune 快照跳过该树）；非空但不可达才是失败（快照 fail-closed 报错）。
func (r *Runner) resolveDefsDirs() (agents, skills, globalAgents string) {
	var home string
	if h, err := os.UserHomeDir(); err != nil {
		r.logger().Printf("定位 home 失败（定义目录授权段降级）: %v", err)
	} else {
		home = h
	}
	if r.AgentsDir != "" {
		agents = r.AgentsDir
	} else if home != "" {
		agents = filepath.Join(home, ".zcode", "agents")
	}
	if r.SkillsDir != "" {
		skills = r.SkillsDir
	} else if home != "" {
		skills = filepath.Join(home, ".agents", "skills")
	}
	if home != "" {
		globalAgents = filepath.Join(home, ".zcode", "AGENTS.md")
	}
	return agents, skills, globalAgents
}

// DefsDirs 是 resolveDefsDirs 的导出版（httpapi 采纳路由的 agent-rule
// 确定性应用与 impl 授权共用同一解析——两处目录口径绝不漂移）。
func (r *Runner) DefsDirs() (agents, skills, globalAgents string) {
	return r.resolveDefsDirs()
}

// Running 报告是否有一次整理正在执行（API 手动触发 409 依据）。
func (r *Runner) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

// runCandReview 对 pending candidate 跑自动审核（candreview.go 两段流水），
// 返回 runs note 摘要（空=无候选可审）。结果 JSON 落 workdir 供 /kb 溯源
// （报告 HTML 展示留作后续迭代）。fail-open：任何失败只产 note，不影响
// tune success 判定；secret 读失败按模型面未配置处理。
func (r *Runner) runCandReview(cfg Config, now time.Time) string {
	s, err := store.Open(filepath.Dir(r.IndexDB))
	if err != nil {
		r.logger().Printf("cand-review: 开库失败: %v", err)
		return "cand-review: 开库失败"
	}
	defer s.Close()
	sec, serr := LoadSecret(r.Dirs)
	if serr != nil {
		r.logger().Printf("cand-review: 读 secret 失败（按模型未配置处理）: %v", serr)
	}
	res, err := ReviewCandidates(CandReviewConfig{
		Store: s, Model: cfg.Model, BaseURL: cfg.BaseURL, APIKey: sec.APIKey, Now: now,
	})
	if err != nil {
		r.logger().Printf("cand-review: %v", err)
		return "cand-review: " + err.Error()
	}
	if len(res.Details) == 0 {
		return ""
	}
	note := fmt.Sprintf("cand-review: promoted=%d dismissed=%d manual=%d",
		len(res.Promoted), len(res.Dismissed), len(res.Manual))
	if cfg.Model == "" || cfg.BaseURL == "" || sec.APIKey == "" {
		note += fmt.Sprintf("（模型未配置，%d 条留人工）", len(res.Manual))
	}
	if out, merr := json.Marshal(res); merr != nil {
		r.logger().Printf("cand-review 结果序列化失败: %v", merr)
	} else if werr := atomicWrite(filepath.Join(r.Dirs.WorkDir,
		"tune-candreview-"+now.Format("2006-01-02")+".json"), out, 0o644); werr != nil {
		r.logger().Printf("cand-review 结果落盘失败: %v", werr)
	}
	r.logger().Printf("%s", note)
	return note
}

// SetStartCtx 注入 serve 生命周期 ctx（serve 启动时调用一次）。此后经
// RunCtx 触发的 RunImpl 均受它约束：serve stdin EOF 退出链 cancel 它，
// 进行中的 impl agent HTTP 请求即中断——防 scheduler stop 的 join 卡满
// 30min 超时、防手动触发 goroutine 孤儿化（agent 可能正在改源码）。
func (r *Runner) SetStartCtx(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startCtx = ctx
}

// RunCtx 返回触发用 ctx：SetStartCtx 注入值（未注入=Background）。
// opsTick 与手动触发 goroutine 均用它替代裸 Background。
func (r *Runner) RunCtx() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startCtx != nil {
		return r.startCtx
	}
	return context.Background()
}

// Run 执行完整触发链并返回执行记录（已追加 runs.jsonl）。task 是任务名
// （空=integrate，手动触发的旧调用方兼容）。integrate/tune 均为进程内
// 确定性引擎（零模型零 key——api_key 不再是前置，无 key 照跑；2026-09-14
// 设计终态 A/B）。manual=true 为页面手动触发（跳过该任务 enabled 检查）。
// 运行中调用返回 status=conflict 的记录（不追加 runs——防重语义由调用方
// 409 表达）。ctx 参数保留签名兼容（确定性引擎纯本地 IO 不接受取消——
// 仅 RunImpl 的 agent HTTP 请求受 ctx 约束）。
func (r *Runner) Run(_ context.Context, task string, manual bool) Run {
	task = runTaskOf(task)
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return Run{Task: task, Status: "conflict"}
	}
	r.running = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()

	now := r.now()
	rec := Run{Task: task, Date: now.Format("2006-01-02"), Started: now.Format(StampSecond)}
	finish := func() Run {
		rec.Finished = r.now().Format(StampSecond)
		if err := AppendRun(r.Dirs, rec); err != nil {
			r.logger().Printf("记 runs 失败（不影响结果）: %v", err)
		}
		return rec
	}
	if !knownTask(task) {
		rec.Status, rec.Note = "failed", "unknown task: "+task
		return finish()
	}

	// 1. 前置检查（fail-open：不满足记 blocked 返回，绝不空跑）。
	cfg, err := LoadConfig(r.Dirs)
	if err != nil {
		r.logger().Printf("读配置失败: %v", err)
	}
	if !manual {
		if tc := cfg.Task(task); tc == nil || !tc.Enabled {
			rec.Status, rec.Note = "blocked", "schedule disabled"
			return finish()
		}
	}
	if err := r.Dirs.Ensure(); err != nil {
		rec.Status, rec.Note = "failed", "mkdir: "+err.Error()
		return finish()
	}

	// 2a. observe 分派（第三类任务，提案 #5）：与两任务共用前置链（enabled/
	// 单坑互斥/当日防重），但执行体=外部指标脚本——不经导出与确定性引擎，
	// 不消费/更新 state 游标（游标语义属于 export 链）。
	if task == TaskObserve {
		return r.runObserve(cfg, now)
	}

	// 2. 用户级定义目录解析（覆盖字段 > home 推导；探测失败=空串降级，
	// 绝不回落硬编码）。tune 引擎判重扫描与导出 tune 节共用。
	agentsDir, skillsDir, _ := r.resolveDefsDirs()

	// 3. 增量导出（游标=上次成功时刻；缺省 now-24h；保留——两引擎的
	// 共用输入）。tune 任务额外附 tune 节（库分布/错误/清单/近期优化点）。
	since := now.Add(-24 * time.Hour)
	if st, err := LoadState(r.Dirs); err != nil {
		r.logger().Printf("读 state 失败（按缺省游标）: %v", err)
	} else if t, ok := ParseSince(st.LastSuccess); ok && t.Before(now) {
		since = t
	}
	tp := TunePaths{PendingDir: r.Dirs.Pending}
	if task == TaskTune {
		tp.AgentsDir, tp.SkillsDir = agentsDir, skillsDir
	}
	inputPath := filepath.Join(r.Dirs.WorkDir, "input.json")
	if err := RunExport(r.ZCodeDB, r.IndexDB, task, since, now, inputPath, tp); err != nil {
		rec.Status, rec.Note = "failed", "ops-export: "+err.Error()
		return finish()
	}

	// 4. 确定性引擎（进程内，零模型零 key）。产物文件名带任务前缀
	// （领域致命项 4：双任务同日互不覆盖）。
	today := now.Format("2006-01-02")
	reportPath := filepath.Join(r.Dirs.Reports, task+"-"+today+".html")
	if task == TaskTune {
		// lessons 陈旧检测数据源=integrate 同口径（IndexDB 所在 db 目录）；
		// IndexDB 缺席=数据根未配置，置空让引擎跳过该检测（绝不误指 cwd）。
		tuneDataDir := ""
		if r.IndexDB != "" {
			tuneDataDir = filepath.Dir(r.IndexDB)
		}
		if _, err := RunTuneDeterministic(TuneEngineConfig{
			InputPath:       inputPath,
			SuggestPath:     SuggestPath(r.Dirs, today),
			ReportPath:      reportPath,
			GlobalAgentsDir: agentsDir,
			GlobalSkillsDir: skillsDir,
			Today:           today,
			DataDir:         tuneDataDir,
		}); err != nil {
			rec.Status, rec.Note = "failed", "tune 引擎: "+err.Error()
			return finish()
		}
		// candidate 自动审核（2026-11-12 用户授权）：建议产出后对 pending
		// 候选跑两段审核。fail-open：审核只产 note 不改 success 判定——
		// tune 主产物（建议+报告）已落盘，审核是附加职责。IndexDB 缺席
		// （无 candidate 数据源）直接跳过。
		if cfg.CandReviewEnabled() && r.IndexDB != "" {
			if note := r.runCandReview(cfg, now); note != "" {
				if rec.Note == "" {
					rec.Note = note
				} else {
					rec.Note += "; " + note
				}
			}
		}
	} else {
		// integrate 引擎数据源=zkb db 目录（store.Open 用）；IndexDB 缺席
		// =数据源缺失，fail-closed 记 failed（绝不静默跳过 candidate 粗筛
		// 职责——那是本任务的核心产出）。serve 组装恒注入。
		if r.IndexDB == "" {
			rec.Status, rec.Note = "failed", "integrate 引擎数据源缺失（zkb index db 未配置）"
			return finish()
		}
		if _, err := RunIntegrateDeterministic(IntegrateEngineConfig{
			DataDir:    filepath.Dir(r.IndexDB),
			InputPath:  inputPath,
			ReportPath: reportPath,
			Today:      today,
		}); err != nil {
			rec.Status, rec.Note = "failed", "integrate 引擎: "+err.Error()
			return finish()
		}
	}

	// 5. 产物检查（引擎已产报告；确定性任务零模型调用，消耗恒 0——
	// In/Out/Reasoning/Total 保持零值不回填）。
	if _, err := os.Stat(reportPath); err != nil {
		rec.Status, rec.Note = "failed", "引擎未产出 "+reportPath+": "+err.Error()
		return finish()
	}
	rec.Status = "success"
	if err := SaveState(r.Dirs, State{LastSuccess: now.Format(StampMinute)}); err != nil {
		// 游标未落盘只影响下次增量窗口（多导一遍），不影响本次成功判定。
		r.logger().Printf("记 state 失败（下次窗口回退 24h）: %v", err)
	}

	// 6. C1 tmp 清理（仅 integrate；报告已产出后的收尾步骤）：删 repo
	// tmp/ 与 workdir 下超期文件，fail-open 绝不影响 success 判定。
	// 有删除才记 note（天天 tmp-cleaned: 0 是噪音）。
	if task == TaskIntegrate {
		if n := r.tmpClean(cfg, now); n > 0 {
			if rec.Note == "" {
				rec.Note = fmt.Sprintf("tmp-cleaned: %d", n)
			} else {
				rec.Note += fmt.Sprintf("; tmp-cleaned: %d", n)
			}
		}
		// 6b. 围栏命中聚合 bump（B2 #5 闭环）：当日 guard-hits 对带
		// lesson_id 的规则计数递增（幂等状态文件防同日重跑双计），
		// fail-open 不影响 success 判定；无 bump 返回空串不记 note。
		if bumped := r.guardBump(now); bumped != "" {
			if rec.Note == "" {
				rec.Note = bumped
			} else {
				rec.Note += "; " + bumped
			}
		}
		// 6b-2. MEMORY.md 索引自动压缩（B3，2026-11-28）：当前 repo 对应
		// ZCode 项目的记忆索引超 22000 字符/180 行才压（目标 24000，避免
		// 客户端 25K 硬顶尾部截断）。fail-open：跳过/出错只进 note 与日志，
		// 绝不阻断 success（对齐 tmpClean/guardBump 先例）。
		if note := r.compactMemoryIndexStep(cfg); note != "" {
			if rec.Note == "" {
				rec.Note = note
			} else {
				rec.Note += "; " + note
			}
		}
		// 6c. 价格表刷新（v14 F4）：抓取官方价格页与数据根 pricing.json
		// 国区段 diff，有变化才写盘（新段 From=当日、旧段保留）。全程
		// fail-open 只产 note，绝不阻断 success（config pricing_source
		// 空串=禁用）。
		if note := r.refreshPricing(cfg, now); note != "" {
			if rec.Note == "" {
				rec.Note = note
			} else {
				rec.Note += "; " + note
			}
		}
		// 6d/6e. task/ 自动归档 + checkpoint 保留策略（M3 台账续接入库）：
		// 同款 fail-open 只产 note（有产出才记，零产出零噪音）。
		for _, note := range []string{r.archiveTasks(cfg, now), r.pruneCheckpointsStep(cfg)} {
			if note != "" {
				if rec.Note == "" {
					rec.Note = note
				} else {
					rec.Note += "; " + note
				}
			}
		}
	}
	return finish()
}

// ---- observe：观测截止点指标脚本（提案 #5，第三类 ops 任务）----

// observe 任务常量。
const (
	DefaultObserveTimeoutSec = 600       // 指标脚本缺省超时（10min；config TimeoutSec 覆盖）
	observeTailBytes         = 64 * 1024 // stdout/stderr 各自截尾保留量（防海量输出撑爆报告与内存）
)

// ObserveReport 是 reports/observe-<date>.json 的报告体（最小字段集：
// 结论 status + 取证：command 回显/退出码/耗时/双流尾段）。
type ObserveReport struct {
	Task       string   `json:"task"`
	Date       string   `json:"date"`
	Status     string   `json:"status"` // ok / fail / timeout
	Command    []string `json:"command"`
	ExitCode   int      `json:"exit_code"`
	DurationMS int64    `json:"duration_ms"`
	StdoutTail string   `json:"stdout_tail,omitempty"`
	StderrTail string   `json:"stderr_tail,omitempty"`
	Error      string   `json:"error,omitempty"` // 启动失败/超时/非零退出码说明
}

// runObserve 执行 observe 任务并返回执行记录（已追加 runs.jsonl）。
// 判定序：deadline 未配置/未到期 → skip（不产报告）；到期且 Command 空 →
// failed；runs.jsonl 全局已有 observe 成功记录 → skip "already ran"（一次性
// 语义：截止点指标只采一次，不限当日；读失败按未跑处理——fail-open，
// Runner 占坑兜底并发）。执行：os/exec 零 shell 直传 argv，cwd=
// DetectRepoDir(cfg.RepoDir)（与 archiveTasks 同口径；探测不到=继承 zb
// 进程 cwd），超时 context 杀进程+WaitDelay 防孙进程持管道
// 挂死（mcp runCommand 平台杀树的 ops 轻量等价）；Run 终态用既有值域
// （success/failed/timeout），报告侧 status=ok/fail/timeout。
func (r *Runner) runObserve(cfg Config, now time.Time) Run {
	rec := Run{Task: TaskObserve, Date: now.Format("2006-01-02"), Started: now.Format(StampSecond)}
	finish := func() Run {
		rec.Finished = r.now().Format(StampSecond)
		if err := AppendRun(r.Dirs, rec); err != nil {
			r.logger().Printf("记 runs 失败（不影响结果）: %v", err)
		}
		return rec
	}
	switch {
	case cfg.Observe.Deadline == "":
		rec.Status, rec.Note = "skip", "observe 未配置 deadline"
		return finish()
	case !observeDeadlineValid(cfg.Observe.Deadline): // 字典序=日期序的前置不变量
		rec.Status, rec.Note = "failed", "deadline 格式非法: "+cfg.Observe.Deadline
		return finish()
	case now.Format("2006-01-02") < cfg.Observe.Deadline: // 同格式字典序=日期序
		rec.Status, rec.Note = "skip", "observe not due yet (deadline "+cfg.Observe.Deadline+")"
		return finish()
	case len(cfg.Observe.Command) == 0:
		rec.Status, rec.Note = "failed", "observe command 未配置"
		return finish()
	}
	if runs, err := ListRuns(r.Dirs); err != nil {
		r.logger().Printf("observe: 读 runs 失败（按未跑处理）: %v", err)
	} else {
		for _, rr := range runs {
			if runTaskOf(rr.Task) == TaskObserve && rr.Status == "success" {
				rec.Status, rec.Note = "skip", "observe already ran"
				return finish()
			}
		}
	}

	scriptTimeout := time.Duration(DefaultObserveTimeoutSec) * time.Second
	if cfg.Observe.TimeoutSec > 0 {
		scriptTimeout = time.Duration(cfg.Observe.TimeoutSec) * time.Second
	}
	// RunCtx 对齐 RunImpl 的 ctx 纪律（审计 P3-4 2026-11-24：裸 Background
	// 使 serve 退出链 cancel 不到 observe，孤儿脚本最长拖满 scriptTimeout）。
	ctx, cancel := context.WithTimeout(r.RunCtx(), scriptTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cfg.Observe.Command[0], cfg.Observe.Command[1:]...)
	// WaitDelay：ctx 到期 Kill 主进程后，孙进程持管道会让 Wait 永不返回；
	// 3s 宽限后强制关管道收尾（防挂死拖满 serve 线程）。
	cmd.WaitDelay = 3 * time.Second
	// 与 archiveTasks 同口径：显式 config > env > 盘符扫描，探测不到=空串
	// 继承 zb 进程 cwd（fail-open 不阻断）。
	cmd.Dir = DetectRepoDir(cfg.RepoDir)
	var so, se tailWriter
	cmd.Stdout, cmd.Stderr = &so, &se
	start := time.Now()
	runErr := cmd.Run()
	rep := ObserveReport{
		Task:       TaskObserve,
		Date:       rec.Date,
		Command:    cfg.Observe.Command,
		DurationMS: time.Since(start).Milliseconds(),
		StdoutTail: so.String(),
		StderrTail: se.String(),
	}
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		rep.Status = "timeout"
		rep.Error = fmt.Sprintf("超时（%s）被终止", scriptTimeout)
		rec.Status, rec.Note = "timeout", "observe 超时"
	case runErr == nil:
		rep.Status = "ok"
		rec.Status = "success"
	default:
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			rep.ExitCode = ee.ExitCode()
			rep.Error = fmt.Sprintf("退出码 %d", ee.ExitCode())
		} else {
			rep.ExitCode = -1
			rep.Error = runErr.Error() // 启动失败（exe 不存在/权限等）
		}
		rep.Status = "fail"
		rec.Status, rec.Note = "failed", "observe: "+rep.Error
	}
	if out, merr := json.MarshalIndent(rep, "", "  "); merr != nil {
		r.logger().Printf("observe 报告序列化失败: %v", merr)
	} else if werr := atomicWrite(filepath.Join(r.Dirs.Reports,
		TaskObserve+"-"+rec.Date+".json"), append(out, '\n'), 0o644); werr != nil {
		r.logger().Printf("observe 报告落盘失败: %v", werr)
	}
	return finish()
}

// observeDeadlineValid 校验 deadline 为合法 YYYY-MM-DD（字典序=日期序的
// 前置不变量：非法格式如 2026/11/20 因 '/'(0x2F)>'-'(0x2D) 恒判 not-due，
// 观测将静默永不执行——显式记 failed 优于静默失效）。
func observeDeadlineValid(v string) bool {
	if len(v) != 10 || v[4] != '-' || v[7] != '-' {
		return false
	}
	for _, i := range [...]int{0, 1, 2, 3, 5, 6, 8, 9} {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	_, err := time.Parse("2006-01-02", v)
	return err == nil
}

// tailWriter 只保留写入流的末尾至多 observeTailBytes 字节（指标脚本可能
// 海量输出，报告只取尾段取证，全量不驻留内存）。非并发安全：exec 包为
// stdout/stderr 各建一个实例分给独立 goroutine，单实例无并发写者。
type tailWriter struct {
	buf []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	// 目标区间恒在源区间左侧（向前拷贝，copy 语义无重叠破坏）。
	if len(w.buf) > observeTailBytes {
		w.buf = append(w.buf[:0], w.buf[len(w.buf)-observeTailBytes:]...)
	}
	return len(p), nil
}

func (w *tailWriter) String() string { return string(w.buf) }

// RunImpl 执行建议实现任务（D2c 采纳即自动实现）并返回执行记录（已追加
// runs.jsonl，task=impl——与 integrate/tune 的单坑互斥（r.running）和按日
// 防重完全隔离，领域致命项 7：impl 在跑不挡两任务手动触发，两任务在跑
// 也不挡 impl）。去重由调用方的锁文件表达（TryAcquireImplLock 返回的
// token 传入本函数），本函数不占 r.running；锁释放归调用方（defer
// ReleaseImplLock(dirs, token)——进程退出即释放，致命项 8）。
// 独立 workdir/impl/。date 是触发日（YYYY-MM-DD，状态/建议内容文件定位）。
//
// Go native 化（2026-09-14 设计终态 C）：每轮为进程内 agent.Run（唯一保留
// 模型调用的场景，key 只进内存与 HTTP 头——禁 env/禁子进程）；工具集=
// internal/agent 五件套（写沙箱 repo∪agents∪skills∪implDir；bash 过 guard，
// 连续 deny 3 次熔断→failed）。双硬顶（max_turns/budget_tokens）真正生效
// （修复 zcode.cjs 0.16.5 --max-turns 失效缺陷）。
//
// 链式补拉（reviewer 2a）：单轮退出到下一轮之间有 lost-wakeup 窗口（期间
// 新采纳无人处理）——内部循环：每轮 agent.Run→复查状态文件残留→有则同锁
// 继续下一轮（每轮重读状态重建 prompt 的待办快照，窗口期新采纳天然入队；
// 每轮前续期锁防长任务锁陈化被覆盖）。总轮次上限 implMaxRounds；超限仍有
// 残留记 status=degraded+残留 id 清单（runs.jsonl 留痕）；全部清零才
// success（reviewer 2c：零回写不记 success）。
const implMaxRounds = 3

// implUserPrompt 是每轮 agent 的首条 user message（kick-off 指令；完整
// 任务契约在 system=promptImpl——路径与待办快照均在其中）。
const implUserPrompt = "开始执行：按系统指令重读磁盘状态文件，处理本轮全部待办并逐条回写终态。"

func (r *Runner) RunImpl(ctx context.Context, date, lockToken string) Run {
	now := r.now()
	rec := Run{Task: TaskImpl, Date: now.Format("2006-01-02"), Started: now.Format(StampSecond)}
	snapshotDir := ""
	finish := func() Run {
		// 消耗回填必须位于唯一出口最前（F3）：failed/timeout/guard 熔断/
		// truncated 早退路径的 TokensIn/Out 同样已累计（累计先于早退判定），
		// legacy 字段与新字段同值是 runs.jsonl 读者兼容契约（UI 报告 pills
		// 读 rec.Total，任意状态行）。进程内 agent 无 ZCode 会话，直接用
		// RunResult 累计；幂等无害（success 路径重复赋同值）；reasoning
		// 不可得恒 0（impl 无独立推理口径）。
		rec.In, rec.Out = rec.TokensIn, rec.TokensOut
		rec.Total = rec.In + rec.Out
		rec.Finished = r.now().Format(StampSecond)
		if snapshotDir != "" && rec.Note == "" {
			rec.Note = "backup: " + snapshotDir
		}
		if err := AppendRun(r.Dirs, rec); err != nil {
			r.logger().Printf("记 runs 失败（不影响结果）: %v", err)
		}
		return rec
	}
	if err := r.Dirs.Ensure(); err != nil {
		rec.Status, rec.Note = "failed", "mkdir: "+err.Error()
		return finish()
	}
	// 独立 workdir：impl 子目录（两任务同时在跑互不覆盖 input.json）。
	implDir := filepath.Join(r.Dirs.WorkDir, TaskImpl)
	if err := os.MkdirAll(implDir, 0o755); err != nil {
		rec.Status, rec.Note = "failed", "mkdir impl: "+err.Error()
		return finish()
	}
	cfg, err := LoadConfig(r.Dirs)
	if err != nil {
		rec.Status, rec.Note = "failed", "config: "+err.Error()
		return finish()
	}
	sec, err := LoadSecret(r.Dirs)
	if err != nil || sec.APIKey == "" { // 防御：调用方已判过 key（异步间隙可能被清）
		rec.Status, rec.Note = "blocked", "api key not set"
		return finish()
	}
	agentsDir, skillsDir, globalAgents := r.resolveDefsDirs()
	// 快照先行（fail-closed：无完整快照绝不放行自动修改——与采纳路由
	// agent-rule 确定性应用同款约束）。
	dir, serr := SnapshotDefs(r.Dirs.Backup, agentsDir, skillsDir, now)
	if serr != nil {
		rec.Status, rec.Note = "failed", "backup: "+serr.Error()
		return finish()
	}
	snapshotDir = dir
	// guard 数据根推导：IndexDB 是 <数据根>/db 子目录下的 zkb-index.db，
	// 数据根=guard-rules.json 所在目录——与 CLI --data 差一级（传错级=
	// LoadRules 读不到规则即 bash 全拒 fail-closed，agent 包 ToolConfig
	// 注释钉死）。IndexDB 缺席=数据根空=bash 全拒（文件工具不受影响）。
	zkbDataDir, guardDataRoot := "", ""
	if r.IndexDB != "" {
		zkbDataDir = filepath.Dir(r.IndexDB)
		guardDataRoot = filepath.Dir(zkbDataDir)
	}
	repoDir := DetectRepoDir(cfg.RepoDir)
	// 写沙箱白名单：repo∪agents∪skills∪implDir（授权边界与 promptImpl
	// 授权段一致；空路径不入白名单——探测失败只收窄）。slice 每次新建，
	// agent 工具持有引用不被外部改写。
	allowWrite := make([]string, 0, 4)
	for _, p := range []string{repoDir, agentsDir, skillsDir, implDir} {
		if p != "" {
			allowWrite = append(allowWrite, p)
		}
	}
	// key 只进 Client 内存（NewClient 自动去模型名 provider 前缀）。
	client := agent.NewClient(cfg.BaseURL, sec.APIKey, cfg.Model)
	// 工具集与 BashTool 构造在轮次循环外（复用整套 RunImpl 会话）：Tool
	// 无状态可复用；BashTool 的 guard 连续 deny 计数跨轮累计——若每轮
	// 重建，streak 清零=熔断只对单轮生效，击穿任务级 fail-closed 语义。
	// 每轮仅 system prompt（待办快照）与首条 user message 照常重建。
	tools, bashTool := agent.NewTools(agent.ToolConfig{
		WorkDir:     implDir,
		AllowWrite:  allowWrite,
		ProjectRoot: repoDir, // 空=guard 放行（fail-open）；写沙箱仍收口越权面
		DataDir:     guardDataRoot,
	})

	// 链式补拉：启动快照进第 1 轮；每轮 agent 返回后复查磁盘残留——有则
	// 同锁补拉下一轮（复查结果即下轮待办快照，窗口期新采纳天然入队）。
	pending := AcceptedPendingIDs(r.Dirs, date)
	for round := 1; round <= implMaxRounds; round++ {
		// 续期锁（链式多轮总时长可超 TTL——不续期则陈化被覆盖=双跑）。
		RefreshImplLock(r.Dirs, lockToken, time.Now())
		system := promptImpl(r.now().Format("2006-01-02"),
			SuggestStatusPath(r.Dirs, date), SuggestPath(r.Dirs, date), pending,
			agentsDir, skillsDir, snapshotDir, repoDir, globalAgents, zkbDataDir)
		runCtx, cancel := context.WithTimeout(ctx, r.timeout())
		res, aerr := agent.Run(runCtx, client, agent.RunRequest{
			System: system,
			Prompt: implUserPrompt,
			Tools:  tools,
			Limits: agent.Limits{
				MaxTurns:     cfg.MaxTurns,     // LoadConfig 已 Normalize，恒 >=1
				BudgetTokens: cfg.BudgetTokens, // 同上（<=0 已回落缺省）
			},
		})
		cancel() // 每轮独立预算，立即释放防多轮累积
		// 留痕扩展（runs.jsonl optional 字段）：跨轮累计。
		rec.Turns += res.Turns
		rec.TokensIn += res.TokensIn
		rec.TokensOut += res.TokensOut
		for _, tc := range res.ToolLog {
			rec.ToolLog = append(rec.ToolLog, RunToolCall{Tool: tc.Tool, IsError: tc.IsError})
		}
		if aerr != nil {
			if runCtx.Err() == context.DeadlineExceeded || ctx.Err() != nil {
				rec.Status = "timeout"
				rec.Note = fmt.Sprintf("超过 %s 被终止：%v", r.timeout(), aerr)
			} else {
				rec.Status, rec.Note = "failed", "agent: "+aerr.Error()
			}
			return finish()
		}
		if bashTool.Aborted() {
			// guard 熔断=fail-closed（致命项 6：连续 deny 3 次，无人值守
			// 场景裸奔比中断危害大）；错误文本不含 key。
			rec.Status, rec.Note = "failed", "guard 连续拒绝已熔断（连续 deny 3 次，bash 已禁用）"
			return finish()
		}
		if res.Truncated {
			// 双硬顶截断=fail-closed（致命项 3）：预算/轮数触顶即中断留痕，
			// 不算成功也不续轮。
			rec.Status, rec.Note = "failed", "agent 中断（"+res.TruncateReason+"）"
			return finish()
		}
		pending = AcceptedPendingIDs(r.Dirs, date)
		if len(pending) == 0 {
			break
		}
		next := "同锁补拉下一轮"
		if round >= implMaxRounds {
			next = "轮次已尽"
		}
		r.logger().Printf("impl 第 %d 轮后仍有待办 %v（%s）——%s", round, pending, date, next)
	}
	if len(pending) > 0 {
		// 轮次尽仍有残留（含零回写）：不记 success——degraded 留痕。
		rec.Status = "degraded"
		rec.Note = "轮次已尽仍有待办: " + strings.Join(pending, ",")
		return finish()
	}
	rec.Status = "success"
	return finish()
}

// SnapshotDefs 把 agents/skills 定义目录下全部 .md 文件复制到
// backup/tune-<yyyyMMdd-HHmmss>/（保留相对路径，agents/ 与 skills/ 两
// 前缀；目录名带秒防同日多次快照互覆）。目录参数空串=跳过该树（无
// 目录=无修改授权，与 prompt 降级同语义）；任一复制错误返回错误
// （fail-closed，领域致命项 2：无完整快照绝不放行自动修改——impl 与
// httpapi 采纳路由 agent-rule 确定性应用共用）。已复制部分留在盘上供
// 排查，不做回滚清理（原子写保证无半份文件）。
func SnapshotDefs(backupRoot, agentsDir, skillsDir string, now time.Time) (string, error) {
	dst := filepath.Join(backupRoot, "tune-"+now.Format("20060102-150405"))
	if agentsDir != "" {
		if err := copyTreeMD(agentsDir, filepath.Join(dst, "agents")); err != nil {
			return "", fmt.Errorf("agents: %w", err)
		}
	}
	if skillsDir != "" {
		if err := copyTreeMD(skillsDir, filepath.Join(dst, "skills")); err != nil {
			return "", fmt.Errorf("skills: %w", err)
		}
	}
	return dst, nil
}

// copyTreeMD 递归复制 src 下全部 .md 到 dst（保留相对路径；只收 .md——
// 定义文件均为 Markdown，快照最小化）。src 不可达/读失败/写失败均返回
// 错误（快照 fail-closed 语义，不吞任何错误）。
func copyTreeMD(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return atomicWrite(filepath.Join(dst, rel), data, 0o644)
	})
}
