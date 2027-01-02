// static_trace_test.go：进度台账页（/projects，2026-12-25 REQ-019 重做）
// 静态不变量与 mock 契约断言。纯文本扫描零网络零浏览器；新页面结构 =
// 功能点 × 测试轮次主表 + 选中功能点详情（变化记录/用例矩阵）+ 项目时间线 +
// 项目切换条。防回潮：rAF 仅 animOK 两处、无原生弹窗、statCard、无内联列宽。
package httpapi

import (
	"regexp"
	"strings"
	"testing"
)

// projectsSection 截取 app.js 的 pages.projects 控制器段（定义起至下一个同级
// pages. 段或 EOF）——与 static_invariants_test.go 的段锚点同口径。
func projectsSection(appjs string) string {
	start := strings.Index(appjs, "pages.projects")
	if start < 0 {
		return ""
	}
	end := len(appjs)
	if loc := strings.Index(appjs[start+1:], "\npages."); loc >= 0 {
		end = start + 1 + loc
	}
	return appjs[start:end]
}

func TestStaticTracePage(t *testing.T) {
	html := readStatic(t, "projects.html")
	appjs := readStatic(t, "app.js")
	theme := readStatic(t, "theme.css")
	sec := projectsSection(appjs)
	if sec == "" {
		t.Fatal("app.js 缺 pages.projects（锚点漂移，先修测试锚点）")
	}

	t.Run("html_structure_hooks", func(t *testing.T) {
		// 主表 / 详情 / 时间线 / 项目切换条 / 汇总卡 / 错误条的 data 钩子
		for _, id := range []string{
			"lg-refresh", "lg-chips", "lg-gate", "lg-stats", "lg-error",
			"lg-tabs", "lg-tab-tests", "lg-tab-aside", "lg-aside", "lg-modal",
			"lg-main", "lg-roundbar", "lg-maintable", "lg-detail", "lg-detail-head",
			"lg-changes", "lg-matrix", "lg-matrix-out", "lg-commits", "lg-commitlist",
			"lg-tests", "lg-tests-filter", "lg-testlist",
			"lg-timeline", "lg-tl-filter", "lg-tl-list", "lg-tl-more", "lg-pending", "lg-cp",
			// 筛选条（2026-12-27 通俗化与筛选）
			"lg-filter", "lg-q", "lg-fchips", "lg-fcount", "lg-fclear",
		} {
			if !strings.Contains(html, `id="`+id+`"`) {
				t.Errorf("projects.html 缺 data 钩子 id=%q", id)
			}
		}
		for _, want := range []string{"进度台账", "项目台账", "功能点", "变化记录", "关联提交", "项目时间线", "关闭",
			// 通俗化文案
			"功能清单", "测试用例", "待处理", "各项目待办", "上次进度", "清除筛选", "每个功能做到哪了",
		} {
			if !strings.Contains(html, want) {
				t.Errorf("projects.html 缺中文文案 %q", want)
			}
		}
		// 旧晦涩文案不得回潮
		for _, bad := range []string{"功能点与轮次", "未决与续接", "跨项目未决", "最新续接点", "回归门", "未处理用户点"} {
			if strings.Contains(html, bad) {
				t.Errorf("projects.html 仍有晦涩文案 %q", bad)
			}
		}
		// 页签分组结构：role=tablist + 4 个 role=tab + aria-selected + hidden 显隐
		for _, want := range []string{`role="tablist"`, `role="tab"`, `aria-selected="true"`, `aria-selected="false"`, `data-lgtab="items"`, `data-lgtab="tests"`, `data-lgtab="timeline"`, `data-lgtab="aside"`} {
			if !strings.Contains(html, want) {
				t.Errorf("projects.html 缺页签结构片段 %q", want)
			}
		}
		// 非默认页签初始 hidden（同一时刻只显示一块）
		for _, id := range []string{"lg-tests", "lg-timeline", "lg-aside"} {
			if !regexp.MustCompile(`id="` + id + `"[^>]*\bhidden\b`).MatchString(html) {
				t.Errorf("projects.html 的 #%s 初始应带 hidden", id)
			}
		}
	})

	t.Run("html_no_inline_col_width", func(t *testing.T) {
		if regexp.MustCompile(`(?i)<col\b`).MatchString(html) {
			t.Error("projects.html 出现 <col>（列宽必须走 theme.css 类，禁内联列宽）")
		}
		if regexp.MustCompile(`(?i)\bwidth\s*:`).MatchString(html) {
			t.Error("projects.html 出现内联 width:（列宽必须走 theme.css 类，禁内联列宽）")
		}
	})

	t.Run("appjs_endpoints_and_dialog_redline", func(t *testing.T) {
		for _, w := range []string{
			"/trace/reqs/", "/trace/timeline", "'/trace'",
			"/api/ledger/projects", "/checkpoint", "/api/ledger/pending",
		} {
			if !strings.Contains(appjs, w) {
				t.Errorf("app.js 缺接口路径片段 %q", w)
			}
		}
		// 维护契约：全文 requestAnimationFrame 仍只 animOK 两处（不得新增）
		if n := strings.Count(appjs, "requestAnimationFrame"); n != 2 {
			t.Errorf("app.js requestAnimationFrame 出现 %d 次，want 2（新增 rAF 依赖违反 IAB 节流不变量）", n)
		}
		// 新代码无原生确认/提示对话框（IAB 宿主挂起红线）
		for _, src := range []struct{ name, body string }{{"projects.html", html}, {"pages.projects", sec}} {
			for _, bad := range []string{"confirm(", "alert(", "prompt("} {
				if strings.Contains(src.body, bad) {
					t.Errorf("%s 含 %q（IAB 对话框挂起红线）", src.name, bad)
				}
			}
		}
		// 汇总卡走 statCard（正控：段锚点未漂移）
		if !strings.Contains(sec, "statCard") {
			t.Error("pages.projects 段未使用 statCard 模板")
		}
		// 时间线翻页游标：按响应 next_before_ts / next_before_seq 翻页，旧后端退回 before_seq
		for _, w := range []string{
			"before_ts=", "next_before_ts", "next_before_seq", "tlCursorTs", "tlCursorSeq",
		} {
			if !strings.Contains(sec, w) {
				t.Errorf("pages.projects 段时间线游标接线缺 %q", w)
			}
		}
		// 主表/详情/时间线/深链接线锚点
		for _, w := range []string{
			"lg-mainrow", "lg-tl-item", "lg-ell", "replaceState", "location.hash",
			"data-mt", "data-tl-req", "data-act", "lg-roundcell", "lg-mcell", "lgtesttable",
			"关联提交", "当时状态", "还没有台账数据", "还没有测试轮次", "只看全量轮次", "复制编号",
			// 页签分组/弹窗/列宽自适应接线
			"zb-lg-tab", "data-lgtab", "aria-selected", "lg-modal", "data-lgclose",
			"roundWindowForWidth", "tab=", "lg-tab-tests", "lg-tab-aside",
			// 筛选条接线：过滤函数 / 三组胶囊钩子 / 结果条数 / 清除 / 网址记忆四键
			"filteredItems", "renderFilter", "applyFilter", "clearFilters",
			"data-lgst", "data-lgtt", "data-lgty", "data-lgclear", "筛出 ",
			"'q='", "'st='", "'tt='", "'ty='", "提交前检查", "待处理留言", "上次进度",
			// 切页签后按当前搜索/筛选重渲染测试用例列表（2027-01-01 修复）
			"if (name === 'tests' && trace && currentId) renderTestList();",
		} {
			if !strings.Contains(sec, w) {
				t.Errorf("pages.projects 段缺页面结构接线 %q", w)
			}
		}
		// 通俗化后 JS 段不得再出现晦涩说法（页面文案统一走日常话）
		for _, bad := range []string{"回归门", "未处理用户点", "最新续接点", "跨项目未决"} {
			if strings.Contains(sec, bad) {
				t.Errorf("pages.projects 段仍有晦涩文案 %q", bad)
			}
		}
	})

	t.Run("round_trigger_mark_and_commit_tip", func(t *testing.T) {
		// 轮次表头触发来源单字标记：7 种 trigger 值 + commit 门，键=接口 trigger；
		// 表头渲染走 TRIG_MARK，未知值不显示（|| '' 回退）。
		for _, w := range []string{
			"TRIG_MARK", "cli: '手'", "verify: '验'", "test: '测'", "deploy: '部'",
			"regress: '回'", "legacy: '史'", "synced: '同'", "commit: '提'",
			"lg-rhtrig", "TRIG_MARK[r.trigger] || ''",
		} {
			if !strings.Contains(sec, w) {
				t.Errorf("pages.projects 段缺轮次触发标记接线 %q", w)
			}
		}
		if !strings.Contains(theme, ".lg-rhtrig") {
			t.Error("theme.css 缺轮次表头触发标记样式 .lg-rhtrig")
		}
		// 同一页两个「提交」数口径不同：汇总卡与时间线筛选条都要有悬停说明。
		for _, w := range []string{
			"标题里带功能点/缺陷记号的去重提交数（按 git 历史补全，含合并提交）",
			"台账里记录的提交事件条数（含合并提交与按 git 历史补记的）",
			"TL_KIND_TIP",
		} {
			if !strings.Contains(sec, w) {
				t.Errorf("pages.projects 段缺提交数口径悬停说明 %q", w)
			}
		}
		// statCard 的 tip 在 data-count 数值分支同样生效（lbl title）：
		// html 分支 + 数值分支各一处，共 2 处。
		if n := strings.Count(appjs, `(s.tip ? ' title="' + ZB.esc(s.tip) + '"' : '')`); n != 2 {
			t.Errorf("statCard 的 s.tip 接线出现 %d 处，want 2（html 分支 + data-count 数值分支）", n)
		}
	})

	t.Run("theme_ledger_rules", func(t *testing.T) {
		for _, w := range []string{
			`table-layout: fixed`,
			`body[data-page="projects"]`,
			"96rem",
			".lg-tscroll",
			"overflow-x: auto",
			".lgmaintable",
			".lgdetail",
			".lg-tl-item",
			".lg-dot.ok",
			".lg-dot.part",
			".lg-dot.bad",
			".lg-dot.none",
			"height: 3rem",
			// 页签分组 / 详情弹窗 / 列宽自适应（REQ-019 分组改造）
			".lgtabs",
			".lg-modal",
			"min(1400px, 94vw)",
			"88vh",
			"clamp(18rem, 32vw, 36rem)",
			"clamp(12rem, 16vw, 17rem)",
		} {
			if !strings.Contains(theme, w) {
				t.Errorf("theme.css 台账段缺规则片段 %q", w)
			}
		}
		// 内容区放宽：body[data-page="projects"] 下容器最大宽度 96rem
		if !regexp.MustCompile(`body\[data-page="projects"\]\s+\.container\s*\{[^}]*max-width:\s*96rem`).MatchString(theme) {
			t.Error(`theme.css 缺 body[data-page="projects"] .container 放宽到 96rem 规则`)
		}
	})
}

