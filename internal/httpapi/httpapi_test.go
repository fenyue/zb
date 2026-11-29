package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"zb/internal/store"
)

func seedStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	seed := []store.Payload{
		{Kind: store.KindLesson, Shard: "experiment", Ref: "1", Title: "示例条目一", HitCount: 2,
			Body: "1 | 08-24 | 示例条目一 | 根因`x`\"y\" | 模式🚀 \\| pipe"},
		{Kind: store.KindLesson, Shard: "toolchain", Ref: "2", Title: "MSYS 路径改写与正则语义冲突", HitCount: 1,
			Body: "2 | 08-25 | MSYS 路径改写与正则语义冲突 | 根因 | 模式"},
		{Kind: store.KindKnowledge, Shard: "示例领域", Ref: "kb-示例", Title: "示例条目二",
			Summary: "示例摘要", Aliases: "demo, 示例别名, sample", HitCount: 0,
			Body: "# 示例条目二\n\naliases: demo, 示例别名, sample\n"},
	}
	for i, p := range seed {
		op, _, err := s.PutEntry(p)
		if err != nil || op != store.OpAdd {
			t.Fatalf("灌入 %d: op=%s err=%v", i, op, err)
		}
	}
	return s
}

// getJSON 请求 url 并解析 JSON 响应。
func getJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("响应非 JSON %q: %v", string(raw), err)
	}
	return resp.StatusCode, m
}

func TestRESTEndpoints(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	// health。
	code, m := getJSON(t, ts.URL+"/api/health")
	if code != 200 || m["ok"] != true || m["version"] != "0.2.0-test" {
		t.Errorf("health 异常: code=%d %v", code, m)
	}

	// lessons：URL 编码中文 q=%E7%A4%BA%E4%BE%8B（"示例"），2 rune → LIKE。
	code, m = getJSON(t, ts.URL+"/api/lessons?q=%E7%A4%BA%E4%BE%8B&limit=20")
	if code != 200 {
		t.Fatalf("lessons code=%d", code)
	}
	results, _ := m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("lessons '示例' 应命中 1 条，实得 %d: %v", len(results), m)
	}
	first, _ := results[0].(map[string]any)
	if first["shard"] != "experiment" || first["ref"] != "1" || first["hit_count"] != float64(2) {
		t.Errorf("lessons 字段异常: %v", first)
	}
	body, _ := first["body"].(string)
	// T5：body 是展示行 "#<handle> 08-24 | …"，数字编号已剥离；特殊符号仍完整往返。
	if !regexp.MustCompile(`^#[0-9a-z]{4,} 08-24 \| 示例条目一`).MatchString(body) {
		t.Errorf("lessons body 应为 #handle 展示行（数字编号剥离）: %q", body)
	}
	if !strings.Contains(body, "模式🚀") || !strings.Contains(body, `根因`+"`x`") {
		t.Errorf("lessons body 特殊符号应完整往返: %q", body)
	}

	// lessons：q 空=浏览模式（契约 v2），hit_count 降序（experiment 2 > toolchain 1）。
	code, m = getJSON(t, ts.URL+"/api/lessons")
	if code != 200 {
		t.Fatalf("lessons 浏览模式 code=%d: %v", code, m)
	}
	results, _ = m["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("lessons 浏览应 2 条，实得 %d: %v", len(results), m)
	}
	b0, _ := results[0].(map[string]any)
	if b0["shard"] != "experiment" || b0["hit_count"] != float64(2) {
		t.Errorf("lessons 浏览首条应为 hit_count 最高的 experiment: %v", b0)
	}
	// 下发守卫：每行必含 date_norm 键（前端 /kb 日期排序键；种子值为空串，
	// 键在即合格——缺失=序列化契约缺口）。
	for _, r := range results {
		row, _ := r.(map[string]any)
		if _, ok := row["date_norm"]; !ok {
			t.Errorf("lessons 行缺 date_norm 排序键: %v", row)
		}
	}

	// knowledge full=1：附全文。
	code, m = getJSON(t, ts.URL+"/api/knowledge?q=%E7%A4%BA%E4%BE%8B&full=1")
	if code != 200 {
		t.Fatalf("knowledge code=%d", code)
	}
	results, _ = m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("knowledge '示例' 应命中 1 条，实得 %d: %v", len(results), m)
	}
	kb, _ := results[0].(map[string]any)
	if kb["aliases"] != "demo, 示例别名, sample" {
		t.Errorf("knowledge aliases 异常: %v", kb["aliases"])
	}
	// 下发守卫：每行必含自增 id 且 >0（前端「入库时间」排序键）。
	for _, r := range results {
		row, _ := r.(map[string]any)
		if id, ok := row["id"].(float64); !ok || id <= 0 {
			t.Errorf("knowledge 行应含 id>0: %v", row)
		}
	}
	if body, _ := kb["body"].(string); !strings.Contains(body, "# 示例条目二") {
		t.Errorf("knowledge full=1 应附全文: %q", body)
	}

	// knowledge full=0：body 字段整个省略。
	_, m = getJSON(t, ts.URL+"/api/knowledge?q=demo&full=0")
	results, _ = m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("knowledge 'demo' 应命中 1 条: %v", m)
	}
	kb, _ = results[0].(map[string]any)
	if _, present := kb["body"]; present {
		t.Errorf("full=0 不应输出 body: %v", kb)
	}

	// browse 默认（q 空无 full；2026-11-11 列表瘦身拍板）：body 键整个
	// 缺席（带宽/内存治理——500 条全文可达 MB 级），其余键恒在供列表
	// 渲染与排序；默认 limit 回显 browseDefaultLimit=200。
	code, m = getJSON(t, ts.URL+"/api/knowledge")
	if code != 200 {
		t.Fatalf("knowledge browse code=%d: %v", code, m)
	}
	if m["limit"] != float64(browseDefaultLimit) {
		t.Errorf("browse 默认 limit 应回显 200，实得 %v", m["limit"])
	}
	results, _ = m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("knowledge browse 应 1 条（种子 1 知识），实得 %d: %v", len(results), m)
	}
	kb, _ = results[0].(map[string]any)
	if _, present := kb["body"]; present {
		t.Errorf("browse 默认不应输出 body（列表瘦身）: %v", kb)
	}
	for _, key := range []string{"id", "entry_id", "shard", "title", "aliases", "summary"} {
		if _, present := kb[key]; !present {
			t.Errorf("browse 行缺键 %s: %v", key, kb)
		}
	}
	if kb["title"] != "示例条目二" || kb["summary"] != "示例摘要" {
		t.Errorf("browse 行字段值异常: %v", kb)
	}

	// browse full=1：附全文（与检索 full=1 同语义，2026-11-11 断言补齐——
	// /kb 详情懒加载取全文的唯一入口）。
	_, m = getJSON(t, ts.URL+"/api/knowledge?full=1")
	results, _ = m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("knowledge browse full=1 应 1 条: %v", m)
	}
	kb, _ = results[0].(map[string]any)
	if body, _ := kb["body"].(string); !strings.Contains(body, "# 示例条目二") {
		t.Errorf("browse full=1 应附全文: %q", body)
	}

	// 未匹配路径 → 404 JSON。
	code, m = getJSON(t, ts.URL+"/api/nope")
	if code != 404 || m["error"] != "not found" {
		t.Errorf("404 应为 JSON: code=%d %v", code, m)
	}
	code, m = getJSON(t, ts.URL+"/definitely/missing")
	if code != 404 || m["error"] != "not found" {
		t.Errorf("深层 404 应为 JSON: code=%d %v", code, m)
	}
}

