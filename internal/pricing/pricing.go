// Package pricing 实现成本估算（借鉴 ccusage，v4.5；v14 迁出 httpapi 成
// 独立包——ops 每日价格刷新（integrate 6c）与 /api/usage 成本节共用同一
// 契约，防双处分头实现漂移）：内置缺省参考价表 + 数据根 pricing.json
// 整体覆盖。
//
// 价格口径：USD 或 CNY /M tokens（表级 Currency 单值，缺省 USD）；
// 成本=窗口按 (日,模型) 聚合后的 Σtokens×单价一次乘，禁逐行乘求和
// （舍入漂移，领域致命项 2）。
//
// v14 双计修复（F4 根因）：TokIn 已含 cache_read（会话口径不变量
// 「真实增量=SUM(input−cache_read)」），公式必须按 (in−cr) 计输入增量，
// 再对 cr 单独乘缓存命中价——旧公式对 in 全量乘输入价又对 cr 乘缓存价，
// 5.38B 缓存 tokens 双计 79.8% 成本。
package pricing

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"

	"zb/internal/store"
)

// Currency 取值（表级单值；同表混币无意义）。
const (
	CurrencyUSD = "USD"
	CurrencyCNY = "CNY"
)

// ModelPrice 是单模型单段三元价（元或美元 /M：in/out/cache_read）。
// From 是该段生效日（YYYY-MM-DD，空=恒生效——兼容 v14 前无 from 的
// 单对象手编文件）；价格变更时追加新段而非改旧段（历史日成本可回放）。
type ModelPrice struct {
	From      string  `json:"from,omitempty"`
	In        float64 `json:"in"`
	Out       float64 `json:"out"`
	CacheRead float64 `json:"cache_read"`
	Unit      string  `json:"unit"`
}

// PriceSegments 是单模型的多段价（按 From 段选择，顺序无关）。
// JSON 值形态兼容单对象（v14 前）或数组（v14 分段）：
//
//	{"glm-5.3": {"in":8,...}}           → 单段（From 空=恒生效）
//	{"glm-5.3": [{"from":"2026-09-01",...}, ...]}
type PriceSegments []ModelPrice

// UnmarshalJSON 兼容单对象|数组两形态（先试数组——object 解进 array
// 必失败，两分支无歧义；null 解为数组得 nil=无价条目，视同缺模型）。
func (s *PriceSegments) UnmarshalJSON(b []byte) error {
	var arr []ModelPrice
	if err := json.Unmarshal(b, &arr); err == nil {
		*s = arr
		return nil
	}
	var one ModelPrice
	if err := json.Unmarshal(b, &one); err != nil {
		return fmt.Errorf("价格须为单对象或数组: %w", err)
	}
	*s = PriceSegments{one}
	return nil
}

// PricingTable 是 pricing.json 的形状；文件存在则整体覆盖缺省表（不做
// 逐模型合并——手编文件是权威，部分覆盖语义反而隐蔽）。
type PricingTable struct {
	USDRefNote string                   `json:"USD_REF_NOTE"`
	Models     map[string]PriceSegments `json:"models"`
	// CNYRate 是 USD→CNY 折算率（仅 Currency=USD 表生效；CNY 表直累
	// 禁乘）。零外部网络依赖红线：禁实时抓汇率，缺省 7.2 可改。
	CNYRate float64 `json:"CNY_RATE"`
	// Currency 是表级计价币种："USD"（缺省，向后兼容旧手编文件）| "CNY"。
	Currency string `json:"currency,omitempty"`
}

// defaultPricing 是内置参考价：bigmodel 国区按量价（元/M tokens），实际
// 抓取自 https://docs.bigmodel.cn/cn/guide/start/pricing（2026-09-20）；
// 缓存存储限时免费故无存储价。这是参考价估算而非账单，UI 必须标注。
// GLM-4.7 分段价取首档（2/8/0.4；页面另有 3/14/0.6、4/16/0.8 两档）。
// GLM-5.3-FlashX 不在计划清单但真实库在用且同页有价（2/7/0.57），一并
// 收录防 unpriced 失真。
var defaultPricing = PricingTable{
	USDRefNote: "bigmodel 国区按量参考价（元/M tokens），来源 https://docs.bigmodel.cn/cn/guide/start/pricing 抓取于 2026-09-20；缓存存储限时免费",
	CNYRate:    defaultCNYRate,
	Currency:   CurrencyCNY,
	Models: map[string]PriceSegments{
		"GLM-5.3":        {{In: 8, Out: 28, CacheRead: 2, Unit: "CNY/M"}},
		"GLM-5.3-Flash":  {{In: 0.8, Out: 2.8, CacheRead: 0.23, Unit: "CNY/M"}},
		"GLM-5.3-FlashX": {{In: 2, Out: 7, CacheRead: 0.57, Unit: "CNY/M"}},
		"GLM-4.7":        {{In: 2, Out: 8, CacheRead: 0.4, Unit: "CNY/M"}},
		"GLM-4.7-Flash":  {{In: 0, Out: 0, CacheRead: 0, Unit: "CNY/M"}}, // 页面标免费
		"GLM-4.7-FlashX": {{In: 0.5, Out: 3, CacheRead: 0.1, Unit: "CNY/M"}},
	},
}

