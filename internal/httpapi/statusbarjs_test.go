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
		// 回合结束清理边界：last_turn_at 同会话边沿（按 sid 隔离），仅 sid 精确分支可信
		"j.last_turn_at",
		"steerLastTurn",
		"steerLastTurnSid === sid",
		"steerLastTurn = null",
		"steerLastTurnSid = null",
		"typeof j.turns === 'number'",
		"typeof j.requests === 'number'",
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
// 剪贴板兜底桩：execCommand('copy') 时把隐藏 textarea 的值记下来（复制用例
// 断言复制内容用；真实环境走 navigator.clipboard 或原生 execCommand）。
var lastCopied = null;
document.execCommand = function (cmd) {
  if (cmd !== 'copy') return false;
  for (var i = body.children.length - 1; i >= 0; i--) {
    if (body.children[i].tagName === 'textarea') { lastCopied = body.children[i].value; return true; }
  }
  return false;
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
function sum(ids, inj, drain, lastTurnAt) {
  return {
    steer_consumed: ids,
    steer_injected_at: inj || {},
    steer_drain_at: drain,
    last_turn_at: lastTurnAt
  };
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

// ===== 回合结束边界（last_turn_at 变化，2026-12-29）=====
// q4 已标记未编辑（回合末应被点删）；q5 已标记后被编辑（不删）；q6 未进清单
// 未标记（不删）；q7 注入时刻在首拍前太久、无基线可证明未改（不删不标）。
clock += 1000;
var q4 = bubble('q4', '回合末原文四');
var q5 = bubble('q5', '回合末原文五');
var q6 = bubble('q6', '回合末原文六');
var q7 = bubble('q7', '回合末原文七');
var TURN1 = '2026-12-29T10:00:00Z';

// 首拍只记 last_turn_at/drain 基线并打标，不清理；q7 无基线不标记。
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: 3, requests: 12, last_turn_at: TURN1 }, SID);
ok('回合末边界首拍只记基线不清理', clicks.q4 === undefined && clicks.q5 === undefined && clicks.q7 === undefined);
ok('回合运行中标记已注入未编辑气泡', marked(q4.li) && marked(q5.li) && !marked(q6.li) && !marked(q7.li));

// last_turn_at 不变（回合未结束）drain 不变再一拍：仍不清理。
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: 3, requests: 12, last_turn_at: TURN1 }, SID);
ok('last_turn_at 未变化不触发清理', clicks.q4 === undefined && clicks.q5 === undefined);

// 旧服务端缺 last_turn_at：fail-open，不触发清理、行为不变。
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000 }, SID);
ok('last_turn_at 缺失（旧服务端）不触发清理', clicks.q4 === undefined && clicks.q5 === undefined &&
  q4.li.parentNode !== null && q5.li.parentNode !== null && marked(q4.li) && marked(q5.li));

// 回落焦点分支（turns/requests 为 null）：last_turn_at 可能是别的会话的时间，
// 不触发清理、也不更新基线。
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: null, requests: null, last_turn_at: '2026-12-29T09:00:00Z' }, SID);
ok('回落分支（turns/requests 为 null）last_turn_at 变化不触发清理',
  clicks.q4 === undefined && clicks.q5 === undefined && marked(q4.li));
// 恢复精确分支、last_turn_at 仍是原基线：若回落拍污染了基线，这里会被当变化误清。
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: 3, requests: 12, last_turn_at: TURN1 }, SID);
ok('回落拍不更新 last_turn_at 基线（恢复精确分支不误触发）', clicks.q4 === undefined && clicks.q5 === undefined);

// 切会话：别的会话带不同 last_turn_at 不得拿本会话基线当边沿，也不得清本会话气泡。
clock += 1000;
steerSweep({ steer_consumed: ['qc'], steer_injected_at: { qc: T0 }, steer_drain_at: 9999, turns: 5, requests: 20, last_turn_at: '2026-12-29T11:00:00Z' }, 'sess_C');
ok('跨会话不同 last_turn_at 不触发清理', clicks.qc === undefined && qc.li.parentNode !== null && marked(qc.li));
// 切回原会话首拍也只记基线，不拿别的会话的 last_turn_at 比较。
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: 3, requests: 12, last_turn_at: TURN1 }, SID);
ok('切回会话首拍不清理（last_turn_at 基线按会话重置）', clicks.q4 === undefined && clicks.q5 === undefined);

