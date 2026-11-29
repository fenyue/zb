// pricing_refresh.go 实现 integrate 6c（v14 F4）：每日收尾时抓取官方
// 价格页、解析 HTML 价格表、与数据根 pricing.json 的国区段 diff，有变化
// 才写盘（新条目 From=当日、旧段保留——历史日成本可回放）。全程
// fail-open：抓取失败/超时/解析失败只记 note 警告，绝不阻断任务 success
// （受控突破 pricing 零网络红线：仅后台每日一次+config 可禁用）。
package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"zb/internal/pricing"
)

// pricingFetchTimeout 是价格页抓取硬顶（含重定向；页面 ~1MB，60s 远够）。
const pricingFetchTimeout = 60 * time.Second

// pricingFetchMaxBody 是响应体上限（真实页 ~940KB；翻倍余量防异常大响应）。
const pricingFetchMaxBody = 4 << 20

// pricingHTTPClient 是价格页抓取客户端：生产恒 http.DefaultClient；测试
// 注入计数客户端从传输层断言零真实外呼（v14 返工 P0-2 守卫——默认测试
// fixture 曾真抓官方价格页，违反零真实环境红线）。包级 var 仅在无
// t.Parallel 的顺序测试内替换，无并发风险。
var pricingHTTPClient = http.DefaultClient

// priceTriple 是从页面解析出的单模型三元价（元/M tokens）。
type priceTriple struct{ in, out, cr float64 }

// refreshPricing 执行 6c 并返回 note（空串=无话可说：未配置跳过或无变化）。
// 绝不返回 error、绝不 panic 出任务（调用方在 success 收尾区）。
// dataDir 来自 r.IndexDB 所在目录（integrate 分支已保证非空）。
func (r *Runner) refreshPricing(cfg Config, now time.Time) string {
	src := cfg.pricingSource()
	if src == "" {
		return "" // 显式禁用（pricing_source 配置空串）
	}
	if r.IndexDB == "" {
		return "价格刷新跳过: 数据根未配置" // 防御（integrate 分支已挡，理论不可达）
	}
	ctx, cancel := context.WithTimeout(context.Background(), pricingFetchTimeout)
	defer cancel()
	fetched, anomalies, err := fetchPricingPage(ctx, src)
	if err != nil {
		return "价格刷新失败(不阻断): " + err.Error()
	}
	if len(fetched) == 0 {
		return appendAnomalyNote(
			"价格刷新失败(不阻断): 价格页解析出 0 个模型（页面结构可能已变更）", anomalies)
	}
	dataDir := filepath.Dir(r.IndexDB)
	cur := pricing.LoadPricing(dataDir)
	if cur.Currency != pricing.CurrencyCNY {
		// USD 表是用户手编权威（loadPricing 缺省表恒 CNY；空 currency 已
		// 归一 USD=旧手编文件），自动刷新绝不改写用户定价语义。
		return "价格刷新跳过: 现 pricing.json 为手编 USD 表（不改写）"
	}
	today := now.Format("2006-01-02")
	changed := 0
	for name, p := range fetched {
		segs := cur.Models[name]
		if eff, ok := pricing.PickPrice(segs, today); ok &&
			eff.In == p.in && eff.Out == p.out && eff.CacheRead == p.cr {
			continue // 当日生效段与抓取一致：无变化
		}
		fresh := pricing.ModelPrice{From: today, In: p.in, Out: p.out,
			CacheRead: p.cr, Unit: "CNY/M"}
		// 同日重跑幂等（v14 返工 P2-1）：任意段 From==today 即原地更新
		// ——乱序手编表的当日段未必在末位，只查末段会对乱序表重复追加。
		replaced := false
		for i := range segs {
			if segs[i].From == today {
				segs[i] = fresh
				replaced = true
				break
			}
		}
		if !replaced {
			segs = append(segs, fresh) // 旧段保留（历史日成本回放依据）
		}
		cur.Models[name] = segs
		changed++
	}
	note := ""
	if changed > 0 {
		cur.USDRefNote = fmt.Sprintf(
			"bigmodel 国区按量参考价（元/M tokens），来源 %s 抓取于 %s；缓存存储限时免费",
			src, today)
		data, err := json.MarshalIndent(cur, "", "  ")
		if err != nil {
			return appendAnomalyNote("价格刷新失败(不阻断): 序列化: "+err.Error(), anomalies)
		}
		if err := atomicWrite(filepath.Join(dataDir, "pricing.json"),
			append(data, '\n'), 0o644); err != nil {
			return appendAnomalyNote("价格刷新失败(不阻断): 写盘: "+err.Error(), anomalies)
		}
		note = fmt.Sprintf("价格表更新: %d 个模型（%s）", changed, today)
	}
	return appendAnomalyNote(note, anomalies)
}

