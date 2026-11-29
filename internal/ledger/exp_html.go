package ledger

// 实验循环静态 dashboard（zb exp export，2026-11-28）：自包含 HTML——内联
// CSS + 手绘 SVG 折线，零外部依赖、零 JS（打开即看；IAB 节流态也不受影响）。

import (
	"fmt"
	"html"
	"strings"
)

// expChart 图表面板尺寸（px，viewBox 单位）。
const (
	expChartW    = 860
	expChartH    = 260
	expChartPadL = 56
	expChartPadR = 24
	expChartPadT = 20
	expChartPadB = 36
)

// RenderExpHTML 渲染单会话 dashboard：指标折线（main metric）+ 全量 run 表 +
// 已试方向。sess 为空或 runs 为空都能出页面（空态文案）。
func RenderExpHTML(sess *ExpSession, runs []ExpRun) string {
	var b strings.Builder
	name, metric, unit, direction := "（无会话）", "", "", ""
	if sess != nil {
		name, metric, unit, direction = sess.Name, sess.Metric, sess.Unit, sess.Direction
	}
	esc := html.EscapeString
	fmt.Fprintf(&b, `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>实验 %s · %s</title>
<style>
:root { color-scheme: dark; }
body { margin: 0; padding: 24px 32px; background: #0b1020; color: #d7e2ff;
  font: 14px/1.6 "Segoe UI", system-ui, sans-serif; }
h1 { font-size: 22px; margin: 0 0 4px; color: #9ecbff; }
h2 { font-size: 16px; margin: 28px 0 10px; color: #8fb8e8; }
.meta { color: #8aa0c8; }
.kpi { display: flex; gap: 28px; margin: 16px 0 8px; flex-wrap: wrap; }
.kpi div { background: #121a33; border: 1px solid #23325a; border-radius: 8px;
  padding: 10px 16px; min-width: 130px; }
.kpi b { display: block; font-size: 20px; color: #e8f1ff; }
.kpi span { color: #7f95bd; font-size: 12px; }
svg { background: #0e1529; border: 1px solid #23325a; border-radius: 8px; }
table { border-collapse: collapse; width: 100%%; margin-top: 8px; }
th, td { text-align: left; padding: 6px 10px; border-bottom: 1px solid #1d2947; }
th { color: #8fb8e8; font-weight: 600; font-size: 13px; }
td.num { text-align: right; font-variant-numeric: tabular-nums; }
.empty { color: #6d7fa3; }
</style>
</head>
<body>
<h1>实验 %s</h1>
<div class="meta">指标 <b>%s</b>%s · 方向 %s · 仓库 %s</div>
`, esc(name), esc(metric), esc(name), esc(metric), esc(expUnitSuffix(unit)), esc(direction),
		esc(expRepoText(sess)))

	// —— KPI 卡片 ——
	fmt.Fprintf(&b, `<div class="kpi">
<div><span>baseline</span><b>%s</b></div>
<div><span>best</span><b>%s</b></div>
<div><span>run 次数</span><b>%d</b></div>
</div>
`, esc(ExpFormatValue(expSessionPtr(sess, func(s *ExpSession) *float64 { return s.Baseline }))),
		esc(ExpFormatValue(expSessionPtr(sess, func(s *ExpSession) *float64 { return s.Best }))),
		len(runs))

	b.WriteString("<h2>指标趋势</h2>\n")
	b.WriteString(expSVG(sess, runs))

	// —— run 表 ——
	b.WriteString(`<h2>全部 run</h2>
<table>
<thead><tr><th>#</th><th>状态</th><th>主指标</th><th>耗时</th><th>描述</th><th>提交</th></tr></thead>
<tbody>
`)
	if len(runs) == 0 {
		b.WriteString("<tr><td colspan=\"6\" class=\"empty\">（暂无 run）</td></tr>\n")
	}
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		commit := "-"
		if r.CommitSHA != "" {
			commit = r.CommitSHA
			if len(commit) > 8 {
				commit = commit[:8]
			}
		}
		fmt.Fprintf(&b, "<tr><td>%d</td><td>%s</td><td class=\"num\">%s</td><td class=\"num\">%d ms</td><td>%s</td><td>%s</td></tr>\n",
			r.RunNo, esc(ExpStatusLabel(r.Status)), esc(ExpFormatValue(r.Metric)), r.DurationMS,
			esc(r.Desc), esc(commit))
	}
	b.WriteString("</tbody></table>\n")

	// —— 已试方向（asi.hypothesis，旧→新）——
	b.WriteString("<h2>已试方向</h2>\n")
	wrote := false
	for _, r := range runs {
		h := expRunHypothesis(r)
		if h == "" {
			continue
		}
		wrote = true
		fmt.Fprintf(&b, "<div>#%d [%s] %s</div>\n", r.RunNo,
			esc(ExpStatusLabel(r.Status)), esc(h))
	}
	if !wrote {
		b.WriteString("<div class=\"empty\">（暂无 asi.hypothesis）</div>\n")
	}

	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// expSVG 指标折线（仅含主指标的 run；viewBox 自适应，y 轴上下留白 10%）。
