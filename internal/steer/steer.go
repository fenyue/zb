// Package steer —— ZCode hook：PostToolUse 把用户在聊天框"排队中"的输入提前注入运行中的会话；
// UserPromptSubmit 拦截排水的重复派发（2026-10-18）。
//
// 背景：ZCode 桌面端运行期间用户输入会进入 follow-up 队列，等当前 turn 结束才正式投递
// （app.asar 字符串 chat.placeholder.followUpQueue 实证），但消息提交即落盘
// ~/.zcode/cli/db/db.sqlite 的 session_input 表（status='admitted' 即"仍在排队"）。
// 本 hook（zb steer 子命令，原独立 zsteer.exe 2026-10-09 并入）在每次工具调用后
// 按会话水位读取仍在排队的用户文本（kind='sendText'），以 {"additionalContext":...}
// 输出注入（与 zb hint 同款注入通道），实现：用户零命令、零打断的运行中插话。
//
// 契约（按 stdin 的 hook_event_name 分流，见 process）：
//
//	stdin  = hook JSON（至少含 session_id；UserPromptSubmit 事件另带 prompt）
//	stdout = PostToolUse：无新留言时输出空；有则输出 {"additionalContext":"..."}
//	  单行 JSON；UserPromptSubmit 恒无 stdout
//	exit   = PostToolUse 恒 0；UserPromptSubmit 命中本工具已注入行、或闲时
//	  任务运行中的用户插话 exit 2（block：客户端以 stderr 为原因直接完成
//	  回合、零模型请求），其余恒 0；
//	  任何内部错误静默（stderr 仅 --debug 时写；T7 标记结果一行汇总、拦截
//	  原因一行除外）——引擎对 PostToolUse hook 非零 exit 会 throw
//	  （zcode.cjs 偏移 5065921），PostToolUse 路径非零不可接受。
//
// T7 注入后标记（2026-11-30 修订）：stdout 注入成功后，对实际注入的行只写
// status_reason='zb-steer-injected' + time_updated=注入时刻，**保持 status='admitted'
// 不取消**。原实现（2026-10-11）注入即标 cancelled 假设「注入=消费」——实机
// 反馈（2026-11-29）该假设不成立：additionalContext 可能未抵达模型上下文
// （回合中断/客户端丢弃），此时行已 cancelled，用户点「立即插入」只得到
// 「已执行」提示、插话永久丢失。修订后：
//   - 队列项保持可投递（UI 气泡不立即消失，statusbar 在确认消费后才点删除）；
//   - 客户端回合结束排水重投时，UserPromptSubmit 防重只在「注入后确有主线
//     完成请求」时拦截；未确认消费则放行（宁可重复一次，不丢用户输入）。
//
// 安全依据不变：客户端排水 promote 只覆写 status 不清 reason，标记随行残留，
// 防重查询按 status_reason 命中。
package steer

import (
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"

	"zb/internal/ledger"
	"zb/internal/paths"
	"zb/internal/stale"
)

type hookIn struct {
	SessionID string `json:"session_id"`
	HookEvent string `json:"hook_event_name"`
	AgentType string `json:"agent_type"`
	Prompt    string `json:"prompt"` // UserPromptSubmit 事件：待派发的用户输入全文
	Cwd       string `json:"cwd"`    // 项目根（用户点自动登记用；缺省回退 ZCODE_PROJECT_DIR）
}

// traceDataDir 台账库数据目录（测试可替换；生产=paths.DBDir()）。
var traceDataDir = paths.DBDir

// traceProjectDir --dir 传入的项目根（可选；缺省用 payload cwd/环境变量）。
var traceProjectDir string

