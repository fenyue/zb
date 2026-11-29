// exporter.go：ops-export 的导出逻辑（zb ops-export 子命令与 Runner 共用）。
// 读真 ZCode db（mode=ro + schema fail-closed + WAL 窗口重试，全部复用
// analyze 包既有查询），导出 since 后新会话增量 JSON 供 headless agent 消费。
package ops

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"zb/internal/analyze"
	"zb/internal/store"
)

// ExportWindow 是 input.json 的窗口元数据（RFC3339，本地时区带偏移）。
type ExportWindow struct {
	Since string `json:"since"`
	Until string `json:"until"`
}

// ExportStatTotals 是全量统计的窗口总计。口径：In 已含 CacheRead
// （usage_snapshot.tok_in 列语义，禁双计）；Requests=ZCode 库
// model_usage 全量行数（会话口径不变量：每行=一次请求）。
type ExportStatTotals struct {
	Requests  int64 `json:"requests"`
	In        int64 `json:"in"`
	Out       int64 `json:"out"`
	CacheRead int64 `json:"cache_read"`
	Sessions  int64 `json:"sessions"`
}

// ExportStatModel 是 by_model 一行（Share=该模型 in 占总量比，0..1）。
type ExportStatModel struct {
	Model    string  `json:"model"`
	In       int64   `json:"in"`
	Out      int64   `json:"out"`
	Sessions int64   `json:"sessions"`
	Share    float64 `json:"share"`
}

// ExportStatDay 是 by_day 一行（Errors=该日 daily_report 的
// tool_errors_total 回填；无日报/解析失败=0）。
type ExportStatDay struct {
	Date   string `json:"date"`
	In     int64  `json:"in"`
	Out    int64  `json:"out"`
	Errors int    `json:"errors"`
}

// ExportStatErr 是 top_errors 一行（analyze.ErrorsSummary 十类聚合）。
type ExportStatErr struct {
	Category string `json:"category"`
	Count    int    `json:"count"`
}

// ExportStats 是 input.json.statistics 节（P5：zb 全量统计快照——每日
// 消耗/模型分布/错误聚合，headless agent 据此写报告的统计结论章节）。
type ExportStats struct {
	GeneratedAt string            `json:"generated_at"`
	WindowDays  int               `json:"window_days"` // 快照首末日期跨度
	Totals      ExportStatTotals  `json:"totals"`
	ByModel     []ExportStatModel `json:"by_model"` // in 降序
	ByDay       []ExportStatDay   `json:"by_day"`   // date 升序
	TopErrors   []ExportStatErr   `json:"top_errors,omitempty"`
}

// ExportDoc 是 input.json 顶层形状（headless agent 的数据契约）。
// Statistics 为 nil（indexDB 缺席/统计源故障 fail-open）时该节省略，
// agent 按 prompt 降级跳过统计结论章节。
// Candidates 同款容错：indexDB 缺席/候选源故障 → nil 节省略；存在但为空
// 数组 → 明确"无待审"。CandidatesOmitted>0 表示待审过多已截断（agent 须
// 在报告注明剩余条数）。
type ExportDoc struct {
	Window     ExportWindow            `json:"window"`
	Sessions   []analyze.OpsSessionRow `json:"sessions"`
	Days       []analyze.OpsDayRow     `json:"days"`
	Statistics *ExportStats            `json:"statistics,omitempty"`

	Candidates        *[]CandidateRow `json:"candidates,omitempty"`
	CandidatesOmitted int             `json:"candidates_omitted,omitempty"`

	// Tune 仅 tune 任务导出时填充（integrate 导出 nil 省略——两个任务
	// 的 agent 数据契约不同，防 integrate 误读调优节）。
	Tune *TuneSection `json:"tune,omitempty"`
}

// ---- tune 节（M3：全库统计调优任务的数据契约）----

// TunePaths 是 tune 导出所需的额外路径（runner 解析后传入；exporter 内聚
// 读文件，runner 只传路径）。零值=对应子节省略（fail-open）。
type TunePaths struct {
	AgentsDir  string // agents 定义目录（~/.zcode/agents）
	SkillsDir  string // skills 目录（~/.agents/skills，各 skill 为 <name>/SKILL.md）
	PendingDir string // 优化点目录（ops pending/；只收 integrate-<date>.md）
}

// TuneShardCount 是库分布一行（New7d=近 7 天新增条数，date_norm>=起日）。
type TuneShardCount struct {
	Shard string `json:"shard"`
	Count int    `json:"count"`
	New7d int    `json:"new_7d"`
}

