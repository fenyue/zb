// rulesfile.go：guard-rules.json 载体与用户规则引擎面（B2 规则文件化，
// task/2026-09-14-zb-guard规则扩展与观测闭环.md 设计定稿）。混合引擎：
// 内置结构化七规则（rules.go，编译期）受 builtin_overrides 开关控制；
// user_rules 正则规则运行时判定（load 时预编译缓存——判定路径零编译，
// 性能红线）。文件读失败/坏 JSON/版本不识别一律零值=只用内置规则
// （fail-open，致命项 1）。
//
// 写路径单入口：本文件 SaveRules 是唯一落盘函数（CLI zb rule 与 serve API
// 两入口共用，原子写临时+rename）；guard 判定进程只读不写（hook 零写副作用）。

package guard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// currentRulesVersion 当前规则文件结构版本（版本不识别=零值 fail-open）。
const currentRulesVersion = 1

// RulesFileName 规则文件名（cmd/serve 侧拼数据根路径用；与 guard-hits.jsonl 同级）。
const RulesFileName = "guard-rules.json"

// userReasonMaxRunes 用户规则 reason 上限（CLI add 校验；防文件膨胀与
// 留痕/cmd 截断链路失衡）。
const userReasonMaxRunes = 2000

// 规则枚举（受控词表；非法值=该条禁用，fail-open）。
const (
	RuleKindDeny = "deny"
	RuleKindAsk  = "ask"

	RuleToolBash  = "bash"
	RuleToolWrite = "write"
	RuleToolEdit  = "edit"
	RuleToolAny   = "any"

	RuleSourceManual = "manual"
	RuleSourceTune   = "tune"
)

// RulesFile guard-rules.json 全量结构。零值=只用内置规则（无覆盖、无用户
// 规则），是所有读失败路径的统一回退形态。NextID 是已分配用户规则 id 高
// 水位（持久化单调递增——修复轮 ④：remove 不回收号，防 id 复用致命中数
// 代际污染；SaveRules 兜底推进，旧文件缺字段时 AllocateUserID 扫描回填）。
type RulesFile struct {
	Version          int                        `json:"version"`
	NextID           int                        `json:"next_id,omitempty"`
	BuiltinOverrides map[string]BuiltinOverride `json:"builtin_overrides,omitempty"`
	UserRules        []UserRule                 `json:"user_rules,omitempty"`
	Hints            []Hint                     `json:"hints,omitempty"`
	// AllowPaths 允许路径白名单：
	// 条目以 \ 或 / 结尾=目录前缀匹配（分隔符边界），否则=文件精确匹配；只
	// 豁免 R-write/R-del 两条 ask（判定插入点见 guard.analyze；deny 组不受
	// 影响，致命项 1）。存储形态=用户输入原样（正反斜杠均可），匹配时双方
	// normalize（小写+正斜杠，相对条目以 projectRoot 为基准）。
	// 兼容性（已核实）：LoadRules 用 json.Unmarshal（未启用
	// DisallowUnknownFields），旧版 zb 读含本节的新文件只是静默忽略，无零值
	// 回退丢规则风险；omitempty 不写空节进一步压缩暴露面，version 保持 1。
	AllowPaths []string `json:"allow_paths,omitempty"`

	// JunctionMap / ExtraRoots 壳层 junction 写穿预解析结果（批次 D
	// 2026-11-26；运行时注入不序列化——guardRun 每进程现算，规则文件零新增
	// 持久化键，json:"-" 确保不入盘）。JunctionMap=归一化字面前缀→归一化
	// 真实前缀（classifyPaths 带边界前缀替换重判，逃出项目根=写穿 deny 组
	// noteJunction）；ExtraRoots=项目根本身是 junction 时的真实根别名（并入
	// roots 白名单基准，别名放行）。构建契约见 writethrough.go。
	JunctionMap map[string]string `json:"-"`
	ExtraRoots  []string          `json:"-"`
}

// BuiltinOverride 内置规则开关：Enabled=false 关闭该内置规则（键=规则 id；
// 未知 id 查询不命中=忽略，fail-open）。全部内置规则可关（B2 定稿：用户
// 自己的围栏他做主）。
type BuiltinOverride struct {
	Enabled bool `json:"enabled"`
}

