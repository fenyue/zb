// perfquery.go 提供性能面板与按项目消耗的 ZCode 库只读直查（v4.5）：
// GET /api/perf/trend（按日 P50/P90 请求时长 + TTFT P50 + 缓存命中率）与
// GET /api/dirs（窗口目录 top10 聚合）。复用 sessionquery.go 的口径基线
// （retryZCode 只读、verifySchema fail-closed、dateOf 本地日分桶、
// days=0 全部模式），绝不写库。
package analyze

import (
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// PerfTrendDay 是 /api/perf/trend 的按日行。窗口全日历填充；P50/P90/
// TTFTP50/CacheRate 用指针表达 JSON null——零样本日分位必须是 null 而非 0
// （0ms 是合法时长、0% 是合法命中率，数值 0 会冒充真实观测）。
type PerfTrendDay struct {
	Date      string   `json:"date"`       // 本地时区 YYYY-MM-DD（dateOf 同源）
	P50       *float64 `json:"p50"`        // completed 且 duration_ms>0 行的 duration_ms p50（ms）
	P90       *float64 `json:"p90"`        // 同上 p90
	TTFTP50   *float64 `json:"ttft_p50"`   // completed 且 time_to_first_token_ms>0 行的 ttft p50（ms）
	CacheRate *float64 `json:"cache_rate"` // Σcache_read/Σinput（全行口径）
	Samples   int      `json:"samples"`    // completed 行数（分位样本独立过滤 >0 行）
}

// percentile 是升序样本的线性插值分位：rank=p*(n-1)，非整数秩在相邻两值
// 间按小数部分插值（等价 numpy percentile linear / R quantile type-7）。
// 口径固化（领域致命项 1：禁平均近似——p50 偶数样本取中间两值均值、
// p90 落在相邻秩之间按比例内插）。调用方保证 sorted 非空且已升序。
func percentile(sorted []int64, p float64) float64 {
	rank := p * float64(len(sorted)-1)
	lo := int(math.Floor(rank))
	hi := int(math.Ceil(rank))
	if lo == hi {
		return float64(sorted[lo])
	}
	frac := rank - float64(lo)
	return float64(sorted[lo]) + (float64(sorted[hi])-float64(sorted[lo]))*frac
}

// PerfTrend 返回最近 days 个自然日（本地时区、含今天）的按日性能趋势；
// days=0=全部（model_usage 最早数据日起全日历填充，同 ErrorsTrend）。
//
// 口径（契约固化）：
//   - p50/p90：该日 status='completed' 且 duration_ms>0 行的真分位；
//     cancelled/failed 行排除在延迟外（非完成态时长不代表正常请求速度，
//     但其 tokens 仍计入 cache_rate——两口径独立）；
//   - ttft_p50：同法取 time_to_first_token_ms；
//   - cache_rate=Σcache_read/Σinput，窗口全行口径（非 completed 限定——
//     与全站 98% 口径一致，领域致命项 2）；Σinput=0 时 null；
//   - samples=该日 completed 行数（含 duration<=0 的 completed 行——
//     它们计数但不进分位样本）。
//
// duration_ms/time_to_first_token_ms 不在 schemaRequired 白名单（旧库可
// 缺，与 session.directory 同处境）：PRAGMA 探测，缺列时对应分位恒 null
// （fail-open——旧库不该看不到命中率），cache_rate/samples 的列在白名单
// 必存在仍正常输出。
func PerfTrend(dbPath string, days int) ([]PerfTrendDay, error) {
	if days < 0 {
		return nil, fmt.Errorf("days 须非负: %d", days)
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	var out []PerfTrendDay
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		startDay, ok, err := perfWindowStart(db, today, days)
		if err != nil {
			return err
		}
		if !ok {
			out = []PerfTrendDay{}
			return nil // 空库：无数据日，空日历（空态是正常态）
		}
		winStart, winEnd := startDay.UnixMilli(), today.AddDate(0, 0, 1).UnixMilli()
		hasDur, hasTTFT, err := modelUsagePerfCols(db)
		if err != nil {
			return err
		}
		// 缺列时以 NULL 占位（列名来自内部白名单拼接，无注入面），扫描端
		// NullInt64 恒零值 → 不进分位样本，天然退化。
		durCol, ttftCol := "NULL", "NULL"
		if hasDur {
			durCol = "duration_ms"
		}
		if hasTTFT {
			ttftCol = "time_to_first_token_ms"
		}
		rows, err := db.Query(`SELECT started_at, status, `+durCol+`, `+ttftCol+`,
			input_tokens, cache_read_input_tokens FROM model_usage
			WHERE started_at >= ? AND started_at < ?`, winStart, winEnd)
		if err != nil {
			return fmt.Errorf("读 model_usage: %w", err)
		}
		defer rows.Close()

		type perfBucket struct {
			durs, ttfts  []int64
			sumIn, sumCR int64
			completed    int
		}
		// 全日历骨架先行（无活动日保持 null/0），再按本地日归桶。
		var list []*PerfTrendDay
		buckets := map[string]*perfBucket{}
		for d := startDay; !d.After(today); d = d.AddDate(0, 0, 1) {
			day := &PerfTrendDay{Date: dateOfStr(d)}
			list = append(list, day)
			buckets[day.Date] = &perfBucket{}
		}
		for rows.Next() {
			var ts int64
			var status sql.NullString
			var dur, ttft, in, cr sql.NullInt64
			if err := rows.Scan(&ts, &status, &dur, &ttft, &in, &cr); err != nil {
				return fmt.Errorf("读 model_usage 行: %w", err)
			}
			b := buckets[dateOf(ts)]
			if b == nil {
				continue // 理论不可达：行已限窗口内，dateOf 必落日历
			}
			b.sumIn += in.Int64
			b.sumCR += cr.Int64
			if status.String == "completed" {
				b.completed++
				if dur.Valid && dur.Int64 > 0 {
					b.durs = append(b.durs, dur.Int64)
				}
				if ttft.Valid && ttft.Int64 > 0 {
					b.ttfts = append(b.ttfts, ttft.Int64)
				}
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("读 model_usage 读取: %w", err)
		}
		// percentile 契约要求升序：样本按行序 append（model_usage 无时长
		// 索引、行序≠时长序），分桶完成后统一排序（实测乱序样本会把插值
		// 分位算成错值——duration 恰递增的 fixture 侥幸通过、ttft 乱序暴露）。
		for _, b := range buckets {
			slices.Sort(b.durs)
			slices.Sort(b.ttfts)
		}
		out = make([]PerfTrendDay, len(list))
		for i, day := range list {
			b := buckets[day.Date]
			day.Samples = b.completed
			if len(b.durs) > 0 {
				p50, p90 := percentile(b.durs, 0.50), percentile(b.durs, 0.90)
				day.P50, day.P90 = &p50, &p90
			}
			if len(b.ttfts) > 0 {
				t := percentile(b.ttfts, 0.50)
				day.TTFTP50 = &t
			}
			if b.sumIn > 0 {
				rate := float64(b.sumCR) / float64(b.sumIn)
				day.CacheRate = &rate
			}
			out[i] = *day
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// perfWindowStart 解析趋势窗口起点（本地时区零点）：days>0=今天往前
// days-1 天；days=0（全部）=model_usage 最早数据日，无数据返回 ok=false
// （调用方输出空日历）。ErrorsTrend 的双表 MIN 语义在此收窄为单表——perf
// 只消费 model_usage，不强行共享以免改坏既有端点。
func perfWindowStart(db *sql.DB, today time.Time, days int) (time.Time, bool, error) {
	if days > 0 {
		return today.AddDate(0, 0, -(days - 1)), true, nil
	}
	var minMs sql.NullInt64
	if err := db.QueryRow(`SELECT MIN(started_at) FROM model_usage`).Scan(&minMs); err != nil {
		return time.Time{}, false, fmt.Errorf("查 model_usage 最早数据日: %w", err)
	}
	if !minMs.Valid {
		return time.Time{}, false, nil
	}
	f := time.UnixMilli(minMs.Int64)
	return time.Date(f.Year(), f.Month(), f.Day(), 0, 0, 0, 0, time.Local), true, nil
}

// modelUsagePerfCols 探测 model_usage 的 duration_ms/time_to_first_token_ms
// 列（PRAGMA，表/列名来自内部白名单）。两列不在 schemaRequired——旧库缺列
// 时 PerfTrend 以 null 分位 fail-open 而非整端点 fail。
func modelUsagePerfCols(db *sql.DB) (hasDur, hasTTFT bool, err error) {
	rows, err := db.Query("PRAGMA table_info(model_usage)")
	if err != nil {
		return false, false, fmt.Errorf("探测 model_usage 列: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, false, fmt.Errorf("读 model_usage 列信息: %w", err)
		}
		switch name {
		case "duration_ms":
			hasDur = true
		case "time_to_first_token_ms":
			hasTTFT = true
		}
	}
	return hasDur, hasTTFT, rows.Err()
}

// DirUsage 是 /api/dirs 的一行：窗口内某目录的 token/请求/会话聚合。
type DirUsage struct {
	Dir      string `json:"dir"`      // session.directory 全路径；缺列/空串时 ""（fail-open，前端显示 —）
	Short    string `json:"short"`    // 尾段短路径（>18 字符截中间，见 shortDirTail）
	In       int64  `json:"in"`       // Σinput_tokens（已含 cache_read，全行口径）
	Out      int64  `json:"out"`      // Σoutput_tokens
	Requests int    `json:"requests"` // model_usage 行数（含重试与非 completed 行）
	Sessions int    `json:"sessions"` // COUNT(DISTINCT session_id)
}

// DirsTop 返回窗口内按目录聚合的用量 top N（in 降序、并列 dir 升序，确定性），
// 以及全窗口 totalIn（含 top 截断外的目录——前端可标注 top 覆盖比例）。
// 目录=session.directory（model_usage LEFT JOIN session：directory 为空的
// 会话归 dir=""；列缺失时不 JOIN、全部归 ""——同 loadSessionDirectories
// 的缺列 fail-open 语义）。窗口语义同 PerfTrend（days=0=全部）。
func DirsTop(dbPath string, days, topN int) ([]DirUsage, int64, error) {
	if days < 0 {
		return nil, 0, fmt.Errorf("days 须非负: %d", days)
	}
	if topN <= 0 {
		topN = 10
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	var out []DirUsage
	var totalIn int64
	err := retryZCode(dbPath, func(db *sql.DB) error {
		if err := verifySchema(db); err != nil {
			return err
		}
		startDay, ok, err := perfWindowStart(db, today, days)
		if err != nil {
			return err
		}
		if !ok {
			out, totalIn = []DirUsage{}, 0
			return nil // 空库：空聚合（空态是正常态）
		}
		winStart, winEnd := startDay.UnixMilli(), today.AddDate(0, 0, 1).UnixMilli()
		// directory 列可缺（旧库）：缺列退化为不 JOIN（全归 ""），不让
		// 整端点因旧库 fail。
		dirExpr := "''"
		if hasSessionDir(db) {
			dirExpr = "COALESCE(s.directory, '')"
		}
		rows, err := db.Query(`SELECT `+dirExpr+`, COALESCE(SUM(m.input_tokens),0),
			COALESCE(SUM(m.output_tokens),0), COUNT(*), COUNT(DISTINCT m.session_id)
			FROM model_usage m LEFT JOIN session s ON s.id = m.session_id
			WHERE m.started_at >= ? AND m.started_at < ?
			GROUP BY 1`, winStart, winEnd)
		if err != nil {
			return fmt.Errorf("聚合目录用量: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var d DirUsage
			if err := rows.Scan(&d.Dir, &d.In, &d.Out, &d.Requests, &d.Sessions); err != nil {
				return fmt.Errorf("读目录聚合行: %w", err)
			}
			d.Short = shortDirTail(d.Dir)
			totalIn += d.In
			out = append(out, d)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("读目录聚合: %w", err)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].In != out[j].In {
				return out[i].In > out[j].In // tokens 降序
			}
			return out[i].Dir < out[j].Dir // 稳定 tie-break（确定性输出）
		})
		if len(out) > topN {
			out = out[:topN]
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, totalIn, nil
}

// hasSessionDir 探测 session 表 directory 列（探测失败视为缺失——调用方
// 已退化 fail-open，不再叠加错误路径）。与 loadSessionDirectories 的内联
// 探测同源语义，抽独立函数供 dirs 聚合复用。
func hasSessionDir(db *sql.DB) bool {
	rows, err := db.Query("PRAGMA table_info(session)")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk) == nil && name == "directory" {
			return true
		}
	}
	return false
}

// shortDirTail 取目录最后一段路径（/ 与 \ 分段、忽略尾部分隔符/全空段）；
// 超过 18 字符（rune 计）保头 8 尾 9、中间 …（视觉宽 18，规格固化：与
// sessions 页前端尾段口径独立的 Go 侧实现，契约 short=尾段无前缀）。
func shortDirTail(dir string) string {
	seg := dir
	if i := strings.LastIndexAny(dir, `/\`); i >= 0 {
		seg = dir[i+1:]
	}
	if seg == "" {
		return dir // 空尾段（尾分隔符/空串/纯盘符根）回退原串
	}
	if r := []rune(seg); len(r) > 18 {
		return string(r[:8]) + "…" + string(r[len(r)-9:])
	}
	return seg
}
