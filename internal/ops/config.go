// config.go：ops 配置/密钥/游标/执行记录的读写。JSON 全参数化落盘；
// secret 读后只在内存、永不回显（API 层只暴露 api_key_set 布尔）。
package ops

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"zb/internal/agent"
)

// 任务名（config tasks[].name 与 runs.task 的值域）。
const (
	TaskIntegrate = "integrate" // 每日会话整理审查（M2 接入 prompt）
	TaskTune      = "tune"      // 全库统计调优（快照→tune 节导出→确定性引擎执行，零模型零 key）
	// TaskObserve 是观测任务（提案 #5）：观测截止点（deadline）到期自动
	// 跑外部指标脚本一次。默认关——defaultTasks 不含此行（配置文件不存在
	// 时 cfg.Tasks 无 observe，scheduler 到点不触发）；用户显式配置/页面
	// 开启才参与调度（文件存在路径 Normalize 恒补 disabled 行，同为关态）。
	TaskObserve = "observe"
	// TaskImpl 是建议实现任务（D2c 采纳即自动实现）：页面采纳触发、锁文件
	// 去重，无定时调度——刻意不进 knownTask/tasks[]（防被 scheduler 当
	// 调度任务防重/触发；runs.jsonl 记 task=impl 行与两任务互不干扰）。
	TaskImpl = "impl"
)

// TaskConfig 是单任务的调度配置（config.json tasks 数组元素）。
type TaskConfig struct {
	Name    string `json:"name"`    // TaskIntegrate / TaskTune / TaskObserve
	Enabled bool   `json:"enabled"` // 页面开关（false=到点不触发、不记 blocked）
	Time    string `json:"time"`    // "HH:MM"（本地时区）
}

// 任务缺省触发时刻。刻意错开（领域致命项 6）：Runner 单坑互斥下多任务
// 同刻并发会 conflict，默认值保证不撞点。observe 到点只做 deadline 判定
// （未到期即 skip），时刻本身无观测语义，正午错开纯防撞点。
const (
	DefaultTimeIntegrate = "07:30"
	DefaultTimeTune      = "21:30"
	DefaultTimeObserve   = "12:00"
)

// Config 是页面可改的定时配置（config.json）。M1 起任务维度化：调度开关
// 落在 tasks[]（每任务独立 enabled/time），公共执行参数全局共享。旧顶层
// enabled/time 由 LoadConfig 迁移（见其注释），写回不再输出顶层旧键。
// 含切片字段，不可 == 比较——判等一律 reflect.DeepEqual。
type Config struct {
	Tasks []TaskConfig `json:"tasks"` // 任务调度（Normalize 后 integrate/tune 两行恒存）
	// Model/BaseURL/MaxTurns/BudgetTokens 仅供 impl（建议实现 agent）消费：
	// integrate/tune 已确定性引擎化（零模型零 key，2026-09-14）。旧 config 的
	// zcode_cli 键经非严格 Unmarshal 自动忽略（零迁移）。
	Model        string `json:"model,omitempty"`         // impl agent 模型（空=DefaultModel；ZCode 语法 local-glm/x 由 NewClient 归一为直调名）
	BaseURL      string `json:"base_url,omitempty"`      // impl agent 网关（空=DefaultBaseURL）
	MaxTurns     int    `json:"max_turns,omitempty"`     // impl agent 轮数硬顶（一轮=一次 /v1/messages；<=0=DefaultMaxTurns）
	BudgetTokens int64  `json:"budget_tokens,omitempty"` // impl agent token 预算硬顶（累计 input+output；<=0=agent.DefaultBudgetTokens）
	RepoDir      string `json:"repo_dir,omitempty"`      // zb 源码目录（空=自动探测）
	// DisallowedTools 兼容保留：zcode.cjs 退役后无消费者（Go agent 工具集
	// 固定五件套，无 AskUserQuestion）；保留字段防旧 config 落盘丢键。
	DisallowedTools []string `json:"disallowed_tools,omitempty"`
	// PricingSource 是 integrate 6c 价格刷新源 URL：nil=未配置（回落
	// DefaultPricingSource）；指向空串=显式禁用刷新；非空=自定义源。
	// 指针而非值串：JSON 非严格解码下「键缺省」与「键=""」都得到空串，
	// 指针是唯一能区分「未配置用缺省」与「显式禁用」的形态。
	PricingSource *string `json:"pricing_source,omitempty"`
	// CandReview 是 tune 任务 candidate 自动审核开关：nil=默认开（2026-11-12
	// 用户授权「能自动处理的就自动处理掉」）。指针语义同 PricingSource——
	// 区分「未配置用缺省」与「显式关闭」。
	CandReview *bool `json:"cand_review,omitempty"`
	// CpRetentionDays 是 checkpoint 机械态保留窗天数（integrate 6e 消费）；
	// <=0=DefaultCpRetentionDays（工程规范 3：保留策略配置化，禁硬编码）。
	CpRetentionDays int `json:"cp_retention_days,omitempty"`
	// ArchiveAfterDays 是 task/ 自动归档阈值天数（integrate 6d 消费，配合
	// 「前缀月非当月」双条件）；<=0=DefaultArchiveAfterDays。
	ArchiveAfterDays int `json:"archive_after_days,omitempty"`
	// LatRetentionDays 是耗时明细库 zkb-latency.db 保留天数（serve
	// scheduler 每日保留期清理消费；提案 #4：明细滚动删+月度聚合长存）；
	// <=0=DefaultLatRetentionDays。
	LatRetentionDays int `json:"lat_retention_days,omitempty"`
	// Observe 是 observe 任务的执行参数（提案 #5：观测截止点到期自动跑
	// 指标脚本一次）。值类型非指针——零值（Deadline 空）即「未配置」，
	// runObserve 按未配置 skip，与既有整型字段「留空=缺省」语义同族。
	Observe ObserveConfig `json:"observe,omitempty"`
}