// 回合结束（last_turn_at 变化）且 drain 不变：已标记未编辑的 q4 被点删；
// 编辑过的 q5 不删且摘灰显；未标记的 q6、无基线的 q7 不删。
q5.col.textContent = '回合末被改五';
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: 3, requests: 12, last_turn_at: '2026-12-29T10:05:00Z' }, SID);
ok('last_turn_at 变化清理已标记未编辑气泡', clicks.q4 === 1 && q4.li.parentNode === null);
ok('回合结束不删编辑过的气泡并摘灰显', clicks.q5 === undefined && q5.li.parentNode !== null && !marked(q5.li));
ok('回合结束不删未标记气泡', clicks.q6 === undefined && q6.li.parentNode !== null && !marked(q6.li));
ok('回合结束不删无基线气泡', clicks.q7 === undefined && q7.li.parentNode !== null && !marked(q7.li));

// 回合结束后再一拍（last_turn_at 不变）：不重复点已被删的 q4。
clock += 1000;
steerSweep({ steer_consumed: ['q4', 'q5', 'q7'], steer_injected_at: { q7: T0 }, steer_drain_at: 10000, turns: 3, requests: 12, last_turn_at: '2026-12-29T10:05:00Z' }, SID);
ok('回合末清理不重复点击', clicks.q4 === 1 && clicks.q5 === undefined);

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

// TestStatusbarJSServeFailMarkers 锁失败徽标/浮层契约（2026-12-08）：summary
// 标量键、列表端点、徽标与浮层锚点、聚合/空态/失败态文案、dispose 清理，
// 以及 XSS 结构红线——失败段内不得出现 innerHTML（错误文本只走
// createElement+textContent）。
func TestStatusbarJSServeFailMarkers(t *testing.T) {
	js := string(StatusbarJS())
	// 统一剥注释后匹配：红线说明文字允许出现术语，但真实代码/文案必须在位。
	code := zbjsStripJSComments(js)
	for _, mark := range []string{
		// summary 契约键的真实消费点（后端 statusbarSummary 同名）
		"j.fail_count",
		"j.fail_last_at", // 徽标 title「最近失败 HH:MM」的数据来源
		"最近失败 ",
		// 列表端点（打开浮层时每 tick 拉）
		"/api/statusbar/failures?sid=",
		// 徽标与浮层锚点
		"⚠ ",
		"zb-statusbar-fail-pop",
		"zb-sb-fail",
		// 样式类必须真的挂到浮层上（只定义类名不应用＝滚动/换行/可复制失效）
		"className = 'zb-sb-fail-pop'",
		// 错误全文可选中：POP_BASE 内联 user-select:none 之后必须显式回写
		"style.userSelect = 'text'",
		"style.webkitUserSelect = 'text'",
		"FAIL_MAX_MSG = 500",
		// 聚合与三态文案（行首时间只印一次，×N 单独成段）
		"'×' + g.n",
		"无失败记录",
		"(状态条服务未响应)",
		// 2026-12-28 口径扩展：kind 区分模型/工具失败（缺省 model 兼容旧响应），
		// 工具行头显示「工具 <工具名>」
		"r.kind",
		"'工具 '",
		// 浮层头计数取 summary 全量 fail_count（列表只有最近 50 条）
		"显示最近 ",
		`（共 ' + total + ' 条）`,
		// 徽标点击不触发行级详情浮层
		"ev.stopPropagation()",
		// render 接线：请求时捕获的 sid 与徽标段
		"renderFail(j);",
		"curSid = sid;",
		// tick 门控调用点（关闭态零请求）与 seq 乱序丢弃
		"failTick(sid)",
		"failPop && failPop.parentNode",
		"fetchFailures(sid)",
		"seq !== failSeq",
		// 字号跟随设置页 font_size：根 fontSize＋内部类相对缩放；报错正文
		// 与状态条本体同为 1em（真机反馈 12-13：禁再对正文缩字号）
		"uiFontSize()",
		"failPop.style.fontSize = uiFontSize() + 'px'",
		".zb-sb-fail-msg{font-size:1em",
		".zb-sb-fail-head{display:flex;align-items:center;gap:8px;font-size:1em",
		// 复制入口（不依赖宿主 Ctrl+C）：每行/顶部按钮＋clipboard＋同步兜底
		"zb-sb-fail-copy",
		"function failCopyBtn(",
		"navigator.clipboard",
		"document.execCommand('copy')",
		"function failGroupsText(",
		// 内容未变不重建（保滚动/选区）＋重建恢复 scrollTop
		"failStamp",
		"function failSig(",
		"keepTop",
		// dispose 清理（DOM＋样式死节点＋状态表）
		"rmById(FAIL_POP_ID)",
		"rmById(FAIL_STYLE_ID)",
		"closeFailPop()",
		"failRows = null",
	} {
		if !strings.Contains(code, mark) {
			t.Fatalf("js 正文（剥注释后）缺特征串 %q", mark)
		}
	}
	// 双向互斥（2026-12-08 双评审）：togglePop 打开主详情浮层前必须先收失败
	// 浮层（否则两面板叠放＋失败浮层继续每秒空轮询）。按函数体结构断言。
	ti := strings.Index(code, "function togglePop(")
	if ti < 0 {
		t.Fatal("缺 togglePop")
	}
	tbody := code[ti:]
	tbody = tbody[:strings.Index(tbody, "\n  }")]
	ci := strings.Index(tbody, "closeFailPop()")
	oi := strings.Index(tbody, "pop = document.createElement")
	if ci < 0 || oi < 0 || ci > oi {
		t.Fatalf("togglePop 应在建主浮层前调 closeFailPop()（got close=%d create=%d）：%s", ci, oi, tbody)
	}
	// XSS 红线：失败渲染段（含行构建/聚合/浮层内容）全文禁 innerHTML；
	// error_message 是第三方不可信文本，只许 createElement+textContent。
	i := strings.Index(js, "// ---------- 失败请求徽标与浮层（2026-12-08） ----------")
	j := strings.Index(js, "// ---------- 左侧栏 zb 按钮")
	if i < 0 || j <= i {
		t.Fatalf("提取失败段失败：start=%d end=%d（特征串漂移，同步更新本用例）", i, j)
	}
	// 注释剥离用逐字符扫描（字符串内的 // 如 URL 不会被误截断），故可直接
	// 断言失败段代码里没有 innerHTML；段内若真出现含 // 的字符串也不削弱。
	segCode := zbjsStripJSComments(js[i:j])
	if strings.Contains(segCode, "innerHTML") {
		t.Fatal("失败渲染段出现 innerHTML：error_message 是不可信文本，只许 createElement+textContent")
	}
	for _, mark := range []string{"createElement(", "textContent", "function failRowEl(", "function failGroup("} {
		if !strings.Contains(segCode, mark) {
			t.Fatalf("失败渲染段缺结构 %q", mark)
		}
	}
	// 徽标点击必须 stopPropagation（bar 的行级 togglePop 监听在冒泡路上）。
	k := strings.Index(segCode, "function onFailClick(")
	if k < 0 {
		t.Fatal("缺 onFailClick")
	}
	if body := segCode[k:]; !strings.Contains(body[:strings.Index(body, "\n  }")], "ev.stopPropagation()") {
		t.Fatal("onFailClick 缺 stopPropagation（点击徽标会误触发整条 bar 的详情浮层）")
	}
}

