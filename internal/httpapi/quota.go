// quota.go 实现额度客户端（task/2026-10-11 计划 C1）：GET 智谱额度端点
// （Bearer key），60s 进程内缓存。fail-open：无 key/上游失败/解析失败
// 一律 available=false（消费端按 available 隐藏额度行），禁阻塞主数据路径。
// key 铁律（领域致命项 4）：任何路径禁打印 key/落日志，key 只经内存传递。
package httpapi

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// quotaCacheTTL 进程内缓存窗（失败结果同样进缓存——防上游故障期打爆）。
	quotaCacheTTL = 60 * time.Second
	// quotaHTTPTimeout 单次上游拉取超时（消费端高频轮询，8s 上限防堆积）。
	quotaHTTPTimeout = 8 * time.Second
	// quotaMaxBodyBytes 响应体硬上限（额度 JSON 远小于此，防异常响应拖内存）。
	quotaMaxBodyBytes = 1 << 20
	// defaultQuotaURL 智谱额度查询端点（计划 C1 定稿常量）。
	defaultQuotaURL = "https://open.bigmodel.cn/api/monitor/usage/quota/limit"
	// quotaProviderID 是 ~/.zcode/v2/config.json 中 coding plan 的 provider 键。
	quotaProviderID = "builtin:bigmodel-coding-plan"
	// quotaLimitType 只认信用额度行（其他 type 跳过）。
	quotaLimitType = "CREDIT_LIMIT"
	// unit 语义（上游契约）：3=5 小时窗、6=周窗。
	quotaUnitFiveHour = 3
	quotaUnitWeek     = 6
)

// quotaWindow 是 five_hour/week 的公共形状；reset_at 为毫秒时间戳，
// 上游缺省 → null（指针 nil 序列化）。
type quotaWindow struct {
	Used    int64   `json:"used"`
	Total   int64   `json:"total"`
	Pct     float64 `json:"pct"`
	ResetAt *int64  `json:"reset_at"`
}

// quotaResult 是 /api/usage/live quota 键的值；available=false 时两个窗口
// 键省略（omitempty）——消费端按 available 整行隐藏。
type quotaResult struct {
	Available bool         `json:"available"`
	FiveHour  *quotaWindow `json:"five_hour,omitempty"`
	Week      *quotaWindow `json:"week,omitempty"`
}

// quotaClient 拉取并缓存额度（stale-while-revalidate：fetch 锁外执行，
// 上游悬挂不拖累并发 handler）。fetching 是 CAS 在飞席（0/1）：保证每
// TTL 窗口至多一个上游 fetch（防惊群）；cond 供冷启动（缓存未建立）的
// 并发请求等待首个 fetch 落缓存。url/key 为空（无凭据）时 Fetch 恒
// available=false 且不出网——New 兜底构造的空客户端依赖此语义（quota
// 键常在契约）。
type quotaClient struct {
	url      string
	key      string
	hc       *http.Client
	mu       sync.Mutex
	cond     *sync.Cond // 关联 mu；缓存未建立且他人在飞时等待
	cache    *quotaResult
	cacheAt  time.Time
	fetching int32 // CAS 席：1=有在飞 fetch（每 TTL 窗至多一个）
}