// ObserveConfig 是 observe 任务的参数节（config.json observe 键）。
type ObserveConfig struct {
	Deadline   string   `json:"deadline,omitempty"`    // YYYY-MM-DD（本地时区）：当日或之后到点触发执行
	Command    []string `json:"command,omitempty"`     // 指标脚本 argv（Command[0]=可执行文件，零 shell 直传）
	TimeoutSec int      `json:"timeout_sec,omitempty"` // 脚本超时秒数；<=0=DefaultObserveTimeoutSec
}

// pricingSource 解析生效的价格源 URL（nil→缺省官方页；显式空串→""=跳过）。
func (c *Config) pricingSource() string {
	if c.PricingSource == nil {
		return DefaultPricingSource
	}
	return *c.PricingSource
}

// CandReviewEnabled 返回 candidate 自动审核是否启用（nil=默认开）。
func (c *Config) CandReviewEnabled() bool {
	return c.CandReview == nil || *c.CandReview
}

// M3 保留策略缺省值（工程规范 3：配置化单一来源；integrate 6d/6e 读侧
// <=0 一律回落缺省——「0/缺省/负数=默认」统一语义，与 MaxTurns 同款）。
const (
	DefaultCpRetentionDays  = 90 // checkpoint 机械态保留窗（天）
	DefaultArchiveAfterDays = 30 // task/ 归档 mtime 阈值（天）
	// DefaultLatRetentionDays 耗时明细库保留天数（提案 #4：365→180，
	// 明细之上的长期口径由 lat_monthly 月度聚合承接）。
	DefaultLatRetentionDays = 180
)

// CpRetentionWindow 返回生效的 checkpoint 保留窗天数（<=0=缺省 90）。
func (c *Config) CpRetentionWindow() int {
	if c.CpRetentionDays <= 0 {
		return DefaultCpRetentionDays
	}
	return c.CpRetentionDays
}

// ArchiveThreshold 返回生效的 task/ 归档阈值天数（<=0=缺省 30）。
func (c *Config) ArchiveThreshold() int {
	if c.ArchiveAfterDays <= 0 {
		return DefaultArchiveAfterDays
	}
	return c.ArchiveAfterDays
}

// LatRetentionWindow 返回生效的耗时明细库保留天数（<=0=缺省 180）。
func (c *Config) LatRetentionWindow() int {
	if c.LatRetentionDays <= 0 {
		return DefaultLatRetentionDays
	}
	return c.LatRetentionDays
}

// taskOrder 是任务的固定输出序（Normalize 重排依据——文件手写顺序不进语义）。
var taskOrder = [...]string{TaskIntegrate, TaskTune, TaskObserve}

// knownTask 判定是否本版已知的任务名（未知 name 的任务行被忽略——未来
// 版本新增任务不破坏本版语义，也不会被误当 integrate 跑）。
func knownTask(name string) bool {
	return name == TaskIntegrate || name == TaskTune || name == TaskObserve
}