func expSVG(sess *ExpSession, runs []ExpRun) string {
	metric := ""
	if sess != nil {
		metric = sess.Metric
	}
	type pt struct {
		x, y  float64
		runNo int
		value float64
	}
	var pts []pt
	min, max := 0.0, 0.0
	first := true
	var xs []int
	for _, r := range runs {
		if r.Metric == nil {
			continue
		}
		v := *r.Metric
		xs = append(xs, r.RunNo)
		if first || v < min {
			min = v
		}
		if first || v > max {
			max = v
		}
		first = false
	}
	if len(xs) == 0 {
		label := ""
		if m := strings.TrimSpace(metric); m != "" {
			label = " " + html.EscapeString(m)
		}
		return fmt.Sprintf("<div class=\"empty\">（暂无可绘制的%s 指标数据）</div>\n", label)
	}
	if max == min {
		max, min = max+1, min-1
	}
	span := max - min
	min -= span * 0.1
	max += span * 0.1
	span = max - min

	x0, x1 := float64(expChartPadL), float64(expChartW-expChartPadR)
	y0, y1 := float64(expChartPadT), float64(expChartH-expChartPadB)
	xMin, xMax := float64(xs[0]), float64(xs[len(xs)-1])
	if xMax == xMin {
		xMax = xMin + 1
	}
	for _, r := range runs {
		if r.Metric == nil {
			continue
		}
		x := x0 + (float64(r.RunNo)-xMin)/(xMax-xMin)*(x1-x0)
		y := y1 - (*r.Metric-min)/span*(y1-y0)
		pts = append(pts, pt{x: x, y: y, runNo: r.RunNo, value: *r.Metric})
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" width="100%%" role="img" aria-label="%s 指标趋势">`+"\n",
		expChartW, expChartH, html.EscapeString(metric))
	// 参考线：min/max 刻度
	for _, tick := range []float64{min + span*0.1, min + span*0.5, max - span*0.1} {
		y := y1 - (tick-min)/span*(y1-y0)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#1d2947" stroke-width="1"/>`+"\n",
			x0, y, x1, y)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" fill="#5f7299" font-size="11" text-anchor="end">%s</text>`+"\n",
			x0-8, y+4, html.EscapeString(ExpFormatFloat(tick)))
	}
	var poly []string
	for _, p := range pts {
		poly = append(poly, fmt.Sprintf("%.1f,%.1f", p.x, p.y))
	}
	fmt.Fprintf(&b, `<polyline points="%s" fill="none" stroke="#4ec9b0" stroke-width="2"/>`+"\n",
		strings.Join(poly, " "))
	for _, p := range pts {
		fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="3.5" fill="#4ec9b0"><title>run #%d: %s</title></circle>`+"\n",
			p.x, p.y, p.runNo, html.EscapeString(ExpFormatFloat(p.value)))
	}
	// x 轴 run 编号（首/中/尾三个刻度，去重防两点重复）
	seen := map[int]bool{}
	for _, idx := range []int{0, len(pts) / 2, len(pts) - 1} {
		if seen[idx] {
			continue
		}
		seen[idx] = true
		p := pts[idx]
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" fill="#5f7299" font-size="11" text-anchor="middle">#%d</text>`+"\n",
			p.x, y1+18, p.runNo)
	}
	b.WriteString("</svg>\n")
	return b.String()
}

func expUnitSuffix(unit string) string {
	if unit == "" {
		return ""
	}
	return "（" + unit + "）"
}

func expRepoText(sess *ExpSession) string {
	if sess == nil || sess.RepoDir == "" {
		return "-"
	}
	return sess.RepoDir
}

func expSessionPtr(sess *ExpSession, f func(*ExpSession) *float64) *float64 {
	if sess == nil {
		return nil
	}
	return f(sess)
}