// newQuotaClient 构造客户端；url/key 允许为空（= 恒不可用，不出网）。
func newQuotaClient(url, key string) *quotaClient {
	q := &quotaClient{url: url, key: key, hc: &http.Client{Timeout: quotaHTTPTimeout}}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// Fetch 返回当前额度快照（stale-while-revalidate）：TTL 命中直接回缓存
// （锁内零 IO）；过期时 CAS 抢在飞席——抢到者锁外拉取，未抢到者立即
// 返回当前缓存（可能过期，可接受——在飞者完成后下一请求命中刷新值）；
// 缓存未建立的冷启动并发请求等待首个 fetch（无旧值可 stale 返回）。
// 失败结果同样进缓存 60s（防打爆语义不变）。
func (q *quotaClient) Fetch() quotaResult {
	for {
		q.mu.Lock()
		// 冷启动：缓存未建立且他人在飞——等首个 fetch 落缓存（Broadcast
		// 唤醒；fetch 失败也写缓存，等待者拿到的失败值同样进 60s 缓存）。
		for q.cache == nil && atomic.LoadInt32(&q.fetching) == 1 {
			q.cond.Wait()
		}
		if q.cache != nil && time.Since(q.cacheAt) < quotaCacheTTL {
			res := *q.cache
			q.mu.Unlock()
			return res
		}
		q.mu.Unlock()
		if atomic.CompareAndSwapInt32(&q.fetching, 0, 1) {
			break // 抢到席：锁外 fetch
		}
		// 未抢到席：有旧值 → 立即 stale 返回（锁内零网络等待，P2 核心）；
		// 无旧值（竞态窗口：锁内见席空、CAS 前被抢）→ 回循环走冷启动等待。
		q.mu.Lock()
		hasCache := q.cache != nil
		var res quotaResult
		if hasCache {
			res = *q.cache
		}
		q.mu.Unlock()
		if hasCache {
			return res
		}
	}
	// 在飞席持有者：defer 保证席必清（含 panic 路径）+ 唤醒冷启动等待者。
	defer func() {
		atomic.StoreInt32(&q.fetching, 0)
		q.mu.Lock()
		q.cond.Broadcast()
		q.mu.Unlock()
	}()
	// 锁外拉取：网络悬挂（≤8s）不占 mu，其他 handler 不在锁上排队。
	res := q.fetchUpstream()
	q.mu.Lock()
	q.cache = &res
	q.cacheAt = time.Now()
	q.mu.Unlock()
	return res
}

// fetchUpstream 单次拉取；任何失败（无凭据/构造请求/网络/非 200/解析/
// 业务 code!=200/无 limits）返回 available=false 零值，不重试（重试由
// 下个缓存刷新周期天然获得）。
func (q *quotaClient) fetchUpstream() quotaResult {
	if q.url == "" || q.key == "" {
		return quotaResult{} // 无凭据：不出网（测试零真实网络依赖此守卫）
	}
	req, err := http.NewRequest(http.MethodGet, q.url, nil)
	if err != nil {
		return quotaResult{}
	}
	req.Header.Set("Authorization", "Bearer "+q.key)
	resp, err := q.hc.Do(req)
	if err != nil {
		return quotaResult{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return quotaResult{}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, quotaMaxBodyBytes))
	if err != nil {
		return quotaResult{}
	}
	return parseQuotaPayload(body)
}

// quotaLimitRaw 是上游 limits[] 行的宽松形状：数值统一 float64 承接
// （防上游整数/浮点漂移导致整包解析失败），取值时再收敛 int64。
type quotaLimitRaw struct {
	Type          string   `json:"type"`
	Unit          int      `json:"unit"`
	Usage         float64  `json:"usage"`
	CurrentValue  float64  `json:"currentValue"`
	Percentage    *float64 `json:"percentage"`
	NextResetTime *float64 `json:"nextResetTime"`
}

type quotaRespRaw struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Limits []quotaLimitRaw `json:"limits"`
	} `json:"data"`
}

// parseQuotaPayload 解析上游 JSON：只认 type=CREDIT_LIMIT 行，unit 3/6
// 分别映射 five_hour/week；percentage 缺省回退 used/total*100（保留 1 位，
// total=0→0 除零守卫）；nextResetTime 缺省 → reset_at=null。
// code!=200/无 limits/解析失败 → available=false。
func parseQuotaPayload(body []byte) quotaResult {
	var raw quotaRespRaw
	if err := json.Unmarshal(body, &raw); err != nil {
		return quotaResult{}
	}
	if raw.Code != 200 || len(raw.Data.Limits) == 0 {
		return quotaResult{}
	}
	res := quotaResult{Available: true}
	for _, l := range raw.Data.Limits {
		if l.Type != quotaLimitType {
			continue
		}
		w := &quotaWindow{Used: int64(l.CurrentValue), Total: int64(l.Usage)}
		if l.Percentage != nil {
			w.Pct = math.Round(*l.Percentage*10) / 10
		} else if w.Total != 0 {
			w.Pct = math.Round(float64(w.Used)/float64(w.Total)*1000) / 10
		}
		if l.NextResetTime != nil {
			ms := int64(*l.NextResetTime)
			w.ResetAt = &ms
		}
		switch l.Unit {
		case quotaUnitFiveHour:
			res.FiveHour = w
		case quotaUnitWeek:
			res.Week = w
		}
	}
	return res
}

// defaultQuotaCreds 解析 <home>/.zcode/v2/config.json 的额度凭据：provider→
// builtin:bigmodel-coding-plan→options→apiKey（逐层 map 类型断言，任一
// 缺失 → ok=false fail-open）。url 恒为常量端点。文件读失败/无文件 →
// ok=false。home 空串回落 os.UserHomeDir()（生产路径）；New 传入
// homeDir（WithHomeDir 注入）使测试可指假根，零真实环境读取——真实
// config.json mtime 变化不再拖动整包 testcache。本函数无任何日志输出
// （key 禁入日志）。
func defaultQuotaCreds(home string) (url, key string, ok bool) {
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", "", false
		}
		home = h
	}
	body, err := os.ReadFile(filepath.Join(home, ".zcode", "v2", "config.json"))
	if err != nil {
		return "", "", false
	}
	var cfg map[string]any
	if err := json.Unmarshal(body, &cfg); err != nil {
		return "", "", false
	}
	prov, okProv := cfg["provider"].(map[string]any)
	if !okProv {
		return "", "", false
	}
	entry, okEntry := prov[quotaProviderID].(map[string]any)
	if !okEntry {
		return "", "", false
	}
	opts, okOpts := entry["options"].(map[string]any)
	if !okOpts {
		return "", "", false
	}
	key, okKey := opts["apiKey"].(string)
	if !okKey || key == "" {
		return "", "", false
	}
	return defaultQuotaURL, key, true
}