// defaultTaskTime 返回任务的缺省触发时刻。
func defaultTaskTime(name string) string {
	switch name {
	case TaskTune:
		return DefaultTimeTune
	case TaskObserve:
		return DefaultTimeObserve
	}
	return DefaultTimeIntegrate
}

// defaultTasks 是任务缺省行（均 disabled：API key 未配前绝不空跑）。
// observe 刻意不在列（默认关，TaskObserve 注释）——defaultTasks 直供
// DefaultConfig（配置文件不存在路径，不经 Normalize），缺席即到点不触发。
func defaultTasks() []TaskConfig {
	return []TaskConfig{
		{Name: TaskIntegrate, Enabled: false, Time: DefaultTimeIntegrate},
		{Name: TaskTune, Enabled: false, Time: DefaultTimeTune},
	}
}

// Task 返回指定任务的配置（Normalize 后两任务恒存在；未知 name 返回 nil）。
func (c *Config) Task(name string) *TaskConfig {
	for i := range c.Tasks {
		if c.Tasks[i].Name == name {
			return &c.Tasks[i]
		}
	}
	return nil
}

// impl agent 的缺省契约（config.json 对应字段留空/零值时回落，缺省值与
// 迁移前硬编码值一致——行为不漂移）。DefaultMaxTurns 收敛单源引用
// agent 包（agent.go 已有同名常量，双处字面量会漂移）。
const (
	DefaultModel    = "local-glm/GLM-5.3"                      // local-glm 网关模型
	DefaultBaseURL  = "https://open.bigmodel.cn/api/anthropic" // local-glm 网关地址
	DefaultMaxTurns = agent.DefaultMaxTurns
	// DefaultPricingSource 是 integrate 6c 价格刷新的缺省源（bigmodel
	// 官方价格页，无 JSON API 只有 HTML）。受控突破 pricing 零网络红线：
	// 仅后台每日一次+可禁用+fail-open（v14 约束 2）。
	DefaultPricingSource = "https://docs.bigmodel.cn/cn/guide/start/pricing"
)

// DefaultDisallowedTools 缺省禁 AskUserQuestion：headless 无用户可问，
// 该工具被调用会挂到 30min 超时。格式实证：zcode v0.16.5 --help
// "--disallowed-tools <list>  Comma or space-separated"（逗号分隔有官方背书）。
var DefaultDisallowedTools = []string{"AskUserQuestion"}

// DefaultConfig 是 config.json 缺省值（文件不存在/字段留空时的合并基准）。
func DefaultConfig() Config {
	return Config{
		Tasks:           defaultTasks(),
		Model:           DefaultModel,
		BaseURL:         DefaultBaseURL,
		MaxTurns:        DefaultMaxTurns,
		BudgetTokens:    agent.DefaultBudgetTokens,
		DisallowedTools: append([]string(nil), DefaultDisallowedTools...),
	}
}

// Normalize 就地把零值字段回落缺省（「留空即缺省」统一语义：文件与 UI
// 均无需感知默认值）。RepoDir 例外——留空=运行时自动探测（zcode_cli 键
// 已随 headless 退役，旧 config 落盘经非严格 Unmarshal 自动忽略）。
// 任务列表：未知 name 忽略、同名重复取首行、缺失任务补默认行（disabled）、
// Time 空回落该任务缺省时刻；输出按 taskOrder 固定序。每次赋新切片，
// 防 DefaultDisallowedTools 被调用方修改污染。
func (c *Config) Normalize() {
	byName := make(map[string]TaskConfig, len(taskOrder))
	for _, tc := range c.Tasks {
		if !knownTask(tc.Name) {
			continue // 未知任务名：忽略（注释见 knownTask）
		}
		if _, dup := byName[tc.Name]; dup {
			continue // 同名重复：首行为准（异常输入防御）
		}
		if tc.Time == "" {
			tc.Time = defaultTaskTime(tc.Name)
		}
		byName[tc.Name] = tc
	}
	tasks := make([]TaskConfig, 0, len(taskOrder))
	for _, name := range taskOrder {
		if tc, ok := byName[name]; ok {
			tasks = append(tasks, tc)
		} else {
			tasks = append(tasks, TaskConfig{Name: name, Enabled: false, Time: defaultTaskTime(name)})
		}
	}
	c.Tasks = tasks
	if c.Model == "" {
		c.Model = DefaultModel
	}
	if c.BaseURL == "" {
		c.BaseURL = DefaultBaseURL
	}
	if c.MaxTurns <= 0 {
		c.MaxTurns = DefaultMaxTurns
	}
	if c.BudgetTokens <= 0 {
		c.BudgetTokens = agent.DefaultBudgetTokens // 与 agent 包缺省同源（单一事实源）
	}
	if len(c.DisallowedTools) == 0 {
		c.DisallowedTools = append([]string(nil), DefaultDisallowedTools...)
	}
}

