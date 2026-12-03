package httpapi

// statusbarjs_test.go：/api/statusbar/js 的 build id 契约与侧栏入口重做
// 特征串（2026-11-26）。与 statusbar_test.go 的 TestStatusbarJS（端点可达＋
// v3 挂载六特征）互补，本文件锁四件事：
//  1. 响应首行恒为 window.__ZB_BUILD__="<12 位 hex>";\n，其后与
//     static/statusbar.js 原文逐字节相等（os.ReadFile 相对包目录）；
//  2. build id＝sha256(脚本文节) 前 6 字节的 hex；
//  3. 确定性：同进程内每次调用返回同一内容；
//  4. 重做后必须在位/禁止出现的特征串，以及既有六特征不回归。
//
// 零真实环境：端点测试走 newTestAPI 假根。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// zbjsBuildLineRe 锁响应首行形态（与服务端拼接式逐字对应）。
var zbjsBuildLineRe = regexp.MustCompile(`^window\.__ZB_BUILD__="([0-9a-f]{12})";\n`)

func TestStatusbarJSServeBuildLine(t *testing.T) {
	got := StatusbarJS()
	m := zbjsBuildLineRe.FindSubmatch(got)
	if m == nil {
		t.Fatalf("首行不是 build 行：前 %q", zbjsSnippet(got, 96))
	}
	src, err := os.ReadFile("static/statusbar.js")
	if err != nil {
		t.Fatal(err)
	}
	if body := got[len(m[0]):]; !bytes.Equal(body, src) {
		t.Fatalf("build 行之后应与 static/statusbar.js 原文逐字节相等：响应体 %d vs 文件 %d 字节",
			len(body), len(src))
	}
	sum := sha256.Sum256(src)
	if want := hex.EncodeToString(sum[:6]); string(m[1]) != want {
		t.Fatalf("build id=%s，期望 sha256(脚本文节) 前 6 字节 hex=%s", m[1], want)
	}
}

func TestStatusbarJSServeDeterministic(t *testing.T) {
	a, b := StatusbarJS(), StatusbarJS()
	if len(a) == 0 {
		t.Fatal("StatusbarJS 返回空")
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("两次调用内容不一致：%d vs %d 字节", len(a), len(b))
	}
}