// pricingAnomalyNoteCap 是异常名单在 note 中的展示上限（页面改版可能整表
// 异常，全量列名会淹没 note；超限截断为「…等 N 个」，计数仍为全量）。
const pricingAnomalyNoteCap = 5

// appendAnomalyNote 追加格式异常警告（v14 返工 P1-2：非数字价格单元格
// 绝不静默按 0 计——付费模型被写 0 价且报成功=成本失真；该模型跳过不入
// 本次更新段，note 披露名单保 fail-open 可观测）。note 为空时警告独立成
// 文（无变化但有异常仍须记 note）。
func appendAnomalyNote(note string, anomalies []string) string {
	if len(anomalies) == 0 {
		return note
	}
	names := append([]string(nil), anomalies...)
	sort.Strings(names) // 确定性输出（map 遍历序不定）
	if len(names) > pricingAnomalyNoteCap {
		names = append(names[:pricingAnomalyNoteCap],
			fmt.Sprintf("…等 %d 个", len(anomalies)))
	}
	warn := fmt.Sprintf("%d 个模型价格格式异常跳过(不阻断): %s",
		len(anomalies), strings.Join(names, "、"))
	if note == "" {
		return warn
	}
	return note + "；" + warn
}

// fetchPricingPage 抓取并解析价格页，返回模型价表与格式异常名单。
func fetchPricingPage(ctx context.Context, src string) (map[string]priceTriple, []string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("构造请求: %w", err)
	}
	// UA 与 Accept 与真实浏览器一致：官方文档站按 UA 分流内容（SSR 页面）。
	req.Header.Set("User-Agent",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) zb-pricing-refresh/1.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := pricingHTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, pricingFetchMaxBody))
	if err != nil {
		return nil, nil, fmt.Errorf("读响应体: %w", err)
	}
	models, anomalies := parsePricingHTML(string(body))
	return models, anomalies, nil
}

// ---- HTML 价格表解析（regexp 级，无 DOM 依赖）----
//
// 页面（Next.js SSR）价格表形态（2026-09-20 实抓样本）：
//   <thead>…<th>输入（元/百万 Tokens）</th><th>输出（元/百万 Tokens）</th>
//        <th>缓存存储（元/百万 Tokens/小时）</th><th>缓存命中（元/百万 Tokens）</th>…</thead>
//   <tbody><tr><td>GLM-5.3</td><td>1M</td><td>8</td><td>28</td><td>限时免费</td><td>2</td>…
// 列序可能因表而异（首列后有的带上下文/分段列），故按表头文本动态定位
// 三价列号而非硬编码；「缓存存储」列与成本口径无关不取。GLM-4.7 分段价
// 同名多行取首见（首档，与缺省表口径一致）。

var (
	rePriceTR    = regexp.MustCompile(`(?s)<tr[^>]*>(.*?)</tr>`)
	rePriceTH    = regexp.MustCompile(`(?s)<th[^>]*>(.*?)</th>`)
	rePriceTD    = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	rePriceTag   = regexp.MustCompile(`(?s)<[^>]*>`)
	rePriceModel = regexp.MustCompile(`^GLM-[0-9A-Za-z][0-9A-Za-z.\-]*$`)
)