// TestStats 验证 /api/stats 形状：lessons/knowledge 按 kind 计数、
// candidates 只计待处理（promoted/dismissed 不算）。
func TestStats(t *testing.T) {
	t.Parallel()
	s := seedStore(t) // 2 lessons + 1 knowledge
	seedCandidate(t, s, "sig-stats-a", []string{"s1"})
	dismissedID := seedCandidate(t, s, "sig-stats-b", []string{"s2"})
	if err := s.SetCandidateStatus(dismissedID, store.CandStatusDismissed); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	code, m := getJSON(t, ts.URL+"/api/stats")
	if code != 200 {
		t.Fatalf("stats code=%d: %v", code, m)
	}
	if m["lessons"] != float64(2) || m["knowledge"] != float64(1) || m["candidates"] != float64(1) {
		t.Errorf("stats 应为 lessons=2 knowledge=1 candidates=1(仅待处理)，实得: %v", m)
	}
}

func TestUIPages(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	for path, want := range map[string][]string{
		"/": {"知识库"},
		// T2 /kb 排序栏容器 id 断言（防子串被 HTML 注释满足，v8 先例）。
		"/kb":    {"候选", `id="sortbar"`},
		"/usage": {"用量分析"}, // T9 重做：数据页（fetch /api/usage）
		// v9 合并表：#globalstats 分区保留（错误图不迁）；列头 th[data-sort]
		// 七键全断言（date/directory/title/total/requests/errors/error_rate）
		// ——缺键即排序绑定缺口；分组复选框 id=sess-group。id/data-attr
		// 断言防子串被 HTML 注释满足（教训）。
		"/sessions": {"会话体检", "全局统计", `id="globalstats"`,
			`data-sort="date"`, `data-sort="directory"`, `data-sort="title"`, `data-sort="total"`,
			`data-sort="requests"`, `data-sort="errors"`, `data-sort="error_rate"`,
			`id="sess-group"`, `id="sessbody"`},
		// 2026-11-29 M4：围栏规则管理/路径白名单两子区迁 /settings#guard，
		// 本页只留拦截统计卡（guard-content）；跳转链接守卫迁页锚点。
		// v14 报告列表按日合并守卫：reporttabs（任务过滤段容器）与
		// report-list（renderReports 渲染目标）id 断言（防子串被 HTML
		// 注释满足，v8 教训）。
		"/review": {"整理统计", "会话统计", `id="stats-card"`, `id="scopetabs"`, "围栏", `id="guard-card"`, `id="guard-content"`, `id="reporttabs"`, `id="report-list"`, "/settings#guard"},
		// 设置单页（八分区）与状态条页（安装态/预览 + 迁移跳转链接）。
		"/settings":  {"设置", "定时任务", "状态条与上下文", "围栏规则与白名单", `id="statusbar"`, `id="guard"`, `id="subagent"`},
		"/statusbar": {"状态条", `id="sb-state"`, `id="sb-preview"`, "/settings#statusbar"},
	} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ct := resp.Header.Get("Content-Type")
		if resp.StatusCode != 200 || !strings.Contains(ct, "text/html") {
			t.Errorf("UI %s 异常: code=%d ct=%s", path, resp.StatusCode, ct)
		}
		for _, w := range want {
			if !strings.Contains(string(raw), w) {
				t.Errorf("UI %s 缺少子串 %q", path, w)
			}
		}
		if path == "/review" {
			// D1 结构固化（修复轮）：scopetabs 必须嵌在 stats-card 内、
			// 且在 stats-content（renderStats 重建目标）之前——控件被移回
			// pagehead 或掉出包裹卡时此断言必红。
			iCard := strings.Index(string(raw), `id="stats-card"`)
			iTabs := strings.Index(string(raw), `id="scopetabs"`)
			iContent := strings.Index(string(raw), `id="stats-content"`)
			if iCard < 0 || iTabs < 0 || iContent < 0 || iCard >= iTabs || iTabs >= iContent {
				t.Errorf("/review 结构断裂: stats-card(%d) ⊃ scopetabs(%d) ⊃ stats-content(%d) 索引包含关系不成立",
					iCard, iTabs, iContent)
			}
			// B1 结构固化：guard-card ⊃ guard-content（renderGuardHits 只
			// 重建后者 innerHTML，包裹关系掉线时渲染目标丢失必红）。
			iGuard := strings.Index(string(raw), `id="guard-card"`)
			iGuardBody := strings.Index(string(raw), `id="guard-content"`)
			if iGuard < 0 || iGuardBody < 0 || iGuard >= iGuardBody {
				t.Errorf("/review 结构断裂: guard-card(%d) ⊃ guard-content(%d) 索引包含关系不成立",
					iGuard, iGuardBody)
			}
			// 2026-11-29 M4：规则管理/路径白名单两子区迁 /settings#guard。
			// 旧页不得残留渲染目标 id（双渲染源会互抢 innerHTML），跳转链接必在。
			for _, gone := range []string{`id="guard-rules-content"`, `id="guard-allow"`} {
				if strings.Contains(string(raw), gone) {
					t.Errorf("/review 残留已迁围栏子区 %s（应只在 /settings#guard）", gone)
				}
			}
			if !strings.Contains(string(raw), "/settings#guard") {
				t.Error("/review 缺 /settings#guard 跳转链接")
			}
			// T2 前端接线守卫（无 JS 测试框架——沿用 TestThemeCSSCommentLeak
			// 的 staticFS 内容断言模式）：app.js 须含 allow 文案映射与白名单
			// 动作/容器接线；mock.js 契约镜像须含 allow_paths 节。
			js, err := staticFS.ReadFile("static/app.js")
			if err != nil {
				t.Fatalf("读取嵌入 app.js: %v", err)
			}
			// 2026-11-29 M3/M4：定时任务/搜索 Key/impl 密钥文案自 app.js 齿轮
			// 浮窗迁 settings.js（/settings 页）。文案守卫按「页面资产并集」
			// 断言（app.js + settings.js），防迁页后守卫锚点误红；结构性/唯一
			// 性断言仍只看 app.js。
			sjs, err := staticFS.ReadFile("static/settings.js")
			if err != nil {
				t.Fatalf("读取嵌入 settings.js: %v", err)
			}
			pagejs := string(js) + string(sjs)
			// 2026-11-29 M4：白名单动作/容器接线随迁 settings.js（/settings#guard），
			// 按页面资产并集断言；动作名映射（ZB.zh.guardAction）仍在本页 app.js。
			for _, w := range []string{"'allow': '放行'"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少白名单文案映射 %q", w)
				}
			}
			for _, w := range []string{"add_allow", "remove_allow", "guard-allow"} {
				if !strings.Contains(pagejs, w) {
					t.Errorf("页面资产缺少白名单接线 %q", w)
				}
			}
			// T7 key 用途收窄守卫：ops 定时任务确定性引擎化后密钥仅
			// 「采纳建议自动实现(impl)」需要（整理/调优零模型零 key）；
			// 文案回退旧的「代理拉起/任务受阻」一刀切语义时必红。
			for _, w := range []string{"仅建议实现 impl 用", "impl 受阻", "整理/调优任务无需密钥"} {
				if !strings.Contains(pagejs, w) {
					t.Errorf("页面资产缺少 impl 密钥文案 %q", w)
				}
			}
			for _, stale := range []string{"代理拉起", "未配置（任务受阻）"} {
				if strings.Contains(string(js), stale) {
					t.Errorf("app.js 残留过时密钥文案 %q", stale)
				}
			}
			mj, err := staticFS.ReadFile("static/mock.js")
			if err != nil {
				t.Fatalf("读取嵌入 mock.js: %v", err)
			}
			if !strings.Contains(string(mj), "allow_paths") {
				t.Errorf("mock.js 缺少 allow_paths 契约镜像")
			}
			// 分页统一化守卫（T1-T3）：全局每页条数接线（localStorage 键 +
			// 读写入口）与 makePager 内选择器 class（class 名优于文案子串，
			// 防被 HTML 注释满足）；mock 数据量扩容须 >20 条（循环边界字面量
			// 对齐 mock.js 生成循环：围栏 25 条、报告 +21 条、候选会话 +21 条）。
			for _, w := range []string{"zb-pagesize", "ZB.getPageSize", "ZB.setPageSize", "pagesize-sel"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少分页条数接线 %q", w)
				}
			}
			// 报告行内任务 tab 互斥守卫（v15 2026-09-20）：双任务日展开后
			// 整理/调优一个显示一个隐藏——段定位属性+tab 委托+hidden 段懒加载
			// 跳过三要素齐备（class/属性名优于文案子串，防被注释满足）。
			for _, w := range []string{`data-rtab`, `data-task="`, "reportOpenTask", `closest('section[hidden]')`, "loadReportFrames"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少报告行内 tab 互斥接线 %q", w)
				}
			}
			// summary 任务 pill 直达守卫（v16 2026-09-20）：点哪个 pill 展开
			// 哪个段——pill 构造锚点（data-rjump=" 仅 summary 一处）+委托锚点
			// （closest('span[data-rjump]') 仅委托一处）双独占，防整块回退。
			for _, w := range []string{`data-rjump="`, `closest('span[data-rjump]')`} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少报告 pill 直达接线 %q", w)
				}
			}
			for _, w := range []string{"gi < 25", "rpi < 21", "csi < 21"} {
				if !strings.Contains(string(mj), w) {
					t.Errorf("mock.js 缺少数据扩容生成循环边界 %q（分页预览数据量回退）", w)
				}
			}
			// /kb 正文 Markdown 渲染守卫（2026-09-19）：index.html 须引 vendored
			// marked（缺失=ZB.md fail-open 降级纯文本）；app.js 须含渲染入口
			// 与渲染后文本节点高亮（ZB.mark 预注入在 md 化后弃用）。
			idx, err := staticFS.ReadFile("static/index.html")
			if err != nil {
				t.Fatalf("读取嵌入 index.html: %v", err)
			}
			if !strings.Contains(string(idx), "vendor/marked.min.js") {
				t.Errorf("index.html 缺少 vendored marked 引用")
			}
			// vendor 文件实体守卫：embed 目录漏 git add（拷贝缺失/误清）时
			// 他机 build embed 空、线上 404、ZB.md 静默降级而本测试照绿
			//——须直接断言嵌入内容非空且确为 marked 本体。
			vendor, err := staticFS.ReadFile("static/vendor/marked.min.js")
			if err != nil {
				t.Fatalf("读取嵌入 vendor/marked.min.js: %v", err)
			}
			if len(vendor) == 0 || !strings.Contains(string(vendor), "marked") {
				t.Errorf("vendored marked.min.js 缺失或内容异常（len=%d）", len(vendor))
			}
			for _, w := range []string{"ZB.md", "ZB.markText"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少 Markdown 渲染接线 %q", w)
				}
			}
			// T1a 主题换肤接线守卫：topbar 主题按钮 + 档位持久化键 + 浮窗
			// 入口（app.js）；theme.css 六套实名变体块与亮色特效规则齐备
			// （缺块=切档静默回落默认）。沿用 staticFS 内容断言模式。
			for _, w := range []string{"theme-btn", "zb-theme", "openThemePicker", "applyTheme"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少主题切换接线 %q", w)
				}
			}
			tcss, err := staticFS.ReadFile("static/theme.css")
			if err != nil {
				t.Fatalf("读取嵌入 theme.css: %v", err)
			}
			for _, w := range []string{
				`html[data-theme="night"]`, `html[data-theme="forest"]`, `html[data-theme="plum"]`,
				`html[data-theme="day"]`, `html[data-theme="paper"]`, `html[data-theme="sky"]`,
				"color-scheme: light",
			} {
				if !strings.Contains(string(tcss), w) {
					t.Errorf("theme.css 缺少主题变体 %q（切该档将静默回落默认）", w)
				}
			}
			// T1b PALETTE 接线守卫：图表色单一事实源=theme.css 令牌经
			// ZB.PALETTE 运行时读取（getComputedStyle）；切主题刷色板+重渲
			// 注册表齐备（缺接线=图表色不随主题走）。
			for _, w := range []string{"refreshPalette", "ZB.PALETTE", "_paletteRerenders", "rerenderCharts"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少 PALETTE 接线 %q", w)
				}
			}
			// T1b 反断言（精确十六进制+引号上下文，不伤注释里的历史值说明）：
			// 图表色字面量必须全量收编——手抄镜像残留=切主题后图表色失联。
			for _, stale := range []string{
				"'#c3d3ee'", "'#22d3ee'", "'#e8f0ff'", "'#c9d6f2'", "'#8b95b0'", "'#a3b0cc'",
				"'#64748b'", "'#ff5c7a'", "'#ffc23d'", "'#4da3ff'", "'#0e7490'", "'#a78bfa'",
				"'#34d399'", "'#ffb3c1'", "'#0891b2'", "'#6366f1'",
				"'rgba(94, 140, 255", "'rgba(148, 163, 184", "'rgba(255, 92, 122",
				"'rgba(8, 15, 30", "'rgba(6, 12, 26", "'rgba(139, 149, 176",
				"'rgba(100, 116, 139", "'rgba(34, 211, 238",
			} {
				if strings.Contains(string(js), stale) {
					t.Errorf("app.js 残留图表色字面量 %q（须走 ZB.PALETTE/theme.css 令牌）", stale)
				}
			}
			// T1b 令牌完备性守卫：--chart-ink（图表文字唯一源，app.js 原手抄
			// #c3d3ee 的令牌化）必须七处齐备（:root+6 变体，缺一处=该主题
			// 图表文字回落空值）。
			if n := strings.Count(string(tcss), "--chart-ink:"); n != 7 {
				t.Errorf("theme.css --chart-ink 应 7 处（:root+6 变体），实得 %d", n)
			}
			// T3 缩放 rem 改造守卫：body zoom 废除（Chromium 坐标记账错位
			// →切档指针漂移）改根字号方案——theme.css 禁残留 zoom: 属性
			// （html[data-zoom] 选择器本身含 "zoom=" 无冒号，不受此断言影响）；
			// 根字号三档与 app.js zoomFactor/fsz 接线（canvas 字号随档位乘算）
			// 必须齐备，缺件=切档图表文字不缩放或坐标漂移回归。
			if strings.Contains(string(tcss), "zoom:") {
				t.Errorf("theme.css 残留 zoom: 属性（坐标漂移回归，须用根字号 rem 方案）")
			}
			for _, w := range []string{
				`html[data-zoom="sm"] { font-size`, `html[data-zoom="lg"] { font-size`,
			} {
				if !strings.Contains(string(tcss), w) {
					t.Errorf("theme.css 缺少根字号档位规则 %q", w)
				}
			}
			for _, w := range []string{"zoomFactor", "ZB.fsz"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少缩放字号接线 %q（canvas 字号不随档位）", w)
				}
			}
			// v14 F2/F6 守卫：candidate「AI 起草」按钮接线+POST /draft 端点
			//（类名/路径/文案锚点组合，非裸文案子串）；齿轮浮窗 scheduleHTML
			// 的 setgroup 分组卡 2026-11-29 随迁 settings.js（#schedule 两任务
			// setrow 合并一格，组标题「整理与调优」），按页面资产并集断言。
			for _, w := range []string{"AI 起草", "/draft"} {
				if !strings.Contains(string(js), w) {
					t.Errorf("app.js 缺少 v14 接线 %q", w)
				}
			}
			for _, w := range []string{"setgroup", "整理与调优"} {
				if !strings.Contains(pagejs, w) {
					t.Errorf("页面资产缺少 v14 接线 %q", w)
				}
			}
			// T3 反断言：组件 font-size 全量 rem 化——px 残留=该处文字不随档位
			// 缩放（档位感残缺）；豁免=根字号三档定义本身（html[data-zoom]/
			// html 的 px 是档位源头，必须 px 字面量）。
			for _, m := range regexp.MustCompile(`font-size:\s*[\d.]+px`).FindAllString(string(tcss), -1) {
				if m != "font-size: 16px" && m != "font-size: 14px" && m != "font-size: 19px" {
					t.Errorf("theme.css 残留组件级 px font-size %q（须 rem 化随档位缩放）", m)
				}
			}
		}
		// 2026-11-29：设置页左导航布局结构固化——nav 在 panes 之前、panes 包住
		// 七个分区；默认只显「定时任务」（其余 section 带 hidden）；#guard 等
		// 既有跳转目标仍在 HTML（hash 定位在 settings.js）。结构断裂/默认区
		// 漂移/主题卡回潮时此断言必红。
		if path == "/settings" {
			page := string(raw)
			iNav := strings.Index(page, `id="set-nav"`)
			iPanes := strings.Index(page, `id="set-panes"`)
			iSched := strings.Index(page, `id="schedule"`)
			iGuard := strings.Index(page, `id="guard"`)
			if iNav < 0 || iPanes < 0 || iSched < 0 || iGuard < 0 ||
				!(iNav < iPanes && iPanes < iSched && iSched < iGuard) {
				t.Errorf("/settings 结构断裂: set-nav(%d) < set-panes(%d) < schedule(%d) < guard(%d) 顺序不成立",
					iNav, iPanes, iSched, iGuard)
			}
			if strings.Contains(page, `id="schedule" hidden`) {
				t.Error("/settings 默认分区 schedule 带 hidden（默认应显示定时任务）")
			}
			if !strings.Contains(page, `id="guard" hidden`) {
				t.Error("/settings 非默认分区 guard 缺 hidden（应只显默认分区）")
			}
			if strings.Contains(page, "theme-card") {
				t.Error("/settings 残留主题卡（主题入口应只在 topbar #theme-btn）")
			}
		}
		// v10 T1/T2 前端守卫（/sessions 页）：全库口径文案（「近 7 天」
		// 会话窗口语义清零；措辞挑会话页专属字面量——usage 页图表注释
		// 另有合法「7 天档」表述不受影响）+ v11 折叠动态分页接线（折叠组
		// =1 逻辑行哨兵 {hdr:g} 有意恢复，v10 的 it.hdr 禁令按 v11 用户
		// 拍板撤销；rowTotal=逻辑行动态分页与 sessionTotal 计数恒全量并存）。
		if path == "/sessions" {
			jsSess, err := staticFS.ReadFile("static/app.js")
			if err != nil {
				t.Fatalf("读取嵌入 app.js: %v", err)
			}
			for _, w := range []string{"全库范围内无会话统计数据", "全库 0 个会话", "const rowTotal = items.length",
				"out.push({ hdr: g })", "sessionTotal"} {
				if !strings.Contains(string(jsSess), w) {
					t.Errorf("app.js 缺少 v10/v11 会话页接线 %q", w)
				}
			}
			for _, stale := range []string{"在近 7 天无对应错误会话", "近 7 天无会话统计数据", "近 7 天 0 个会话"} {
				if strings.Contains(string(jsSess), stale) {
					t.Errorf("app.js 残留 v9 会话页实现 %q", stale)
				}
			}
		}
		// T3 忽略白名单守卫（2026-09-20）：渲染产物由 JS 运行时拼装、页面
		// 输出不可见——断言落 embed 内容级（staticFS 先例）：已忽略列表容器
		// id（ignoredlist）+ 签名级忽略按钮类（cand-ignore-sig）+ 三端点接线；
		// mock.js 契约镜像须含 IGNORED 数组与 ignored 路由（缺=mock 模式假绿）。
		// id/class/路径断言防文案子串被 HTML 注释满足（v8 教训）。
		if path == "/kb" {
			jsKb, err := staticFS.ReadFile("static/app.js")
			if err != nil {
				t.Fatalf("读取嵌入 app.js: %v", err)
			}
			for _, w := range []string{"ignoredlist", "cand-ignore-sig", "'/api/candidates/ignored'",
				"'/ignore'", "'/unignore'", "makeIgnoredCard",
				// T-A 二级忽略接线：dismissed 行「后续都忽略」按钮类 + 两段搜索框类
				"dismissed-ignore-sig", "ignored-search"} {
				if !strings.Contains(string(jsKb), w) {
					t.Errorf("app.js 缺少忽略白名单接线 %q", w)
				}
			}
			mjKb, err := staticFS.ReadFile("static/mock.js")
			if err != nil {
				t.Fatalf("读取嵌入 mock.js: %v", err)
			}
			for _, w := range []string{"IGNORED", "/api/candidates/ignored"} {
				if !strings.Contains(string(mjKb), w) {
					t.Errorf("mock.js 缺少忽略白名单契约镜像 %q", w)
				}
			}
		}
		// v14 F5 默认全部守卫：data-days="all" 按钮必须与 class="active"
		// 同标签（标签级正则提取后判属——纯文案子串可被 HTML 注释满足，
		// v8 教训）；数值档按钮一律不带 active；app.js days 缺省 'all'
		//（初始档与 HTML active 态两处漂移任一即红）。
		if path == "/usage" {
			reAll := regexp.MustCompile(`<button[^>]*data-days="all"[^>]*>`)
			m := reAll.FindString(string(raw))
			if m == "" || !strings.Contains(m, `class="active"`) {
				t.Errorf("usage.html data-days=all 按钮须同标签带 active: %q", m)
			}
			for _, b := range regexp.MustCompile(`<button[^>]*data-days="[0-9]+"[^>]*>`).
				FindAllString(string(raw), -1) {
				if strings.Contains(b, `class="active"`) {
					t.Errorf("数值档按钮不应 active（默认全部）: %q", b)
				}
			}
			jsUsage, err := staticFS.ReadFile("static/app.js")
			if err != nil {
				t.Fatalf("读取嵌入 app.js: %v", err)
			}
			if !strings.Contains(string(jsUsage), "let days = 'all'") {
				t.Errorf("app.js 缺少 days 缺省 'all'（F5 初始档接线）")
			}
		}
		if strings.HasPrefix(string(raw), "\xef\xbb\xbf") {
			t.Errorf("UI %s 不应带 BOM", path)
		}
	}
}