// UserRule 用户正则规则：Pattern 对匹配面正则命中即按 Kind 出口（deny/
// ask 通道与内置规则完全一致）。Tool 匹配面：bash=整段命令串；write/edit
// =file_path+命令串拼接；any=两者。compiled 是 load 时预编译缓存（json
// 不序列化；nil=正则非法已禁用，该条跳过不影响其他）。
type UserRule struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"` // deny | ask
	Tool     string `json:"tool"` // bash | write | edit | any
	Pattern  string `json:"pattern"`
	Reason   string `json:"reason"`
	LessonID *int   `json:"lesson_id"`
	Enabled  bool   `json:"enabled"`
	Source   string `json:"source"` // manual | tune
	Created  string `json:"created"`
	HitsNote string `json:"hits_note,omitempty"`

	compiled *regexp.Regexp `json:"-"`
}

// Hint 恰时注入条目（A8 PostToolUse，乙侧 zb hint 消费；本包只定义结构
// 与 load 时预编译，判定面归 hint 子命令）。
type Hint struct {
	ID        string `json:"id"`
	Signature string `json:"signature"`
	Context   string `json:"context"`
	LessonID  *int   `json:"lesson_id"`
	Enabled   bool   `json:"enabled"`
	// On 匹配面：合法值 "command"（对 tool_input.command 文本跑签名）；
	// 缺省空值=对 tool_response 文本匹配（既有 5 条种子与用户旧文件语义，
	// omitempty 保证零迁移——旧文件读回不产生新键漂移）。
	On string `json:"on,omitempty"`
	// Tool 工具名门控（H-010 起）：空串=不限工具（既有种子语义）；非空=
	// 竖线分隔的工具名集合（如 "WebFetch|WebSearch"），仅当 PostToolUse 的
	// tool_name 精确命中集合内一名才允许该 hint 参与匹配（判面见
	// HintToolAllowed，hintRun 在 MatchHintOn 前过滤）。omitempty 保证
	// 旧文件读回不产生新键漂移。
	Tool string `json:"tool,omitempty"`

	compiled *regexp.Regexp `json:"-"`
}

// HintOnCommand 标记 hint 走命令面匹配（tool_input.command，如 docker run
// 的响应只是容器 hash 无法鉴别，命令文本才是签名面）。
const HintOnCommand = "command"

// HintToolAllowed 判定 hint 的 Tool 门控是否放行当前工具名（H-010 起，
// hintRun 消费）：空串=不设限；非空=竖线分隔多值集合，toolName 与集合内
// 任一名精确等值才放行。工具名是客户端协议的精确值，禁正则/子串匹配
// （防前缀误配）；门控滤空时调用方保持静默（禁注入）。
func HintToolAllowed(tool, toolName string) bool {
	if tool == "" {
		return true
	}
	for _, name := range strings.Split(tool, "|") {
		if name != "" && name == toolName { // 空段不参与等值匹配（"WebFetch|" 尾竖线防御）
			return true
		}
	}
	return false
}

// RulesFilePath 返回 <dataRoot>/guard-rules.json（cmd/serve 两侧同式拼路径，
// 防单侧推导漂移）。
func RulesFilePath(dataRoot string) string {
	return filepath.Join(dataRoot, RulesFileName)
}

// RulesFileExists 报告规则文件是否存在（CLI 区分「未创建=零写副作用提示」
// 与「存在但坏=拒绝写防覆盖」）。
func RulesFileExists(dataRoot string) bool {
	_, err := os.Stat(RulesFilePath(dataRoot))
	return err == nil
}