// statusbarFailHarnessExtra 是 TestStatusbarJSFailBehavior 的桩补充：复用
// statusbarSteerHarnessPrelude 的最小 DOM 桩，再补失败段依赖的 mkSpan/bar/
// refs/主题色/浮层桩与 fetch 队列（返回可控 Promise）。
const statusbarFailHarnessExtra = `// ===== 失败段桩补充 =====
document.addEventListener = function (type, fn) {
  (document._ls = document._ls || {})[type] = (document._ls[type] || []).concat([fn]);
};
document.removeEventListener = function () {};
var window = { addEventListener: function () {}, removeEventListener: function () {},
  innerWidth: 1200, innerHeight: 800 };
Node.prototype.contains = function (n) {
  var p = n;
  while (p) { if (p === this) return true; p = p.parentNode; }
  return false;
};
Node.prototype.getBoundingClientRect = function () {
  return { left: 100, top: 500, width: 300, height: 20 };
};
Node.prototype.addEventListener = function (type, fn) {
  (this._ls = this._ls || {})[type] = (this._ls[type] || []).concat([fn]);
};
Node.prototype.fire = function (type, ev) {
  var l = (this._ls && this._ls[type]) || [];
  for (var i = 0; i < l.length; i++) l[i](ev);
};
Object.defineProperty(Node.prototype, 'className', {
  get: function () { return this._className || ''; },
  set: function (v) {
    this._className = String(v);
    this.classList._s = Object.create(null);
    var parts = String(v).split(/\s+/);
    for (var i = 0; i < parts.length; i++) if (parts[i]) this.classList._s[parts[i]] = 1;
  }
});
function mkSpan(parent, text) {
  var s = document.createElement('span');
  s.textContent = text;
  parent.appendChild(s);
  return s;
}
var BASE = 'http://127.0.0.1:7900';
var bar = document.createElement('div');
body.appendChild(bar);
var refs = {};
var cfg = null;
var pop = null;
var popClosed = 0;
function closePop() { pop = null; popClosed++; }
function pickDark() { return false; }
function popTheme() { return 'color:#000;'; }
var POP_BASE = 'position:fixed;z-index:100000;display:block;';
var OFFPEAK_DARK = '#d97706';
var OFFPEAK_LIGHT = '#b45309';
function offPeakColor() { return pickDark() ? OFFPEAK_DARK : OFFPEAK_LIGHT; }
var fetchCalls = [];
var fetchNext = [];
var holdQueue = []; // spec.hold=true 的响应 resolver（乱序场景：手动决定到达顺序）
function makeResp(spec) {
  return {
    ok: spec.ok,
    status: spec.ok ? 200 : 500,
    json: function () {
      if (!spec.ok) return Promise.reject(new Error('bad json'));
      return Promise.resolve(spec.list);
    }
  };
}
function fetch(url) {
  fetchCalls.push(url);
  var spec = fetchNext.length ? fetchNext.shift() : { ok: true, list: [] };
  if (spec.hold) {
    return new Promise(function (resolve) {
      holdQueue.push(function () { resolve(makeResp(spec)); });
    });
  }
  return Promise.resolve(makeResp(spec));
}
function flush() { return new Promise(function (r) { setTimeout(r, 0); }); }
function popEl() {
  for (var i = 0; i < body.children.length; i++) {
    if (body.children[i].id === FAIL_POP_ID) return body.children[i];
  }
  return null;
}
function popRows() { return popEl() ? popEl().querySelectorAll('.zb-sb-fail-row') : []; }
function popNotes() {
  var out = [];
  var ns = popEl() ? popEl().querySelectorAll('.zb-sb-fail-note') : [];
  for (var i = 0; i < ns.length; i++) out.push(ns[i].textContent);
  return out.join(' | ');
}
`