// recordTraceIntake 自动登记用户新点到项目台账库（UserPromptSubmit 事件）。
// 无 cwd/任何异常静默（fail-open，绝不拦截用户消息）。cwd 可能是项目子目录：
// 先向上找最近有台账库的祖先（≤8 层，已有库优先、绝不另建）；找不到时再
// 向上找含 .git 的目录（文件或目录皆可，≤8 层）自动建库并登记；非 git 目录
// 不建库（避免乱建库）。
func recordTraceIntake(in *hookIn) {
	defer func() { _ = recover() }()
	root := strings.TrimSpace(in.Cwd)
	if root == "" {
		root = strings.TrimSpace(traceProjectDir)
	}
	if root == "" {
		root = strings.TrimSpace(os.Getenv("ZCODE_PROJECT_DIR"))
	}
	if root == "" {
		if wd, werr := os.Getwd(); werr == nil {
			root = wd
		}
	}
	if root == "" {
		return
	}
	start := root
	for i := 0; i < 8 && root != ""; i++ {
		st, err := ledger.OpenExisting(traceDataDir(), root)
		if err == nil {
			defer st.Close()
			_, _, _ = st.RecordIntake(in.SessionID, in.Prompt)
			return
		}
		parent := filepath.Dir(root)
		if parent == root {
			break
		}
		root = parent
	}
	// 无已有库：从原始根向上找 git 仓库根自动建库（非 git 目录不建库）。
	for i := 0; i < 8 && start != ""; i++ {
		if _, err := os.Stat(filepath.Join(start, ".git")); err == nil {
			st, oerr := ledger.Open(traceDataDir(), start)
			if oerr != nil {
				return
			}
			defer st.Close()
			_, _, _ = st.RecordIntake(in.SessionID, in.Prompt)
			return
		}
		parent := filepath.Dir(start)
		if parent == start {
			break
		}
		start = parent
	}
}

type sessionWatermark struct {
	LastRowid int64 `json:"last_rowid"`
	Updated   int64 `json:"updated_unix"`
}

type stateFile struct {
	Sessions map[string]sessionWatermark `json:"sessions"`
}

const (
	maxPerMsg  = 2000 // 单条留言截断，防超长粘贴挤占上下文
	maxTotal   = 4000 // 注入总上限
	maxRows    = 20   // 单次最多注入条数，余下留待下个工具间隙
	stateLimit = 200  // 水位会话数上限，超限剪最旧，防状态文件无限膨胀

	lockRetry = 25              // 锁获取重试次数（25×20ms=500ms 上限，hook 总超时 5s）
	lockStale = 3 * time.Second // 超此时长的锁视为残留（持有者已死），偷锁

	// UserPromptSubmit 防重拦截参数（2026-10-18 排水防重）。
	injectedTTL     = 24 * time.Hour // 已注入行防重窗口（按 time_updated 毫秒比较）
	prefixMinRunes  = 16             // 前缀兜底阈值：互为前缀时较短方最少 rune 数（防巧合误拦/渲染差异漏拦）
	exactMinRunes   = 4              // 全等匹配下限：更短的重发视为合法新输入不拦（宁可漏拦）
	maxInjectedRows = 20             // 防重查询行数上限（同会话 24h 内通常 ≤3 条）

	// 初见锚定回退窗：窗内 admitted queue 行视为「起手消息后、首个工具边沿前」
	// 落库的在途留言，初见锚点回退使其仍可注入；更早的历史遗留仍锚住不灌。
	anchorWindow = 10 * time.Minute
)

// queuedMsg 一条仍在排队的用户留言（session_input 行的投影）。
// id 是业务主键（TEXT，形如 queue_<uuid>），T7 标记 UPDATE 按 id 定位；
// rowid 是 SQLite 物理行号，水位推进按 rowid（与既有水位文件语义一致）。
type queuedMsg struct {
	rowid int64
	id    string
	text  string
	at    time.Time
}

// queuePrefixes 「排队」任务的豁免前缀：中英文冒号/逗号（用户实测书写习惯，#3d8c381 后扩展）。
var queuePrefixes = []string{"排队：", "排队:", "排队，", "排队,"}

func isQueuePrefixed(text string) bool {
	for _, p := range queuePrefixes {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

func defaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
}

// defaultStatePath 并入 zb 后水位状态归数据根（原独立版 ~/.zcode_data/，
// 2026-10-09 起 paths.DataRoot()；两机跟随 zb 自身解析，路径变化仅致首跑重新锚定）。
func defaultStatePath() string {
	return filepath.Join(paths.DataRoot(), "zsteer-state.json")
}

// steerBusyTimeoutMs 读/写连接锁等待上限（毫秒）。2027-01-01 2000→400：steer
// 跑在 PostToolUse 热路径（以及注入后 T7 标记逐行写），每条等满 2s 会与
// posttool 其余源叠加越过注册超时；WAL 下极少等锁，等满即放弃（fail-open）。
const steerBusyTimeoutMs = 400

// steerRoDSN 只读连接 DSN；steerWriteDSN 注入标记写连接 DSN（无 mode=ro）。
func steerRoDSN(dbPath string) string {
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)", dbPath, steerBusyTimeoutMs)
}