// LoadRules 读取并校验规则文件。guard 判定路径忽略返回 err 只用零值
// （fail-open）；CLI/serve 写路径据 err 拒绝覆盖坏文件。坏正则条目打一次
// stderr 提示后禁用（不中断加载、不影响其他条目）。
func LoadRules(dataRoot string) (RulesFile, error) {
	var rf RulesFile
	b, err := os.ReadFile(RulesFilePath(dataRoot))
	if err != nil {
		return rf, fmt.Errorf("规则文件不可读: %w", err)
	}
	if err := json.Unmarshal(b, &rf); err != nil {
		return RulesFile{}, fmt.Errorf("规则文件非法 JSON: %w", err)
	}
	if rf.Version != currentRulesVersion {
		return RulesFile{}, fmt.Errorf("规则文件版本 %d 不识别（当前支持 %d）", rf.Version, currentRulesVersion)
	}
	for i := range rf.UserRules {
		re, err := regexp.Compile(rf.UserRules[i].Pattern)
		if err != nil {
			fmt.Fprintf(os.Stderr, "【zb guard】用户规则 %s 正则非法，该条已禁用: %v\n", rf.UserRules[i].ID, err)
			continue
		}
		rf.UserRules[i].compiled = re
	}
	for i := range rf.Hints {
		re, err := regexp.Compile(rf.Hints[i].Signature)
		if err != nil {
			fmt.Fprintf(os.Stderr, "【zb guard】hint %s 签名正则非法，该条已禁用: %v\n", rf.Hints[i].ID, err)
			continue
		}
		rf.Hints[i].compiled = re
	}
	return rf, nil
}

// SaveRules 原子写规则文件：先写 .tmp 再 rename（崩溃不留半份 JSON；
// 读者要么旧文件要么新文件）。Version=0 时补当前版本（首次生成骨架）；
// NextID 兜底推进到不小于现存最大号（调用方漏写回也不回退号）。
// compiled 缓存不序列化，读回侧 LoadRules 重编译。
func SaveRules(dataRoot string, rf RulesFile) error {
	if rf.Version == 0 {
		rf.Version = currentRulesVersion
	}
	if m := maxUserID(rf.UserRules); m > rf.NextID {
		rf.NextID = m
	}
	b, err := json.MarshalIndent(rf, "", "  ")
	if err != nil {
		return fmt.Errorf("规则文件序列化失败: %w", err)
	}
	b = append(b, '\n')
	if err := os.MkdirAll(dataRoot, 0o755); err != nil {
		return fmt.Errorf("数据根不可建: %w", err)
	}
	dst := RulesFilePath(dataRoot)
	// tmp 名拼进程 id（修复轮 ②）：CLI 与 serve 两写者并发 SaveRules 时固定
	// tmp 名会交错 rename 对方的半份内容；pid 隔离后 rename 各自的 tmp，
	// 终态只可能是其中一份完整 JSON（原子性保持）。
	tmp := dst + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("临时文件写入失败: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp) // rename 失败清残留（Windows 句柄占用等）
		return fmt.Errorf("原子替换失败: %w", err)
	}
	return nil
}

// ValidateUserRule 新增/变更前校验：id 非空且不与 existing 重复、kind/tool/
// source 枚举、pattern 非空且正则合法、reason 非空且 ≤2000 rune。
func ValidateUserRule(r UserRule, existing []UserRule) error {
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("规则 id 不能为空")
	}
	if r.Kind != RuleKindDeny && r.Kind != RuleKindAsk {
		return fmt.Errorf("kind 非法 %q（仅 deny|ask）", r.Kind)
	}
	switch r.Tool {
	case RuleToolBash, RuleToolWrite, RuleToolEdit, RuleToolAny:
	default:
		return fmt.Errorf("tool 非法 %q（仅 bash|write|edit|any）", r.Tool)
	}
	if strings.TrimSpace(r.Pattern) == "" {
		return fmt.Errorf("pattern 不能为空")
	}
	if _, err := regexp.Compile(r.Pattern); err != nil {
		return fmt.Errorf("pattern 正则非法: %w", err)
	}
	if utf8.RuneCountInString(strings.TrimSpace(r.Reason)) == 0 {
		return fmt.Errorf("reason 不能为空")
	}
	if n := utf8.RuneCountInString(r.Reason); n > userReasonMaxRunes {
		return fmt.Errorf("reason 超长（%d rune > %d）", n, userReasonMaxRunes)
	}
	if r.Source != RuleSourceManual && r.Source != RuleSourceTune {
		return fmt.Errorf("source 非法 %q（仅 manual|tune）", r.Source)
	}
	for _, e := range existing {
		if e.ID == r.ID {
			return fmt.Errorf("规则 id %s 已存在", r.ID)
		}
	}
	return nil
}