// priceColMap 是单个表的表头列映射（-1=该列不存在）。
type priceColMap struct{ in, out, cr int }

// parsePricingHTML 解析价格页全部表，返回 模型名→三元价 与格式异常模型
// 名单（同名首见=首档）。任一价格单元格非数字且非免费类文案→该模型跳过
// 并入异常名单，绝不静默按 0 计（v14 返工 P1-2）；首见行已判异常时同名
// 后续行不翻案（首档口径）。两集合俱空=页面无可识别价格表（调用方
// fail-open 警告）。
func parsePricingHTML(html string) (map[string]priceTriple, []string) {
	out := map[string]priceTriple{}
	bad := map[string]bool{}
	cols := priceColMap{in: -1, out: -1, cr: -1}
	for _, tr := range rePriceTR.FindAllStringSubmatch(html, -1) {
		row := tr[1]
		if ths := rePriceTH.FindAllStringSubmatch(row, -1); len(ths) > 0 {
			cols = priceColsOf(ths)
			continue
		}
		if cols.in < 0 || cols.out < 0 || cols.cr < 0 {
			continue // 当前表无完整三价列（计价非元/百万 Tokens，如按张/按次）
		}
		tds := rePriceTD.FindAllStringSubmatch(row, -1)
		if len(tds) <= max(cols.in, cols.out, cols.cr) {
			continue
		}
		name := priceCellText(tds[0][1])
		if !rePriceModel.MatchString(name) {
			continue
		}
		if _, dup := out[name]; dup {
			continue // 同名多行（分段价）：首见=首档
		}
		if _, dup := bad[name]; dup {
			continue // 首见行已判异常：同名后续行不翻案
		}
		in, inOK := priceCellFloat(tds[cols.in][1])
		o, outOK := priceCellFloat(tds[cols.out][1])
		cr, crOK := priceCellFloat(tds[cols.cr][1])
		if !inOK || !outOK || !crOK {
			bad[name] = true // 格式异常：跳过该模型，绝不按 0 价写盘
			continue
		}
		out[name] = priceTriple{in: in, out: o, cr: cr}
	}
	anomalies := make([]string, 0, len(bad))
	for name := range bad {
		anomalies = append(anomalies, name)
	}
	return out, anomalies
}

// priceColsOf 按表头文本定位三价列号：匹配「输入/输出/缓存命中」且含
// 「元/百万」（排除「缓存存储（元/百万 Tokens/小时）」——先判存储跳过）。
func priceColsOf(ths [][]string) priceColMap {
	c := priceColMap{in: -1, out: -1, cr: -1}
	for i, th := range ths {
		t := priceCellText(th[1])
		if strings.Contains(t, "元/百万") && !strings.Contains(t, "存储") {
			switch {
			case strings.Contains(t, "输入"):
				c.in = i
			case strings.Contains(t, "输出"):
				c.out = i
			case strings.Contains(t, "缓存命中"):
				c.cr = i
			}
		}
	}
	return c
}

// priceCellText 剥标签、解常见 HTML 实体、压空白（单元格文本规整）。
func priceCellText(s string) string {
	s = rePriceTag.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	return strings.TrimSpace(s)
}

// priceCellFloat 解析价格单元格：纯数字→值；「免费」「限时免费」（含
// 「不支持」）→0（免费模型按 0 计价，与缺省表 GLM-4.7-Flash 口径一致
// ——合法零价映射）；其余非数字（如「¥8」「—」「按需协商」，页面改版
// 或新计价形态）→ok=false——调用方须跳过该模型并记警告，绝不静默按 0
// 计（付费模型零价写盘=成本失真，v14 返工 P1-2）。
func priceCellFloat(s string) (v float64, ok bool) {
	t := priceCellText(s)
	if n, err := strconv.ParseFloat(t, 64); err == nil {
		return n, true
	}
	if strings.Contains(t, "免费") || strings.Contains(t, "不支持") {
		return 0, true
	}
	return 0, false
}