// Secret 是 impl agent 用的 API key（secret.json，0600）。仅 impl 需要：
// integrate/tune 确定性引擎零模型零 key，无 key 照跑。
type Secret struct {
	APIKey string `json:"api_key"`
}

// State 是增量导出游标（state.json）。LastSuccess 为 "YYYY-MM-DD HH:MM"。
type State struct {
	LastSuccess string `json:"last_success"`
}

// Run 是 runs.jsonl 的一行执行记录（追加型事件日志）。
// Status 值域：blocked / success / failed / timeout / conflict /
// degraded（仅 impl：链式补拉轮次尽仍有 accepted 待办——零回写终态时不
// 得记 success）/ skip（仅 observe：deadline 未配置/未到期/已成功跑过，
// 不产报告——占当日 runs 行参与 HasRunOnDate 防重，语义=本日无事可做）。
// impl 专属 optional 字段（turns/tokens_in/tokens_out/tool_log，2026-09-14
// Go native 化）：旧读者忽略未知字段，向后兼容；确定性任务（integrate/tune）
// 恒零值不输出。
type Run struct {
	Task      string `json:"task,omitempty"`       // 任务名（旧行无此字段=按 integrate 读，runTaskOf 归一）
	Date      string `json:"date"`                 // YYYY-MM-DD（触发日）
	Started   string `json:"started"`              // YYYY-MM-DD HH:MM:SS
	Finished  string `json:"finished"`             // 同上；blocked 时与 started 相近
	Exit      int    `json:"exit"`                 // 历史 headless 进程退出码（Go native 后无进程，恒 0；字段保留兼容旧行读取）
	Status    string `json:"status"`               // blocked/success/failed/timeout
	Note      string `json:"note,omitempty"`       // blocked/failed 原因（不含 key）
	SessionID string `json:"session_id,omitempty"` // workdir 主会话 id（Go native 后无 ZCode 会话，空）
	In        int64  `json:"in"`                   // 本次 run 消耗（impl=agent RunResult 累计；确定性任务恒 0）
	Out       int64  `json:"out"`
	Reasoning int64  `json:"reasoning"` // 推理 tokens（model_usage.reasoning_tokens 聚合；Go native 后恒 0）
	Total     int64  `json:"total"`     // in+out+reasoning（表头徽标同口径）
	// 以下为 impl agent 留痕扩展（与 in/out 同源：tokens_in==in）。
	Turns     int           `json:"turns,omitempty"`      // agent API 请求轮数（链式轮次累计）
	TokensIn  int64         `json:"tokens_in,omitempty"`  // 累计输入 tokens
	TokensOut int64         `json:"tokens_out,omitempty"` // 累计输出 tokens
	ToolLog   []RunToolCall `json:"tool_log,omitempty"`   // 工具调用摘要（名+成败；无参无输出，体积与敏感面控制）
}

// RunToolCall 是 impl 轮次单次工具调用摘要（agent.ToolCallInfo 的留痕形状）。
type RunToolCall struct {
	Tool    string `json:"tool"`
	IsError bool   `json:"is_error,omitempty"`
}

// 时间格式契约（state 游标与 runs 记录）。
const (
	StampMinute = "2006-01-02 15:04"    // state.last_success
	StampSecond = "2006-01-02 15:04:05" // runs.started/finished
)