// maxUserID 扫描现存用户规则的最大编号（非 U- 形态忽略）。
func maxUserID(existing []UserRule) int {
	max := 0
	for _, r := range existing {
		if n, ok := strings.CutPrefix(r.ID, "U-"); ok {
			if v, err := strconv.Atoi(n); err == nil && v > max {
				max = v
			}
		}
	}
	return max
}

// AllocateUserID 分配下一个用户规则 id（U-NNN 三位自增，超出 999 自然
// 扩位）并写回 NextID 高水位：取 max(NextID, 现存最大号)+1——持久化水位
// 保证 remove 后新 add 不复用旧号（修复轮 ④：旧号复用会把已删规则的
// guard-hits 命中数记到新规则头上，代际污染）；旧文件无 NextID 字段时
// 扫描现存规则回填（零水位=骨架文件，无回填面）。
func (rf *RulesFile) AllocateUserID() string {
	n := rf.NextID
	if m := maxUserID(rf.UserRules); m > n {
		n = m
	}
	n++ // 首个=U-001
	rf.NextID = n
	return fmt.Sprintf("U-%03d", n)
}

// BuiltinRuleInfo 内置规则清单条目（CLI list / serve UI 展示用；LessonID
// 供 integrate 拦截即 bump 闭环映射——修复轮 ③，nil=无关联教训）。
type BuiltinRuleInfo struct {
	ID       string // 规则 id（overrides 键，R-* 前缀）
	Kind     string // deny | ask
	Desc     string // 中文一句话说明
	LessonID *int   // 关联教训编号（zb 库 lessons ref）
}

// BuiltinRules 内置规则清单（次序=rules.go 判定组序；R-secret 2026-10-21
// 入列后前 8 条；2026-11-03 全流程拦截器四条入列后共 12 条；2026-11-16
// 执行纪律强制化三条入列后共 17 条；2026-11-26 CLI 桥接围栏规则随其子命令
// 退役后 16 条，其中 R-shell-cmd-msys 判定在 segVerdict 的 cmd 分支不经
// denyRules）。全部可关（B2 定稿：用户自己的围栏他做主；关闭走
// builtin_overrides，不提供删除）。已退役 id 留在存量规则文件里的覆盖键
// 成孤儿键：读取忽略不报错、清单不显示、zb 不主动改写用户文件。
// LessonID=代码级常量映射（R-pyc#147/R-taskkill#175/R-redirect-src#180——
// 拦截文案出处同源），不依赖规则文件可读。
// 后四条（R-dispatch/R-plan/R-diff/R-reviewer-mag）判定在 cmd 壳侧
// （guard_workflow.go 四 Shell 函数，不经 evalRules），其 overrides 门控在
// 调用点查 BuiltinDisabled（main.go guardRun 分流）；LessonID=nil=lessons
// 库无对应入库教训，fail-open 不 bump（与 R-sed 同模式）。
func BuiltinRules() []BuiltinRuleInfo {
	pyc, taskkill, redirect := 147, 175, 180
	return []BuiltinRuleInfo{
		{"R-taskkill", RuleKindDeny, "taskkill /IM 按镜像名通杀同名进程（#175），改 //PID 定点", &taskkill},
		{"R-pyc", RuleKindDeny, "python -c 代码含反斜杠/换行（#147 转义吞字节），Write 落文件再执行", &pyc},
		{"R-sed", RuleKindDeny, "sed -i / --in-place 改源码（MSYS 历史坑），一律 Edit 工具", nil},
		{"R-redirect-src", RuleKindDeny, "重定向 > 改写项目内源码文件（#180 两次事故），改用 Edit", &redirect},
		{"R-gitsecret", RuleKindDeny, "git add/commit 目标含密钥/凭据路径，密钥禁入库", nil},
		{"R-sleep", RuleKindDeny, "sleep N 轮询空转（7 天 84 次 4.8h），改 TaskOutput 阻塞/run_script/单进程循环（2026-11-15）", nil},
		{"R-secret", RuleKindDeny, "Write/Edit 内容含高置信 API key/私钥形态且目标不在 secret/ 下，密钥一律放项目 secret/（2026-10-21）", nil},
		{"R-del", RuleKindAsk, "项目外删除目标（rm/del/Remove-Item 等）需用户批准", nil},
		{"R-write", RuleKindAsk, "项目外写目标（Write/Edit/重定向/cp 目标端）：主会话 ask 弹窗（引擎补丁默认 1 分钟超时自动拒绝）、子代理直接拒（2026-11-15 三策；2026-10-21 曾 deny 化已回退）", nil},
		{"R-dispatch", RuleKindDeny, "派发 prompt 引用不存在文件（未标『(新建)』）或 coder 系缺 Read 条款", nil},
		{"R-plan", RuleKindDeny, "新建 task/ 计划文件缺需求点/问题重述/预期改动文件/验收标准/领域致命项等二三级骨架节（空内容同拒）", nil},
		{"R-diff", RuleKindDeny, "git commit 暂存集超出计划文件清单", nil},
		{"R-reviewer-mag", RuleKindDeny, "reviewer 派发未附相关教训句柄", nil},
		{"R-shell-cmd-msys", RuleKindDeny, "cmd //c 载荷含无引号反斜杠 token（MSYS 转译吞字节），改 mcp__zb__run_exec 或正斜杠/引号包裹形态（2026-11-16）", nil},
		{"R-shell-write-src", RuleKindDeny, "重定向 > 写源码文件（.go/.py 等纯代码后缀），改 Edit；tmp 段豁免（2026-11-16）", nil},
		{"R-sed-in-place-src", RuleKindDeny, "sed -i 原地改源码文件，改 Edit；tmp 目标豁免（R-sed 关闭后兜底）（2026-11-16）", nil},
	}
}