// TestZoomChartResizeGuard（v16）：缩放切档图表自适应守卫。rem 根字号切档
// 不触发原生 resize 事件，applyZoom 须在 rerenderCharts（字号重算）后
// dispatch 一枚 resize 复用全站 window-resize→chart.resize() 监听链，
// 否则 setOption 不重读容器尺寸、画布保持旧档宽度——大→中/小档 ECharts
// 画布向右溢出卡片（/usage 两卡+sessions 错误图+review 统计双图 5 实例同
// 根因；e2e 红绿基线 tmp/e2e-zoom-chart.js：修复前 10 FAIL→修复后 15/15
// PASS）。段内断言防全文 Contains 被无关 dispatch 误伤。
func TestZoomChartResizeGuard(t *testing.T) {
	t.Parallel()
	js, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("读取嵌入 app.js: %v", err)
	}
	iS := strings.Index(string(js), "function applyZoom(z) {")
	iE := strings.Index(string(js), "zoomSeg.addEventListener")
	if iS < 0 || iE < 0 || iE < iS {
		t.Fatalf("app.js applyZoom 段提取失败: start=%d end=%d", iS, iE)
	}
	seg := string(js[iS:iE])
	for _, w := range []string{
		"ZB.rerenderCharts()",                       // canvas 字号按新 zoomFactor 重算重渲
		"window.dispatchEvent(new Event('resize'))", // v16：画布尺寸跟随容器
	} {
		if !strings.Contains(seg, w) {
			t.Errorf("app.js applyZoom 段缺少 %q（切档图表将溢出卡片）", w)
		}
	}
	// 监听链底线：全站图表至少五处 window-resize→resize() 接线（usage×2/
	// sessions×1/review×2）——跌破=某页图表对切档/窗口变化失去自愈。
	if n := strings.Count(string(js), "window.addEventListener('resize'"); n < 5 {
		t.Errorf("app.js window resize 图表接线应 ≥5 处，实得 %d", n)
	}
}