// defaultCNYRate 是 USD→CNY 缺省折算率：手编 pricing.json 整体覆盖语义
// 下缺 CNY_RATE 字段或值<=0 时回落本值（fail-open——折算率缺失/手误
// 不应拖垮成本节）。
const defaultCNYRate = 7.2

// deepCopyTable 深拷贝价表（新 Models map+逐模型新段切片）。缺省表路径的
// LoadPricing 返回值绝不可与包级 defaultPricing 共享底层结构：ops 的
// refreshPricing 会对返回表原地写（cur.Models[name]=segs 与段元素赋值），
// 浅拷贝别名即写穿全局——serve 进程内 scheduler 与 /api/usage 并发读写
// 同一 map 是 runtime fatal（不可 recover），且内置缺省表被永久污染
// （v14 返工 P0-1）。文件加载路径无需拷贝（Unmarshal 全新分配）。
// ModelPrice 全为值字段，切片级拷贝即深拷贝。
func deepCopyTable(src PricingTable) PricingTable {
	dst := src // 标量字段值拷贝
	dst.Models = make(map[string]PriceSegments, len(src.Models))
	for name, segs := range src.Models {
		cp := make(PriceSegments, len(segs))
		copy(cp, segs)
		dst.Models[name] = cp
	}
	return dst
}

// LoadPricing 读数据根 pricing.json：不存在=缺省表；存在但读/解析失败
// 或 models 为空=fail-open 缺省表（stderr 记录，绝不因配置手误拖垮
// /api/usage）。每请求读一次：UI 请求频率低（stat+小文件读可忽略），
// 换取手编 pricing.json 后刷新页面即生效、免重启 serve。
func LoadPricing(dataDir string) PricingTable {
	p := deepCopyTable(defaultPricing)
	if dataDir == "" {
		return p
	}
	b, err := os.ReadFile(filepath.Join(dataDir, "pricing.json"))
	if err != nil {
		if !os.IsNotExist(err) { // 不存在=未自定义，正常态不刷日志
			log.Printf("pricing: 读 pricing.json 失败，回退缺省参考价: %v", err)
		}
		return p
	}
	var f PricingTable
	if err := json.Unmarshal(b, &f); err != nil || len(f.Models) == 0 {
		log.Printf("pricing: pricing.json 解析失败或 models 为空，回退缺省参考价: %v", err)
		return p
	}
	// 整体覆盖只作用于 models 与 currency：CNY_RATE 缺字段或非正值回落
	// 内置缺省（否则手编旧格式文件会令折算率静默归 0，成本节 cny 全 0
	// 失真）；currency 缺字段=USD（旧手编文件向后兼容，×RATE 原行为）。
	if f.CNYRate <= 0 {
		f.CNYRate = defaultCNYRate
	}
	if f.Currency == "" {
		f.Currency = CurrencyUSD
	}
	return f
}

// PickPrice 按 date（YYYY-MM-DD）选生效段：取 from≤date 中 From 最大
// （最新）的段；date 早于全部 from 段→回退最早段（v14 定案：历史无价
// 跳 0 会让老数据成本闪断为 0，比用现价更误导），unpriced 仅真无该模型
// 条目时进。From 空段视为恒生效（任何 date 命中）。YYYY-MM-DD 定长格式
// 字典序=时间序；非法 From 手误按字典序参与（垃圾进垃圾出，不炸）。
func PickPrice(segs PriceSegments, date string) (ModelPrice, bool) {
	if len(segs) == 0 {
		return ModelPrice{}, false
	}
	best := -1
	for i := range segs {
		f := segs[i].From
		if f != "" && f > date {
			continue // 未生效段
		}
		// 候选中取 From 最大者（空 From 视 "" 最小——恒生效段会被任何
		// 显式日期段覆盖，符合分段语义）。
		if best == -1 || segs[i].From >= segs[best].From {
			best = i
		}
	}
	if best == -1 {
		best = 0 // 早于全部 from：回退最早段
		for i := range segs {
			if segs[i].From < segs[best].From {
				best = i
			}
		}
	}
	return segs[best], true
}