func steerWriteDSN(dbPath string) string {
	return fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)", dbPath, steerBusyTimeoutMs)
}

// Run 是 zb steer 子命令入口（flag 解析 + process；仅 UserPromptSubmit 拦截
// 命中返回 2，其余恒 0）。
func Run(args []string, stdin io.Reader, stdout io.Writer) int {
	fs := flag.NewFlagSet("steer", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "session_input 所在 SQLite 库路径（读打开；注入成功后另开写连接做 T7 标记）")
	statePath := fs.String("state", defaultStatePath(), "水位状态文件路径")
	dirFlag := fs.String("dir", "", "项目根目录（用户点自动登记用；可选）")
	debug := fs.Bool("debug", false, "stderr 输出诊断信息")
	if err := fs.Parse(args); err != nil {
		return 0
	}
	traceProjectDir = strings.TrimSpace(*dirFlag)
	// home 供 stale 推导 tasks-index 路径（闲时票判据）；取不到时置空，消费侧
	// 见空 home 直接跳过判定——空串会让 filepath.Join 退化成 CWD 相对路径，
	// 可能误读无关库。
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return process(stdin, stdout, os.Stderr, *dbPath, *statePath, home, *debug)
}

// process 一切路径 exit 0。named return + defer recover：sqlite 纯 Go 转译层 panic
// 也兜成 0，兑现"任何内部错误静默"的契约承诺。stderr 独立成参供测试捕获
// （T7 标记结果/失败行无条件写 stderr，与 debug 诊断分流）。
func process(stdin io.Reader, stdout io.Writer, stderr io.Writer, dbPath, statePath, home string, debug bool) (rc int) {
	defer func() {
		if r := recover(); r != nil {
			if debug {
				fmt.Fprintf(stderr, "zb steer: panic recovered: %v\n", r)
			}
			rc = 0
		}
	}()

	// fail 静默吞掉一切错误：hook 故障的代价必须小于插话失效的代价
	fail := func(format string, a ...any) int {
		if debug {
			fmt.Fprintf(stderr, "zb steer: "+format+"\n", a...)
		}
		return 0
	}

	var in hookIn
	if err := json.NewDecoder(stdin).Decode(&in); err != nil {
		return fail("decode stdin: %v", err)
	}
	// 事件分流（2026-10-18 排水防重）：PostToolUse=现有注入逻辑（行为零变化）；
	// UserPromptSubmit=防重拦截；其他/缺省事件 exit 0——未注册的事件宁放行
	// 不误伤（exit 2 双语义：只有 UserPromptSubmit 分支的 exit 2 才是新拦截）。
	switch in.HookEvent {
	case "UserPromptSubmit":
		// 闲时任务运行中的用户插话先拦（2026-11-28）：拦截后不再走防重分支。
		if blockOffPeakInterrupt(&in, stderr, dbPath, home, debug) {
			return 2
		}
		if rc := blockDuplicatePrompt(&in, stderr, dbPath, debug); rc != 0 {
			return rc
		}
		// 用户新点自动登记（2026-12-24）：落项目台账库 trace_intakes，供
		// Stop hook 续跑提醒落实为 REQ+TC；fail-open 不改返回码。
		recordTraceIntake(&in)
		return 0
	case "PostToolUse":
		// fall through 到注入逻辑
	default:
		return fail("unsupported hook_event_name %q", in.HookEvent)
	}
	if in.SessionID == "" {
		return fail("stdin has no session_id")
	}

	// 闲时任务运行中不注入插话，也不推进水位：留言留队列，任务结束后由客户端
	// 排水正常送达（注入则「禁止插话」名存实亡）。只读 tasks-index；home 空
	// 跳过（防相对路径误读），查询错误显式按未运行处理（fail-open）；该分支
	// 任何路径恒 exit 0（PostToolUse 非零 exit 会让引擎 throw）。
	if home != "" {
		offPeak, err := stale.OffPeakSessionRunning(home, in.SessionID)
		if err != nil {
			if debug {
				fmt.Fprintf(stderr, "zb steer: offpeak query: %v\n", err)
			}
		} else if offPeak {
			return 0
		}
	}

	db, err := sql.Open("sqlite", steerRoDSN(dbPath))
	if err != nil {
		return fail("open db: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// 状态文件读-改-写全程持锁：引擎并行工具批次会并发拉起多个 hook 实例，
	// 无锁时后写者整体覆盖前写者——其他会话水位丢失→重新锚定→在途留言被静默跳过。
	// 拿不到锁（500ms 内）则裸跑（fail-open）：最坏同会话重复注入一次，绝不阻塞。
	release, locked := acquireStateLock(statePath, debug)
	if release != nil {
		defer release()
	}
	_ = locked

	st, err := loadState(statePath)
	if err != nil {
		return fail("load state: %v", err)
	}

	wm, seen := st.Sessions[in.SessionID]
	if !seen {
		// 初见会话：水位锚定该会话当前最大 rowid，只对"今后到达"的排队消息生效，
		// 避免把部署前遗留的历史 admitted 行一次性灌进会话。
		// 但锚定有吞话副作用：客户端先落库会话消息、steer hook 首触在首个工具
		// 边沿，之间到达的插话会被 MAX 锚点永久跳过（实测滞留 2h）——锚定前先
		// 查 anchorWindow 内的 admitted 在途留言，命中则锚点回退到其前一行使其
		// 仍可注入（下个工具边沿注入）；更早的历史遗留仍锚住不灌。查询出错
		// 静默回落 MAX 锚定（fail 静默契约，禁 panic）。
		var anchor int64
		var minInFlight int64
		err := db.QueryRow(
			`SELECT COALESCE(MIN(rowid),0) FROM session_input
			 WHERE session_id=? AND kind='sendText' AND delivery='queue' AND status='admitted' AND time_created>?`,
			in.SessionID, time.Now().UnixMilli()-anchorWindow.Milliseconds()).Scan(&minInFlight)
		if err == nil && minInFlight > 0 {
			anchor = minInFlight - 1
		} else if qerr := db.QueryRow(
			`SELECT COALESCE(MAX(rowid),0) FROM session_input WHERE session_id=?`,
			in.SessionID).Scan(&anchor); qerr != nil {
			return fail("anchor: %v", qerr)
		}
		st.Sessions[in.SessionID] = sessionWatermark{LastRowid: anchor, Updated: time.Now().Unix()}
		if err := mergeAndSave(statePath, st); err != nil {
			return fail("save state: %v", err)
		}
		return fail("first sight, anchored at rowid=%d (locked=%v)", anchor, locked)
	}

	rows, err := db.Query(
		`SELECT rowid, id, time_created, payload FROM session_input
		 WHERE session_id=? AND kind='sendText' AND delivery='queue' AND status='admitted' AND rowid>?
		 ORDER BY rowid LIMIT ?`,
		in.SessionID, wm.LastRowid, maxRows)
	if err != nil {
		return fail("query: %v", err)
	}
	defer rows.Close()

	var msgs []queuedMsg
	var maxRowid int64 = wm.LastRowid
	for rows.Next() {
		var (
			m         queuedMsg
			createdMs int64
			payload   string
		)
		if err := rows.Scan(&m.rowid, &m.id, &createdMs, &payload); err != nil {
			return fail("scan: %v", err)
		}
		if m.rowid > maxRowid {
			maxRowid = m.rowid
		}
		var p struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			continue // payload 非预期形状的行跳过，不因此丢弃其余留言
		}
		m.text = p.Text
		m.at = time.UnixMilli(createdMs)
		// 「排队」前缀（中英文冒号/逗号均可）= 用户要求该消息走正常排队投递
		// （等当前任务完成后执行），跳过提前注入；rowid 仍计入水位，不会二次处理。
		if isQueuePrefixed(m.text) {
			continue
		}
		if m.text != "" {
			msgs = append(msgs, m)
		}
	}
	if err := rows.Err(); err != nil {
		return fail("rows: %v", err)
	}

	if len(msgs) == 0 {
		// 无新留言也可能因消息已被正式投递（status 变 promoted）：
		// 水位推进到 maxRowid 即可，正式投递本身就是送达，无需注入。
		if maxRowid != wm.LastRowid {
			st.Sessions[in.SessionID] = sessionWatermark{LastRowid: maxRowid, Updated: time.Now().Unix()}
			if err := mergeAndSave(statePath, st); err != nil {
				return fail("save state: %v", err)
			}
		}
		return 0
	}

	ctx, injected := buildContext(msgs)
	out, err := json.Marshal(map[string]string{"additionalContext": ctx})
	if err != nil {
		return fail("marshal: %v", err)
	}
	fmt.Fprintln(stdout, string(out))

	// 水位只推进到"已实际注入"的边界：截断时未注入消息留在下一间隙重扫，
	// 否则注入文案承诺的"下个间隙继续送达"变成谎言（评审 blocker，2026-10-02）。
	// 全部注入完推进到 maxRowid（尾部的豁免/解析失败行一并越过）——语义沿用
	// 原 buildContext 第二返回值，2026-10-11 起改为调用点计算（T7）。
	nextRowid := maxRowid
	if len(injected) < len(msgs) {
		nextRowid = injected[len(injected)-1].rowid
	}
	st.Sessions[in.SessionID] = sessionWatermark{LastRowid: nextRowid, Updated: time.Now().Unix()}
	if err := mergeAndSave(statePath, st); err != nil {
		return fail("save state: %v", err)
	}

	// T7：注入已送达（stdout 写出成功）→ 把实际注入的行标 cancelled，防客户端
	// 二次派发。放在水位落盘之后：标记是增强，慢（busy_timeout 最坏 400ms/行）或
	// 失败都不影响已落盘的水位与退出码（fail-open，安全依据见包注释）。
	markInjected(dbPath, in.SessionID, injected, stderr)
	return 0
}

// buildContext 组装注入文本，并返回**实际注入**的行（保持 msgs 顺序的前缀子集）：
//   - 全部注入完 → 返回整个 msgs（调用点据此把水位推进到 maxRowid，越过尾部
//     的前缀豁免/解析失败行）；
//   - 因 maxTotal 截断 → 前缀到最后一条已注入消息为止，其余下间隙续送（未注入
//     行不进返回值，T7 标记与水位推进都以它为准）。
func buildContext(msgs []queuedMsg) (string, []queuedMsg) {
	total := 0
	var b []byte
	lastIdx := -1
	for i, m := range msgs {
		text := truncateRunes(m.text, maxPerMsg)
		if total+len(text) > maxTotal && i > 0 {
			b = append(b, []byte(fmt.Sprintf("\n（其余 %d 条留言下个间隙继续送达）", len(msgs)-i))...)
			break
		}
		line := fmt.Sprintf("【用户运行中留言 %s】%s\n（此留言是用户在任务运行期间从聊天框发出、提前送达的补充指示：立即阅读并服从，与当前方向冲突时马上调整。）\n（防重复硬约束：若稍后收到本留言的正式版重复送达——它已被处理，**禁**再执行/再分析/再答复核问题；只允许回一行「已确认：<留言前 12 字>…」即止，除非正式版内容有实质增补。）\n",
			m.at.Format("15:04:05"), text)
		b = append(b, []byte(line)...)
		total += len(text)
		lastIdx = i
	}
	return string(b), msgs[:lastIdx+1]
}

// markInjected T7 收尾（2026-11-30 修订）：把本轮实际注入的行打上
// status_reason='zb-steer-injected' + time_updated=注入时刻，**不改变 status**
// ——队列项保持可投递，未确认消费时客户端排水仍能重新派发（见包注释）。
// fail-open：注入已送达，标记只是增强——打开/写入失败逐行落 stderr 一行继续
// 其余，最后汇总 N/M，绝不影响退出码；status 已非 admitted 的行（客户端抢先
// 投递/移除）RowsAffected=0 不计失败。
func markInjected(dbPath, sessionID string, injected []queuedMsg, stderr io.Writer) {
	if len(injected) == 0 {
		return
	}
	// 写连接与读连接同库同模式，去 mode=ro；busy_timeout 收紧到 400ms
	// （2027-01-01，见 steerBusyTimeoutMs）：注入后 T7 标记逐行写，锁忙时
	// 宁可放弃标记（fail-open，水位已落盘）也不能叠加击穿注册超时。
	wdb, err := sql.Open("sqlite", steerWriteDSN(dbPath))
	if err != nil {
		fmt.Fprintf(stderr, "zb steer: open write db: %v\n", err)
		return
	}
	defer wdb.Close()
	wdb.SetMaxOpenConns(1)

	marked := 0
	for _, m := range injected {
		res, err := wdb.Exec(
			`UPDATE session_input SET status_reason='zb-steer-injected', time_updated=? WHERE id=? AND session_id=? AND status='admitted'`,
			time.Now().UnixMilli(), m.id, sessionID)
		if err != nil {
			fmt.Fprintf(stderr, "zb steer: mark %s failed: %v\n", m.id, err)
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			marked++
		}
	}
	fmt.Fprintf(stderr, "zb steer: marked %d/%d injected rows as cancelled\n", marked, len(injected))
}

// ---- UserPromptSubmit 防重拦截（2026-10-18 排水防重）----

// blockDuplicatePrompt 拦截排水的重复派发：客户端回合结束 auto-drain 的
// promoteSessionInput 是无条件 UPDATE（无 status 过滤，zcode.cjs off≈1593400
// 实证），注入标记拦不住。排水的派发必经 executeTurn 开头的
// runUserPromptSubmitHooks，本分支在该事件命中「本工具注入过的行」时 exit 2
// → continue:false → 回合以 stderr 原因直接完成、零模型请求。
//
// 2026-11-30 修订——拦截前必须确认「已消费」：注入标记只证明 additionalContext
// 写出成功，不证明模型读到（回合中断/客户端丢弃皆可能）。判据=注入时刻
// time_updated ≤ 本会话最近一条主线完成请求的 started_at（与 statusbar
// 已消费清单同口径）：未确认消费时放行排水（客户端重新投递，宁可重复一次
// 不丢输入）；确认后才拦截。匹配条件全 AND + 子查询（误拦=吞用户消息，
// 代价高于漏拦，任何不确定 exit 0 放行）：本会话 + status_reason=
// 'zb-steer-injected' + status IN (admitted, cancelled, promoted)（修订后
// 注入行保持 admitted；旧库残留 cancelled/promoted 两态都收）+ time_updated
// 24h 内 + 已确认消费。不引入 state 指纹文件，零新增状态。
func blockDuplicatePrompt(in *hookIn, stderr io.Writer, dbPath string, debug bool) (rc int) {
	defer func() {
		if r := recover(); r != nil {
			if debug {
				fmt.Fprintf(stderr, "zb steer(ups): panic recovered: %v\n", r)
			}
			rc = 0
		}
	}()

	fail := func(format string, a ...any) int {
		if debug {
			fmt.Fprintf(stderr, "zb steer(ups): "+format+"\n", a...)
		}
		return 0
	}

	if in.SessionID == "" || in.Prompt == "" {
		return fail("missing session_id or prompt")
	}
	norm := normalizePrompt(in.Prompt)
	if norm == "" {
		return fail("prompt empty after normalize")
	}

	// ZCode db 是客户端持有写锁的 SQLite：只读打开 + 查询出错一律 fail-open
	// 放行（宁漏拦不误拦）；锁等待 400ms（见 steerBusyTimeoutMs）。
	db, err := sql.Open("sqlite", steerRoDSN(dbPath))
	if err != nil {
		return fail("open db: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.Query(
		`SELECT payload FROM session_input
		 WHERE session_id=?1 AND status_reason='zb-steer-injected'
		   AND status IN ('admitted','cancelled','promoted') AND time_updated>?2
		   AND time_updated <= (SELECT MAX(mu.started_at) FROM model_usage mu
		                        WHERE mu.session_id=?1
		                          AND +mu.query_source=?3 AND +mu.status=?4)
		 ORDER BY rowid DESC LIMIT ?5`,
		in.SessionID, time.Now().Add(-injectedTTL).UnixMilli(), "main_turn", "completed", maxInjectedRows)
	if err != nil {
		return fail("query: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return fail("scan: %v", err)
		}
		var p struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			continue // payload 非预期形状的行跳过，与注入侧同口径
		}
		if promptMatches(norm, normalizePrompt(p.Text)) {
			// stderr 即客户端展示给用户的 block reason（须看得懂发生了什么）
			fmt.Fprintln(stderr, "zb steer：该留言已在运行中注入执行过，已拦截重复派发")
			return 2
		}
	}
	if err := rows.Err(); err != nil {
		return fail("rows: %v", err)
	}
	return 0
}

// ---- 闲时任务插话拦截（2026-11-28）----

// upsOffPeakBlockMsg UserPromptSubmit 拦截文案（stderr 即客户端 block reason，
// 须单行）。内容说明为什么拦与如何中止——不引入时间数字/「新开会话」表述
// （11-27 文案契约）。
const upsOffPeakBlockMsg = "【zb】闲时任务运行中，插话已拦截（本条消息未送达）：运行中发消息会把任务剩余部分拽到当前套餐/模型，套餐额度耗尽时请求报错会直接终止整个闲时任务。请等任务结束后再发；确需中止请关闭 ZCode 强制中断。"

// blockOffPeakInterrupt 闲时任务运行中拦截用户插话：运行中发消息会把任务
// 剩余部分拽到当前套餐/模型，套餐额度耗尽→请求报错→整个闲时任务终止。
// 判定链 fail-open（误拦=用户消息发不出/任务启动即死，代价远高于漏拦）：
// 无 running 票→放行；session_input 匹配不到→放行；匹配行命中任一任务派发
// 豁免→放行（a sourceCommandId 前缀 zcode- / b clientId 前缀 host-services- /
// d 与 off_peak_tasks.prompt 任务原文匹配）。三条独立路径任一成立即放行——
// 判据不押 zcode- 单一实现细节（ZCode 未来可能改派发器 ID 规则）。
// 只读两库，零写副作用（不标 cancelled、不写状态）。
func blockOffPeakInterrupt(in *hookIn, stderr io.Writer, dbPath, home string, debug bool) bool {
	if in.SessionID == "" || in.Prompt == "" || home == "" {
		return false
	}
	taskPrompt, running, err := stale.OffPeakRunningTaskPrompt(home, in.SessionID)
	if err != nil {
		if debug {
			fmt.Fprintf(stderr, "zb steer(ups): offpeak query: %v\n", err)
		}
		return false
	}
	if !running {
		return false
	}
	scid, clientID, found := promptOrigin(dbPath, in.SessionID, in.Prompt)
	if !found {
		return false // 无匹配行=消息尚未落库或形状不符，放行
	}
	// 任务派发三豁免（任一成立即放行）。原 c「intent.inputOrigin 缺失」已删除
	// （2026-11-28 真库实证：inputOrigin 只存在于 queue 用户行，startNow 用户
	// 行从不存在，不能作为任务派发证据——保留会把 startNow 用户消息全放行）。
	if strings.HasPrefix(strings.TrimSpace(scid), "zcode-") {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(clientID), "host-services-") {
		return false
	}
	if strings.TrimSpace(taskPrompt) != "" &&
		promptMatches(normalizePrompt(in.Prompt), normalizePrompt(taskPrompt)) {
		return false
	}
	fmt.Fprintln(stderr, upsOffPeakBlockMsg)
	return true
}

// promptOrigin 在 session_input 本会话的 sendText 行中，找与 prompt 匹配的
// 最新一行（rowid 倒序首命中），返回其 intent 两字段——判定输入来源：用户
// 输入为普通 UUID + client-*，闲时任务派发为 'zcode-sess_<sid>' 或
// host-services-*（真库取证见计划 2026-11-28）。只读；库打不开/查询错/解析错
// 一律 found=false fail-open。
//
// kind='sendText' 白名单：系统通知行（backgroundNotification 等）payload 只有
// originMeta/taskId/text、无 intent，若参与判定会被误当插话拦下——后台命令
// 完成通知的排水派发一旦走 UserPromptSubmit 就被吞，后台结果进不了 agent。
// 白名单外 kind 一律不参与判定（漏拦方向，安全）。
func promptOrigin(dbPath, sessionID, prompt string) (scid, clientID string, found bool) {
	if sessionID == "" || prompt == "" {
		return "", "", false
	}
	norm := normalizePrompt(prompt)
	if norm == "" {
		return "", "", false
	}
	db, err := sql.Open("sqlite", steerRoDSN(dbPath))
	if err != nil {
		return "", "", false
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// 时间窗不可用：用户插话走 queue 排队，turn 可能跑 20~40 分钟，插话行从
	// 落库到排水派发（UserPromptSubmit 触发）可晚于落库任意久（turn 时长
	// 决定）——按 time_created 过滤会把老行滤掉→匹配不到→fail-open 放行
	// →「禁止插话」失效。rowid 倒序 + LIMIT 已足够：任务运行中输入行稀疏，
	// 本次插话行必在最近 maxInjectedRows 行内；取最新匹配行语义不变。
	rows, err := db.Query(
		`SELECT payload FROM session_input
		 WHERE session_id=? AND kind='sendText'
		 ORDER BY rowid DESC LIMIT ?`,
		sessionID, maxInjectedRows)
	if err != nil {
		return "", "", false
	}
	defer rows.Close()

	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return "", "", false
		}
		var p struct {
			Text   string `json:"text"`
			Intent struct {
				SourceCommandID string `json:"sourceCommandId"`
				ClientID        string `json:"clientId"`
			} `json:"intent"`
		}
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			continue // payload 非预期形状的行跳过，与注入/防重同口径
		}
		if promptMatches(norm, normalizePrompt(p.Text)) {
			return p.Intent.SourceCommandID, p.Intent.ClientID, true
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", false
	}
	return "", "", false
}