func TestStaticTraceMock(t *testing.T) {
	mock := readStatic(t, "mock.js")
	for _, w := range []string{
		// 三个新接口路由（正则源形态）
		"/trace$/", "/trace\\/reqs\\/", "/trace\\/timeline$/",
		"TRACE_MOCK.trace", "TRACE_MOCK.reqDetail", "TRACE_MOCK.timeline",
		// 契约字段
		"status_label", "trigger_label", "item_ids", "before_seq", "more: more",
		// 时间线按时间倒序 + 翻页游标字段（before_ts 优先，before_seq 兼容）
		"next_before_ts", "next_before_seq", "before_ts",
		"deliverable", "source", "expect", "last_round",
		// 样例数据：6 个功能点、9 轮含 2 轮 legacy、空项目（切换条不列）
		"REQ-011", "REQ-016", "legacy: true", "trigger: 'legacy'", "scope: 'only'",
		"reqs_total: 0",
		// 轮次触发来源样例覆盖：regress/synced 补齐（表头单字标记联调）
		"trigger: 'regress'", "trigger: 'synced'", "synced: '同步补录'",
	} {
		if !strings.Contains(mock, w) {
			t.Errorf("mock.js 缺新台账契约片段 %q", w)
		}
	}
	// legacy 轮次样例至少 2 轮（RUN_DEFS 中 legacy: true 出现 ≥2 次）
	if n := strings.Count(mock, "legacy: true"); n < 2 {
		t.Errorf("mock.js legacy 轮次样例 %d 处，want >=2", n)
	}
}