// TuneLibrary 是 lessons/knowledge 分片分布（各自按 shard 升序；口径=entry
// 全量行，与 store.ListEntries/CountEntries 一致，不按 status 过滤）。
type TuneLibrary struct {
	Lessons   []TuneShardCount `json:"lessons"`
	Knowledge []TuneShardCount `json:"knowledge"`
}

// TuneFileInfo 是 agents/skills 清单一行（Rel=相对所在目录的斜杠路径；
// Head=文件前 20 行文本——frontmatter+职责概览，agent 不读原文件即可判断）。
type TuneFileInfo struct {
	Rel   string `json:"rel"`
	Bytes int64  `json:"bytes"`
	Head  string `json:"head,omitempty"`
}

// TuneFiles 是一个定义目录的清单（Dir 绝对路径=agent 定位与修改文件的锚点）。
type TuneFiles struct {
	Dir   string         `json:"dir"`
	Files []TuneFileInfo `json:"files"` // rel 字典序
}

// TunePendingFile 是近期 integrate 优化点注入（Content=文件全文）。
type TunePendingFile struct {
	File    string `json:"file"` // 文件名（integrate-YYYY-MM-DD.md）
	Date    string `json:"date"` // YYYY-MM-DD（窗口过滤与排序依据）
	Content string `json:"content"`
}

// TuneSection 是 input.json.tune 节。子节各自 fail-open（对齐 Statistics
// 容错模式：源失败/缺席省略该子节+不阻断导出主路径）。自愈率无现成聚合
// 口径（analyze 仅会话详情级 Healed 布尔），不新造——留待后续统一口径。
type TuneSection struct {
	Library   *TuneLibrary      `json:"library,omitempty"`    // lessons/knowledge 分片分布
	TopErrors []ExportStatErr   `json:"top_errors,omitempty"` // 十类错误计数（ErrorsSummary 同源）
	ByModel   []ExportStatModel `json:"by_model,omitempty"`   // 模型用量（statistics 节同源复用）
	Agents    *TuneFiles        `json:"agents,omitempty"`
	Skills    *TuneFiles        `json:"skills,omitempty"`
	Pending   []TunePendingFile `json:"recent_pending,omitempty"` // 近 7 天 integrate 优化点（≤5 文件）
}

// MaxExportCandidates 是注入 input.json 的待审候选上限（防 input.json 膨胀
// 与 agent context 爆；超限部分只计数进 candidates_omitted，下次再审）。
const MaxExportCandidates = 50

// CandidateRow 是 candidates 节一行（draft 摘要字段展平，agent 审核所需
// 的最小充分集：聚类键+代表文本+证据会话+计数+时间线+建议分片）。
type CandidateRow struct {
	ID             int64    `json:"id"`
	Status         string   `json:"status"` // 恒 candidate（只导出待审集）
	Signature      string   `json:"signature"`
	Representative string   `json:"representative"`
	Sessions       []string `json:"sessions"`
	Count          int      `json:"count"`
	FirstSeen      string   `json:"first_seen"`
	LastSeen       string   `json:"last_seen"`
	SuggestedShard string   `json:"suggested_shard"`
}

// RunExport 导出 [since, until) 窗口的会话增量到 outPath（原子写；实现
// >= since AND < until，SessionsSince 同口径）。task 决定数据契约：tune
// 额外附 tune 节（tp 提供 agents/skills/pending 路径；integrate 导出恒无
// tune 节）。
// 空窗口（无会话）同样产出合法文档（sessions/days 为空数组，agent 可判断）。
// indexDB 非空时附全量统计快照与待审候选节（zkb-index.db 只读；空串=两节
// 均省略）。候选超 MaxExportCandidates 截断，余数记 candidates_omitted。
func RunExport(zcodeDB, indexDB, task string, since, until time.Time, outPath string, tp TunePaths) error {
	sessions, days, err := analyze.SessionsSince(zcodeDB, since, until)
	if err != nil {
		return err
	}
	if sessions == nil {
		sessions = []analyze.OpsSessionRow{}
	}
	if days == nil {
		days = []analyze.OpsDayRow{}
	}
	doc := ExportDoc{
		Window:     ExportWindow{Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339)},
		Sessions:   sessions,
		Days:       days,
		Statistics: collectStats(indexDB, zcodeDB, until),
	}
	if runTaskOf(task) == TaskTune {
		doc.Tune = collectTune(indexDB, zcodeDB, doc.Statistics, tp, until)
	}
	if cands, total := collectCandidates(indexDB); cands != nil {
		kept := cands
		if total > MaxExportCandidates {
			kept = cands[:MaxExportCandidates]
		}
		doc.Candidates = &kept
		doc.CandidatesOmitted = total - len(kept)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return atomicWrite(outPath, append(data, '\n'), 0o644)
}