// normalizePrompt 文本归一化：trim + 连续空白折叠为单空格。payload text 可能
// 含 emoji/CRLF（手机消息），归一化比对禁字节全等。
func normalizePrompt(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// promptMatches 归一化文本匹配：全等（≥4 rune），或一方是另一方前缀且较短方
// ≥16 rune（阈值双防：太短易巧合误拦，太长对长消息渲染差异漏拦）。全等下限
// 4 rune：2~3 字短指令（"继续"/"看一下"）窗口内重发属合法输入，宁可漏拦不吞
// 消息（reviewer P1）。空文本永不构成匹配证据（调用方另有空 prompt 入口守卫）。
func promptMatches(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return utf8.RuneCountInString(a) >= exactMinRunes
	}
	short, long := a, b
	if len(short) > len(long) {
		short, long = long, short
	}
	return strings.HasPrefix(long, short) && utf8.RuneCountInString(short) >= prefixMinRunes
}

// truncateRunes 按字节上限截断但落在 UTF-8 边界上：字节劈开多字节 rune 会产出
// 非法 UTF-8，json.Marshal 将其替换为 U+FFFD 尾部乱码。
func truncateRunes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut-- // 回退到续字节的起始边界
	}
	return s[:cut] + "…（已截断）"
}

// acquireStateLock O_CREATE|O_EXCL 锁文件（Windows/Unix 通用，免 CGO）。
// 陈旧锁（>lockStale 未释放=持有者已死）偷走重试；重试耗尽返回 nil 走 fail-open。
func acquireStateLock(statePath string, debug bool) (release func(), locked bool) {
	lockPath := statePath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, false
	}
	for i := 0; i < lockRetry; i++ {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return func() { os.Remove(lockPath) }, true
		}
		if fi, serr := os.Stat(lockPath); serr == nil && time.Since(fi.ModTime()) > lockStale {
			os.Remove(lockPath) // 残留锁：持有者已死，偷锁重试
			continue
		}
		time.Sleep(20 * time.Millisecond)
	}
	if debug {
		fmt.Fprintf(os.Stderr, "zb steer: state lock busy, proceeding without lock (fail-open)\n")
	}
	return nil, false
}

