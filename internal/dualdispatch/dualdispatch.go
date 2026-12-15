// Package dualdispatch 实现 PostToolUse「双派提醒」判定核：
// 主会话非 DS 模型时，派发 scout/reviewer/architect 等带副本的源代理若未同轮并发
// 加派对应 -ds 副本，返回一条 additionalContext 提醒；全链路 fail-open（任何
// IO/解析/查询异常均静默返回空串，绝不阻塞或污染工具调用）。
package dualdispatch

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"zb/internal/paths"
)

const (
	// StateFileName 是数据根下的双派状态 JSONL 文件名（与 steer/delivery hint
	// 同口径，落 paths.DataRoot() 或 --data 父目录）。
	StateFileName = "dualdispatch-state.jsonl"

	// KindDispatch 表示一次源代理或副本代理派发留痕。
	KindDispatch = "dispatch"
	// KindReminded 表示已向同一 (session, 源代理) 发送过双派提醒（用于去重）。
	KindReminded = "reminded"
	// KindPaired 表示已向同一 (session, 源代理) 发送过双派成对提醒（用于去重）。
	KindPaired = "paired"

	// LookbackWindow 回看窗口：同 session 窗内已有对应副本 dispatch 即判合规（发成对提醒）。
	LookbackWindow = 180 * time.Second
	// RemindCooldown 提醒去重窗口：同 (session, 源代理) 窗内只提醒一次。
	RemindCooldown = 600 * time.Second
	// PollInterval 同轮并发派发时的短轮询间隔。
	PollInterval = 250 * time.Millisecond
	// PollTimeout 短轮询总上限（PostToolUse hook 注册 timeoutMs=5000，留足余量
	// 确保整进程低于 3.5s）。
	PollTimeout = 2500 * time.Millisecond
	// DBBusyTimeoutMs 只读查询 ZCode SQLite 的 busy_timeout（ms）。WAL 只读无需
	// 2s，控制在 300ms 避免与 PollTimeout 叠加撞 hookTimeoutMs=5000。
	DBBusyTimeoutMs = 300

	// maxStateReadBytes 状态文件尾读上限（字节），防历史文件无限增长拖慢 hook。
	maxStateReadBytes = 256 * 1024
)

// StateRecord 是状态 JSONL 的单行结构（O_APPEND 单行写）。
type StateRecord struct {
	Ts      int64  `json:"ts"`
	Session string `json:"session"`
	Agent   string `json:"agent"`
	Kind    string `json:"kind"`
}

// Options 控制双派检查的路径、窗口与可注入时钟/查询（零值取生产默认常量）。
type Options struct {
	AgentsDir      string
	StatePath      string
	ZCodeDB        string
	LookbackWindow time.Duration
	RemindCooldown time.Duration
	PollInterval   time.Duration
	PollTimeout    time.Duration
	// Pairs 门控三源开关：nil=未配置（保持库的独立可用性=全开，向后兼容）；
	// 非 nil 时只对 Enabled 的源生效（生产接线恒传 LoadPairConfig 结果=默认关）。
	Pairs         *PairConfig
	Now           func() time.Time
	Sleep         func(time.Duration)
	MainModelFunc func(dbPath, sessionID string) string
}

// DefaultStatePath 返回状态文件缺省路径（数据根下，对齐 steer defaultStatePath 约定）。
func DefaultStatePath() string {
	return filepath.Join(paths.DataRoot(), StateFileName)
}

// StatePath 按 --data 口径计算状态文件路径：dataDir 非空取其父目录（数据根），
// 空则回落 DefaultStatePath（与 posttool 内 hostRoot/deliveryState 同口径）。
func StatePath(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return DefaultStatePath()
	}
	return filepath.Join(filepath.Dir(dataDir), StateFileName)
}

