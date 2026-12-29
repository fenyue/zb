// static_invariants_test.go：前端静态文件不变量测试（架构提案 #9 轻量版，
// 2026-11-16）。纯文本断言零网络零浏览器，防四类已修事故回潮：IAB 节流态
// rAF 不触发、图表容器出 #content、speedchart 定高走 theme.css 禁内联、
// projects 页 stat 卡模板化。测试 cwd=包目录，static/ 就在包内直读。
package httpapi

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// readStatic 读包内 static/ 静态文件（缺失即 Fatal——资产被挪走比断言
// 失败更严重）。
func readStatic(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("static/" + name)
	if err != nil {
		t.Fatalf("读 static/%s: %v", name, err)
	}
	return string(data)
}

func TestStaticInvariants(t *testing.T) {
	t.Run("appjs_rAF_only_animOK_probe", func(t *testing.T) {
		appjs := readStatic(t, "app.js")
		// 维护契约：app.js 中 requestAnimationFrame 全文只允许 animOK
		// 探测的两处（能力探测+回调调度，472/479 行附近）。新增任何 rAF
		// 依赖=违反「IAB webview 节流态 requestAnimationFrame 不触发」
		// 不变量（2026-09-11 用量页全空事故根因）：图表终值必须同步直落，
		// 动画只许锦上添花不许承载正确性。
		if n := strings.Count(appjs, "requestAnimationFrame"); n != 2 {
			t.Errorf("app.js requestAnimationFrame 出现 %d 次，want 2（新增 rAF 依赖违反 IAB 节流不变量，见 animOK 注释）", n)
		}
	})

	t.Run("usage_charts_outside_content", func(t *testing.T) {
		usage := readStatic(t, "usage.html")
		// 不变量：echarts 图表容器必须位于 #content 元素之外——pages.usage
		// 的 render() 整体重建 #content innerHTML，容器在其内则 echarts 实例
		// 随每次刷新丢失（2026-09-11 用量页全空事故同族根因）。
		// 判定用 #content 元素的 div 配平区间，而非「容器位置早于 id=content
		// 首现」：现行布局图表卡是 #content 的后置兄弟节点（在其后但在其外），
		// 按首现位置之前判会误杀合法布局。
		idx := strings.Index(usage, `id="content"`)
		if idx < 0 {
			t.Fatal(`usage.html 缺 id="content"（锚点漂移，先修测试锚点）`)
		}
		tagStart := strings.LastIndex(usage[:idx], "<div")
		if tagStart < 0 {
			t.Fatal("#content 开标签定位失败")
		}
		depth, contentEnd := 0, -1
		tok := regexp.MustCompile(`<div\b|</div>`)
		for _, loc := range tok.FindAllStringIndex(usage[tagStart:], -1) {
			if strings.HasPrefix(usage[tagStart+loc[0]:], "</div>") {
				depth--
			} else {
				depth++
			}
			if depth == 0 { // #content 自身闭合：配平区间到此为止
				contentEnd = tagStart + loc[1]
				break
			}
		}
		if contentEnd < 0 {
			t.Fatal("#content div 配平失败（HTML 结构破损或正则失配）")
		}
		// 容器抓取正则（契约：图表容器 id 命名恒为全小写字母+chart 词根，
		// 连字符/驼峰命名不视作容器）。正反例已程序化自验（2026-11-16）。
		chartRe := regexp.MustCompile(`id="[a-z]*(chart|chartbody)[a-z]*"`)
		locs := chartRe.FindAllStringIndex(usage, -1)
		if len(locs) == 0 {
			t.Fatal("图表容器正则零命中（id 命名约定漂移，先修测试锚点）")
		}
		found := map[string]bool{}
		for _, loc := range locs {
			id := usage[loc[0]:loc[1]]
			found[id] = true
			if loc[0] >= tagStart && loc[0] < contentEnd {
				t.Errorf("图表容器 %s 落在 #content 区间内（render() 重建会销毁 echarts 实例）", id)
			}
		}
		// 正控：三个真实 echarts 容器必须被正则抓到（防正则退化成空转）。
		for _, want := range []string{`id="chartbody"`, `id="dirschart"`, `id="speedchart"`} {
			if !found[want] {
				t.Errorf("usage.html 缺 echarts 容器 %s（布局或正则漂移）", want)
			}
		}
	})

	t.Run("theme_speedchart_rules", func(t *testing.T) {
		theme := readStatic(t, "theme.css")
		// 定高契约：speedchart 容器显式高 300px 走 theme.css（echarts init
		// 需确定尺寸，与 dirs/perf 卡同一 chart-box 约定）；规则缺失=高度
		// 塌陷为 0，图空白。正反例已程序化自验（width/200px 均不误配）。
		if !regexp.MustCompile(`#speedchart\s*\{[^}]*height:\s*300px`).MatchString(theme) {
			t.Error("theme.css 缺 #speedchart 定高 300px 规则（速度图容器高度契约）")
		}
		// 速度图独立图表卡契约：.speed-card 规则必须存在（卡壳样式落主题层）。
		if !strings.Contains(theme, ".speed-card") {
			t.Error("theme.css 缺 .speed-card 规则（速度图独立图表卡契约）")
		}
	})

	t.Run("usage_speedchart_no_inline_style", func(t *testing.T) {
		usage := readStatic(t, "usage.html")
		// 定高必须走 theme.css 禁内联：抓 speedchart 元素的开标签断言无
		// style=。注意只看开标签——行内嵌的骨架占位 div 自带内联 style 属
		// 合法形态，按「整行不含 style=」判会误杀。
		tag := regexp.MustCompile(`<div[^>]*\bid="speedchart"[^>]*>`).FindString(usage)
		if tag == "" {
			t.Fatal(`usage.html 缺 <div id="speedchart"> 容器（布局漂移）`)
		}
		if strings.Contains(tag, "style=") {
			t.Errorf("speedchart 容器开标签含内联 style（定高必须走 theme.css）：%s", tag)
		}
	})

	t.Run("projects_uses_statcard_template", func(t *testing.T) {
		appjs := readStatic(t, "app.js")
		// projects 控制器段（pages.projects 定义起至下一个同级 pages. 段或
		// EOF）：禁手拼 `'<div class="card stat">'` stat 卡——数值项必须走
		// statCard 共享模板（带 data-count 走 countUp 同步直写契约，v19 起）。
		start := strings.Index(appjs, "pages.projects")
		if start < 0 {
			t.Fatal("app.js 缺 pages.projects（锚点漂移，先修测试锚点）")
		}
		end := len(appjs)
		if loc := strings.Index(appjs[start+1:], "\npages."); loc >= 0 {
			end = start + 1 + loc
		}
		section := appjs[start:end]
		const handmade = `'<div class="card stat">'`
		if strings.Contains(section, handmade) {
			t.Error("projects 段出现手拼 stat 卡（必须走 statCard 模板）")
		}
		if !strings.Contains(section, "statCard") {
			t.Error("projects 段未使用 statCard 模板（正控失败，段锚点可能漂移）")
		}
	})

	t.Run("settings_page_invariants", func(t *testing.T) {
		html := readStatic(t, "settings.html")
		js := readStatic(t, "settings.js")
		// 七分区锚点（计划验收 3）：id 断言防子串被 HTML 注释满足（v8 教训）。
		for _, id := range []string{"schedule", "agent", "search", "statusbar", "guard", "ui", "subagent"} {
			if !strings.Contains(html, `id="`+id+`"`) {
				t.Errorf("settings.html 缺分区锚点 id=%q", id)
			}
		}
		// 2026-11-29 左侧分区导航：7 键（data-sec 与分区 id 同名）+ 两栏容器；
		// 默认只显「定时任务」，其余 section 带 hidden（防首屏全量铺开）。
		for _, id := range []string{"set-nav", "set-panes"} {
			if !strings.Contains(html, `id="`+id+`"`) {
				t.Errorf("settings.html 缺分区导航容器 id=%q", id)
			}
		}
		for _, sec := range []string{"schedule", "agent", "search", "statusbar", "guard", "ui", "subagent"} {
			if !strings.Contains(html, `data-sec="`+sec+`"`) {
				t.Errorf("settings.html 左导航缺分区按钮 data-sec=%q", sec)
			}
		}
		if strings.Contains(html, `id="schedule" hidden`) {
			t.Error("settings.html 默认分区 schedule 不得带 hidden（默认显示定时任务）")
		}
		for _, sec := range []string{"agent", "search", "statusbar", "guard", "ui", "subagent"} {
			if !strings.Contains(html, `id="`+sec+`" hidden`) {
				t.Errorf("settings.html 非默认分区 %q 应带 hidden（默认只显定时任务）", sec)
			}
		}
		// 2026-11-29 主题卡退役：topbar #theme-btn 是唯一主题入口（设置页不再
		// 渲染 theme-grid/theme-card，防双入口回潮）。
		for _, src := range []struct{ name, body string }{{"settings.html", html}, {"settings.js", js}} {
			for _, bad := range []string{"theme-card", "theme-grid"} {
				if strings.Contains(src.body, bad) {
					t.Errorf("%s 残留主题卡标记 %q（主题改由 topbar #theme-btn 提供）", src.name, bad)
				}
			}
		}
		// #ui 只剩每页条数控件（renderUI 运行时渲染，锚点看 settings.js）。
		if !strings.Contains(js, `id="set-pagesize"`) {
			t.Error("settings.js 的 #ui 区缺每页条数控件 #set-pagesize（控件被误删）")
		}
		// hash 定位接线守卫：/settings#guard、/settings#statusbar 等既有跳转依赖。
		for _, w := range []string{"replaceState", "hashchange", "showSettingsSection"} {
			if !strings.Contains(js, w) {
				t.Errorf("settings.js 缺分区导航接线 %q（hash 定位/切换失效）", w)
			}
		}
		// 页面资产引用：theme.css 主题层 + 本页逻辑 + data-page 分派标记；
		// token 占位符须唯一出现（servePageWithToken 单次 Replace 契约）。
		for _, want := range []string{"/static/theme.css", "/static/settings.js", `data-page="settings"`} {
			if !strings.Contains(html, want) {
				t.Errorf("settings.html 缺 %q", want)
			}
		}
		if n := strings.Count(html, "__ZB_TOKEN__"); n != 1 {
			t.Errorf("settings.html token 占位符出现 %d 次，want 1（单次 Replace 契约）", n)
		}
		// IAB 红线（2026-09-11 用量页全空事故同族）：新页 asset 禁 rAF 依赖
		// 与原生确认/提示对话框（宿主挂起）。
		for _, src := range []struct{ name, body string }{{"settings.html", html}, {"settings.js", js}} {
			for _, bad := range []string{"requestAnimationFrame", "confirm(", "alert(", "prompt("} {
				if strings.Contains(src.body, bad) {
					t.Errorf("%s 含 %q（IAB 节流/对话框挂起红线）", src.name, bad)
				}
			}
		}
		// 2026-11-29 M4：状态条/围栏两区真实控件（占位链接卡退役）——样式五键
		// id、上下文与规则/白名单容器 id 在 settings.html；端点接线在 settings.js。
		for _, id := range []string{
			"sb-autocolor", "sb-color", "sb-fontsel", "sb-fs", "sb-gap", "sb-ls", "sb-sideopen",
			"sb-ctx-list", "guard-rules-content", "guard-allow",
		} {
			if !strings.Contains(html, `id="`+id+`"`) {
				t.Errorf("settings.html 缺迁入控件 id=%q（设置区未真正迁入）", id)
			}
		}
		// 2026-12-01：打开方式缺省改 external（系统浏览器独立进程，内嵌各档
		// 实测卡）——静态 option 默认选中 + settings.js DEFAULTS 同值（后端缺省另测）。
		if !strings.Contains(html, `value="external" selected`) {
			t.Error(`settings.html 的 sb-sideopen 缺省应选中 external（value="external" selected）`)
		}
		if !strings.Contains(js, "side_open: 'external'") {
			t.Error("settings.js 的 side_open 缺省应为 external（与后端 defaultStatusbarConfig 同值）")
		}
		for _, stale := range []string{"打开 /statusbar", "打开 /review#guard", "下一批迁入"} {
			if strings.Contains(html, stale) {
				t.Errorf("settings.html 残留占位链接文案 %q（两区应已迁入真实控件）", stale)
			}
		}
		for _, w := range []string{"/api/statusbar/config", "/api/statusbar/ctxwindow", "/api/guard/rules"} {
			if !strings.Contains(js, w) {
				t.Errorf("settings.js 缺迁入端点接线 %q", w)
			}
		}
		// 齿轮入口改为跳转 /settings（原浮窗函数已删；锚点漂移必红）。
		appjs := readStatic(t, "app.js")
		gearOK := false
		for _, line := range strings.Split(appjs, "\n") {
			if strings.Contains(line, "#btn-settings") && strings.Contains(line, "/settings") {
				gearOK = true
				break
			}
		}
		if !gearOK {
			t.Error("app.js 的 #btn-settings 入口未指向 /settings（齿轮应跳转设置页）")
		}
		// 迁移收敛正控：原浮窗入口不得回潮（只判定义/调用形态，注释里的
		// 迁移说明不算）；settings.js 暴露分派钩子。
		if strings.Contains(appjs, "ZB.openSettings =") || strings.Contains(appjs, "ZB.openSettings(") {
			t.Error("app.js 仍定义/调用 ZB.openSettings（原「定时任务设置」浮窗已迁 settings.js）")
		}
		if !strings.Contains(js, "window.initSettingsPage") {
			t.Error("settings.js 缺 window.initSettingsPage 暴露（app.js data-page 分派钩子）")
		}
	})

	// 2026-11-29：全幅 composer 压制必须是运行时精确同步（syncFsComposer：全幅
	// 切换按钮按下 **且** 浮窗全幅真实存在才压，否则无条件清除）。禁回潮为静态
	// body:has() 全局规则——宿主切回已打开会话时残留 aria-pressed 而全幅容器已
	// 不可见，静态规则会把 composer 永久 display:none（用户真机 bug 根因）。
	t.Run("statusbar_fs_composer_runtime_sync", func(t *testing.T) {
		sb := readStatic(t, "statusbar.js")
		if !strings.Contains(sb, "function syncFsComposer") {
			t.Error("statusbar.js 缺 syncFsComposer（全幅 composer 运行时同步入口）")
		}
		if !strings.Contains(sb, "fsFloatingVisible") || !strings.Contains(sb, "data-side-pane-full-view-host") {
			t.Error("statusbar.js 缺浮窗全幅真实可见判据（fsFloatingVisible / data-side-pane-full-view-host）")
		}
		// 反回潮：一旦出现 body:has( 就说明静态压制规则回来了（该判据对缓存节点
		// 恒真，正是本 bug 的成因）。
		if strings.Contains(sb, "body:has(") {
			t.Error("statusbar.js 出现 body:has(（全幅 composer 静态压制回潮，须走 syncFsComposer）")
		}
		// 正控：composer 选择器仍在（判据被删/改名时此断言必红）。
		if !strings.Contains(sb, ".chat-composer-region") {
			t.Error("statusbar.js 缺 .chat-composer-region 锚点（锚点漂移先修测试）")
		}
		// dispose 必须清 500ms 同步回路，否则热更新后旧实例继续改 composer 样式。
		if !strings.Contains(sb, "clearTimeout(fsComposerTimer)") || !strings.Contains(sb, "fsClearComposer()") {
			t.Error("statusbar.js dispose 未清理 composer 同步定时器/内联样式")
		}
	})

	// 2026-12-02：500ms 同步回路按开窗方式门控——side_open 非 fullscreen（缺省
	// external）时不起回路（三件事全是全幅态逻辑，其余档纯空转）。唯一启动入口
	// =fsSyncEnsure（start 与 configTick 应用配置后各调一次）；停回路必须连带
	// 清内联压制。fsSyncTick( 的直接调用点只允许两处：定义自身与 fsSyncEnsure。
	t.Run("statusbar_fs_sync_gated_by_mode", func(t *testing.T) {
		sb := readStatic(t, "statusbar.js")
		i := strings.Index(sb, "function fsSyncEnsure")
		if i < 0 {
			t.Fatal("statusbar.js 缺 fsSyncEnsure（500ms 回路的开窗方式门控入口）")
		}
		end := strings.Index(sb[i:], "\n  }")
		if end < 0 {
			t.Fatal("statusbar.js fsSyncEnsure 函数体截取失败")
		}
		body := sb[i : i+end]
		if !strings.Contains(body, "sideOpenMode() === 'fullscreen'") {
			t.Error("statusbar.js fsSyncEnsure 缺 fullscreen 判据")
		}
		if !strings.Contains(body, "clearTimeout(fsComposerTimer)") || !strings.Contains(body, "fsClearComposer()") {
			t.Error("statusbar.js fsSyncEnsure 停回路未连带清定时器/内联压制（composer 可能永久隐藏）")
		}
		if n := strings.Count(sb, "fsSyncTick("); n != 2 {
			t.Errorf("fsSyncTick( 直接调用点应恰为 2 处（定义+fsSyncEnsure），got %d——无条件启动回潮", n)
		}
		s := strings.Index(sb, "function start() {")
		if s < 0 {
			t.Fatal("statusbar.js 缺 start()")
		}
		startLine := sb[s : s+strings.Index(sb[s:], "}")]
		if !strings.Contains(startLine, "fsSyncEnsure()") {
			t.Errorf("statusbar.js start() 应经 fsSyncEnsure 启动（不得直调 fsSyncTick）：%q", startLine)
		}
		if !strings.Contains(sb, "cfg = j.config; applyConfig(); fsSyncEnsure();") {
			t.Error("statusbar.js configTick 应用配置后应调 fsSyncEnsure（配置切到/切出 fullscreen 时回路随之启停）")
		}
	})

	t.Run("migrated_pages_link_to_settings", func(t *testing.T) {
		sb := readStatic(t, "statusbar.html")
		// 2026-11-29 M4：状态条设置卡迁 /settings#statusbar，旧页只留安装态+预览。
		if !strings.Contains(sb, "/settings#statusbar") {
			t.Error("statusbar.html 缺 /settings#statusbar 跳转链接（状态条设置已迁）")
		}
		for _, bad := range []string{`id="sb-save"`, `id="sb-autocolor"`, `id="sb-ctx-list"`, `id="sb-sideopen"`} {
			if strings.Contains(sb, bad) {
				t.Errorf("statusbar.html 残留已迁设置控件 %q（双渲染源回归）", bad)
			}
		}
		rv := readStatic(t, "review.html")
		// 围栏规则/白名单两子区迁 /settings#guard；拦截统计卡留在本页。
		if !strings.Contains(rv, "/settings#guard") {
			t.Error("review.html 缺 /settings#guard 跳转链接（围栏规则/白名单已迁）")
		}
		for _, bad := range []string{`id="guard-rules-content"`, `id="guard-allow"`} {
			if strings.Contains(rv, bad) {
				t.Errorf("review.html 残留已迁围栏子区 %q（双渲染源回归）", bad)
			}
		}
		if !strings.Contains(rv, `id="guard-content"`) {
			t.Error("review.html 缺 id=\"guard-content\"（拦截统计渲染目标被误删）")
		}
	})

	// 2026-12-29：会话表列宽/溢出静态契约（A3）——日期/用量列加宽容纳副显
	// 小字、td overflow hidden 兜底、min-width ≥ 固定列宽之和（窄屏横滚）、
	// 块级小字 .ell 单行省略号且 app.js 补完整文本 title。
	t.Run("sessions_table_layout_contract", func(t *testing.T) {
		theme := readStatic(t, "theme.css")
		m := regexp.MustCompile(`\.sesstable\s*\{([^}]*)\}`).FindStringSubmatch(theme)
		if m == nil {
			t.Fatal("theme.css 缺 .sesstable 规则（锚点漂移）")
		}
		block := m[1]
		if !strings.Contains(block, "table-layout: fixed") {
			t.Error(".sesstable 必须保持 table-layout: fixed（禁 auto：长内容撑破表格）")
		}
		mw := regexp.MustCompile(`min-width:\s*([0-9.]+)rem`).FindStringSubmatch(block)
		if mw == nil {
			t.Fatal(".sesstable 缺 min-width rem 规则")
		}
		minW, err := strconv.ParseFloat(mw[1], 64)
		if err != nil {
			t.Fatalf("解析 .sesstable min-width: %v", err)
		}
		widthRe := regexp.MustCompile(`\.sesstable\s+th:nth-child\((\d+)\)\s*\{\s*width:\s*([0-9.]+)rem;?\s*\}`)
		widths := map[string]float64{}
		sum := 0.0
		for _, wm := range widthRe.FindAllStringSubmatch(theme, -1) {
			w, err := strconv.ParseFloat(wm[2], 64)
			if err != nil {
				t.Fatalf("解析列宽 %v: %v", wm, err)
			}
			widths[wm[1]] = w
			sum += w
		}
		if len(widths) != 6 {
			t.Errorf("应解析到 6 条固定列宽（1/2/4/5/6/7 列），got %d: %v", len(widths), widths)
		}
		for idx, want := range map[string]float64{"1": 9.5, "2": 9.375, "4": 12.5, "5": 5.5, "6": 7.375, "7": 5.5} {
			if widths[idx] != want {
				t.Errorf("th:nth-child(%s) width=%v want %v（固定列宽契约）", idx, widths[idx], want)
			}
		}
		if minW-sum < 10 {
			t.Errorf(".sesstable min-width=%vrem 相对固定列宽和 %vrem 余量 %vrem < 10rem（会话列下限不足，窄屏会压扁重叠）",
				minW, sum, minW-sum)
		}
		if !regexp.MustCompile(`\.sesstable\s+td\s*\{[^}]*overflow:\s*hidden`).MatchString(theme) {
			t.Error("theme.css 缺 .sesstable td { overflow: hidden }（单元格溢出兜底）")
		}
		ell := regexp.MustCompile(`\.sesstable\s+\.ell\s*\{([^}]*)\}`).FindStringSubmatch(theme)
		if ell == nil {
			t.Fatal("theme.css 缺 .sesstable .ell 规则（块级小字省略号）")
		}
		for _, want := range []string{"white-space: nowrap", "overflow: hidden", "text-overflow: ellipsis"} {
			if !strings.Contains(ell[1], want) {
				t.Errorf(".sesstable .ell 缺 %q", want)
			}
		}
		if !regexp.MustCompile(`\.tablewrap\s*\{[^}]*overflow-x:\s*auto`).MatchString(theme) {
			t.Error("theme.css 缺 .tablewrap overflow-x: auto（窄屏横滚兜底）")
		}
		appjs := readStatic(t, "app.js")
		if n := strings.Count(appjs, `class="sid ell"`); n < 2 {
			t.Errorf("app.js 日期/用量副显缺 sid ell 类（got %d 处）", n)
		}
		for _, want := range []string{`title="' + ZB.esc(full) + '"`, `title="' + ZB.esc(usageSub) + '"`} {
			if !strings.Contains(appjs, want) {
				t.Errorf("app.js 副显小字缺完整文本 title（%s）", want)
			}
		}
		if !strings.Contains(appjs, `<div class="ell" title="' + ZB.esc(lastDate) + '">`) {
			t.Error("app.js 日期主显缺 ell/title 包裹（overflow:hidden 硬裁）")
		}
	})

	// 2026-12-29：错误统计图自适应契约（A4）——高度随类目数与字号档位更新、
	// ResizeObserver 守卫 + 断开清理、grid.right 随字号缩放、容器仍在 #content 外。
	t.Run("errchart_adaptive_contract", func(t *testing.T) {
		appjs := readStatic(t, "app.js")
		if !strings.Contains(appjs, "function errChartHeight()") {
			t.Error("app.js 缺 errChartHeight()（图表高度按类目/字号自适应）")
		}
		if !regexp.MustCompile(`errCats\.length\s*\*\s*44\s*\*\s*Math\.max\(1,\s*ZB\.zoomFactor\(\)\)`).MatchString(appjs) {
			t.Error("errChartHeight 未按 errCats.length × 44 × zoomFactor 计算")
		}
		if !strings.Contains(appjs, "const h = errChartHeight()") {
			t.Error("renderErrChart 未调用 errChartHeight() 计算容器高度")
		}
		for _, want := range []string{`box.style.height !== h + 'px'`, `box.style.height = h + 'px'`} {
			if !strings.Contains(appjs, want) {
				t.Errorf("renderErrChart 未按 errChartHeight 更新 .errchart-ech 高度（缺 %s）", want)
			}
		}
		if !strings.Contains(appjs, "typeof ResizeObserver === 'function'") {
			t.Error("app.js 缺 typeof ResizeObserver === 'function' 能力守卫")
		}
		if !strings.Contains(appjs, "new ResizeObserver(() => { if (errChart) errChart.resize(); })") {
			t.Error("app.js 缺 ResizeObserver 回调 resize（容器尺寸变化不跟随）")
		}
		if !strings.Contains(appjs, "errChartObs.disconnect()") {
			t.Error("app.js 缺 errChartFail 的 ResizeObserver disconnect 清理")
		}
		if !regexp.MustCompile(`right:\s*Math\.max\(96,\s*Math\.ceil\(ZB\.fsz\(12\)\s*\*\s*8\)\)`).MatchString(appjs) {
			t.Error("errChartOption grid.right 未随 ZB.fsz 缩放（lg 档柱右标签会裁切）")
		}
		// #errchart 容器须在 #content div 配平区间之外（允许在前或在后，不按
		// 首现先后判）：#content 由 pages.sessions render 重建 innerHTML。
		html := readStatic(t, "sessions.html")
		idx := strings.Index(html, `id="content"`)
		if idx < 0 {
			t.Fatal(`sessions.html 缺 id="content"（锚点漂移，先修测试锚点）`)
		}
		tagStart := strings.LastIndex(html[:idx], "<div")
		if tagStart < 0 {
			t.Fatal("#content 开标签定位失败")
		}
		depth, contentEnd := 0, -1
		tok := regexp.MustCompile(`<div\b|</div>`)
		for _, loc := range tok.FindAllStringIndex(html[tagStart:], -1) {
			if strings.HasPrefix(html[tagStart+loc[0]:], "</div>") {
				depth--
			} else {
				depth++
			}
			if depth == 0 { // #content 自身闭合：配平区间到此为止
				contentEnd = tagStart + loc[1]
				break
			}
		}
		if contentEnd < 0 {
			t.Fatal("#content div 配平失败（HTML 结构破损或正则失配）")
		}
		ei := strings.Index(html, `id="errchart"`)
		if ei < 0 {
			t.Fatal(`sessions.html 缺 id="errchart" 容器`)
		}
		if ei >= tagStart && ei < contentEnd {
			t.Error("sessions.html 的 #errchart 落在 #content 区间内（render 重建会销毁 echarts 实例）")
		}
	})
}