// TestV13SparklineGuard（v13 T4）：/usage stat 卡 sparkline 结构契约。
// 渲染产物由 JS 运行时拼装、服务端页面输出不可见，断言落 embed 内容级
// （沿用 TestUIPages 的 staticFS 模式）；行为级冒烟由 tmp/v13-spark-smoke.js
// （node 提取真实函数体执行）覆盖。红线两条：①纯静态 SVG 终态直渲染
// （IAB rAF 节流态可见性优先，countUp 前科——模板段与 .spark CSS 段
// 均禁 animation/SMIL）；②不渲染守卫（序列 <2 或 max<=0 全 0 窗口），
// 防"零值序列被当语义值消费"与空窗占位。
func TestV13SparklineGuard(t *testing.T) {
	t.Parallel()
	js, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("读取嵌入 app.js: %v", err)
	}
	// 模板结构契约：spark 容器（装饰性 SVG 须 aria-hidden）+ viewBox
	// 100×28（与 CSS .spark 高 28px 互锁）+ polygon area 底边 0,28..100,28
	// + polyline 数据线。
	for _, w := range []string{
		`<div class="spark" aria-hidden="true">`,
		`<svg viewBox="0 0 100 28" preserveAspectRatio="none">`,
		`<polygon points="0,28 `,
		`<polyline points="`,
		`</svg></div>`,
	} {
		if !strings.Contains(string(js), w) {
			t.Errorf("app.js sparkline 模板缺少 %q", w)
		}
	}
	// 不渲染守卫与归一化不变量（min/max 拉伸 0..28、min==max 平线 y=14）：
	// 精确匹配实现字面量——公式改写（y 翻转/平线档位变化）须显式过此断言。
	for _, w := range []string{
		`spark.length < 2`, `!(max > 0)`,
		`span > 0 ? 28 - ((v - min) / span) * 28 : 14`,
	} {
		if !strings.Contains(string(js), w) {
			t.Errorf("app.js sparkline 守卫/归一化缺少 %q", w)
		}
	}
	// 接线三处：statCard html 态（缓存占比卡）+ 数字态 + costCard（变量名
	// spark）——任一分支掉线=该卡 spark 静默消失。
	if n := strings.Count(string(js), "sparkHTML(s.spark)"); n != 2 {
		t.Errorf("app.js sparkHTML(s.spark) 应 2 处（statCard html/数字态），实得 %d", n)
	}
	if !strings.Contains(string(js), "sparkHTML(spark)") {
		t.Errorf("app.js 缺少 costCard 侧 sparkHTML(spark) 接线")
	}
	// 静态性红线：对模板字面量段（运行时真正拼出的 HTML）提取后断言禁
	// anim——全文 Contains 会被函数头注释「零动画零 rAF」表述反向误伤。
	iS := strings.Index(string(js), `'<div class="spark"`)
	iE := strings.Index(string(js), `</svg></div>'`)
	if iS < 0 || iE < 0 || iE < iS {
		t.Fatalf("app.js sparkline 模板段提取失败: start=%d end=%d", iS, iE)
	}
	if seg := string(js[iS:iE]); strings.Contains(seg, "anim") {
		t.Errorf("sparkline 模板段含动画依赖 %q（须纯静态 SVG 终态直渲染）", seg)
	}
	// theme.css 侧：.spark 规则段提取——缺省 chart-1 + nth-child(6n+2..6n+6)
	// 五档循环 chart-2..6（与 .card.stat 区分条同序）；段内禁 animation。
	tcss, err := staticFS.ReadFile("static/theme.css")
	if err != nil {
		t.Fatalf("读取嵌入 theme.css: %v", err)
	}
	// CRLF 检出归一（Windows core.autocrlf 下段边界是 \r\n\r\n，\n\n 会失配）。
	cssText := strings.ReplaceAll(string(tcss), "\r\n", "\n")
	cs := strings.Index(cssText, ".spark {")
	if cs < 0 {
		t.Fatalf("theme.css 缺少 .spark 基础规则")
	}
	ceRel := strings.Index(cssText[cs:], "\n\n")
	if ceRel < 0 {
		t.Fatalf("theme.css .spark 段无结束边界")
	}
	seg := cssText[cs : cs+ceRel]
	if n := strings.Count(seg, ".spark polygon"); n != 6 {
		t.Errorf("theme.css .spark polygon 应 6 处（缺省+6n+2..6n+6），实得 %d", n)
	}
	if n := strings.Count(seg, ".spark polyline"); n != 6 {
		t.Errorf("theme.css .spark polyline 应 6 处（缺省+6n+2..6n+6），实得 %d", n)
	}
	for k := 2; k <= 6; k++ {
		w := fmt.Sprintf(".card.stat:nth-child(6n+%d) .spark", k)
		if !strings.Contains(seg, w) {
			t.Errorf("theme.css 缺少 sparkline 颜色循环档 %q", w)
		}
	}
	for _, w := range []string{"--chart-1-rgb", "vector-effect: non-scaling-stroke", "fill: none"} {
		if !strings.Contains(seg, w) {
			t.Errorf("theme.css .spark 段缺少 %q", w)
		}
	}
	if strings.Contains(seg, "animation") {
		t.Errorf("theme.css .spark 段含 animation（静态红线：IAB 节流态 sparkline 空白）")
	}
}