// Twins 扫描 agentsDir 下 *.md 的 frontmatter，按 `base: <源>` 建立「源名 → 副本列表」映射。
// 仅收录 base 非空且 model 非空的副本（防无 model 副本导致 DS 豁免失效）；每个源的副本列表
// 按「-ds 后缀优先、其余按字典序」稳定排序。跳过无 frontmatter、未闭合、畸形或无 base 的
// 文件；目录不存在时返回空 map 且无错误。
func Twins(agentsDir string) (map[string][]string, error) {
	out := map[string][]string{}
	if strings.TrimSpace(agentsDir) == "" {
		return out, nil
	}
	ents, err := os.ReadDir(agentsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, fmt.Errorf("读 agents 目录 %s: %w", agentsDir, err)
	}
	seen := map[string]map[string]bool{}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		stem, ok := strings.CutSuffix(e.Name(), ".md")
		if !ok || !validAgentToken(stem) {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(agentsDir, e.Name()))
		if rerr != nil {
			continue // 单文件读取失败跳过，不阻断其他定义
		}
		vals, fmOK := parseFrontmatter(string(raw))
		if !fmOK {
			continue
		}
		base := vals["base"]
		if !validAgentToken(base) {
			continue
		}
		if ExtractModelID(vals["model"]) == "" {
			continue // 无 model 副本不收录，避免 DS 豁免失效
		}
		twin := vals["name"]
		if twin == "" {
			twin = stem
		}
		if !validAgentToken(twin) || twin == base {
			continue
		}
		if seen[base] == nil {
			seen[base] = map[string]bool{}
		}
		if !seen[base][twin] {
			seen[base][twin] = true
			out[base] = append(out[base], twin)
		}
	}
	for base := range out {
		list := out[base]
		sort.Slice(list, func(i, j int) bool {
			di := strings.HasSuffix(list[i], "-ds")
			dj := strings.HasSuffix(list[j], "-ds")
			if di != dj {
				return di
			}
			return list[i] < list[j]
		})
	}
	return out, nil
}

// TwinModel 读取副本代理 frontmatter 中的 model，取最后一个 '/' 之后的 modelId；
// 读不到或路径非法时返回空串。
func TwinModel(agentsDir, twinName string) string {
	if strings.TrimSpace(agentsDir) == "" || !validAgentToken(twinName) {
		return ""
	}
	// 优先按约定文件名 <twinName>.md 直接读取，避免扫目录。
	direct := filepath.Join(agentsDir, twinName+".md")
	if raw, err := os.ReadFile(direct); err == nil {
		if vals, ok := parseFrontmatter(string(raw)); ok {
			return ExtractModelID(vals["model"])
		}
		return ""
	}
	// 兜底：frontmatter 的 name 与文件名不同时扫目录匹配。
	ents, err := os.ReadDir(agentsDir)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(agentsDir, e.Name()))
		if rerr != nil {
			continue
		}
		vals, ok := parseFrontmatter(string(raw))
		if ok && vals["name"] == twinName {
			return ExtractModelID(vals["model"])
		}
	}
	return ""
}

// ExtractModelID 提取模型字符串中最后一个 '/' 之后的 modelId；无 '/' 返回去空白后的原串。
func ExtractModelID(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return ""
	}
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		return strings.TrimSpace(m[i+1:])
	}
	return m
}

// QueryMainModel 只读打开 ZCode db，查询指定会话最近一条已完成的 main_turn 的 model_id。
// 查询失败、库缺失、表不存在或无行时一律返回空串（按未知模型静默 fail-open）。
func QueryMainModel(dbPath, sessionID string) string {
	dbPath = strings.TrimSpace(dbPath)
	sessionID = strings.TrimSpace(sessionID)
	if dbPath == "" || sessionID == "" {
		return ""
	}
	if fi, err := os.Stat(dbPath); err != nil || fi.IsDir() {
		return ""
	}
	db, err := sql.Open("sqlite", roDSN(dbPath))
	if err != nil {
		return ""
	}
	defer db.Close()
	var modelID sql.NullString
	err = db.QueryRow(
		`SELECT model_id FROM model_usage WHERE session_id=? AND query_source='main_turn' AND status='completed' ORDER BY started_at DESC LIMIT 1`,
		sessionID,
	).Scan(&modelID)
	if err != nil || !modelID.Valid {
		return ""
	}
	return strings.TrimSpace(modelID.String)
}