// statusbarFailHarnessScenarios 覆盖：徽标显隐/琥珀色/title 最近失败时刻、点击
// 开浮层（stopPropagation 且主详情浮层让位）、关闭态零拉取与打开态每 tick 拉取
// （failTick 门控）、聚合 ×N（时间只印一次）、全量计数文案、内容未变不重建
// （保滚动/选区）与重建恢复 scrollTop、乱序响应只认最新 seq、空态/失败态、XSS
// （文本不进 HTML）、超长截断、徽标清零收浮层、再点收起、无 sid 空态、dispose
// 短路。
const statusbarFailHarnessScenarios = `// ===== 失败徽标行为场景 =====
(async function () {
  function ev() {
    return { stopped: false, prevented: false,
      stopPropagation: function () { this.stopped = true; },
      preventDefault: function () { this.prevented = true; } };
  }
  var T7 = 1700000000000;

  // 1. N=0/非法：整段隐藏，徽标无文字。
  renderFail({ fail_count: 0 });
  ok('fail=0 隐藏徽标', refs.fail.style.display === 'none' && refs.faildot.style.display === 'none' &&
    refs.fail.textContent === '');
  renderFail({ fail_count: 'x' });
  ok('fail 非数字隐藏徽标', refs.fail.style.display === 'none');
  renderFail({});
  ok('fail 缺键隐藏徽标', refs.fail.style.display === 'none');

  // 2. N>0：显示「⚠ N」＋琥珀警示色＋title 带最近失败时刻（fail_last_at 消费点）。
  renderFail({ fail_count: 7, fail_last_at: T7 });
  ok('fail>0 显示徽标', refs.fail.style.display === '' && refs.faildot.style.display === '');
  ok('徽标文案 ⚠ N', refs.fail.textContent === '⚠ 7', refs.fail.textContent);
  ok('徽标琥珀警示色', refs.fail.style.color === '#b45309', refs.fail.style.color);
  ok('徽标 title 显示最近失败时刻', refs.fail.title.indexOf('最近失败 ') >= 0 &&
    /\d{2}:\d{2}/.test(refs.fail.title), refs.fail.title);

  // 3. 门控：浮层关闭时 failTick 零请求（删门控/把调用移出 failTick 即红）。
  var nClosed = fetchCalls.length;
  failTick('sess_A');
  ok('浮层关闭时 failTick 不拉取', fetchCalls.length === nClosed, fetchCalls.length + ' vs ' + nClosed);

  // 4. 点击徽标：stopPropagation＋主详情浮层让位＋浮层挂 body＋立即拉列表。
  curSid = 'sess_A';
  pop = {};
  fetchNext.push({ ok: true, list: [] });
  var e1 = ev();
  refs.fail.fire('click', e1);
  ok('点击徽标 stopPropagation', e1.stopped === true);
  ok('主详情浮层让位', popClosed === 1 && pop === null);
  ok('浮层挂到 body', popEl() !== null && popEl().parentNode === body);
  ok('错误全文可选中（userSelect 显式 text）',
    popEl().style.userSelect === 'text' && popEl().style.webkitUserSelect === 'text',
    popEl().style.userSelect);
  ok('打开浮层立即拉列表（端点串含 sid）', fetchCalls.length === nClosed + 1 &&
    fetchCalls[fetchCalls.length - 1] === BASE + '/api/statusbar/failures?sid=sess_A',
    fetchCalls.join(','));
  // 字号跟随设置页 font_size：根 fontSize=uiFontSize()，内部类 em 相对缩放
  // （真机反馈 12-08：浮层文字大小须与状态条设置一致）。
  ok('浮层字号跟随设置（缺省 16）', popEl().style.fontSize === '16px',
    popEl().style.fontSize);
  cfg = { font_size: 20 };
  refreshFailPop();
  ok('字号设置变更后跟随（20）', popEl().style.fontSize === '20px',
    popEl().style.fontSize);
  cfg = null;
  await flush();
  ok('空列表显示无失败记录', popNotes().indexOf('无失败记录') >= 0, popNotes());

  // 5. 打开态：failTick 每 tick 拉一次（门控放行分支）。
  fetchNext.push({ ok: true, list: [] });
  var nOpen = fetchCalls.length;
  failTick('sess_A');
  ok('浮层打开时 failTick 拉取列表', fetchCalls.length === nOpen + 1, fetchCalls.length + ' vs ' + nOpen);
  await flush();

  // 6. 聚合：同 (agent,error_type,message) 合一行「×N」；头部计数取 summary
  //    全量 fail_count（55），列表只有最近条数。
  var aggList = [
    { started_at: 1700000000000, agent: 'zcode-scout', error_type: 'network_error', error_message: 'boom' },
    { started_at: 1699999999000, agent: 'zcode-scout', error_type: 'network_error', error_message: 'boom' },
    { started_at: 1699999998000, agent: 'zcode-agent', error_type: 'rate_limited', error_message: '429' }
  ];
  renderFail({ fail_count: 55, fail_last_at: T7 });
  fetchNext.push({ ok: true, list: aggList });
  failTick('sess_A');
  await flush();
  var rs = popRows();
  ok('聚合后两行', rs.length === 2, rs.length);
  var head0 = rs[0].querySelector('.zb-sb-fail-head-text').textContent;
  var times = head0.match(/\d{2}:\d{2}/g) || [];
  ok('聚合行显示 ×N 且时间只印一次', head0.indexOf('×2') >= 0 && times.length === 1, head0);
  ok('agent 去 zcode- 前缀', head0.indexOf('scout') >= 0 && head0.indexOf('zcode-') < 0, head0);
  ok('分组保持服务端新在前', rs[0].querySelector('.zb-sb-fail-msg').textContent === 'boom' &&
    rs[1].querySelector('.zb-sb-fail-msg').textContent === '429');
  ok('浮层头计数用全量 fail_count', popNotes().indexOf('显示最近 3 条（共 55 条）') >= 0, popNotes());

  // 8.5 复制入口（真机反馈 12-13：宿主快捷键未必放行，须有显式按钮）：
  //     每行一个「复制」＋顶部「复制全部」，都走文本复制（非 HTML）。
  var copyBtns = popEl().querySelectorAll('.zb-sb-fail-copy');
  ok('两行各一复制按钮＋顶部复制全部', copyBtns.length === 3, copyBtns.length);
  var topBtn = popEl().children[0].querySelectorAll('.zb-sb-fail-copy')[0];
  ok('顶部有复制全部按钮', !!topBtn);
  lastCopied = null;
  topBtn.fire('click', ev());
  ok('复制全部含聚合头与正文', lastCopied !== null && lastCopied.indexOf('×2') >= 0 &&
    lastCopied.indexOf('boom') >= 0 && lastCopied.indexOf('429') >= 0, lastCopied);
  var rowBtn = rs[0].querySelector('.zb-sb-fail-copy');
  lastCopied = null;
  rowBtn.fire('click', ev());
  ok('单行复制含该组全文（头行＋正文）', lastCopied !== null &&
    lastCopied.indexOf('boom') >= 0 && lastCopied.indexOf('\n') >= 0, lastCopied);

  // 7. 内容未变不重建（保滚动/选区）；内容变化才重建且恢复 scrollTop。
  var domBefore = popEl().children[2];
  popEl().scrollTop = 120;
  fetchNext.push({ ok: true, list: aggList.slice() });
  failTick('sess_A');
  await flush();
  ok('内容未变不重建 DOM（保滚动/选区）',
    popEl().children[2] === domBefore && popEl().scrollTop === 120,
    'sameNode=' + (popEl().children[2] === domBefore) + ' top=' + popEl().scrollTop);
  fetchNext.push({ ok: true, list: [
    { started_at: 1700000002000, agent: 'zcode-agent', error_type: 'timeout', error_message: 'later' }
  ]});
  failTick('sess_A');
  await flush();
  ok('内容变化才重建并恢复 scrollTop',
    popEl().children[2] !== domBefore && popEl().scrollTop === 120,
    'sameNode=' + (popEl().children[2] === domBefore) + ' top=' + popEl().scrollTop);

  // 7.5 kind 区分来源（2026-12-28）：工具行头显示「工具 <工具名>」；同文案的
  //     model 行与 tool 行分两组不合并（聚合键带 kind）；同来源同文案仍聚合
  //     ×N；缺省 kind 按 model 兼容旧响应；复制文本同构。
  var kindList = [
    { started_at: 1700000005000, agent: 'Bash', error_type: 'tool_execution_failed', error_message: 'same-msg', kind: 'tool' },
    { started_at: 1700000004000, agent: 'Bash', error_type: 'tool_execution_failed', error_message: 'same-msg', kind: 'tool' },
    { started_at: 1700000003000, agent: 'Bash', error_type: 'tool_execution_failed', error_message: 'same-msg', kind: 'model' },
    { started_at: 1700000002000, agent: 'zcode-agent', error_type: 'timeout', error_message: 'no-kind' }
  ];
  renderFail({ fail_count: 4, fail_last_at: 1700000005000 });
  fetchNext.push({ ok: true, list: kindList });
  failTick('sess_A');
  await flush();
  var krs = popRows();
  ok('kind 区分：同文案 model 与 tool 分两组', krs.length === 3, krs.length);
  var khead0 = krs[0].querySelector('.zb-sb-fail-head-text').textContent;
  ok('工具行头显示 工具 Bash 且聚合 ×2',
    khead0.indexOf('工具 Bash') >= 0 && khead0.indexOf('×2') >= 0, khead0);
  var khead1 = krs[1].querySelector('.zb-sb-fail-head-text').textContent;
  ok('model 行不加工具前缀', khead1.indexOf('工具 ') < 0 && khead1.indexOf('Bash') >= 0, khead1);
  var khead2 = krs[2].querySelector('.zb-sb-fail-head-text').textContent;
  ok('缺省 kind 按 model 兼容旧响应',
    khead2.indexOf('工具 ') < 0 && khead2.indexOf('agent') >= 0, khead2);
  lastCopied = null;
  krs[0].querySelector('.zb-sb-fail-copy').fire('click', ev());
  ok('工具行复制文本含 工具 Bash', lastCopied !== null &&
    lastCopied.indexOf('工具 Bash') >= 0 && lastCopied.indexOf('same-msg') >= 0, lastCopied);

  // 7.6 工具名含 HTML 也只进 textContent（XSS 红线：不新增 innerHTML）。
  fetchNext.push({ ok: true, list: [
    { started_at: 1700000006000, agent: '<img src=x onerror=alert(1)>',
      error_type: 'tool_execution_failed', error_message: 'm', kind: 'tool' }
  ]});
  failTick('sess_A');
  await flush();
  ok('工具名 HTML 不生成节点', popEl().querySelectorAll('img').length === 0);
  ok('工具名按原文进 textContent',
    popEl().querySelector('.zb-sb-fail-head-text').textContent
      .indexOf('工具 <img src=x onerror=alert(1)>') >= 0,
    popEl().querySelector('.zb-sb-fail-head-text').textContent);

  // 8. 乱序响应只认最新 seq：新请求先到、旧请求后到，旧响应必须被丢弃。
  fetchNext.push({ hold: true, ok: true, list: [
    { started_at: 1700000000000, agent: 'zcode-agent', error_type: 'old', error_message: 'OLD' }
  ]});
  failTick('sess_A');
  fetchNext.push({ hold: true, ok: true, list: [
    { started_at: 1700000001000, agent: 'zcode-agent', error_type: 'new', error_message: 'NEW' }
  ]});
  failTick('sess_A');
  ok('两个在途请求已发出', holdQueue.length === 2, holdQueue.length);
  holdQueue[1](); // 新请求先返回
  await flush();
  holdQueue[0](); // 旧请求后返回（seq 不匹配，应丢弃）
  await flush();
  ok('乱序响应只认最新 seq', popRows().length === 1 &&
    popRows()[0].querySelector('.zb-sb-fail-msg').textContent === 'NEW',
    popRows().length ? popRows()[0].querySelector('.zb-sb-fail-msg').textContent : 'none');

  // 9. XSS 红线：错误文本（含 HTML）只进 textContent，不产生元素节点。
  var evil = '<img src=x onerror=alert(1)>';
  fetchNext.push({ ok: true, list: [
    { started_at: 1700000000000, agent: 'zcode-agent', error_type: 'invalid_request', error_message: evil }
  ]});
  failTick('sess_A');
  await flush();
  ok('错误文本不生成 HTML 节点', popEl().querySelectorAll('img').length === 0);
  ok('错误文本按原文进 textContent',
    popEl().querySelector('.zb-sb-fail-msg').textContent === evil,
    popEl().querySelector('.zb-sb-fail-msg').textContent);

  // 10. 超长错误截断（>500 加省略号）。
  var longMsg = new Array(601).join('x');
  fetchNext.push({ ok: true, list: [
    { started_at: 1700000000000, agent: 'zcode-agent', error_type: '', error_message: longMsg }
  ]});
  failTick('sess_A');
  await flush();
  var shown = popEl().querySelector('.zb-sb-fail-msg').textContent;
  ok('超长错误截断到 500+…', shown.length === 501 && shown.slice(-1) === '…' &&
    shown.indexOf('<') < 0, shown.length);
  ok('空 error_type 行不显示类型段', popEl().querySelector('.zb-sb-fail-head-text').textContent.indexOf('·  · ') < 0);

  // 11. 拉取失败显示状态条服务未响应（并清空旧列表，不展示陈旧数据）。
  fetchNext.push({ ok: false });
  failTick('sess_A');
  await flush();
  ok('拉取失败显示服务未响应', popNotes().indexOf('(状态条服务未响应)') >= 0, popNotes());
  ok('拉取失败不显示陈旧列表', popRows().length === 0);

  // 12. 徽标清零即收浮层（切会话/失败已清）。
  renderFail({ fail_count: 0 });
  ok('徽标清零自动收起浮层', popEl() === null && failPop === null);

  // 13. 再点收起；无 sid 时 failTick 不拉取且显示空态。
  renderFail({ fail_count: 2, fail_last_at: T7 });
  refs.fail.fire('click', ev()); // 打开（curSid=sess_A，立即拉一次）
  ok('再点后可重开浮层', popEl() !== null);
  refs.fail.fire('click', ev()); // 再点收起
  ok('再点徽标可收起', popEl() === null);
  curSid = null;
  refs.fail.fire('click', ev()); // curSid=null 打开：不拉取
  var nNoSid = fetchCalls.length;
  failTick(null);
  ok('无 sid 时 failTick 不拉取且显示空态', fetchCalls.length === nNoSid &&
    popNotes().indexOf('无失败记录') >= 0, popNotes());
  refs.fail.fire('click', ev());

  // 14. 畸形行/非数组响应静默（不抛，按空列表）。
  fetchNext.push({ ok: true, list: 'not-an-array' });
  curSid = 'sess_A';
  refs.fail.fire('click', ev());
  await flush();
  ok('非数组响应按空列表', popNotes().indexOf('无失败记录') >= 0, popNotes());
  var threw = false;
  try {
    renderFail(null);
    renderFail({ fail_count: 3 });
  } catch (e) { threw = true; }
  ok('renderFail(null) 不抛', !threw);
  refs.fail.fire('click', ev());

  // 15. dispose 后在途/新拉取短路。
  disposed = true;
  var n0 = fetchCalls.length;
  fetchFailures('sess_A');
  ok('dispose 后不再拉取', fetchCalls.length === n0);

  if (failures) { console.log('FAIL_BEHAVIOR_FAILED ' + failures); process.exit(1); }
  console.log('FAIL_BEHAVIOR_OK');
})();
`