// TestTrendEventsGuard：/review 异常趋势卡「重大调整节点」清单保鲜守卫
// （2026-10-18 起因：清单停在 09-12，近 7/30 天窗口全被窗口过滤滤掉，
// 用户视角=功能凭空消失）。清单已数据化（GET /api/trend/events ← 数据根
// milestones.json），守卫双向改断言：①Go 内置默认表含 2026-10 批次五条
// （下次重大调整落地时同步 trendBuiltinEvents 须过此清单）；②app.js 含
// 端点 fetch 接线字面量（防前端接线静默脱落）；③全部档补零骨架接线沿用。
func TestTrendEventsGuard(t *testing.T) {
	t.Parallel()
	want := map[string]bool{
		"2026-09-21": true, "2026-09-29": true, "2026-10-09": true,
		"2026-10-13": true, "2026-10-17": true,
	}
	got := make(map[string]bool, len(trendBuiltinEvents))
	for _, ev := range trendBuiltinEvents {
		got[ev.Date] = true
	}
	for d := range want {
		if !got[d] {
			t.Errorf("trendBuiltinEvents 缺少 %s（重大调整节点清单停更）", d)
		}
	}
	js, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("读取嵌入 app.js: %v", err)
	}
	for _, w := range []string{`/api/trend/events`, `ZB.TREND_EVENTS`} {
		if !strings.Contains(string(js), w) {
			t.Errorf("app.js 缺少事件清单端点接线 %q", w)
		}
	}
	// 全部档补零骨架接线：早于数据起点的事件 prepend 全 0 日（30 天保留期
	// 根因修复）——实现改动须显式过此断言（防接线静默脱落）。
	for _, w := range []string{`ev.date < rows[0].date`, `pre.concat(rows)`} {
		if !strings.Contains(string(js), w) {
			t.Errorf("app.js 缺少全部档事件补骨架接线 %q", w)
		}
	}
}