// FormatReminder 构造单行双派提醒文案（遵循注入契约：无时间数字、无「新开会话」、无「上下文水位」）。
func FormatReminder(src, twin string) string {
	return fmt.Sprintf(
		"【zb 双派】本次派发了 %s，未同轮派 %s。规则：主会话不是 DS 时，派 scout/reviewer/architect 须同轮并发加派对应 -ds 副本，两份结果对照取用；副本失败用另一份，不重试。现在补派 %s 即可。",
		src, twin, twin,
	)
}

// FormatPairedReminder 构造源代理与副本已同轮派出时的成对提醒文案（遵循注入契约：
// 单行、无数字、无「新开会话」、无「上下文水位」）。
func FormatPairedReminder(src, twin string) string {
	return fmt.Sprintf(
		"【zb 双派】%s 与 %s 已同轮派出。两份结果回来后先对照：结论一致直接采用；若结论或严重度有实质分歧（如一份说通过、另一份说必须修），只针对分歧点派一轮只读短复核（带双方相反结论与证据查证），不要整份重跑。",
		src, twin,
	)
}

// Record 在 PreToolUse 放行时前置落盘一条 dispatch 记录，根治 blocking 模式下
// 同轮并发子代理先后返回导致 PostToolUse 轮询超时误报。全 fail-open（不返回 error，
// 任何异常/panic 静默）；仅当 agent 是双派源代理或任一副本代理、且（Pairs
// 非 nil 时）所属源已开启时写入，其余零写入早退。
func Record(sessionID, agent string, opts Options) {
	defer func() { _ = recover() }()
	sessionID = strings.TrimSpace(sessionID)
	agent = strings.TrimSpace(agent)
	if sessionID == "" || agent == "" || strings.TrimSpace(opts.AgentsDir) == "" {
		return
	}
	twins, err := Twins(opts.AgentsDir)
	if err != nil || len(twins) == 0 {
		return
	}
	src := SourceOf(agent, twins)
	if src == "" {
		return
	}
	// 门控：配置存在且该源未开启 → 零写入早退（生产默认关）。
	if opts.Pairs != nil && !opts.Pairs.Enabled(src) {
		return
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	statePath := strings.TrimSpace(opts.StatePath)
	if statePath == "" {
		statePath = DefaultStatePath()
	}
	_ = appendRecord(statePath, StateRecord{
		Ts:      nowFn().UnixMilli(),
		Session: sessionID,
		Agent:   agent,
		Kind:    KindDispatch,
	})
}

// Check 执行双派提醒完整判定，返回提醒文案（静默返回空串）。
//
// 判定顺序：
//  0. Pairs 非 nil 且 agent 所属源未开启 → 静默（零读写，不创建状态文件）；
//  1. agent 既不是源代理也不是副本代理 → 静默，不写状态；
//  2. 追加一条 dispatch 记录（源代理与副本代理均落盘，使同轮并发的两个 hook 进程彼此可见）；
//     若 agent 是副本代理，落盘后即静默返回；
//  3. 查主会话模型：未知（空串）静默；与任一副本 modelId 不分大小写相同（DS 主会话）静默；
//  4. 回看窗口内同 session 已有任一副本 dispatch → 发成对提醒（同 (session, 源) 冷却窗内去重）；
//  5. 短轮询等待任一副本 dispatch 出现，出现即发成对提醒（同上去重）；
//  6. 仍无副本且去重窗内未提醒过同 (session, 源) → 追加 reminded 记录并返回提醒文案（首选 twins[0]）。
//
// 任何 IO/解析/查询异常或 panic 一律静默返回空串（fail-open）。
func Check(sessionID, agent string, opts Options) (msg string) {
	defer func() {
		if recover() != nil {
			msg = ""
		}
	}()
	sessionID = strings.TrimSpace(sessionID)
	agent = strings.TrimSpace(agent)
	if sessionID == "" || agent == "" || strings.TrimSpace(opts.AgentsDir) == "" {
		return ""
	}
	twins, err := Twins(opts.AgentsDir)
	if err != nil || len(twins) == 0 {
		return ""
	}
	twinList, isSrc := twins[agent]
	// 1. 与双派无关的代理（如 coder/tester）：零写入早退。
	src := SourceOf(agent, twins)
	if src == "" {
		return ""
	}
	// 门控：配置存在且该源未开启 → 零读写早退（不创建状态文件，生产默认关）。
	if opts.Pairs != nil && !opts.Pairs.Enabled(src) {
		return ""
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = time.Sleep
	}
	mainModelFn := opts.MainModelFunc
	if mainModelFn == nil {
		mainModelFn = QueryMainModel
	}
	lookback := opts.LookbackWindow
	if lookback <= 0 {
		lookback = LookbackWindow
	}
	cooldown := opts.RemindCooldown
	if cooldown <= 0 {
		cooldown = RemindCooldown
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = PollInterval
	}
	pollTimeout := opts.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = PollTimeout
	}
	statePath := strings.TrimSpace(opts.StatePath)
	if statePath == "" {
		statePath = DefaultStatePath()
	}
	// 成对提醒：命中副本时给源代理发一条；同 (session, 源) 冷却窗内去重，
	// 写状态失败静默返回空串（fail-open，与 reminded 同款）。
	pairedReminder := func(recs []StateRecord, twin string, nowMs int64) string {
		if hasRecent(recs, sessionID, src, KindPaired, nowMs-cooldown.Milliseconds()) {
			return ""
		}
		if err := appendRecord(statePath, StateRecord{
			Ts:      nowMs,
			Session: sessionID,
			Agent:   src,
			Kind:    KindPaired,
		}); err != nil {
			return ""
		}
		return FormatPairedReminder(src, twin)
	}

	// 2. 先写 dispatch 记录，确保并发启动的同轮 hook 进程能够观测到彼此。
	startNow := nowFn()
	if err := appendRecord(statePath, StateRecord{
		Ts:      startNow.UnixMilli(),
		Session: sessionID,
		Agent:   agent,
		Kind:    KindDispatch,
	}); err != nil {
		return ""
	}
	// 副本代理本身不触发提醒，落盘 dispatch 供源代理侧轮询发现即可。
	if !isSrc || len(twinList) == 0 {
		return ""
	}

	// 3. 主会话模型查询：未知静默；与任一副本模型相同（DS 主会话）豁免静默。
	mainModel := ExtractModelID(mainModelFn(opts.ZCodeDB, sessionID))
	if mainModel == "" {
		return ""
	}
	for _, t := range twinList {
		if tm := TwinModel(opts.AgentsDir, t); tm != "" && strings.EqualFold(mainModel, tm) {
			return ""
		}
	}

	// 4. 回看窗口检查（不设上界，兼容并发进程毫秒时钟略晚于 startNow）。
	lookbackCutoff := startNow.UnixMilli() - lookback.Milliseconds()
	recs, err := readRecords(statePath)
	if err != nil {
		return ""
	}
	if twin := recentAnyAgent(recs, sessionID, twinList, KindDispatch, lookbackCutoff); twin != "" {
		return pairedReminder(recs, twin, startNow.UnixMilli())
	}
	// 冷却期内无论轮询结果如何都不再提醒，提前退出省去无意义等待。
	if hasRecent(recs, sessionID, agent, KindReminded, startNow.UnixMilli()-cooldown.Milliseconds()) {
		return ""
	}

	// 5. 短轮询等待同轮并发派发的任一副本记录落盘。
	deadline := startNow.Add(pollTimeout)
	for {
		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			break
		}
		wait := pollInterval
		if remaining < wait {
			wait = remaining
		}
		sleepFn(wait)
		recs, err = readRecords(statePath)
		if err != nil {
			return ""
		}
		if twin := recentAnyAgent(recs, sessionID, twinList, KindDispatch, lookbackCutoff); twin != "" {
			return pairedReminder(recs, twin, nowFn().UnixMilli())
		}
	}

	// 6. 二次核对去重窗（防同源并发进程同时跑完轮询双写提醒），通过后写 reminded 并返回文案。
	remindNow := nowFn()
	if hasRecent(recs, sessionID, agent, KindReminded, remindNow.UnixMilli()-cooldown.Milliseconds()) {
		return ""
	}
	if err := appendRecord(statePath, StateRecord{
		Ts:      remindNow.UnixMilli(),
		Session: sessionID,
		Agent:   agent,
		Kind:    KindReminded,
	}); err != nil {
		return ""
	}
	return FormatReminder(agent, twinList[0])
}