// Usable 报告用户规则判定面是否生效（启用且正则编译成功；CLI list 展示用）。
func (r *UserRule) Usable() bool { return r.Enabled && r.compiled != nil }

// builtinDisabled 报告内置规则 id 是否关闭。overrides 显式条目优先
// （enable/disable 均落此处）；无条目=启用（fail-open 保持既有行为）。
func (rf RulesFile) builtinDisabled(id string) bool {
	if o, ok := rf.BuiltinOverrides[id]; ok {
		return !o.Enabled
	}
	return false
}

// BuiltinDisabled builtinDisabled 的导出包装：cmd 壳侧流程拦截器
// （R-dispatch/R-plan/R-diff/R-reviewer-mag，判定不经 evalRules）在调用点
// 查同一 builtin_overrides 面，保证「内置规则全部可关」对壳侧判定同样成立
// （main.go guardRun 分流，2026-11-03）。
func (rf RulesFile) BuiltinDisabled(id string) bool { return rf.builtinDisabled(id) }

// ---- allow_paths 白名单（R-write/R-del 豁免面；task/2026-09-14-zb-guard白名单allow-paths.md） ----

// allowEntry 预归一化的白名单条目：dir=true 为目录前缀形态（分隔符边界，
// prefixMatch 语义），否则文件精确匹配（normalize 后全等）。
type allowEntry struct {
	dir  bool
	norm string
}

// RedirForm 白名单条目的重定向前缀形态（ParseAllowEntry 结果）。
type RedirForm int

const (
	// FormPlain 无前缀：条目本身就是路径（含 /x、E:\x、~/x、UNC）。
	FormPlain RedirForm = iota
	// FormWriteRedir 输出重定向前缀：>、n>、>>、n>>、>|、<>、&>、&>>、*>、{fd}>。
	// 语义目标=其后路径，白名单按 core 登记。
	FormWriteRedir
	// FormFdDup fd 复制/关闭或空目标：2>&1、>&2、>&-、2>（无文件目标）。
	FormFdDup
	// FormInputRedir 输入重定向：<、<<（heredoc）、<<<（herestring）——读源不是写目标。
	FormInputRedir
	// FormNotPath 其它非路径形态：管道（|、|&）、裸 &、流标记等。
	FormNotPath
)