// TestV13KbDrawGuard（v13 T5）：/kb 四栏图标描画动画契约（v3 三栏 + env 环境
// 速查地球图标，2026-11-18）。结构化断言——
// 纯 pathLength 子串会被 index.html L26 注释里的同名字面量满足（实测
// 陷阱，v8 纯文案子串教训同类）：
// ①embed 与 serveKB 页面输出双面：每个 colicon svg 块内描画元素
// （path/line/polyline）计数==pathLength="100" 计数——缺一即归一化
// 失效（dashoffset=100 对未归一化路径=描画立即完成或永不完成）；
// ②四栏描画元素总数 10（收件箱 2+警示 3+书本 2+地球 3），图标增删须显式同步；
// ③theme.css 接线：dasharray/dashoffset=100（与 pathLength 语义互锁）、
// draw keyframes、三栏 120ms 级差错相 delay（选择器上下文防 card.enter
// 同值 delay 误满足）。
func TestV13KbDrawGuard(t *testing.T) {
	t.Parallel()
	idx, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读取嵌入 index.html: %v", err)
	}
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/kb")
	if err != nil {
		t.Fatalf("GET /kb: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /kb: code=%d", resp.StatusCode)
	}
	check := func(src, tag string) {
		blocks := regexp.MustCompile(`<svg class="colicon"[\s\S]*?</svg>`).FindAllString(src, -1)
		if len(blocks) != 4 {
			t.Errorf("%s colicon svg 应 4 个，实得 %d", tag, len(blocks))
		}
		elemRe := regexp.MustCompile(`<path |<line |<polyline `)
		attrRe := regexp.MustCompile(`pathLength="100"`)
		total := 0
		for i, b := range blocks {
			el := elemRe.FindAllString(b, -1)
			at := attrRe.FindAllString(b, -1)
			if len(el) == 0 || len(el) != len(at) {
				t.Errorf("%s colicon svg#%d 描画元素 %d 个 vs pathLength %d 个（归一化缺失=描画动画失效）",
					tag, i+1, len(el), len(at))
			}
			total += len(el)
		}
		if total != 10 {
			t.Errorf("%s 四栏描画元素应 10 个（2+3+2+3），实得 %d", tag, total)
		}
	}
	check(string(idx), "embed")
	check(string(raw), "serveKB")
	tcss, err := staticFS.ReadFile("static/theme.css")
	if err != nil {
		t.Fatalf("读取嵌入 theme.css: %v", err)
	}
	for _, w := range []string{
		"stroke-dasharray: 100", "stroke-dashoffset: 100",
		"animation: draw 900ms", "@keyframes draw",
		`svg * { animation-delay: 0ms; }`, `svg * { animation-delay: 120ms; }`, `svg * { animation-delay: 240ms; }`,
	} {
		if !strings.Contains(string(tcss), w) {
			t.Errorf("theme.css 缺少描画动画接线 %q", w)
		}
	}
}