func hasRecent(recs []StateRecord, sessionID, agent, kind string, cutoffMs int64) bool {
	for _, r := range recs {
		if r.Session == sessionID && r.Agent == agent && r.Kind == kind && r.Ts >= cutoffMs {
			return true
		}
	}
	return false
}

// recentAnyAgent 返回 agents 中首个在 cutoffMs 之后有指定 kind 记录的 agent 名；无命中返回空串。
func recentAnyAgent(recs []StateRecord, sessionID string, agents []string, kind string, cutoffMs int64) string {
	for _, a := range agents {
		if hasRecent(recs, sessionID, a, kind, cutoffMs) {
			return a
		}
	}
	return ""
}

func hasRecentAny(recs []StateRecord, sessionID string, agents []string, kind string, cutoffMs int64) bool {
	return recentAnyAgent(recs, sessionID, agents, kind, cutoffMs) != ""
}

func appendRecord(statePath string, rec StateRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(statePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func readRecords(statePath string) ([]StateRecord, error) {
	f, err := os.Open(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	truncated := false
	if fi.Size() > maxStateReadBytes {
		if _, err := f.Seek(fi.Size()-maxStateReadBytes, io.SeekStart); err != nil {
			return nil, err
		}
		truncated = true
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if truncated {
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			raw = raw[idx+1:]
		} else {
			return nil, nil
		}
	}
	var out []StateRecord
	sc := bufio.NewScanner(bytes.NewReader(raw))
	// 单行 JSON 很短，抬高上限防异常行截断扫描。
	sc.Buffer(make([]byte, 0, 4096), 256*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var r StateRecord
		if jerr := json.Unmarshal(line, &r); jerr != nil {
			continue // 跳过坏行，不拖垮整份状态
		}
		out = append(out, r)
	}
	if serr := sc.Err(); serr != nil {
		return nil, serr
	}
	return out, nil
}

func roDSN(path string) string {
	p := filepath.ToSlash(path)
	p = strings.NewReplacer(" ", "%20", "?", "%3F", "#", "%23").Replace(p)
	return fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)", p, DBBusyTimeoutMs)
}

// validAgentToken 校验代理名：非空且不含空白/路径分隔符/..（防御畸形 frontmatter 注入路径）。
func validAgentToken(s string) bool {
	if s == "" || strings.Contains(s, "..") {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n/\\:") {
		return false
	}
	return true
}

// parseFrontmatter 解析文件开头首个 --- 闭合区间内的零缩进键值（与 internal/agentdef 同口径，
// 零第三方依赖）。首行非 --- 或缺少闭合 --- 返回 ok=false。
func parseFrontmatter(s string) (map[string]string, bool) {
	lines := strings.Split(s, "\n")
	if len(lines) < 2 || !isFenceLine(lines[0]) {
		return nil, false
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if isFenceLine(lines[i]) {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	vals := map[string]string{}
	for i := 1; i < end; i++ {
		line := strings.TrimSuffix(lines[i], "\r")
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		if k == "" {
			continue
		}
		if _, seen := vals[k]; seen {
			continue
		}
		v := strings.TrimSpace(line[idx+1:])
		if ci := strings.Index(v, " #"); ci >= 0 {
			v = strings.TrimSpace(v[:ci])
		} else if ci := strings.Index(v, "\t#"); ci >= 0 {
			v = strings.TrimSpace(v[:ci])
		}
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		vals[k] = v
	}
	return vals, true
}

func isFenceLine(line string) bool {
	body := strings.TrimSuffix(line, "\r")
	body = strings.TrimPrefix(body, "\uFEFF")
	return strings.TrimSpace(body) == "---"
}