func loadState(path string) (*stateFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &stateFile{Sessions: map[string]sessionWatermark{}}, nil
		}
		return nil, err
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		// 状态文件损坏按空状态重启：代价只是可能重复注入一次，好于拒绝工作
		return &stateFile{Sessions: map[string]sessionWatermark{}}, nil
	}
	if st.Sessions == nil {
		st.Sessions = map[string]sessionWatermark{}
	}
	return &st, nil
}

// mergeAndSave 写前重读磁盘态并入本进程的会话更新：与锁双保险——
// 偷锁/裸跑场景下两写者并发，整体覆盖仍可能吞掉对方 key，合并后只覆盖自己 key。
func mergeAndSave(path string, st *stateFile) error {
	fresh, err := loadState(path)
	if err == nil {
		for k, v := range st.Sessions {
			fresh.Sessions[k] = v
		}
		st = fresh
	}
	pruneState(st)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	// tmp 唯一命名：固定名并发写 + rename 可落盘半截 JSON → loadState 全量重置
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path) // 原子替换（Windows 走 MoveFileEx REPLACE_EXISTING）
}

// pruneState 限制水位会话数，防止长期使用后状态文件膨胀。
func pruneState(st *stateFile) {
	if len(st.Sessions) <= stateLimit {
		return
	}
	type kv struct {
		k string
		v sessionWatermark
	}
	var list []kv
	for k, v := range st.Sessions {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].v.Updated < list[j].v.Updated })
	for _, e := range list[:len(list)/2] {
		delete(st.Sessions, e.k)
	}
}