// TestStaticJSKnowAddGuard 守卫知识入库前端三符号（评审修复轮）：GET
// /static/app.js（FileServer 真实路径，GET 免鉴权）断言响应含 know-add
// 入口按钮 id、KNOW_SHARDS 知识域下拉清单与 validateKnowDraft 提交前校验
// 函数——三符号任一在重构中丢失即红（入口不可达/域下拉空/前端校验层失联）。
func TestStaticJSKnowAddGuard(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/static/app.js")
	if err != nil {
		t.Fatalf("GET /static/app.js: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("GET /static/app.js code=%d", resp.StatusCode)
	}
	for _, sym := range []string{"know-add", "KNOW_SHARDS", "validateKnowDraft"} {
		if !strings.Contains(string(raw), sym) {
			t.Errorf("app.js 缺少知识入库符号 %q（入口按钮/域清单/校验函数重构丢失）", sym)
		}
	}
}

// TestStaticDevOverride 守卫 ZB_WEBUI_STATIC dev 覆盖（T3）：设置 env 后
// /static/ FileServer 与 servePageWithToken（serveKB 路由）双读点均须命中
// 磁盘版；env 清空后读回 embed。t.Setenv 自动还原防污染同进程其他用例
// （依赖进程内 env，本用例不可 t.Parallel——包内现无并行用例）。
func TestStaticDevOverride(t *testing.T) {
	dir := t.TempDir()
	const pageMarker = "zb-t3-dev-override-page"
	const cssMarker = "zb-t3-dev-override-css"
	// 占位符必须带上：证明覆盖路径下 token 注入链不回归。
	page := "<!doctype html><title>kb</title><body>" + pageMarker + " __ZB_TOKEN__</body>"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(page), 0o644); err != nil {
		t.Fatalf("写磁盘 index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test-dev.css"), []byte("body{}"+cssMarker), 0o644); err != nil {
		t.Fatalf("写磁盘 test-dev.css: %v", err)
	}
	t.Setenv("ZB_WEBUI_STATIC", dir)

	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	// 读点①：/static/ FileServer——test-dev.css 是磁盘独有文件，200 且含
	// 标记即证覆盖生效（embed 无此文件）。
	resp, err := http.Get(ts.URL + "/static/test-dev.css")
	if err != nil {
		t.Fatalf("GET /static/test-dev.css: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), cssMarker) {
		t.Errorf("/static/test-dev.css 应命中磁盘版: code=%d 含标记=%v",
			resp.StatusCode, strings.Contains(string(raw), cssMarker))
	}

	// 读点②：servePageWithToken（走 serveKB 路由）——页面为磁盘版且
	// __ZB_TOKEN__ 占位符仍被注入替换（tokenFile 空 → 注入 ""）。
	resp2, err := http.Get(ts.URL + "/kb")
	if err != nil {
		t.Fatalf("GET /kb: %v", err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 || !strings.Contains(string(raw2), pageMarker) {
		t.Errorf("/kb 应命中磁盘版 index.html: code=%d 含标记=%v",
			resp2.StatusCode, strings.Contains(string(raw2), pageMarker))
	}
	if strings.Contains(string(raw2), "__ZB_TOKEN__") {
		t.Errorf("/kb token 占位符未被替换（覆盖路径下注入链回归）")
	}

	// env 清空后新构造的服务读回 embed：覆盖仅显式设置时生效，磁盘标记
	// 不得再出现（embed 版 /kb 含「知识库」文案可顺带核对）。
	t.Setenv("ZB_WEBUI_STATIC", "")
	ts2 := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts2.Close()
	resp3, err := http.Get(ts2.URL + "/kb")
	if err != nil {
		t.Fatalf("GET /kb (embed): %v", err)
	}
	raw3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != 200 || strings.Contains(string(raw3), pageMarker) {
		t.Errorf("env 清空后 /kb 应回 embed 版: code=%d 含磁盘标记=%v",
			resp3.StatusCode, strings.Contains(string(raw3), pageMarker))
	}
	if !strings.Contains(string(raw3), "知识库") {
		t.Errorf("env 清空后 /kb 应为 embed 版（含「知识库」文案）")
	}
}

// TestStaticETag 守卫 /static/ 强 ETag 协商缓存：首次 200 带 ETag+
// no-cache；同 ETag 重发 If-None-Match 得 304 空体；陈旧 ETag 回 200
// 全量；/api/ 仍走 no-store 且不带 ETag（noStoreAPI 防回归——ETag 包装
// 只允许作用于 /static/ 前缀）。
func TestStaticETag(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/static/app.js")
	if err != nil {
		t.Fatalf("GET /static/app.js: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(raw) == 0 {
		t.Fatalf("首次 GET code=%d body=%d 字节", resp.StatusCode, len(raw))
	}
	etag := resp.Header.Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) {
		t.Fatalf("ETag 缺失或非强 ETag 形态: %q", etag)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control=%q, 期望 no-cache", cc)
	}

	// If-None-Match 命中 → 304 空体（ETag 头仍在，供下次协商）。
	req, err := http.NewRequest("GET", ts.URL+"/static/app.js", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", etag)
	resp304, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b304, _ := io.ReadAll(resp304.Body)
	resp304.Body.Close()
	if resp304.StatusCode != 304 || len(b304) != 0 {
		t.Fatalf("再验证 code=%d body=%d 字节, 期望 304 空体", resp304.StatusCode, len(b304))
	}
	if got := resp304.Header.Get("ETag"); got != etag {
		t.Fatalf("304 响应 ETag=%q, 期望 %q", got, etag)
	}

	// 陈旧 ETag → 200 全量重传。
	req2, err := http.NewRequest("GET", ts.URL+"/static/app.js", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("If-None-Match", `"stale-etag"`)
	resp200, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp200.Body.Close()
	if resp200.StatusCode != 200 {
		t.Fatalf("陈旧 ETag code=%d, 期望 200", resp200.StatusCode)
	}

	// /api/ 防回归：no-store 中间件不受影响，且不掺 ETag。
	respAPI, err := http.Get(ts.URL + "/api/health")
	if err != nil {
		t.Fatalf("GET /api/health: %v", err)
	}
	respAPI.Body.Close()
	if cc := respAPI.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("/api/health Cache-Control=%q, 期望 no-store", cc)
	}
	if got := respAPI.Header.Get("ETag"); got != "" {
		t.Fatalf("/api/ 不应带 ETag: %q", got)
	}
}

// TestStaticETagDevOverride 守卫 ZB_WEBUI_STATIC 覆盖目录下 ETag 不缓存：
// dev 热更新改文件后 ETag 必变——缓存命中旧 ETag 会让浏览器得 304 陈旧
// 内容，热更新工作流（AGENTS.md UI 热更新）失效。t.Setenv 依赖进程内
// env，本用例不可 t.Parallel。
func TestStaticETagDevOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "probe.js"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZB_WEBUI_STATIC", dir)
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	get := func() string {
		t.Helper()
		resp, err := http.Get(ts.URL + "/static/probe.js")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET /static/probe.js code=%d", resp.StatusCode)
		}
		return resp.Header.Get("ETag")
	}
	e1 := get()
	if e1 == "" {
		t.Fatal("dev 覆盖模式下 ETag 缺失")
	}
	if err := os.WriteFile(filepath.Join(dir, "probe.js"), []byte("v2-content-changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if e2 := get(); e2 == e1 {
		t.Fatalf("dev 热更新后 ETag 未变: %q（缓存陈旧会回 304 旧内容）", e2)
	}
}

// TestStartPortBindAndFiles：v5 端口固定语义——wanted>0 精确绑定（被占即
// 失败且错误文案含 --port 建议，不再探测漂移）；wanted==0 内核临时端口
// （仅测试语义，并行实例互不冲突）；端口/token 文件内容与覆盖写不回归。
func TestStartPortBindAndFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// 并发起两个实例（各自 port-file 子目录）：临时端口不冲突、文件内容正确。
	ln1, err := Start("127.0.0.1", 0, filepath.Join(dir, "a", "zb.port"))
	if err != nil {
		t.Fatalf("实例 1 Start: %v", err)
	}
	defer ln1.Close()
	ln2, err := Start("127.0.0.1", 0, filepath.Join(dir, "b", "zb.port"))
	if err != nil {
		t.Fatalf("实例 2 Start: %v", err)
	}
	defer ln2.Close()

	p1 := ln1.Addr().(*net.TCPAddr).Port
	p2 := ln2.Addr().(*net.TCPAddr).Port
	if p1 == p2 {
		t.Fatalf("并发实例端口冲突: %d", p1)
	}

	// 端口文件内容 = 127.0.0.1:<port>。
	for _, c := range []struct {
		path string
		port int
	}{
		{filepath.Join(dir, "a", "zb.port"), p1},
		{filepath.Join(dir, "b", "zb.port"), p2},
	} {
		b, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatalf("读端口文件 %s: %v", c.path, err)
		}
		if got, want := string(b), fmt.Sprintf("127.0.0.1:%d", c.port); got != want {
			t.Errorf("端口文件内容 %q != %q", got, want)
		}
	}

	// token 文件：同目录 zb.token，32 hex；两实例内容互不相同（独立随机）。
	tok1, err := os.ReadFile(filepath.Join(dir, "a", "zb.token"))
	if err != nil {
		t.Fatalf("读 token 文件: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).Match(tok1) {
		t.Errorf("token 应为 32 hex: %q", string(tok1))
	}
	tok2, err := os.ReadFile(filepath.Join(dir, "b", "zb.token"))
	if err != nil {
		t.Fatalf("读 token 文件 2: %v", err)
	}
	if string(tok1) == string(tok2) {
		t.Errorf("两实例 token 不应相同")
	}
	// P2-2：token 文件 0o600（POSIX 权限位；Windows 由 ACL 管理，跳过断言）。
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, "a", "zb.token"))
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("token 文件权限=%o 期望 600", perm)
		}
	}

	// 显式端口被实例 1 占用：精确绑定必须失败（禁探测跳过），且错误文案
	// 含可操作建议（--port 指定其他端口）。
	_, err = Start("127.0.0.1", p1, filepath.Join(dir, "c", "zb.port"))
	if err == nil {
		t.Fatalf("占用端口 %d 上再 Start 应失败", p1)
	}
	if !strings.Contains(err.Error(), "--port") {
		t.Errorf("占用错误文案应含 --port 建议: %v", err)
	}

	// 释放后精确绑定同一端口成功（wanted>0 语义即"钉死"该端口）；同
	// port-file 覆盖写不残留旧内容。
	ln1.Close()
	ln3, err := Start("127.0.0.1", p1, filepath.Join(dir, "a", "zb.port"))
	if err != nil {
		t.Fatalf("释放后显式绑定 %d: %v", p1, err)
	}
	defer ln3.Close()
	if got := ln3.Addr().(*net.TCPAddr).Port; got != p1 {
		t.Errorf("显式端口 %d 应精确绑定，实得 %d", p1, got)
	}
	b, err := os.ReadFile(filepath.Join(dir, "a", "zb.port"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), "127.0.0.1:"+strconv.Itoa(p1); got != want {
		t.Errorf("端口文件覆盖后 %q != %q", got, want)
	}
}

// TestKnowledgeLimitClamp（O12）：检索模式 limit clamp [1,200]——越上界取
// 边界 200 且响应回显生效值（可观测）；下界沿用正整数校验 400 拒绝；
// 浏览模式契约 v2 上限 500 不回归。
func TestKnowledgeLimitClamp(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	ts := httptest.NewServer(newTestAPI(t, s).Handler())
	defer ts.Close()

	// 检索 "示例"（URL 编码）limit=9999 → clamp 200；命中 1 条不截断。
	code, m := getJSON(t, ts.URL+"/api/knowledge?q=%E7%A4%BA%E4%BE%8B&limit=9999")
	if code != 200 {
		t.Fatalf("limit=9999 code=%d: %v", code, m)
	}
	if m["limit"] != float64(200) {
		t.Errorf("检索模式 limit=9999 应 clamp 200 并回显，实得 %v", m["limit"])
	}
	if results, _ := m["results"].([]any); len(results) != 1 {
		t.Errorf("检索 '示例' 应命中 1 条: %v", m)
	}

	// limit=0 → 400 拒绝（clamp 下界由现有校验保证）。
	resp, err := http.Get(ts.URL + "/api/knowledge?q=%E7%A4%BA%E4%BE%8B&limit=0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("limit=0 应 400，实得 %d", resp.StatusCode)
	}

	// 浏览模式（q 空）limit=9999 → 500（契约 v2 上限，不回归）。
	code, m = getJSON(t, ts.URL+"/api/knowledge?limit=9999")
	if code != 200 || m["limit"] != float64(500) {
		t.Errorf("浏览模式 limit=9999 应 clamp 500，实得 code=%d limit=%v", code, m["limit"])
	}
}