// collectCandidates 读全部待审候选（status=candidate，id 升序——与
// store.ListCandidates 同序；全局待审集，无窗口限制）。fail-open：indexDB
// 空串（禁用）或打开/查询失败 → 返回 nil（节省略，对齐 collectStats 容错
// 模式）；单行 draft 破损只跳过该行不拖垮整节。只读纪律：mode=ro。
// 第二返回值=截断前的待审总数（nil 时恒 0）。
func collectCandidates(indexDB string) ([]CandidateRow, int) {
	if indexDB == "" {
		return nil, 0
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(indexDB))
	if err != nil {
		return nil, 0
	}
	defer db.Close()
	rows, err := db.Query(
		`SELECT id, signature, draft FROM candidate WHERE status=? ORDER BY id`,
		store.CandStatusCandidate)
	if err != nil {
		return nil, 0
	}
	defer rows.Close()
	out := []CandidateRow{}
	for rows.Next() {
		var id int64
		var signature, draft string
		if err := rows.Scan(&id, &signature, &draft); err != nil {
			return nil, 0
		}
		var d store.CandidateDraft
		if err := json.Unmarshal([]byte(draft), &d); err != nil {
			continue // 单行破损跳过（fail-open，见函数注）
		}
		sessions := d.Sessions
		if sessions == nil {
			sessions = []string{}
		}
		out = append(out, CandidateRow{
			ID: id, Status: store.CandStatusCandidate, Signature: signature,
			Representative: d.Representative, Sessions: sessions,
			Count: d.Count, FirstSeen: d.FirstSeen, LastSeen: d.LastSeen,
			SuggestedShard: d.SuggestedShard,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, 0
	}
	return out, len(out)
}

// ParseSince 解析 state.last_success 游标（"YYYY-MM-DD HH:MM"）；
// 空串/非法返回 ok=false（调用方回退 now-24h）。
func ParseSince(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation(StampMinute, s, time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// ---- 全量统计快照（P5）----

// collectStats 组装 statistics 节。整体 fail-open（statistics 是报告的
// 增强数据，缺席只收窄 agent 产出、绝不阻断会话增量导出主路径）：
//   - indexDB 空串（禁用）或 indexDB 聚合失败 → 返回 nil（节省略）；
//   - zcodeDB 侧子源失败 → 仅对应部分缺席（Requests=0 / top_errors 省略）。
//
// 只读纪律：indexDB mode=ro 打开（analyze.RoDSN 同款），SQL 全参数化。
func collectStats(indexDB, zcodeDB string, now time.Time) *ExportStats {
	if indexDB == "" {
		return nil
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(indexDB))
	if err != nil {
		return nil
	}
	defer db.Close()
	stats := &ExportStats{GeneratedAt: now.Format(time.RFC3339)}

	// 模型分布 + 总计（单次 GROUP BY 同时供 by_model/totals；Sessions=
	// distinct 会话数）。usage_snapshot 空表 → by_model/by_day 空数组。
	type modelAgg struct {
		in, out, cache int64
		sessions       int64
	}
	byModel := map[string]*modelAgg{}
	rows, err := db.Query(`SELECT model, SUM(tok_in), SUM(tok_out), SUM(cache_read),
		COUNT(DISTINCT session_id) FROM usage_snapshot GROUP BY model`)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var m string
		var a modelAgg
		if err := rows.Scan(&m, &a.in, &a.out, &a.cache, &a.sessions); err != nil {
			rows.Close()
			return nil
		}
		byModel[m] = &a
		stats.Totals.In += a.in
		stats.Totals.Out += a.out
		stats.Totals.CacheRead += a.cache
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil
	}
	rows.Close()
	stats.Totals.Requests = countRequests(zcodeDB)
	stats.ByModel = []ExportStatModel{} // 空表输出 [] 而非 null
	for m, a := range byModel {
		share := 0.0
		if stats.Totals.In > 0 {
			share = float64(a.in) / float64(stats.Totals.In)
		}
		stats.ByModel = append(stats.ByModel, ExportStatModel{
			Model: m, In: a.in, Out: a.out, Sessions: a.sessions, Share: share})
	}
	sortExportStatModels(stats.ByModel)
	// totals.sessions=distinct 会话数（跨模型会话禁重复计）。
	if err := db.QueryRow(`SELECT COUNT(DISTINCT session_id) FROM usage_snapshot`).
		Scan(&stats.Totals.Sessions); err != nil {
		return nil
	}

	// 逐日消耗（date 升序）。
	stats.ByDay = []ExportStatDay{}
	rows, err = db.Query(`SELECT date, SUM(tok_in), SUM(tok_out)
		FROM usage_snapshot GROUP BY date ORDER BY date`)
	if err != nil {
		return nil
	}
	for rows.Next() {
		var d ExportStatDay
		if err := rows.Scan(&d.Date, &d.In, &d.Out); err != nil {
			rows.Close()
			return nil
		}
		stats.ByDay = append(stats.ByDay, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil
	}
	rows.Close()
	fillDayErrors(db, stats.ByDay)
	if len(stats.ByDay) > 0 {
		first, last := stats.ByDay[0].Date, stats.ByDay[len(stats.ByDay)-1].Date
		if a, err := time.ParseInLocation("2006-01-02", first, time.Local); err == nil {
			if b, err := time.ParseInLocation("2006-01-02", last, time.Local); err == nil {
				stats.WindowDays = int(b.Sub(a).Hours()/24) + 1
			}
		}
	}

	// 错误聚合（十类；zcodeDB 子源失败只缺席本节）。
	if es, err := analyze.ErrorsSummary(zcodeDB); err == nil {
		for _, e := range es {
			stats.TopErrors = append(stats.TopErrors, ExportStatErr{Category: e.Category, Count: e.Count})
		}
	}
	return stats
}

// sortExportStatModels 原地按 in 降序、同名稳定（与 /api/usage models 序一致）。
func sortExportStatModels(ms []ExportStatModel) {
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].In != ms[j].In {
			return ms[i].In > ms[j].In
		}
		return ms[i].Model < ms[j].Model
	})
}

// fillDayErrors 用 daily_report.summary_json 的 tool_errors_total 回填
// by_day[].errors（fail-open：单日快照破损/缺报=0，不拖垮统计主体）。
func fillDayErrors(db *sql.DB, byDay []ExportStatDay) {
	if len(byDay) == 0 {
		return
	}
	rows, err := db.Query(`SELECT date, summary_json FROM daily_report WHERE date>=? AND date<=?`,
		byDay[0].Date, byDay[len(byDay)-1].Date)
	if err != nil {
		return
	}
	defer rows.Close()
	errs := map[string]int{}
	for rows.Next() {
		var date, js string
		if err := rows.Scan(&date, &js); err != nil {
			continue
		}
		var sum struct {
			ToolErrorsTotal int `json:"tool_errors_total"`
		}
		if json.Unmarshal([]byte(js), &sum) == nil {
			errs[date] = sum.ToolErrorsTotal
		}
	}
	for i := range byDay {
		byDay[i].Errors = errs[byDay[i].Date]
	}
}

// countRequests 数 ZCode 库 model_usage 全量行数（=请求数，会话口径
// 不变量）。只读短连接；失败返回 0（fail-open，见 collectStats 语义）。
func countRequests(zcodeDB string) int64 {
	db, err := sql.Open("sqlite", analyze.RoDSN(zcodeDB))
	if err != nil {
		return 0
	}
	defer db.Close()
	var n sql.NullInt64
	if err := db.QueryRow(`SELECT COUNT(*) FROM model_usage`).Scan(&n); err != nil || !n.Valid {
		return 0
	}
	return n.Int64
}

// ---- tune 节采集（M3）----

// tuneHeadLines 是清单注入的文件头部行数（frontmatter+职责概览足够，
// 全文由 agent 按需自读——防 input.json 膨胀）。
const tuneHeadLines = 20

// MaxTunePendingFiles 是近期优化点注入上限（防 input.json 膨胀）。
const MaxTunePendingFiles = 5

// tunePendingDays 是优化点回看窗口（天）。
const tunePendingDays = 7

// collectTune 组装 tune 节（仅 tune 任务调用）。子节各自 fail-open：
//   - library：indexDB 空串/entry 聚合失败 → 省略；
//   - top_errors：ErrorsSummary 失败 → 省略。独立于 statistics 节重查一次
//     （statistics 整体缺席时错误节仍可用——子节独立容错；tune 每日一次，
//     代价可忽略）；
//   - by_model：statistics 节缺席 → 省略（同源复用，不二次查询）；
//   - agents/skills：目录空串/不可达 → 省略；
//   - pending：目录无近窗 integrate 文件 → 省略。
func collectTune(indexDB, zcodeDB string, stats *ExportStats, tp TunePaths, until time.Time) *TuneSection {
	tune := &TuneSection{}
	tune.Library = collectTuneLibrary(indexDB, until)
	if es, err := analyze.ErrorsSummary(zcodeDB); err == nil {
		for _, e := range es {
			tune.TopErrors = append(tune.TopErrors, ExportStatErr{Category: e.Category, Count: e.Count})
		}
	}
	if stats != nil {
		tune.ByModel = stats.ByModel
	}
	tune.Agents = collectTuneFiles(tp.AgentsDir)
	tune.Skills = collectTuneFiles(tp.SkillsDir)
	tune.Pending = collectTunePending(tp.PendingDir, until)
	return tune
}

// collectTuneLibrary 读 entry 表按 (kind, shard) 聚合（条数+近 7 天新增，
// date_norm>=起日；空 date_norm 不计入新增）。fail-open：indexDB 空串
// （禁用）或打开/查询失败 → nil（节省略）。只读纪律：mode=ro。
func collectTuneLibrary(indexDB string, until time.Time) *TuneLibrary {
	if indexDB == "" {
		return nil
	}
	db, err := sql.Open("sqlite", analyze.RoDSN(indexDB))
	if err != nil {
		return nil
	}
	defer db.Close()
	since := until.AddDate(0, 0, -tunePendingDays).Format("2006-01-02")
	rows, err := db.Query(`SELECT kind, shard, COUNT(*),
		SUM(CASE WHEN date_norm>=? THEN 1 ELSE 0 END) FROM entry GROUP BY kind, shard`, since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	lib := &TuneLibrary{Lessons: []TuneShardCount{}, Knowledge: []TuneShardCount{}}
	for rows.Next() {
		var kind, shard string
		var n, newly int
		if err := rows.Scan(&kind, &shard, &n, &newly); err != nil {
			return nil
		}
		row := TuneShardCount{Shard: shard, Count: n, New7d: newly}
		switch kind {
		case store.KindLesson:
			lib.Lessons = append(lib.Lessons, row)
		case store.KindKnowledge:
			lib.Knowledge = append(lib.Knowledge, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	byShard := func(s []TuneShardCount) {
		sort.Slice(s, func(i, j int) bool { return s[i].Shard < s[j].Shard })
	}
	byShard(lib.Lessons)
	byShard(lib.Knowledge)
	return lib
}

// collectTuneFiles 递归列目录下全部 .md 文件（rel 字典序；Rel 用斜杠分隔
// 跨平台稳定）。dir 空串或不可达 → nil（fail-open：清单缺席只收窄 agent
// 可见性，不阻断导出）。
func collectTuneFiles(dir string) *TuneFiles {
	if dir == "" {
		return nil
	}
	var files []TuneFileInfo
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files = append(files, TuneFileInfo{
			Rel: filepath.ToSlash(rel), Bytes: fi.Size(), Head: headLines(data, tuneHeadLines)})
		return nil
	})
	if err != nil {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Rel < files[j].Rel })
	return &TuneFiles{Dir: dir, Files: files}
}

// headLines 取前 n 行文本；存在第 n+1 行时追加截断标记（防 agent 误把
// 头部当全文）。
func headLines(data []byte, n int) string {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var lines []string
	truncated := false
	for sc.Scan() {
		if len(lines) == n {
			truncated = true
			break
		}
		lines = append(lines, sc.Text())
	}
	if len(lines) == 0 {
		return ""
	}
	joined := strings.Join(lines, "\n")
	if truncated {
		joined += "\n…（截断，全文见原文件）"
	}
	return joined
}

// collectTunePending 收近 N 天 pending/ 下 integrate-YYYY-MM-DD.md 文件
// 全文（按日期降序取前 MaxTunePendingFiles 个=优先最新；文件名字典序即
// 日期序）。fail-open：目录空串/不可达/无近窗文件 → nil；单文件不可读或
// 文件名日期非法只跳过该文件。只收 integrate 前缀（tune 自己的 pending
// 是产出物不是输入，防自引用）。
func collectTunePending(dir string, until time.Time) []TunePendingFile {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	cutoff := until.AddDate(0, 0, -tunePendingDays).Format("2006-01-02")
	var out []TunePendingFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, TaskIntegrate+"-") || !strings.HasSuffix(name, ".md") {
			continue
		}
		date := strings.TrimSuffix(strings.TrimPrefix(name, TaskIntegrate+"-"), ".md")
		if _, perr := time.Parse("2006-01-02", date); perr != nil || date < cutoff {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, name))
		if rerr != nil {
			continue
		}
		out = append(out, TunePendingFile{File: name, Date: date, Content: string(data)})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date > out[j].Date })
	if len(out) > MaxTunePendingFiles {
		out = out[:MaxTunePendingFiles]
	}
	return out
}