// CostDay 是 cost.days 一行（与外层 days 同日历骨架对齐，便于前端按
// date join；无快照/无价模型日金额 0）。CNY 表下 usd 恒 0（禁把 CNY
// 金额标成 USD），USD 表下 cny=usd×CNYRate 一次乘（v11 人民币契约）。
type CostDay struct {
	Date string  `json:"date"`
	USD  float64 `json:"usd"`
	CNY  float64 `json:"cny"`
}

// Cost 是 /api/usage 响应的 cost 节（契约 v4.5；v11 增人民币：usd 字段
// 全保留向后兼容；v14 增 currency=CNY 直累分支与 currency 字段）。
type Cost struct {
	WindowUSD      float64   `json:"window_usd"`
	Days           []CostDay `json:"days"`
	Priced         bool      `json:"priced"` // 窗口内模型全有价
	UnpricedModels []string  `json:"unpriced_models"`
	CNYRate        float64   `json:"cny_rate"`   // 生效折算率（含回落后值；CNY 表下不参与计算）
	WindowCNY      float64   `json:"window_cny"` // USD 表=window_usd×CNYRate；CNY 表=Σ日 cny 直累
	Currency       string    `json:"currency"`   // 计价币种（USD/CNY）
}

// ComputeCost 由窗口 usage_snapshot 行计算成本节：先按 (date,model)
// 聚合三元 token，再逐聚合组按当日生效段一次乘价
// （((in−cr)×pin + out×pout + cr×pcr)/1e6——in 已含 cr，减出真实增量，
// v14 双计修复）。cr>in 的脏数据 clamp 增量为 0（口径不变量下不可达，
// 防御负成本）。无价模型计 0 并列入 unpriced_models（排序去重，
// 确定性输出）；priced=窗口无任何无价模型。windowDays 是外层 days 的
// 日历骨架——cost.days 与之对齐（缺快照日金额 0）。
func ComputeCost(dataDir string, snaps []store.UsageRow, windowDays []string) Cost {
	cost := Cost{Days: make([]CostDay, len(windowDays)), UnpricedModels: []string{}}
	for i, d := range windowDays {
		cost.Days[i] = CostDay{Date: d}
	}
	dayIdx := make(map[string]*CostDay, len(windowDays))
	for i := range cost.Days {
		dayIdx[cost.Days[i].Date] = &cost.Days[i]
	}
	table := LoadPricing(dataDir)
	cnyTable := table.Currency == CurrencyCNY
	type tokAgg struct{ in, out, cr int64 }
	agg := map[string]map[string]*tokAgg{} // date → model → Σtokens
	for _, s := range snaps {
		byModel := agg[s.Date]
		if byModel == nil {
			byModel = map[string]*tokAgg{}
			agg[s.Date] = byModel
		}
		a := byModel[s.Model]
		if a == nil {
			a = &tokAgg{}
			byModel[s.Model] = a
		}
		a.in += s.TokIn
		a.out += s.TokOut
		a.cr += s.CacheRead
	}
	unpriced := map[string]bool{}
	for date, byModel := range agg {
		day := dayIdx[date]
		if day == nil {
			continue // 理论不可达（snaps 已按窗口过滤），防御回归
		}
		for model, a := range byModel {
			p, ok := PickPrice(table.Models[model], date)
			if !ok {
				unpriced[model] = true
				continue // 计 0：不臆造价格（unpriced_models 披露）
			}
			inc := a.in - a.cr
			if inc < 0 {
				inc = 0 // 脏数据防御（in≥cr 口径不变量下不可达）
			}
			amount := (float64(inc)*p.In + float64(a.out)*p.Out + float64(a.cr)*p.CacheRead) / 1e6
			if cnyTable {
				day.CNY += amount // CNY 直累，禁再乘 RATE（领域致命项 6）
			} else {
				day.USD += amount
			}
		}
	}
	for m := range unpriced {
		cost.UnpricedModels = append(cost.UnpricedModels, m)
	}
	sort.Strings(cost.UnpricedModels)
	cost.Priced = len(cost.UnpricedModels) == 0
	cost.CNYRate = table.CNYRate
	cost.Currency = table.Currency
	if cnyTable {
		// window_cny=Σ日 cny 直累；usd 恒 0（币种语义不可混标）。
		for i := range cost.Days {
			cost.WindowCNY += cost.Days[i].CNY
		}
		return cost
	}
	// USD 表：cny 对日终 usd 值一次乘（与 usd 聚合后求和同点），禁逐
	// 聚合组乘累加——舍入漂移会破坏 window_cny==window_usd×rate 的
	// 精确对应。
	for i := range cost.Days {
		cost.Days[i].CNY = cost.Days[i].USD * table.CNYRate
		cost.WindowUSD += cost.Days[i].USD
	}
	cost.WindowCNY = cost.WindowUSD * table.CNYRate
	return cost
}