func TestStatusbarJSServeEndpoint(t *testing.T) {
	ts := httptest.NewServer(newTestAPI(t, seedStore(t), WithZCodeDB("")).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/statusbar/js")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/statusbar/js: code=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/javascript") {
		t.Fatalf("Content-Type=%q，期望含 text/javascript", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	// 首行即 build 行（下标 0 起，且恰占第一行）。
	if loc := zbjsBuildLineRe.FindIndex(raw); loc == nil || loc[0] != 0 {
		t.Fatalf("正文首行应为 build 行：前 %q", zbjsSnippet(raw, 96))
	}
	js := string(raw)
	for _, mark := range []string{
		// 侧栏按钮定位＝参考按钮之后（禁 appendChild 甩到扩展按钮之后）
		"insertBefore",
		// 克隆参考按钮 className 后剔除激活态
		"classList.remove('bg-selected')",
		// 按钮文字／title／aria-label
		"zb 后台",
		// 开窗方式 embedded／fullscreen 共用的开 tab 调用
		"window.open(",
		// side_open=external 与 window.open 抛错时的兜底
		"openExternal",
		// 开窗方式配置键（服务端契约：overlay 缺省｜fullscreen｜embedded｜external）
		"side_open",
		// fullscreen（可选档，2026-11-29 起不再是缺省）：window.open 后切 ZCode 原生全幅视图
		"side-pane-full-view-toggle",
		// 全幅后自动最小化浮动会话卡片（floating-drawer 遮挡 zb 页面，2026-11-26 真机反馈）
		"side-pane-full-view-floating-minimize",
		// 最小化后的圆泡残影彻底隐藏（用户拍板；恢复走侧栏/会话页签，不依赖圆泡）
		"side-pane-full-view-floating-bubble",
		// 全幅态 composer 压制＝运行时精确同步（2026-11-29：静态 :has() 会因宿主
		// 残留 aria-pressed 永久藏掉切回的已打开会话 composer——反回潮）
		"syncFsComposer",
		"data-side-pane-full-view-host",
		// 500ms 回路按开窗方式门控（2026-12-02：非 fullscreen 档不空转）
		"fsSyncEnsure",
		// overlay：zb 自绘覆盖层承载 iframe
		"iframe",
		// 实例句柄（两阶段换代的跨实例交接）
		"__ZB_EPOCH__",
		// 回滚复活旧实例
		"resume",
		// 旧实例此前是否正常跑过
		"booted",
		// 显式 build id
		"__ZB_BUILD__",
	} {
		if !strings.Contains(js, mark) {
			t.Fatalf("js 正文缺特征串 %q", mark)
		}
	}
	for _, bad := range []string{
		// 全文指纹已被显式 build id 取代
		"djb2",
		"curFp",
		// 侧栏按钮禁 appendChild 到容器
		"box.appendChild(b)",
	} {
		if strings.Contains(js, bad) {
			t.Fatalf("js 正文不得再含 %q", bad)
		}
	}
}

func TestStatusbarJSServeLegacyMarkers(t *testing.T) {
	// 既有六特征不回归（状态条胶囊／挂载链／浮层零改动的回归闸）。
	js := string(StatusbarJS())
	for _, mark := range []string{
		"chat-composer-region",
		"[data-composer-leading-content]",
		"position:static;display:flex",
		"position:fixed;left:12px;bottom:4px",
		"cfg.color || ''",
		"zb-statusbar-pop",
	} {
		if !strings.Contains(js, mark) {
			t.Fatalf("js 正文缺既有特征串 %q", mark)
		}
	}
}

// TestStatusbarJSServeSteerMarkers 锁插话气泡收尾与闲时段在脚本文中的契约
// 特征串（2026-11-26 任务 1＋2）：summary 三个键、DOM 锚点、红线守卫（id
// 白名单先于拼选择器／会话归属校验／注入后被编辑不删／dispose 清表与在途
// 回调短路）与上限常量。
func TestStatusbarJSServeSteerMarkers(t *testing.T) {
	js := string(StatusbarJS())
	for _, mark := range []string{
		// summary 契约键（后端 statusbarSummary 同名）
		"steer_consumed",
		"steer_injected_at",
		"off_peak_running",
		// 气泡条目与原生删除按钮锚点（安装包静态分析）
		`li[data-queue-item-id="`,
		`v4-queue-item-delete-`,
		// 红线：id 白名单正则先于拼选择器——与后端清单白名单同值
		"STEER_ID_RE.test(id)",
		"/" + statusbarSteerIDRe.String() + "/",
		// 红线：气泡归属校验（data-session-id 等于清单所属会话才点）
		"closest('[data-session-id]')",
		`getAttribute('data-session-id') !== sid`,
		// 红线：dispose 清三张表；dispose 后在途回调短路
		"steerDone = Object.create(null)",
		"steerTries = Object.create(null)",
		"steerHist = Object.create(null)",
		"if (disposed || !sid",
		// 红线：注入后被编辑不删——注入时刻映射、正文快照、基线比对、宽限常量
		"j.steer_injected_at",
		"function steerSnapshots(sid, now)",
		"function steerBaseline(id, injAt)",
		"if (base === null || steerBodyText(el) !== base)",
		"STEER_EDIT_GRACE_MS = 1500",
		// 上限常量（点击次数／自首次点击起时限）
		"STEER_MAX_TRIES = 8",
		"STEER_GIVEUP_MS = 2 * 60 * 1000",
		// 闲时段：严格 === true 才渲染；主题自适应琥珀色两态
		"j.off_peak_running === true",
		"'#d97706'",
		"'#b45309'",
	} {
		if !strings.Contains(js, mark) {
			t.Fatalf("js 正文缺特征串 %q", mark)
		}
	}
	// 闲时代价文案全脚本恰出现一次：段 title／bar title／详情浮层共用同一
	// 常量，防三处各写各的漂移。
	const text = "闲时任务运行中：此时插话，任务剩余部分将改走本地套餐"
	if n := strings.Count(js, text); n != 1 {
		t.Fatalf("闲时代价文案应恰出现 1 次（常量定义），got %d", n)
	}
}

func TestStatusbarJSServeBuildLineRe(t *testing.T) {
	// 正例＋反例程序化自验（刚写的正则禁肉眼复查即用）：首行形态必须
	// 「从下标 0 起、恰 12 位小写 hex、紧跟 ";\n」，否则一律不匹配。
	const good = "window.__ZB_BUILD__=\"0123456789ab\";\n"
	if m := zbjsBuildLineRe.FindStringSubmatch(good + "(function(){})();"); m == nil || string(m[1]) != "0123456789ab" {
		t.Fatalf("正例未匹配：m=%v", m)
	}
	cases := []struct {
		in  string
		why string
	}{
		{"(function(){})();", "无 build 行"},
		{" x" + good, "build 行不在首"},
		{"window.__ZB_BUILD__=\"0123456789a\";\n", "11 位"},
		{"window.__ZB_BUILD__=\"0123456789abc\";\n", "13 位"},
		{"window.__ZB_BUILD__=\"0123456789AB\";\n", "大写 hex"},
		{"window.__ZB_BUILD__=\"\";\n", "空 id"},
		{"window.__ZB_BUILD__=\"0123456789ab\";\r\n", "CRLF 行尾"},
		{"window.__ZB_BUILD__=\"0123456789ab\"; ", "首行未以换行收尾"},
	}
	for _, c := range cases {
		if zbjsBuildLineRe.MatchString(c.in) {
			t.Fatalf("反例不应匹配（%s）：%q", c.why, c.in)
		}
	}
}

// TestStatusbarJSOverlayClosesOnAnyOutsideClick 锁「点覆盖层外任意宿主区域
// 关闭覆盖层」：2026-11-29 真机第二轮——宿主会话行并不带 data-session-id
// （该标记只在会话 pane root 上），按选择器白名单点会话项无反应；改为
// overlay.contains 通用判据。提取 overlayOutside 函数体做结构断言——只把
// contains 判断写在别处不算通过。
func TestStatusbarJSOverlayClosesOnAnyOutsideClick(t *testing.T) {
	js := string(StatusbarJS())
	i := strings.Index(js, "function overlayOutside(")
	if i < 0 {
		t.Fatal("statusbar.js 缺 overlayOutside 定义")
	}
	j := strings.Index(js[i:], "\n  }")
	if j < 0 {
		t.Fatal("overlayOutside 函数体未闭合")
	}
	seg := js[i : i+j]
	if !strings.Contains(seg, "overlay.contains(n)") {
		t.Fatalf("overlayOutside 缺 overlay.contains 判据（点覆盖层外应关闭覆盖层）: %s", seg)
	}
	if !strings.Contains(seg, "closeOverlay()") {
		t.Fatalf("overlayOutside 缺 closeOverlay 调用: %s", seg)
	}
}

// zbjsSnippet 取前 n 字节用于失败信息（仅诊断用，不保证 UTF-8 边界）。
func zbjsSnippet(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return string(b)
}