// TestWritePortFileAtomic（O11）：tmp+rename 原子写——覆盖已有文件后内容
// 完整、目录无临时文件残留（读端永远不会读到半截端口；Windows 下 rename
// 覆盖由 Go 内部 MoveFileEx REPLACE_EXISTING 保证，本测试即实证）。
func TestWritePortFileAtomic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "zb.port")
	if err := os.WriteFile(path, []byte("旧内容半截"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writePortFile(path, "127.0.0.1:7900"); err != nil {
		t.Fatalf("writePortFile: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "127.0.0.1:7900" {
		t.Fatalf("端口文件覆盖后内容异常: %q err=%v", b, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".zb.port-") {
			t.Errorf("临时文件残留: %s", e.Name())
		}
	}
}

// TestThemeCSSCommentLeak 守卫 theme.css 注释泄漏（v5 实证事故：注释文本里
// 出现连续"星杠"（如类名 .dot.d-*/）会把注释提前终止，泄漏出的中文说明与
// 花括号文本被当作 CSS 代码，恰好吞掉相邻的 :root 令牌规则——表象是全站
// 自定义属性解析为空、而邻近规则正常，花括号计数平衡无法发现）。
// 检测法：按 CSS 注释/字符串状态机剥离注释与字符串字面量后，剩余代码必须
// 纯 ASCII（本文件中文只存在于注释中；content:"▸" 等字符串字面量合法除外；
// 任何非 ASCII 残留都意味着注释边界被破坏）。
func TestThemeCSSCommentLeak(t *testing.T) {
	t.Parallel()
	b, err := staticFS.ReadFile("static/theme.css")
	if err != nil {
		t.Fatalf("读取嵌入 theme.css: %v", err)
	}
	var code []byte
	var codeLines []int // 与 code 平行：每个保留字节在原文件中的行号（报错定位用）
	origLine := 1
	inComment, inStr := false, byte(0)
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == '\n' {
			origLine++
		}
		if inComment {
			if c == '*' && i+1 < len(b) && b[i+1] == '/' {
				inComment = false
				i++ // 跳过 '/'
			}
			continue
		}
		if inStr != 0 {
			if c == inStr {
				inStr = 0
			} else if c == '\\' && i+1 < len(b) {
				i++ // 跳过转义字符
			} else if c == '\n' {
				t.Fatal("theme.css 存在跨行未闭合字符串")
			}
			continue
		}
		switch {
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			inComment = true
			i++ // 跳过 '*'
		case c == '"' || c == '\'':
			inStr = c
		default:
			code = append(code, c)
			codeLines = append(codeLines, origLine)
		}
	}
	if inComment {
		t.Fatal("theme.css 存在未闭合注释（文件以注释态结束）")
	}
	if inStr != 0 {
		t.Fatal("theme.css 存在未闭合字符串（文件以字符串态结束）")
	}
	for i, c := range code {
		if c > 0x7E {
			t.Fatalf("注释/字符串剥离后代码区含非 ASCII 字节 0x%02X（原文件第 %d 行附近）：注释边界被破坏，疑似注释内出现连续星杠", c, codeLines[i])
		}
	}
}

// TestThemeKeyParity 守卫主题变体块令牌键集与 :root 全等（领域致命项 3 的
// 自动化防线）：缺键=运行时静默回落 :root 默认值=跨主题混搭事故；多键=
// :root 改名/删除后变体残留旧键。变体名期望清单从 app.js THEME_KEYS 提取
// （单一事实源，测试内不硬编码第三份名单）——CSS 侧块名写坏（如 sky 拼错）
// 解析不到对应裸块，名单对齐段直接红，堵"选择器写坏静默回落"。解析前按
// 注释/字符串状态机剥离注释（v5 星杠事故同款防御，见 TestThemeCSSCommentLeak）；
// 裸块正则行首锚定，排除 color-scheme/星空隐藏等复合选择器（非令牌覆盖块）。
func TestThemeKeyParity(t *testing.T) {
	t.Parallel()
	cssBytes, err := staticFS.ReadFile("static/theme.css")
	if err != nil {
		t.Fatalf("读取嵌入 theme.css: %v", err)
	}
	jsBytes, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("读取嵌入 app.js: %v", err)
	}

	// 剥注释（字符串字面量内的斜杠星不算注释边界；字符串内容保留）。
	var sb strings.Builder
	inComment, inStr := false, byte(0)
	for i := 0; i < len(cssBytes); i++ {
		c := cssBytes[i]
		if inComment {
			if c == '*' && i+1 < len(cssBytes) && cssBytes[i+1] == '/' {
				inComment = false
				i++
			}
			continue
		}
		if inStr != 0 {
			sb.WriteByte(c)
			if c == inStr {
				inStr = 0
			} else if c == '\\' && i+1 < len(cssBytes) {
				i++
				sb.WriteByte(cssBytes[i])
			}
			continue
		}
		switch {
		case c == '/' && i+1 < len(cssBytes) && cssBytes[i+1] == '*':
			inComment = true
			i++
		case c == '"' || c == '\'':
			inStr = c
			sb.WriteByte(c)
		default:
			sb.WriteByte(c)
		}
	}
	if inComment || inStr != 0 {
		t.Fatal("theme.css 注释或字符串未闭合（TestThemeCSSCommentLeak 会给出精确定位）")
	}
	css := sb.String()

	keyRe := regexp.MustCompile(`--[a-z0-9-]+\s*:`)
	extractKeys := func(body string) map[string]bool {
		keys := make(map[string]bool)
		for _, m := range keyRe.FindAllString(body, -1) {
			keys[strings.TrimRight(strings.TrimSpace(m), ":")] = true
		}
		return keys
	}

	// :root 键集（基准）。
	rootM := regexp.MustCompile(`(?s):root\s*\{([^{}]*)\}`).FindStringSubmatch(css)
	if rootM == nil {
		t.Fatal("theme.css 未找到 :root 块")
	}
	rootKeys := extractKeys(rootM[1])
	if len(rootKeys) == 0 {
		t.Fatal(":root 块未解析到任何自定义属性键")
	}

	// 期望变体清单从 app.js THEME_KEYS 提取。
	keysM := regexp.MustCompile(`THEME_KEYS\s*=\s*\[([^\]]*)\]`).FindStringSubmatch(string(jsBytes))
	if keysM == nil {
		t.Fatal("app.js 未找到 THEME_KEYS 数组")
	}
	want := map[string]bool{}
	for _, m := range regexp.MustCompile(`'([a-z]+)'`).FindAllStringSubmatch(keysM[1], -1) {
		want[m[1]] = true
	}
	if len(want) == 0 {
		t.Fatal("app.js THEME_KEYS 数组为空")
	}

	// 裸覆盖块（^html[data-theme="x"]{...}）键集；同名多块即红。
	variantRe := regexp.MustCompile(`(?m)^html\[data-theme="([a-z]+)"\]\s*\{([^{}]*)\}`)
	got := map[string]map[string]bool{}
	for _, m := range variantRe.FindAllStringSubmatch(css, -1) {
		name := m[1]
		if _, dup := got[name]; dup {
			t.Errorf("变体 %s 存在多个裸覆盖块", name)
			continue
		}
		got[name] = extractKeys(m[2])
	}

	// 名单对齐：CSS 缺块（选择器名写坏静默回落）与多余块均红。
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("theme.css 缺少 html[data-theme=%q] 令牌覆盖块（选择器名写坏或漏建）", name)
		}
	}
	for name := range got {
		if !want[name] {
			t.Errorf("theme.css 变体块 %q 不在 app.js THEME_KEYS 内（多余/改名未同步）", name)
		}
	}

	// 键集全等：missing/extra 双向报。
	for name, keys := range got {
		if !want[name] {
			continue // 多余块已上报，跳过键集比对避免噪声
		}
		for k := range rootKeys {
			if !keys[k] {
				t.Errorf("主题 %s 缺键 %s（运行时静默回落 :root 默认值=跨主题混搭）", name, k)
			}
		}
		for k := range keys {
			if !rootKeys[k] {
				t.Errorf("主题 %s 多余键 %s（:root 已改名/删除，变体残留）", name, k)
			}
		}
	}
}
