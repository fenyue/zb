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
	"os/exec"
	"path/filepath"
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

// TestStatusbarJSServeSteerMarkers 锁插话气泡灰显保留/回合末清理与闲时段在
// 脚本文中的契约特征串（2026-11-26 任务 1＋2；2026-12-07 灰显方案）：summary
// 四个键、DOM 锚点、红线守卫（id 白名单先于拼选择器／会话归属校验／注入后
// 被编辑不灰显不删／dispose 清状态与在途回调短路）与上限常量。
func TestStatusbarJSServeSteerMarkers(t *testing.T) {
	js := string(StatusbarJS())
	for _, mark := range []string{
		// summary 契约键（后端 statusbarSummary 同名）
		"steer_consumed",
		"steer_injected_at",
		"steer_drain_at",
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
		// 红线：dispose 清插话状态表；dispose 后在途回调短路
		"steerDone = Object.create(null)",
		"steerTries = Object.create(null)",
		"steerHist = Object.create(null)",
		"steerPending = Object.create(null)",
		"steerLastDrain = null",
		"steerLastDrainSid = null",
		"if (disposed || !sid",
		// 灰显保留（2026-12-07）：class+属性标记、角标锚点与文案、drain 基线
		"data-zb-steer-delivered",
		"data-zb-steer-badge",
		"zb-steer-badge-row",
		"STEER_BADGE_CLASS",
		"steerLastDrain",
		"已送达",
		"steerPending[id] = 1",
		// F3：dispose 摘样式死节点；摘标记补按 class 查（属性/class 可能只留其一）
		"rmById(STEER_STYLE_ID)",
		"querySelectorAll('li.' + STEER_MARK_CLASS)",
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
	// 真机回归（2026-12-07）：角标不得回退成 absolute overlay——它会压住
	// 气泡自带的右上角操作按钮（用户实测重叠）。角标必须是正文列内流式行。
	for _, bad := range []string{"zb-steer-delivered-badge", "li.zb-steer-delivered{position:relative}"} {
		if strings.Contains(js, bad) {
			t.Fatalf("角标不得回退 overlay 实现（会压住操作按钮）：出现 %q", bad)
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

// statusbarSteerHarnessPrelude／Scenarios 是 TestStatusbarJSSteerBehavior 的
// node 运行环境：最小 DOM 桩＋虚拟时钟（仿 tmp/rework/sidebtn-smoke.js 的
// DOM 桩风格，固化进测试，不依赖 gitignore 的 tmp 探针）。中间拼接
// static/statusbar.js 的插话段原文（STEER_MAX_TRIES…OFFPEAK_LABEL 之间），
// 保证测的是线上同一份代码；node 缺席时跳过（结构断言仍由上方用例锁）。
const statusbarSteerHarnessPrelude = `'use strict';
// 最小 DOM 桩 + 虚拟时钟：只为执行 statusbar.js 插话段服务。
var failures = 0;
function ok(name, cond, extra) {
  if (cond) { console.log('ok - ' + name); return; }
  failures++;
  console.log('not ok - ' + name + (extra === undefined ? '' : ' :: ' + extra));
}

var clock = 1700000000000;
Date.now = function () { return clock; };

function Node(tag) {
  this.tagName = tag;
  this.attrs = Object.create(null);
  this.children = [];
  this.parentNode = null;
  this.textContent = '';
  this.style = {};
  this.disabled = false;
  this.classList = {
    _s: Object.create(null),
    add: function (c) { this._s[c] = 1; },
    remove: function (c) { delete this._s[c]; },
    contains: function (c) { return !!this._s[c]; }
  };
}
Node.prototype.setAttribute = function (k, v) { this.attrs[k] = String(v); };
Node.prototype.getAttribute = function (k) { return k in this.attrs ? this.attrs[k] : null; };
Node.prototype.removeAttribute = function (k) { delete this.attrs[k]; };
Node.prototype.hasAttribute = function (k) { return k in this.attrs; };
Node.prototype.appendChild = function (c) { c.parentNode = this; this.children.push(c); return c; };
Node.prototype.removeChild = function (c) {
  var i = this.children.indexOf(c);
  if (i >= 0) { this.children.splice(i, 1); c.parentNode = null; }
  return c;
};
Node.prototype.closest = function (sel) {
  var p = this;
  while (p) { if (selectorMatch(p, sel)) return p; p = p.parentNode; }
  return null;
};
Node.prototype.querySelectorAll = function (sel) {
  var out = [];
  walk(this, function (n) { if (selectorMatch(n, sel)) out.push(n); }, this);
  return out;
};
Node.prototype.querySelector = function (sel) {
  var all = this.querySelectorAll(sel);
  return all.length ? all[0] : null;
};

function walk(n, fn, skip) {
  if (n !== skip) fn(n);
  for (var i = 0; i < n.children.length; i++) walk(n.children[i], fn, skip);
}

function selectorMatch(el, sel) {
  sel = String(sel).trim();
  var m = /^([a-zA-Z][a-zA-Z0-9-]*)?((?:\[[^\]]*\]|\.[A-Za-z0-9_-]+)*)$/.exec(sel);
  if (!m) throw new Error('unsupported selector: ' + sel);
  if (m[1] && el.tagName.toLowerCase() !== m[1].toLowerCase()) return false;
  var parts = m[2].match(/\[[^\]]*\]|\.[A-Za-z0-9_-]+/g) || [];
  for (var i = 0; i < parts.length; i++) {
    var p = parts[i];
    if (p.charAt(0) === '.') {
      if (!el.classList.contains(p.slice(1))) return false;
      continue;
    }
    var body = p.slice(1, -1);
    var eq = /^([A-Za-z0-9_-]+)="([^"]*)"$/.exec(body);
    if (eq) { if (el.getAttribute(eq[1]) !== eq[2]) return false; continue; }
    var star = /^([A-Za-z0-9_-]+)\*="([^"]*)"$/.exec(body);
    if (star) {
      var v = el.getAttribute(star[1]);
      if (v === null || v.indexOf(star[2]) < 0) return false;
      continue;
    }
    if (!/^[A-Za-z0-9_-]+$/.test(body)) throw new Error('unsupported attr selector: ' + p);
    if (!el.hasAttribute(body)) return false;
  }
  return true;
}

var html = new Node('html');
var head = new Node('head');
var body = new Node('body');
html.appendChild(head);
html.appendChild(body);
var document = {
  documentElement: html,
  head: head,
  body: body,
  createElement: function (tag) { return new Node(tag); },
  getElementById: function (id) {
    var found = null;
    walk(html, function (n) { if (!found && n.getAttribute('id') === id) found = n; });
    return found;
  },
  querySelectorAll: function (sel) {
    var out = [];
    walk(html, function (n) { if (selectorMatch(n, sel)) out.push(n); });
    return out;
  },
  querySelector: function (sel) {
    var all = document.querySelectorAll(sel);
    return all.length ? all[0] : null;
  }
};

var disposed = false;
`

const statusbarSteerHarnessScenarios = `// ===== 行为场景 =====
var SID = 'sess_A';
var host = new Node('div');
host.setAttribute('data-session-id', SID);
body.appendChild(host);
var ul = new Node('ul');
host.appendChild(ul);

var otherHost = new Node('div');
otherHost.setAttribute('data-session-id', 'sess_B');
body.appendChild(otherHost);
var otherUl = new Node('ul');
otherHost.appendChild(otherUl);

var clicks = Object.create(null);
function bubble(id, text, parentUl) {
  var li = new Node('li');
  li.setAttribute('data-queue-item-id', id);
  (parentUl || ul).appendChild(li);
  var col = new Node('span');
  col.classList.add('flex-col');
  col.textContent = text;
  li.appendChild(col);
  var btn = new Node('button');
  btn.setAttribute('data-testid', 'v4-queue-item-delete-' + id);
  btn.click = function () {
    clicks[id] = (clicks[id] || 0) + 1;
    if (li.parentNode) li.parentNode.removeChild(li); // 宿主点删后同步移除
  };
  li.appendChild(btn);
  return { li: li, col: col, btn: btn };
}
function badgeOf(li) { return li.querySelector('.zb-steer-badge-row'); }
function marked(li) {
  return li.classList.contains('zb-steer-delivered') &&
    li.getAttribute('data-zb-steer-delivered') === '1' && !!badgeOf(li);
}
function sum(ids, inj, drain) {
  return { steer_consumed: ids, steer_injected_at: inj || {}, steer_drain_at: drain };
}

var T0 = clock;
var q0 = bubble('q0', '原文零');
var q1 = bubble('q1', '原文一');
var q2 = bubble('q2', '原文二'); // 快照有、清单稍后才进
var q3 = bubble('q3', '原稿三');
var qx = bubble('qx', '别的会话', otherUl);
// 会话 C：模拟此前渲染过（基线已拍），用于验证切会话重置 drain 基线。
var hostC = new Node('div');
hostC.setAttribute('data-session-id', 'sess_C');
body.appendChild(hostC);
var ulC = new Node('ul');
hostC.appendChild(ulC);
var qc = bubble('qc', '会话C原文', ulC);
steerSnapshots('sess_C', T0);
qc.li.classList.add('zb-steer-delivered');
qc.li.setAttribute('data-zb-steer-delivered', '1');
var bdc = new Node('div');
bdc.classList.add('zb-steer-badge-row');
bdc.textContent = '已送达';
qc.col.appendChild(bdc);
// 预置 q0 已标记（模拟脚本重载前旧实例留下的旧版 overlay 角标，用于验证
// 热更替后迁移为流式行并清掉重叠节点）。
q0.li.classList.add('zb-steer-delivered');
q0.li.setAttribute('data-zb-steer-delivered', '1');
var bd0 = new Node('span');
bd0.setAttribute('data-zb-steer-badge', '1');
bd0.textContent = '已送达 00:00';
q0.li.appendChild(bd0);
var q1BodyBefore = steerBodyText(q1.li); // 打标前基线（q1 无角标）

// 0＝无信号：不建基线、不清理。
steerSweep({ steer_consumed: ['q0'], steer_drain_at: 0 }, SID);
ok('drain 0 不清理（无信号，不建基线）', clicks.q0 === undefined);
ok('旧版 overlay 角标迁移为流式行', q0.li.querySelectorAll('[data-zb-steer-badge]').length === 0 &&
  badgeOf(q0.li) !== null && badgeOf(q0.li).parentNode === q0.col);

// 首 tick：只记 drain 基线；已标记的 q0 也不点；本会话基线匹配气泡打标。
steerSweep({ steer_consumed: ['q0', 'q1', 'qx'], steer_drain_at: 5000 }, SID);
ok('首 tick 不清理（预置已标记气泡不点）', clicks.q0 === undefined);
ok('0→T 首拍恢复不清理', clicks.q0 === undefined);
ok('首 tick 标记清单内基线匹配气泡', marked(q0.li) && marked(q1.li) && !marked(q3.li));
ok('别的会话气泡不标记', !marked(qx.li));
ok('无注入时刻角标只写已送达', badgeOf(q1.li).textContent === '已送达', badgeOf(q1.li).textContent);
ok('角标位于正文列末尾（流式，不 overlay）', badgeOf(q1.li).parentNode === q1.col);
ok('打标前后 steerBodyText 相等（角标不入正文基线）', steerBodyText(q1.li) === q1BodyBefore);
ok('样式只注入一次', document.getElementById('zb-steer-delivered-style') !== null &&
  document.querySelectorAll('style').length === 1);

// 同 drain 再一拍：不清理；角标不重复建。
clock += 1000;
steerSweep(sum(['q0', 'q1', 'qx'], { q3: T0 }, 5000), SID);
ok('drain 未变化不清理', clicks.q0 === undefined && clicks.q1 === undefined);
ok('角标幂等不重复', q1.li.querySelectorAll('.zb-steer-badge-row').length === 1);

// drain 变化：清上一 tick 起已标记的 q0/q1；本 tick 新进清单的 q2 不当场清。
clock += 1000;
steerSweep(sum(['q0', 'q1', 'q2', 'qx'], { q2: T0, q3: T0 }, 6000), SID);
ok('drain 变化清理上一 tick 起已标记气泡', clicks.q0 === 1 && clicks.q1 === 1);
ok('清理后气泡被宿主移除', q0.li.parentNode === null && q1.li.parentNode === null);
ok('本 tick 新进清单气泡不当场清理', clicks.q2 === undefined && marked(q2.li));
ok('注入时刻渲染为已送达 HH:MM', /^已送达 \d{2}:\d{2}$/.test(badgeOf(q2.li).textContent),
  badgeOf(q2.li).textContent);

// 点击后下一拍：元素已移除，pending 出集，不重复点；T→0 瞬断不得当边沿。
clock += 1000;
steerSweep(sum(['q2'], { q2: T0 }, 0), SID);
ok('T→0 瞬断不清理', clicks.q2 === undefined);
clock += 1000;
steerSweep(sum(['q0', 'q1', 'q2', 'qx'], { q2: T0, q3: T0 }, 6000), SID);
ok('清理完成后不再重复点', clicks.q0 === 1 && clicks.q1 === 1);

// re-render：旧 li 被宿主重建（class/属性/角标全丢），下一拍幂等重打。
ul.removeChild(q2.li);
var q2b = bubble('q2', '原文二');
clock += 1000;
steerSweep(sum(['q2', 'q3', 'qx'], { q2: T0, q3: T0 }, 6000), SID);
ok('re-render 后标记重打', marked(q2b.li));
ok('re-render 后角标不重复', q2b.li.querySelectorAll('.zb-steer-badge-row').length === 1);

// 注入后编辑：基线失配 → 不清理、摘灰显；同拍 q2 到下一边界正常清理。
q3.col.textContent = '被改过的内容';
clock += 1000;
steerSweep(sum(['q2', 'q3', 'qx'], { q2: T0, q3: T0 }, 7000), SID);
ok('编辑过（基线失配）不清理', clicks.q3 === undefined);
ok('编辑过后摘除灰显标记', !q3.li.classList.contains('zb-steer-delivered') &&
  !q3.li.hasAttribute('data-zb-steer-delivered') &&
  q3.li.querySelectorAll('.zb-steer-badge-row').length === 0 &&
  q3.li.querySelectorAll('[data-zb-steer-badge]').length === 0);
ok('下一边界照常清理未编辑的已标记气泡', clicks.q2 === 1);

// 编辑气泡已放弃：后续边界不再碰。
clock += 1000;
steerSweep(sum(['q3'], { q3: T0 }, 8000), SID);
ok('编辑气泡后续边界不再清理/重标', clicks.q3 === undefined && !marked(q3.li));

// 切会话：新会话首个 tick 只记基线，不拿别的会话的 drain 值当边沿。
steerSweep(sum(['qc'], { qc: T0 }, 9999), 'sess_C');
ok('切会话首 tick 不清理（drain 基线按会话重置）', clicks.qc === undefined && marked(qc.li));

// 非数组/非法 id/无 sid：静默不抛。
var threw = false;
try {
  steerSweep({ steer_consumed: 'not-an-array' }, SID);
  steerSweep({ steer_consumed: ['bad"id', 42, null] }, SID);
  steerSweep({}, SID);
  steerSweep(null, SID);
  steerSweep({ steer_consumed: [] }, null);
} catch (e) { threw = true; }
ok('非数组/非法 id/无 sid 不抛错', !threw);

// dispose 后不再动作。
disposed = true;
steerSweep(sum(['q3'], { q3: T0 }, 9000), SID);
ok('dispose 后短路', clicks.q3 === undefined);

if (failures) { console.log('STEER_BEHAVIOR_FAILED ' + failures); process.exit(1); }
console.log('STEER_BEHAVIOR_OK');
`

// TestStatusbarJSSteerBehavior 行为级验证（node + 最小 DOM 桩 + 虚拟时钟）：
// 从 static/statusbar.js 提取插话段原文执行，覆盖 2026-12-07 灰显保留方案：
//  1. 首个 tick 只记 drain 基线不清理（预置已标记气泡也不点）；
//  2. drain 值变化才清理已标记气泡，未变化不点；
//  3. 同 tick 新进清单的气泡不当场清理（至少可见一拍灰显）；
//  4. 注入后被编辑（基线失配）的气泡不点且摘除灰显；
//  5. re-render 重建气泡 DOM 后标记幂等重打（class/属性/角标不重复）；
//  6. 角标是正文列内流式行（不压操作按钮），且不入正文基线（打标前后
//     steerBodyText 相等）；旧版 overlay 角标迁移清理、摘标记摘干净；
//  7. 别的会话气泡不标记；切会话首个 tick 不拿别的会话 drain 当边沿；
//  8. drain 0＝无信号：0→T 首拍恢复与 T→0 瞬断都不清理；
//  9. 非数组清单/非法 id/无 sid/dispose 不抛错不动作。
func TestStatusbarJSSteerBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node 不可用，跳过 statusbar.js DOM 桩行为用例")
	}
	src, err := os.ReadFile("static/statusbar.js")
	if err != nil {
		t.Fatal(err)
	}
	startMark := []byte("  var STEER_MAX_TRIES = 8;")
	endMark := []byte("  var OFFPEAK_LABEL = '闲时';")
	i := bytes.Index(src, startMark)
	j := bytes.Index(src, endMark)
	if i < 0 || j <= i {
		t.Fatalf("提取插话段失败：start=%d end=%d（特征串漂移，同步更新本用例）", i, j)
	}
	script := statusbarSteerHarnessPrelude + string(src[i:j]) + statusbarSteerHarnessScenarios
	path := filepath.Join(t.TempDir(), "steer-behavior.js")
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, path).CombinedOutput()
	if err != nil {
		t.Fatalf("node 行为用例失败：%v\n%s", err, out)
	}
	if !strings.Contains(string(out), "STEER_BEHAVIOR_OK") {
		t.Fatalf("node 行为用例未产出成功标记\n%s", out)
	}
	t.Logf("node 行为用例通过：%s", bytes.ReplaceAll(out, []byte("\n"), []byte(" | ")))
}

// TestStatusbarJSSteerRequestSidPinned 响应在途切会话时不得拿现读 sid 记账：
// 请求发出时闭包捕获 sid，响应回调把它透传进 render/steerSweep；render 内
// 不得再 readSid(anchor) 现读——否则 A 的 drain 值会记成 B 的基线，下一拍
// 伪边沿误清 B 的气泡。行为层无法在不搭 bar 的前提下单测 render，这里锁
// 数据流结构（与 TestStatusbarJSSteerBehavior 的行为断言互补）。
func TestStatusbarJSSteerRequestSidPinned(t *testing.T) {
	js := string(StatusbarJS())
	if !strings.Contains(js, "function render(j, sid)") {
		t.Fatal("render 应接收请求时捕获的 sid：function render(j, sid)")
	}
	i := strings.Index(js, "function render(j, sid)")
	j := strings.Index(js[i:], "\n  }")
	if i < 0 || j < 0 {
		t.Fatal("render 函数体未闭合")
	}
	seg := js[i : i+j]
	if !strings.Contains(seg, "steerSweep(j, sid)") {
		t.Fatalf("render 应把请求 sid 透传给 steerSweep：%s", seg)
	}
	if strings.Contains(seg, "readSid(") {
		t.Fatalf("render 内不得现读 sid（响应在途切会话会记错 drain 基线）：%s", seg)
	}
	if !strings.Contains(js, "render(j, sid);") {
		t.Fatal("tick 响应回调应透传请求 sid：render(j, sid);")
	}
}

// zbjsSnippet 取前 n 字节用于失败信息（仅诊断用，不保证 UTF-8 边界）。
func zbjsSnippet(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return string(b)
}