// LoadConfig 读 config.json 并合并缺省（文件不存在返回缺省值——首次使用
// 未初始化≠错误；文件中显式空串/0/null 同样回落缺省）。
// 旧平铺格式迁移（领域致命项 5）：M1 前的顶层 enabled/time 是唯一任务
// 开关——tasks 缺失时映射为 integrate 任务行（用户已启用的定时无损升级，
// 绝不静默禁用）；新格式（tasks 非空）原样保留，顶层旧键因 Config 无对应
// 字段被忽略，写回时自然消失。
func LoadConfig(d Dirs) (Config, error) {
	data, err := os.ReadFile(d.configPath())
	if os.IsNotExist(err) {
		return DefaultConfig(), nil
	}
	if err != nil {
		return DefaultConfig(), fmt.Errorf("读 ops 配置: %w", err)
	}
	// 零值容器解码：不得在 DefaultConfig 基础上 Unmarshal——JSON 数组解码
	// 到 slice 会复用并逐元素覆盖预填底层数组（默认任务行的字段值会残留
	// 进文件行），且预填使"文件无 tasks 键"不可判定（迁移分支失效）。
	// 缺失/零值字段统一由 Normalize 回落，语义与预填方案等价。
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return DefaultConfig(), fmt.Errorf("解析 ops 配置 %s: %w", d.configPath(), err)
	}
	if len(cfg.Tasks) == 0 {
		var legacy struct {
			Enabled bool   `json:"enabled"`
			Time    string `json:"time"`
		}
		_ = json.Unmarshal(data, &legacy) // JSON 合法性以上面 cfg 判定为准，此处不重复报错
		cfg.Tasks = []TaskConfig{{Name: TaskIntegrate, Enabled: legacy.Enabled, Time: legacy.Time}}
	}
	cfg.Normalize() // 迁移行补时刻、缺失任务（如 tune）补默认行
	return cfg, nil
}

// SaveConfig 原子落盘 config.json。
func SaveConfig(d Dirs, cfg Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(d.configPath(), append(data, '\n'), 0o644)
}

// LoadSecret 读 secret.json；文件不存在返回空 key（blocked 语义由调用方判）。
func LoadSecret(d Dirs) (Secret, error) {
	var sec Secret
	data, err := os.ReadFile(d.secretPath())
	if os.IsNotExist(err) {
		return sec, nil
	}
	if err != nil {
		return sec, fmt.Errorf("读 ops secret: %w", err)
	}
	if err := json.Unmarshal(data, &sec); err != nil {
		return Secret{}, fmt.Errorf("解析 ops secret %s: %w", d.secretPath(), err)
	}
	return sec, nil
}

// SaveSecret 原子落盘 secret.json（0600：仅本用户可读）。
func SaveSecret(d Dirs, sec Secret) error {
	data, err := json.Marshal(sec)
	if err != nil {
		return err
	}
	return atomicWrite(d.secretPath(), data, 0o600)
}

// LoadState 读 state.json；文件不存在返回零值（增量游标=从未成功整理）。
func LoadState(d Dirs) (State, error) {
	var st State
	data, err := os.ReadFile(d.statePath())
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("读 ops state: %w", err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, fmt.Errorf("解析 ops state %s: %w", d.statePath(), err)
	}
	return st, nil
}

// SaveState 原子落盘 state.json。
func SaveState(d Dirs, st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(d.statePath(), append(data, '\n'), 0o644)
}

// AppendRun 追加一行 runs.jsonl（追加型事件日志：只增不改，重放安全）。
func AppendRun(d Dirs, r Run) error {
	if err := d.Ensure(); err != nil {
		return err
	}
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(d.runsPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("追加 runs 记录: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("写 runs 记录: %w", err)
	}
	return nil
}

// ListRuns 读全部执行记录（旧→新）。文件不存在返回 nil（无记录）。
// 脏行跳过（fail-open：单行损坏不拖垮整个历史读取），错误行计入跳过数
// 由调用方日志观察（此处静默——读取是高频路径）。
func ListRuns(d Dirs) ([]Run, error) {
	f, err := os.Open(d.runsPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读 runs 记录: %w", err)
	}
	defer f.Close()
	var out []Run
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r Run
		if json.Unmarshal([]byte(line), &r) == nil {
			out = append(out, r)
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("扫 runs 记录: %w", err)
	}
	return out, nil
}

// runTaskOf 归一任务名：旧 runs.jsonl 行无 task 字段（M1 前只有单任务），
// 一律视为 integrate；未知值原样保留（读侧不猜，过滤由调用方按需判）。
func runTaskOf(task string) string {
	if task == "" {
		return TaskIntegrate
	}
	return task
}

// HasRunOnDate 判断某任务在某日是否已有执行记录（scheduler 当日防重；
// 领域致命项 4：任务维度隔离——integrate 已跑不挡 tune）。failed/timeout
// 也算——防止到点后每分钟重试风暴；手动触发不受此限。
func HasRunOnDate(d Dirs, task, date string) bool {
	runs, err := ListRuns(d)
	if err != nil {
		return false // 读失败按未跑处理（宁可漏防重由 Runner 占坑兜底）
	}
	task = runTaskOf(task)
	for _, r := range runs {
		if r.Date == date && runTaskOf(r.Task) == task {
			return true
		}
	}
	return false
}