// TestStatusbarJSFailBehavior 行为级验证（node + 最小 DOM 桩）：从
// static/statusbar.js 提取失败段原文执行，覆盖徽标显隐/点击浮层/聚合/三态
// 文案/错误文本不进 HTML（XSS 红线）/超长截断/收起与 dispose 短路。
func TestStatusbarJSFailBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node 不可用，跳过 statusbar.js DOM 桩行为用例")
	}
	src, err := os.ReadFile("static/statusbar.js")
	if err != nil {
		t.Fatal(err)
	}
	startMark := []byte("  // ---------- 失败请求徽标与浮层（2026-12-08） ----------")
	endMark := []byte("  // ---------- 左侧栏 zb 按钮")
	i := bytes.Index(src, startMark)
	j := bytes.Index(src, endMark)
	if i < 0 || j <= i {
		t.Fatalf("提取失败段失败：start=%d end=%d（特征串漂移，同步更新本用例）", i, j)
	}
	script := statusbarSteerHarnessPrelude + statusbarFailHarnessExtra + string(src[i:j]) + statusbarFailHarnessScenarios
	path := filepath.Join(t.TempDir(), "fail-behavior.js")
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, path).CombinedOutput()
	if err != nil {
		t.Fatalf("node 行为用例失败：%v\n%s", err, out)
	}
	if !strings.Contains(string(out), "FAIL_BEHAVIOR_OK") {
		t.Fatalf("node 行为用例未产出成功标记\n%s", out)
	}
	t.Logf("node 失败徽标用例通过：%s", bytes.ReplaceAll(out, []byte("\n"), []byte(" | ")))
}