// ParseAllowEntry 解析白名单条目的重定向前缀，返回语义目标 core 与形态 form。
//
// 动机（2026-10-30 用户反馈「2>/dev/null 无法加入白名单」「1>/dev/null 这种应该
// 很多」）：白名单比对判定面提取后的裸目标（操作符与 fd 数字在提取阶段已剥离），
// 条目若带前缀则归一化成字面相对路径，与任何目标都不等——静默无效；API 侧更
// 直接以「须为绝对路径」拒收。故在语义层统一：输出重定向族剥前缀按 core 登记
// （2>/dev/null 与 /dev/null 同权），无文件目标的形态（fd 复制、输入重定向、
// 管道）显式拒收并给替代写法，绝不静默收下。
//
// 形态覆盖：可选 bash 动态 fd `{var}`、可选 `&`/`*` 流标记、可选 fd 数字，
// 其后操作符 `>`/`>>`/`>|`/`|>` 或 `<>` 判写族；`>&`/`<&` 判 fd 复制；
// `<`/`<<`/`<<<` 判输入；`|`/`|&` 判管道。
func ParseAllowEntry(entry string) (core string, form RedirForm) {
	s := strings.TrimSpace(entry)
	i := 0
	// bash 动态 fd：{fd}>file（前缀字面，与判定面提取口径一致）
	if i < len(s) && s[i] == '{' {
		if j := strings.IndexByte(s, '}'); j > i {
			i = j + 1
		}
	}
	// 流标记 & 或 *（&>file、*>&1、*>file）
	streamMark := false
	if i < len(s) && (s[i] == '&' || s[i] == '*') {
		streamMark = true
		i++
	}
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++ // fd 数字（1>、2>、12>…）
	}
	if i >= len(s) {
		if streamMark {
			return entry, FormNotPath // 裸 & / *
		}
		return entry, FormPlain
	}
	switch s[i] {
	case '<':
		if i+1 < len(s) && s[i+1] == '>' {
			i += 2 // <>file：读写打开，有写面 → 写族
		} else {
			return entry, FormInputRedir // <、<<、<<<、<&
		}
	case '>':
		i++
		if i < len(s) && s[i] == '&' {
			return entry, FormFdDup // 2>&1、>&2、>&-
		}
		for i < len(s) && (s[i] == '>' || s[i] == '|') {
			i++ // >>、>|、>>>、>|>
		}
	case '|':
		return entry, FormNotPath // 管道 / |&
	default:
		if streamMark {
			return entry, FormNotPath
		}
		return entry, FormPlain // 无操作符：纯路径
	}
	rest := strings.TrimSpace(s[i:])
	if rest == "" {
		return entry, FormFdDup // 如 "2>"：无文件目标
	}
	return rest, FormWriteRedir
}

// StripRedirPrefix 兼容壳：仅输出重定向族发生剥离时返回 (core, true)，
// 其余形态原样返回 (entry, false)。新代码请直接用 ParseAllowEntry 取形态，
// 以便对 fd 复制/输入重定向/管道给出精确拒收文案。
func StripRedirPrefix(entry string) (string, bool) {
	if core, form := ParseAllowEntry(entry); form == FormWriteRedir {
		return core, true
	}
	return entry, false
}

// IsNullDeviceEntry 判定条目是否空设备族（`/dev/null`、`nul`、`/dev/stderr`
// 等，语义与判定面 isNullDevice 同一事实源）。空设备族本就内置放行，管理面
// 据此提示「加白名单仅为显式留痕」，不拦截（幂等无害）。
func IsNullDeviceEntry(entry string) bool {
	return isNullDevice(strings.TrimSpace(entry))
}

// AllowDirEntry 报告白名单条目是否目录前缀形态（以 \ 或 / 结尾）。目录性与
// 归一化形态共同构成条目身份（E:\x 文件与 E:\x\ 目录是两条不同条目——CLI
// 判重与 API 删除按此身份定位）。
func AllowDirEntry(entry string) bool {
	e := strings.TrimSpace(entry)
	return strings.HasSuffix(e, `\`) || strings.HasSuffix(e, `/`)
}

// NormalizeAllowEntry 归一化单个白名单条目：复用 normalizer.normalize 同一
// 口径（小写+正斜杠+Clean；~/$HOME 展开家目录；MSYS 挂载/盘符/绝对 POSIX
// 同目标路径语义），Windows 大小写不敏感由 cleanLower 构造性保证。相对
// 条目以 projectRoot 为基准；管理面（CLI/API）判重传空 projectRoot——条目
// 预期为绝对或 ~/ 形态，相对形态退化为字面 clean 形态仅用于判重。
func NormalizeAllowEntry(entry, projectRoot string) string {
	return newNormalizer(projectRoot, nil).normalize(strings.TrimSpace(entry))
}

// allowEntriesOf 逐条归一化 allow_paths（判定进程内存内完成，零新增文件读
// ——数据只来自既有单次 LoadRules，致命项 2）。空/空白条目跳过（不匹配
// 任何目标，fail-closed）。条目先按 ParseAllowEntry 剥重定向前缀：历史数据
// 或手写文件里的 `2>/dev/null` 与语义目标 `/dev/null` 同权生效，无需用户
// 迁移；非写目标形态（fd 复制、输入重定向、管道）的脏条目一律不参与匹配
// （fail-closed，不放宽拦截面）。
func allowEntriesOf(rf RulesFile, projectRoot string) []allowEntry {
	var out []allowEntry
	for _, e := range rf.AllowPaths {
		entry, form := ParseAllowEntry(strings.TrimSpace(e))
		switch form {
		case FormPlain, FormWriteRedir:
		default:
			continue
		}
		if entry == "" {
			continue
		}
		if n := NormalizeAllowEntry(entry, projectRoot); n != "" {
			out = append(out, allowEntry{dir: AllowDirEntry(entry), norm: n})
		}
	}
	return out
}

// allowEntryHit 判定归一化目标是否命中条目组：目录条目=分隔符边界前缀
// （e:/.zcode_tool-hack 不得命中 e:/.zcode_tool，致命项 3），文件条目=
// normalize 后全等。
func allowEntryHit(entries []allowEntry, n string) bool {
	for _, e := range entries {
		if e.dir {
			if prefixMatch(n, e.norm) {
				return true
			}
		} else if n == e.norm {
			return true
		}
	}
	return false
}

// AllowMatch 报告任意原始形态的目标路径是否命中 allow_paths 白名单（导出
// 供 CLI 与测试矩阵用；判定热路径走 analysis.allowListed——目标一次
// normalize 后与预归一化条目组比对，口径一致）。
func (rf RulesFile) AllowMatch(target, projectRoot string, tempDirs []string) bool {
	n := newNormalizer(projectRoot, tempDirs).normalize(target)
	return allowEntryHit(allowEntriesOf(rf, projectRoot), n)
}

// userVerdict 用户正则规则判定（B2 引擎面）：kind/tool 匹配且预编译正则
// 对 text 命中 → 渲染规则 Reason 返回。次序契约（内置 deny→用户 deny→
// 内置 ask→用户 ask）由 analyze/analyzeFilePath 的调用位置保证；本函数
// 只跑单一 kind 的规则组。disabled（Enabled=false/compiled=nil/枚举非法）
// 条目静默跳过。
func (rf RulesFile) userVerdict(kind Decision, tool, text string) Verdict {
	if strings.TrimSpace(text) == "" {
		return Verdict{Decision: DecisionAllow}
	}
	for i := range rf.UserRules {
		r := &rf.UserRules[i]
		if !r.Enabled || r.compiled == nil {
			continue
		}
		var k Decision
		switch r.Kind {
		case RuleKindDeny:
			k = DecisionDeny
		case RuleKindAsk:
			k = DecisionAsk
		default:
			continue // 手改文件引入的非法 kind：该条禁用
		}
		if k != kind {
			continue
		}
		if r.Tool != RuleToolAny && r.Tool != tool {
			continue
		}
		if r.compiled.MatchString(text) {
			return Verdict{Decision: kind, Rule: r.ID,
				Reason: truncateRunes(userReason(r, kind), reasonMaxRunes)}
		}
	}
	return Verdict{Decision: DecisionAllow}
}

// userReason 渲染用户规则理由：规则自带 Reason（含出路约定）+ lesson_id 时
// 附 zb query 检索指针 + 围栏文案统一的建议行（用户规则可 disable）。
func userReason(r *UserRule, kind Decision) string {
	verb := "拒绝执行"
	if kind == DecisionAsk {
		verb = "需用户批准"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【zb 围栏】用户规则 %s（%s/%s）命中，%s：%s", r.ID, r.Kind, r.Tool, verb, r.Reason)
	if r.LessonID != nil {
		fmt.Fprintf(&b, "\n关联教训 #%d：zb query --kind lesson --q \"<关键词>\" 查看正确模式。", *r.LessonID)
	}
	fmt.Fprintf(&b, "\n建议：如属误拦可 zb rule disable %s 调整围栏。", r.ID)
	return b.String()
}

// hintWindowMaxRunes 签名匹配窗口上限（A8 契约：前 8KB rune 防超长工具
// 输出拖慢正则；rune 级截断不撕裂多字节字符）。
const hintWindowMaxRunes = 8 * 1024

// hintWindowOf 截前 8KB rune 窗（rune 级截断不撕裂多字节字符）——response
// 与 command 两面各自独立调用（一面超长不得挤掉另一面的匹配窗口）。
func hintWindowOf(text string) string {
	r := []rune(text)
	if len(r) > hintWindowMaxRunes {
		r = r[:hintWindowMaxRunes]
	}
	return string(r)
}

// MatchHint 对工具输出文本跑 hints 签名匹配（response 面单参形态；生产
// 入口已迁移 MatchHintOn 双面匹配，本函数保留给既有测试与单面消费——
// 修复轮 ⑥：复用 LoadRules 的预编译缓存，消除每条每次重复编译与 cmd 层
// 全量反序列化面）。文本截前 8KB rune 后按序匹配，返回首个命中条目（恰时
// 注入贵精不贵多）；无命中/全禁用返回 false（fail-open 由调用方静默）。
func MatchHint(rf RulesFile, text string) (Hint, bool) {
	window := hintWindowOf(text)
	for i := range rf.Hints {
		h := &rf.Hints[i]
		if !h.Enabled || h.compiled == nil {
			continue
		}
		if h.compiled.MatchString(window) {
			return *h, true
		}
	}
	return Hint{}, false
}

// MatchHintOn 双面 hint 匹配（命令面 H-006 起用）：按序遍历 Enabled 规则
// ——On=="command" 对 command 文本跑签名，否则对 response 文本（两窗独立
// 8KB rune 截断，互不挤占）；返回首个命中条目。On 非法值按 response 面
// 处理（缺省语义，fail-safe）。旧 MatchHint 保留给纯 response 面调用，
// 签名与行为禁改。
func MatchHintOn(rf RulesFile, response, command string) (Hint, bool) {
	respWindow := hintWindowOf(response)
	cmdWindow := hintWindowOf(command)
	for i := range rf.Hints {
		h := &rf.Hints[i]
		if !h.Enabled || h.compiled == nil {
			continue
		}
		if h.On == HintOnCommand {
			if h.compiled.MatchString(cmdWindow) {
				return *h, true
			}
			continue
		}
		if h.compiled.MatchString(respWindow) {
			return *h, true
		}
	}
	return Hint{}, false
}

// AggregateHits 读 <dataRoot>/guard-hits.jsonl 按规则 id 聚合计数（CLI
// rule list 标注用；serve 侧另有按日聚合，口径不同不复用）。文件不存在=
// 空计数（ok=true）；读失败 ok=false（调用方显示 -）；坏行跳过 fail-open。
func AggregateHits(dataRoot string) (map[string]int, bool) {
	b, err := os.ReadFile(filepath.Join(dataRoot, HitsFile))
	if os.IsNotExist(err) {
		return map[string]int{}, true
	}
	if err != nil {
		return nil, false
	}
	counts := map[string]int{}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec struct {
			Rule string `json:"rule"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err == nil && rec.Rule != "" {
			counts[rec.Rule]++
		}
	}
	return counts, true
}