// zbjsStripJSComments 逐字符剥掉 JS 注释（// 行注释与 /* */ 块注释），字符串
// 字面量（'…'/"…"/`…`，含转义）原样保留——结构断言用：红线说明文字允许出现
// innerHTML，代码赋值不允许；字符串内的 //（如 URL）不得被误当注释截断，否则
// 断言会被静默削弱（2026-12-08 双评审加固）。
func zbjsStripJSComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	const (
		jsCode = iota
		jsLine
		jsBlock
	)
	st := jsCode
	var quote byte
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch st {
		case jsCode:
			if quote != 0 {
				b.WriteByte(c)
				if c == '\\' && i+1 < len(src) {
					i++
					b.WriteByte(src[i])
				} else if c == quote {
					quote = 0
				}
				continue
			}
			if c == '\'' || c == '"' || c == '`' {
				quote = c
				b.WriteByte(c)
				continue
			}
			if c == '/' && i+1 < len(src) {
				if src[i+1] == '/' {
					st = jsLine
					i++
					continue
				}
				if src[i+1] == '*' {
					st = jsBlock
					i++
					continue
				}
			}
			b.WriteByte(c)
		case jsLine:
			if c == '\n' {
				st = jsCode
				b.WriteByte(c)
			}
		case jsBlock:
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				st = jsCode
				i++
			}
		}
	}
	return b.String()
}

// TestZbjsStripJSComments 自验剥注释器：注释里的 innerHTML 必须消失，
// 字符串里的 //（URL）与引号内容必须原样保留（误截断＝XSS 断言静默变弱）。
func TestZbjsStripJSComments(t *testing.T) {
	in := "var url = 'http://x/y';\n" +
		"var a = 1; // innerHTML = 1\n" +
		"/* innerHTML */\n" +
		"var b = \"//\";\n" +
		"var c = 'it\\'s // ok';\n"
	got := zbjsStripJSComments(in)
	if strings.Contains(got, "innerHTML") {
		t.Fatalf("注释未剥干净：%q", got)
	}
	for _, keep := range []string{"'http://x/y'", `"//"`, `'it\'s // ok'`, "var a = 1;", "var b =", "var c ="} {
		if !strings.Contains(got, keep) {
			t.Fatalf("字符串字面量被误删（%q）：%q", keep, got)
		}
	}
}

// zbjsSnippet 取前 n 字节用于失败信息（仅诊断用，不保证 UTF-8 边界）。
func zbjsSnippet(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return string(b)
}
